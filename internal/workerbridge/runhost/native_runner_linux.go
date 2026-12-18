//go:build linux

package runhost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os/exec"
	"slices"
	"strconv"
	"syscall"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workerbridge/pgreap"
)

const (
	maxNativeResult          = 4 << 20
	defaultNativeCallTimeout = 120 * time.Second
)

var errNativeLineTooLong = errors.New("native tool response too large")

// IsReadOnlyNativeTool reports whether a native workspace tool runs with a
// read-only workspace mount in its per-Run pooled sandbox.
func IsReadOnlyNativeTool(name string) bool {
	switch name {
	case "lsp", "glob", "grep", "ast_grep":
		return true
	default:
		return false
	}
}

func (h *Host) executeNativeTool(ctx context.Context, m wire.Manifest, frame runnerFrame, pool *nativeToolPool) runnerToolReply {
	reply := runnerToolReply{Action: "native_result", CallID: frame.CallID}
	if !slices.Contains(m.NativeTools, frame.ToolName) {
		reply.Error = "tool_not_selected"
		return reply
	}
	arguments := bytes.TrimSpace(frame.Arguments)
	if len(arguments) == 0 || arguments[0] != '{' || !json.Valid(arguments) || len(arguments) > wire.MaxEventBytes {
		reply.Error = wire.RunCommandInvalid
		return reply
	}
	if frame.ToolName == "web_search" {
		return executeWebSearch(ctx, reply, arguments)
	}
	if frame.ToolName == "web_fetch" {
		return executeWebFetch(ctx, reply, arguments)
	}
	if pool == nil {
		reply.Error = "Native tool executor unavailable"
		return reply
	}
	result, ok := pool.call(ctx, frame.ToolName, frame.CallID, arguments)
	if !ok {
		reply.Error = "Native tool executor unavailable"
		return reply
	}
	reply.Result = result
	return reply
}

// nativeToolPool is owned exclusively by one Run's serial tool goroutine.
type nativeToolPool struct {
	ctx         context.Context
	cancel      context.CancelFunc
	work        string
	withNode    bool
	spawn       func(ctx context.Context, work string, readOnly, withNode bool) *exec.Cmd
	callTimeout time.Duration

	ro     *nativeToolWorker
	rw     *nativeToolWorker
	nextID uint64
}

func newNativeToolPool(parentCtx context.Context, work string, withNode bool, spawn func(context.Context, string, bool, bool) *exec.Cmd) *nativeToolPool {
	ctx, cancel := context.WithCancel(parentCtx)
	return &nativeToolPool{
		ctx:         ctx,
		cancel:      cancel,
		work:        work,
		withNode:    withNode,
		spawn:       spawn,
		callTimeout: defaultNativeCallTimeout,
	}
}

func (p *nativeToolPool) Close() {
	p.cancel()
	if p.ro != nil {
		p.ro.close()
		p.ro = nil
	}
	if p.rw != nil {
		p.rw.close()
		p.rw = nil
	}
}

func (p *nativeToolPool) call(ctx context.Context, toolName, toolCallID string, arguments json.RawMessage) (string, bool) {
	if p.ctx.Err() != nil || ctx.Err() != nil {
		return "", false
	}
	readOnly := IsReadOnlyNativeTool(toolName)
	slot := &p.rw
	withNode := false
	if readOnly {
		slot = &p.ro
		withNode = p.withNode
	}
	if *slot != nil && (*slot).exited() {
		(*slot).close()
		*slot = nil
	}
	if *slot == nil {
		w, err := p.startWorker(readOnly, withNode)
		if err != nil {
			log.Printf("agent-run native worker failure=%s", err)
			return "", false
		}
		*slot = w
	}
	w := *slot
	p.nextID++
	reqID := strconv.FormatUint(p.nextID, 10)
	line, err := json.Marshal(struct {
		ID         string          `json:"id"`
		Name       string          `json:"name"`
		ToolCallID string          `json:"toolCallId"`
		Params     json.RawMessage `json:"params"`
	}{reqID, toolName, toolCallID, arguments})
	if err != nil {
		return "", false
	}
	line = append(line, '\n')
	timeout := p.callTimeout
	if timeout <= 0 {
		timeout = defaultNativeCallTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Bound stdin writes against a stalled child with a full pipe buffer:
	// register stopKill after cancel so LIFO detaches it before cancel on healthy return.
	stopKill := context.AfterFunc(callCtx, func() {
		w.cancel()
	})
	defer stopKill()
	if _, err := w.stdin.Write(line); err != nil {
		stopKill()
		w.close()
		*slot = nil
		if callCtx.Err() != nil {
			log.Printf("agent-run native worker failure=timeout")
		} else {
			log.Printf("agent-run native worker failure=write")
		}
		return "", false
	}
	select {
	case <-callCtx.Done():
		w.close()
		*slot = nil
		log.Printf("agent-run native worker failure=timeout")
		return "", false
	case <-p.ctx.Done():
		w.close()
		*slot = nil
		log.Printf("agent-run native worker failure=cancelled")
		return "", false
	case resp, ok := <-w.lines:
		if !ok || resp.err != nil {
			w.close()
			*slot = nil
			if errors.Is(resp.err, errNativeLineTooLong) {
				log.Printf("agent-run native worker failure=output")
			} else {
				log.Printf("agent-run native worker failure=eof")
			}
			return "", false
		}
		if !validWorkerResponse(resp.data, reqID) {
			w.close()
			*slot = nil
			log.Printf("agent-run native worker failure=invalid_response")
			return "", false
		}
		return string(resp.data), true
	}
}

func validWorkerResponse(raw []byte, wantID string) bool {
	if !json.Valid(raw) {
		return false
	}
	var resp struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  *string         `json:"error,omitempty"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.ID != wantID {
		return false
	}
	hasResult := len(bytes.TrimSpace(resp.Result)) > 0
	hasError := resp.Error != nil
	return hasResult != hasError
}

type workerLine struct {
	data []byte
	err  error
}

type nativeToolWorker struct {
	group  *pgreap.Handle
	cancel context.CancelFunc
	stdin  io.WriteCloser
	lines  chan workerLine
	done   chan struct{}
}

func (p *nativeToolPool) startWorker(readOnly, withNode bool) (*nativeToolWorker, error) {
	wCtx, cancel := context.WithCancel(p.ctx)
	cmd := p.spawn(wCtx, p.work, readOnly, readOnly && withNode)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, errors.New("pipe")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, errors.New("pipe")
	}
	group, err := pgreap.Start(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		cancel()
		return nil, errors.New("start")
	}
	w := &nativeToolWorker{
		group:  group,
		cancel: cancel,
		stdin:  stdin,
		lines:  make(chan workerLine, 1),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(w.lines)
		defer close(w.done)
		reader := bufio.NewReaderSize(stdout, 4096)
		for {
			data, err := readBoundedLine(reader, maxNativeResult)
			w.lines <- workerLine{data: data, err: err}
			if err != nil {
				return
			}
		}
	}()
	return w, nil
}

func (w *nativeToolWorker) exited() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *nativeToolWorker) close() {
	w.cancel()
	_ = w.stdin.Close()
	_ = w.group.Kill(syscall.SIGKILL)
	for range w.lines {
	}
	if err := w.group.WaitLeader(2 * time.Second); err != nil {
		log.Printf("runhost: native tool worker leader exit failed: %v", err)
		w.group.ReapAsync(2*time.Second, func(reapErr error) {
			if reapErr != nil {
				log.Printf("runhost: native tool worker deferred reap failed: %v", reapErr)
			}
		})
		return
	}
	_ = w.group.Kill(syscall.SIGKILL)
	if _, reapErr := w.group.Reap(2 * time.Second); reapErr != nil {
		log.Printf("runhost: native tool worker reap failed: %v", reapErr)
	}
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > limit+2 {
			return nil, errNativeLineTooLong
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) > 0 {
				trimmed := bytes.TrimRight(buf, "\r\n")
				if len(trimmed) > limit {
					return nil, errNativeLineTooLong
				}
				return trimmed, nil
			}
			return nil, err
		}
		trimmed := bytes.TrimRight(buf, "\r\n")
		if len(trimmed) > limit {
			return nil, errNativeLineTooLong
		}
		return trimmed, nil
	}
}
