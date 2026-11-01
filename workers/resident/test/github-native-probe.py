"""Run from real Codex/OMP tools; emit only a non-sensitive fixture generation."""
import json
from pathlib import Path
import subprocess

token = Path('/var/run/agent-platform/github/token').read_text()
version = subprocess.run(['gh', '--version'], capture_output=True, text=True, timeout=15)
assert version.returncode == 0 and '2.97.0' in version.stdout, 'fixed gh unavailable'
request = subprocess.run(['gh', 'api', '/user'], capture_output=True, text=True, timeout=15)
assert request.returncode == 0, 'managed gh loopback request failed'
response = json.loads(request.stdout)
assert response['fixture'] == 'local-only', 'unexpected upstream'
credential = subprocess.run(['git', 'credential', 'fill'], input='protocol=https\nhost=github.com\n\n', capture_output=True, text=True, timeout=15)
assert credential.returncode == 0 and ('password=' + token + '\n') in credential.stdout, 'Git and gh did not share current credential'
print('github338-' + response['generation'])
