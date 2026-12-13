// ============================================================================
// SECURITY REVIEW SCOPE — 以 root 解析不可信输入（ADR 0020「收集器以 root 运行」）
//
// 本文件是 collector 里唯一遍历、解析任务写下的文件系统内容的代码：collectBundle
// 及其辅助函数。任务（不可信）可在任务 UID 的目录里放任意文件名、符号链接、FIFO、
// 巨型文件、会变化的文件；本文件以 root + DAC_OVERRIDE 读取它们。审查要点：
//
//  1. 所有文件系统访问都经 os.Root（不会越出 root），符号链接一律拒绝而非跟随；
//  2. 目录与文件都用 O_NOFOLLOW 打开，打开后用 fstat 复核类型、大小与 inode
//     （与 lstat 的结果 SameFile），防 lstat→open 之间的替换竞态；
//  3. 任何违规都整体失败（422），不截断、不静默跳过：符号链接、FIFO/设备/套接字、
//     超大文件、总量/条目数超限、读取失败（含权限）、读取期间大小或文件被替换；
//  4. 先校验大小限额再读内容；读取量精确等于 fstat 大小，多出一个字节即视为变化；
//  5. 输出（tar）名称来自校验过的相对路径，不含任何来自文件系统的头字段（属主、
//     mtime、mode 都由本代码固定），不会把任务可控元数据带进 bundle。
//
// 改动本文件须重新做专门审查。
// ============================================================================

package pod

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

// manifestName 是 bundle 内清单文件名；候选路径都在声明目录之下，不会与之冲突。
const manifestName = "MANIFEST.json"

// collectHooks 仅供测试在 lstat→open→read 的各个窗口里制造竞态。
type collectHooks struct {
	beforeOpen func(rel string)
	afterOpen  func(rel string)
	afterRead  func(rel string)
}

type collected struct {
	bundle []byte
	files  []protocol.ManifestEntry
}

type collectWalker struct {
	root    *os.Root
	lim     CollectLimits
	exclude []string
	hooks   collectHooks

	tw      *tar.Writer
	entries int
	total   int64
	files   []protocol.ManifestEntry
}

// collectBundle 遍历声明的候选目录，生成清单与单个 tar.gz。dirs 与 exclude 须已通过
// validateRel。
func collectBundle(root *os.Root, dirs, exclude []string, lim CollectLimits, hooks collectHooks) (*collected, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := &collectWalker{root: root, lim: lim, exclude: exclude, hooks: hooks, tw: tar.NewWriter(gz)}

	for _, d := range dirs {
		if err := w.checkAncestors(d); err != nil {
			return nil, err
		}
		li, err := root.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			continue // 任务可能没创建该目录（如无 session）
		}
		if err != nil {
			return nil, classifyFSError(d, err)
		}
		if err := w.visitDir(d, li); err != nil {
			return nil, err
		}
	}

	manifest, err := json.Marshal(w.files)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	if err := w.writeHeader(&tar.Header{Name: manifestName, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifest))}); err != nil {
		return nil, err
	}
	if _, err := w.tw.Write(manifest); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	if err := w.tw.Close(); err != nil {
		return nil, fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close gzip: %w", err)
	}
	return &collected{bundle: buf.Bytes(), files: w.files}, nil
}

func (w *collectWalker) excluded(rel string) bool {
	for _, e := range w.exclude {
		if rel == e || strings.HasPrefix(rel, e+"/") {
			return true
		}
	}
	return false
}

// writeHeader 写固定元数据的 tar 头：mtime 与属主恒定，bundle 因而可复现。
func (w *collectWalker) writeHeader(h *tar.Header) error {
	h.ModTime = time.Unix(0, 0)
	h.Uid, h.Gid = 0, 0
	h.Format = tar.FormatPAX
	if err := w.tw.WriteHeader(h); err != nil {
		return fmt.Errorf("write tar header %q: %w", h.Name, err)
	}
	return nil
}

// visitEntry 对一个已 lstat 的条目分类：目录递归，常规文件读取，其余整体拒绝。
func (w *collectWalker) visitEntry(rel string, li fs.FileInfo) error {
	if w.excluded(rel) {
		return nil
	}
	mode := li.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		return reject422(protocol.CodeSymlink, rel, "symbolic links are not allowed")
	case mode.IsDir():
		return w.visitDir(rel, li)
	case mode.IsRegular():
		return w.visitFile(rel, li)
	default:
		return reject422(protocol.CodeSpecialFile, rel, "special file (%s) is not allowed", mode.Type())
	}
}

func (w *collectWalker) countEntry(rel string) error {
	w.entries++
	if w.entries > w.lim.MaxEntries {
		return reject422(protocol.CodeTooManyFiles, rel, "more than %d entries", w.lim.MaxEntries)
	}
	return nil
}

func (w *collectWalker) visitDir(rel string, li fs.FileInfo) error {
	if li.Mode()&fs.ModeSymlink != 0 {
		return reject422(protocol.CodeSymlink, rel, "symbolic links are not allowed")
	}
	if !li.IsDir() {
		return reject422(protocol.CodeSpecialFile, rel, "declared directory is not a directory")
	}
	if err := w.countEntry(rel); err != nil {
		return err
	}
	if w.hooks.beforeOpen != nil {
		w.hooks.beforeOpen(rel)
	}
	d, err := w.root.OpenFile(rel, os.O_RDONLY|oNoFollow|oDirectory, 0)
	if err != nil {
		return w.openError(rel, li, err)
	}
	defer d.Close()
	di, err := d.Stat()
	if err != nil {
		return classifyFSError(rel, err)
	}
	if !di.IsDir() || !os.SameFile(li, di) {
		return reject422(protocol.CodeChanged, rel, "directory was replaced during collection")
	}
	// 每个保留的子条目占一个名额。被排除的名字不计入预算（它们不进入 bundle），
	// 因此分批读取并只累计保留项，超出预算即拒绝。
	budget := w.lim.MaxEntries - w.entries
	var names []string
	for {
		batch, err := d.Readdirnames(256)
		for _, name := range batch {
			if w.excluded(rel + "/" + name) {
				continue
			}
			names = append(names, name)
			if len(names) > budget {
				return reject422(protocol.CodeTooManyFiles, rel, "more than %d entries", w.lim.MaxEntries)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return classifyFSError(rel, err)
		}
	}
	sort.Strings(names)

	if err := w.writeHeader(&tar.Header{Name: rel + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	for _, name := range names {
		child := rel + "/" + name
		ci, err := w.root.Lstat(child)
		if err != nil {
			return classifyFSError(child, err)
		}
		if err := w.visitEntry(child, ci); err != nil {
			return err
		}
	}
	return nil
}

func (w *collectWalker) visitFile(rel string, li fs.FileInfo) error {
	if err := w.countEntry(rel); err != nil {
		return err
	}
	size := li.Size()
	if size > w.lim.MaxFileBytes {
		return reject422(protocol.CodeFileTooLarge, rel, "size %d exceeds per-file limit %d", size, w.lim.MaxFileBytes)
	}
	if w.total+size > w.lim.MaxTotal {
		return reject422(protocol.CodeTotalTooLarge, rel, "total size would exceed %d", w.lim.MaxTotal)
	}

	if w.hooks.beforeOpen != nil {
		w.hooks.beforeOpen(rel)
	}
	// O_NONBLOCK：若被换成 FIFO，open 不会阻塞，随后的类型复核会拒绝它。
	f, err := w.root.OpenFile(rel, os.O_RDONLY|oNoFollow|oNonblock, 0)
	if err != nil {
		return w.openError(rel, li, err)
	}
	defer f.Close()
	if w.hooks.afterOpen != nil {
		w.hooks.afterOpen(rel)
	}

	fi, err := f.Stat()
	if err != nil {
		return classifyFSError(rel, err)
	}
	if !fi.Mode().IsRegular() || fi.Size() != size || !os.SameFile(li, fi) {
		return reject422(protocol.CodeChanged, rel, "file was replaced or resized between stat and open")
	}

	mode := int64(0o644)
	if li.Mode()&0o111 != 0 {
		mode = 0o755 // 只保留是否可执行；属主与 setuid/setgid 等特殊位不带出
	}
	if err := w.writeHeader(&tar.Header{Name: rel, Typeflag: tar.TypeReg, Mode: mode, Size: size}); err != nil {
		return err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(w.tw, sum), io.LimitReader(f, size))
	if err != nil {
		return classifyFSError(rel, err)
	}
	if n != size {
		return reject422(protocol.CodeChanged, rel, "file shrank during read: read %d of %d bytes", n, size)
	}
	if w.hooks.afterRead != nil {
		w.hooks.afterRead(rel)
	}
	var extra [1]byte
	if k, _ := f.Read(extra[:]); k > 0 {
		return reject422(protocol.CodeChanged, rel, "file grew during read")
	}
	if fi2, err := f.Stat(); err != nil {
		return classifyFSError(rel, err)
	} else if fi2.Size() != size {
		return reject422(protocol.CodeChanged, rel, "file size changed during read: %d -> %d", size, fi2.Size())
	}

	w.total += size
	w.files = append(w.files, protocol.ManifestEntry{Path: rel, Size: size, SHA256: hex.EncodeToString(sum.Sum(nil))})
	return nil
}

// classifyFSError 把文件系统错误映射成可区分的整体拒绝：权限与读取失败 → unreadable，
// O_NOFOLLOW 遇到符号链接（ELOOP）或 ENOTDIR → 被替换。
func classifyFSError(rel string, err error) error {
	switch {
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
		return reject422(protocol.CodeChanged, rel, "path was replaced during collection: %v", err)
	case errors.Is(err, fs.ErrNotExist):
		return reject422(protocol.CodeChanged, rel, "path disappeared during collection: %v", err)
	case errors.Is(err, fs.ErrPermission):
		return reject422(protocol.CodeUnreadable, rel, "permission denied: %v", err)
	default:
		return reject422(protocol.CodeUnreadable, rel, "read failed: %v", err)
	}
}

// openError 分类 open 失败。os.Root 不会越出 root：若路径在 lstat 之后被换成指向
// root 外（或 root 内）的符号链接，open 会以“path escapes”之类错误失败，而不是
// ELOOP。这里用 lstat 复核：同一路径现在已不是当初的那个 inode → 被替换（changed），
// 而不是笼统的 unreadable。权限错误保持 unreadable。
func (w *collectWalker) openError(rel string, li fs.FileInfo, err error) error {
	if !errors.Is(err, fs.ErrPermission) {
		if cur, lerr := w.root.Lstat(rel); lerr == nil && (cur.Mode().Type() != li.Mode().Type() || !os.SameFile(li, cur)) {
			return reject422(protocol.CodeChanged, rel, "path was replaced during collection: %v", err)
		}
	}
	return classifyFSError(rel, err)
}

// checkAncestors 拒绝声明目录的任一上级是符号链接：os.Root 会跟随 root 内部的链接，
// 任务若把 workspace 换成指向 inputs 的链接，workspace/candidate 就会解析进输入卷。
func (w *collectWalker) checkAncestors(d string) error {
	parts := strings.Split(d, "/")
	for i := 1; i < len(parts); i++ {
		p := strings.Join(parts[:i], "/")
		fi, err := w.root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return classifyFSError(p, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return reject422(protocol.CodeSymlink, p, "ancestor of a declared directory is a symbolic link")
		}
	}
	return nil
}
