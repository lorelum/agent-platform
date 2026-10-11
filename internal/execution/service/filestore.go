package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"
)

// Kind 区分同一 execution 下的两类落盘文件。
type Kind string

const (
	KindInput    Kind = "inputs"
	KindArtifact Kind = "artifacts"
)

// ErrTooLarge 写入内容超过调用方给定的上限；已写入的部分已删除。
var ErrTooLarge = errors.New("execution file exceeds size limit")

// FileStore 把输入包与产物存放在 CP 挂载的独立卷上：<root>/<kind>/<id>.tgz。
// 通过 os.Root 访问，名称只来自受理时生成的 execution ID。
type FileStore struct{ root *os.Root }

func OpenFileStore(dir string) (*FileStore, error) {
	for _, k := range []Kind{KindInput, KindArtifact} {
		if err := os.MkdirAll(dir+"/"+string(k), 0o750); err != nil {
			return nil, fmt.Errorf("create execution store dir: %w", err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open execution store: %w", err)
	}
	return &FileStore{root: root}, nil
}

func (f *FileStore) Close() error { return f.root.Close() }

func name(kind Kind, id string) string { return string(kind) + "/" + id + ".tgz" }

// Put 以独占创建写入并返回字节数与 SHA-256；任何失败（含超限）都删除本次创建的文件。
// 独占创建使并发写同一 ID 的失败方不会碰到胜出方的文件。
func (f *FileStore) Put(kind Kind, id string, r io.Reader, max int64) (n int64, sum string, err error) {
	file, err := f.root.OpenFile(name(kind, id), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return 0, "", fmt.Errorf("create %s file: %w", kind, err)
	}
	h := sha256.New()
	n, err = io.Copy(io.MultiWriter(file, h), io.LimitReader(r, max+1))
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > max {
		err = ErrTooLarge
	}
	if err != nil {
		_ = f.root.Remove(name(kind, id))
		return 0, "", fmt.Errorf("write %s file: %w", kind, err)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func (f *FileStore) Open(kind Kind, id string) (*os.File, error) {
	return f.root.Open(name(kind, id))
}

// Delete 删除文件；文件已不存在视为成功。
func (f *FileStore) Delete(kind Kind, id string) error {
	if err := f.root.Remove(name(kind, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete %s file: %w", kind, err)
	}
	return nil
}

// FileEntry 是目录里的一个文件：ID 为去掉 .tgz 后缀的名称。
type FileEntry struct {
	ID      string
	ModTime time.Time
}

// List 列出某类文件，用于回收没有 DB 引用的残留。
func (f *FileStore) List(kind Kind) ([]FileEntry, error) {
	entries, err := fs.ReadDir(f.root.FS(), string(kind))
	if err != nil {
		return nil, fmt.Errorf("list %s files: %w", kind, err)
	}
	var out []FileEntry
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".tgz")
		if !ok || e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // 列举与读取之间被删除
		}
		out = append(out, FileEntry{ID: id, ModTime: info.ModTime()})
	}
	return out, nil
}
