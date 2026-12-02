#!/usr/bin/env python3
"""Isolated final-image skills proof. Offline model fixture; no real inference."""
import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import uuid


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base")
    parser.add_argument("codex")
    parser.add_argument("omp")
    parser.add_argument("--context")
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[3]
    owner = "ap-skills-" + uuid.uuid4().hex[:12]
    label = "io.agentplatform.test=" + owner
    docker = ["docker"] + (["--context", args.context] if args.context else [])
    image = owner + ":local"
    fixture = owner + ":protocol-fixture"
    content, database = owner + "-content", owner + "-cp"
    created_volumes = []
    scratch = Path(tempfile.mkdtemp(prefix=".skills-smoke-", dir=repo))
    containers = [owner + "-native", owner + "-restore"]

    def run(*command, timeout=600, **kwargs):
        return subprocess.run(command, cwd=repo, check=True, timeout=timeout, **kwargs)

    try:
        architecture = run(*docker, "image", "inspect", "--format", "{{.Architecture}}", args.base,
                           capture_output=True, text=True).stdout.strip()
        run("go", "test", "-c", "-o", str(scratch / "http.test"), "./internal/adapters/httpapi",
            env={**os.environ, "GOOS": "linux", "GOARCH": architecture})
        run(*docker, "build", "--builder", "default", "--build-arg", f"RESIDENT_IMAGE={args.base}",
            "-f", "workers/resident/test/paseo-fixture/Dockerfile", "-t", fixture, "--label", label, ".")
        (scratch / "Dockerfile").write_text(
            f"FROM {args.codex} AS codex\nFROM {args.omp} AS omp\nFROM {fixture}\n"
            "COPY --from=codex /opt/agent-assets/codex /opt/agents/codex\n"
            "COPY --from=omp /opt/agent-assets/omp /opt/agents/omp\n"
            f"COPY {scratch.name}/http.test /tmp/skills-http.test\n"
            "COPY workers/resident/test/skills-native-smoke.mjs /tmp/skills-native-smoke.mjs\n"
            'CMD ["node", "/tmp/skills-native-smoke.mjs"]\n', encoding="utf-8")
        run(*docker, "build", "--builder", "default", "--label", label, "-t", image, "-f", str(scratch / "Dockerfile"), ".")
        for volume in [content, database]:
            run(*docker, "volume", "create", "--label", label, volume)
            created_volumes.append(volume)
        mount = ["--mount", f"type=volume,src={content},dst=/var/lib/worker-content"]
        run(*docker, "run", "--rm", "--label", label, "--name", containers[0], "--pids-limit", "1024",
            *mount, "--mount", f"type=volume,src={database},dst=/var/lib/skills-smoke-cp", image,
            timeout=900)
        run(*docker, "run", "--rm", "--label", label, "--name", containers[1], *mount, image,
            "node", "/tmp/skills-native-smoke.mjs", "--restore", timeout=120)
    finally:
        for container in containers:
            subprocess.run([*docker, "rm", "-f", container], cwd=repo, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=30)
        for volume in created_volumes:
            subprocess.run([*docker, "volume", "rm", volume], cwd=repo, check=True, timeout=30)
        subprocess.run([*docker, "image", "rm", image, fixture], cwd=repo, stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, timeout=60)
        shutil.rmtree(scratch)


if __name__ == "__main__":
    main()
