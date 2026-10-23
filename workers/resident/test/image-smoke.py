"""Two-image delivery smoke. No registry writes, cluster or production credentials."""
import argparse
import json
from pathlib import Path
import subprocess
import uuid


def run(*args, **kwargs):
    return subprocess.run(args, check=True, timeout=360, **kwargs)


def image_spec(reference):
    repository, tag = reference.rsplit(":", 1)
    return {"repository": repository, "tag": tag}


def smoke(base, assets):
    root = Path(__file__).resolve().parents[3]
    name = "resident-smoke-" + uuid.uuid4().hex[:12]
    volume = name + "-programs"
    run("docker", "volume", "create", volume)
    try:
        # The same dependency gate is used for both failing and successful init.
        def deliver_and_start(readonly=False):
            mount = "type=volume,src=" + volume + ",dst=/opt/agents/codex"
            run("docker", "run", "--rm", "--network", "none", "--read-only",
                "--mount", mount + (",readonly" if readonly else ""),
                assets, "/opt/agents/codex")
            run("docker", "run", "--name", name, "--network", "none", "-i",
                "--mount", mount + ",readonly",
                "--mount", "type=bind,src=" + str(root / "internal/agents/codex/defaults/model-catalog.json")
                + ",dst=/tmp/source-model-catalog.json,readonly",
                "--mount", "type=bind,src=" + str(root / "workers/resident/test/catalog-native-smoke.mjs")
                + ",dst=/tmp/catalog-native-smoke.mjs,readonly",
                "--entrypoint", "python3", base,
                input=(root / "workers/resident/test/smoke-worker.py").read_bytes())

        try:
            deliver_and_start(readonly=True)
        except subprocess.CalledProcessError:
            result = subprocess.run(["docker", "container", "inspect", name],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
            assert result.returncode != 0, "main container started after failed asset init"
            print("Failed asset init blocked main container startup", flush=True)
        else:
            raise AssertionError("read-only asset delivery unexpectedly succeeded")
        deliver_and_start()
        print("Two-image init + real Paseo/Codex + authenticated IPC + catalog activation passed", flush=True)
    finally:
        subprocess.run(["docker", "rm", "-f", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
        run("docker", "volume", "rm", volume)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base")
    parser.add_argument("codex")
    parser.add_argument("--candidate", type=Path, help="Atomically write the complete candidate only after smoke success")
    args = parser.parse_args()
    candidate = {"base": image_spec(args.base), "agents": {"codex": image_spec(args.codex)}}
    smoke(args.base, args.codex)
    if args.candidate:
        temporary = args.candidate.with_suffix(args.candidate.suffix + ".tmp")
        temporary.write_text(json.dumps(candidate, indent=2) + "\n", encoding="utf-8")
        temporary.replace(args.candidate)


if __name__ == "__main__":
    main()
