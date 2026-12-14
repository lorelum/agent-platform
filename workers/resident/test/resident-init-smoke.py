"""Exercise the published resident entrypoint and native asset/projection layout."""
import os
from pathlib import Path
import subprocess
import tempfile


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, timeout=10, stderr=subprocess.STDOUT, **kwargs)


assert run("node", "-p", "process.versions.node.split('.')[0]").strip() == "24"
assert 'VERSION_ID="13"' in Path("/etc/os-release").read_text()
run("codex", "--version")
assert run("omp", "--version").strip() == "omp/19.6.0"
assert not os.path.lexists("/opt/agents/omp/runner"), "ordinary OMP program volume contains custom runner assets"
for config in ("config.yml", "models.yml"):
    assert Path("/etc/omp-config", config).is_symlink()
try:
    with open("/etc/omp-config/models.yml", "a") as target:
        target.write("must-not-write")
except OSError:
    pass
else:
    raise AssertionError("OMP credential projection is writable")

with tempfile.TemporaryDirectory(prefix="resident-init-") as directory:
    root = Path(directory)
    template = Path("/etc/codex-config/config.toml")
    template.parent.mkdir(parents=True, exist_ok=True)
    template.write_text('model = "platform-default"\n')
    # Stop at the supervisor handoff; bridge-image-smoke.sh verifies live startup.
    bin_dir = root / "bin"
    bin_dir.mkdir()
    supervisor = bin_dir / "supervisord"
    supervisor.write_text('#!/bin/sh\nprintf "supervisor handoff\\n"\n')
    supervisor.chmod(0o755)
    user_config = 'model = "user-selected"\n'
    for case in ("new", "existing", "user-link", "dangling-link", "legacy-link"):
        home = root / case
        config = home / ".codex/config.toml"
        config.parent.mkdir(parents=True)
        destination = home / "user-config"
        if case == "existing":
            config.write_text(user_config)
        elif case in ("user-link", "dangling-link"):
            if case == "user-link":
                destination.write_text(user_config)
            config.symlink_to(destination)
        elif case == "legacy-link":
            config.symlink_to(template)
        for _ in range(2):
            output = run("/usr/local/bin/resident-start", env=dict(
                os.environ, HOME=str(home), PATH=f"{bin_dir}:{os.environ['PATH']}"))
            assert output.strip().endswith("supervisor handoff"), output
            if case in ("user-link", "dangling-link"):
                assert config.readlink() == destination
                if case == "user-link":
                    assert destination.read_text() == user_config
                else:
                    assert not destination.exists()
            else:
                assert not config.is_symlink()
                assert config.read_text() == (user_config if case == "existing" else template.read_text())
print("Published resident initialization: native assets, read-only OMP projection and Codex config migration passed")
