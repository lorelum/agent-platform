package workerbridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/workerbridge/internal/proctest"
	"golang.org/x/sys/unix"
)

func TestWorkspaceGitWorktree(t *testing.T) {
	testWorkspaceGitWorktree(t, "")
}

func TestWorkspaceGitNamespace(t *testing.T) {
	if os.Getenv("WORKER_BRIDGE_TEST_PID_NAMESPACE") != "1" {
		t.Skip("namespace test not enabled")
	}
	bwrap := proctest.FindBwrap(t, "--unshare-net")
	testWorkspaceGitWorktree(t, bwrap)
}

func workspaceGitHostRunner(root string) workspaceGitCommand {
	return func(ctx context.Context, cwd string, _ []string, args ...string) (string, error) {
		args = append([]string(nil), args...)
		for i, arg := range args {
			if arg == workspace {
				args[i] = root
			} else if relative, ok := strings.CutPrefix(arg, "/workspace/"); ok {
				args[i] = filepath.Join(root, relative)
			}
		}
		cmd := exec.CommandContext(ctx, "git", workspaceGitArgs(args)...)
		if cwd == workspace {
			cmd.Dir = root
		} else {
			cmd.Dir = filepath.Join(root, strings.TrimPrefix(cwd, "/workspace/"))
		}
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1")
		out, err := readWorkspaceGitOutput(cmd)
		if out != "" {
			lines := strings.Split(out, "\n")
			for i, line := range lines {
				if line == root {
					lines[i] = workspace
				} else if strings.HasPrefix(line, root+"/") {
					lines[i] = workspace + strings.TrimPrefix(line, root)
				}
			}
			out = strings.Join(lines, "\n")
		}
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
			out = strings.ReplaceAll(out, "worktree "+root+"\x00", "worktree /workspace\x00")
			out = strings.ReplaceAll(out, "worktree "+root+"/", "worktree /workspace/")
		}
		return out, err
	}
}

func testWorkspaceGitWorktree(t *testing.T, bwrap string) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(file, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, file), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git := workspaceGitHostRunner(root)
	configure := func(args ...string) {
		t.Helper()
		if _, err := git(t.Context(), "/workspace/repo", nil, args...); err != nil {
			t.Fatal(args, err)
		}
	}
	configure("init", "-b", "main")
	write("repo/pkg/tracked", "base")
	configure("add", ".")
	configure("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "base")
	configure("switch", "-c", "existing")
	write("repo/pkg/paseo.json", "{\"scripts\":{},\"committed\":true}")
	configure("add", "pkg/paseo.json")
	configure("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "own config")
	configure("switch", "main")
	write("repo/pkg/paseo.json", "{\"scripts\":{}}")
	const linked = "/workspace/existing linked"
	if bwrap == "" {
		configure("worktree", "add", "--detach", linked, "main")
	} else {
		if err := os.Mkdir(filepath.Join(root, "existing linked"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := namespaceWorkspaceGit(t.Context(), bwrap, root, "/workspace/repo",
			[]string{"/workspace/repo/.git", linked}, "worktree", "add", "--detach", linked, "main"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "other"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), "/workspace/other", nil, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if bwrap != "" {
		git = func(ctx context.Context, cwd string, writable []string, args ...string) (string, error) {
			return namespaceWorkspaceGit(ctx, bwrap, root, cwd, writable, args...)
		}
	}
	request := workspaceGitRequest{Operation: "create", Project: "/workspace/repo", Cwd: "/workspace/repo/pkg", WorkspaceID: "wks_fixture", Slug: "draft", Ref: "refs/heads/main"}
	created, err := runWorkspaceGit(t.Context(), root, request, git)
	if err != nil {
		t.Fatal(err)
	}
	if created.Cwd != "/workspace/.paseo-worktrees/wks_fixture/draft/pkg" || created.Branch != "draft" || created.Base != "refs/heads/main" {
		t.Fatalf("incorrect placement: %+v", created)
	}
	config, err := os.ReadFile(filepath.Join(root, strings.TrimPrefix(created.Cwd, "/workspace/"), "paseo.json"))
	if err != nil || string(config) != "{\"scripts\":{}}" {
		t.Fatalf("source config not preserved: %q, %v", config, err)
	}
	request.Operation, request.Cwd, request.ExpectedBranch, request.Branch = "rename-first-agent", created.Cwd, "not-current", "existing"
	if result, err := runWorkspaceGit(t.Context(), root, request, git); err != nil || result.Branch != "" {
		t.Fatalf("renamed without an expected-branch match: %+v, %v", result, err)
	}
	request.ExpectedBranch = "draft"
	renamed, err := runWorkspaceGit(t.Context(), root, request, git)
	if err != nil || renamed.Branch != "existing-2" {
		t.Fatalf("rename did not preserve existing branch: %+v, %v", renamed, err)
	}
	request.Operation = "snapshot"
	facts, err := runWorkspaceGit(t.Context(), root, request, git)
	if err != nil || !facts.Dirty || facts.Branch != "existing-2" || facts.Head == "" || facts.Base != "refs/heads/main" {
		t.Fatalf("incorrect worktree snapshot: %+v, %v", facts, err)
	}
	request.Operation = "branches"
	branches, err := runWorkspaceGit(t.Context(), root, request, git)
	found := false
	for _, branch := range branches.Branches {
		found = found || (branch.Ref == "refs/heads/existing-2" && branch.CommitterDate > 0)
	}
	if err != nil || !found {
		t.Fatalf("missing dated branch from worktree: %+v, %v", branches.Branches, err)
	}
	var updates strings.Builder
	for i := range 512 {
		fmt.Fprintf(&updates, "create refs/heads/bulk-%03d HEAD\n", i)
	}
	updates.WriteString("create refs/heads/zz-older HEAD\ncreate refs/remotes/upstream/zz-older HEAD\n")
	updates.WriteString("create refs/heads/refs/remotes/origin/zz-older HEAD\n")
	update := exec.CommandContext(t.Context(), "git", "-C", repo, "update-ref", "--stdin")
	update.Stdin = strings.NewReader(updates.String())
	if output, err := update.CombinedOutput(); err != nil {
		t.Fatalf("seed branches: %v: %s", err, output)
	}
	request.Operation = "validate-branch"
	for _, tc := range []struct{ input, want string }{
		{"zz-older", "refs/heads/zz-older"},
		{"refs/remotes/upstream/zz-older", "refs/remotes/upstream/zz-older"},
		{"refs/remotes/origin/zz-older", ""},
	} {
		request.Ref = tc.input
		result, err := runWorkspaceGit(t.Context(), root, request, git)
		if err != nil || result.Branch != tc.want {
			t.Fatalf("validate %q returned %q, %v; want %q", tc.input, result.Branch, err, tc.want)
		}
	}
	request.WorkspaceID = "wks_other"
	if _, err := runWorkspaceGit(t.Context(), root, request, git); !errors.Is(err, errWorkspacePath) {
		t.Fatalf("other workspace ID accessed managed checkout: %v", err)
	}
	request = workspaceGitRequest{Operation: "create", Project: "/workspace/repo", Cwd: "/workspace/repo/pkg", WorkspaceID: "wks_checkout", Slug: "review", Ref: "refs/heads/existing", Action: "checkout"}
	checkedOut, err := runWorkspaceGit(t.Context(), root, request, git)
	if err != nil || checkedOut.Branch != "existing" {
		t.Fatalf("local checkout failed: %+v, %v", checkedOut, err)
	}
	config, err = os.ReadFile(filepath.Join(root, strings.TrimPrefix(checkedOut.Cwd, "/workspace/"), "paseo.json"))
	if err != nil || string(config) != "{\"scripts\":{},\"committed\":true}" {
		t.Fatalf("checkout config was overwritten: %q, %v", config, err)
	}
	list, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
		Operation: "worktrees", Project: "/workspace/repo", Cwd: "/workspace/repo/pkg",
	}, git)
	if err != nil {
		t.Fatal(err)
	}
	foundLinked := false
	for _, entry := range list.Worktrees {
		if entry.Path == linked {
			foundLinked = entry.BranchName == nil && entry.Head != nil && !entry.ContainsCwd
		}
	}
	if !foundLinked {
		t.Fatalf("missing detached existing checkout: %+v", list.Worktrees)
	}
	attach := workspaceGitRequest{Operation: "attach", Project: "/workspace/repo", Cwd: linked}
	placement, err := runWorkspaceGit(t.Context(), root, attach, git)
	if err != nil || !placement.IsGit || placement.WorktreeRoot != linked ||
		placement.RepoRoot != "/workspace/repo" || placement.Branch != "" {
		t.Fatalf("incorrect attached checkout: %+v, %v", placement, err)
	}
	attach.Project = "/workspace/other"
	if _, err := runWorkspaceGit(t.Context(), root, attach, git); !errors.Is(err, errWorkspacePath) {
		t.Fatalf("attach crossed project common-dir: %v", err)
	}
}

func TestWorkspaceGitClone(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	git := workspaceGitHostRunner(src)
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "base"},
	} {
		if _, err := git(t.Context(), workspace, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(src, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	const remote = "https://github.com/example/demo.git"
	b := &bridge{ctx: t.Context(), uid: "pod", workspace: root, workspaceSlots: make(chan struct{}, 2)}
	for _, tc := range []struct{ cwd, url string }{
		{"/workspace/link", remote}, {"/workspace/../elsewhere", remote},
		{"/workspace/.paseo-worktrees", remote}, {"/workspace", "file:///repo"},
		{"/workspace", "https://example.invalid/owner/demo.git"},
		{"/workspace", "https://github.com/example/..git"},
	} {
		r := httptest.NewRecorder()
		body := fmt.Sprintf(`{"podUid":"pod","operation":"clone","cwd":%q,"url":%q}`, tc.cwd, tc.url)
		b.serve(r, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint, strings.NewReader(body)))
		if r.Code != http.StatusBadRequest {
			t.Fatalf("%+v: status %d", tc, r.Code)
		}
	}

	// Exercise real Git offline: substitute only the transport with a local fixture.
	local := func(cmd *exec.Cmd) (string, error) {
		cmd.Args = append([]string{cmd.Path, "-c", "protocol.file.allow=always",
			"-c", "url.file://" + src + ".insteadOf=" + remote}, cmd.Args[1:]...)
		return readWorkspaceGitOutput(cmd)
	}
	req := workspaceGitRequest{Cwd: workspace, URL: remote}
	got, err := cloneWorkspaceGit(t.Context(), root, req, local)
	if err != nil || !got.IsGit || got.RepoRoot != "/workspace/demo" {
		t.Fatalf("clone = %+v: %v", got, err)
	}
	if head, err := workspaceGitHostRunner(root)(t.Context(), got.RepoRoot, nil, "log", "-1", "--format=%s"); err != nil || head != "base" {
		t.Fatalf("cloned HEAD = %q: %v", head, err)
	}
	r := httptest.NewRecorder()
	b.serve(r, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint, strings.NewReader(
		`{"podUid":"pod","operation":"clone","cwd":"/workspace","url":"`+remote+`"}`)))
	if r.Code != 422 || r.Header().Get("X-AP-Workspace-Git-Error") != "destination_exists" {
		t.Fatalf("existing checkout: %d %v", r.Code, r.Header())
	}

	req.Cwd = "/workspace/demo"
	_, err = cloneWorkspaceGit(t.Context(), root, req, func(cmd *exec.Cmd) (string, error) {
		if err := os.Mkdir(filepath.Join(root, "demo", "demo"), 0700); err != nil {
			t.Fatal(err)
		}
		return local(cmd)
	})
	var gitErr *workspaceGitError
	if !errors.As(err, &gitErr) || gitErr.code != "destination_exists" {
		t.Fatalf("concurrent destination: %v", err)
	}
	if err := os.Remove(src + "/.git/HEAD"); err != nil {
		t.Fatal(err)
	}
	req.Cwd = "/workspace/demo/demo"
	_, err = cloneWorkspaceGit(t.Context(), root, req, local)
	if !errors.As(err, &gitErr) || gitErr.code != "clone_failed" {
		t.Fatalf("missing source: %v", err)
	}
	if files, err := os.ReadDir(filepath.Join(root, "demo", "demo")); err != nil || len(files) != 0 {
		t.Fatalf("destination not empty after failure: %v %v", files, err)
	}
}

func TestWorkspaceGitRejectsWrongPodAndUnknownFields(t *testing.T) {
	b := &bridge{ctx: t.Context(), uid: "pod-a"}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"podUid":"pod-b","operation":"create"}`, http.StatusConflict},
		{`{"podUid":"pod-a","operation":"create","args":["status"]}`, http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		b.serve(response, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint, strings.NewReader(tc.body)))
		if response.Code != tc.status {
			t.Fatalf("got %d, want %d", response.Code, tc.status)
		}
	}
}

func TestWorkspaceGitSnapshotSemantics(t *testing.T) {
	mustGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, out)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	commitFile := func(t *testing.T, dir, rel, content, msg string) string {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", rel)
		mustGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", msg)
		return mustGit(t, dir, "rev-parse", "HEAD")
	}
	assertUpstreamCounts := func(t *testing.T, got workspaceGitResult, wantUpstream string, wantAhead, wantBehind *int) {
		t.Helper()
		if got.Upstream != wantUpstream {
			t.Fatalf("Upstream = %q, want %q (full: %+v)", got.Upstream, wantUpstream, got)
		}
		if (got.AheadOfUpstream == nil) != (wantAhead == nil) || (wantAhead != nil && *got.AheadOfUpstream != *wantAhead) {
			t.Fatalf("AheadOfUpstream = %v, want %v (full: %+v)", got.AheadOfUpstream, wantAhead, got)
		}
		if (got.BehindOfUpstream == nil) != (wantBehind == nil) || (wantBehind != nil && *got.BehindOfUpstream != *wantBehind) {
			t.Fatalf("BehindOfUpstream = %v, want %v (full: %+v)", got.BehindOfUpstream, wantBehind, got)
		}
	}
	intPtr := func(v int) *int { return &v }

	t.Run("unborn-head", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		git := workspaceGitHostRunner(root)
		got, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if !got.IsGit || got.Branch != "main" || got.Head != "" || got.HasRemote || got.Dirty || got.Base != "" || got.Ahead != 0 || got.Behind != 0 {
			t.Fatalf("unexpected unborn snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "", nil, nil)
		if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil || !got.Dirty || got.Head != "" {
			t.Fatalf("expected dirty unborn snapshot, got %+v, %v", got, err)
		}
	})

	t.Run("remote-upstream-base-and-gone", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		baseOID := commitFile(t, repo, "a.txt", "1", "c1")
		mustGit(t, repo, "remote", "add", "origin", "https://example.invalid/repo.git")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/main", baseOID)
		mustGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

		// Remote configured, no upstream on main (HasRemote=true, Upstream="").
		git := workspaceGitHostRunner(root)
		got, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if !got.HasRemote || got.Branch != "main" || got.Head != baseOID || got.Base != "refs/remotes/origin/main" || got.Ahead != 0 || got.Behind != 0 {
			t.Fatalf("unexpected remote-no-upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "", nil, nil)

		// Advance origin/main by 2 commits; create feature from baseOID with 0/0 remote upstream.
		mustGit(t, repo, "switch", "-c", "origin-adv", baseOID)
		commitFile(t, repo, "m1.txt", "1", "m1")
		originMainOID := commitFile(t, repo, "m2.txt", "2", "m2")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/main", originMainOID)

		mustGit(t, repo, "switch", "-c", "feature", baseOID)
		featStartOID := commitFile(t, repo, "f0.txt", "0", "f0")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/feature", featStartOID)
		mustGit(t, repo, "config", "branch.feature.remote", "origin")
		mustGit(t, repo, "config", "branch.feature.merge", "refs/heads/feature")

		// Remote upstream 0/0 with base == upstream == HEAD.
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "refs/remotes/origin/feature",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if !got.HasRemote || got.Head != featStartOID || got.Base != "refs/remotes/origin/feature" || got.Ahead != 0 || got.Behind != 0 {
			t.Fatalf("unexpected 0/0 remote upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "refs/remotes/origin/feature", intPtr(0), intPtr(0))

		// Diverge feature vs origin/feature (2 ahead, 1 behind) and vs origin/main (3 ahead, 2 behind).
		mustGit(t, repo, "switch", "-c", "remote-feat-tip", featStartOID)
		remoteFeatOID := commitFile(t, repo, "rf1.txt", "1", "rf1")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/feature", remoteFeatOID)
		mustGit(t, repo, "switch", "feature")
		commitFile(t, repo, "f1.txt", "1", "f1")
		featTipOID := commitFile(t, repo, "f2.txt", "2", "f2")

		// base == upstream (diverged): both should be 2 ahead, 1 behind.
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "origin/feature",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Head != featTipOID || got.Base != "refs/remotes/origin/feature" || got.Ahead != 2 || got.Behind != 1 {
			t.Fatalf("unexpected base==upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "refs/remotes/origin/feature", intPtr(2), intPtr(1))

		// base != upstream (default base via origin/HEAD -> refs/remotes/origin/main): 3 ahead, 2 behind.
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Base != "refs/remotes/origin/main" || got.Ahead != 3 || got.Behind != 2 {
			t.Fatalf("unexpected base!=upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "refs/remotes/origin/feature", intPtr(2), intPtr(1))

		// base == HEAD while upstream != HEAD.
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "feature",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Base != "refs/heads/feature" || got.Ahead != 0 || got.Behind != 0 {
			t.Fatalf("unexpected base==HEAD snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "refs/remotes/origin/feature", intPtr(2), intPtr(1))

		// Gone upstream: delete refs/remotes/origin/feature while branch config remains.
		mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/feature")
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if !got.HasRemote || got.Base != "refs/remotes/origin/main" || got.Ahead != 3 || got.Behind != 2 {
			t.Fatalf("unexpected gone-upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "", nil, nil)

		// Missing base & non-commit ref errors.
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "does-not-exist",
		}, git); !errors.Is(err, errWorkspaceGitBranchNotFound) {
			t.Fatalf("missing base error = %v, want errWorkspaceGitBranchNotFound", err)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "bad..ref",
		}, git); !errors.Is(err, errWorkspacePath) {
			t.Fatalf("invalid base error = %v, want errWorkspacePath", err)
		}
		blobOID := mustGit(t, repo, "rev-parse", "HEAD:a.txt")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/not-a-commit", blobOID)
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "refs/remotes/origin/not-a-commit",
		}, git); !errors.Is(err, errWorkspaceGit) {
			t.Fatalf("non-commit base error = %v, want errWorkspaceGit", err)
		}
	})

	t.Run("no-remote-and-local-upstream", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		baseOID := commitFile(t, repo, "base.txt", "base", "base")
		commitFile(t, repo, "main1.txt", "m1", "m1")
		mustGit(t, repo, "switch", "-c", "topic", baseOID)
		commitFile(t, repo, "t1.txt", "t1", "t1")
		topicOID := commitFile(t, repo, "t2.txt", "t2", "t2")
		git := workspaceGitHostRunner(root)

		// HasRemote=false, Upstream="", missing origin/HEAD -> defaultBase falls back to HEAD (refs/heads/topic).
		got, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.HasRemote || got.Branch != "topic" || got.Head != topicOID || got.Base != "refs/heads/topic" || got.Ahead != 0 || got.Behind != 0 {
			t.Fatalf("unexpected no-remote no-upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "", nil, nil)

		// HasRemote=false, local branch upstream (branch.topic.remote = .).
		mustGit(t, repo, "config", "branch.topic.remote", ".")
		mustGit(t, repo, "config", "branch.topic.merge", "refs/heads/main")
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "main",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.HasRemote || got.Base != "refs/heads/main" || got.Ahead != 2 || got.Behind != 1 {
			t.Fatalf("unexpected local-upstream snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "refs/heads/main", intPtr(2), intPtr(1))
	})

	t.Run("detached-head-and-linked-worktree-fallback", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		c1 := commitFile(t, repo, "a.txt", "1", "c1")
		c2 := commitFile(t, repo, "b.txt", "2", "c2")
		git := workspaceGitHostRunner(root)

		// Linked worktree on a branch when origin/HEAD is absent -> falls back to projectCheckout HEAD (main).
		linkedBranch := filepath.Join(root, "ext-branch")
		mustGit(t, repo, "worktree", "add", "-b", "wt-branch", linkedBranch, c1)
		commitFile(t, linkedBranch, "w.txt", "w", "w1")
		// External linked worktree rejected without workspaceId.
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/ext-branch",
		}, git); !errors.Is(err, errWorkspacePath) {
			t.Fatalf("external worktree without workspaceId = %v, want errWorkspacePath", err)
		}
		got, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/ext-branch", WorkspaceID: "wks_ext",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Branch != "wt-branch" || got.Base != "refs/heads/main" || got.Ahead != 1 || got.Behind != 1 {
			t.Fatalf("unexpected linked branch fallback snapshot: %+v", got)
		}

		// Detached linked worktree with missing origin/HEAD -> falls back to projectCheckout HEAD (main).
		linkedDetached := filepath.Join(root, "ext-detached")
		mustGit(t, repo, "worktree", "add", "--detach", linkedDetached, c1)
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/ext-detached", WorkspaceID: "wks_ext",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Branch != "" || got.Head != c1 || got.Base != "refs/heads/main" || got.Ahead != 0 || got.Behind != 1 {
			t.Fatalf("unexpected detached linked worktree snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "", nil, nil)

		// Detached main checkout: with origin/HEAD -> uses origin/HEAD; without origin/HEAD -> Base empty unless explicit.
		mustGit(t, repo, "remote", "add", "origin", "https://example.invalid/repo.git")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/main", c2)
		mustGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		mustGit(t, repo, "checkout", "--detach", c1)
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Branch != "" || got.Head != c1 || got.Base != "refs/remotes/origin/main" || got.Ahead != 0 || got.Behind != 1 {
			t.Fatalf("unexpected detached main with origin/HEAD snapshot: %+v", got)
		}
		assertUpstreamCounts(t, got, "", nil, nil)

		mustGit(t, repo, "symbolic-ref", "-d", "refs/remotes/origin/HEAD")
		got, err = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if got.Branch != "" || got.Head != c1 || got.Base != "" || got.Ahead != 0 || got.Behind != 0 {
			t.Fatalf("unexpected detached main without origin/HEAD snapshot: %+v", got)
		}
	})

	t.Run("dirty-modified-untracked-and-rename-with-spaces", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		commitFile(t, repo, "a b.txt", "hello", "init")
		git := workspaceGitHostRunner(root)
		req := workspaceGitRequest{Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo"}

		got, err := runWorkspaceGit(t.Context(), root, req, git)
		if err != nil || got.Dirty {
			t.Fatalf("expected clean repo, got %+v, %v", got, err)
		}
		// Untracked.
		if err := os.WriteFile(filepath.Join(repo, "new file.txt"), []byte("u"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err = runWorkspaceGit(t.Context(), root, req, git); err != nil || !got.Dirty {
			t.Fatalf("expected dirty (untracked), got %+v, %v", got, err)
		}
		if err := os.Remove(filepath.Join(repo, "new file.txt")); err != nil {
			t.Fatal(err)
		}
		// Modified tracked.
		if err := os.WriteFile(filepath.Join(repo, "a b.txt"), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err = runWorkspaceGit(t.Context(), root, req, git); err != nil || !got.Dirty {
			t.Fatalf("expected dirty (modified), got %+v, %v", got, err)
		}
		mustGit(t, repo, "checkout", "--", "a b.txt")
		// Staged rename with spaces.
		mustGit(t, repo, "mv", "a b.txt", "c d.txt")
		if got, err = runWorkspaceGit(t.Context(), root, req, git); err != nil || !got.Dirty {
			t.Fatalf("expected dirty (rename with spaces), got %+v, %v", got, err)
		}
	})

	t.Run("large-modified-tracked-repo-stays-under-1mib-and-limit-enforced", func(t *testing.T) {
		seedTracked := func(t *testing.T, repo string, count int, prefix string) {
			t.Helper()
			mustGit(t, repo, "init", "-b", "main")
			hashCmd := exec.CommandContext(t.Context(), "git", "-C", repo, "hash-object", "-w", "--stdin")
			hashCmd.Stdin = strings.NewReader("payload\n")
			blobBytes, err := hashCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("hash-object: %v: %s", err, blobBytes)
			}
			blobOID := strings.TrimSpace(string(blobBytes))
			var indexInput strings.Builder
			for i := range count {
				fmt.Fprintf(&indexInput, "100644 blob %s\t%s/file-%05d.txt\n", blobOID, prefix, i)
			}
			idxCmd := exec.CommandContext(t.Context(), "git", "-C", repo, "update-index", "--index-info")
			idxCmd.Stdin = strings.NewReader(indexInput.String())
			if out, err := idxCmd.CombinedOutput(); err != nil {
				t.Fatalf("update-index: %v: %s", err, out)
			}
			mustGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "bulk")
		}

		// 7,000 tracked dirty entries (~385 KiB in porcelain=v1 -z; would exceed 1 MiB in porcelain=v2).
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		seedTracked(t, repo, 7000, "dir-with-a-moderately-long-name-01234567")
		git := workspaceGitHostRunner(root)
		got, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatalf("expected large v1 status to succeed under 1 MiB, got err: %v", err)
		}
		if !got.Dirty {
			t.Fatalf("expected Dirty=true for 7000 modified tracked entries, got %+v", got)
		}

		// Exceeding 1 MiB must still fail closed with errWorkspaceLimit.
		bigRoot := t.TempDir()
		bigRepo := filepath.Join(bigRoot, "repo")
		if err := os.MkdirAll(bigRepo, 0700); err != nil {
			t.Fatal(err)
		}
		seedTracked(t, bigRepo, 10000, strings.TrimSuffix(strings.Repeat("segment123/", 10), "/"))
		bigGit := workspaceGitHostRunner(bigRoot)
		if _, err := runWorkspaceGit(t.Context(), bigRoot, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, bigGit); !errors.Is(err, errWorkspaceLimit) {
			t.Fatalf("expected errWorkspaceLimit when status exceeds 1 MiB, got %v", err)
		}
	})

	t.Run("prefix-subtree-over-1mib-does-not-413", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		c1 := commitFile(t, repo, "a.txt", "1", "init")
		var refBatch strings.Builder
		// 14,000 refs/heads/feature/* entries (~1.2 MiB if enumerated unbounded by for-each-ref).
		for i := range 14000 {
			fmt.Fprintf(&refBatch, "create refs/heads/feature/sub-branch-name-padding-%05d %s\n", i, c1)
		}
		fmt.Fprintf(&refBatch, "create refs/remotes/origin/feature %s\n", c1)
		updateCmd := exec.CommandContext(t.Context(), "git", "-C", repo, "update-ref", "--stdin")
		updateCmd.Stdin = strings.NewReader(refBatch.String())
		if out, err := updateCmd.CombinedOutput(); err != nil {
			t.Fatalf("update-ref --stdin: %v: %s", err, out)
		}
		git := workspaceGitHostRunner(root)

		validated, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "validate-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Ref: "feature",
		}, git)
		if err != nil || validated.Branch != "refs/remotes/origin/feature" {
			t.Fatalf("validate-branch(feature) = %+v, %v; want refs/remotes/origin/feature", validated, err)
		}
		snap, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "feature",
		}, git)
		if err != nil || snap.Base != "refs/remotes/origin/feature" {
			t.Fatalf("snapshot(base=feature) = %+v, %v; want refs/remotes/origin/feature", snap, err)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo", Base: "refs/heads/feature",
		}, git); !errors.Is(err, errWorkspaceGitBranchNotFound) {
			t.Fatalf("snapshot(base=refs/heads/feature) err = %v, want errWorkspaceGitBranchNotFound", err)
		}
	})

	t.Run("ambiguous-branch-and-tag-consistent-short-name", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "release")
		commitFile(t, repo, "a.txt", "1", "init")
		mustGit(t, repo, "tag", "release", "HEAD")
		git := workspaceGitHostRunner(root)

		snap, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		// Add a linked worktree to also verify attach returns the exact same unambiguous short name.
		wt := filepath.Join(root, "wt")
		mustGit(t, repo, "worktree", "add", "-b", "topic", wt, "HEAD")
		mustGit(t, repo, "tag", "topic", "HEAD")
		attached, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "attach", Project: "/workspace/repo", Cwd: "/workspace/wt",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		wtSnap, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/wt", WorkspaceID: "ws-1",
		}, git)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Branch != "heads/release" {
			t.Fatalf("main snapshot branch = %q, want heads/release", snap.Branch)
		}
		if attached.Branch != "heads/topic" || wtSnap.Branch != attached.Branch {
			t.Fatalf("attach branch %q vs snapshot branch %q, want both heads/topic", attached.Branch, wtSnap.Branch)
		}
	})

	t.Run("dangling-origin-head-does-not-silently-fallback", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "feature")
		commitFile(t, repo, "a.txt", "1", "init")
		mustGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		git := workspaceGitHostRunner(root)

		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "snapshot", Project: "/workspace/repo", Cwd: "/workspace/repo",
		}, git); !errors.Is(err, errWorkspaceGitBranchNotFound) {
			t.Fatalf("snapshot with dangling origin/HEAD err = %v, want errWorkspaceGitBranchNotFound", err)
		}
	})
}

func TestWorkspaceGitOutputReapSubreaper(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkspaceGitOutputReapSubreaperHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "WORKSPACE_GIT_SUBREAPER_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subreaper helper failed: %v\n%s", err, out)
	}
}

func TestWorkspaceGitOutputReapSubreaperHelper(t *testing.T) {
	if os.Getenv("WORKSPACE_GIT_SUBREAPER_HELPER") != "1" {
		return
	}
	bwrap := proctest.FindBwrap(t, "--unshare-net")
	var bwrapRoot string
	if bwrap != "" {
		bwrapRoot = t.TempDir()
		repo := filepath.Join(bwrapRoot, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		initGit := func(args ...string) {
			t.Helper()
			c := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
			c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		initGit("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		oversized := make([]byte, maxWorkspaceFileBytes+4096)
		for i := range oversized {
			oversized[i] = 'x'
		}
		if err := os.WriteFile(filepath.Join(repo, "big.bin"), oversized, 0600); err != nil {
			t.Fatal(err)
		}
		initGit("add", "a.txt", "big.bin")
		initGit("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "init")
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("PR_SET_CHILD_SUBREAPER: %v", err)
	}

	// 1. Leader exits while grandchild still holds stdout open: output preserved, no hang, no zombie/live leak.
	start := time.Now()
	got, err := readWorkspaceGitOutput(exec.CommandContext(t.Context(), "/bin/sh", "-c", "echo hello; sleep 30 & exit 0"))
	if err != nil || got != "hello" {
		t.Fatalf("grandchild-holds-stdout got=(%q, %v), want (\"hello\", nil)", got, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("grandchild-holds-stdout stalled for %s", elapsed)
	}
	proctest.AssertNoRemainingChildren(t, "grandchild-holds-stdout")

	// 2. Non-zero exit preserves ExitError classification.
	_, err = readWorkspaceGitOutput(exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 & exit 7"))
	if !errors.Is(err, errWorkspaceGit) || !workerGitExit(err, 7) {
		t.Fatalf("non-zero exit err = %v, want errWorkspaceGit with exit 7", err)
	}
	proctest.AssertNoRemainingChildren(t, "non-zero-exit")

	// 3. Output limit exceeded kills process group promptly and returns errWorkspaceLimit.
	_, err = readWorkspaceGitOutput(exec.CommandContext(t.Context(), "/bin/sh", "-c",
		fmt.Sprintf("head -c %d /dev/zero | tr '\\0' 'a'", maxWorkspaceFileBytes+4096)))
	if !errors.Is(err, errWorkspaceLimit) {
		t.Fatalf("oversized output err = %v, want errWorkspaceLimit", err)
	}
	proctest.AssertNoRemainingChildren(t, "output-limit")

	// 4. Context timeout cancels entire process group cleanly.
	cancelCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	_, err = readWorkspaceGitOutput(exec.CommandContext(cancelCtx, "/bin/sh", "-c", "sleep 30 & wait"))
	if err == nil {
		t.Fatal("expected error on context timeout")
	}
	proctest.AssertNoRemainingChildren(t, "context-timeout")

	// 5. Concurrent long command holding stdout does not block short readWorkspaceGitOutput.
	longDone := make(chan error, 1)
	go func() {
		_, err := readWorkspaceGitOutput(exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 2; echo long"))
		longDone <- err
	}()
	time.Sleep(100 * time.Millisecond)
	shortStart := time.Now()
	shortOut, shortErr := readWorkspaceGitOutput(exec.CommandContext(t.Context(), "/bin/sh", "-c", "echo short"))
	if shortErr != nil || shortOut != "short" {
		t.Fatalf("concurrent short got=(%q, %v), want (\"short\", nil)", shortOut, shortErr)
	}
	if elapsed := time.Since(shortStart); elapsed > 1*time.Second {
		t.Fatalf("short workspace git blocked behind long command: %s", elapsed)
	}
	if err := <-longDone; err != nil {
		t.Fatalf("concurrent long failed: %v", err)
	}
	proctest.AssertNoRemainingChildren(t, "concurrent-long-short")

	// 6. Real bwrap --unshare-user --unshare-pid workspace git: normal, non-zero, oversized, and mid-flight cancel.
	if bwrap != "" {
		for range 5 {
			out, err := namespaceWorkspaceGit(t.Context(), bwrap, bwrapRoot, "/workspace/repo", nil, "rev-parse", "--show-toplevel")
			if err != nil || out != "/workspace/repo" {
				t.Fatalf("namespaceWorkspaceGit got=(%q, %v), want (\"/workspace/repo\", nil)", out, err)
			}
		}
		proctest.AssertNoRemainingChildren(t, "real-bwrap-workspace-git-normal")

		// Real bwrap + git non-zero exit (exit 128).
		_, err := namespaceWorkspaceGit(t.Context(), bwrap, bwrapRoot, "/workspace/repo", nil, "rev-parse", "--verify", "refs/heads/does-not-exist")
		if !errors.Is(err, errWorkspaceGit) || !workerGitExit(err, 128) {
			t.Fatalf("real bwrap git non-zero err = %v, want errWorkspaceGit exit 128", err)
		}
		proctest.AssertNoRemainingChildren(t, "real-bwrap-workspace-git-nonzero")

		// Real bwrap + git oversized output returns errWorkspaceLimit.
		_, err = namespaceWorkspaceGit(t.Context(), bwrap, bwrapRoot, "/workspace/repo", nil, "show", "HEAD:big.bin")
		if !errors.Is(err, errWorkspaceLimit) {
			t.Fatalf("real bwrap git oversized err = %v, want errWorkspaceLimit", err)
		}
		proctest.AssertNoRemainingChildren(t, "real-bwrap-workspace-git-oversized")

		// Real bwrap mid-flight cancellation after confirmed startup.
		markerDir := t.TempDir()
		startedMarker := filepath.Join(markerDir, "started")
		nsCancelCtx, nsCancel := context.WithCancel(t.Context())
		nsDone := make(chan error, 1)
		go func() {
			cmd := exec.CommandContext(nsCancelCtx, bwrap,
				"--unshare-user", "--unshare-pid", "--unshare-net", "--die-with-parent",
				"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc",
				"--bind", markerDir, markerDir,
				"--", "/bin/sh", "-c", fmt.Sprintf("printf ok > %q; sleep 30 & wait", startedMarker),
			)
			_, err := readWorkspaceGitOutput(cmd)
			nsDone <- err
		}()
		waitDeadline := time.Now().Add(3 * time.Second)
		started := false
		for time.Now().Before(waitDeadline) {
			if _, statErr := os.Stat(startedMarker); statErr == nil {
				started = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !started {
			nsCancel()
			t.Fatal("real bwrap cancel probe did not start within 3s")
		}
		nsCancel()
		select {
		case err := <-nsDone:
			if err == nil {
				t.Fatal("expected error from cancelled real bwrap command")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled real bwrap command did not return within 3s")
		}
		proctest.AssertNoRemainingChildren(t, "real-bwrap-workspace-git-cancel")
	}

	// 7. Cleanup diagnostic is emitted even when business error returns errWorkspaceLimit or non-zero exit.
	{
		var mu sync.Mutex
		var logs []string
		origLog := logWorkspaceGitCleanup
		logWorkspaceGitCleanup = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, fmt.Sprintf(format, args...))
		}
		defer func() { logWorkspaceGitCleanup = origLog }()

		reapBoom := errors.New("reap timed out")

		// Oversized output + cleanup failure: preserves errWorkspaceLimit AND emits diagnostic.
		if _, err := finishWorkspaceGitOutput("", true, nil, errWorkspaceLimit, reapBoom); !errors.Is(err, errWorkspaceLimit) {
			t.Fatalf("oversized + cleanup failure err = %v, want errWorkspaceLimit", err)
		}

		// Non-zero git exit (e.g. exit 1 used as git probe) + cleanup failure: preserves ExitError AND emits diagnostic.
		exitOneErr := exec.Command("/bin/sh", "-c", "exit 1").Run()
		if _, err := finishWorkspaceGitOutput("", false, exitOneErr, nil, reapBoom); !errors.Is(err, errWorkspaceGit) || !workerGitExit(err, 1) {
			t.Fatalf("exit-1 + cleanup failure err = %v, want errWorkspaceGit exit 1", err)
		}

		// No business error + cleanup failure: returns errWorkspaceGit wrapping cleanupErr AND emits diagnostic.
		if _, err := finishWorkspaceGitOutput("ok\n", false, nil, nil, reapBoom); !errors.Is(err, errWorkspaceGit) || !errors.Is(err, reapBoom) {
			t.Fatalf("clean + cleanup failure err = %v, want errWorkspaceGit wrapping reapBoom", err)
		}

		mu.Lock()
		if len(logs) != 3 {
			t.Fatalf("expected 3 cleanup failure diagnostics, got %d: %v", len(logs), logs)
		}
		mu.Unlock()
	}
}

func TestWorkspaceGitCapabilitiesAndErrorHeaders(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	mustGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	mustGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mustGit("add", "a.txt")
	mustGit("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "init")
	mustGit("branch", "other")

	origExec := workspaceGitExec
	workspaceGitExec = func(ctx context.Context, r, cwd string, writable []string, args ...string) (string, error) {
		return workspaceGitHostRunner(r)(ctx, cwd, writable, args...)
	}
	defer func() { workspaceGitExec = origExec }()

	b := &bridge{
		ctx:            t.Context(),
		uid:            "pod-cap",
		workspace:      root,
		workspaceSlots: make(chan struct{}, maxWorkspaceRequests),
	}

	// 1. Capability probe advertises supported operations.
	capRec := httptest.NewRecorder()
	b.serve(capRec, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint,
		strings.NewReader(`{"podUid":"pod-cap","operation":"worktrees-capability"}`)))
	if capRec.Code != http.StatusNoContent {
		t.Fatalf("worktrees-capability status = %d, want 204", capRec.Code)
	}
	for _, header := range []string{
		"X-AP-Workspace-Worktrees",
		"X-AP-Workspace-Git-Diff",
		"X-AP-Workspace-Git-Switch-Branch",
		"X-AP-Workspace-Git-Clone",
	} {
		if got := capRec.Header().Get(header); got != "1" {
			t.Fatalf("header %s = %q, want \"1\"", header, got)
		}
	}

	// 2. Missing branch returns 422 with X-AP-Workspace-Git-Error: branch_not_found and generic body.
	for _, body := range []string{
		`{"podUid":"pod-cap","operation":"switch-branch","project":"/workspace/repo","cwd":"/workspace/repo","branch":"secret-missing-ref"}`,
		`{"podUid":"pod-cap","operation":"diff-meta","project":"/workspace/repo","cwd":"/workspace/repo","mode":"base","base":"secret-missing-base"}`,
		`{"podUid":"pod-cap","operation":"diff-patch","project":"/workspace/repo","cwd":"/workspace/repo","mode":"base","base":"secret-missing-base","paths":["a.txt"]}`,
	} {
		rec := httptest.NewRecorder()
		b.serve(rec, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint, strings.NewReader(body)))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("body=%s status = %d, want 422", body, rec.Code)
		}
		if got := rec.Header().Get("X-AP-Workspace-Git-Error"); got != workspaceGitErrBranchNotFound {
			t.Fatalf("X-AP-Workspace-Git-Error = %q, want %q", got, workspaceGitErrBranchNotFound)
		}
		if rec.Body.String() != "workspace Git operation rejected\n" {
			t.Fatalf("unexpected body %q", rec.Body.String())
		}
	}

	// 3. Dirty working tree returns 422 with X-AP-Workspace-Git-Error: dirty_working_tree and generic body.
	if err := os.WriteFile(filepath.Join(repo, "dirty-secret-name.txt"), []byte("dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dirtyRec := httptest.NewRecorder()
	b.serve(dirtyRec, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint,
		strings.NewReader(`{"podUid":"pod-cap","operation":"switch-branch","project":"/workspace/repo","cwd":"/workspace/repo","branch":"other"}`)))
	if dirtyRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dirty switch status = %d, want 422", dirtyRec.Code)
	}
	if got := dirtyRec.Header().Get("X-AP-Workspace-Git-Error"); got != workspaceGitErrDirtyWorkingTree {
		t.Fatalf("X-AP-Workspace-Git-Error = %q, want %q", got, workspaceGitErrDirtyWorkingTree)
	}
	if dirtyRec.Body.String() != "workspace Git operation rejected\n" {
		t.Fatalf("unexpected dirty body %q", dirtyRec.Body.String())
	}

	// 4. Invalid diff mode, invalid diff-patch paths, and flag-like switch-branch ref return 400.
	for _, body := range []string{
		`{"podUid":"pod-cap","operation":"diff-meta","project":"/workspace/repo","cwd":"/workspace/repo","mode":"bogus"}`,
		`{"podUid":"pod-cap","operation":"diff-patch","project":"/workspace/repo","cwd":"/workspace/repo","mode":"uncommitted","paths":[]}`,
		`{"podUid":"pod-cap","operation":"diff-patch","project":"/workspace/repo","cwd":"/workspace/repo","mode":"uncommitted","paths":["a\u0000b"]}`,
		`{"podUid":"pod-cap","operation":"switch-branch","project":"/workspace/repo","cwd":"/workspace/repo","branch":"--force"}`,
	} {
		rec := httptest.NewRecorder()
		b.serve(rec, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint, strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status = %d, want 400", body, rec.Code)
		}
	}

	// 5. Shutting-down bridge rejects worktrees-capability and git ops with 503.
	shutCtx, shutCancel := context.WithCancel(t.Context())
	shutCancel()
	shutBridge := &bridge{ctx: shutCtx, uid: "pod-cap", workspace: root, workspaceSlots: make(chan struct{}, maxWorkspaceRequests)}
	for _, body := range []string{
		`{"podUid":"pod-cap","operation":"worktrees-capability"}`,
		`{"podUid":"pod-cap","operation":"diff-meta","project":"/workspace/repo","cwd":"/workspace/repo","mode":"uncommitted"}`,
	} {
		rec := httptest.NewRecorder()
		shutBridge.serve(rec, httptest.NewRequest(http.MethodPost, workspaceGitEndpoint, strings.NewReader(body)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("shutdown body=%s status = %d, want 503", body, rec.Code)
		}
	}
}

func TestWorkspaceGitDiffPlumbing(t *testing.T) {
	mustGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, out)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	commitFile := func(t *testing.T, dir, rel, content, msg string) string {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", rel)
		mustGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", msg)
		return mustGit(t, dir, "rev-parse", "HEAD")
	}

	t.Run("diff-meta-modes-unborn-and-errors", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		plain := filepath.Join(root, "plain")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(plain, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		git := workspaceGitHostRunner(root)

		// Unborn HEAD: uncommitted returns staged in raw/numstat and untracked in ls-files; base returns empty.
		if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("line1\n"), 0600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "staged.txt")
		if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("ut\n"), 0600); err != nil {
			t.Fatal(err)
		}
		unbornMeta, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "uncommitted",
		}, git)
		if err != nil || unbornMeta.DiffMeta == nil || unbornMeta.DiffMeta.HeadSHA != "" || unbornMeta.DiffMeta.BaseSHA != "" {
			t.Fatalf("unexpected unborn diff-meta: %+v, %v", unbornMeta, err)
		}
		if !strings.Contains(unbornMeta.DiffMeta.Raw, "\x00staged.txt\x00") ||
			!strings.Contains(unbornMeta.DiffMeta.Numstat, "1\t0\tstaged.txt\x00") ||
			unbornMeta.DiffMeta.Untracked != "untracked.txt\x00" {
			t.Fatalf("unexpected unborn diff-meta payloads: %+v", unbornMeta.DiffMeta)
		}
		unbornBase, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "base",
		}, git)
		if err != nil || unbornBase.DiffMeta == nil || unbornBase.DiffMeta.Raw != "" || unbornBase.DiffMeta.Untracked != "" {
			t.Fatalf("unborn base diff-meta should be empty: %+v, %v", unbornBase, err)
		}
		_ = os.Remove(filepath.Join(repo, "untracked.txt"))

		// Diverged main & feat branches + working tree + untracked edits.
		mergeBase := commitFile(t, repo, "shared.txt", "hello world\n", "base")
		mustGit(t, repo, "switch", "-c", "feat")
		commitFile(t, repo, "feat.txt", "from feat\n", "feat1")
		featHead := commitFile(t, repo, "shared.txt", "hello   world\n", "feat-ws")
		mustGit(t, repo, "switch", "main")
		mainHead := commitFile(t, repo, "main-only.txt", "main only\n", "main2")
		mustGit(t, repo, "switch", "feat")
		if err := os.WriteFile(filepath.Join(repo, "feat.txt"), []byte("from feat\nworking\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "ut.txt"), []byte("u\n"), 0600); err != nil {
			t.Fatal(err)
		}

		// Mode "base": commit-only merge-base..HEAD, no untracked, excludes main-only.txt.
		baseMeta, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "base", Base: "main",
		}, git)
		if err != nil || baseMeta.DiffMeta.BaseSHA != mainHead || baseMeta.DiffMeta.HeadSHA != featHead || baseMeta.DiffMeta.MergeBaseSHA != mergeBase {
			t.Fatalf("unexpected base diff-meta SHAs: %+v, %v", baseMeta.DiffMeta, err)
		}
		if !strings.Contains(baseMeta.DiffMeta.Raw, "\x00feat.txt\x00") ||
			strings.Contains(baseMeta.DiffMeta.Raw, "main-only.txt") ||
			baseMeta.DiffMeta.Untracked != "" {
			t.Fatalf("unexpected base diff-meta content: %+v", baseMeta.DiffMeta)
		}

		// IgnoreWhitespace drops whitespace-only shared.txt from numstat.
		wsMeta, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "base", Base: "main", IgnoreWhitespace: true,
		}, git)
		if err != nil || strings.Contains(wsMeta.DiffMeta.Numstat, "shared.txt") {
			t.Fatalf("ignoreWhitespace numstat should omit shared.txt: %+v, %v", wsMeta.DiffMeta, err)
		}

		// Mode "all": merge-base vs working tree + untracked.
		allMeta, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "all", Base: "main",
		}, git)
		if err != nil || allMeta.DiffMeta.MergeBaseSHA != mergeBase || allMeta.DiffMeta.Untracked != "ut.txt\x00" ||
			!strings.Contains(allMeta.DiffMeta.Numstat, "2\t0\tfeat.txt\x00") {
			t.Fatalf("unexpected all diff-meta: %+v, %v", allMeta.DiffMeta, err)
		}

		// Non-git directory returns isGit: false.
		nonGit, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/plain", Cwd: "/workspace/plain", Mode: "uncommitted",
		}, git)
		if err != nil || nonGit.IsGit || nonGit.DiffMeta != nil {
			t.Fatalf("non-git diff-meta = %+v, %v", nonGit, err)
		}

		// Missing explicit base -> errWorkspaceGitBranchNotFound; unrelated histories -> errWorkspaceGit.
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "base", Base: "no-such-branch",
		}, git); !errors.Is(err, errWorkspaceGitBranchNotFound) {
			t.Fatalf("missing base err = %v, want errWorkspaceGitBranchNotFound", err)
		}
		mustGit(t, repo, "checkout", "--orphan", "orphan")
		mustGit(t, repo, "rm", "-rf", "--quiet", ".")
		commitFile(t, repo, "o.txt", "o\n", "orphan")
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-meta", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "base", Base: "main",
		}, git); !errors.Is(err, errWorkspaceGit) {
			t.Fatalf("unrelated histories err = %v, want errWorkspaceGit", err)
		}
	})

	t.Run("diff-patch-hardening-literal-pathspecs-typechange-and-413", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		// Hostile repo-local diff config must be overridden by diff-patch flags + workspaceGitArgs.
		mustGit(t, repo, "config", "diff.external", "/bin/false")
		mustGit(t, repo, "config", "diff.mnemonicPrefix", "true")
		mustGit(t, repo, "config", "diff.noprefix", "true")
		mustGit(t, repo, "config", "diff.relative", "true")
		mustGit(t, repo, "config", "diff.submodule", "diff")

		commitFile(t, repo, "src/app/users/[id]/page.tsx", "export const a = 1;\n", "bracket")
		if err := os.WriteFile(filepath.Join(repo, ":(bogus)foo"), []byte("before\n"), 0600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "--literal-pathspecs", "add", "--", ":(bogus)foo")
		mustGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "magic")
		commitFile(t, repo, "kind.txt", "regular\n", "regular")
		commitFile(t, repo, "huge.txt", "seed\n", "huge")

		if err := os.WriteFile(filepath.Join(repo, "src/app/users/[id]/page.tsx"), []byte("export const a = 2;\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ":(bogus)foo"), []byte("after\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(repo, "kind.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("src/app/users/[id]/page.tsx", filepath.Join(repo, "kind.txt")); err != nil {
			t.Fatal(err)
		}

		git := workspaceGitHostRunner(root)
		patchRes, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-patch", Project: "/workspace/repo", Cwd: "/workspace/repo/src", Mode: "uncommitted",
			Paths: []string{"src/app/users/[id]/page.tsx", ":(bogus)foo", "kind.txt"},
		}, git)
		if err != nil {
			t.Fatalf("diff-patch failed: %v", err)
		}
		if !strings.HasSuffix(patchRes.Patch, "\n") {
			t.Fatalf("diff-patch must preserve trailing newline: %q", patchRes.Patch)
		}
		for _, want := range []string{
			"diff --git a/src/app/users/[id]/page.tsx b/src/app/users/[id]/page.tsx\n",
			"+export const a = 2;\n",
			"diff --git a/:(bogus)foo b/:(bogus)foo\n",
			"+after\n",
			"deleted file mode 100644\n",
			"new file mode 120000\n",
		} {
			if !strings.Contains(patchRes.Patch, want) {
				t.Fatalf("diff-patch missing %q in:\n%s", want, patchRes.Patch)
			}
		}

		// Oversized patch (> 1 MiB) returns errWorkspaceLimit (HTTP 413) so Central can bisect.
		hugeLine := strings.Repeat("x", 1024) + "\n"
		if err := os.WriteFile(filepath.Join(repo, "huge.txt"), []byte(strings.Repeat(hugeLine, 1200)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-patch", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "uncommitted",
			Paths: []string{"huge.txt"},
		}, git); !errors.Is(err, errWorkspaceLimit) {
			t.Fatalf("oversized diff-patch err = %v, want errWorkspaceLimit", err)
		}

		// > 128 paths rejected with errWorkspacePath.
		tooMany := make([]string, workspaceGitDiffMaxPaths+1)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("f-%d.txt", i)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "diff-patch", Project: "/workspace/repo", Cwd: "/workspace/repo", Mode: "uncommitted", Paths: tooMany,
		}, git); !errors.Is(err, errWorkspacePath) {
			t.Fatalf("too many paths err = %v, want errWorkspacePath", err)
		}
	})
}

func TestWorkspaceGitSwitchBranch(t *testing.T) {
	mustGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v: %s", args, err, out)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	commitFile := func(t *testing.T, dir, rel, content, msg string) string {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "add", rel)
		mustGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", msg)
		return mustGit(t, dir, "rev-parse", "HEAD")
	}

	t.Run("primary-linked-remote-and-errors", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "init", "-b", "main")
		mainOID := commitFile(t, repo, "a.txt", "main\n", "main")
		mustGit(t, repo, "switch", "-c", "feat")
		featOID := commitFile(t, repo, "feat.txt", "feat\n", "feat")
		mustGit(t, repo, "switch", "-c", "remote-src", mainOID)
		remoteOID := commitFile(t, repo, "remote.txt", "remote\n", "remote")
		mustGit(t, repo, "remote", "add", "origin", "https://example.invalid/repo.git")
		mustGit(t, repo, "update-ref", "refs/remotes/origin/remote-only", remoteOID)
		mustGit(t, repo, "update-ref", "refs/remotes/origin/wt-remote", remoteOID)
		mustGit(t, repo, "switch", "main")
		mustGit(t, repo, "branch", "-D", "remote-src")

		baseRunner := workspaceGitHostRunner(root)
		var lastWritable []string
		trackingRunner := func(ctx context.Context, cwd string, writable []string, args ...string) (string, error) {
			if len(writable) > 0 {
				lastWritable = append([]string(nil), writable...)
			}
			return baseRunner(ctx, cwd, writable, args...)
		}

		// 1. Idempotent switch when already on main skips writable mounts.
		lastWritable = nil
		sameRes, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "main",
		}, trackingRunner)
		if err != nil || sameRes.Branch != "main" || sameRes.Head != mainOID || sameRes.Source != "local" {
			t.Fatalf("idempotent switch = %+v, %v", sameRes, err)
		}
		if len(lastWritable) != 0 {
			t.Fatalf("idempotent switch must not use writable mounts, got %v", lastWritable)
		}

		// 2. Local switch on primary checkout mounts only [checkout].
		lastWritable = nil
		swRes, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "feat",
		}, trackingRunner)
		if err != nil || swRes.Branch != "feat" || swRes.Head != featOID || swRes.Source != "local" {
			t.Fatalf("primary local switch = %+v, %v", swRes, err)
		}
		if len(lastWritable) != 1 || lastWritable[0] != "/workspace/repo" {
			t.Fatalf("primary writable mounts = %v, want [/workspace/repo]", lastWritable)
		}

		// 3. Remote-tracking local checkout creates tracking branch without network.
		remRes, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "origin/remote-only",
		}, trackingRunner)
		if err != nil || remRes.Branch != "remote-only" || remRes.Head != remoteOID || remRes.Source != "remote" {
			t.Fatalf("remote-tracking switch = %+v, %v", remRes, err)
		}
		if upstream := mustGit(t, repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); upstream != "origin/remote-only" {
			t.Fatalf("remote-tracking upstream = %q, want origin/remote-only", upstream)
		}

		// 4. Linked managed worktree: local switch uses [gitDir, checkout], remote switch uses [common, checkout].
		created, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "create", Project: "/workspace/repo", Cwd: "/workspace/repo",
			WorkspaceID: "wks_sw", Slug: "wt1", Ref: "refs/heads/main",
		}, trackingRunner)
		if err != nil {
			t.Fatal(err)
		}
		lastWritable = nil
		wtLocal, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: created.Cwd,
			WorkspaceID: "wks_sw", Branch: "feat",
		}, trackingRunner)
		if err != nil || wtLocal.Branch != "feat" || wtLocal.Head != featOID || wtLocal.Source != "local" {
			t.Fatalf("linked worktree local switch = %+v, %v", wtLocal, err)
		}
		if len(lastWritable) != 2 || !strings.HasPrefix(lastWritable[0], "/workspace/repo/.git/worktrees/") || lastWritable[1] != created.WorktreeRoot {
			t.Fatalf("linked local writable mounts = %v, want [gitDir, worktreeRoot]", lastWritable)
		}

		lastWritable = nil
		wtRemote, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: created.Cwd,
			WorkspaceID: "wks_sw", Branch: "refs/remotes/origin/wt-remote",
		}, trackingRunner)
		if err != nil || wtRemote.Branch != "wt-remote" || wtRemote.Head != remoteOID || wtRemote.Source != "remote" {
			t.Fatalf("linked worktree remote switch = %+v, %v", wtRemote, err)
		}
		if len(lastWritable) != 2 || lastWritable[0] != "/workspace/repo/.git" || lastWritable[1] != created.WorktreeRoot {
			t.Fatalf("linked remote writable mounts = %v, want [common, worktreeRoot]", lastWritable)
		}

		// 5. Branch already checked out in another worktree -> errWorkspaceGit (422).
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "wt-remote",
		}, trackingRunner); !errors.Is(err, errWorkspaceGit) {
			t.Fatalf("branch checked out in another worktree err = %v, want errWorkspaceGit", err)
		}

		// 6. Dirty working tree -> errWorkspaceGitDirty (dirty_working_tree).
		if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("dirty\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "main",
		}, trackingRunner); !errors.Is(err, errWorkspaceGitDirty) {
			t.Fatalf("dirty switch err = %v, want errWorkspaceGitDirty", err)
		}
		_ = os.Remove(filepath.Join(repo, "untracked.txt"))

		// 7. Missing branch -> errWorkspaceGitBranchNotFound; flag-like ref -> errWorkspacePath.
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "no-such-branch",
		}, trackingRunner); !errors.Is(err, errWorkspaceGitBranchNotFound) {
			t.Fatalf("missing branch err = %v, want errWorkspaceGitBranchNotFound", err)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "--force",
		}, trackingRunner); !errors.Is(err, errWorkspacePath) {
			t.Fatalf("flag-like ref err = %v, want errWorkspacePath", err)
		}

		// 8. Slash-containing remote name uses configured remote prefix (not naive first '/'); unconfigured remote fails closed.
		mustGit(t, repo, "remote", "add", "team/upstream", "https://example.invalid/team-upstream.git")
		mustGit(t, repo, "update-ref", "refs/remotes/team/upstream/login/oauth", remoteOID)
		mustGit(t, repo, "update-ref", "refs/remotes/ghost/orphan", remoteOID)
		slashRes, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "refs/remotes/team/upstream/login/oauth",
		}, trackingRunner)
		if err != nil || slashRes.Branch != "login/oauth" || slashRes.Head != remoteOID || slashRes.Source != "remote" {
			t.Fatalf("slash-remote switch = %+v, %v", slashRes, err)
		}
		if upstream := mustGit(t, repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); upstream != "team/upstream/login/oauth" {
			t.Fatalf("slash-remote upstream = %q, want team/upstream/login/oauth", upstream)
		}
		if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace/repo", Cwd: "/workspace/repo", Branch: "refs/remotes/ghost/orphan",
		}, trackingRunner); !errors.Is(err, errWorkspaceGit) {
			t.Fatalf("unconfigured remote switch err = %v, want errWorkspaceGit", err)
		}

		// 9. Forged .git pointer inside project or managed root is rejected by live worktree membership check.
		realGitFile, err := os.ReadFile(filepath.Join(root, strings.TrimPrefix(created.WorktreeRoot, "/workspace/"), ".git"))
		if err != nil {
			t.Fatal(err)
		}
		for _, forged := range []struct {
			diskPath, wsPath, wsID string
		}{
			{filepath.Join(repo, "forged-wt"), "/workspace/repo/forged-wt", ""},
			{filepath.Join(root, ".paseo-worktrees", "wks_sw", "forged-wt"), "/workspace/.paseo-worktrees/wks_sw/forged-wt", "wks_sw"},
		} {
			if err := os.MkdirAll(forged.diskPath, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(forged.diskPath, ".git"), realGitFile, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
				Operation: "switch-branch", Project: "/workspace/repo", Cwd: forged.wsPath, WorkspaceID: forged.wsID, Branch: "main",
			}, trackingRunner); !errors.Is(err, errWorkspacePath) {
				t.Fatalf("forged worktree %s switch-branch err = %v, want errWorkspacePath", forged.wsPath, err)
			}
			if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
				Operation: "diff-meta", Project: "/workspace/repo", Cwd: forged.wsPath, WorkspaceID: forged.wsID, Mode: "uncommitted",
			}, trackingRunner); !errors.Is(err, errWorkspacePath) {
				t.Fatalf("forged worktree %s diff-meta err = %v, want errWorkspacePath", forged.wsPath, err)
			}
			if _, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
				Operation: "diff-patch", Project: "/workspace/repo", Cwd: forged.wsPath, WorkspaceID: forged.wsID, Mode: "uncommitted", Paths: []string{"a.txt"},
			}, trackingRunner); !errors.Is(err, errWorkspacePath) {
				t.Fatalf("forged worktree %s diff-patch err = %v, want errWorkspacePath", forged.wsPath, err)
			}
		}
	})

	t.Run("workspace-root-repo-and-paseo-worktrees-shield", func(t *testing.T) {
		root := t.TempDir()
		mustGit(t, root, "init", "-b", "main")
		commitFile(t, root, "root.txt", "main\n", "main")
		mustGit(t, root, "switch", "-c", "other")
		otherOID := commitFile(t, root, "root.txt", "other\n", "other")
		// Branch that tries to create and overwrite files under .paseo-worktrees/.
		mustGit(t, root, "switch", "-c", "poison", "main")
		commitFile(t, root, ".paseo-worktrees/sentinel.txt", "overwrite\n", "poison-create")
		commitFile(t, root, ".paseo-worktrees/keep.txt", "corrupted\n", "poison-overwrite")
		mustGit(t, root, "switch", "main")

		// Exclude .paseo-worktrees/ so managed worktree dir does not mark /workspace dirty.
		if err := os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte(".paseo-worktrees/\n"), 0600); err != nil {
			t.Fatal(err)
		}
		managedDir := filepath.Join(root, ".paseo-worktrees", "wks_shield", "wt")
		if err := os.MkdirAll(managedDir, 0700); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(root, ".paseo-worktrees", "keep.txt")
		if err := os.WriteFile(sentinel, []byte("precious"), 0600); err != nil {
			t.Fatal(err)
		}

		// Test with host runner first (always runs), and real bwrap when available.
		bwrap := proctest.FindBwrap(t, "--unshare-net")
		git := workspaceGitHostRunner(root)
		if bwrap != "" {
			git = func(ctx context.Context, cwd string, writable []string, args ...string) (string, error) {
				return namespaceWorkspaceGit(ctx, bwrap, root, cwd, writable, args...)
			}
		}

		res, err := runWorkspaceGit(t.Context(), root, workspaceGitRequest{
			Operation: "switch-branch", Project: "/workspace", Cwd: "/workspace", Branch: "other",
		}, git)
		if err != nil || res.Branch != "other" || res.Head != otherOID || res.WorktreeRoot != "/workspace" {
			t.Fatalf("switch at /workspace root = %+v, %v", res, err)
		}
		gotSentinel, err := os.ReadFile(sentinel)
		if err != nil || string(gotSentinel) != "precious" {
			t.Fatalf("managed worktree sentinel altered: %q, %v", gotSentinel, err)
		}

		if bwrap != "" {
			// Under real bwrap, --ro-bind-try shields /workspace/.paseo-worktrees from writes during git switch.
			// Note: git switch may exit 0 with checkout warnings on EROFS, so verify the kernel prevented any mutation.
			_, _ = runWorkspaceGit(t.Context(), root, workspaceGitRequest{
				Operation: "switch-branch", Project: "/workspace", Cwd: "/workspace", Branch: "poison",
			}, git)
			if _, statErr := os.Stat(filepath.Join(root, ".paseo-worktrees", "sentinel.txt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("poison file should not exist inside shielded .paseo-worktrees, statErr = %v", statErr)
			}
			gotSentinel, err = os.ReadFile(sentinel)
			if err != nil || string(gotSentinel) != "precious" {
				t.Fatalf("shielded file inside .paseo-worktrees was modified: %q, %v", gotSentinel, err)
			}
		}
	})
}
