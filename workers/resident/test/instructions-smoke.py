#!/usr/bin/env python3
"""Isolated #336 final-image HTTP/native adoption and original-volume recovery proof."""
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
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[3]
    owner = "ap-instructions-" + uuid.uuid4().hex[:12]
    image = owner + ":local"
    fixture = owner + ":protocol-fixture"
    scratch = Path(tempfile.mkdtemp(prefix=".instructions-smoke-", dir=repo))
    volumes = []
    containers = [owner + "-native", owner + "-restore"]

    def run(*command, timeout=600, **kwargs):
        return subprocess.run(command, cwd=repo, check=True, timeout=timeout, **kwargs)

    try:
        run("go", "test", "-c", "-o", str(scratch / "http.test"), "./internal/adapters/httpapi",
            env={**os.environ, "GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"})
        run("docker", "build", "--builder", "default", "--build-arg", f"RESIDENT_IMAGE={args.base}",
            "-f", "workers/resident/test/paseo-fixture/Dockerfile", "-t", fixture, "--label", "io.agentplatform.test=" + owner, ".")
        (scratch / "Dockerfile").write_text(
            f"FROM {args.codex} AS codex\nFROM {args.omp} AS omp\nFROM {fixture}\n"
            "COPY --from=codex /opt/agent-assets/codex /opt/agents/codex\n"
            "COPY --from=omp /opt/agent-assets/omp /opt/agents/omp\n"
            f"COPY {scratch.name}/http.test /tmp/instructions-http.test\n"
            "COPY workers/resident/test/instructions-native-smoke.mjs /tmp/instructions-native-smoke.mjs\n"
            'CMD ["node", "/tmp/instructions-native-smoke.mjs"]\n', encoding="utf-8")
        run("docker", "build", "--builder", "default", "--label", "io.agentplatform.test=" + owner,
            "-t", image, "-f", str(scratch / "Dockerfile"), ".")
        mounts = []
        for role, destination in [("codex", "/root/.codex"), ("omp", "/var/lib/omp-state"),
                                  ("workspace", "/workspace"), ("cp", "/var/lib/instructions-smoke-cp")]:
            volume = owner + "-" + role
            run("docker", "volume", "create", "--label", "io.agentplatform.test=" + owner, volume)
            volumes.append(volume)
            mounts.extend(["--mount", f"type=volume,src={volume},dst={destination}"])
        run("docker", "run", "--rm", "--name", containers[0], "--pids-limit", "1024",
            *mounts, image, timeout=900)
        run("docker", "run", "--rm", "--name", containers[1], *mounts, image,
            "node", "/tmp/instructions-native-smoke.mjs", "--restore", timeout=120)
    finally:
        for container in containers:
            subprocess.run(["docker", "rm", "-f", container], stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=30)
        for volume in volumes:
            run("docker", "volume", "rm", volume)
        subprocess.run(["docker", "image", "rm", image, fixture], stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, timeout=60)
        shutil.rmtree(scratch)


if __name__ == "__main__":
    main()
