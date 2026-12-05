package workerbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	workspaceEntriesEndpoint = "/v1/workspace/entries"
	workspaceFileEndpoint    = "/v1/workspace/file"
	workspaceDirEndpoint     = "/v1/workspace/directory"
	maxWorkspaceRequests     = 2
	maxWorkspaceEntries      = 512
	maxWorkspaceFileBytes    = 1 << 20
	workspaceReadChunk       = 32 << 10
)

var (
	errWorkspacePath  = errors.New("invalid workspace path")
	errWorkspaceLimit = errors.New("workspace read limit exceeded")
	errWorkspaceIO    = errors.New("workspace I/O failed")
)

type workspaceEntry struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	ModifiedAt string `json:"modifiedAt"`
}

func (b *bridge) serveWorkspace(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	isFile := r.URL.Path == workspaceFileEndpoint
	isDirectory := r.URL.Path == workspaceDirEndpoint
	createDirectory := isDirectory && r.Method == http.MethodPost
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["podUid"]) != 1 || q.Get("podUid") == "" || len(q["cwd"]) != 1 || len(q["path"]) > 1 {
		workspaceError(w, errWorkspacePath)
		return
	}
	if q.Get("podUid") != b.uid {
		http.Error(w, "worker target mismatch", http.StatusConflict)
		return
	}
	name := q.Get("name")
	if isDirectory && (len(q["path"]) != 0 ||
		(!createDirectory && len(q["name"]) != 0) ||
		(createDirectory && (len(q["name"]) != 1 || name == "" || name == "." ||
			strings.ContainsRune(name, '/') || !validWorkspacePath(name)))) {
		workspaceError(w, errWorkspacePath)
		return
	}
	rel, err := workspaceTarget(q.Get("cwd"), q.Get("path"), isFile)
	if err != nil {
		workspaceError(w, err)
		return
	}
	limit := int64(maxWorkspaceFileBytes)
	if values, ok := q["maxBytes"]; ok {
		parsed, err := strconv.ParseUint(q.Get("maxBytes"), 10, 32)
		if !isFile || len(values) != 1 || err != nil || parsed == 0 || parsed > maxWorkspaceFileBytes {
			http.Error(w, "invalid workspace byte limit", http.StatusBadRequest)
			return
		}
		limit = int64(parsed)
	}
	if b.ctx.Err() != nil {
		workspaceError(w, context.Canceled)
		return
	}
	select {
	case b.workspaceSlots <- struct{}{}:
		defer func() { <-b.workspaceSlots }()
	default:
		http.Error(w, "workspace reads at capacity", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), startLimit)
	defer cancel()
	stopShutdown := context.AfterFunc(b.ctx, cancel)
	defer stopShutdown()

	var file *os.File
	var info os.FileInfo
	var entries []workspaceEntry
	if err = ctx.Err(); err == nil {
		switch {
		case isDirectory:
			var dir *os.File
			dir, err = openWorkspacePath(b.workspace, rel, unix.O_PATH|unix.O_DIRECTORY)
			if err == nil {
				defer dir.Close()
				if createDirectory {
					if err = ctx.Err(); err == nil {
						err = unix.Mkdirat(int(dir.Fd()), name, 0777)
					}
				}
			}
		case isFile:
			file, info, err = openWorkspaceFile(ctx, b.workspace, rel, limit)
			if err == nil {
				defer file.Close()
			}
		default:
			entries, err = readWorkspaceEntries(ctx, b.workspace, rel)
		}
	}
	if b.ctx.Err() != nil {
		err = context.Canceled
	} else if ctx.Err() != nil {
		err = ctx.Err()
	}
	if createDirectory && err == unix.EEXIST {
		w.Header().Set("X-AP-Directory-Error", "already_exists")
		http.Error(w, "workspace entry already exists", http.StatusConflict)
		return
	}
	if err != nil {
		workspaceError(w, err)
		return
	}

	// Interrupt a blocked response on shutdown or cancellation. Join the
	// callback before returning so it cannot affect a reused HTTP connection.
	response := http.NewResponseController(w)
	stopped := make(chan struct{})
	stopWrite := context.AfterFunc(ctx, func() {
		_ = response.SetWriteDeadline(time.Now())
		close(stopped)
	})
	defer func() {
		if !stopWrite() {
			<-stopped
		}
	}()
	if isDirectory {
		if createDirectory {
			w.WriteHeader(http.StatusCreated)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	if isFile {
		writeWorkspaceFile(ctx, w, response, file, info)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Entries []workspaceEntry `json:"entries"`
	}{entries}); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func workspaceTarget(cwd, name string, isFile bool) (string, error) {
	if !path.IsAbs(cwd) || !validWorkspacePath(cwd) || path.IsAbs(name) || !validWorkspacePath(name) {
		return "", errWorkspacePath
	}
	cwd = path.Clean(cwd)
	rel := "."
	if cwd != workspace {
		var ok bool
		rel, ok = strings.CutPrefix(cwd, workspace+"/")
		if !ok {
			return "", errWorkspacePath
		}
	}
	if name == "" || name == "." {
		if isFile {
			return "", errWorkspacePath
		}
		return rel, nil
	}
	if rel == "." {
		return name, nil
	}
	return rel + "/" + name, nil
}

func validWorkspacePath(name string) bool {
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return false
	}
	for segment := range strings.SplitSeq(name, "/") {
		if segment == ".." {
			return false
		}
	}
	return true
}

func openWorkspacePath(root, rel string, flags int) (*os.File, error) {
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		// The configured mount is a server dependency, not a client path.
		return nil, fmt.Errorf("%w: open workspace mount: %w", errWorkspaceIO, err)
	}
	defer unix.Close(rootFD)
	fd, err := unix.Openat2(rootFD, rel, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "workspace target"), nil
}

func readWorkspaceEntries(ctx context.Context, root, rel string) ([]workspaceEntry, error) {
	dir, err := openWorkspacePath(root, rel, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(maxWorkspaceEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxWorkspaceEntries {
		return nil, errWorkspaceLimit
	}
	entries := make([]workspaceEntry, 0, len(names))
	fd := int(dir.Fd())
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !utf8.ValidString(name) {
			continue
		}
		var stat unix.Stat_t
		if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) { // Removed during enumeration.
				continue
			}
			return nil, err
		}
		var entry workspaceEntry
		switch stat.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			entry.Kind, entry.Size = "file", stat.Size
		case unix.S_IFDIR:
			entry.Kind = "directory"
		default:
			continue
		}
		entry.Name = name
		entry.ModifiedAt = time.Unix(stat.Mtim.Unix()).UTC().Format(time.RFC3339Nano)
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b workspaceEntry) int { return strings.Compare(a.Name, b.Name) })
	return entries, nil
}

func openWorkspaceFile(ctx context.Context, root, rel string, limit int64) (*os.File, os.FileInfo, error) {
	// O_PATH avoids invoking a special file's open operation. Reopen only the
	// checked regular inode, keeping its descriptor pinned across that call.
	target, err := openWorkspacePath(root, rel, unix.O_PATH)
	if err != nil {
		return nil, nil, err
	}
	defer target.Close()
	info, err := target.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errWorkspacePath
	}
	if info.Size() > limit {
		return nil, nil, errWorkspaceLimit
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	file, err := os.Open("/proc/self/fd/" + strconv.FormatUint(uint64(target.Fd()), 10))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reopen workspace file descriptor: %w", errWorkspaceIO, err)
	}
	return file, info, nil
}

func writeWorkspaceFile(ctx context.Context, w http.ResponseWriter, response *http.ResponseController, file *os.File, info os.FileInfo) {
	remaining := info.Size()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-AP-Modified-At", info.ModTime().UTC().Format(time.RFC3339Nano))
	w.Header().Set("Content-Length", strconv.FormatInt(remaining, 10))
	w.WriteHeader(http.StatusOK)
	if remaining == 0 {
		return
	}
	// After flushing the headers, abort on failure so the fixed-length body
	// is observably incomplete. Never append an HTTP error to the file bytes.
	if err := response.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	buffer := make([]byte, min(remaining, workspaceReadChunk))
	for remaining > 0 {
		if ctx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		chunk := buffer[:min(remaining, int64(len(buffer)))]
		if _, err := io.ReadFull(file, chunk); err != nil || ctx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		n, err := w.Write(chunk)
		if err != nil || n != len(chunk) {
			panic(http.ErrAbortHandler)
		}
		remaining -= int64(n)
	}
}

func workspaceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errWorkspaceIO):
		http.Error(w, "workspace read failed", http.StatusInternalServerError)
	case errors.Is(err, errWorkspacePath), errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV),
		errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ENAMETOOLONG):
		http.Error(w, "invalid workspace path", http.StatusBadRequest)
	case errors.Is(err, fs.ErrNotExist):
		http.Error(w, "workspace target not found", http.StatusNotFound)
	case errors.Is(err, errWorkspaceLimit):
		http.Error(w, "workspace read limit exceeded", http.StatusRequestEntityTooLarge)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "workspace read unavailable", http.StatusServiceUnavailable)
	default:
		http.Error(w, "workspace read failed", http.StatusInternalServerError)
	}
}
