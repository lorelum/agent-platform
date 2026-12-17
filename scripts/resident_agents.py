#!/usr/bin/env python3
"""Read the static resident agent manifest for checkout CI and smoke scripts."""
import json
from pathlib import Path
import re
import sys

MANIFEST_RELPATH = "internal/workercontract/residentagents/resident-agents.json"
_ID_RE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
_IMAGE_RE = re.compile(r"^[a-z0-9][a-z0-9._-]*$")


def load(root=None):
    repo_root = Path(root) if root is not None else Path(__file__).resolve().parents[1]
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
            not isinstance(agent_id, str) or not _ID_RE.fullmatch(agent_id) or agent_id in seen
            or not isinstance(image_name, str) or not _IMAGE_RE.fullmatch(image_name)
            or not isinstance(mount_path, str) or not mount_path.startswith("/")
            or "\n" in mount_path or "\r" in mount_path or ".." in Path(mount_path).parts
        ):
            raise ValueError(f"Invalid agent definition {agent_id!r} in {MANIFEST_RELPATH}")
        seen.add(agent_id)
        result.append(entry)
    return result


def main():
    mode = sys.argv[1] if len(sys.argv) == 2 else ""
    agents = load()
    if mode == "id-image":
        for agent in agents:
            print(f"{agent['id']}\t{agent['imageName']}")
    elif mode == "image-names":
        for agent in agents:
            print(agent["imageName"])
    else:
        raise SystemExit("usage: resident_agents.py <id-image|image-names>")


if __name__ == "__main__":
    main()
