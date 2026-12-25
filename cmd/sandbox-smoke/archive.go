package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type fixtureSpec struct {
	RunID         string
	InputText     string
	BinaryPayload []byte
	ReplacedText  string
}

const fixtureScript = "#!/bin/sh\nset -eu\necho \"script-ok:${1:-none}\"\n"

// buildFixtureTarGz constructs a deterministic tar.gz project containing:
// plain text, binary data, executable script, subdirectory, valid relative symlink,
// and an excluded directory to verify export exclude rules.
func buildFixtureTarGz(spec fixtureSpec) ([]byte, string, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	addDir := func(name string) error {
		return tw.WriteHeader(&tar.Header{
			Name:     name,
			Typeflag: tar.TypeDir,
			Mode:     0o755,
			ModTime:  now,
		})
	}
	addFile := func(name string, mode int64, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Typeflag: tar.TypeReg,
			Mode:     mode,
			Size:     int64(len(data)),
			ModTime:  now,
		}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	addSymlink := func(name, target string) error {
		return tw.WriteHeader(&tar.Header{
			Name:     name,
			Typeflag: tar.TypeSymlink,
			Linkname: target,
			Mode:     0o777,
			ModTime:  now,
		})
	}

	script := []byte(fixtureScript)
	if err := addFile("input.txt", 0o644, []byte(spec.InputText)); err != nil {
		return nil, "", err
	}
	if err := addFile("data.bin", 0o644, spec.BinaryPayload); err != nil {
		return nil, "", err
	}
	if err := addFile("run.sh", 0o755, script); err != nil {
		return nil, "", err
	}
	if err := addDir("sub"); err != nil {
		return nil, "", err
	}
	if err := addFile("sub/info.txt", 0o644, []byte("sub-info-"+spec.RunID+"\n")); err != nil {
		return nil, "", err
	}
	if err := addSymlink("link.txt", "input.txt"); err != nil {
		return nil, "", err
	}
	if err := addDir("ignored"); err != nil {
		return nil, "", err
	}
	if err := addFile("ignored/skip.txt", 0o644, []byte("must-be-excluded\n")); err != nil {
		return nil, "", err
	}
	if err := tw.Close(); err != nil {
		return nil, "", err
	}
	if err := gw.Close(); err != nil {
		return nil, "", err
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

// VerifiedExport holds inspected file contents from an untrusted export archive.
// Files are never executed; paths, modes, links, sizes, and digests are checked
// 1-to-1 against the manifest before accepting delivery.
type VerifiedExport struct {
	Files map[string][]byte
}

func verifyExportArchive(archivePath string, manifest SandboxExportManifest, maxUncompressed int64) (VerifiedExport, error) {
	out := VerifiedExport{Files: make(map[string][]byte)}
	if maxUncompressed <= 0 {
		maxUncompressed = 256 * 1024 * 1024
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return out, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return out, fmt.Errorf("open gzip reader: %w", err)
	}
	defer gr.Close()

	expected := make(map[string]SandboxExportManifestEntry, len(manifest.Entries))
	for _, e := range manifest.Entries {
		if err := validateSafeArchivePath(e.Path); err != nil {
			return out, fmt.Errorf("manifest unsafe path %q: %w", e.Path, err)
		}
		if _, dup := expected[e.Path]; dup {
			return out, fmt.Errorf("manifest duplicate entry %q", e.Path)
		}
		expected[e.Path] = e
	}

	tr := tar.NewReader(gr)
	seen := make(map[string]struct{}, len(manifest.Entries))
	symlinks := make(map[string]string)
	var totalUncompressed int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, fmt.Errorf("read tar header: %w", err)
		}
		cleanName := strings.TrimSuffix(hdr.Name, "/")
		if err := validateSafeArchivePath(cleanName); err != nil {
			return out, fmt.Errorf("archive unsafe path %q: %w", hdr.Name, err)
		}
		if _, dup := seen[cleanName]; dup {
			return out, fmt.Errorf("archive duplicate entry %q", cleanName)
		}
		seen[cleanName] = struct{}{}

		exp, ok := expected[cleanName]
		if !ok {
			return out, fmt.Errorf("archive contains unlisted entry %q", cleanName)
		}

		var kind string
		switch hdr.Typeflag {
		case tar.TypeDir:
			kind = "directory"
		case tar.TypeReg, tar.TypeRegA:
			kind = "file"
		case tar.TypeSymlink:
			kind = "symlink"
		default:
			return out, fmt.Errorf("archive entry %q has unsupported type %d", cleanName, hdr.Typeflag)
		}
		if kind != exp.Kind {
			return out, fmt.Errorf("entry %q kind=%s != manifest %s", cleanName, kind, exp.Kind)
		}

		actualMode := fmt.Sprintf("%04o", hdr.Mode&0o7777)
		if actualMode != exp.Mode {
			return out, fmt.Errorf("entry %q mode=%s != manifest %s", cleanName, actualMode, exp.Mode)
		}

		switch kind {
		case "file":
			if hdr.Size != exp.Size {
				return out, fmt.Errorf("entry %q size=%d != manifest %d", cleanName, hdr.Size, exp.Size)
			}
			totalUncompressed += hdr.Size
			if totalUncompressed > maxUncompressed {
				return out, fmt.Errorf("archive uncompressed size %d exceeds limit %d", totalUncompressed, maxUncompressed)
			}
			data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
			if err != nil {
				return out, fmt.Errorf("read entry %q: %w", cleanName, err)
			}
			if int64(len(data)) != hdr.Size {
				return out, fmt.Errorf("entry %q actual bytes=%d != header %d", cleanName, len(data), hdr.Size)
			}
			sum := sha256.Sum256(data)
			actualSHA := hex.EncodeToString(sum[:])
			if actualSHA != exp.SHA256 {
				return out, fmt.Errorf("entry %q sha256=%s != manifest %s", cleanName, actualSHA, exp.SHA256)
			}
			out.Files[cleanName] = data
		case "symlink":
			if hdr.Linkname != exp.LinkTarget {
				return out, fmt.Errorf("symlink %q target=%q != manifest %q", cleanName, hdr.Linkname, exp.LinkTarget)
			}
			if err := validateSafeRelativeSymlink(cleanName, hdr.Linkname); err != nil {
				return out, fmt.Errorf("symlink %q unsafe target %q: %w", cleanName, hdr.Linkname, err)
			}
			symlinks[cleanName] = hdr.Linkname
		}
	}

	// Verify gzip stream trailer (CRC32 + ISIZE) and reject trailing unexpected data.
	// Allow standard tar end-of-archive zero padding (up to 64 KiB of zero bytes)
	// before gzip EOF, then verify gr.Close() and no trailing bytes after gzip stream.
	var trailBuf [4096]byte
	var zeroTrail int64
	for {
		n, rerr := gr.Read(trailBuf[:])
		for i := 0; i < n; i++ {
			if trailBuf[i] != 0 {
				return out, errors.New("unexpected non-zero trailing data after tar EOF")
			}
		}
		zeroTrail += int64(n)
		if zeroTrail > 64*1024 {
			return out, errors.New("excessive trailing padding after tar EOF")
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return out, fmt.Errorf("verify gzip trailer: %w", rerr)
		}
	}
	if err := gr.Close(); err != nil {
		return out, fmt.Errorf("close gzip reader: %w", err)
	}
	var extra [1]byte
	if n, rerr := f.Read(extra[:]); n > 0 || (rerr != nil && !errors.Is(rerr, io.EOF)) {
		return out, errors.New("unexpected trailing bytes after gzip stream")
	}

	if len(seen) != len(expected) {
		return out, fmt.Errorf("archive entry count=%d != manifest %d", len(seen), len(expected))
	}
	if totalUncompressed != manifest.UncompressedBytes {
		return out, fmt.Errorf("archive uncompressedBytes=%d != manifest %d", totalUncompressed, manifest.UncompressedBytes)
	}
	if err := validateArchiveSymlinkGraph(seen, symlinks); err != nil {
		return out, err
	}
	return out, nil
}

// The manifest and archive can agree while both omit a required input.
func verifyFixture(got VerifiedExport, m SandboxExportManifest, spec fixtureSpec, marker string) error {
	want := map[string]string{
		"workspace/input.txt": spec.InputText, "workspace/data.bin": string(spec.BinaryPayload), "workspace/run.sh": fixtureScript,
		"workspace/sub/info.txt": "sub-info-" + spec.RunID + "\n", "workspace/round1.marker": marker + "\n",
		"workspace/replaced.txt": "modified-in-round2:" + marker + "\n",
		"workspace/result-1.txt": "round1-result:" + marker + "\n", "workspace/result-2.txt": "round2-result:" + marker + "\n",
	}
	for name, body := range want {
		if string(got.Files[name]) != body {
			return fmt.Errorf("missing or incorrect fixture file %s", name)
		}
	}
	for _, e := range m.Entries {
		switch e.Path {
		case "workspace", "workspace/sub":
			if e.Kind != "directory" {
				return errors.New("expected fixture directory")
			}
		case "workspace/link.txt":
			if e.Kind != "symlink" || e.LinkTarget != "input.txt" {
				return errors.New("incorrect fixture symlink")
			}
		case "workspace/run.sh":
			if e.Mode != "0755" {
				return errors.New("script permissions changed")
			}
		default:
			if _, ok := want[e.Path]; !ok {
				return fmt.Errorf("unexpected export path %q", e.Path)
			}
		}
	}
	if len(m.Entries) != len(want)+3 {
		return errors.New("missing fixture directory or symlink")
	}
	return nil
}

func validateSafeArchivePath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return errors.New("path must be relative POSIX without NUL or backslash")
	}
	parts := strings.Split(p, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("path contains empty or dot segment")
		}
	}
	return nil
}

func validateSafeRelativeSymlink(entryPath, target string) error {
	if target == "" || strings.HasPrefix(target, "/") || strings.Contains(target, "\\") || strings.ContainsRune(target, 0) {
		return errors.New("symlink target must be relative POSIX")
	}
	resolved := path.Clean(path.Join(path.Dir(entryPath), target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return errors.New("symlink escapes archive root")
	}
	return nil
}

// validateArchiveSymlinkGraph rejects:
//  1. Any archive entry placed beneath a symlink ancestor (path traversal on extraction);
//  2. Any symlink chain that escapes archive root when resolving intermediate symlinks
//     component-by-component or forms a cycle.
func validateArchiveSymlinkGraph(entries map[string]struct{}, symlinks map[string]string) error {
	if len(symlinks) == 0 {
		return nil
	}
	for entry := range entries {
		parts := strings.Split(entry, "/")
		for i := 1; i < len(parts); i++ {
			anc := strings.Join(parts[:i], "/")
			if _, isLink := symlinks[anc]; isLink {
				return fmt.Errorf("archive entry %q lies beneath symlink %q", entry, anc)
			}
		}
	}
	for linkPath := range symlinks {
		if err := resolveSymlinkWithinRoot(linkPath, symlinks); err != nil {
			return fmt.Errorf("symlink %q unsafe graph: %w", linkPath, err)
		}
	}
	return nil
}

func resolveSymlinkWithinRoot(startPath string, symlinks map[string]string) error {
	const maxHops = 16
	baseDir := path.Dir(startPath)
	if baseDir == "." {
		baseDir = ""
	}
	remaining := strings.Split(symlinks[startPath], "/")
	var stack []string
	if baseDir != "" {
		stack = strings.Split(baseDir, "/")
	}
	hops := 0
	for len(remaining) > 0 {
		seg := remaining[0]
		remaining = remaining[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return errors.New("escapes archive root")
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, seg)
			cur := strings.Join(stack, "/")
			if target, isLink := symlinks[cur]; isLink {
				hops++
				if hops > maxHops {
					return errors.New("symlink cycle or excessive indirection")
				}
				if strings.HasPrefix(target, "/") || strings.Contains(target, "\\") || strings.ContainsRune(target, 0) {
					return errors.New("absolute or invalid symlink target in chain")
				}
				stack = stack[:len(stack)-1]
				remaining = append(strings.Split(target, "/"), remaining...)
			}
		}
	}
	return nil
}

// DiskCommitter encapsulates atomic file writes so tests can inject local disk failure.
type DiskCommitter interface {
	WriteAtomic(dstPath string, data []byte) error
	CommitFile(tmpSrc, dstPath string) error
}

type OSDiskCommitter struct{}

func (OSDiskCommitter) WriteAtomic(dstPath string, data []byte) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (OSDiskCommitter) CommitFile(tmpSrc, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		_ = os.Remove(tmpSrc)
		return err
	}
	if err := os.Rename(tmpSrc, dstPath); err != nil {
		_ = os.Remove(tmpSrc)
		return err
	}
	return nil
}
