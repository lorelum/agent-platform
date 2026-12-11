package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEnvPrefixes(t *testing.T) {
	t.Run("空值不开放 ClusterIP", func(t *testing.T) {
		t.Setenv(envClusterCIDRs, "")
		got, err := envPrefixes(envClusterCIDRs)
		if err != nil || got != nil {
			t.Fatalf("envPrefixes() = %v, %v", got, err)
		}
	})

	t.Run("IPv4 CIDR 规范化为掩码", func(t *testing.T) {
		t.Setenv(envClusterCIDRs, "10.43.1.2/16, 10.44.0.0/16")
		got, err := envPrefixes(envClusterCIDRs)
		if err != nil {
			t.Fatalf("envPrefixes: %v", err)
		}
		if len(got) != 2 || got[0].String() != "10.43.0.0/16" || got[1].String() != "10.44.0.0/16" {
			t.Fatalf("envPrefixes() = %v", got)
		}
	})

	for _, tc := range []struct {
		name, raw, wantErr string
	}{
		{"非法 CIDR", "not-a-cidr", "非法"},
		{"空项", "10.43.0.0/16,,10.44.0.0/16", "为空"},
		{"IPv6 CIDR", "2001:db8::/32", "IPv4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envClusterCIDRs, tc.raw)
			_, err := envPrefixes(envClusterCIDRs)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("envPrefixes() err = %v, want contains %q", err, tc.wantErr)
			}
		})
	}
}

func TestGatewayListenersDrainTogether(t *testing.T) {
	const frame = "data: opening\n\n"
	finish := make(chan struct{})
	dataExited := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var servers []*http.Server
	var responses []*http.Response
	var stopped []chan struct{}
	for i := range 3 {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, frame)
			w.(http.Flusher).Flush()
			if i == 0 {
				<-r.Context().Done()
				close(dataExited)
				return
			}
			select {
			case <-finish:
				io.WriteString(w, "done")
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer srv.CloseClientConnections()
		servers = append(servers, srv.Config)
		closing := make(chan struct{})
		stopped = append(stopped, closing)
		srv.Config.RegisterOnShutdown(func() { close(closing) })
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		responses = append(responses, resp)
		opening := make([]byte, len(frame))
		if _, err := io.ReadFull(resp.Body, opening); err != nil || string(opening) != frame {
			t.Fatalf("listener %d: %q %v", i, opening, err)
		}
	}
	window, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- shutdownServers(window, servers...) }()
	for i, closing := range stopped {
		select {
		case <-closing:
		case <-window.Done():
			t.Fatalf("listener %d did not begin shutdown during data stream", i)
		}
	}
	close(finish)
	for i, resp := range responses[1:] {
		body, err := io.ReadAll(resp.Body)
		if err != nil || string(body) != "done" {
			t.Fatalf("listener %d failed to drain: %q %v", i+1, body, err)
		}
	}
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown: %v", err)
	}
	if _, err := io.ReadAll(responses[0].Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("data stream was not force-closed: %v", err)
	}
	select {
	case <-dataExited:
	case <-ctx.Done():
		t.Fatal("data handler still active after force-close")
	}
}
