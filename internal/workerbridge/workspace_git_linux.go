package workerbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const workspaceGitEndpoint = "/v1/workspace/git"
const workspaceGitManagedRoot = workspace + "/.paseo-worktrees"

var (
	errWorkspaceGit               = errors.New("workspace Git operation failed")
	errWorkspaceGitBranchNotFound = fmt.Errorf("workspace Git branch not found: %w", errWorkspaceGit)
	workspaceGitSegment           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	workspaceGitRef               = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_/.-]{0,254}$`)
	workspaceGitOID               = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
)

type workspaceGitRequest struct {
	PodUID         string `json:"podUid"`
	Operation      string `json:"operation"`
	Project        string `json:"project"`
	Cwd            string `json:"cwd"`
	WorkspaceID    string `json:"workspaceId,omitempty"`
	Slug           string `json:"slug,omitempty"`
	Action         string `json:"action,omitempty"`
	Ref            string `json:"ref,omitempty"`
	Base           string `json:"base,omitempty"`
	Branch         string `json:"branch,omitempty"`
	ExpectedBranch string `json:"expectedBranch,omitempty"`
}

type workspaceGitResult struct {
	IsGit            bool                  `json:"isGit"`
	RepoRoot         string                `json:"repoRoot,omitempty"`
	WorktreeRoot     string                `json:"worktreeRoot,omitempty"`
	Cwd              string                `json:"cwd,omitempty"`
	Branch           string                `json:"branch,omitempty"`
	Base             string                `json:"base,omitempty"`
	Head             string                `json:"head,omitempty"`
	HasRemote        bool                  `json:"hasRemote"`
	Upstream         string                `json:"upstream,omitempty"`
	AheadOfUpstream  *int                  `json:"aheadOfUpstream,omitempty"`
	BehindOfUpstream *int                  `json:"behindOfUpstream,omitempty"`
	Dirty            bool                  `json:"dirty"`
	Ahead            int                   `json:"ahead"`
	Behind           int                   `json:"behind"`
	Branches         []workspaceGitBranch  `json:"branches,omitempty"`
	Worktrees        []workspaceGitWorktree `json:"worktrees,omitempty"`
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
	ctx, cancel := context.WithTimeout(r.Context(), startLimit)
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(startLimit))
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
	if req.Operation == "worktrees-capability" {
		w.Header().Set("X-AP-Workspace-Worktrees", "1")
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
	result, err := runWorkspaceGit(ctx, b.workspace, req, isolatedWorkspaceGit)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		if errors.Is(err, errWorkspaceGit) {
			http.Error(w, "workspace Git operation rejected", http.StatusUnprocessableEntity)
		} else {
			workspaceError(w, err)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		panic(http.ErrAbortHandler)
	}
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

func isolatedWorkspaceGit(ctx context.Context, cwd string, writable []string, args ...string) (string, error) {
	return namespaceWorkspaceGit(ctx, bridgeBwrap, workspace, cwd, writable, args...)
}

func namespaceWorkspaceGit(ctx context.Context, bwrap, root, cwd string, writable []string, args ...string) (string, error) {
	// No agent credentials, host config, network, or mounts other than the Worker checkout volume and Git's runtime.
	mounts := []string{"--unshare-user", "--unshare-pid", "--unshare-net", "--die-with-parent",
		"--ro-bind", "/usr/bin/git", "/usr/bin/git", "--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
		"--dev", "/dev", "--proc", "/proc", "--ro-bind", root, workspace}
	for _, dir := range writable {
		mounts = append(mounts, "--bind", path.Join(root, strings.TrimPrefix(dir, workspace+"/")), dir)
	}
	mounts = append(mounts, "--chdir", cwd, "--", "/usr/bin/git")
	cmd := exec.CommandContext(ctx, bwrap, append(mounts, workspaceGitArgs(args)...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_CEILING_DIRECTORIES=/workspace"}
	return readWorkspaceGitOutput(cmd)
}

func workspaceGitArgs(args []string) []string {
	return append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "protocol.allow=never"}, args...)
}

func readWorkspaceGitOutput(cmd *exec.Cmd) (string, error) {
	var out workspaceGitOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if out.exceeded || errors.Is(err, errWorkspaceLimit) {
			return "", errWorkspaceLimit
		}
		return "", fmt.Errorf("%w: %w", errWorkspaceGit, err)
	}
	return strings.TrimSuffix(out.buf.String(), "\n"), nil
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

type workspaceGitRefInfo struct {
	objectType string
	oid        string
}

type workspaceGitHeadInfo struct {
	found      bool
	objectType string
	oid        string
	upstream   string
}

func workspaceGitBranchCandidates(ref string, remote bool) []string {
	if strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/remotes/") {
		return []string{ref}
	}
	refs := []string{"refs/heads/" + ref}
	if remote {
		refs = append(refs, "refs/remotes/"+ref, "refs/remotes/origin/"+ref)
	}
	return refs
}

func parseWorkspaceGitHeadRefs(out, headRef string) (workspaceGitHeadInfo, string, error) {
	var head workspaceGitHeadInfo
	var originHeadSymref string
	if out == "" {
		return head, "", nil
	}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 5 {
			return head, "", errWorkspaceGit
		}
		switch fields[0] {
		case headRef:
			head = workspaceGitHeadInfo{
				found:      true,
				objectType: fields[1],
				oid:        fields[2],
				upstream:   fields[3],
			}
		case "refs/remotes/origin/HEAD":
			originHeadSymref = fields[4]
		}
	}
	return head, originHeadSymref, nil
}

func parseWorkspaceGitRefs(out string) (map[string]workspaceGitRefInfo, error) {
	resolved := make(map[string]workspaceGitRefInfo)
	if out == "" {
		return resolved, nil
	}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			return nil, errWorkspaceGit
		}
		resolved[fields[0]] = workspaceGitRefInfo{
			objectType: fields[1],
			oid:        fields[2],
		}
	}
	return resolved, nil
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
	case "attach", "snapshot", "branches", "validate-branch":
	default:
		if !insideProject && !inManagedRoot {
			return result, errWorkspacePath
		}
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
			case "snapshot", "branches", "validate-branch", "worktrees", "attach":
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
	if req.Operation == "worktrees" || req.Operation == "attach" || external {
		output, err := run(projectCheckout, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return result, err
		}
		worktrees, err := listWorkspaceGitWorktrees(root, req.Cwd, output)
		if err != nil {
			return result, err
		}
		if req.Operation == "worktrees" {
			if checkout != projectCheckout || projectTop != projectCheckout {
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

	resolveRefs := func(refs []string) (map[string]workspaceGitRefInfo, error) {
		args := append([]string{"for-each-ref", "--format=%(refname)%09%(objecttype)%09%(objectname)"}, refs...)
		out, err := run(checkout, args...)
		if err != nil {
			return nil, err
		}
		return parseWorkspaceGitRefs(out)
	}
	resolveBranch := func(ref string, remote bool) (string, string, error) {
		if !workerGitValidRef(ref) {
			return "", "", errWorkspacePath
		}
		refs := workspaceGitBranchCandidates(ref, remote)
		resolved, err := resolveRefs(refs)
		if err != nil {
			return "", "", err
		}
		for _, full := range refs {
			info, ok := resolved[full]
			if !ok {
				continue
			}
			if info.objectType != "commit" || !workspaceGitOID.MatchString(info.oid) {
				return "", "", errWorkspaceGit
			}
			return full, info.oid, nil
		}
		return "", "", errWorkspaceGitBranchNotFound
	}
	currentBranch := func() (string, error) {
		branch, err := run(checkout, "symbolic-ref", "--quiet", "--short", "HEAD")
		if workerGitExit(err, 1) {
			return "", nil
		}
		return branch, err
	}
	defaultBase := func() (string, error) {
		ref, err := run(projectCheckout, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
		if err == nil {
			return ref, nil
		}
		if !workerGitExit(err, 1) && !workerGitExit(err, 128) {
			return "", err
		}
		return run(projectCheckout, "symbolic-ref", "--quiet", "HEAD")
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
		var upstreamCandidate, originHeadSymref string
		if branch, ok := strings.CutPrefix(headRef, "refs/heads/"); ok && branch != "" {
			result.Branch = branch
			args := []string{"for-each-ref", "--format=%(refname)%09%(objecttype)%09%(objectname)%09%(upstream)%09%(symref)", headRef}
			if req.Base == "" {
				args = append(args, "refs/remotes/origin/HEAD")
			}
			out, err := run(checkout, args...)
			if err != nil {
				return result, err
			}
			headInfo, originSymref, err := parseWorkspaceGitHeadRefs(out, headRef)
			if err != nil {
				return result, err
			}
			originHeadSymref = originSymref
			if headInfo.found {
				if headInfo.objectType != "commit" || !workspaceGitOID.MatchString(headInfo.oid) {
					return result, errWorkspaceGit
				}
				result.Head = headInfo.oid
				upstreamCandidate = headInfo.upstream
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
			base := req.Base
			if base == "" {
				if headRef != "" {
					if originHeadSymref != "" {
						base = originHeadSymref
					} else if checkout == projectCheckout {
						base = headRef
					} else {
						base, err = run(projectCheckout, "symbolic-ref", "--quiet", "HEAD")
						if err != nil && !workerGitExit(err, 1) && !workerGitExit(err, 128) {
							return result, err
						}
					}
				} else {
					base, err = defaultBase()
					if err != nil && !workerGitExit(err, 1) && !workerGitExit(err, 128) {
						return result, err
					}
				}
			}
			if upstreamCandidate != "" && !workerGitValidRef(upstreamCandidate) {
				return result, errWorkspacePath
			}
			var baseCandidates []string
			if base != "" {
				if !workerGitValidRef(base) {
					return result, errWorkspacePath
				}
				baseCandidates = workspaceGitBranchCandidates(base, true)
			}
			var queryRefs []string
			seen := make(map[string]struct{}, 1+len(baseCandidates))
			addQuery := func(ref string) {
				if ref == "" {
					return
				}
				if _, ok := seen[ref]; ok {
					return
				}
				seen[ref] = struct{}{}
				queryRefs = append(queryRefs, ref)
			}
			addQuery(upstreamCandidate)
			for _, candidate := range baseCandidates {
				addQuery(candidate)
			}
			var resolved map[string]workspaceGitRefInfo
			if len(queryRefs) == 1 && headRef != "" && queryRefs[0] == headRef {
				resolved = map[string]workspaceGitRefInfo{
					headRef: {objectType: "commit", oid: result.Head},
				}
			} else if len(queryRefs) > 0 {
				resolved, err = resolveRefs(queryRefs)
				if err != nil {
					return result, err
				}
			}
			var upstreamOID string
			if upstreamCandidate != "" {
				if info, ok := resolved[upstreamCandidate]; ok {
					if info.objectType != "commit" || !workspaceGitOID.MatchString(info.oid) {
						return result, errWorkspaceGit
					}
					upstreamOID = info.oid
					result.Upstream = upstreamCandidate
				}
			}
			var baseRef, baseOID string
			if base != "" {
				for _, candidate := range baseCandidates {
					if info, ok := resolved[candidate]; ok {
						if info.objectType != "commit" || !workspaceGitOID.MatchString(info.oid) {
							return result, errWorkspaceGit
						}
						baseRef, baseOID = candidate, info.oid
						break
					}
				}
				if baseRef == "" {
					return result, errWorkspaceGitBranchNotFound
				}
			}
			var upstreamAhead, upstreamBehind int
			if upstreamOID != "" {
				upstreamAhead, upstreamBehind, err = divergence(result.Head, upstreamOID)
				if err != nil {
					return result, err
				}
				result.AheadOfUpstream, result.BehindOfUpstream = &upstreamAhead, &upstreamBehind
			}
			if baseOID != "" {
				if upstreamOID != "" && upstreamOID == baseOID {
					result.Ahead, result.Behind = upstreamAhead, upstreamBehind
				} else {
					result.Ahead, result.Behind, err = divergence(result.Head, baseOID)
					if err != nil {
						return result, err
					}
				}
				result.Base = baseRef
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
			base, err = defaultBase()
			if err != nil {
				return result, err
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
				_, result.Branch, _ = strings.Cut(strings.TrimPrefix(full, "refs/remotes/"), "/")
				if !workerGitValidRef(result.Branch) {
					return result, errWorkspacePath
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
