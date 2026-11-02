"""Fixed Codex+OMP composition smoke. Offline provider requests, no registry writes or real credentials."""
import argparse
import json
from pathlib import Path
import subprocess
import uuid


def run(*args, **kwargs):
    return subprocess.run(args, check=True, timeout=600, **kwargs)


def image_spec(reference):
    repository, tag = reference.rsplit(":", 1)
    return {"repository": repository, "tag": tag}


def smoke(base, codex, omp):
    root = Path(__file__).resolve().parents[3]
    name = "resident-smoke-" + uuid.uuid4().hex[:12]
    github = name + "-github"
    programs, state, projection = (name + suffix for suffix in ("-programs", "-state", "-projection"))
    volumes = []
    containers = []
    try:
        run("docker", "run", "--rm", "--network", "none",
            "--mount", "type=bind,src=" + str(root / "workers/resident/test/mcp-config-test.py") + ",dst=/tmp/mcp-config-test.py,readonly",
            "--entrypoint", "python3", base, "/tmp/mcp-config-test.py")
        for volume in (programs, state, projection, github):
            run("docker", "volume", "create", volume)
            volumes.append(volume)
        program_mount = "type=volume,src=" + programs + ",dst=/opt/agents"
        try:
            run("docker", "run", "--rm", "--network", "none", "--read-only",
                "--mount", program_mount + ",readonly", codex, "/opt/agents/codex")
        except subprocess.CalledProcessError:
            print("Failed asset init blocked main startup", flush=True)
        else:
            raise AssertionError("read-only asset delivery unexpectedly succeeded")
        for agent, image in (("codex", codex), ("omp", omp)):
            run("docker", "run", "--rm", "--network", "none", "--read-only",
                "--mount", program_mount, image, "/opt/agents/" + agent)
        run("docker", "run", "--rm", "--network", "none",
            "--security-opt", "seccomp=unconfined", "--security-opt", "apparmor=unconfined",
            "--security-opt", "systempaths=unconfined",
            "--add-host", "api.github.com:127.0.0.1",
            "--mount", program_mount + ",readonly",
            "--mount", "type=volume,src=" + github + ",dst=/var/run/agent-platform/github,readonly",
            "--mount", "type=volume,src=" + github + ",dst=/tmp/github-projection-source",
            "--mount", "type=bind,src=" + str(root / "workers/resident/test") + ",dst=/tmp/github-tests,readonly",
            "--entrypoint", "python3", base, "/tmp/github-tests/github-smoke.py", "--native")
        run("docker", "run", "--rm", "--network", "none",
            "--mount", "type=volume,src=" + projection + ",dst=/projection",
            "--entrypoint", "sh", base, "-c",
            "mkdir /projection/initial; printf '%s\\n' '{\"setupVersion\":2}' > /projection/initial/config.yml; "
            "printf '%s\\n' '{\"providers\":{}}' > /projection/initial/models.yml; "
            "ln -s initial /projection/.data; ln -s .data/config.yml /projection/config.yml; "
            "ln -s .data/models.yml /projection/models.yml")
        mounts = ["--mount", program_mount + ",readonly",
                  "--mount", "type=volume,src=" + state + ",dst=/var/lib/omp-state",
                  "--mount", "type=volume,src=" + projection + ",dst=/etc/omp-config,readonly",
                  "--mount", "type=volume,src=" + projection + ",dst=/tmp/omp-projection-source",
                  "--mount", "type=bind,src=" + str(root / "workers/resident/test/omp-native-smoke.mjs")
                  + ",dst=/tmp/omp-native-smoke.mjs,readonly"]
        containers.append(name)
        run("docker", "run", "--name", name, "--network", "none", "-i", *mounts,
            "--mount", "type=bind,src=" + str(root / "internal/native/codex/defaults/model-catalog.json")
            + ",dst=/tmp/source-model-catalog.json,readonly",
            "--mount", "type=bind,src=" + str(root / "workers/resident/test/catalog-native-smoke.mjs")
            + ",dst=/tmp/catalog-native-smoke.mjs,readonly",
            "--entrypoint", "python3", base,
            input=(root / "workers/resident/test/smoke-worker.py").read_bytes())
        # A new container with the retained ordinary-state volume, not a directory ACK.
        restore_name = name + "-restore"
        containers.append(restore_name)
        run("docker", "run", "--name", restore_name, "--network", "none", *mounts,
            "--entrypoint", "sh", base, "-c",
            "mkdir -p /tmp/init-bin; printf '#!/bin/sh\\nexec node /tmp/omp-native-smoke.mjs --restore\\n' "
            "> /tmp/init-bin/supervisord; chmod +x /tmp/init-bin/supervisord; "
            "PATH=/tmp/init-bin:$PATH /usr/local/bin/resident-start")
        print("Fixed three-image composition + native Codex/OMP requests/reload + separate-container recovery passed", flush=True)
    finally:
        for container in containers:
            subprocess.run(["docker", "rm", "-f", container], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
        for volume in reversed(volumes):
            run("docker", "volume", "rm", volume)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base")
    parser.add_argument("codex")
    parser.add_argument("omp")
    parser.add_argument("--candidate", type=Path, help="Write the complete candidate only after the combined smoke succeeds")
    args = parser.parse_args()
    candidate = {"base": image_spec(args.base), "agents": {"codex": image_spec(args.codex), "omp": image_spec(args.omp)}, "ghVersion": "2.97.0"}
    smoke(args.base, args.codex, args.omp)
    if args.candidate:
        temporary = args.candidate.with_suffix(args.candidate.suffix + ".tmp")
        temporary.write_text(json.dumps(candidate, indent=2) + "\n", encoding="utf-8")
        temporary.replace(args.candidate)


if __name__ == "__main__":
    main()
