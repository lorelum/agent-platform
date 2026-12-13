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
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

const (
	maxNativeResult          = 4 << 20
	defaultNativeCallTimeout = 120 * time.Second
)

var errNativeLineTooLong = errors.New("native tool response too large")

func isReadOnlyNativeTool(name string) bool {
	switch name {
	case "lsp", "glob", "grep", "ast_grep":
		return true
	default:
		return false
	}
}

func (h *Host) executeNativeTool(ctx context.Context, state string, m wire.Manifest, frame runnerFrame) runnerToolReply {
	return h.executeNativeToolWithPool(ctx, state, m, frame, nil)
}

func (h *Host) executeNativeToolWithPool(ctx context.Context, state string, m wire.Manifest, frame runnerFrame, pool *nativeToolPool) runnerToolReply {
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
	if pool != nil {
		result, ok := pool.call(ctx, frame.ToolName, frame.CallID, arguments)
		if !ok {
			reply.Error = "Native tool executor unavailable"
			return reply
		}
		reply.Result = result
		return reply
	}
	reply.Error = "Native tool executor unavailable"
	input, err := json.Marshal(struct {
		Name       string          `json:"name"`
		ToolCallID string          `json:"toolCallId"`
		Params     json.RawMessage `json:"params"`
	}{frame.ToolName, frame.CallID, arguments})
	if err != nil {
		return reply
	}
	ctx, cancel := context.WithTimeout(ctx, defaultNativeCallTimeout)
	defer cancel()
	cmd := h.nativeCommand(ctx, filepath.Join(state, "work"), frame.ToolName)
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("agent-run native executor failure=pipe")
		return reply
	}
	if err := cmd.Start(); err != nil {
		log.Printf("agent-run native executor failure=start")
		return reply
	}
	// Child diagnostics can contain filesystem paths or tool input. Persist
	// only the exit category and bound the single JSON response.
	output, readErr := io.ReadAll(io.LimitReader(stdout, maxNativeResult+1))
	if readErr != nil || len(output) > maxNativeResult {
		cancel()
		_ = cmd.Wait()
		log.Printf("agent-run native executor failure=output")
		return reply
	}
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			log.Printf("agent-run native executor failure=cancelled")
		case errors.As(err, &exit):
			log.Printf("agent-run native executor failure=exit code=%d", exit.ExitCode())
		default:
			log.Printf("agent-run native executor failure=wait")
		}
		return reply
	}
	if !json.Valid(output) {
		log.Printf("agent-run native executor failure=invalid_response")
		return reply
	}
	reply.Error, reply.Result = "", string(output)
	return reply
}

type nativeToolPool struct {
	ctx         context.Context
	cancel      context.CancelFunc
	work        string
	withNode    bool
	spawn       func(ctx context.Context, work string, readOnly, withNode bool) *exec.Cmd
	callTimeout time.Duration

	mu     sync.Mutex
	closed bool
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
	p.mu.Lock()
	p.closed = true
	ro, rw := p.ro, p.rw
	p.ro, p.rw = nil, nil
	p.mu.Unlock()
	if ro != nil {
		ro.close(false)
	}
	if rw != nil {
		rw.close(false)
	}
}

func (p *nativeToolPool) call(ctx context.Context, toolName, toolCallID string, arguments json.RawMessage) (string, bool) {
	readOnly := isReadOnlyNativeTool(toolName)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil || ctx.Err() != nil {
		return "", false
	}
	slot := &p.rw
	withNode := false
	if readOnly {
		slot = &p.ro
		withNode = p.withNode
	}
	if *slot != nil && (*slot).exited() {
		(*slot).close(true)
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
		w.close(true)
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
		w.close(true)
		*slot = nil
		log.Printf("agent-run native worker failure=timeout")
		return "", false
	case <-p.ctx.Done():
		w.close(true)
		*slot = nil
		log.Printf("agent-run native worker failure=cancelled")
		return "", false
	case resp, ok := <-w.lines:
		if !ok || resp.err != nil {
			w.close(true)
			*slot = nil
			if errors.Is(resp.err, errNativeLineTooLong) {
				log.Printf("agent-run native worker failure=output")
			} else {
				log.Printf("agent-run native worker failure=eof")
			}
			return "", false
		}
		if !validWorkerResponse(resp.data, reqID) {
			w.close(true)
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
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	stdin    io.WriteCloser
	lines    chan workerLine
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
}

func (p *nativeToolPool) startWorker(readOnly, withNode bool) (*nativeToolWorker, error) {
	wCtx, cancel := context.WithCancel(p.ctx)
	cmd := p.spawn(wCtx, p.work, readOnly, readOnly && withNode)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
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
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		return nil, errors.New("start")
	}
	w := &nativeToolWorker{
		cmd:    cmd,
		cancel: cancel,
		stdin:  stdin,
		lines:  make(chan workerLine, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(w.done)
		defer close(w.lines)
		reader := bufio.NewReaderSize(stdout, 4096)
		for {
			data, err := readBoundedLine(reader, maxNativeResult)
			select {
			case w.lines <- workerLine{data: data, err: err}:
			case <-w.stop:
				return
			}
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

func (w *nativeToolWorker) close(immediate bool) {
	w.stopOnce.Do(func() { close(w.stop) })
	_ = w.stdin.Close()
	if !immediate {
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-w.done:
			timer.Stop()
			_ = w.cmd.Wait()
			w.cancel()
			return
		case <-timer.C:
		}
	}
	w.cancel()
	<-w.done
	_ = w.cmd.Wait()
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
