"""CI-only smoke of the final worker image; no credentials, models or PVCs."""
import json
import os
import secrets
import signal
import socket
import subprocess
import tempfile
import time
import urllib.request


def run(*args):
    return subprocess.check_output(args, text=True, timeout=10)


def deadline(_signum, _frame):
    raise TimeoutError("worker smoke exceeded 90 seconds")


signal.signal(signal.SIGALRM, deadline)
signal.alarm(90)
assert run("node", "-p", "process.versions.node.split('.')[0]").strip() == "24"
with open("/etc/os-release") as source:
    assert 'VERSION_ID="13"' in source.read()
run("codex", "--version")
run("paseo", "--help")
with tempfile.TemporaryDirectory(prefix="worker-smoke-") as home:
    token = secrets.token_hex(32)
    token_file = home + "/ipc-token"
    with open(token_file, "w") as target:
        target.write(token)
    # supervisor config uses this fixed app-server token path in production too.
    with open("/run/codex-ws-token", "w") as target:
        target.write(token)
    env = dict(os.environ, HOME=home, IPC_TOKEN_FILE=token_file,
               PASEO_PASSWORD=secrets.token_hex(32))
    process = subprocess.Popen(
        ["supervisord", "-n", "-c", "/etc/supervisor/supervisord.conf"],
        env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )
    try:
        end = time.monotonic() + 60
        while True:
            if process.poll() is not None:
                raise RuntimeError("supervisord exited before readiness")
            try:
                status = run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "status")
                states = {line.split()[0]: line.split()[1] for line in status.splitlines()}
                assert all(states.get(name) == "RUNNING" for name in
                           ("codex-app-server", "paseo-daemon", "agent-runtime"))
                with urllib.request.urlopen("http://127.0.0.1:6767/api/health", timeout=2) as response:
                    assert response.status == 200
                with socket.create_connection(("127.0.0.1", 4500), timeout=2):
                    pass
                with socket.create_connection(("127.0.0.1", 4600), timeout=2) as connection:
                    stream = connection.makefile("rwb")
                    for ident, method, params in [(1, "hello", {"protocolVersion": 2, "token": token}),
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
                break
            except (AssertionError, OSError, subprocess.CalledProcessError):
                if time.monotonic() >= end:
                    raise TimeoutError("worker did not become ready in 60 seconds")
                time.sleep(1)
        time.sleep(3)
        status = run("supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "status")
        assert all("RUNNING" in line for line in status.splitlines())
        print("Node 24 / Debian 13 / CLI / supervisor / Paseo health / IPC smoke passed")
    finally:
        process.terminate()
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
