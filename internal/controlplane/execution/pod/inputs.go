package pod

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

// inputTopDirs 是输入包允许的顶层目录：workspace、session 与只读输入卷。
var inputTopDirs = map[string]bool{"workspace": true, "session": true, "inputs": true}

// 路径长度与深度上限。kinds 表为每个前缀建键，内存随名长×深度增长（实测 178 字节 tgz 分配 69MB），
// 因此限定单条名长与分量数，使总开销有界：最坏约 MaxEntries×maxEntryDepth 个键、每键 ≤ maxEntryNameBytes。
const (
	maxEntryNameBytes = 512
	maxEntryDepth     = 32
)

// Inputs 是 init 容器 `inputs`：接收一个已验签的 tar.gz，校验后解包，随即退出。
type Inputs struct {
	cfg  InputsConfig
	log  *slog.Logger
	root *os.Root

	mu       sync.Mutex
	received bool
	done     chan struct{}
}

// NewInputs 打开 root 并创建 Inputs。
func NewInputs(cfg InputsConfig, log *slog.Logger) (*Inputs, error) {
	if len(cfg.Key) < minKeyBytes {
		return nil, fmt.Errorf("inputs key must be at least %d bytes", minKeyBytes)
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", cfg.Root, err)
	}
	return &Inputs{cfg: cfg, log: log, root: root, done: make(chan struct{})}, nil
}

// Close 释放 root 句柄。
func (in *Inputs) Close() error { return in.root.Close() }

// Server 返回签名 HTTP 入口。
func (in *Inputs) Server() *protocol.Server {
	return &protocol.Server{Key: in.cfg.Key, Routes: map[string]protocol.Route{
		protocol.PathInputs: {MaxBody: in.cfg.Limits.MaxArchiveBytes, Handle: in.handleInputs},
	}}
}

// Serve 在 ln 上服务，输入成功解包后返回 nil（进程随之退出，任务容器才会启动）。
func (in *Inputs) Serve(ctx context.Context, ln net.Listener) error {
	return serveUntil(ctx, in.Server(), ln, in.done)
}

func (in *Inputs) handleInputs(_ *http.Request, body []byte) protocol.Result {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.received {
		return protocol.ErrResult(http.StatusConflict, protocol.CodeInputsReceived, "inputs already received", nil)
	}
	resp, err := ExtractInputs(in.root, body, in.cfg.Limits)
	if err != nil {
		var rej *RejectError
		if errors.As(err, &rej) {
			in.log.Warn("inputs rejected", "code", rej.Code, "path", rej.Path, "msg", rej.Msg, "archive_bytes", len(body))
			return rej.result()
		}
		in.log.Error("inputs failed", "err", err, "archive_bytes", len(body))
		return protocol.ErrResult(http.StatusInternalServerError, protocol.CodeInternal, err.Error(), nil)
	}
	in.received = true
	in.log.Info("inputs extracted", "entries", resp.Entries, "bytes", resp.Bytes, "archive_bytes", len(body))
	close(in.done)
	return protocol.JSONResult(http.StatusOK, resp)
}

// ValidateInputs validates without writing and visits regular files in the archive.
// A visit does not imply acceptance until the complete archive has been checked.
func ValidateInputs(tgz []byte, lim InputLimits, visitFile func(string)) error {
	return scanArchive(tgz, lim, func(e archiveEntry) error {
		if !e.dir {
			visitFile(e.name)
		}
		return nil
	})
}

// ExtractInputs 校验并解包 tgz 到 root。
//
// 两遍：第一遍只校验（路径、类型、数量、大小、冲突），任何违规都在写入前整体拒绝；
// 第二遍写入，写入过程失败（如卷满）则回滚本次创建的全部文件与目录。因此无论哪种
// 失败，root 下都没有本次请求的残留。仅接受常规文件与目录；链接、设备、FIFO 拒绝。
func ExtractInputs(root *os.Root, tgz []byte, lim InputLimits) (protocol.InputsResponse, error) {
	var stats protocol.InputsResponse
	if err := scanArchive(tgz, lim, func(e archiveEntry) error {
		stats.Entries++
		if !e.dir {
			stats.Bytes += e.size
		}
		return nil // 第一遍不读正文
	}); err != nil {
		return protocol.InputsResponse{}, err
	}

	w := &extractor{root: root}
	if err := scanArchive(tgz, lim, w.write); err != nil {
		rollbackErr := w.rollback()
		var rej *RejectError
		if errors.As(err, &rej) {
			// 第二遍不应出现校验类拒绝（同一份字节），出现即内部不一致。
			err = fmt.Errorf("archive validated but rejected on write pass: %w", err)
		}
		return protocol.InputsResponse{}, writeFailure(err, rollbackErr)
	}
	return stats, nil
}

func writeFailure(err, rollbackErr error) error {
	e := &RejectError{Status: http.StatusInternalServerError, Code: protocol.CodeWriteFailed, Msg: err.Error()}
	if rollbackErr != nil {
		e.Msg += "; rollback incomplete: " + rollbackErr.Error()
	}
	return e
}

type archiveEntry struct {
	name string // 规范化相对路径，无结尾 "/"
	dir  bool
	size int64
	mode fs.FileMode
	body io.Reader // 仅常规文件；回调可不读，scanArchive 会跳过
}

// scanArchive 逐条校验并回调 fn。fn 返回的错误原样返回。
func scanArchive(tgz []byte, lim InputLimits, fn func(archiveEntry) error) error {
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return reject422(protocol.CodeBadArchive, "", "gzip: %v", err)
	}
	defer gz.Close()
	// Count bytes fed to tar, including extension headers hidden by Next.
	budget, err := expandedArchiveBudget(lim)
	if err != nil {
		return err
	}
	expanded := &io.LimitedReader{R: gz, N: budget + 1}
	tr := tar.NewReader(expanded)
	archiveError := func(err error) error {
		if expanded.N == 0 {
			return reject422(protocol.CodeExpandedTooBig, "", "expanded archive exceeds %d bytes", budget)
		}
		if err != nil {
			return reject422(protocol.CodeBadArchive, "", "tar/gzip: %v", err)
		}
		return nil
	}

	kinds := map[string]byte{} // name → 'f' | 'd'（含隐式父目录）
	var entries int
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			_, err = io.Copy(io.Discard, expanded)
			return archiveError(err)
		}
		if err != nil {
			return archiveError(err)
		}

		var isDir bool
		switch h.Typeflag {
		case tar.TypeReg:
		case tar.TypeDir:
			isDir = true
		case tar.TypeSymlink, tar.TypeLink:
			return reject422(protocol.CodeLinkEntry, h.Name, "link entries are not allowed")
		default:
			return reject422(protocol.CodeEntryType, h.Name, "entry type %q is not allowed", h.Typeflag)
		}

		name, err := checkEntryName(h.Name, isDir)
		if err != nil {
			return err
		}

		entries++
		if entries > lim.MaxEntries {
			return reject422(protocol.CodeTooManyEntries, "", "more than %d entries", lim.MaxEntries)
		}
		if err := recordKind(kinds, name, isDir); err != nil {
			return err
		}

		e := archiveEntry{name: name, dir: isDir}
		if !isDir {
			if h.Size < 0 || h.Size > lim.MaxFileBytes {
				return reject422(protocol.CodeEntryTooLarge, name, "size %d exceeds per-file limit %d", h.Size, lim.MaxFileBytes)
			}
			total += h.Size
			if total > lim.MaxTotalBytes {
				return reject422(protocol.CodeExpandedTooBig, name, "total expanded size exceeds %d", lim.MaxTotalBytes)
			}
			e.size = h.Size
			e.body = io.LimitReader(tr, h.Size)
			e.mode = 0o644
			if h.Mode&0o111 != 0 {
				e.mode = 0o755
			}
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}

// checkEntryName 规范化并校验条目名；拒绝绝对路径、"."/".."/空分量、NUL，以及不在白名单内的
// 顶层目录。不使用 filepath.Clean，以免把 a/../b 洗成 b。
func checkEntryName(raw string, isDir bool) (string, error) {
	name := raw
	if isDir {
		name = strings.TrimSuffix(name, "/")
	}
	if err := validateRel(name); err != nil {
		return "", reject422(protocol.CodePathEscape, raw, "%v", err)
	}
	if len(name) > maxEntryNameBytes {
		return "", reject422(protocol.CodePathTooLong, raw, "name is %d bytes, limit %d", len(name), maxEntryNameBytes)
	}
	if depth := strings.Count(name, "/") + 1; depth > maxEntryDepth {
		return "", reject422(protocol.CodePathTooDeep, raw, "depth %d, limit %d", depth, maxEntryDepth)
	}
	top, _, _ := strings.Cut(name, "/")
	if !inputTopDirs[top] {
		return "", reject422(protocol.CodeTopDirNotAllow, name, "top-level directory %q is not allowed", top)
	}
	return name, nil
}

// recordKind 登记条目并拒绝重复，以及文件与目录的路径冲突（含隐式父目录）。
func recordKind(kinds map[string]byte, name string, isDir bool) error {
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		anc := strings.Join(parts[:i], "/")
		switch kinds[anc] {
		case 'f':
			return reject422(protocol.CodeDuplicatePath, name, "parent %q is a file", anc)
		case 0:
			kinds[anc] = 'd'
		}
	}
	prev := kinds[name]
	switch {
	case isDir && prev != 'f':
		kinds[name] = 'd' // 重复目录条目无害
	case isDir:
		return reject422(protocol.CodeDuplicatePath, name, "directory conflicts with file")
	case prev != 0:
		return reject422(protocol.CodeDuplicatePath, name, "duplicate or conflicting path")
	default:
		kinds[name] = 'f'
	}
	return nil
}

// extractor 在 os.Root 内写入（Root 阻止经符号链接逃逸），并记录本次创建的路径以便回滚。
type extractor struct {
	root         *os.Root
	createdFiles []string
	createdDirs  []string
}

func (x *extractor) write(e archiveEntry) error {
	if e.dir {
		return x.mkdirAll(e.name)
	}
	if i := strings.LastIndexByte(e.name, '/'); i > 0 {
		if err := x.mkdirAll(e.name[:i]); err != nil {
			return err
		}
	}
	f, err := x.root.OpenFile(e.name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, e.mode)
	if err != nil {
		return err
	}
	x.createdFiles = append(x.createdFiles, e.name)
	if _, err := io.Copy(f, e.body); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", e.name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", e.name, err)
	}
	return nil
}

func (x *extractor) mkdirAll(dir string) error {
	parts := strings.Split(dir, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := x.root.Lstat(p)
		switch {
		case err == nil:
			if !fi.IsDir() {
				return fmt.Errorf("%s exists and is not a directory", p)
			}
			continue
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if err := x.root.Mkdir(p, 0o755); err != nil {
			return err
		}
		x.createdDirs = append(x.createdDirs, p)
	}
	return nil
}

// rollback 删除本次创建的文件与目录（目录按创建逆序，子先于父）。
func (x *extractor) rollback() error {
	var errs []error
	for i := len(x.createdFiles) - 1; i >= 0; i-- {
		if err := x.root.Remove(x.createdFiles[i]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	for i := len(x.createdDirs) - 1; i >= 0; i-- {
		if err := x.root.Remove(x.createdDirs[i]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Allow bounded tar headers/padding in addition to file contents. This also
// bounds repeated PAX/GNU records, rather than only the logical file sizes.
func expandedArchiveBudget(lim InputLimits) (int64, error) {
	const overheadPerEntry = 4096
	if lim.MaxEntries <= 0 || lim.MaxTotalBytes <= 0 || lim.MaxTotalBytes > math.MaxInt64-1025 || int64(lim.MaxEntries) > (math.MaxInt64-1025-lim.MaxTotalBytes)/overheadPerEntry {
		return 0, fmt.Errorf("input archive limits are invalid or overflow")
	}
	return lim.MaxTotalBytes + int64(lim.MaxEntries)*overheadPerEntry + 1024, nil
}
