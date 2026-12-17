"""Fixed resident composition smoke. Offline provider requests, no registry writes or real credentials."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import subprocess
from time import monotonic
import uuid

MANIFEST_RELPATH = "internal/workercontract/residentagents/resident-agents.json"


def load_resident_agents(root=None):
    repo_root = Path(root) if root is not None else Path(__file__).resolve().parents[3]
    manifest_file = repo_root / MANIFEST_RELPATH
    data = json.loads(manifest_file.read_text(encoding="utf-8"))
    agents = data.get("agents")
    if not isinstance(agents, list) or not agents:
        raise ValueError(f"{MANIFEST_RELPATH} must declare at least one resident agent")
    result = []
    seen = set()
    for entry in agents:
        if not isinstance(entry, dict):
            raise ValueError(f"Invalid agent entry in {MANIFEST_RELPATH}")
        agent_id = entry.get("id")
        image_name = entry.get("imageName")
        delivery = entry.get("delivery")
        mount_path = delivery.get("mountPath") if isinstance(delivery, dict) else None
        if (
            not isinstance(agent_id, str) or not re.fullmatch(r"[a-z0-9-]+", agent_id) or agent_id in seen
            or not isinstance(image_name, str) or not re.fullmatch(r"[a-z0-9-]+", image_name)
            or not isinstance(mount_path, str) or not mount_path.startswith("/")
        ):
            raise ValueError(f"Invalid agent definition {agent_id!r} in {MANIFEST_RELPATH}")
        seen.add(agent_id)
        result.append(entry)
    return result


def parse_agent_images(positional_agents, agent_args, manifest_agents):
    expected_ids = [agent["id"] for agent in manifest_agents]
    expected_set = set(expected_ids)
    if positional_agents and agent_args:
        raise ValueError("Cannot mix positional agent image arguments with --agent")
    images = {}
    if agent_args:
        for item in agent_args:
            if "=" not in item:
                raise ValueError(f"Invalid --agent value {item!r}: expected <id>=<image>")
            agent_id, image = item.split("=", 1)
            agent_id = agent_id.strip()
            image = image.strip()
            if not agent_id or not image:
                raise ValueError(f"Invalid --agent value {item!r}: expected <id>=<image>")
            if agent_id in images:
                raise ValueError(f"Duplicate --agent argument for {agent_id!r}")
            if agent_id not in expected_set:
                raise ValueError(f"Unexpected --agent argument {agent_id!r}; manifest agents are {expected_ids}")
            images[agent_id] = image
        missing = [aid for aid in expected_ids if aid not in images]
        if missing:
            raise ValueError(f"Missing required --agent argument(s): {', '.join(missing)}")
    else:
        if len(positional_agents) < len(expected_ids):
            missing = expected_ids[len(positional_agents):]
            raise ValueError(f"Missing required agent image argument(s): {', '.join(missing)}")
        if len(positional_agents) > len(expected_ids):
            raise ValueError(
                f"Unexpected extra agent image argument(s): got {len(positional_agents)}, expected {len(expected_ids)}"
            )
        for aid, image in zip(expected_ids, positional_agents):
            image = image.strip()
            if not image:
                raise ValueError(f"Empty image argument for agent {aid!r}")
            images[aid] = image
    return {aid: images[aid] for aid in expected_ids}


def run(*args, **kwargs):
    return subprocess.run(args, check=True, timeout=600, **kwargs)


def image_spec(reference):
    repository, tag = reference.rsplit(":", 1)
    return {"repository": repository, "tag": tag}


def resolve_published(reference):
    digest = run("docker", "buildx", "imagetools", "inspect", reference, "--format", "{{.Manifest.Digest}}",
                 capture_output=True, text=True).stdout.strip()
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
        raise ValueError(f"Missing registry manifest digest for {reference}")
    return image_spec(reference)["repository"] + "@" + digest


def plugin_phases(base, program_mount, name, volumes, containers, http_test):
    mounts = ["--mount", program_mount + ",readonly", "--tmpfs", "/run/platform-mcp",
              "--mount", "type=bind,src=" + str(Path(__file__).resolve().parent / "plugins-native-smoke.mjs")
              + ",dst=/tmp/plugins-native-smoke.mjs,readonly"]
    if http_test:
        mounts.extend(("--mount", "type=bind,src=" + str(http_test.resolve()) + ",dst=/tmp/plugins-http.test,readonly",
                       "--env", "AP_PLUGINS_HTTP_BINARY=/tmp/plugins-http.test"))
    for role, destination in (("plugin-home", "/root/.codex"), ("plugin-state", "/var/lib/omp-state"),
                              ("plugin-workspace", "/workspace"), ("plugin-content", "/var/lib/worker-content"),
                              ("plugin-paseo", "/root/.paseo")):
        volume = name + "-" + role
        run("docker", "volume", "create", volume)
        volumes.append(volume)
        mounts.extend(("--mount", "type=volume,src=" + volume + ",dst=" + destination))
    for phase in ([], ["--restore"]):
        container = name + ("-plugins-restore" if phase else "-plugins")
        containers.append(container)
        yield ("docker", "run", "--name", container, "--rm", "--init", "--network", "none",
               *mounts, "--entrypoint", "node", base, "/tmp/plugins-native-smoke.mjs", *phase)


def smoke(base, fixture, codex, omp, plugins_only, http_test, identity, pr_smoke, plugin_matrix):
    root = Path(__file__).resolve().parents[3]
    name = "resident-smoke-" + uuid.uuid4().hex[:12]
    programs, state, projection = (name + suffix for suffix in ("-programs", "-state", "-projection"))
    volumes = []
    containers = []

    def verify_identity():
        env = dict(os.environ, PASEO_IDENTITY_TEST_IMAGE=fixture, PASEO_IDENTITY_TEST_ASSETS_IMAGE=codex)
        run("go", "test", "-v", "./internal/controlplane/native/paseo", "-run", "^TestIdentityImage$", "-count=1", cwd=root, env=env)

    try:
        if not plugins_only:
            run("docker", "run", "--rm", "--network", "none",
                "--mount", "type=bind,src=" + str(root / "workers/resident/test/mcp-config-test.py") + ",dst=/tmp/mcp-config-test.py,readonly",
                "--entrypoint", "python3", base, "/tmp/mcp-config-test.py")
        for volume in ((programs,) if plugins_only else (programs, state, projection)):
            run("docker", "volume", "create", volume)
            volumes.append(volume)
        program_mount = "type=volume,src=" + programs + ",dst=/opt/agents"
        if not plugins_only:
            try:
                run("docker", "run", "--rm", "--network", "none", "--read-only",
                    "--mount", program_mount + ",readonly", codex, "/opt/agents/codex")
            except subprocess.CalledProcessError:
                print("Failed asset init blocked main startup", flush=True)
            else:
                raise AssertionError("read-only asset delivery unexpectedly succeeded")
        asset_start = monotonic()
        export = ("docker", "run", "--rm", "--network", "none", "--read-only", "--mount", program_mount)
        manifest_agents = load_resident_agents(root)
        agent_image_map = {"codex": codex, "omp": omp}
        for entry in manifest_agents:
            aid = entry["id"]
            run(*export, agent_image_map[aid], entry["delivery"]["mountPath"])
        print(f"Initial program volume: {monotonic() - asset_start:.1f}s", flush=True)
        if plugins_only:
            for command in plugin_phases(fixture, program_mount, name, volumes, containers, http_test):
                run(*command)
            if identity:
                verify_identity()
            return
        run("docker", "run", "--rm", "--network", "none",
            "--mount", "type=volume,src=" + projection + ",dst=/projection",
            "--entrypoint", "sh", base, "-c",
            "mkdir /projection/initial; printf '%s\\n' '{\"setupVersion\":2}' > /projection/initial/config.yml; "
            "printf '%s\\n' '{\"providers\":{}}' > /projection/initial/models.yml; "
            "ln -s initial /projection/.data; ln -s .data/config.yml /projection/config.yml; "
            "ln -s .data/models.yml /projection/models.yml; "
            "mkdir /projection/lark-initial; "
            "printf '%s' 'synthetic-offline-app-secret' > /projection/lark-initial/app-secret; "
            "printf '%s' '{\"configId\":\"lark-000000000001\",\"appId\":\"cli_offline\",\"brand\":\"feishu\",\"revision\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"}' > /projection/lark-initial/selection.json; "
            "ln -s lark-initial /projection/..data; "
            "ln -s ..data/app-secret /projection/app-secret; "
            "ln -s ..data/selection.json /projection/selection.json; "
            "chmod 0400 /projection/lark-initial/app-secret")
        projection_mount = "type=volume,src=" + projection + ",dst=/etc/omp-config,readonly"
        mounts = ["--mount", program_mount + ",readonly", "--mount", projection_mount,
                  "--mount", "type=volume,src=" + state + ",dst=/var/lib/omp-state",
                  "--mount", "type=volume,src=" + projection + ",dst=/tmp/omp-projection-source",
                  "--mount", "type=bind,src=" + str(root / "workers/resident/test/omp-native-smoke.mjs")
                  + ",dst=/tmp/omp-native-smoke.mjs,readonly"]

        def github_smoke(image, *, native=False):
            container = name + ("-github-native" if native else "-github")
            run("docker", "volume", "create", container)
            volumes.append(container)
            containers.append(container)
            native_args = (
                "--security-opt", "seccomp=unconfined", "--security-opt", "apparmor=unconfined",
                "--security-opt", "systempaths=unconfined", "--mount", program_mount + ",readonly",
            ) if native else ()
            run("docker", "run", "--name", container, "--rm", "--network", "none", *native_args,
                "--add-host", "api.github.com:127.0.0.1",
                "--mount", "type=volume,src=" + container + ",dst=/var/run/agent-platform/github,readonly",
                "--mount", "type=volume,src=" + container + ",dst=/tmp/github-projection-source",
                "--mount", "type=bind,src=" + str(root / "workers/resident/test") + ",dst=/tmp/github-tests,readonly",
                "--entrypoint", "python3", image, "/tmp/github-tests/github-smoke.py",
                *(("--native",) if native else ()))

        def published_layout():
            init_script_mount = (
                "type=bind,src=" + str(root / "workers/resident/test/resident-init-smoke.py")
                + ",dst=/tmp/resident-init-smoke.py,readonly"
            )
            run("docker", "run", "--rm", "--network", "none",
                "--mount", program_mount + ",readonly", "--mount", projection_mount,
                "--tmpfs", "/run/platform-mcp",
                "--mount", init_script_mount,
                "--entrypoint", "python3", base, "/tmp/resident-init-smoke.py", "--full")
            run("docker", "run", "--rm", "--network", "none",
                "--mount", "type=volume,src=" + programs + ",dst=/tmp/real-assets,readonly",
                "--mount", projection_mount,
                "--tmpfs", "/run/platform-mcp",
                "--mount", init_script_mount,
                "--entrypoint", "python3", base, "/tmp/resident-init-smoke.py", "--isolated-modes")
            github_smoke(base)

        def connectors():
            run("docker", "run", "--rm", "--network", "none",
                "--mount", "type=volume,src=" + state + ",dst=/var/lib/worker-content",
                "--mount", "type=volume,src=" + projection + ",dst=/etc/platform-lark,readonly",
                "--mount", "type=volume,src=" + projection + ",dst=/tmp/lark-projection-source",
                "--mount", "type=bind,src=" + str(root / "workers/resident/test/lark-smoke.mjs") + ",dst=/tmp/lark-smoke.mjs,readonly",
                "--entrypoint", "node", base, "/tmp/lark-smoke.mjs")
            github_smoke(fixture, native=True)

        def worker():
            containers.append(name)
            run("docker", "run", "--name", name, "--network", "none", "-i", *mounts,
                "--mount", "type=bind,src=" + str(root / "internal/controlplane/native/codex/defaults/model-catalog.json")
                + ",dst=/tmp/source-model-catalog.json,readonly",
                "--mount", "type=bind,src=" + str(root / "workers/resident/test/catalog-native-smoke.mjs")
                + ",dst=/tmp/catalog-native-smoke.mjs,readonly",
                "--entrypoint", "python3", fixture,
                input=(root / "workers/resident/test/smoke-worker.py").read_bytes())

        def restore_worker():
            # Recovery must consume the state produced by the completed worker smoke.
            restore_name = name + "-restore"
            containers.append(restore_name)
            run("docker", "run", "--name", restore_name, "--network", "none", *mounts,
                "--entrypoint", "sh", fixture, "-c",
                "mkdir -p /tmp/init-bin; printf '#!/bin/sh\\nexec node /tmp/omp-native-smoke.mjs --restore\\n' "
                "> /tmp/init-bin/supervisord; chmod +x /tmp/init-bin/supervisord; "
                "PATH=/tmp/init-bin:$PATH /usr/local/bin/resident-start")

        def timed(label, operation):
            started = monotonic()
            try:
                operation()
            finally:
                print(f"Resident smoke {label}: {monotonic() - started:.1f}s", flush=True)

        def protocol():
            worker()
            restore_worker()

        def ordinary_worker():
            timed("published layout", published_layout)
            if not pr_smoke:
                timed("offline provider protocol/recovery", protocol)
            if pr_smoke != "core":
                timed("connectors", connectors)

        plugin_args = () if plugin_matrix else ("--core",)
        install, restore = plugin_phases(fixture, program_mount, name, volumes, containers, http_test)
        # Ordinary checks share their own projections. Plugin install and recovery
        # use separate state, and must finish in order before the bridge takes the volume.
        with ThreadPoolExecutor(max_workers=1) as background:
            ordinary = background.submit(ordinary_worker)
            timed("plugin install", lambda: run(*install, *plugin_args))
            timed("plugin restore", lambda: run(*restore, *plugin_args))
            ordinary.result()
        timed("worker bridge and Agent Runs", lambda: run(
            "bash", "workers/resident/test/bridge-image-smoke.sh", base, codex, omp, programs, cwd=root))
        if identity:
            timed("identity", verify_identity)
    finally:
        for container in containers:
            subprocess.run(["docker", "rm", "-f", container], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
        for volume in reversed(volumes):
            run("docker", "volume", "rm", volume)


def prepare_fixture(base, context, cached):
    build = ("docker", "build", "--builder", "default", "--build-arg", f"RESIDENT_IMAGE={base}")
    if not cached:
        fixture = "ap-resident-protocol-fixture:" + uuid.uuid4().hex[:12]
        run(*build, "-t", fixture, str(context))
        return fixture

    # The context contains only fixture inputs. Ignore checkout timestamps; include
    # file names, modes and bytes, the local base image identity and target platform.
    base_id = run("docker", "image", "inspect", "--format", "{{.Id}}", base, capture_output=True, text=True).stdout.strip()
    inputs = [(p.relative_to(context).as_posix(), p.stat().st_mode, sha256(p.read_bytes()).hexdigest())
              for p in sorted(context.rglob("*")) if p.is_file()]
    key = sha256(json.dumps([base_id, os.environ.get("DOCKER_DEFAULT_PLATFORM"), inputs]).encode()).hexdigest()
    tag = "ap-resident-protocol-fixture:pr-cache"
    label = "io.agentplatform.fixture-inputs=" + key
    hit = run("docker", "image", "ls", "--no-trunc", "-q", "--filter", "label=" + label, tag,
              capture_output=True, text=True).stdout.strip()
    if hit:
        print("Reusing loaded PR protocol fixture", flush=True)
        return hit
    run(*build, "--label", label, "-t", tag, str(context))
    return tag


def verify(base, codex, omp, plugins_only, http_test, identity, pr_smoke=False, plugin_matrix=False):
    if not plugins_only:
        literal_probe = Path(__file__).resolve().with_name("omp-literal-input.mjs")
        run("docker", "run", "--rm", "--network", "none",
            "-v", f"{literal_probe}:/tmp/omp-literal-input.mjs:ro", "--entrypoint", "node",
            omp, "/tmp/omp-literal-input.mjs")
    start = monotonic()
    fixture = prepare_fixture(base, Path(__file__).resolve().parent / "paseo-fixture", pr_smoke)
    print(f"Resident smoke fixture preparation: {monotonic() - start:.1f}s", flush=True)
    try:
        smoke(base, fixture, codex, omp, plugins_only, http_test, identity, pr_smoke, plugin_matrix)
    finally:
        # Never consume a PR-local tag as release evidence.
        if not pr_smoke:
            subprocess.run(['docker', 'image', 'rm', fixture], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)


def published_smoke_inputs(root=None):
    repo_root = Path(root) if root is not None else Path(__file__).resolve().parents[3]
    # Checkout assets consumed by the derived fixture, bind mounts and probes.
    # Everything exercised from the published images is bound by their digests.
    tree = run("git", "ls-tree", "-r", "-z", "HEAD", "--",
               "workers/resident/test", ".dockerignore", ".github/workflows/ci.yml",
               "agents/omp/resident/runner/capability-test.ts",
               "internal/controlplane/native/codex/defaults/model-catalog.json",
               MANIFEST_RELPATH,
               cwd=repo_root, capture_output=True).stdout
    if MANIFEST_RELPATH.encode("utf-8") not in tree:
        raise ValueError(f"Tracked manifest missing from HEAD smoke inputs: {MANIFEST_RELPATH}")
    platform_override = os.environ.get("DOCKER_DEFAULT_PLATFORM", "").encode()
    return sha256(tree + b"\0" + platform_override).hexdigest()


def proof_object(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("Duplicate key in published resident proof")
    return result


def proof_decision(path, source_commit, record, release):
    prior = json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=proof_object)
    legacy_fields = {"commit", "platform", "composition"}
    if not isinstance(prior, dict) or set(prior) not in (legacy_fields, set(record)):
        raise ValueError("Unrecognized published resident proof")
    if prior["commit"] != source_commit:
        raise ValueError("Published resident proof has the wrong source commit")

    required_composition_keys = {"base", "agents"}

    def matches_shape(value, expected, optional_keys=frozenset()):
        if isinstance(expected, dict):
            if not isinstance(value, dict) or not (value.keys() <= expected.keys()):
                return False
            if not ((expected.keys() - optional_keys) <= value.keys()):
                return False
            return all(matches_shape(value[key], expected[key]) for key in value)
        return (isinstance(value, str) and bool(value)
                and ("@sha256:" not in expected or re.fullmatch(r"[^@\s]+@sha256:[0-9a-f]{64}", value)))

    optional_composition_keys = set(record["composition"]) - required_composition_keys
    if (not isinstance(prior["platform"], str) or not re.fullmatch(r"[a-z0-9]+/[a-z0-9]+", prior["platform"])
            or not matches_shape(prior["composition"], record["composition"], optional_composition_keys)):
        raise ValueError("Invalid platform or composition in published resident proof")
    same_images = all(prior[field] == record[field] for field in ("platform", "composition"))
    if release and not same_images:
        raise ValueError("Published release does not match the verified main composition")
    if set(prior) == legacy_fields:
        # Old artifacts still bind the release composition, but cannot prove current smoke inputs.
        return "matrix", False

    if (prior["scope"] not in ("core", "matrix") or not isinstance(prior["smokeInputs"], str)
            or not re.fullmatch(r"[0-9a-f]{64}", prior["smokeInputs"])):
        raise ValueError("Invalid smoke inputs or scope in published resident proof")
    if not same_images or prior["smokeInputs"] != record["smokeInputs"]:
        return record["scope"], False
    if record["scope"] == "matrix" and prior["scope"] != "matrix":
        return "matrix", False
    return prior["scope"], True


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base")
    parser.add_argument("positional_agents", nargs="*", metavar="AGENT_IMAGE",
                        help="Positional agent images in resident-agents.json order (e.g. CODEX OMP)")
    parser.add_argument("--agent", dest="agent_args", action="append", default=[], metavar="ID=IMAGE",
                        help="Agent asset image binding (repeatable; must exactly match resident-agents.json)")
    parser.add_argument("--candidate", type=Path, help="Write the complete candidate only after the combined smoke succeeds")
    parser.add_argument("--record-proof", type=Path)
    parser.add_argument("--reuse-proof", type=Path)
    parser.add_argument("--proof-source-commit")
    parser.add_argument("--matrix-on-proof-miss", action="store_true",
                        help="If release evidence cannot be reused, run the full plugin matrix")
    parser.add_argument("--plugins-only", action="store_true", help="Run only the native Plugin/Hook install and replacement smoke")
    parser.add_argument("--http-test", type=Path, help="Linux httpapi test binary; also exercise the real authenticated HTTP -> IPC chain")
    parser.add_argument("--identity", action="store_true", help="Also run the isolated Paseo identity protocol fixture")
    parser.add_argument("--pr-smoke", nargs="?", const="core", choices=("core", "connectors"), default=False,
                        help="Check delivery without the published protocol suite; opt into connector probes on relevant PRs")
    parser.add_argument("--plugin-matrix", action="store_true", help="Include the exhaustive native marketplace and update regressions")
    args = parser.parse_args()
    manifest_agents = load_resident_agents()
    try:
        agent_images = parse_agent_images(args.positional_agents, args.agent_args, manifest_agents)
    except ValueError as exc:
        parser.error(str(exc))
    if args.pr_smoke and (args.plugins_only or args.http_test or args.record_proof or args.reuse_proof or args.candidate):
        parser.error("--pr-smoke cannot issue published evidence or run the plugins-only suite")
    if args.plugins_only and args.candidate:
        parser.error("--candidate requires the complete composition smoke")
    if args.matrix_on_proof_miss and not args.candidate:
        parser.error("--matrix-on-proof-miss requires --candidate")
    if bool(args.reuse_proof) != bool(args.proof_source_commit):
        parser.error("--reuse-proof requires --proof-source-commit (and vice versa)")
    published = args.record_proof or args.reuse_proof or args.candidate
    if (args.record_proof or args.reuse_proof) and (args.plugins_only or args.identity or args.http_test):
        parser.error("Published proofs apply only to the standard composition smoke")
    resolved_base = resolve_published(args.base) if published else args.base
    resolved_agents = {
        aid: (resolve_published(image) if published else image)
        for aid, image in agent_images.items()
    }
    images = (resolved_base, *resolved_agents.values())
    candidate = {
        "base": image_spec(args.base),
        "agents": {aid: image_spec(image) for aid, image in agent_images.items()},
        "ghVersion": "2.97.0",
        "mcpVersion": "1",
        "larkVersion": "1.0.99",
    }
    candidate["pluginInstallVersion"] = "2"
    candidate["workerTerminalVersion"] = "1"
    candidate["workerSkillsVersion"] = "1"
    candidate["ompCustomImageVolumeVersion"] = "1"
    scope = "matrix" if args.plugin_matrix else "core"
    reused = False
    if args.record_proof or args.reuse_proof:
        commit = os.environ["COMMIT_SHA"]
        source = args.proof_source_commit
        if (not re.fullmatch(r"[0-9a-f]{40}", commit)
                or (source and (not re.fullmatch(r"[0-9a-f]{40}", source) or (args.candidate and source != commit)))):
            raise ValueError("Invalid published resident proof commit")
        # Compare every capability and repository; release tag names differ by design.
        spec = dict(candidate, base=resolved_base, agents=dict(resolved_agents))
        record = {"commit": commit, "platform": run(
            "docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}",
            capture_output=True, text=True).stdout.strip(), "composition": spec,
            "smokeInputs": published_smoke_inputs(), "scope": scope}
        if not re.fullmatch(r"[a-z0-9]+/[a-z0-9]+", record["platform"]):
            raise ValueError("Cannot establish the published resident smoke platform")
        if args.reuse_proof:
            scope, reused = proof_decision(args.reuse_proof, source, record, release=bool(args.candidate))
        elif args.record_proof:
            # A failed parent may already have pushed the images inherited by a low-risk commit.
            scope = "matrix"
    if reused:
        print(f"Reusing verified resident {scope} smoke from {source}", flush=True)
    else:
        if args.matrix_on_proof_miss:
            scope = "matrix"
        if published:
            for image in images:
                run("docker", "pull", image)
        verify(resolved_base, resolved_agents["codex"], resolved_agents["omp"],
               args.plugins_only, args.http_test, args.identity, args.pr_smoke, scope == "matrix")
    if args.record_proof:
        record["scope"] = scope
        args.record_proof.write_text(json.dumps(record), encoding="utf-8")
    if args.candidate:
        temporary = args.candidate.with_suffix(args.candidate.suffix + ".tmp")
        temporary.write_text(json.dumps(candidate, indent=2) + "\n", encoding="utf-8")
        temporary.replace(args.candidate)


if __name__ == "__main__":
    main()
