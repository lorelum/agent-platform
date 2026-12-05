"""Base-layout credential smoke or offline native shell protocol fixture.
Run with --network none --add-host api.github.com:127.0.0.1, one volume mounted
read-only at /var/run/agent-platform/github and writable at /tmp/github-projection-source.
Never run on a host or with a real login directory.
"""
import http.server
import json
import os
from pathlib import Path
import shutil
import ssl
import subprocess
import sys
import tempfile
import threading

native = '--native' in sys.argv
source = Path('/tmp/github-projection-source')
assert source.is_dir(), 'dedicated projection source volume required'
root = Path(tempfile.mkdtemp(prefix='github338-'))
root.chmod(0o755)
first, second, old = 'synthetic-338-first', 'synthetic-338-second', 'synthetic-338-old'
env = dict(PATH=os.environ['PATH'], HOME=str(root / 'home'),
           GH_TOKEN=old, GITHUB_TOKEN=old, GH_DEBUG='api',
           GIT_CONFIG_GLOBAL=str(root / 'gitconfig'), GIT_TERMINAL_PROMPT='0',
           GIT_ASKPASS='/bin/false', GH_PROMPT_DISABLED='1')
(root / 'home/.config/gh').mkdir(parents=True)
(root / 'home/.config/gh/hosts.yml').write_text('github.com:\n    oauth_token: ' + old + '\n')
(root / 'gitconfig').write_text('[user]\n name = preserved\n email = fixture@example.invalid\n[credential "https://github.com"]\n helper = !f() { echo username=old; echo password=' + old + '; }; f\n[credential "https://example.invalid"]\n helper = untouched\n')
initial_config = (root / 'gitconfig').read_bytes()

def run(args, data=None, uid=None):
    return subprocess.run(args, input=data, env=env, text=True, capture_output=True, timeout=20, user=uid)

def project(revision, value, mode=0o400):
    directory = source / revision
    directory.mkdir()
    (directory / 'token').write_text(value)
    (directory / 'token').chmod(mode)
    (source / '..next').symlink_to(revision)
    os.replace(source / '..next', source / '..data')

def credentials(expected):
    result = run(['git', 'credential', 'fill'], 'protocol=https\nhost=github.com\n\n')
    assert result.returncode == 0 and ('password=' + expected + '\n') in result.stdout, 'native Git credential protocol used wrong authorization'

def failed(uid=None):
    for args, data in [(['gh', 'api', '/user'], None), (['git', 'credential', 'fill'], 'protocol=https\nhost=github.com\n\n')]:
        result = run(args, data, uid)
        assert result.returncode != 0, 'missing credential unexpectedly succeeded'
        assert all(token not in result.stdout + result.stderr for token in (first, second, old)), 'old helper or native login fallback leaked authorization'

server = None
thread = None
try:
    if native:
        project('second', second)
    else:
        assert '2.97.0' in run(['gh', '--version']).stdout
        failed()
        project('first', first)
    (source / 'token').symlink_to('..data/token')
    cert, key = root / 'cert.pem', root / 'key.pem'
    subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout', str(key), '-out', str(cert), '-days', '1', '-subj', '/CN=api.github.com', '-addext', 'subjectAltName=DNS:api.github.com'], check=True, capture_output=True)
    env['SSL_CERT_FILE'] = str(cert)
    observed = []
    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            current = (source / 'token').read_text()
            matches = self.headers.get('Authorization') == 'token ' + current
            observed.append(matches)
            self.send_response(200 if matches else 401)
            self.send_header('Content-Type', 'application/json')
            self.end_headers()
            generation = 'native-rotated' if current == 'synthetic-338-native-rotated' else 'second' if current == second else 'first'
            self.wfile.write(json.dumps({'fixture': 'local-only', 'generation': generation}).encode())
        def log_message(self, *_args):
            pass
    server = http.server.HTTPServer(('127.0.0.1', 443), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    if native:
        native_env = dict(env, **{name: os.environ[name] for name in (
            'PASEO_WORKER_URL', 'PASEO_WORKER_HOST', 'PASEO_WORKER_TLS_SERVER_NAME',
        )})
        subprocess.run(['node', '/tmp/github-tests/github-native-smoke.mjs'], env=native_env, check=True, timeout=180)
    else:
        for revision, value in [('initial', first), ('rotated', second)]:
            if revision == 'rotated':
                project('second', second)
            result = run(['gh', 'api', '/user'])
            assert result.returncode == 0 and json.loads(result.stdout)['fixture'] == 'local-only'
            assert all(token not in result.stderr for token in (first, second, old)), 'debug output exposed authorization'
            credentials(value)
        assert observed == [True, True], 'loopback TLS fixture received wrong credential'
        project('empty', '')
        failed()
        project('unreadable', second, 0)
        failed(65534)
        (source / '..data').unlink()
        failed()
        project('restored', second)
        credentials(second)
        assert (root / 'gitconfig').read_bytes() == initial_config, 'ordinary Git settings changed'
        assert all(first not in path.read_text() and second not in path.read_text() for path in [root / 'gitconfig', root / 'home/.config/gh/hosts.yml'])
        print('PASS: final base gh 2.97.0; real gh loopback TLS + Git native protocol; atomic ..data rotation from same parent; missing/empty/unreadable quit without inherited/native/later-helper fallback; restored current credential; ordinary Git config unchanged. No real GitHub operation.')
finally:
    if server:
        server.shutdown()
        server.server_close()
    if thread:
        thread.join()
    shutil.rmtree(root)
