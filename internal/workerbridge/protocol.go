// Package workerbridge implements the private resident worker process protocol.
package workerbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

const (
	subprotocol = "ap-worker-bridge.v2"
	endpoint    = "/v1/process"
	maxData     = 32 * 1024
	maxControl  = 32 * 1024
	stdinTag    = byte(1)
	stdoutTag   = byte(2)
	stderrTag   = byte(3)
)

// CustomOMPCatalogEndpoint exposes only digests of the mounted catalog over the private mTLS bridge.
const CustomOMPCatalogEndpoint = "/v1/custom-omp-catalog"

type prepareRequest struct {
	Type      string `json:"type"`
	PodUID    string `json:"podUid"`
	Launch    string `json:"launch"`
	WriterKey string `json:"writerKey"`
}

func validWriterKey(key string) bool {
	if len(key) == 0 || len(key) > 64 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

type startRequest struct {
	Type      string          `json:"type"`
	PodUID    string          `json:"podUid"`
	Launch    string          `json:"launch"`
	CWD       string          `json:"cwd"`
	Codex     *codexStart     `json:"codex,omitempty"`
	OMP       *ompStart       `json:"omp,omitempty"`
	CustomOMP *customOMPStart `json:"customOmp,omitempty"`
	writerKey string
}

type customOMPStart struct {
	ConfigID string `json:"configId"`
	Revision int64  `json:"revision"`
}

type codexStart struct {
	Goals bool `json:"goals,omitempty"`
}

type ompStart struct {
	Mode               string `json:"mode,omitempty"`
	Model              string `json:"model,omitempty"`
	Thinking           string `json:"thinking,omitempty"`
	Smol               string `json:"smol,omitempty"`
	Slow               string `json:"slow,omitempty"`
	Plan               string `json:"plan,omitempty"`
	SessionFile        string `json:"sessionFile,omitempty"`
	NoSession          bool   `json:"noSession,omitempty"`
	AppendSystemPrompt string `json:"appendSystemPrompt,omitempty"`
}

type control struct {
	Type     string `json:"type"`
	Bytes    int    `json:"bytes,omitempty"`
	Error    string `json:"error,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   int    `json:"signal,omitempty"`
}

func decodeControl(data []byte, dst any) error {
	if !json.Valid(data) {
		return errors.New("invalid control JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// fillMessage reads one message into a caller-owned buffer with one overflow byte.
func fillMessage(r io.Reader, buf []byte) (int, error) {
	n, err := io.ReadFull(r, buf)
	switch err {
	case io.EOF, io.ErrUnexpectedEOF:
		return n, nil
	case nil:
		return 0, errors.New("message too large")
	default:
		return 0, err
	}
}
