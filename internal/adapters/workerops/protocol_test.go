package workerops

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestProtocolV2Schema(t *testing.T) {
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
	if ProtocolVersion != 2 || schema.ProtocolVersion != ProtocolVersion {
		t.Fatalf("Go/schema must use v2: Go=%d schema=%d", ProtocolVersion, schema.ProtocolVersion)
	}
}

func TestProtocolV2StrictHelloResponse(t *testing.T) {
	for _, peerVersion := range []int{0, 1, 2, 3} {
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
			if peerVersion == 2 {
				if err != nil {
					t.Fatalf("v2 must succeed: %v", err)
				}
			} else if !errors.Is(err, ErrVersionMismatch) {
				t.Fatalf("peer v%d must fail strict comparison: %v", peerVersion, err)
			}
			select {
			case version := <-sentVersion:
				if version != 2 {
					t.Fatalf("hello request must send v2, got %d", version)
				}
			case <-ctx.Done():
				t.Fatal("no hello request observed")
			}
		})
	}
}
