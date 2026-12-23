package workerbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/workerbridge/pgreap"
	"golang.org/x/sys/unix"
)

const (
	workspaceGitEndpoint            = "/v1/workspace/git"
	workspaceGitManagedRoot         = workspace + "/.paseo-worktrees"
	workspaceGitErrDirtyWorkingTree = "dirty_working_tree"
	workspaceGitErrBranchNotFound   = "branch_not_found"
	workspaceGitDiffMaxPaths        = 128
)

type workspaceGitError struct {
	code string
	err  error
}

func (e *workspaceGitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return errWorkspaceGit.Error()
}

func (e *workspaceGitError) Unwrap() error {
	return errWorkspaceGit
}

var (
	errWorkspaceGit               = errors.New("workspace Git operation failed")
	errWorkspaceGitBranchNotFound = &workspaceGitError{code: workspaceGitErrBranchNotFound, err: errors.New("workspace Git branch not found")}
	errWorkspaceGitDirty          = &workspaceGitError{code: workspaceGitErrDirtyWorkingTree, err: errors.New("workspace Git working tree is dirty")}
	workspaceGitSegment           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	workspaceGitRef               = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_/.-]{0,254}$`)
	workspaceGitOID               = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
	logWorkspaceGitCleanup        = log.Printf
)

type workspaceGitRequest struct {
	PodUID           string   `json:"podUid"`
	Operation        string   `json:"operation"`
	URL              string   `json:"url,omitempty"`
	Project          string   `json:"project"`
	Cwd              string   `json:"cwd"`
	WorkspaceID      string   `json:"workspaceId,omitempty"`
	Slug             string   `json:"slug,omitempty"`
	Action           string   `json:"action,omitempty"`
	Ref              string   `json:"ref,omitempty"`
	Base             string   `json:"base,omitempty"`
	Branch           string   `json:"branch,omitempty"`
	ExpectedBranch   string   `json:"expectedBranch,omitempty"`
	Mode             string   `json:"mode,omitempty"`
	IgnoreWhitespace bool     `json:"ignoreWhitespace,omitempty"`
	Paths            []string `json:"paths,omitempty"`
}

type workspaceGitResult struct {
	IsGit            bool                   `json:"isGit"`
	RepoRoot         string                 `json:"repoRoot,omitempty"`
	WorktreeRoot     string                 `json:"worktreeRoot,omitempty"`
	Cwd              string                 `json:"cwd,omitempty"`
	Branch           string                 `json:"branch,omitempty"`
	Base             string                 `json:"base,omitempty"`
	Head             string                 `json:"head,omitempty"`
	Source           string                 `json:"source,omitempty"`
	HasRemote        bool                   `json:"hasRemote"`
	Upstream         string                 `json:"upstream,omitempty"`
	AheadOfUpstream  *int                   `json:"aheadOfUpstream,omitempty"`
	BehindOfUpstream *int                   `json:"behindOfUpstream,omitempty"`
	Dirty            bool                   `json:"dirty"`
	Ahead            int                    `json:"ahead"`
	Behind           int                    `json:"behind"`
	Branches         []workspaceGitBranch   `json:"branches,omitempty"`
	Worktrees        []workspaceGitWorktree `json:"worktrees,omitempty"`
	DiffMeta         *workspaceGitDiffMeta  `json:"diffMeta,omitempty"`
	Patch            string                 `json:"patch,omitempty"`
}

type workspaceGitDiffMeta struct {
	BaseSHA      string `json:"baseSha"`
	HeadSHA      string `json:"headSha"`
	MergeBaseSHA string `json:"mergeBaseSha"`
	Raw          string `json:"raw"`
	Numstat      string `json:"numstat"`
	Untracked    string `json:"untracked"`
}

type workspaceGitBranch struct {
	Ref           string `json:"ref"`
	CommitterDate int64  `json:"committerDate"`
}

type workspaceGitWorktree struct {
	Path        string  `json:"path"`
	BranchName  *string `json:"branchName"`
	Head        *string `json:"head"`
	CreatedAt   string  `json:"createdAt"`
	ContainsCwd bool    `json:"containsCwd"`
}

func listWorkspaceGitWorktrees(root, cwd, output string) ([]workspaceGitWorktree, error) {
	var worktrees []workspaceGitWorktree
	var entry workspaceGitWorktree
	unavailable := false
	for field := range strings.SplitSeq(output, "\x00") {
		key, value, _ := strings.Cut(field, " ")
		switch key {
		case "worktree":
			entry.Path = value
		case "HEAD":
			if workspaceGitOID.MatchString(value) && strings.Trim(value, "0") != "" {
				entry.Head = &value
			}
		case "branch":
			if name, ok := strings.CutPrefix(value, "refs/heads/"); ok {
				entry.BranchName = &name
			}
		case "prunable", "bare":
			unavailable = true
		case "":
			if !unavailable && entry.Path != "" {
				if rel, err := workspaceTarget(entry.Path, "", false); err == nil && entry.Path == path.Clean(entry.Path) {
					dir, err := openWorkspacePath(root, rel, unix.O_PATH|unix.O_DIRECTORY)
					if err == nil {
						info, statErr := dir.Stat()
						dir.Close()
						if statErr != nil {
							return nil, statErr
						}
						entry.CreatedAt = info.ModTime().UTC().Format(time.RFC3339Nano)
						_, entry.ContainsCwd = workerGitRelative(entry.Path, cwd)
						worktrees = append(worktrees, entry)
						if len(worktrees) > 512 {
							return nil, errWorkspaceLimit
						}
					} else if !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ENOTDIR) &&
						!errors.Is(err, unix.ELOOP) && !errors.Is(err, unix.EXDEV) {
						return nil, err
					}
				}
			}
			entry = workspaceGitWorktree{}
			unavailable = false
		}
	}
	return worktrees, nil
}

func (b *bridge) serveWorkspaceGit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	response := http.NewResponseController(w)
	_ = response.SetReadDeadline(time.Now().Add(startLimit))
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	var req workspaceGitRequest
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF || req.PodUID == "" {
		workspaceError(w, errWorkspacePath)
		return
	}
	if req.PodUID != b.uid {
		http.Error(w, "worker target mismatch", http.StatusConflict)
		return
	}
	if b.ctx.Err() != nil {
		workspaceError(w, context.Canceled)
		return
	}
	if req.Operation == "worktrees-capability" {
		w.Header().Set("X-AP-Workspace-Worktrees", "1")
		w.Header().Set("X-AP-Workspace-Git-Diff", "1")
		w.Header().Set("X-AP-Workspace-Git-Switch-Branch", "1")
		w.Header().Set("X-AP-Workspace-Git-Clone", "1")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	select {
	case b.workspaceSlots <- struct{}{}:
		defer func() { <-b.workspaceSlots }()
	default:
		http.Error(w, "workspace requests at capacity", http.StatusServiceUnavailable)
		return
	}
	limit := startLimit
	if req.Operation == "clone" {
		// Leave time for Central to register the project within Desktop's five minutes.
		limit = 285 * time.Second
		_ = response.SetWriteDeadline(time.Now().Add(limit + startLimit))
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()

	var result workspaceGitResult
	var err error
	if req.Operation == "clone" {
		result, err = cloneWorkspaceGit(ctx, b.workspace, req, readWorkspaceGitOutput)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			http.Error(w, "workspace clone timed out", http.StatusGatewayTimeout)
			return
		}
	} else {
		result, err = runWorkspaceGit(ctx, b.workspace, req, func(ctx context.Context, cwd string, writable []string, args ...string) (string, error) {
			return workspaceGitExec(ctx, b.workspace, cwd, writable, args...)
		})
	}
	if b.ctx.Err() != nil {
		err = context.Canceled
	} else if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		if errors.Is(err, errWorkspaceGit) {
			var gitErr *workspaceGitError
			if errors.As(err, &gitErr) && gitErr.code != "" {
				w.Header().Set("X-AP-Workspace-Git-Error", gitErr.code)
			}
			http.Error(w, "workspace Git operation rejected", http.StatusUnprocessableEntity)
		} else {
			workspaceError(w, err)
		}
		return
	}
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
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		panic(http.ErrAbortHandler)
	}
}

var githubCloneURL = regexp.MustCompile(`^https://github\.com/[a-zA-Z0-9-]+/([a-zA-Z0-9._-]+)\.git$`)

func cloneWorkspaceGit(ctx context.Context, root string, req workspaceGitRequest, run func(*exec.Cmd) (string, error)) (workspaceGitResult, error) {
	var result workspaceGitResult
	match := githubCloneURL.FindStringSubmatch(req.URL)
	rel, err := workspaceTarget(req.Cwd, "", false)
	if err != nil || path.Clean(req.Cwd) != req.Cwd || match == nil {
		return result, errWorkspacePath
	}
	name := match[1]
	if name == "." || name == ".." || strings.EqualFold(name, ".git") ||
		strings.Contains("/"+rel+"/"+name+"/", "/.git/") {
		return result, errWorkspacePath
	}
	target := path.Join(req.Cwd, name)
	if _, managed := workerGitRelative(workspaceGitManagedRoot, target); managed {
		return result, errWorkspacePath
	}
	parent, err := openWorkspacePath(root, rel, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return result, err
	}
	defer parent.Close()
	fd := int(parent.Fd())
	exists := &workspaceGitError{code: "destination_exists"}
	if err := unix.Fstatat(fd, name, &unix.Stat_t{}, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return result, exists
	} else if !errors.Is(err, unix.ENOENT) {
		return result, err
	}

	// Keep the temporary checkout on the destination filesystem. Never replace
	// an entry created by another request while the network operation ran.
	stage, err := os.MkdirTemp(procFD(parent), ".paseo-clone-")
	if err != nil {
		return result, err
	}
	defer func() {
		if err := os.RemoveAll(stage); err != nil {
			logWorkspaceGitCleanup("worker-bridge clone cleanup failed: %v", err)
		}
	}()
	stageFD, err := unix.Openat(fd, path.Base(stage), unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return result, err
	}
	dir := os.NewFile(uintptr(stageFD), stage)
	defer dir.Close()
	args := workspaceGitArgs([]string{
		"-c", "protocol.https.allow=always", "-c", "http.followRedirects=false",
		"-c", "credential.https://github.com.helper=/usr/local/bin/git-credential-platform-github",
		"clone", "--quiet", "--no-recurse-submodules", "--", req.URL, "checkout",
	})
	cmd := exec.CommandContext(ctx, "/usr/bin/git", args...)
	cmd.Dir = procFD(dir)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1",
		"GIT_CEILING_DIRECTORIES=" + path.Join(root, rel)}
	if _, err := run(cmd); err != nil {
		return result, &workspaceGitError{code: "clone_failed", err: err}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := unix.Renameat2(stageFD, "checkout", fd, name, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return result, exists
		}
		return result, err
	}
	return workspaceGitResult{IsGit: true, RepoRoot: target, HasRemote: true}, nil
}

type workspaceGitCommand func(context.Context, string, []string, ...string) (string, error)

type workspaceGitOutput struct {
	buf      bytes.Buffer
	exceeded bool
}

func (b *workspaceGitOutput) Write(p []byte) (int, error) {
	if len(p) > maxWorkspaceFileBytes-b.buf.Len() {
		b.exceeded = true
		return 0, errWorkspaceLimit
	}
	return b.buf.Write(p)
}

var workspaceGitExec = func(ctx context.Context, root, cwd string, writable []string, args ...string) (string, error) {
	return namespaceWorkspaceGit(ctx, bridgeBwrap, root, cwd, writable, args...)
}

func namespaceWorkspaceGit(ctx context.Context, bwrap, root, cwd string, writable []string, args ...string) (string, error) {
	// No agent credentials, host config, network, IPC, nested userns, or mounts other than the Worker checkout volume and Git's runtime.
	mounts := append(namespaceArgs(), "--unshare-net", "--unshare-ipc", "--disable-userns",
		"--ro-bind", "/usr/bin/git", "/usr/bin/git", "--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
		"--dev", "/dev", "--proc", "/proc", "--ro-bind", root, workspace)
	for _, dir := range writable {
		var hostDir string
		if dir == workspace {
			hostDir = root
		} else if rel, ok := strings.CutPrefix(dir, workspace+"/"); ok {
			hostDir = path.Join(root, rel)
		} else {
			return "", errWorkspacePath
		}
		mounts = append(mounts, "--bind", hostDir, dir)
		if dir == workspace {
			mounts = append(mounts, "--ro-bind-try", path.Join(root, ".paseo-worktrees"), workspaceGitManagedRoot)
		}
	}
	mounts = append(mounts, "--chdir", cwd, "--", "/usr/bin/git")
	cmd := exec.CommandContext(ctx, bwrap, append(mounts, workspaceGitArgs(args)...)...)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=/nonexistent",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_CEILING_DIRECTORIES=/workspace",
	}
	return readWorkspaceGitOutput(cmd)
}

func workspaceGitArgs(args []string) []string {
	return append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "submodule.recurse=false",
		"-c", "protocol.allow=never",
		"-c", "core.pager=cat",
		"-c", "diff.external=",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.quotePath=false",
	}, args...)
}

func readWorkspaceGitOutput(cmd *exec.Cmd) (string, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	} else {
		attr := *cmd.SysProcAttr
		if attr.Pdeathsig == 0 {
			attr.Pdeathsig = syscall.SIGKILL
		}
		cmd.SysProcAttr = &attr
	}
	if cmd.Cancel != nil {
		cmd.Cancel = func() error {
			err := unix.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, unix.ESRCH) {
				return nil
			}
			return err
		}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("%w: %w", errWorkspaceGit, err)
	}
	group, err := pgreap.Start(cmd)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errWorkspaceGit, err)
	}
	var out workspaceGitOutput
	copyDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(&out, stdout)
		copyDone <- err
	}()
	var copyErr, waitErr error
	select {
	case copyErr = <-copyDone:
		if out.exceeded || copyErr != nil {
			_ = group.Kill(syscall.SIGKILL)
			waitErr = group.WaitLeader(reapLimit)
		} else {
			waitErr = group.WaitLeader(0)
		}
	case <-group.Exited():
		// Kill any adopted descendants still holding stdout open, then drain buffered output.
		_ = group.Kill(syscall.SIGKILL)
		copyErr = <-copyDone
		waitErr = group.WaitLeader(0)
	}
	killErr := group.Kill(syscall.SIGKILL)
	var cmdErr, reapErr error
	if waitErr == nil {
		cmdErr, reapErr = group.Reap(reapLimit)
	} else {
		group.ReapAsync(reapLimit, func(err error) {
			if err != nil {
				logWorkspaceGitCleanup("worker-bridge workspace git deferred cleanup failed: %v", err)
			}
		})
	}
	return finishWorkspaceGitOutput(out.buf.String(), out.exceeded, cmdErr, copyErr, errors.Join(waitErr, killErr, reapErr))
}

func finishWorkspaceGitOutput(raw string, exceeded bool, cmdErr, copyErr, cleanupErr error) (string, error) {
	if cleanupErr != nil {
		logWorkspaceGitCleanup("worker-bridge workspace git cleanup failed: %v", cleanupErr)
	}
	if exceeded || errors.Is(copyErr, errWorkspaceLimit) {
		return "", errWorkspaceLimit
	}
	if cmdErr != nil {
		return "", fmt.Errorf("%w: %w", errWorkspaceGit, cmdErr)
	}
	if err := errors.Join(cleanupErr, copyErr); err != nil {
		return "", fmt.Errorf("%w: %w", errWorkspaceGit, err)
	}
	return strings.TrimSuffix(raw, "\n"), nil
}

func workerGitDirectory(root, target string) error {
	rel, err := workspaceTarget(target, "", false)
	if err != nil || target != path.Clean(target) {
		return errWorkspacePath
	}
	dir, err := openWorkspacePath(root, rel, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	return dir.Close()
}

func workerGitRelative(parent, child string) (string, bool) {
	if parent == child {
		return ".", true
	}
	return strings.CutPrefix(child, parent+"/")
}

func workerGitValidRef(ref string) bool {
	return workspaceGitRef.MatchString(ref) && !strings.Contains(ref, "..")
}

func workerGitExit(err error, code int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == code
}

func parseWorkspaceGitCommitRef(expectedRef, line string) (string, bool, error) {
	if line == "" {
		return "", false, nil
	}
	actual, rest, ok := strings.Cut(line, "\t")
	if !ok {
		return "", false, errWorkspaceGit
	}
	if actual != expectedRef {
		return "", false, nil
	}
	kind, oid, ok := strings.Cut(rest, "\t")
	if !ok || kind != "commit" || !workspaceGitOID.MatchString(oid) {
		return "", false, errWorkspaceGit
	}
	return oid, true, nil
}

func parseWorkspaceGitHeadRef(expectedRef, line string) (shortName, oid, upstream string, found bool, err error) {
	if line == "" {
		return "", "", "", false, nil
	}
	fields := strings.Split(line, "\t")
	if len(fields) != 5 {
		return "", "", "", false, errWorkspaceGit
	}
	if fields[0] != expectedRef {
		return "", "", "", false, nil
	}
	if fields[2] != "commit" || !workspaceGitOID.MatchString(fields[3]) {
		return "", "", "", false, errWorkspaceGit
	}
	return fields[1], fields[3], fields[4], true, nil
}

func runWorkspaceGit(ctx context.Context, root string, req workspaceGitRequest, git workspaceGitCommand) (workspaceGitResult, error) {
	var result workspaceGitResult
	if err := workerGitDirectory(root, req.Project); err != nil {
		return result, err
	}
	if err := workerGitDirectory(root, req.Cwd); err != nil {
		return result, err
	}
	_, insideProject := workerGitRelative(req.Project, req.Cwd)
	managed := ""
	if req.WorkspaceID != "" {
		if !workspaceGitSegment.MatchString(req.WorkspaceID) {
			return result, errWorkspacePath
		}
		managed = path.Join(workspaceGitManagedRoot, req.WorkspaceID)
	}
	_, inManagedRoot := workerGitRelative(workspaceGitManagedRoot, req.Cwd)
	if inManagedRoot && (managed == "" || !strings.HasPrefix(req.Cwd, managed+"/")) {
		return result, errWorkspacePath
	}
	switch req.Operation {
	case "attach", "snapshot", "branches", "validate-branch", "diff-meta", "diff-patch", "switch-branch":
	default:
		if !insideProject && !inManagedRoot {
			return result, errWorkspacePath
		}
	}
	if req.Operation == "diff-meta" || req.Operation == "diff-patch" {
		switch req.Mode {
		case "uncommitted", "base", "all":
		default:
			return result, errWorkspacePath
		}
		if req.Operation == "diff-patch" {
			if len(req.Paths) == 0 || len(req.Paths) > workspaceGitDiffMaxPaths {
				return result, errWorkspacePath
			}
			for _, p := range req.Paths {
				if p == "" || strings.ContainsRune(p, 0) {
					return result, errWorkspacePath
				}
			}
		}
	}
	if req.Operation == "switch-branch" && !workerGitValidRef(req.Branch) {
		return result, errWorkspacePath
	}
	run := func(cwd string, args ...string) (string, error) { return git(ctx, cwd, nil, args...) }
	// Find a .git marker with bounded no-symlink resolution before invoking Git.
	// A broken repository is an error, not evidence of a plain directory.
	findCheckout := func(cwd string) (string, error) {
		for current := cwd; ; current = path.Dir(current) {
			rel, _ := workspaceTarget(current, ".git", true)
			marker, err := openWorkspacePath(root, rel, unix.O_PATH)
			if err == nil {
				info, statErr := marker.Stat()
				marker.Close()
				if statErr != nil {
					return "", statErr
				}
				if !info.IsDir() && !info.Mode().IsRegular() {
					return "", errWorkspacePath
				}
				return current, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			if current == workspace {
				return "", nil
			}
		}
	}
	checkout, err := findCheckout(req.Cwd)
	if err != nil {
		return result, err
	}
	if checkout == "" {
		if insideProject && !inManagedRoot {
			switch req.Operation {
			case "snapshot", "branches", "validate-branch", "worktrees", "attach", "diff-meta", "diff-patch":
				return result, nil
			}
		}
		return result, errWorkspaceGit
	}
	projectCheckout, err := findCheckout(req.Project)
	if err != nil {
		return result, err
	}
	if projectCheckout == "" {
		return result, errWorkspaceGit
	}
	// The registered project's repository is the authority for linked worktrees.
	revParseRoots := func(cwd string) (string, string, error) {
		out, err := run(cwd, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel")
		if err != nil {
			return "", "", err
		}
		lines := strings.Split(out, "\n")
		if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
			return "", "", errWorkspaceGit
		}
		return lines[0], lines[1], nil
	}
	common, projectTop, err := revParseRoots(projectCheckout)
	if err != nil {
		return result, err
	}
	if common != path.Join(projectCheckout, ".git") || projectTop != projectCheckout {
		return result, errWorkspacePath
	}
	if err := workerGitDirectory(root, common); err != nil {
		return result, err
	}
	external := !insideProject && !inManagedRoot
	if external && req.Operation != "attach" && req.WorkspaceID == "" {
		return result, errWorkspacePath
	}
	if req.Operation == "worktrees" || req.Operation == "attach" || external || checkout != projectCheckout {
		output, err := run(projectCheckout, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return result, err
		}
		worktrees, err := listWorkspaceGitWorktrees(root, req.Cwd, output)
		if err != nil {
			return result, err
		}
		if req.Operation == "worktrees" {
			if checkout != projectCheckout {
				return result, errWorkspacePath
			}
			result.Worktrees = worktrees
			return result, nil
		}
		found := false
		for _, worktree := range worktrees {
			if worktree.Path == checkout && checkout != projectCheckout {
				found = true
				break
			}
		}
		if !found || (req.Operation == "attach" && checkout != req.Cwd) {
			if req.Operation == "attach" && insideProject && !inManagedRoot && checkout == projectCheckout {
				return result, nil
			}
			return result, errWorkspacePath
		}
	}
	actualCommon, top := common, projectTop
	if checkout != projectCheckout {
		actualCommon, top, err = revParseRoots(checkout)
		if err != nil {
			return result, err
		}
	}
	if top != checkout || common != actualCommon {
		return result, errWorkspacePath
	}
	if inManagedRoot && path.Dir(checkout) != managed {
		return result, errWorkspacePath
	}
	result.IsGit, result.RepoRoot, result.WorktreeRoot, result.Cwd = true, projectCheckout, checkout, req.Cwd

	resolveExactRef := func(full string) (string, bool, error) {
		entry, err := run(checkout, "for-each-ref", "--count=1", "--format=%(refname)%09%(objecttype)%09%(objectname)", "--", full)
		if err != nil {
			return "", false, err
		}
		return parseWorkspaceGitCommitRef(full, entry)
	}
	resolveBranchWithKnown := func(ref string, remote bool, known map[string]string) (string, string, error) {
		if !workerGitValidRef(ref) {
			return "", "", errWorkspacePath
		}
		refs := []string{"refs/heads/" + ref}
		if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/remotes/") {
			refs = []string{ref}
		} else if remote {
			refs = append(refs, "refs/remotes/"+ref, "refs/remotes/origin/"+ref)
		}
		for _, full := range refs {
			if oid, ok := known[full]; ok {
				return full, oid, nil
			}
			oid, found, err := resolveExactRef(full)
			if err != nil {
				return "", "", err
			}
			if found {
				return full, oid, nil
			}
		}
		return "", "", errWorkspaceGitBranchNotFound
	}
	resolveBranch := func(ref string, remote bool) (string, string, error) {
		return resolveBranchWithKnown(ref, remote, nil)
	}
	currentBranch := func() (string, error) {
		branch, err := run(checkout, "symbolic-ref", "--quiet", "--short", "HEAD")
		if workerGitExit(err, 1) {
			return "", nil
		}
		return branch, err
	}
	defaultBaseRef := func(knownPrimaryHead string) (string, bool, error) {
		ref, err := run(projectCheckout, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
		if err == nil {
			return ref, true, nil
		}
		if !workerGitExit(err, 1) && !workerGitExit(err, 128) {
			return "", false, err
		}
		if knownPrimaryHead != "" {
			return knownPrimaryHead, false, nil
		}
		ref, err = run(projectCheckout, "symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			if workerGitExit(err, 1) || workerGitExit(err, 128) {
				return "", false, nil
			}
			return "", false, err
		}
		return ref, false, nil
	}
	remoteBranchShortName := func(full string) (string, error) {
		if strings.HasSuffix(full, "/HEAD") {
			return "", errWorkspaceGitBranchNotFound
		}
		remotesOut, err := run(checkout, "remote")
		if err != nil {
			return "", err
		}
		rest := strings.TrimPrefix(full, "refs/remotes/")
		matchedRemote := ""
		for remoteName := range strings.SplitSeq(remotesOut, "\n") {
			if remoteName == "" {
				continue
			}
			if strings.HasPrefix(rest, remoteName+"/") && len(remoteName) > len(matchedRemote) {
				matchedRemote = remoteName
			}
		}
		if matchedRemote == "" {
			return "", errWorkspaceGit
		}
		short := strings.TrimPrefix(rest, matchedRemote+"/")
		if short == "" || short == "HEAD" || !workerGitValidRef(short) {
			return "", errWorkspacePath
		}
		return short, nil
	}
	divergence := func(head, other string) (int, int, error) {
		if !workspaceGitOID.MatchString(head) || !workspaceGitOID.MatchString(other) {
			return 0, 0, errWorkspaceGit
		}
		if head == other {
			return 0, 0, nil
		}
		counts, err := run(checkout, "rev-list", "--left-right", "--count", head+"..."+other)
		if err != nil {
			return 0, 0, err
		}
		fields := strings.Fields(counts)
		if len(fields) != 2 {
			return 0, 0, errWorkspaceGit
		}
		ahead, err := strconv.Atoi(fields[0])
		if err != nil {
			return 0, 0, errWorkspaceGit
		}
		behind, err := strconv.Atoi(fields[1])
		if err != nil {
			return 0, 0, errWorkspaceGit
		}
		return ahead, behind, nil
	}
	switch req.Operation {
	case "attach":
		result.Branch, err = currentBranch()
		if err != nil {
			return result, err
		}
	case "branches":
		refs, err := run(checkout, "for-each-ref", "--count=512", "--sort=-committerdate",
			"--format=%(refname)%09%(committerdate:unix)", "refs/heads", "refs/remotes")
		if err != nil {
			return result, err
		}
		if refs != "" {
			for _, line := range strings.Split(refs, "\n") {
				ref, stamp, ok := strings.Cut(line, "\t")
				commitDate, err := strconv.ParseInt(stamp, 10, 64)
				if !ok || err != nil {
					return result, errWorkspaceGit
				}
				result.Branches = append(result.Branches, workspaceGitBranch{Ref: ref, CommitterDate: commitDate})
			}
		}
	case "validate-branch":
		ref, _, err := resolveBranch(req.Ref, true)
		if err != nil && !errors.Is(err, errWorkspaceGitBranchNotFound) {
			return result, err
		}
		if strings.HasPrefix(ref, "refs/heads/") || !strings.HasSuffix(ref, "/HEAD") {
			result.Branch = ref
		}
	case "snapshot":
		headRef, err := run(checkout, "symbolic-ref", "--quiet", "HEAD")
		if err != nil && !workerGitExit(err, 1) {
			return result, err
		}
		var upstreamCandidate string
		knownRefs := map[string]string{}
		if strings.HasPrefix(headRef, "refs/heads/") && len(headRef) > len("refs/heads/") {
			entry, err := run(checkout, "for-each-ref", "--count=1",
				"--format=%(refname)%09%(refname:short)%09%(objecttype)%09%(objectname)%09%(upstream)", "--", headRef)
			if err != nil {
				return result, err
			}
			shortName, oid, upstream, found, err := parseWorkspaceGitHeadRef(headRef, entry)
			if err != nil {
				return result, err
			}
			if found {
				result.Branch = shortName
				result.Head = oid
				knownRefs[headRef] = oid
				upstreamCandidate = upstream
			} else {
				// Unborn HEAD: preserve exact symbolic-ref --short ambiguity handling.
				result.Branch, err = currentBranch()
				if err != nil {
					return result, err
				}
			}
		} else if headRef == "" {
			result.Head, err = run(checkout, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
			if err != nil && !workerGitExit(err, 1) {
				return result, err
			}
		} else {
			return result, errWorkspaceGit
		}
		status, err := run(checkout, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
		if err != nil {
			return result, err
		}
		result.Dirty = status != ""
		remotes, err := run(checkout, "remote")
		if err != nil {
			return result, err
		}
		result.HasRemote = remotes != ""
		if result.Head != "" {
			var upstreamOID string
			var upstreamAhead, upstreamBehind int
			if upstreamCandidate != "" {
				if !workerGitValidRef(upstreamCandidate) {
					return result, errWorkspacePath
				}
				oid, found, err := resolveExactRef(upstreamCandidate)
				if err != nil {
					return result, err
				}
				if found {
					knownRefs[upstreamCandidate] = oid
					upstreamOID = oid
					upstreamAhead, upstreamBehind, err = divergence(result.Head, oid)
					if err != nil {
						return result, err
					}
					result.Upstream, result.AheadOfUpstream, result.BehindOfUpstream = upstreamCandidate, &upstreamAhead, &upstreamBehind
				}
			}
			base := req.Base
			if base == "" {
				knownHead := ""
				if checkout == projectCheckout {
					knownHead = headRef
				}
				base, _, err = defaultBaseRef(knownHead)
				if err != nil {
					return result, err
				}
			}
			if base != "" {
				ref, oid, err := resolveBranchWithKnown(base, true, knownRefs)
				if err != nil {
					return result, err
				}
				if upstreamOID != "" && ref == upstreamCandidate {
					result.Ahead, result.Behind = upstreamAhead, upstreamBehind
				} else {
					result.Ahead, result.Behind, err = divergence(result.Head, oid)
					if err != nil {
						return result, err
					}
				}
				result.Base = ref
			}
		}
	case "create":
		if !insideProject || inManagedRoot || managed == "" || !workspaceGitSegment.MatchString(req.Slug) {
			return result, errWorkspacePath
		}
		base := req.Base
		if req.Action != "checkout" && req.Ref != "" {
			base = req.Ref
		}
		if base == "" {
			base, _, err = defaultBaseRef("")
			if err != nil {
				return result, err
			}
			if base == "" {
				return result, errWorkspaceGit
			}
		}
		baseRef, _, err := resolveBranch(base, true)
		if err != nil {
			return result, err
		}
		ref := req.Ref
		if ref == "" {
			ref = baseRef
		}
		full, oid, err := resolveBranch(ref, true)
		if err != nil {
			return result, err
		}
		target := path.Join(managed, req.Slug)
		args := []string{"worktree", "add", "--no-guess-remote"}
		switch req.Action {
		case "", "branch-off":
			branch := req.Branch
			if branch == "" {
				branch = req.Slug
			}
			if !workerGitValidRef(branch) {
				return result, errWorkspacePath
			}
			args = append(args, "-b", branch, "--", target, oid)
			result.Branch = branch
		case "checkout":
			if req.Branch != "" || req.Ref == "" {
				return result, errWorkspacePath
			}
			if strings.HasPrefix(full, "refs/heads/") {
				result.Branch = strings.TrimPrefix(full, "refs/heads/")
				// Passing the full ref detaches; the validated short local branch preserves attachment.
				if !workerGitValidRef(result.Branch) {
					return result, errWorkspacePath
				}
				args = append(args, "--", target, result.Branch)
			} else {
				result.Branch, err = remoteBranchShortName(full)
				if err != nil {
					return result, err
				}
				args = append(args, "--track", "-b", result.Branch, "--", target, full)
			}
		default:
			return result, errWorkspacePath
		}
		if err := makeWorkspaceGitParent(root, managed); err != nil {
			return result, err
		}
		if _, err := git(ctx, checkout, []string{common, managed}, args...); err != nil {
			parent, openErr := openWorkspacePath(root, ".paseo-worktrees", unix.O_PATH|unix.O_DIRECTORY)
			if openErr == nil {
				// Remove only an empty allocation. A partially created worktree is retained.
				_ = unix.Unlinkat(int(parent.Fd()), path.Base(managed), unix.AT_REMOVEDIR)
				parent.Close()
			}
			return result, err
		}
		rel, _ := workerGitRelative(checkout, req.Cwd)
		result.Cwd, result.WorktreeRoot = path.Join(target, rel), target
		if err := workerGitDirectory(root, result.Cwd); err != nil {
			return result, err
		}
		if err := seedWorkspaceGitConfig(ctx, root, req.Cwd, result.Cwd); err != nil {
			return result, err
		}
		result.Base = baseRef
	case "rename-first-agent":
		if !inManagedRoot || !workerGitValidRef(req.Branch) || !workerGitValidRef(req.ExpectedBranch) {
			return result, errWorkspacePath
		}
		branch, err := currentBranch()
		if err != nil || branch != req.ExpectedBranch {
			return result, err
		}
		for n := 1; n <= 50; n++ {
			candidate := req.Branch
			if n > 1 {
				candidate += "-" + strconv.Itoa(n)
			}
			if candidate == branch {
				return result, nil
			}
			_, err := run(checkout, "show-ref", "--verify", "--quiet", "refs/heads/"+candidate)
			if err == nil {
				continue
			}
			if !workerGitExit(err, 1) {
				return result, err
			}
			if _, err := git(ctx, checkout, []string{common}, "branch", "-m", "--", branch, candidate); err != nil {
				return result, err
			}
			result.Branch = candidate
			break
		}
	case "diff-meta":
		baseRef, baseSHA, headSHA, mergeBaseSHA, compareArgs, empty, err := resolveWorkspaceGitDiffRange(checkout, req, run, defaultBaseRef, resolveBranch, resolveExactRef)
		if err != nil {
			return result, err
		}
		meta := &workspaceGitDiffMeta{
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			MergeBaseSHA: mergeBaseSHA,
		}
		if !empty {
			commonDiff := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-relative", "--submodule=short", "-M"}
			rawArgs := append(append([]string(nil), commonDiff...), "--raw", "--no-abbrev", "-z")
			rawArgs = append(rawArgs, compareArgs...)
			rawArgs = append(rawArgs, "--")
			meta.Raw, err = run(checkout, rawArgs...)
			if err != nil {
				return result, err
			}
			if meta.Raw != "" {
				numstatArgs := append(append([]string(nil), commonDiff...), "--numstat", "-z")
				if req.IgnoreWhitespace {
					numstatArgs = append(numstatArgs, "-w")
				}
				numstatArgs = append(numstatArgs, compareArgs...)
				numstatArgs = append(numstatArgs, "--")
				meta.Numstat, err = run(checkout, numstatArgs...)
				if err != nil {
					return result, err
				}
			}
			if req.Mode != "base" {
				meta.Untracked, err = run(checkout, "ls-files", "--others", "--exclude-standard", "-z")
				if err != nil {
					return result, err
				}
			}
		}
		result.Base = baseRef
		result.Head = headSHA
		result.DiffMeta = meta
	case "diff-patch":
		baseRef, _, headSHA, _, compareArgs, empty, err := resolveWorkspaceGitDiffRange(checkout, req, run, defaultBaseRef, resolveBranch, resolveExactRef)
		if err != nil {
			return result, err
		}
		result.Base = baseRef
		result.Head = headSHA
		if !empty {
			args := []string{
				"--literal-pathspecs", "diff",
				"--no-ext-diff", "--no-textconv", "--no-color",
				"--src-prefix=a/", "--dst-prefix=b/",
				"--no-relative", "--submodule=short", "-M",
			}
			if req.IgnoreWhitespace {
				args = append(args, "-w")
			}
			args = append(args, "--patch")
			args = append(args, compareArgs...)
			args = append(args, "--")
			args = append(args, req.Paths...)
			patch, err := run(checkout, args...)
			if err != nil {
				return result, err
			}
			if patch != "" {
				// Restore the trailing newline trimmed by finishWorkspaceGitOutput.
				result.Patch = patch + "\n"
			}
		}
	case "switch-branch":
		status, err := run(checkout, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
		if err != nil {
			return result, err
		}
		if status != "" {
			return result, errWorkspaceGitDirty
		}
		full, oid, err := resolveBranch(req.Branch, true)
		if err != nil {
			return result, err
		}
		var linkedGitDir string
		if checkout != projectCheckout {
			gitDir, err := run(checkout, "rev-parse", "--path-format=absolute", "--git-dir")
			if err != nil {
				return result, err
			}
			if err := workerGitDirectory(root, gitDir); err != nil {
				return result, err
			}
			if path.Dir(gitDir) != path.Join(common, "worktrees") {
				return result, errWorkspacePath
			}
			linkedGitDir = gitDir
		}
		var short, source string
		var switchArgs []string
		var writable []string
		switch {
		case strings.HasPrefix(full, "refs/heads/"):
			short = strings.TrimPrefix(full, "refs/heads/")
			if !workerGitValidRef(short) {
				return result, errWorkspacePath
			}
			source = "local"
			headRef, err := run(checkout, "symbolic-ref", "--quiet", "HEAD")
			if err != nil && !workerGitExit(err, 1) {
				return result, err
			}
			if headRef == full {
				result.Branch = short
				result.Head = oid
				result.Source = source
				return result, nil
			}
			if checkout == projectCheckout {
				writable = []string{checkout}
			} else {
				writable = []string{linkedGitDir, checkout}
			}
			switchArgs = []string{"-c", "gc.auto=0", "switch", "--no-guess", "--", short}
		case strings.HasPrefix(full, "refs/remotes/"):
			short, err = remoteBranchShortName(full)
			if err != nil {
				return result, err
			}
			_, localExists, err := resolveExactRef("refs/heads/" + short)
			if err != nil {
				return result, err
			}
			if localExists {
				return result, errWorkspaceGit
			}
			source = "remote"
			if checkout == projectCheckout {
				writable = []string{checkout}
			} else {
				writable = []string{common, checkout}
			}
			switchArgs = []string{"-c", "gc.auto=0", "switch", "--no-guess", "-c", short, "--track", full}
		default:
			return result, errWorkspaceGitBranchNotFound
		}
		if _, err := git(ctx, checkout, writable, switchArgs...); err != nil {
			return result, err
		}
		newHead, err := run(checkout, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
		if err != nil {
			return result, err
		}
		if !workspaceGitOID.MatchString(newHead) {
			return result, errWorkspaceGit
		}
		result.Branch = short
		result.Head = newHead
		result.Source = source
	default:
		return result, errWorkspacePath
	}
	return result, nil
}

func makeWorkspaceGitParent(root, managed string) error {
	parent, err := openWorkspacePath(root, ".", unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := unix.Mkdirat(int(parent.Fd()), ".paseo-worktrees", 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	dir, err := openWorkspacePath(root, ".paseo-worktrees", unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer dir.Close()
	return unix.Mkdirat(int(dir.Fd()), path.Base(managed), 0700)
}

func seedWorkspaceGitConfig(ctx context.Context, root, source, target string) error {
	rel, err := workspaceTarget(source, "paseo.json", true)
	if err != nil {
		return err
	}
	file, info, err := openWorkspaceFile(ctx, root, rel, maxWorkspaceFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	rel, err = workspaceTarget(target, "", false)
	if err != nil {
		return err
	}
	dir, err := openWorkspacePath(root, rel, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), "paseo.json", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	out := os.NewFile(uintptr(fd), "paseo.json")
	_, copyErr := io.CopyN(out, file, info.Size())
	return errors.Join(copyErr, out.Close())
}

func resolveWorkspaceGitDiffRange(
	checkout string,
	req workspaceGitRequest,
	run func(cwd string, args ...string) (string, error),
	defaultBaseRef func(knownPrimaryHead string) (string, bool, error),
	resolveBranch func(ref string, remote bool) (string, string, error),
	resolveExactRef func(full string) (string, bool, error),
) (baseRef, baseSHA, headSHA, mergeBaseSHA string, compareArgs []string, empty bool, err error) {
	headSHA, err = run(checkout, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil && !workerGitExit(err, 1) {
		return "", "", "", "", nil, false, err
	}
	if headSHA != "" && !workspaceGitOID.MatchString(headSHA) {
		return "", "", "", "", nil, false, errWorkspaceGit
	}
	emptyTree := func() (string, error) {
		oid, err := run(checkout, "hash-object", "-t", "tree", "/dev/null")
		if err != nil {
			return "", err
		}
		if !workspaceGitOID.MatchString(oid) {
			return "", errWorkspaceGit
		}
		return oid, nil
	}
	resolveBase := func() (string, string, error) {
		if req.Base != "" {
			return resolveBranch(req.Base, true)
		}
		ref, fromOrigin, err := defaultBaseRef("")
		if err != nil || ref == "" {
			return "", "", err
		}
		if fromOrigin {
			return resolveBranch(ref, true)
		}
		oid, found, err := resolveExactRef(ref)
		if err != nil || !found {
			return "", "", err
		}
		return ref, oid, nil
	}
	switch req.Mode {
	case "uncommitted":
		baseSHA = headSHA
		compareBase := headSHA
		if compareBase == "" {
			compareBase, err = emptyTree()
			if err != nil {
				return "", "", "", "", nil, false, err
			}
		}
		return "", baseSHA, headSHA, "", []string{compareBase}, false, nil
	case "base":
		baseRef, baseSHA, err = resolveBase()
		if err != nil {
			return "", "", "", "", nil, false, err
		}
		if headSHA == "" || baseSHA == "" {
			return baseRef, baseSHA, headSHA, "", nil, true, nil
		}
		if baseSHA == headSHA {
			return baseRef, baseSHA, headSHA, headSHA, nil, true, nil
		}
		mergeBaseSHA, err = run(checkout, "merge-base", baseSHA, headSHA)
		if err != nil {
			return "", "", "", "", nil, false, err
		}
		if !workspaceGitOID.MatchString(mergeBaseSHA) {
			return "", "", "", "", nil, false, errWorkspaceGit
		}
		if mergeBaseSHA == headSHA {
			return baseRef, baseSHA, headSHA, mergeBaseSHA, nil, true, nil
		}
		return baseRef, baseSHA, headSHA, mergeBaseSHA, []string{mergeBaseSHA, headSHA}, false, nil
	case "all":
		baseRef, baseSHA, err = resolveBase()
		if err != nil {
			return "", "", "", "", nil, false, err
		}
		if headSHA == "" {
			compareBase, err := emptyTree()
			if err != nil {
				return "", "", "", "", nil, false, err
			}
			return baseRef, baseSHA, headSHA, "", []string{compareBase}, false, nil
		}
		if baseSHA == "" {
			return baseRef, baseSHA, headSHA, "", []string{headSHA}, false, nil
		}
		mergeBaseSHA = headSHA
		if baseSHA != headSHA {
			mergeBaseSHA, err = run(checkout, "merge-base", baseSHA, headSHA)
			if err != nil {
				return "", "", "", "", nil, false, err
			}
			if !workspaceGitOID.MatchString(mergeBaseSHA) {
				return "", "", "", "", nil, false, errWorkspaceGit
			}
		}
		return baseRef, baseSHA, headSHA, mergeBaseSHA, []string{mergeBaseSHA}, false, nil
	default:
		return "", "", "", "", nil, false, errWorkspacePath
	}
}
