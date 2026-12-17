"""Exercise the published resident entrypoint, manifest hooks, and native asset/projection layout."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, timeout=15, stderr=subprocess.STDOUT, **kwargs)


def run_result(*args, **kwargs):
    return subprocess.run(args, text=True, timeout=15, stdout=subprocess.PIPE, stderr=subprocess.PIPE, **kwargs)


def make_fake_supervisord(bin_dir, marker):
    supervisor = bin_dir / "supervisord"
    supervisor.write_text(
        f'#!/bin/sh\nset -eu\nprintf "ran\\n" > "{marker}"\nprintf "supervisor handoff\\n"\n',
        encoding="utf-8",
    )
    supervisor.chmod(0o755)
    return supervisor


def verify_omp_layout(home, xdg_data_home):
    omp_agent = home / ".omp/agent"
    xdg_omp = xdg_data_home / "omp"
    assert (omp_agent / "config.yml").readlink() == Path("/etc/omp-config/config.yml")
    assert (omp_agent / "models.yml").readlink() == Path("/etc/omp-config/models.yml")
    assert (home / ".omp/plugins").readlink() == Path("/var/lib/omp-state/plugins")
    assert (xdg_omp / "plugins").readlink() == Path("/var/lib/omp-state/plugins")
    assert Path("/var/lib/omp-state/marketplaces.json").is_file()
    assert (xdg_omp / "marketplaces.json").is_file()
    assert (xdg_omp / "marketplaces.json").read_text(encoding="utf-8") == Path(
        "/var/lib/omp-state/marketplaces.json"
    ).read_text(encoding="utf-8")
    for database in ("agent", "history", "stats"):
        expected_db = Path(f"/var/lib/omp-state/db/{database}.db")
        assert expected_db.is_file()
        home_db = (home / ".omp/stats.db") if database == "stats" else (omp_agent / f"{database}.db")
        assert home_db.readlink() == expected_db
        assert (xdg_omp / f"{database}.db").readlink() == expected_db
    for directory in ("sessions", "blobs", "memories", "custom-session-files"):
        expected_dir = Path(f"/var/lib/omp-state/{directory}")
        assert expected_dir.is_dir()
        assert (omp_agent / directory).readlink() == expected_dir
        assert (xdg_omp / directory).readlink() == expected_dir
    assert Path("/var/lib/omp-state/instructions").is_dir()
    assert (omp_agent / "AGENTS.md").readlink() == Path("/var/lib/omp-state/instructions/AGENTS.md")


def run_full():
    assert run("node", "-p", "process.versions.node.split('.')[0]").strip() == "24"
    assert 'VERSION_ID="13"' in Path("/etc/os-release").read_text(encoding="utf-8")
    run("codex", "--version")
    assert run("omp", "--version").strip() == "omp/19.6.0"
    omp_bin = Path("/opt/agents/omp/bin/omp")
    assert omp_bin.is_symlink(), "expected /opt/agents/omp/bin/omp to remain a valid native symlink"
    assert os.access(omp_bin, os.X_OK), "expected /opt/agents/omp/bin/omp symlink to be executable"
    for hook in (Path("/opt/agents/codex/init-resident.sh"), Path("/opt/agents/omp/init-resident.sh")):
        assert not hook.is_symlink() and hook.is_file() and os.access(hook, os.X_OK), f"invalid hook {hook}"
    manifest = json.loads(Path("/etc/agent-platform/resident-agents.json").read_text(encoding="utf-8"))
    assert [agent["id"] for agent in manifest["agents"]] == ["codex", "omp"]
    expected_paths = [agent["delivery"]["mountPath"] for agent in manifest["agents"]]
    projected_paths = [
        line for line in Path("/etc/agent-platform/resident-agent-paths").read_text(encoding="utf-8").splitlines() if line
    ]
    assert projected_paths == expected_paths, projected_paths
    assert not os.path.lexists("/opt/agents/omp/runner"), "ordinary OMP program volume contains custom runner assets"
    for config in ("config.yml", "models.yml"):
        assert Path("/etc/omp-config", config).is_symlink()
    try:
        with open("/etc/omp-config/models.yml", "a", encoding="utf-8") as target:
            target.write("must-not-write")
    except OSError:
        pass
    else:
        raise AssertionError("OMP credential projection is writable")

    with tempfile.TemporaryDirectory(prefix="resident-init-") as directory:
        root = Path(directory)
        template = Path("/etc/codex-config/config.toml")
        template.parent.mkdir(parents=True, exist_ok=True)
        template.write_text('model = "platform-default"\n', encoding="utf-8")
        # Stop at the supervisor handoff; bridge-image-smoke.sh verifies live startup.
        bin_dir = root / "bin"
        bin_dir.mkdir()
        marker = root / "supervisor.ran"
        make_fake_supervisord(bin_dir, marker)
        user_config = 'model = "user-selected"\n'
        for case in ("new", "existing", "user-link", "dangling-link", "legacy-link"):
            home = root / case
            config = home / ".codex/config.toml"
            config.parent.mkdir(parents=True)
            destination = home / "user-config"
            if case == "existing":
                config.write_text(user_config, encoding="utf-8")
            elif case in ("user-link", "dangling-link"):
                if case == "user-link":
                    destination.write_text(user_config, encoding="utf-8")
                config.symlink_to(destination)
            elif case == "legacy-link":
                config.symlink_to(template)
            for _ in range(2):
                marker.unlink(missing_ok=True)
                output = run("/usr/local/bin/resident-start", env=dict(
                    os.environ, HOME=str(home), PATH=f"{bin_dir}:{os.environ['PATH']}"))
                assert output.strip().endswith("supervisor handoff"), output
                assert marker.exists()
                if case in ("user-link", "dangling-link"):
                    assert config.readlink() == destination
                    if case == "user-link":
                        assert destination.read_text(encoding="utf-8") == user_config
                    else:
                        assert not destination.exists()
                else:
                    assert not config.is_symlink()
                    assert config.read_text(encoding="utf-8") == (
                        user_config if case == "existing" else template.read_text(encoding="utf-8")
                    )

        # Verify OMP idempotency, state preservation, and XDG_DATA_HOME default vs explicit override.
        omp_home_default = root / "omp-default-xdg"
        omp_home_default.mkdir()
        shutil.rmtree("/run/omp-data", ignore_errors=True)
        env_default = {k: v for k, v in os.environ.items() if k != "XDG_DATA_HOME"}
        env_default.update(HOME=str(omp_home_default), PATH=f"{bin_dir}:{os.environ['PATH']}")
        output = run("/usr/local/bin/resident-start", env=env_default)
        assert output.strip().endswith("supervisor handoff"), output
        verify_omp_layout(omp_home_default, Path("/run/omp-data"))

        # Mutate persisted OMP files and verify repeat startup preserves them.
        custom_marketplaces = '{"version":1,"marketplaces":[{"name":"persisted"}]}\n'
        Path("/var/lib/omp-state/marketplaces.json").write_text(custom_marketplaces, encoding="utf-8")
        Path("/var/lib/omp-state/db/agent.db").write_bytes(b"persisted-db-bytes")
        Path("/var/lib/omp-state/instructions/AGENTS.md").write_text("# persisted\n", encoding="utf-8")
        output = run("/usr/local/bin/resident-start", env=env_default)
        assert output.strip().endswith("supervisor handoff"), output
        verify_omp_layout(omp_home_default, Path("/run/omp-data"))
        assert Path("/var/lib/omp-state/marketplaces.json").read_text(encoding="utf-8") == custom_marketplaces
        assert Path("/var/lib/omp-state/db/agent.db").read_bytes() == b"persisted-db-bytes"
        assert Path("/var/lib/omp-state/instructions/AGENTS.md").read_text(encoding="utf-8") == "# persisted\n"

        omp_home_custom = root / "omp-custom-xdg"
        omp_home_custom.mkdir()
        custom_xdg = root / "custom-xdg-data"
        shutil.rmtree("/run/omp-data", ignore_errors=True)
        env_custom = dict(
            os.environ,
            HOME=str(omp_home_custom),
            XDG_DATA_HOME=str(custom_xdg),
            PATH=f"{bin_dir}:{os.environ['PATH']}",
        )
        output = run("/usr/local/bin/resident-start", env=env_custom)
        assert output.strip().endswith("supervisor handoff"), output
        verify_omp_layout(omp_home_custom, custom_xdg)
        assert not Path("/run/omp-data/omp").exists()
    print("Published resident initialization: native assets, read-only OMP projection and Codex config migration passed")


def clear_dir_contents(path):
    if path.exists():
        for child in list(path.iterdir()):
            if child.is_symlink() or child.is_file():
                child.unlink()
            else:
                shutil.rmtree(child)


def reset_isolated_state():
    for path in (
        Path("/opt/agents"),
        Path("/var/lib/omp-state"),
        Path("/run/omp-data"),
        Path("/etc/codex-config"),
        Path("/etc/platform-mcp"),
    ):
        if path.is_symlink():
            path.unlink()
        elif path.exists():
            shutil.rmtree(path)
    Path("/opt/agents").mkdir(parents=True, exist_ok=True)
    clear_dir_contents(Path("/run/platform-mcp"))


def install_real_asset(agent_id):
    source = Path("/tmp/real-assets") / agent_id
    assert source.is_dir(), f"missing real exported asset directory {source}"
    shutil.copytree(source, Path("/opt/agents") / agent_id, symlinks=True)


def install_valid_omp_mcp():
    snapshot_bytes = json.dumps({
        "agents": {
            "omp": [{
                "id": "mcp-111111111111111111111111",
                "enabled": True,
                "transport": "http",
                "url": "http://127.0.0.1:18766/mcp",
                "headers": {"X-Smoke": "ok"},
            }],
        },
        "owned": {"omp": ["mcp-111111111111111111111111"]},
    }).encode("utf-8")
    digest = hashlib.sha256(snapshot_bytes).hexdigest()
    Path("/etc/platform-mcp").mkdir(parents=True, exist_ok=True)
    Path("/etc/platform-mcp", f"{digest}.json").write_bytes(snapshot_bytes)
    Path("/etc/codex-config").mkdir(parents=True, exist_ok=True)
    Path("/etc/codex-config/mcp-digest").write_text(digest + "\n", encoding="utf-8")
    return digest


def install_valid_codex_mcp(home):
    codex_cfg = home / ".codex/config.toml"
    codex_cfg.parent.mkdir(parents=True, exist_ok=True)
    codex_cfg.write_text('model = "preseeded"\n', encoding="utf-8")
    snapshot_bytes = json.dumps({
        "agents": {
            "codex": [{
                "id": "mcp-222222222222222222222222",
                "enabled": True,
                "transport": "http",
                "url": "http://127.0.0.1:18766/mcp",
                "headers": {"X-Smoke": "ok"},
            }],
        },
        "owned": {"codex": ["mcp-222222222222222222222222"]},
    }).encode("utf-8")
    digest = hashlib.sha256(snapshot_bytes).hexdigest()
    Path("/etc/platform-mcp").mkdir(parents=True, exist_ok=True)
    Path("/etc/platform-mcp", f"{digest}.json").write_bytes(snapshot_bytes)
    Path("/etc/codex-config").mkdir(parents=True, exist_ok=True)
    Path("/etc/codex-config/mcp-digest").write_text(digest + "\n", encoding="utf-8")
    return digest


def run_isolated_modes():
    with tempfile.TemporaryDirectory(prefix="resident-isolated-") as directory:
        root = Path(directory)
        bin_dir = root / "bin"
        bin_dir.mkdir()
        marker = root / "supervisor.ran"
        make_fake_supervisord(bin_dir, marker)
        base_env = dict(os.environ, PATH=f"{bin_dir}:{os.environ['PATH']}")

        # 1. Codex-only: starts cleanly, produces no OMP side effects.
        reset_isolated_state()
        install_real_asset("codex")
        Path("/etc/codex-config").mkdir(parents=True, exist_ok=True)
        Path("/etc/codex-config/config.toml").write_text('model = "codex-only"\n', encoding="utf-8")
        home = root / "codex-only"
        home.mkdir()
        marker.unlink(missing_ok=True)
        output = run("/usr/local/bin/resident-start", env=dict(base_env, HOME=str(home)))
        assert output.strip().endswith("supervisor handoff"), output
        assert marker.exists()
        assert (home / ".codex/config.toml").read_text(encoding="utf-8") == 'model = "codex-only"\n'
        assert not (home / ".omp").exists()
        assert not Path("/run/omp-data/omp").exists()
        assert not Path("/var/lib/omp-state/db").exists()

        # 2. OMP-only without MCP digest: starts cleanly, skips MCP, produces no Codex side effects.
        reset_isolated_state()
        install_real_asset("omp")
        home = root / "omp-only-no-mcp"
        home.mkdir()
        marker.unlink(missing_ok=True)
        output = run("/usr/local/bin/resident-start", env=dict(base_env, HOME=str(home)))
        assert output.strip().endswith("supervisor handoff"), output
        assert marker.exists()
        verify_omp_layout(home, Path("/run/omp-data"))
        assert not (home / ".codex").exists()
        assert not Path("/run/platform-mcp/receipt.json").exists()

        # 3. OMP-only WITH valid /etc/codex-config/mcp-digest: executes shared mcp-config --startup.
        reset_isolated_state()
        install_real_asset("omp")
        digest = install_valid_omp_mcp()
        home = root / "omp-only-with-mcp"
        home.mkdir()
        marker.unlink(missing_ok=True)
        output = run("/usr/local/bin/resident-start", env=dict(base_env, HOME=str(home)))
        assert output.strip().endswith("supervisor handoff"), output
        assert marker.exists()
        verify_omp_layout(home, Path("/run/omp-data"))
        assert not (home / ".codex").exists()
        receipt = json.loads(Path("/run/platform-mcp/receipt.json").read_text(encoding="utf-8"))
        assert receipt["digest"] == digest
        assert receipt["delivery"]["omp"] == "succeeded"
        assert (home / ".omp/agent/mcp.json").readlink() == Path("/run/platform-mcp/omp.json")

        # 4a. Real Codex + OMP + /opt/agents/omp-custom/runner (no hook in omp-custom) succeeds.
        reset_isolated_state()
        install_real_asset("codex")
        install_real_asset("omp")
        Path("/opt/agents/omp-custom/runner").mkdir(parents=True)
        Path("/opt/agents/omp-custom/runner/run.ts").write_text("// stub\n", encoding="utf-8")
        home = root / "dual-with-omp-custom"
        home.mkdir()
        marker.unlink(missing_ok=True)
        output = run("/usr/local/bin/resident-start", env=dict(base_env, HOME=str(home)))
        assert output.strip().endswith("supervisor handoff"), output
        assert marker.exists()

        # 4b. Manifest execution order (codex -> omp), subprocess isolation, workspace shadowing immunity,
        # and omp-custom ignored even with poison hook.
        reset_isolated_state()
        order_log = root / "hook-order.log"
        Path("/opt/agents/codex").mkdir(parents=True)
        codex_hook = Path("/opt/agents/codex/init-resident.sh")
        codex_hook.write_text(
            f'#!/bin/sh\nset -eu\nprintf "codex\\n" >> "{order_log}"\ncd /tmp\nexport LEAKED_HOOK_VAR=1\n',
            encoding="utf-8",
        )
        codex_hook.chmod(0o555)
        Path("/opt/agents/omp").mkdir(parents=True)
        omp_hook = Path("/opt/agents/omp/init-resident.sh")
        omp_hook.write_text(
            f'#!/bin/sh\nset -eu\ntest -z "${{LEAKED_HOOK_VAR:-}}"\nprintf "omp\\n" >> "{order_log}"\n',
            encoding="utf-8",
        )
        omp_hook.chmod(0o555)
        Path("/opt/agents/omp-custom/runner").mkdir(parents=True)
        for poison in (
            Path("/opt/agents/omp-custom/init-resident.sh"),
            Path("/opt/agents/omp-custom/runner/init-resident.sh"),
        ):
            poison.write_text('#!/bin/sh\necho "omp-custom must never run" >&2\nexit 99\n', encoding="utf-8")
            poison.chmod(0o555)
        poison_workspace = root / "workspace-with-json-py"
        poison_workspace.mkdir()
        (poison_workspace / "json.py").write_text('raise RuntimeError("workspace json.py must not shadow startup")\n', encoding="utf-8")
        home = root / "order-and-isolation"
        home.mkdir()
        marker.unlink(missing_ok=True)
        output = run("/usr/local/bin/resident-start", cwd=str(poison_workspace), env=dict(base_env, HOME=str(home)))
        assert output.strip().endswith("supervisor handoff"), output
        assert marker.exists()
        assert order_log.read_text(encoding="utf-8") == "codex\nomp\n"

        # 5. Fail-closed hook boundary tests WITH valid MCP digest precondition (must block subsequent hooks, MCP, supervisord).
        # Positive control: prove the exact MCP precondition succeeds and writes receipt.json if mcp-config --startup is reached.
        reset_isolated_state()
        probe_home = root / "mcp-positive-control"
        probe_home.mkdir()
        probe_digest = install_valid_codex_mcp(probe_home)
        run("/usr/local/bin/mcp-config", "--startup", env=dict(base_env, HOME=str(probe_home)))
        probe_receipt = json.loads(Path("/run/platform-mcp/receipt.json").read_text(encoding="utf-8"))
        assert probe_receipt["digest"] == probe_digest
        assert probe_receipt["delivery"]["codex"] == "succeeded"

        target_script = root / "external-hook.sh"
        target_script.write_text('#!/bin/sh\nexit 0\n', encoding="utf-8")
        target_script.chmod(0o755)
        external_dir = root / "external-codex-dir"
        external_dir.mkdir()
        (external_dir / "init-resident.sh").write_text('#!/bin/sh\nexit 0\n', encoding="utf-8")
        (external_dir / "init-resident.sh").chmod(0o555)

        omp_ran = root / "omp-hook.ran"
        fail_cases = (
            "empty-dir",
            "missing-hook",
            "symlink-hook",
            "dangling-symlink-hook",
            "directory-hook",
            "non-executable-hook",
            "nonzero-exit-hook",
            "symlink-delivery-dir",
            "codex-cli-is-directory",
            "second-agent-empty-dir",
            "omp-cli-is-directory",
        )
        for case in fail_cases:
            reset_isolated_state()
            omp_ran.unlink(missing_ok=True)
            marker.unlink(missing_ok=True)
            home = root / f"fail-{case}"
            home.mkdir()
            install_valid_codex_mcp(home)

            if case == "second-agent-empty-dir":
                Path("/opt/agents/codex").mkdir(parents=True)
                valid_codex = Path("/opt/agents/codex/init-resident.sh")
                valid_codex.write_text('#!/bin/sh\nexit 0\n', encoding="utf-8")
                valid_codex.chmod(0o555)
                Path("/opt/agents/omp").mkdir(parents=True)
            elif case == "omp-cli-is-directory":
                Path("/opt/agents/codex").mkdir(parents=True)
                valid_codex = Path("/opt/agents/codex/init-resident.sh")
                valid_codex.write_text('#!/bin/sh\nexit 0\n', encoding="utf-8")
                valid_codex.chmod(0o555)
                Path("/opt/agents/omp/bin/omp").mkdir(parents=True)
                shutil.copy2("/tmp/real-assets/omp/init-resident.sh", "/opt/agents/omp/init-resident.sh")
            else:
                # Lightweight OMP sentinel hook avoids copying the full OMP asset tree 9 times.
                Path("/opt/agents/omp").mkdir(parents=True)
                omp_sentinel = Path("/opt/agents/omp/init-resident.sh")
                omp_sentinel.write_text(f'#!/bin/sh\nset -eu\nprintf "ran\\n" > "{omp_ran}"\n', encoding="utf-8")
                omp_sentinel.chmod(0o555)

                codex_dir = Path("/opt/agents/codex")
                if case == "empty-dir":
                    codex_dir.mkdir(parents=True)
                elif case == "missing-hook":
                    install_real_asset("codex")
                    (codex_dir / "init-resident.sh").unlink()
                elif case == "symlink-hook":
                    codex_dir.mkdir(parents=True)
                    (codex_dir / "init-resident.sh").symlink_to(target_script)
                elif case == "dangling-symlink-hook":
                    codex_dir.mkdir(parents=True)
                    (codex_dir / "init-resident.sh").symlink_to(root / "nonexistent-hook.sh")
                elif case == "directory-hook":
                    (codex_dir / "init-resident.sh").mkdir(parents=True)
                    (codex_dir / "init-resident.sh").chmod(0o755)
                elif case == "non-executable-hook":
                    codex_dir.mkdir(parents=True)
                    hook = codex_dir / "init-resident.sh"
                    hook.write_text('#!/bin/sh\nexit 0\n', encoding="utf-8")
                    hook.chmod(0o644)
                elif case == "nonzero-exit-hook":
                    codex_dir.mkdir(parents=True)
                    hook = codex_dir / "init-resident.sh"
                    hook.write_text('#!/bin/sh\nexit 42\n', encoding="utf-8")
                    hook.chmod(0o555)
                elif case == "symlink-delivery-dir":
                    codex_dir.symlink_to(external_dir)
                elif case == "codex-cli-is-directory":
                    (codex_dir / "node_modules/.bin/codex").mkdir(parents=True)
                    shutil.copy2("/tmp/real-assets/codex/init-resident.sh", codex_dir / "init-resident.sh")

            res = run_result("/usr/local/bin/resident-start", env=dict(base_env, HOME=str(home)))
            assert res.returncode != 0, f"case {case}: expected non-zero exit, got 0 (stdout={res.stdout!r})"
            if case == "nonzero-exit-hook":
                assert res.returncode == 42, f"case {case}: expected exit 42, got {res.returncode}"
            assert not omp_ran.exists(), f"case {case}: subsequent hook unexpectedly ran"
            assert not Path("/run/platform-mcp/receipt.json").exists(), f"case {case}: mcp-config --startup unexpectedly ran"
            assert not marker.exists(), f"case {case}: supervisord unexpectedly ran"
    print("Isolated resident startup modes, shared MCP tail, omp-custom isolation, and fail-closed hooks passed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--full", action="store_true", help="Run full dual-agent layout checks (default)")
    mode.add_argument("--isolated-modes", action="store_true",
                      help="Run single-agent, MCP tail, omp-custom, and fail-closed hook checks using /tmp/real-assets")
    args = parser.parse_args()
    if args.isolated_modes:
        run_isolated_modes()
    else:
        run_full()


if __name__ == "__main__":
    main()
