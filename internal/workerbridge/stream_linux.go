package workerbridge

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type inputStream struct {
	// Exactly one data block and one ordered EOF may await stdin. TERMINATE
	// is independent of this queue and of the potentially blocked pipe write.
	pending atomic.Bool
	queue   chan []byte
	credit  chan int
	stop    chan struct{}
}

func (in *inputStream) receive(ctx context.Context, ws *websocket.Conn) {
	var data [maxData + 2]byte
	var text [257]byte
	eof, stopping := false, false
	for {
		kind, r, err := ws.Reader(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			if stopping || eof || !in.pending.CompareAndSwap(false, true) {
				return
			}
			n, err := fillMessage(r, data[:])
			if err != nil || n <= 1 || data[0] != stdinTag {
				return
			}
			in.queue <- data[1:n]
			continue
		}
		n, err := fillMessage(r, text[:])
		var frame struct {
			Type string `json:"type"`
		}
		if err != nil || decodeControl(text[:n], &frame) != nil {
			return
		}
		switch frame.Type {
		case "STDIN_EOF":
			if eof || stopping {
				return
			}
			eof = true
			in.queue <- nil
		case "TERMINATE":
			if !stopping {
				stopping = true
				close(in.stop)
			}
		default:
			return
		}
	}
}

func (in *inputStream) write(ctx context.Context, dst io.WriteCloser) {
	defer dst.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case <-in.stop:
			return
		case data := <-in.queue:
			if data == nil {
				return
			}
			if n, err := dst.Write(data); err != nil || n != len(data) {
				// A native process can close stdin before its output and exit.
				// Do not truncate that output or grant credit for a partial write.
				return
			}
			select {
			case in.credit <- len(data):
			case <-ctx.Done():
				return
			}
		}
	}
}

type outputStream struct {
	ready chan []byte
	sent  chan struct{}
}

func (out outputStream) read(ctx context.Context, src io.Reader, tag byte) bool {
	var packet [maxData + 1]byte
	packet[0] = tag
	for {
		n, err := src.Read(packet[1:])
		if n != 0 {
			select {
			case out.ready <- packet[:n+1]:
			case <-ctx.Done():
				return false
			}
			select {
			case <-out.sent:
			case <-ctx.Done():
				return false
			}
		}
		if err == io.EOF {
			select {
			case out.ready <- nil:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if err != nil {
			return false
		}
	}
}

func forward(ctx context.Context, ws *websocket.Conn, in *inputStream, out [2]outputStream, drained chan struct{}, final <-chan control) {
	ready := [2]<-chan []byte{out[0].ready, out[1].ready}
	next := 0
	grant := func(n int) bool {
		// The writer no longer holds the shared input block once credit arrives.
		in.pending.Store(false)
		return sendControl(ctx, ws, control{Type: "STDIN_CREDIT", Bytes: n}) == nil
	}
	for {
		select {
		case result := <-final:
			_ = sendControl(ctx, ws, result)
			return
		case n := <-in.credit:
			if !grant(n) {
				return
			}
		default:
		}
		var packet []byte
		var i int
		select {
		case packet = <-ready[next]:
			i = next
		default:
			select {
			case packet = <-ready[0]:
				i = 0
			case packet = <-ready[1]:
				i = 1
			case n := <-in.credit:
				if !grant(n) {
					return
				}
				continue
			case result := <-final:
				_ = sendControl(ctx, ws, result)
				return
			case <-ctx.Done():
				return
			}
		}
		next = 1 - i
		if packet == nil {
			name := [2]string{"STDOUT_EOF", "STDERR_EOF"}[i]
			if sendControl(ctx, ws, control{Type: name}) != nil {
				return
			}
			ready[i] = nil
			if ready[0] == nil && ready[1] == nil {
				close(drained)
			}
			continue
		}
		if send(ctx, ws, websocket.MessageBinary, packet) != nil {
			return
		}
		select {
		case out[i].sent <- struct{}{}:
		case <-ctx.Done():
			return
		}
	}
}

func runSession(parent context.Context, ws *websocket.Conn, p *process) error {
	defer p.stdout.Close()
	defer p.stderr.Close()
	ctx, lost := context.WithCancel(parent)
	defer lost()
	in := &inputStream{queue: make(chan []byte, 2), credit: make(chan int), stop: make(chan struct{})}
	out := [2]outputStream{{make(chan []byte), make(chan struct{})}, {make(chan []byte), make(chan struct{})}}
	drained, sent := make(chan struct{}), make(chan struct{})
	final := make(chan control)
	if sendControl(ctx, ws, control{Type: "STARTED", Bytes: maxData}) != nil {
		lost()
	} else {
		go func() { in.receive(ctx, ws); lost() }()
		go in.write(ctx, p.stdin)
		go keepAlive(ctx, ws, lost)
		go func() {
			if !out[0].read(ctx, p.stdout, stdoutTag) {
				lost()
			}
		}()
		go func() {
			if !out[1].read(ctx, p.stderr, stderrTag) {
				lost()
			}
		}()
		go func() { defer close(sent); defer lost(); forward(ctx, ws, in, out, drained, final) }()
	}

	reason := "exit"
	var drainDeadline *time.Timer
	select {
	case <-ctx.Done():
	case <-in.stop:
		reason = "terminated"
		drainDeadline = time.NewTimer(drainLimit + termGrace + reapLimit)
	case <-p.exited:
		drainDeadline = time.NewTimer(drainLimit)
		select {
		case <-drained:
		case <-ctx.Done():
		case <-in.stop:
			reason = "terminated"
		case <-drainDeadline.C:
			lost()
		}
	}
	if drainDeadline != nil {
		defer drainDeadline.Stop()
	}
	status, err := p.reap()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	select {
	case <-drained:
	case <-drainDeadline.C:
		return nil
	case <-ctx.Done():
		return nil
	}
	result := control{Type: "FINISHED", Reason: reason}
	if status.Signaled() {
		result.Signal = int(status.Signal())
	} else {
		code := status.ExitStatus()
		result.ExitCode = &code
	}
	select {
	case final <- result:
		<-sent
	case <-ctx.Done():
	}
	return nil
}
