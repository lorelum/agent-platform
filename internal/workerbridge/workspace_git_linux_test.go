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
	"testing"
)

func TestWorkspaceGitWorktree(t *testing.T) {
	testWorkspaceGitWorktree(t, "")
}

func TestWorkspaceGitNamespace(t *testing.T) {
	if os.Getenv("WORKER_BRIDGE_TEST_PID_NAMESPACE") != "1" {
		t.Skip("namespace test not enabled")
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("bubblewrap unavailable: %v", err)
	}
	probe := exec.CommandContext(t.Context(), bwrap, "--unshare-user", "--unshare-pid", "--unshare-net", "--ro-bind", "/", "/", "--", "/bin/true")
	if output, err := probe.CombinedOutput(); err != nil {
		t.Skipf("namespace unavailable: %v: %s", err, output)
	}
	testWorkspaceGitWorktree(t, bwrap)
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
	git := func(ctx context.Context, cwd string, _ []string, args ...string) (string, error) {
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
		if strings.HasPrefix(out, root+"/") {
			out = workspace + strings.TrimPrefix(out, root)
		}
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" {
			out = strings.ReplaceAll(out, "worktree "+root+"/", "worktree /workspace/")
		}
		return out, err
	}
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
