package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func (s *Server) handleSandboxFile(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	idle := s.effectiveSandboxStreamIdle()
	stream, budget, err := s.sandboxes.DownloadFile(r.Context(), sandboxCallerID(r), r.PathValue("sandboxId"), r.URL.RawQuery, idle)
	if err != nil {
		writeFileDownloadError(w, err)
		return
	}
	serveSandboxFile(w, r, stream, start.Add(budget), idle)
}

func writeFileDownloadError(w http.ResponseWriter, err error) {
	if errors.Is(err, sandbox.ErrOperationUnknownTimeout) {
		writeAPIError(w, http.StatusGatewayTimeout, "SANDBOX_OPERATION_UNKNOWN", "file download timed out; discard partial data and retry the download")
		return
	}
	writeSandboxError(w, err)
}

func serveSandboxFile(w http.ResponseWriter, r *http.Request, stream *sandbox.FileStream, deadline time.Time, idle time.Duration) {
	defer stream.Body.Close()
	if !time.Now().Before(deadline) {
		writeFileDownloadError(w, sandbox.ErrOperationUnknownTimeout)
		return
	}
	out := &cpDeadlineExportWriter{w: w, rc: http.NewResponseController(w), idleTimeout: idle, absDeadline: deadline}
	_ = out.rc.SetWriteDeadline(deadline)
	stop := watchEndpointDeadline(r.Context(), deadline, func() {
		out.AbortWrite()
		_ = stream.Body.Close()
	})
	defer stop()
	// For zero length, committing headers alone would already signal success.
	if stream.Size == 0 && (stream.SHA256 != daemonv1.EmptyBytesSHA256 || !fileEOF(stream.Body)) {
		writeSandboxError(w, sandbox.ErrUnavailable)
		return
	}
	w.Header().Set("Content-Type", daemonv1.ContentTypeOctetStream)
	w.Header().Set("Content-Length", strconv.FormatInt(stream.Size, 10))
	w.Header().Set(daemonv1.HeaderContentSHA256, stream.SHA256)
	w.Header().Set(daemonv1.HeaderSource, daemonv1.SourceSandbox)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if stream.Size > 0 && !copyVerifiedFile(out, stream) {
		panic(http.ErrAbortHandler)
	}
}

func fileEOF(r io.Reader) bool {
	var probe [1]byte
	n, err := r.Read(probe[:])
	return n == 0 && err == io.EOF
}

// Hold the final chunk: a client can accept Content-Length bytes even if the
// server resets the connection immediately afterwards.
func copyVerifiedFile(out io.Writer, stream *sandbox.FileStream) bool {
	h := sha256.New()
	buf := make([]byte, min(stream.Size, 32<<10))
	remaining := stream.Size
	for remaining > 0 {
		n, err := stream.Body.Read(buf[:min(int64(len(buf)), remaining)])
		remaining -= int64(n)
		if n == 0 || (err != nil && (err != io.EOF || remaining != 0)) {
			return false
		}
		h.Write(buf[:n])
		if remaining == 0 && ((err != io.EOF && !fileEOF(stream.Body)) || hex.EncodeToString(h.Sum(nil)) != stream.SHA256) {
			return false
		}
		if written, err := out.Write(buf[:n]); err != nil || written != n {
			return false
		}
	}
	return true
}
