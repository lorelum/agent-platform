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
			if relative, ok := strings.CutPrefix(arg, "/workspace/"); ok {
				args[i] = filepath.Join(root, relative)
			}
		}
		cmd := exec.CommandContext(ctx, "git", workspaceGitArgs(args)...)
		cmd.Dir = filepath.Join(root, strings.TrimPrefix(cwd, "/workspace/"))
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := readWorkspaceGitOutput(cmd)
		if out != "" {
			lines := strings.Split(out, "\n")
			for i, line := range lines {
				if strings.HasPrefix(line, root+"/") {
					lines[i] = workspace + strings.TrimPrefix(line, root)
				}
			}
			out = strings.Join(lines, "\n")
		}
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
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
