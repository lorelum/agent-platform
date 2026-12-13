package pod

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type tent struct {
	name string
	typ  byte
	body string
	mode int64
	link string
}

func f(name, body string) tent { return tent{name: name, typ: tar.TypeReg, body: body} }
func d(name string) tent       { return tent{name: name, typ: tar.TypeDir} }

func buildTgz(t *testing.T, ents ...tent) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Linkname: e.link}
		if e.mode != 0 {
			h.Mode = e.mode
		}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func openTestRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, dir
}

func listAll(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

var smallLimits = InputLimits{MaxArchiveBytes: 1 << 20, MaxEntries: 8, MaxFileBytes: 64, MaxTotalBytes: 100}

func wantRejectCode(t *testing.T, err error, status int, code string) {
	t.Helper()
	var rej *RejectError
	if !errors.As(err, &rej) {
		t.Fatalf("err = %v, want *RejectError %d/%s", err, status, code)
	}
	if rej.Status != status || rej.Code != code {
		t.Fatalf("reject = %d/%s (%s), want %d/%s", rej.Status, rej.Code, rej.Msg, status, code)
	}
}

func TestExtractInputsOK(t *testing.T) {
	root, dir := openTestRoot(t)
	tgz := buildTgz(t,
		d("workspace/"),
		f("workspace/src/main.go", "package main"),
		tent{name: "workspace/run.sh", typ: tar.TypeReg, body: "#!/bin/sh", mode: 0o755},
		f("session/s.jsonl", "{}"),
		f("inputs/prompt.md", "hi"),
	)
	resp, err := ExtractInputs(root, tgz, DefaultInputLimits)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Entries != 5 || resp.Bytes != int64(len("package main")+len("#!/bin/sh")+2+2) {
		t.Fatalf("resp = %+v", resp)
	}
	got, err := os.ReadFile(filepath.Join(dir, "workspace/src/main.go"))
	if err != nil || string(got) != "package main" {
		t.Fatalf("content = %q, %v", got, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "workspace/run.sh")); fi == nil || (fi.Mode().Perm()&0o111 == 0 && filepath.Separator == '/') {
		t.Fatalf("exec bit lost: %v", fi)
	}
}

func TestExtractInputsRejectsWithoutResidue(t *testing.T) {
	bigBody := strings.Repeat("x", 65)
	cases := []struct {
		name   string
		ents   []tent
		limits InputLimits
		code   string
	}{
		{"parent traversal", []tent{f("workspace/../../etc/passwd", "x")}, smallLimits, protocol.CodePathEscape},
		{"leading traversal", []tent{f("../workspace/x", "x")}, smallLimits, protocol.CodePathEscape},
		{"absolute", []tent{f("/etc/passwd", "x")}, smallLimits, protocol.CodePathEscape},
		{"dot component", []tent{f("workspace/./x", "x")}, smallLimits, protocol.CodePathEscape},
		{"empty component", []tent{f("workspace//x", "x")}, smallLimits, protocol.CodePathEscape},
		{"symlink entry", []tent{f("workspace/ok", "ok"), {name: "workspace/ln", typ: tar.TypeSymlink, link: "/etc"}}, smallLimits, protocol.CodeLinkEntry},
		{"hardlink entry", []tent{{name: "workspace/hl", typ: tar.TypeLink, link: "workspace/ok"}}, smallLimits, protocol.CodeLinkEntry},
		{"fifo entry", []tent{{name: "workspace/p", typ: tar.TypeFifo}}, smallLimits, protocol.CodeEntryType},
		{"char device", []tent{{name: "workspace/c", typ: tar.TypeChar}}, smallLimits, protocol.CodeEntryType},
		{"top dir not allowed", []tent{f("etc/x", "x")}, smallLimits, protocol.CodeTopDirNotAllow},
		{"duplicate file", []tent{f("workspace/a", "1"), f("workspace/a", "2")}, smallLimits, protocol.CodeDuplicatePath},
		{"file then child", []tent{f("workspace/a", "1"), f("workspace/a/b", "2")}, smallLimits, protocol.CodeDuplicatePath},
		{"child then file", []tent{f("workspace/a/b", "2"), f("workspace/a", "1")}, smallLimits, protocol.CodeDuplicatePath},
		{"too many entries", func() []tent {
			var e []tent
			for i := range 9 {
				e = append(e, f("workspace/f"+string(rune('a'+i)), "x"))
			}
			return e
		}(), smallLimits, protocol.CodeTooManyEntries},
		{"single file too large", []tent{f("workspace/ok", "ok"), f("workspace/big", bigBody)}, smallLimits, protocol.CodeEntryTooLarge},
		{"total too large", []tent{f("workspace/a", strings.Repeat("x", 60)), f("workspace/b", strings.Repeat("x", 60))}, smallLimits, protocol.CodeExpandedTooBig},
		// 路径长度与深度有界：路径前缀表的内存与名长×深度的平方相关（tgz 178 字节可至 69MB）。
		{"name too long", []tent{f("workspace/"+strings.Repeat("a", maxEntryNameBytes), "x")}, smallLimits, protocol.CodePathTooLong},
		{"too deep", []tent{f("workspace/"+strings.Repeat("d/", maxEntryDepth)+"x", "x")}, smallLimits, protocol.CodePathTooDeep},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, dir := openTestRoot(t)
			_, err := ExtractInputs(root, buildTgz(t, tc.ents...), tc.limits)
			wantRejectCode(t, err, 422, tc.code)
			if left := listAll(t, dir); len(left) != 0 {
				t.Fatalf("residue after rejection: %v", left)
			}
		})
	}
}

func TestExtractInputsRejectsMalformedArchive(t *testing.T) {
	root, dir := openTestRoot(t)
	_, err := ExtractInputs(root, []byte("not gzip"), smallLimits)
	wantRejectCode(t, err, 422, protocol.CodeBadArchive)

	// 不可压缩正文，截断落在文件内容中间。
	noise := make([]byte, 4000)
	for i := range noise {
		noise[i] = byte(i*i*31 + i*7 + i>>3)
	}
	good := buildTgz(t, f("workspace/a", string(noise)), f("workspace/b", string(noise)))
	_, err = ExtractInputs(root, good[:len(good)/2], DefaultInputLimits)
	wantRejectCode(t, err, 422, protocol.CodeBadArchive)
	if left := listAll(t, dir); len(left) != 0 {
		t.Fatalf("residue: %v", left)
	}
}

// 校验通过但写入阶段失败（这里用同名既有文件挡住子目录创建）：回滚本次创建的内容，
// 既有内容原样保留。
func TestExtractInputsRollsBackOnWriteFailure(t *testing.T) {
	root, dir := openTestRoot(t)
	if err := os.MkdirAll(filepath.Join(dir, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace/blocker"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	tgz := buildTgz(t,
		f("workspace/new/a.txt", "a"),
		f("session/s", "s"),
		f("workspace/blocker/child", "boom"),
	)
	_, err := ExtractInputs(root, tgz, DefaultInputLimits)
	wantRejectCode(t, err, 500, protocol.CodeWriteFailed)
	left := listAll(t, dir)
	if len(left) != 2 || left[0] != "workspace" || left[1] != "workspace/blocker" {
		t.Fatalf("after rollback: %v", left)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "workspace/blocker")); string(b) != "keep" {
		t.Fatalf("pre-existing file damaged: %q", b)
	}
}

func TestExtractInputsRefusesToOverwrite(t *testing.T) {
	root, dir := openTestRoot(t)
	if err := os.MkdirAll(filepath.Join(dir, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workspace/a"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractInputs(root, buildTgz(t, f("workspace/a", "new")), DefaultInputLimits); err == nil {
		t.Fatal("overwrote existing file")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "workspace/a")); string(b) != "old" {
		t.Fatalf("existing file modified: %q", b)
	}
}

func startInputs(t *testing.T, lim InputLimits) (*Inputs, string, string, <-chan error) {
	t.Helper()
	dir := t.TempDir()
	in, err := NewInputs(InputsConfig{Key: testKey, Root: dir, Limits: lim}, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- in.Serve(ctx, ln) }()
	return in, dir, "http://" + ln.Addr().String(), done
}

func TestInputsServeRejectsThenAcceptsThenExits(t *testing.T) {
	_, dir, url, done := startInputs(t, DefaultInputLimits)
	c := &protocol.Client{BaseURL: url, Key: testKey}

	_, err := c.Inputs(context.Background(), buildTgz(t, f("workspace/ok", "ok"), tent{name: "workspace/ln", typ: tar.TypeSymlink, link: "/"}))
	if !protocol.IsStatus(err, 422, protocol.CodeLinkEntry) {
		t.Fatalf("err = %v, want 422 link_entry", err)
	}
	if left := listAll(t, dir); len(left) != 0 {
		t.Fatalf("residue after rejected push: %v", left)
	}
	select {
	case err := <-done:
		t.Fatalf("inputs exited after a rejection: %v", err)
	default:
	}

	resp, err := c.Inputs(context.Background(), buildTgz(t, f("workspace/ok", "ok")))
	if err != nil || resp.Entries != 1 {
		t.Fatalf("Inputs = %+v, %v", resp, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("inputs did not exit after successful extraction")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "workspace/ok")); string(b) != "ok" {
		t.Fatalf("content = %q", b)
	}
}

func TestInputsServeRejectsOversizeAndUnsigned(t *testing.T) {
	_, dir, url, _ := startInputs(t, InputLimits{MaxArchiveBytes: 200, MaxEntries: 8, MaxFileBytes: 64, MaxTotalBytes: 100})
	c := &protocol.Client{BaseURL: url, Key: testKey}
	if _, err := c.Inputs(context.Background(), bytes.Repeat([]byte("z"), 201)); !protocol.IsStatus(err, http.StatusRequestEntityTooLarge, protocol.CodeBodyTooLarge) {
		t.Fatalf("err = %v, want 413", err)
	}
	// 未签名请求不得触达解包。
	req, _ := http.NewRequest(http.MethodPost, url+protocol.PathInputs, bytes.NewReader(buildTgz(t, f("workspace/evil", "x"))))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatal("unsigned inputs accepted")
	}
	if left := listAll(t, dir); len(left) != 0 {
		t.Fatalf("residue: %v", left)
	}
}
func wantStatus(t *testing.T, err error, status int, code string) {
	t.Helper()
	if !protocol.IsStatus(err, status, code) {
		t.Fatalf("err = %v, want HTTP %d %s", err, status, code)
	}
}

// 收集成功后 bundle 必须是合法 tar.gz，MANIFEST 与摘要自洽。
func readBundle(t *testing.T, data []byte) (map[string]string, []protocol.ManifestEntry) {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	var manifest []protocol.ManifestEntry
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		b, _ := io.ReadAll(tr)
		if h.Name == manifestName {
			if err := json.Unmarshal(b, &manifest); err != nil {
				t.Fatal(err)
			}
			continue
		}
		files[h.Name] = string(b)
	}
	return files, manifest
}
