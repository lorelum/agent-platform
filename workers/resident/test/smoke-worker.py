"""Offline Paseo protocol fixture: real Codex/OMP turns, targeted reload and persistence."""
import hashlib
import json
import os
import secrets
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request


def run(*args):
    return subprocess.check_output(args, text=True, timeout=10, stderr=subprocess.STDOUT)


def program_pid(name):
    pid = int(run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "pid", name).strip())
    assert pid > 0, f"{name} has no running PID"
    return pid


def deadline(_signum, _frame):
    raise TimeoutError("worker smoke exceeded 480 seconds")


signal.signal(signal.SIGALRM, deadline)
signal.alarm(480)
with tempfile.TemporaryDirectory(prefix="worker-smoke-") as home:
    token = secrets.token_hex(32)
    token_file = home + "/ipc-token"
    with open(token_file, "w") as target:
        target.write(token)
    # Derive valid native catalog bytes from the repository's pinned baseline, not a mock provider.
    with open("/tmp/source-model-catalog.json") as source:
        catalog = json.load(source)
    model = catalog["models"][0]
    model["slug"] = "ap275-smoke-before"
    model["display_name"] = "AP275 before"
    catalog["models"] = [model]
    catalog_file = "/etc/codex-config/model-catalog.json"
    os.makedirs(os.path.dirname(catalog_file), exist_ok=True)
    with open(catalog_file, "w") as target:
        json.dump(catalog, target)
    os.makedirs(home + "/.codex", exist_ok=True)
    with open(home + "/.codex/config.toml", "w") as target:
        target.write('model = "ap275-smoke-before"\nmodel_catalog_json = "' + catalog_file + '"\n')
    # Test-only native identity fixture; production receives a read-only Secret file.
    os.makedirs(home + "/.paseo", exist_ok=True)
    run("node", "--input-type=module", "-e",
        """
import { randomUUID } from 'node:crypto';
import { join } from 'node:path';
import { loadOrCreateDaemonKeyPair } from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';
import { AgentStorage } from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/agent/agent-storage.js';
const paseoHome = process.argv[1];
await loadOrCreateDaemonKeyPair(paseoHome);
// Page one must contain only filler records, newer than the live OMP targets.
const createdAt = new Date(Date.now() + 86_400_000).toISOString();
const storage = new AgentStorage(join(paseoHome, 'agents'), { child: () => console });
await storage.initialize();
await Promise.all(Array.from({ length: 201 }, () => storage.upsert({
  id: randomUUID(), provider: 'claude', cwd: '/workspace',
  createdAt, updatedAt: createdAt, lastStatus: 'closed',
})));
""", home + "/.paseo")
    password = secrets.token_hex(32)
    env = dict(os.environ, HOME=home, IPC_TOKEN_FILE=token_file,
               PASEO_PASSWORD=password, PASEO_HOME=home + "/.paseo")
    log = open(home + "/supervisor.log", "w+b")
    process = subprocess.Popen(
        ["/usr/local/bin/resident-start"],
        env=env, stdout=log, stderr=subprocess.STDOUT,
    )
    status = "supervisor status not yet available"
    try:
        end = time.monotonic() + 60
        while True:
            if process.poll() is not None:
                raise RuntimeError("supervisord exited before readiness")
            try:
                status = run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "status")
                states = {line.split()[0]: line.split()[1] for line in status.splitlines()}
                assert all(states.get(name) == "RUNNING" for name in
                           ("paseo-daemon", "agent-runtime")), "expected worker processes are not all RUNNING"
                with urllib.request.urlopen("http://127.0.0.1:6767/api/health", timeout=2) as response:
                    assert response.status == 200
                with socket.create_connection(("127.0.0.1", 4600), timeout=2) as connection:
                    stream = connection.makefile("rwb")
                    for ident, method, params in [(1, "hello", {"protocolVersion": 4, "token": token}),
                                                   (2, "ping", {})]:
                        stream.write((json.dumps({"id": ident, "method": method, "params": params}) + "\n").encode())
                        stream.flush()
                        while True:
                            line = stream.readline()
                            if not line:
                                raise RuntimeError("IPC closed before response")
                            reply = json.loads(line)
                            if reply.get("id") == ident:
                                break
                        assert "error" not in reply, "IPC request rejected"
                        assert reply["result"].get("ok" if method == "hello" else "pong") is True
                # Health and IPC can be ready while Paseo is still loading providers.
                native = subprocess.check_output(
                    ["node", "--input-type=module", "-e",
                     "import {connectLocalPaseo} from '/opt/agent-runtime/dist/paseo/client.js'; "
                     "const client = await connectLocalPaseo(); "
                     "try { console.log(JSON.stringify(await client.listProviderModels('codex', {cwd:'/workspace'}))); } "
                     "finally { await client.close(); }"],
                    env=env, text=True, timeout=10, stderr=subprocess.STDOUT,
                )
                models = json.loads(native)
                assert not models.get("error") and any(
                    item["id"] == "ap275-smoke-before" for item in models["models"]
                ), "native Codex catalog is not ready"
                break
            except (AssertionError, OSError, subprocess.SubprocessError) as error:
                if isinstance(error, subprocess.CalledProcessError):
                    status = error.output
                if time.monotonic() >= end:
                    raise TimeoutError(f"worker did not become ready in 60 seconds; supervisor status:\n{status}") from error
                time.sleep(1)
        supervisor_pid = process.pid
        ipc_pid = program_pid("agent-runtime")
        paseo_pid = program_pid("paseo-daemon")
        # Real negative activation: the delivered hash matches, but the catalog has no
        # usable model list. It must be refused before any process operation.
        invalid = json.dumps({"models": [{"display_name": "invalid-without-slug"}]}).encode()
        with open(catalog_file + ".next", "wb") as target:
            target.write(invalid)
        os.replace(catalog_file + ".next", catalog_file)
        with socket.create_connection(("127.0.0.1", 4600), timeout=10) as connection:
            stream = connection.makefile("rwb")
            for ident, method, params in [
                (5, "hello", {"protocolVersion": 4, "token": token}),
                (6, "agent/refresh-codex-catalog", {"catalogSHA256": hashlib.sha256(invalid).hexdigest()}),
            ]:
                stream.write((json.dumps({"id": ident, "method": method, "params": params}) + "\n").encode())
                stream.flush()
                reply = json.loads(stream.readline())
                assert reply.get("id") == ident, "invalid activation reply id mismatch"
                if ident == 6:
                    assert reply["result"]["file"]["status"] == "failed", "invalid catalog activation did not fail"
                else:
                    assert "error" not in reply, "IPC request rejected"
        assert program_pid("paseo-daemon") == paseo_pid, "invalid catalog activation restarted Paseo"
        assert os.path.exists(f"/proc/{paseo_pid}"), "Paseo PID-lock owner did not survive refusal"
        assert program_pid("agent-runtime") == ipc_pid, "invalid catalog activation restarted IPC"
        assert process.poll() is None and process.pid == supervisor_pid
        # Real IPC -> native provider refresh -> Codex model/list, including no sessions.
        model["slug"] = "ap275-smoke-after"
        model["display_name"] = "AP275 after"
        content = json.dumps(catalog).encode()
        with open(catalog_file + ".next", "wb") as target:
            target.write(content)
        os.replace(catalog_file + ".next", catalog_file)
        marker = home + "/writable-layer-marker"
        with open(marker, "w") as target:
            target.write("preserve")
        with socket.create_connection(("127.0.0.1", 4600), timeout=140) as connection:
            stream = connection.makefile("rwb")
            for ident, method, params in [
                (10, "hello", {"protocolVersion": 4, "token": token}),
                (11, "agent/refresh-codex-catalog", {"catalogSHA256": hashlib.sha256(content).hexdigest()}),
                (12, "agent/status", {}),
                # Explicit same-hash retry refreshes without replacing the daemon.
                (13, "agent/refresh-codex-catalog", {"catalogSHA256": hashlib.sha256(content).hexdigest()}),
                (14, "agent/status", {}),
            ]:
                stream.write((json.dumps({"id": ident, "method": method, "params": params}) + "\n").encode())
                stream.flush()
                reply = json.loads(stream.readline())
                assert reply.get("id") == ident and "error" not in reply, "activation IPC rejected"
                if ident in (11, 13):
                    result = reply["result"]
                    assert result["file"]["status"] == "succeeded", result
                    assert result["directories"] == [{"cwd": "/workspace", "status": "succeeded"}], result
                    assert result["sessions"] == [], result
                    assert program_pid("paseo-daemon") == paseo_pid, "catalog activation restarted shared Paseo"
                    assert program_pid("agent-runtime") == ipc_pid, "catalog activation restarted IPC"
                if ident in (12, 14):
                    assert reply["result"] == {"connections": 1}
        subprocess.run(["node", "/tmp/catalog-native-smoke.mjs"], env=env, check=True, timeout=180)
        subprocess.run(["node", "/tmp/omp-native-smoke.mjs"], env=env, check=True, timeout=240)
        assert program_pid("paseo-daemon") == paseo_pid, "native reload changed the shared daemon owner"
        assert process.poll() is None and process.pid == supervisor_pid
        assert program_pid("agent-runtime") == ipc_pid, "IPC PID changed across explicit retry"
        with open(marker) as source:
            assert source.read() == "preserve"
        time.sleep(3)
        status = run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "status")
        assert all("RUNNING" in line for line in status.splitlines())
        print("Offline protocol fixture: invalid-catalog refusal / "
              "targeted catalog activation + native turn/reload / stable daemon and IPC smoke passed")
    except Exception:
        # Bound output and redact ephemeral credentials before exposing child logs.
        log.seek(0, os.SEEK_END)
        log.seek(max(0, log.tell() - 16384))
        tail = log.read().decode("utf-8", errors="replace")
        tail = tail.replace(token, "[REDACTED]").replace(password, "[REDACTED]")
        safe_status = status.replace(token, "[REDACTED]").replace(password, "[REDACTED]")
        print("worker smoke failed; last supervisor status:\n" + safe_status, file=sys.stderr)
        print("supervisor log tail:\n" + tail, file=sys.stderr)
        raise
    finally:
        process.terminate()
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
