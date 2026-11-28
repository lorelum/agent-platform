"""Final-image smoke: real offline Codex/OMP turns, targeted reload and native persistence."""
import hashlib
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.request


def run(*args):
    return subprocess.check_output(args, text=True, timeout=10, stderr=subprocess.STDOUT)


def program_pid(name):
    pid = int(run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "pid", name).strip())
    assert pid > 0, f"{name} has no running PID"
    return pid


def verify_background_extraction():
    # lbzip2 has three coordinator threads in addition to its decompression workers.
    # Background speech extraction must not fan out to every CPU on the host.
    with tempfile.TemporaryDirectory(prefix="resident-extraction-") as directory:
        root = Path(directory)
        payload = bytes(range(256)) * 65536
        source = root / "payload"
        source.write_bytes(payload)
        archive = root / "model.tar.bz2"
        with tarfile.open(archive, "w:bz2") as fixture:
            fixture.add(source, arcname="payload")
        output = root / "output"
        output.mkdir()
        peak_threads = 0
        with subprocess.Popen(["tar", "xf", str(archive), "-C", str(output)],
                              stdout=subprocess.DEVNULL, stderr=subprocess.PIPE) as extraction:
            while extraction.poll() is None:
                try:
                    children = Path(f"/proc/{extraction.pid}/task/{extraction.pid}/children").read_text().split()
                    for pid in children:
                        if Path(f"/proc/{pid}/comm").read_text().strip() == "lbzip2":
                            status = Path(f"/proc/{pid}/status").read_text()
                            threads = next(int(line.split()[1]) for line in status.splitlines() if line.startswith("Threads:"))
                            peak_threads = max(peak_threads, threads)
                except (FileNotFoundError, ProcessLookupError):
                    pass
                time.sleep(0.002)
            assert extraction.returncode == 0, extraction.stderr.read().decode()
        assert hashlib.sha256((output / "payload").read_bytes()).digest() == hashlib.sha256(payload).digest()
        assert 0 < peak_threads <= 4, f"background lbzip2 exceeded one worker: {peak_threads} total threads"
        print(f"Real tar.bz2 extraction preserved payload with bounded workers ({peak_threads} total threads)")


def deadline(_signum, _frame):
    raise TimeoutError("worker smoke exceeded 480 seconds")


signal.signal(signal.SIGALRM, deadline)
signal.alarm(480)
assert run("node", "-p", "process.versions.node.split('.')[0]").strip() == "24"
with open("/etc/os-release") as source:
    assert 'VERSION_ID="13"' in source.read()
verify_background_extraction()
run("codex", "--version")
assert run("omp", "--version").strip() == "omp/19.1.1"
assert os.path.islink("/etc/omp-config/config.yml")
assert os.path.islink("/etc/omp-config/models.yml")
try:
    with open("/etc/omp-config/models.yml", "a") as target:
        target.write("must-not-write")
except OSError:
    pass
else:
    raise AssertionError("OMP credential projection is writable")
# Run the actual initialization entrypoint, substituting only the final process owner.
# This checks file mutations without launching a daemon for every fixture.
with tempfile.TemporaryDirectory(prefix="resident-init-") as fixtures:
    os.makedirs("/etc/codex-config", exist_ok=True)
    with open("/etc/codex-config/config.toml", "w") as target:
        target.write("default")
    paseo_template = json.dumps({"version": 1, "daemon": {"hostnames": ["localhost", "127.0.0.1"]}})
    user_content = json.dumps({"version": 1, "userSetting": "preserve", "agents": {"providers": {"omp": {"enabled": False}}}})
    with open("/etc/codex-config/paseo-config.json", "w") as target:
        target.write(paseo_template)
    os.mkdir(fixtures + "/bin")
    with open(fixtures + "/bin/supervisord", "w") as target:
        target.write("#!/bin/sh\nexit 0\n")
    os.chmod(fixtures + "/bin/supervisord", 0o755)
    for case in ("new", "existing", "user-link", "dangling-link", "legacy-link"):
        fixture = fixtures + "/" + case
        os.makedirs(fixture + "/.codex")
        os.makedirs(fixture + "/.paseo")
        config = fixture + "/.codex/config.toml"
        paseo = fixture + "/.paseo/config.json"
        identity = fixture + "/.paseo/daemon-keypair.json"
        with open(identity, "w") as target:
            target.write("identity-must-not-change")
        if case == "existing":
            for path in (config, paseo):
                with open(path, "w") as target:
                    target.write(user_content)
        elif case in ("user-link", "dangling-link"):
            destination = fixture + "/user-config"
            if case == "user-link":
                with open(destination, "w") as target:
                    target.write(user_content)
            os.symlink(destination, config)
            os.symlink(destination, paseo)
        elif case == "legacy-link":
            os.symlink("/etc/codex-config/config.toml", config)
        for attempt in range(2):
            initialized = subprocess.run(
                ["/usr/local/bin/resident-start"], timeout=10,
                env=dict(os.environ, HOME=fixture, PATH=fixtures + "/bin:" + os.environ["PATH"]),
                stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
            assert initialized.returncode == (1 if case == "dangling-link" else 0), initialized.stderr.decode()
            assert open(identity).read() == "identity-must-not-change"
            if case in ("user-link", "dangling-link"):
                assert os.readlink(config) == destination and os.readlink(paseo) == destination
                assert os.path.exists(destination) == (case == "user-link")
            else:
                assert not os.path.islink(config)
                assert open(config).read() == (user_content if case == "existing" else "default")
                with open(paseo) as source:
                    raw = source.read()
                if attempt == 0:
                    first_config = raw
                else:
                    assert raw == first_config, "Paseo config changed on repeat initialization"
                expected = json.loads(user_content if case == "existing" else paseo_template)
                if case != "existing":
                    expected["agents"] = {"providers": {"omp": {"enabled": True}}}
                expected["pluginsEnabled"] = True
                expected["plugins"] = {"ap-omp": {
                    "source": "directory", "path": "/opt/agents/omp/custom-agent", "enabled": True,
                }}
                assert json.loads(raw) == expected
    print("Initialization: new/existing/user links/dangling links/legacy link/identity preservation passed")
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
                assert "codex-app-server" not in states
                with socket.create_connection(("127.0.0.1", 4600), timeout=2) as connection:
                    connection.sendall((json.dumps({"id": 0, "method": "hello", "params": {
                        "protocolVersion": 4, "token": "invalid-smoke-token"}}) + "\n").encode())
                    denied = json.loads(connection.makefile("rb").readline())
                    assert "error" in denied, "unauthenticated IPC accepted"
                assert socket.socket().connect_ex(("127.0.0.1", 4500)) != 0, "retired direct port is listening"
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
                     "import {connectReloadPaseo} from '/opt/agent-runtime/dist/paseo/client.js'; "
                     "const client = await connectReloadPaseo(); "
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
        assert socket.socket().connect_ex(("127.0.0.1", 4500)) != 0
        time.sleep(3)
        status = run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "status")
        assert all("RUNNING" in line for line in status.splitlines())
        print("Node 24 / Debian 13 / CLI / supervisor / invalid-catalog refusal / "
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
