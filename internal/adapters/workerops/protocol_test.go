package workerops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProtocolSchema(t *testing.T) {
	data, err := os.ReadFile("../../../contracts/ipc/worker-ops.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	if schema.ProtocolVersion != ProtocolVersion {
		t.Fatalf("Go/schema protocol mismatch: Go=%d schema=%d", ProtocolVersion, schema.ProtocolVersion)
	}
}

func TestProtocolStrictHelloResponse(t *testing.T) {
	for _, peerVersion := range []int{0, 1, 2, 3, 4} {
		t.Run(strconv.Itoa(peerVersion), func(t *testing.T) {
			sentVersion := make(chan int, 1)
			addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
				req := parseFakeReq(line)
				var params helloParams
				if err := json.Unmarshal(req.Params, &params); err != nil {
					return false
				}
				sentVersion <- params.ProtocolVersion
				respondFake(conn, *req.ID, map[string]any{"ok": true, "protocolVersion": peerVersion})
				return true
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			client, err := DialTCP(ctx, testLogger(), addr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			_, err = client.Hello(ctx, "tok")
			if peerVersion == ProtocolVersion {
				if err != nil {
					t.Fatalf("matching protocol must succeed: %v", err)
				}
			} else if !errors.Is(err, ErrVersionMismatch) {
				t.Fatalf("peer v%d must fail strict comparison: %v", peerVersion, err)
			}
			select {
			case version := <-sentVersion:
				if version != ProtocolVersion {
					t.Fatalf("hello request protocol mismatch: got %d, want %d", version, ProtocolVersion)
				}
			case <-ctx.Done():
				t.Fatal("no hello request observed")
			}
		})
	}
}

func TestWaitReadyRemembersEarlyEvent(t *testing.T) {
	engine := newFrameEngine(testLogger())
	gen := engine.attach(io.Discard)
	if err := engine.readLoop(strings.NewReader("{\"method\":\"runtime.ready\"}\n"), gen); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := engine.WaitReady(ctx); err != nil {
		t.Fatalf("ready received before WaitReady was lost: %v", err)
	}
}

func TestWaitReadySharesEventBetweenWaiters(t *testing.T) {
	engine := newFrameEngine(testLogger())
	gen := engine.attach(io.Discard)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- engine.WaitReady(ctx) }()
	}
	if err := engine.readLoop(strings.NewReader("{\"method\":\"runtime.ready\"}\n"), gen); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("one ready event must release every waiter: %v", err)
		}
	}
}

func TestWaitReadyTracksCurrentConnection(t *testing.T) {
	for _, transition := range []string{"replace", "detach"} {
		t.Run(transition, func(t *testing.T) {
			engine := newFrameEngine(testLogger())
			oldGen := engine.attach(io.Discard)
			frame := "{\"method\":\"runtime.ready\"}\n"
			if err := engine.readLoop(strings.NewReader(frame), oldGen); err != nil {
				t.Fatal(err)
			}
			if transition == "replace" {
				engine.attach(io.Discard)
			} else {
				engine.detach(oldGen, io.EOF)
			}
			// Buffered events from the old reader must not ready the new/disconnected transport.
			if err := engine.readLoop(strings.NewReader(frame), oldGen); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := engine.WaitReady(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("stale readiness survived %s: %v", transition, err)
			}
			gen := engine.attach(io.Discard)
			if err := engine.readLoop(strings.NewReader(frame), gen); err != nil {
				t.Fatal(err)
			}
			if err := engine.WaitReady(context.Background()); err != nil {
				t.Fatalf("current connection never became ready: %v", err)
			}
		})
	}
}
