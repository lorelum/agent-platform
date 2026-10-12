package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Tool-side safety bounds for reading the artifact. They are not part of the public contract.
const (
	maxArtifactBytes = 64 << 20 // compressed download
	maxEntries       = 2001     // collector entries plus MANIFEST.json
	maxMemberBytes   = 8 << 20
	maxTotalBytes    = 33 << 20 // collector content plus manifest headroom
	eventLogName     = "logs/pi.stdout.jsonl"
)

// deliver fetches the artifact only when the record says it is available. Refusals
// (digest mismatch, unsafe archive, oversize, 410) are delivery statuses; transport
// and unexpected HTTP errors are returned as errors.
func (c *client) deliver(ctx context.Context, rec execution) (delivery, error) {
	if rec.Artifact.State != "available" {
		return delivery{Status: fmt.Sprintf("not delivered: artifact %s reason=%s", rec.Artifact.State, rec.Artifact.Reason)}, nil
	}
	resp, err := c.call(ctx, "artifact", http.MethodGet, "/v1/executions/"+rec.ID+"/artifact", nil, "", "")
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusGone {
			return delivery{Status: "not delivered: artifact expired (HTTP 410)"}, nil
		}
		return delivery{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactBytes+1))
	if err != nil {
		return delivery{}, fmt.Errorf("artifact: read body: %w", err)
	}
	if len(body) > maxArtifactBytes {
		return delivery{Status: "refused: artifact exceeds download bound"}, nil
	}
	return verifyAndRead(body, resp.Header.Get("X-Artifact-SHA256"), rec.Artifact.SHA256), nil
}

// verifyAndRead refuses the artifact unless its digest matches both the
// X-Artifact-SHA256 header and the execution record, then reads the event log.
func verifyAndRead(body []byte, headerSHA, recordSHA string) delivery {
	sum := sha256.Sum256(body)
	got := hex.EncodeToString(sum[:])
	if !strings.EqualFold(headerSHA, got) || !strings.EqualFold(recordSHA, got) {
		return delivery{Status: "refused: sha256 mismatch"}
	}
	events, err := readEventLog(body)
	if err != nil {
		return delivery{Status: "refused: " + err.Error()}
	}
	text, has, err := lastAssistantText(events)
	if err != nil {
		return delivery{Status: "unreadable: " + err.Error()}
	}
	return delivery{
		Status:   fmt.Sprintf("verified sha256=%s bytes=%d", got, len(body)),
		Verified: true,
		Text:     text,
		HasText:  has,
	}
}

// readEventLog walks every member before returning the event log, so an unsafe
// member anywhere in the archive rejects the whole artifact. Only the log is kept;
// nothing is written to disk.
func readEventLog(tgz []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	var (
		entries int
		total   int64
		events  []byte
		found   bool
	)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tar: %w", err)
		}
		entries++
		if entries > maxEntries {
			return nil, fmt.Errorf("more than %d entries", maxEntries)
		}
		if err := checkMember(h); err != nil {
			return nil, err
		}
		total += h.Size
		if total > maxTotalBytes {
			return nil, fmt.Errorf("declared size exceeds %d bytes", maxTotalBytes)
		}
		if h.Typeflag == tar.TypeReg && h.Name == eventLogName {
			if events, err = io.ReadAll(tr); err != nil {
				return nil, fmt.Errorf("read %s: %w", h.Name, err)
			}
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("%s missing", eventLogName)
	}
	return events, nil
}

// checkMember accepts only regular files and directories with clean relative names.
func checkMember(h *tar.Header) error {
	switch h.Typeflag {
	case tar.TypeReg:
		if h.Size > maxMemberBytes {
			return fmt.Errorf("member %q exceeds %d bytes", h.Name, maxMemberBytes)
		}
	case tar.TypeDir:
	default:
		return fmt.Errorf("member %q has disallowed type %q", h.Name, h.Typeflag)
	}
	name := strings.TrimSuffix(h.Name, "/")
	if strings.ContainsRune(name, '\\') {
		return fmt.Errorf("member %q is not a clean relative path", h.Name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("member %q is not a clean relative path", h.Name)
		}
	}
	return nil
}

// lastAssistantText returns the text of the final assistant message_end event in the
// Pi JSON stream. Only assistant content is decoded as parts: user and tool-result
// content may be a plain string.
func lastAssistantText(events []byte) (string, bool, error) {
	type part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type event struct {
		Type    string `json:"type"`
		Message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	dec := json.NewDecoder(bytes.NewReader(events))
	text := ""
	for {
		var ev event
		err := dec.Decode(&ev)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false, fmt.Errorf("event log: %w", err)
		}
		if ev.Type != "message_end" || ev.Message.Role != "assistant" {
			continue
		}
		var parts []part
		if err := json.Unmarshal(ev.Message.Content, &parts); err != nil {
			return "", false, fmt.Errorf("assistant content: %w", err)
		}
		text = ""
		for _, p := range parts {
			if p.Type == "text" {
				text += p.Text
			}
		}
	}
	return text, text != "", nil
}
