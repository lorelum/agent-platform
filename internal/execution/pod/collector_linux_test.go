//go:build linux

package pod

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/execution/protocol"
)

// fakeProcs 是可控的任务进程表：Kill 让进程“死亡”，immortal 里的 PID 杀不掉。
type fakeProcs struct {
	mu       sync.Mutex
	alive    []int
	immortal map[int]bool
	killed   []int
}

func (p *fakeProcs) UIDPIDs(uint32) ([]int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.alive...), nil
}

func (p *fakeProcs) Kill(pid int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.killed = append(p.killed, pid)
	if p.immortal[pid] {
		return nil
	}
	out := p.alive[:0]
	for _, a := range p.alive {
		if a != pid {
			out = append(out, a)
		}
	}
	p.alive = out
	return nil
}

type collectorEnv struct {
	c     *Collector
	cl    *protocol.Client
	root  string
	procs *fakeProcs
	hooks *collectHooks
}

type envOpt func(*CollectorConfig)

func newCollectorEnv(t *testing.T, opts ...envOpt) *collectorEnv {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"workspace/candidate", "session", "logs"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := CollectorConfig{
		Key: testKey, Root: root, TaskUID: 1000,
		Dirs:    []string{"workspace/candidate", "session", "logs"},
		Exclude: []string{"workspace/candidate/app/node_modules"},
		Limits:  DefaultCollectLimits,
	}
	for _, o := range opts {
		o(&cfg)
	}
	procs := &fakeProcs{}
	c, err := NewCollector(cfg, procs, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	c.killInterval = time.Millisecond
	hooks := &collectHooks{}
	c.hooks = collectHooks{
		beforeOpen: func(rel string) {
			if hooks.beforeOpen != nil {
				hooks.beforeOpen(rel)
			}
		},
		afterOpen: func(rel string) {
			if hooks.afterOpen != nil {
				hooks.afterOpen(rel)
			}
		},
		afterRead: func(rel string) {
			if hooks.afterRead != nil {
				hooks.afterRead(rel)
			}
		},
	}
	srv := httptest.NewServer(c.Server())
	t.Cleanup(func() { srv.Close(); c.Close() })
	return &collectorEnv{c: c, cl: &protocol.Client{BaseURL: srv.URL, Key: testKey}, root: root, procs: procs, hooks: hooks}
}

func (e *collectorEnv) write(t *testing.T, rel, body string) string {
	t.Helper()
	p := filepath.Join(e.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *collectorEnv) collect(t *testing.T) (protocol.CollectResponse, error) {
	t.Helper()
	return e.cl.Collect(context.Background())
}

func TestCollectSuccessBundleAndManifest(t *testing.T) {
	e := newCollectorEnv(t)
	e.write(t, "workspace/candidate/src/a.txt", "alpha")
	e.write(t, "workspace/candidate/b.txt", "bravo")
	e.write(t, "session/s.jsonl", "{}")
	e.write(t, "logs/task.log", "log")
	// 依赖映射目标与声明目录之外的写入不得进入 bundle。
	e.write(t, "workspace/candidate/app/node_modules/.cache/x", "dep")
	e.write(t, "workspace/other/not-declared", "no")
	e.write(t, "home/.cache/y", "no")

	resp, err := e.collect(t)
	if err != nil {
		t.Fatal(err)
	}
	data, err := e.cl.Bundle(context.Background(), resp)
	if err != nil {
		t.Fatal(err)
	}
	files, manifest := readBundle(t, data)
	want := map[string]string{
		"workspace/candidate/src/a.txt": "alpha",
		"workspace/candidate/b.txt":     "bravo",
		"session/s.jsonl":               "{}",
		"logs/task.log":                 "log",
	}
	if len(files) != len(want) {
		t.Fatalf("bundle files = %v, want %v", files, want)
	}
	for k, v := range want {
		if files[k] != v {
			t.Errorf("%s = %q, want %q", k, files[k], v)
		}
	}
	if len(manifest) != len(want) || len(resp.Files) != len(want) {
		t.Fatalf("manifest = %v, resp.Files = %v", manifest, resp.Files)
	}
	for _, m := range manifest {
		if m.SHA256 != protocol.BodyHash([]byte(want[m.Path])) || m.Size != int64(len(want[m.Path])) {
			t.Errorf("manifest entry wrong: %+v", m)
		}
	}
	if resp.BundleSHA256 != protocol.BodyHash(data) || resp.BundleBytes != int64(len(data)) {
		t.Fatalf("resp = %+v", resp)
	}
}

// 收集拒绝类：各自 422，错误码可区分，且不产出 bundle。
func TestCollectRejections(t *testing.T) {
	big := string(bytes.Repeat([]byte("x"), 33))
	cases := []struct {
		name  string
		setup func(t *testing.T, e *collectorEnv)
		opts  []envOpt
		code  string
	}{
		{"symlink to file", func(t *testing.T, e *collectorEnv) {
			e.write(t, "workspace/candidate/real", "x")
			mustSymlink(t, "real", filepath.Join(e.root, "workspace/candidate/ln"))
		}, nil, protocol.CodeSymlink},
		{"symlink out of root", func(t *testing.T, e *collectorEnv) {
			mustSymlink(t, "/etc/passwd", filepath.Join(e.root, "session/passwd"))
		}, nil, protocol.CodeSymlink},
		{"symlink to directory", func(t *testing.T, e *collectorEnv) {
			mustSymlink(t, "/", filepath.Join(e.root, "logs/rootdir"))
		}, nil, protocol.CodeSymlink},
		{"ancestor of declared dir is a symlink", func(t *testing.T, e *collectorEnv) {
			e.write(t, "inputs/candidate/runtime-card", "secret")
			if err := os.RemoveAll(filepath.Join(e.root, "workspace")); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, "inputs", filepath.Join(e.root, "workspace"))
		}, nil, protocol.CodeSymlink},
		{"declared dir is a symlink", func(t *testing.T, e *collectorEnv) {
			if err := os.RemoveAll(filepath.Join(e.root, "session")); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, "/etc", filepath.Join(e.root, "session"))
		}, nil, protocol.CodeSymlink},
		{"fifo", func(t *testing.T, e *collectorEnv) {
			if err := syscall.Mkfifo(filepath.Join(e.root, "workspace/candidate/pipe"), 0o644); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}, nil, protocol.CodeSpecialFile},
		{"unix socket", func(t *testing.T, e *collectorEnv) {
			l, err := net.Listen("unix", filepath.Join(e.root, "logs/sock"))
			if err != nil {
				t.Skipf("unix socket: %v", err)
			}
			t.Cleanup(func() { l.Close() })
		}, nil, protocol.CodeSpecialFile},
		{"single file too large", func(t *testing.T, e *collectorEnv) {
			e.write(t, "workspace/candidate/small", "ok")
			e.write(t, "workspace/candidate/big", big)
		}, []envOpt{func(c *CollectorConfig) { c.Limits.MaxFileBytes = 32 }}, protocol.CodeFileTooLarge},
		{"total too large", func(t *testing.T, e *collectorEnv) {
			e.write(t, "workspace/candidate/a", "0123456789")
			e.write(t, "session/b", "0123456789")
			e.write(t, "logs/c", "0123456789")
		}, []envOpt{func(c *CollectorConfig) { c.Limits.MaxTotal = 25 }}, protocol.CodeTotalTooLarge},
		{"too many files", func(t *testing.T, e *collectorEnv) {
			for i := range 6 {
				e.write(t, "logs/f"+strconv.Itoa(i), "x")
			}
		}, []envOpt{func(c *CollectorConfig) { c.Limits.MaxEntries = 5 }}, protocol.CodeTooManyFiles},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newCollectorEnv(t, tc.opts...)
			tc.setup(t, e)
			_, err := e.collect(t)
			wantStatus(t, err, 422, tc.code)
			// 整体拒绝：没有任何 bundle 可取。
			if _, err := e.cl.Do(context.Background(), protocol.PathBundle, nil); !protocol.IsStatus(err, 409, protocol.CodeBundleNotReady) {
				t.Fatalf("bundle after rejection: %v", err)
			}
			seen[tc.code] = true
		})
	}
	if len(seen) < 5 {
		t.Fatalf("rejection codes not distinguishable: %v", seen)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
}

// canBypassDAC 探测当前进程能否读 chmod 000 文件，即是否具备 DAC_OVERRIDE（或 root 默认能力）。
func canBypassDAC(t *testing.T) bool {
	t.Helper()
	p := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(p, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err == nil {
		f.Close()
		return true
	}
	return false
}

// 门槛 1 的实测结论：无 DAC_OVERRIDE 时 chmod 000 文件使 collect 整体 422 permission denied；
// 有 DAC_OVERRIDE 时能读到。两个分支各自断言，由进程当前的能力决定走哪个；
// CI（非 root）走前者，`docker run --cap-drop ALL --cap-add DAC_OVERRIDE`（root）走后者。
func TestCollectUnreadableFile(t *testing.T) {
	e := newCollectorEnv(t)
	e.write(t, "workspace/candidate/ok", "ok")
	secret := e.write(t, "workspace/candidate/secret", "TOP")
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatal(err)
	}
	resp, err := e.collect(t)
	if canBypassDAC(t) {
		if err != nil {
			t.Fatalf("with DAC_OVERRIDE collect failed: %v", err)
		}
		data, err := e.cl.Bundle(context.Background(), resp)
		if err != nil {
			t.Fatal(err)
		}
		if files, _ := readBundle(t, data); files["workspace/candidate/secret"] != "TOP" {
			t.Fatalf("chmod 000 file not read: %v", files)
		}
		return
	}
	wantStatus(t, err, 422, protocol.CodeUnreadable)
	var se *protocol.StatusError
	if !errors.As(err, &se) || !bytes.Contains([]byte(se.Msg), []byte("permission denied")) {
		t.Fatalf("message = %v", err)
	}
}

// 普通文件只保留“是否可执行”：0755 → 0755，其余 → 0644；setuid 等特殊位不带出。
func TestCollectKeepsOnlyExecutableBit(t *testing.T) {
	e := newCollectorEnv(t)
	script := e.write(t, "workspace/candidate/build.sh", "#!/bin/sh")
	plain := e.write(t, "workspace/candidate/data.txt", "x")
	suid := e.write(t, "workspace/candidate/suid", "x")
	for p, m := range map[string]os.FileMode{script: 0o755, plain: 0o600, suid: os.ModeSetuid | 0o755} {
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := e.collect(t)
	if err != nil {
		t.Fatal(err)
	}
	data, err := e.cl.Bundle(context.Background(), resp)
	if err != nil {
		t.Fatal(err)
	}
	gz, _ := gzip.NewReader(bytes.NewReader(data))
	modes := map[string]int64{}
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		modes[h.Name] = h.Mode
	}
	want := map[string]int64{
		"workspace/candidate/build.sh": 0o755, "workspace/candidate/data.txt": 0o644, "workspace/candidate/suid": 0o755,
	}
	for name, m := range want {
		if modes[name] != m {
			t.Errorf("%s mode = %o, want %o", name, modes[name], m)
		}
	}
}

func TestCollectUnreadableDirectory(t *testing.T) {
	if canBypassDAC(t) {
		t.Skip("process can bypass DAC; covered by the non-bypass run")
	}
	e := newCollectorEnv(t)
	d := filepath.Join(e.root, "logs/locked")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(d, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(d, 0o755) })
	_, err := e.collect(t)
	wantStatus(t, err, 422, protocol.CodeUnreadable)
}

// 竞态窗口：lstat 之后、open 之后、读完之后被替换/改变，都必须整体失败。
func TestCollectDetectsReplacementRaces(t *testing.T) {
	target := "workspace/candidate/victim"
	setup := func(t *testing.T) (*collectorEnv, string) {
		e := newCollectorEnv(t)
		p := e.write(t, target, "original-content")
		return e, p
	}
	t.Run("swapped to symlink before open", func(t *testing.T) {
		e, p := setup(t)
		e.write(t, "session/secret", "original-content") // 同大小的链接目标
		e.hooks.beforeOpen = func(rel string) {
			if rel == target {
				os.Remove(p)
				os.Symlink(filepath.Join(e.root, "session/secret"), p)
			}
		}
		_, err := e.collect(t)
		wantStatus(t, err, 422, protocol.CodeChanged)
	})
	t.Run("replaced by different inode same size", func(t *testing.T) {
		e, p := setup(t)
		e.hooks.beforeOpen = func(rel string) {
			if rel == target {
				os.Link(p, filepath.Join(e.root, "session/keep")) // 占住旧 inode，避免新文件复用同一 inode 号
				os.Remove(p)
				os.WriteFile(p, []byte("original-content"), 0o644)
			}
		}
		_, err := e.collect(t)
		wantStatus(t, err, 422, protocol.CodeChanged)
	})
	t.Run("resized before open", func(t *testing.T) {
		e, p := setup(t)
		e.hooks.beforeOpen = func(rel string) {
			if rel == target {
				os.WriteFile(p, []byte("short"), 0o644)
			}
		}
		_, err := e.collect(t)
		wantStatus(t, err, 422, protocol.CodeChanged)
	})
	t.Run("swapped to fifo before open does not hang", func(t *testing.T) {
		e, p := setup(t)
		e.hooks.beforeOpen = func(rel string) {
			if rel == target {
				os.Remove(p)
				syscall.Mkfifo(p, 0o644)
			}
		}
		done := make(chan error, 1)
		go func() { _, err := e.collect(t); done <- err }()
		select {
		case err := <-done:
			wantStatus(t, err, 422, protocol.CodeChanged)
		case <-time.After(10 * time.Second):
			t.Fatal("collect hung on FIFO")
		}
	})
	t.Run("grown after open", func(t *testing.T) {
		e, p := setup(t)
		e.hooks.afterOpen = func(rel string) {
			if rel == target {
				f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
				f.WriteString("more")
				f.Close()
			}
		}
		_, err := e.collect(t)
		wantStatus(t, err, 422, protocol.CodeChanged)
	})
	t.Run("grown after read", func(t *testing.T) {
		e, p := setup(t)
		e.hooks.afterRead = func(rel string) {
			if rel == target {
				f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
				f.WriteString("more")
				f.Close()
			}
		}
		_, err := e.collect(t)
		wantStatus(t, err, 422, protocol.CodeChanged)
	})
	t.Run("directory swapped to symlink", func(t *testing.T) {
		e, _ := setup(t)
		e.write(t, "workspace/candidate/sub/f", "x")
		e.hooks.beforeOpen = func(rel string) {
			if rel == "workspace/candidate/sub" {
				os.RemoveAll(filepath.Join(e.root, rel))
				os.Symlink("/etc", filepath.Join(e.root, rel))
			}
		}
		_, err := e.collect(t)
		wantStatus(t, err, 422, protocol.CodeChanged)
	})
}

// 门槛 1：任务 UID 仍有存活进程时 collect → 409；stop 不受此限；停止后 collect 成功。
func TestCollectConflictWhileAliveStopUnaffected(t *testing.T) {
	e := newCollectorEnv(t)
	e.write(t, "workspace/candidate/a", "a")
	e.procs.alive = []int{101, 102, 103}

	_, err := e.collect(t)
	wantStatus(t, err, 409, protocol.CodeProcessesAlive)

	stop, err := e.cl.Stop(context.Background())
	if err != nil {
		t.Fatalf("stop refused while processes alive: %v", err)
	}
	if stop.Killed != 3 || len(stop.Remaining) != 0 {
		t.Fatalf("stop = %+v", stop)
	}
	if _, err := e.collect(t); err != nil {
		t.Fatalf("collect after stop: %v", err)
	}
}

func TestStopReportsSurvivors(t *testing.T) {
	e := newCollectorEnv(t)
	e.c.killRounds = 3
	e.procs.alive = []int{7, 8}
	e.procs.immortal = map[int]bool{8: true}
	stop, err := e.cl.Stop(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(stop.Remaining) != 1 || stop.Remaining[0] != 8 {
		t.Fatalf("stop = %+v", stop)
	}
	// 仍有存活者：collect 保持 409。
	_, err = e.collect(t)
	wantStatus(t, err, 409, protocol.CodeProcessesAlive)
}

func TestBundleBeforeCollectAndAfterDone(t *testing.T) {
	e := newCollectorEnv(t)
	_, err := e.cl.Do(context.Background(), protocol.PathBundle, nil)
	wantStatus(t, err, 409, protocol.CodeBundleNotReady)
}

func TestDoneStopsServe(t *testing.T) {
	e := newCollectorEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.c.Serve(context.Background(), ln) }()
	cl := &protocol.Client{BaseURL: "http://" + ln.Addr().String(), Key: testKey}
	if err := cl.Done(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after /done")
	}
}

func TestCollectorConfigValidation(t *testing.T) {
	base := CollectorConfig{Key: testKey, Root: "/x", TaskUID: 1000, Dirs: []string{"workspace/candidate"}, Limits: DefaultCollectLimits}
	cases := map[string]func(*CollectorConfig){
		"uid zero":           func(c *CollectorConfig) { c.TaskUID = 0 },
		"short key":          func(c *CollectorConfig) { c.Key = []byte("short") },
		"no dirs":            func(c *CollectorConfig) { c.Dirs = nil },
		"dir escapes":        func(c *CollectorConfig) { c.Dirs = []string{"../etc"} },
		"dir absolute":       func(c *CollectorConfig) { c.Dirs = []string{"/etc"} },
		"dir dot":            func(c *CollectorConfig) { c.Dirs = []string{"./workspace"} },
		"exclude escapes":    func(c *CollectorConfig) { c.Exclude = []string{"a/../../b"} },
		"nested dirs":        func(c *CollectorConfig) { c.Dirs = []string{"workspace", "workspace/candidate"} },
		"exclude equals dir": func(c *CollectorConfig) { c.Exclude = []string{"workspace/candidate"} },
		"exclude covers dir": func(c *CollectorConfig) {
			c.Dirs = []string{"workspace/candidate/app"}
			c.Exclude = []string{"workspace/candidate"}
		},
		"non-positive size": func(c *CollectorConfig) { c.Limits.MaxTotal = 0 },
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("base invalid: %v", err)
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := base
			mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestParseStatusAndLinuxProcs(t *testing.T) {
	proc := t.TempDir()
	status := func(pid, uids, state string) {
		d := filepath.Join(proc, pid)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "Name:\tx\nState:\t" + state + "\nUid:\t" + uids + "\nGid:\t0\t0\t0\t0\n"
		if err := os.WriteFile(filepath.Join(d, "status"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	status("10", "1000\t1000\t1000\t1000", "S (sleeping)")
	status("11", "0\t1000\t0\t0", "R (running)")         // effective 匹配
	status("12", "0\t0\t1000\t0", "S (sleeping)")        // saved 匹配
	status("13", "0\t0\t0\t1000", "S (sleeping)")        // fs 匹配
	status("14", "1000\t1000\t1000\t1000", "Z (zombie)") // 僵尸不算存活
	status("15", "2000\t2000\t2000\t2000", "S (sleeping)")
	status("16", "1000\t1000\t1000\t1000", "S (sleeping)")                // self，被排除
	if err := os.MkdirAll(filepath.Join(proc, "99"), 0o755); err != nil { // status 缺失：已退出
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0o755); err != nil {
		t.Fatal(err)
	}

	var killedPIDs []int
	p := &LinuxProcs{ProcRoot: proc, Self: 16, kill: func(pid int, sig syscall.Signal) error {
		if sig != syscall.SIGKILL {
			t.Errorf("signal = %v", sig)
		}
		killedPIDs = append(killedPIDs, pid)
		return syscall.ESRCH
	}}
	got, err := p.UIDPIDs(1000)
	if err != nil {
		t.Fatal(err)
	}
	want := []int{10, 11, 12, 13}
	if len(got) != len(want) {
		t.Fatalf("pids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pids = %v, want %v", got, want)
		}
	}
	if err := p.Kill(10); err != nil {
		t.Fatalf("ESRCH must not be an error: %v", err)
	}
	if len(killedPIDs) != 1 {
		t.Fatalf("killed = %v", killedPIDs)
	}
}

// 真实进程：需要 root 且允许切换到任务 UID。几十个进程，有界。
// 门槛 1 的 Go 层证据；PSA baseline 下的容器上下文见集群集成测试。
func TestRealProcessesStopAndCollect(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to run processes as the task UID")
	}
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep binary")
	}
	const taskUID = 65534
	e := newCollectorEnv(t, func(c *CollectorConfig) { c.TaskUID = taskUID })
	e.c.procs = NewLinuxProcs()
	e.c.killInterval = 20 * time.Millisecond
	if err := os.Chmod(e.root, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"workspace/candidate", "session", "logs"} {
		if err := os.Chmod(filepath.Join(e.root, d), 0o777); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	var processes []*os.Process
	t.Cleanup(func() {
		for _, process := range processes {
			_ = process.Kill()
		}
		wg.Wait()
	})
	const n = 40
	for i := range n {
		cmd := exec.Command("sleep", "300")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: taskUID, Gid: taskUID}}
		if err := cmd.Start(); err != nil {
			if i == 0 && errors.Is(err, syscall.EPERM) {
				t.Skip("task UID switch denied: root also needs SETUID/SETGID permission under the runner policy")
			}
			t.Fatal(err)
		}
		processes = append(processes, cmd.Process)
		wg.Add(1)
		go func() { defer wg.Done(); cmd.Wait() }()
	}

	_, err := e.collect(t)
	wantStatus(t, err, 409, protocol.CodeProcessesAlive)

	stop, err := e.cl.Stop(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stop.Killed < n || len(stop.Remaining) != 0 {
		t.Fatalf("stop = %+v, want >= %d killed and none remaining", stop, n)
	}
	if _, err := e.collect(t); err != nil {
		t.Fatalf("collect after real stop: %v", err)
	}
}
