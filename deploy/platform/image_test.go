package platform_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// Opt-in: CI image-build loads the no-push image and supplies this variable.
// This checks the final image, not Dockerfile text; normal Go tests need no Docker.
func TestControlPlaneImage(t *testing.T) {
	image := os.Getenv("CONTROL_PLANE_TEST_IMAGE")
	if image == "" {
		t.Skip("set CONTROL_PLANE_TEST_IMAGE to test a locally built image")
	}
	var inspected []struct {
		Architecture string
		Config       struct {
			User       string
			Env        []string
			Entrypoint []string
		}
	}
	if err := json.Unmarshal(docker(t, nil, "image", "inspect", image), &inspected); err != nil {
		t.Fatal(err)
	}
	if len(inspected) != 1 {
		t.Fatal("expected exactly one image")
	}
	cfg := inspected[0].Config
	if cfg.User != "1000:1000" || strings.Join(cfg.Entrypoint, " ") != "/usr/local/bin/control-plane" {
		t.Fatalf("unexpected runtime identity/entrypoint: %s %v", cfg.User, cfg.Entrypoint)
	}
	env := make(map[string]string)
	for _, item := range cfg.Env {
		key, value, _ := strings.Cut(item, "=")
		env[key] = value
	}
	for key, want := range map[string]string{
		"CONTROL_PLANE_RUNTIME_TRANSPORT": "tcp",
		"CONTROL_PLANE_DB":                "/data/control-plane.db",
		"CONTROL_PLANE_LISTEN":            ":8080",
	} {
		if env[key] != want {
			t.Errorf("%s = %q, want %q", key, env[key], want)
		}
	}
	for _, key := range []string{"CONTROL_PLANE_NODE", "CONTROL_PLANE_AGENT_RUNTIME", "NODE_VERSION", "NPM_VERSION"} {
		if _, ok := env[key]; ok {
			t.Errorf("development environment variable retained: %s", key)
		}
	}

	t.Run("rootfs", func(t *testing.T) {
		id := strings.TrimSpace(string(docker(t, nil, "create", image)))
		t.Cleanup(func() { docker(t, nil, "rm", "-f", id) })
		archive, err := os.CreateTemp(t.TempDir(), "rootfs-*.tar")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = archive.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", "export", id)
		cmd.Stdout = archive
		if err := cmd.Run(); err != nil {
			t.Fatalf("export rootfs: %v", err)
		}
		if _, err := archive.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		foundData, foundCA, foundBinary, foundConsole := false, false, false, false
		tr := tar.NewReader(archive)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
			base := filepath.Base(name)
			if base == "node" || base == "nodejs" || base == "npm" || base == "npx" || base == "node_modules" || base == "dist" || name == "app/agent-runtime" || strings.HasPrefix(name, "app/agent-runtime/") {
				t.Errorf("development artifact in final image: %s", name)
			}
			switch name {
			case "app/console/index.html":
				foundConsole = h.Size > 0
			case "data":
				foundData = true
				if h.Uid != 1000 || h.Gid != 1000 || h.Mode&0200 == 0 {
					t.Errorf("/data not owned and writable by 1000:1000: %+v", h)
				}
			case "etc/ssl/certs/ca-certificates.crt":
				pem, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				foundCA = x509.NewCertPool().AppendCertsFromPEM(pem)
			case "usr/local/bin/control-plane":
				foundBinary = h.Size > 0 && h.Mode&0111 != 0
				binary, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				file, err := elf.NewFile(bytes.NewReader(binary))
				if err != nil {
					t.Fatal(err)
				}
				for _, prog := range file.Progs {
					if prog.Type == elf.PT_INTERP {
						t.Error("control-plane requires a dynamic ELF interpreter")
					}
				}
			}
		}
		if !foundData || !foundCA || !foundBinary || !foundConsole {
			t.Fatalf("missing runtime prerequisites: data=%t CA=%t binary=%t console=%t", foundData, foundCA, foundBinary, foundConsole)
		}
	})

	t.Run("native-gh", func(t *testing.T) {
		output := docker(t, nil, "run", "--rm", "--network", "none", "--entrypoint", "/usr/local/bin/gh", image, "--version")
		if !strings.HasPrefix(string(output), "gh version 2.97.0 ") {
			t.Fatal("fixed native gh cannot execute in final nonroot/distroless layout")
		}
	})

	fixtureBinary := filepath.Join(t.TempDir(), "kubernetes-fixture")
	buildCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", fixtureBinary, "./testdata/kubernetes-fixture")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+inspected[0].Architecture)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Kubernetes fixture: %v; %s", err, output)
	}

	for _, mounted := range []bool{false, true} {
		t.Run(fmt.Sprintf("sqlite-mounted-%t", mounted), func(t *testing.T) {
			tokenBytes := make([]byte, 24)
			if _, err := rand.Read(tokenBytes); err != nil {
				t.Fatal(err)
			}
			token := hex.EncodeToString(tokenBytes)
			// Only synthetic per-run credentials, passed by environment, never logged.
			env := []string{"CONTROL_PLANE_TOKEN=" + token, "CONTROL_PLANE_K8S_TOKEN=" + token}
			serviceEnv := []string{"--env", "CONTROL_PLANE_TOKEN", "--env", "CONTROL_PLANE_K8S_TOKEN",
				"--env", "CONTROL_PLANE_K8S_API_URL=http://127.0.0.1:18081",
				"--env", "CONTROL_PLANE_K8S_CA_FILE=/etc/ssl/certs/ca-certificates.crt"}
			// Share a container network namespace: host-gateway does not reach
			// the test process across RootlessKit or a Docker Desktop VM.
			fixtureID := strings.TrimSpace(string(docker(t, env, "create",
				"--entrypoint", "/tmp/kubernetes-fixture", "--env", "CONTROL_PLANE_K8S_TOKEN",
				"-p", "127.0.0.1::18081", "-p", "127.0.0.1::8080", image)))
			t.Cleanup(func() { docker(t, nil, "rm", "-f", fixtureID) })
			docker(t, nil, "cp", fixtureBinary, fixtureID+":/tmp/kubernetes-fixture")
			docker(t, nil, "start", fixtureID)

			client := &http.Client{Timeout: time.Second}
			waitReady := func(port, processID string, endpoints ...string) string {
				t.Helper()
				addr := strings.TrimSpace(string(docker(t, nil, "port", fixtureID, port)))
				for _, endpoint := range endpoints {
					deadline := time.Now().Add(30 * time.Second)
					for {
						req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/"+endpoint, nil)
						if err != nil {
							t.Fatal(err)
						}
						req.Header.Set("Authorization", "Bearer "+token)
						res, err := client.Do(req)
						if err == nil {
							_ = res.Body.Close()
							if res.StatusCode == http.StatusOK {
								break
							}
						}
						if time.Now().After(deadline) {
							t.Fatalf("%s not ready; logs: %s", endpoint, docker(t, nil, "logs", processID))
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				return addr
			}
			waitReady("18081/tcp", fixtureID, "api/v1/namespaces/agents/secrets")
			// Management must start on a fresh DB before any resident candidate exists.
			var serviceMount []string
			if mounted {
				volume := "cp-image-test-" + token[:12]
				docker(t, nil, "volume", "create", volume)
				t.Cleanup(func() { docker(t, nil, "volume", "rm", volume) })
				serviceMount = []string{"--mount", "type=volume,src=" + volume + ",dst=/data"}
			}
			dir := t.TempDir()

			// No live cluster/worker is contacted. TCP hello/reconnect behavior is
			// separately exercised by internal/adapters/workerops's real socket tests.
			serviceArgs := []string{"run", "-d", "--network", "container:" + fixtureID}
			serviceArgs = append(serviceArgs, serviceEnv...)
			serviceArgs = append(serviceArgs, serviceMount...)
			serviceArgs = append(serviceArgs, image)
			id := strings.TrimSpace(string(docker(t, env, serviceArgs...)))
			t.Cleanup(func() { docker(t, nil, "rm", "-f", id) })

			addr := waitReady("8080/tcp", id, "healthz", "readyz")
			res, err := client.Get("http://" + addr + "/")
			if err != nil {
				t.Fatal(err)
			}
			page, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			_ = res.Body.Close()
			if err != nil || res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Type"), "text/html") {
				t.Fatalf("console page: status=%d type=%q err=%v", res.StatusCode, res.Header.Get("Content-Type"), err)
			}
			script := regexp.MustCompile(`src="(/assets/[^" ]+\.js)"`).FindSubmatch(page)
			if len(script) != 2 {
				t.Fatal("console page has no bundled script")
			}
			res, err = client.Get("http://" + addr + string(script[1]))
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Type"), "javascript") {
				t.Fatalf("console script: status=%d type=%q", res.StatusCode, res.Header.Get("Content-Type"))
			}
			res, err = client.Get("http://" + addr + "/v1/auth/session")
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("console bypassed API auth: %d", res.StatusCode)
			}
			data := docker(t, nil, "cp", id+":/data/.", "-")
			type sqliteFile struct {
				present, writable bool
			}
			files := make(map[string]sqliteFile)
			tr := tar.NewReader(bytes.NewReader(data))
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				name := filepath.Base(h.Name)
				file := files[name]
				file.present = true
				file.writable = h.Uid == 1000 && h.Gid == 1000
				if name == "control-plane.db" {
					file.writable = file.writable && h.Size > 0
				}
				files[name] = file
			}
			if !files["control-plane.db"].present || !files["control-plane.db"].writable {
				t.Errorf("missing/non-writable SQLite database for uid/gid 1000: %+v", files["control-plane.db"])
			}
			// Session retirement removed the recurring writer that used to keep
			// WAL/SHM alive; if sidecars remain after shutdown they must still be
			// owned by the runtime user.
			for _, name := range []string{"control-plane.db-wal", "control-plane.db-shm"} {
				if file, ok := files[name]; ok && !file.writable {
					t.Errorf("non-writable SQLite artifact for uid/gid 1000: %s %+v", name, file)
				}
			}
			docker(t, nil, "stop", "--time", "2", id)
			docker(t, nil, "start", id)
			waitReady("8080/tcp", id, "healthz", "readyz") // Same directory/volume: migrations and recovery rerun.
			docker(t, nil, "stop", "--time", "2", id)
			docker(t, nil, "cp", id+":/data/.", dir)
			db, err := sql.Open("sqlite", filepath.Join(dir, "control-plane.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var integrity string
			if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
				t.Fatalf("SQLite recovery: integrity=%q err=%v", integrity, err)
			}
		})
	}
}

func docker(t *testing.T, env []string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %v: %v; %s", args, err, stderr.String())
	}
	if len(args) > 0 && args[0] == "logs" {
		out = append(out, stderr.Bytes()...)
	}
	return out
}
