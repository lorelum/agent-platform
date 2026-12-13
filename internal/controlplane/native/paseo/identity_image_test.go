package paseo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Exercise the installed, unmodified Paseo against a nested read-only file mount.
func TestIdentityImage(t *testing.T) {
	image := os.Getenv("PASEO_IDENTITY_TEST_IMAGE")
	if image == "" {
		t.Skip("set PASEO_IDENTITY_TEST_IMAGE to test the final Linux worker image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// A temporary random test password, never passed as a Docker command argument.
	passwordValue := rand.Text()
	passwordEnv := "PASEO_PASSWORD=" + passwordValue
	secretValues := []string{passwordValue}
	docker := func(t *testing.T, input []byte, args ...string) []byte {
		t.Helper()
		if len(args) > 0 && args[0] == "run" {
			name := "ap285-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			args = append([]string{"run", "--name", name}, args[1:]...)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				out, err := exec.CommandContext(cleanup, "docker", "rm", "-f", name).CombinedOutput()
				if err != nil && !strings.Contains(string(out), "No such container") {
					t.Error("cleanup identity test container failed")
				}
			})
		}
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Env = append(os.Environ(), passwordEnv)
		cmd.Stdin = bytes.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			detail := stderr.String()
			for _, secret := range secretValues {
				detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
			}
			if len(detail) > 4096 {
				detail = detail[len(detail)-4096:]
			}
			t.Fatalf("identity image operation failed: %v\n%s", err, detail)
		}
		return out
	}
	assets := os.Getenv("PASEO_IDENTITY_TEST_ASSETS_IMAGE")
	if assets == "" {
		t.Fatal("set PASEO_IDENTITY_TEST_ASSETS_IMAGE to test the resident image combination")
	}
	programs := "ap285-programs-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	docker(t, nil, "volume", "create", programs)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := exec.CommandContext(cleanup, "docker", "volume", "rm", "-f", programs).Run(); err != nil {
			t.Error("cleanup test program volume failed")
		}
	})
	programMount := "type=volume,src=" + programs + ",dst=/opt/agents/codex"
	started := time.Now()
	docker(t, nil, "run", "--rm", "--network=none", "--read-only", "--mount", programMount, assets, "/opt/agents/codex")
	t.Logf("identity read-only Codex asset preparation: %s", time.Since(started).Round(time.Millisecond))
	native := `import {loadOrCreateDaemonKeyPair} from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';`
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "new_identity", true: "legacy_import"}[legacy], func(t *testing.T) {
			volume := "ap285-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			docker(t, nil, "volume", "create", volume)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				if err := exec.CommandContext(cleanup, "docker", "volume", "rm", "-f", volume).Run(); err != nil {
					t.Error("cleanup test state volume failed")
				}
			})
			stateMount := "type=volume,src=" + volume + ",dst=/root/.paseo"
			data, err := NewIdentity()
			if err != nil {
				t.Fatal(err)
			}
			if legacy {
				// Native generation represents an existing PVC. Import its bytes, not a new identity.
				data = docker(t, nil, "run", "--rm", "--network=none", "--mount", stateMount, "--entrypoint", "node", image, "--input-type=module", "-e", native+`import fs from 'node:fs'; await loadOrCreateDaemonKeyPair('/root/.paseo');process.stdout.write(fs.readFileSync('/root/.paseo/daemon-keypair.json'));`)
			}
			if err := ValidateIdentity(data); err != nil {
				t.Fatal(err)
			}
			secretFile := filepath.Join(t.TempDir(), IdentityFilename)
			if err := os.WriteFile(secretFile, data, 0600); err != nil {
				t.Fatal(err)
			}
			secretMount := "type=bind,src=" + secretFile + ",dst=" + IdentityPath + ",readonly"
			var id Identity
			if err := json.Unmarshal(data, &id); err != nil {
				t.Fatal(err)
			}
			secretValues = append(secretValues, id.SecretKey, string(data))
			probe := native + fmt.Sprintf(`import nacl from '/opt/worker-deps/node_modules/tweetnacl/nacl-fast.js';const bundle=await loadOrCreateDaemonKeyPair('/root/.paseo');if(bundle.publicKeyB64!==%q || !Buffer.from(nacl.box.keyPair.fromSecretKey(bundle.keyPair.secretKey).publicKey).equals(Buffer.from(bundle.keyPair.publicKey)))process.exit(1);`, id.PublicKey)
			docker(t, nil, "run", "--rm", "--network=none", "--mount", stateMount, "--mount", secretMount, "--entrypoint", "node", image, "--input-type=module", "-e", probe)
			// A separately mounted reference permits safe, explicit old-PVC cleanup.
			if legacy {
				docker(t, []byte(`import pathlib
old=pathlib.Path('/root/.paseo/daemon-keypair.json')
assert old.read_bytes()==pathlib.Path('/run/identity.json').read_bytes()
old.unlink()
`), "run", "--rm", "-i", "--network=none", "--mount", stateMount, "--mount", "type=bind,src="+secretFile+",dst=/run/identity.json,readonly", "--entrypoint", "python3", image)
			}
			script := []byte(identityDaemonProbe)
			// Restart the daemon in place, then verify one native start in its replacement container.
			for _, starts := range []string{"2", "1"} {
				docker(t, script, "run", "--rm", "-i", "--network=none", "--env", "PASEO_PASSWORD", "--mount", stateMount, "--mount", secretMount, "--mount", programMount+",readonly", "--entrypoint", "python3", image, "-", starts)
			}
			if !bytes.Equal(data, mustReadIdentityFile(t, secretFile)) {
				t.Fatal("Paseo mutated the source identity")
			}
			docker(t, []byte(`import pathlib
root=pathlib.Path('/root/.paseo')
key=root/'daemon-keypair.json'
assert not key.exists() or key.stat().st_size==0, 'private identity remains beneath the mount'
assert (root/'user-marker').read_text()=='preserve'
assert not list(root.glob('.daemon-keypair.json.*'))
`), "run", "--rm", "-i", "--network=none", "--mount", stateMount, "--entrypoint", "python3", image)
			invalidFile := filepath.Join(t.TempDir(), "invalid.json")
			if err := os.WriteFile(invalidFile, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			blocked := []byte(identityDaemonCommand + `import pathlib,subprocess
root=pathlib.Path('/root/.paseo')
before=set(root.iterdir())
result=subprocess.run(command,capture_output=True,timeout=10)
assert result.returncode==1
assert result.stdout==b''
assert result.stderr==b'Paseo identity input is missing or invalid\n'
assert set(root.iterdir())==before, 'invalid input caused native state writes'
`)
			docker(t, blocked, "run", "--rm", "-i", "--network=none", "--mount", stateMount, "--mount", "type=bind,src="+invalidFile+",dst="+IdentityPath+",readonly", "--entrypoint", "python3", image)
			if string(mustReadIdentityFile(t, invalidFile)) != "{}" {
				t.Fatal("invalid mounted identity was replaced")
			}
			t.Log("native identity read, explicit import/cleanup, process restart and container replacement passed")
		})
	}
}

func mustReadIdentityFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

const identityDaemonCommand = `import configparser,glob,shlex
config=configparser.ConfigParser(interpolation=None)
config.read('/etc/supervisor/supervisord.conf')
for pattern in config.get('include','files',fallback='').split():
    config.read(glob.glob(pattern,root_dir='/etc/supervisor'))
command=shlex.split(config.get('program:paseo-daemon','command'))
`

const identityDaemonProbe = identityDaemonCommand + `import pathlib, subprocess, os, sys, time, urllib.request, signal
root=pathlib.Path('/root/.paseo')
key=root/'daemon-keypair.json'
identity=key.read_bytes()
try:
    with key.open('ab'): pass
except OSError as error:
    assert error.errno==30, 'unexpected identity write error'
else:
    raise AssertionError('identity mount is writable')
marker=root/'user-marker'
if marker.exists(): assert marker.read_text()=='preserve'
else: marker.write_text('preserve')
server=root/'server-id'
expected_id=server.read_bytes() if server.exists() else None
p=None
try:
    for attempt in range(int(sys.argv[1])):
        p=subprocess.Popen(command,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,start_new_session=True)
        end=time.monotonic()+60
        while True:
            assert p.poll() is None, 'native daemon exited'
            try:
                with urllib.request.urlopen('http://127.0.0.1:6767/api/health',timeout=1) as response: assert response.status==200
                # Health precedes provider loading; wait for a real native catalog query.
                subprocess.run(['paseo','provider','models','codex','--json','--host','127.0.0.1:6767'],check=True,timeout=min(30,max(.1,end-time.monotonic())),stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
                break
            except (OSError,subprocess.SubprocessError):
                if time.monotonic()>=end: raise TimeoutError('native Codex provider readiness')
                time.sleep(.25)
        assert key.read_bytes()==identity
        assert marker.read_text()=='preserve'
        if expected_id is None: expected_id=server.read_bytes()
        assert server.read_bytes()==expected_id
        os.killpg(p.pid,signal.SIGTERM)
        p.wait(timeout=22)
        p=None
finally:
    if p is not None and p.poll() is None:
        os.killpg(p.pid,signal.SIGTERM)
        try: p.wait(timeout=22)
        except subprocess.TimeoutExpired:
            os.killpg(p.pid,signal.SIGKILL)
            p.wait()
`
