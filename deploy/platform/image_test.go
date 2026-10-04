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
		Config struct {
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
		foundData, foundCA, foundBinary := false, false, false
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
		if !foundData || !foundCA || !foundBinary {
			t.Fatalf("missing runtime prerequisites: data=%t CA=%t binary=%t", foundData, foundCA, foundBinary)
		}
	})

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
				"--env", "CONTROL_PLANE_K8S_API_URL=http://127.0.0.1:9",
				"--env", "CONTROL_PLANE_K8S_CA_FILE=/etc/ssl/certs/ca-certificates.crt"}
			// A K8s-enabled CP fail-closes without a worker image mapping. Exercise
			// the supported offline initialization path before starting the service.
			initID := "cp-image-init-" + token[:12]
			initArgs := []string{"run", "--name", initID}
			var serviceMount []string
			if mounted {
				volume := "cp-image-test-" + token[:12]
				docker(t, nil, "volume", "create", volume)
				t.Cleanup(func() { docker(t, nil, "volume", "rm", volume) })
				mount := []string{"--mount", "type=volume,src=" + volume + ",dst=/data"}
				initArgs = append(initArgs, mount...)
				serviceMount = mount
			}
			initArgs = append(initArgs, image,
				"--configure-worker-image=codex",
				"--image-repository=ghcr.io/example/codex-worker",
				"--image-tag=baseline-v2.19", "--db=/data/control-plane.db")
			dir := t.TempDir()
			t.Cleanup(func() { docker(t, nil, "rm", "-f", initID) })
			_ = docker(t, nil, initArgs...)
			waitStopped(t, initID)
			logs := string(docker(t, nil, "logs", initID))
			if !strings.Contains(logs, "worker image configured:") {
				t.Fatalf("worker image initialization output: %s", logs)
			}
			if !mounted {
				// The image's ephemeral /data is private to each container. Export the
				// initialized DB from the stopped init container into the service.
				docker(t, nil, "cp", initID+":/data/.", dir)
			}

			// No live cluster/worker is contacted. TCP hello/reconnect behavior is
			// separately exercised by internal/runtime's real socket tests.
			serviceArgs := []string{"-p", "127.0.0.1::8080"}
			serviceArgs = append(serviceArgs, serviceEnv...)
			serviceArgs = append(serviceArgs, serviceMount...)
			serviceArgs = append(serviceArgs, image)
			if mounted {
				serviceArgs = append([]string{"run", "-d"}, serviceArgs...)
			} else {
				serviceArgs = append([]string{"create"}, serviceArgs...)
			}
			id := strings.TrimSpace(string(docker(t, env, serviceArgs...)))
			t.Cleanup(func() { docker(t, nil, "rm", "-f", id) })
			if !mounted {
				copyRuntimeOwnedData(t, dir, id+":/data")
				docker(t, nil, "start", id)
			}

			client := &http.Client{Timeout: time.Second}
			waitReady := func() {
				t.Helper()
				addr := strings.TrimSpace(string(docker(t, nil, "port", id, "8080/tcp")))
				for _, endpoint := range []string{"healthz", "readyz"} {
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
							t.Fatalf("%s not ready; logs: %s", endpoint, docker(t, nil, "logs", id))
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
			}
			waitReady()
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
				file := files[filepath.Base(h.Name)]
				file.present = true
				file.writable = h.Uid == 1000 && h.Gid == 1000
				if h.Name == "control-plane.db" {
					file.writable = file.writable && h.Size > 0
				}
				files[filepath.Base(h.Name)] = file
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
			waitReady() // Same directory/volume: SQLite migrations and recovery rerun.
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

func waitStopped(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		state := strings.TrimSpace(string(docker(t, nil, "inspect", "-f", "{{.State.Status}}", id)))
		if state == "exited" {
			exitCode := strings.TrimSpace(string(docker(t, nil, "inspect", "-f", "{{.State.ExitCode}}", id)))
			if exitCode != "0" {
				t.Fatalf("worker image initialization failed; exit=%s logs: %s", exitCode, docker(t, nil, "logs", id))
			}
			return
		}
		if state != "created" && state != "running" || time.Now().After(deadline) {
			t.Fatalf("worker image initialization did not stop; state=%s logs: %s", state, docker(t, nil, "logs", id))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// docker cp from a host temp directory uses the host uid and can make the DB
// unwritable. Encode the initialized SQLite data as a tar with production
// ownership so the distroless runtime needs no shell/chown step.
func copyRuntimeOwnedData(t *testing.T, source, destination string) {
	t.Helper()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header := &tar.Header{
			Name:    filepath.ToSlash(rel),
			Mode:    int64(info.Mode().Perm()),
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Uid:     1000,
			Gid:     1000,
			Format:  tar.FormatPAX,
		}
		if entry.IsDir() {
			header.Name += "/"
			header.Typeflag = tar.TypeDir
		} else if info.Mode().IsRegular() {
			header.Typeflag = tar.TypeReg
		} else {
			return fmt.Errorf("unexpected SQLite artifact %q (%v)", rel, info.Mode())
		}
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if entry.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(writer, file)
		return err
	}); err != nil {
		t.Fatalf("encode initialized SQLite data: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("finish initialized SQLite archive: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "cp", "-", destination)
	cmd.Stdin = &archive
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker cp stdin: %v; %s", err, output.String())
	}
}
