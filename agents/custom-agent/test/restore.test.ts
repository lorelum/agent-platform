import assert from "node:assert/strict";
import { mkdir, mkdtemp, rename, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "bun:test";
import { SessionManager } from "@oh-my-pi/pi-coding-agent";
import { fileURLToPath } from "node:url";
import { prepareLocalSession } from "../src/session";

async function temporary(run: (dir: string) => Promise<void>) {
  const dir = await mkdtemp(join(tmpdir(), "custom-agent-restore-"));
  try {
    await run(dir);
  } finally {
    // All SDK sessions for this fixture have exited before removing it.
    await rm(dir, { recursive: true, force: true, maxRetries: 3 });
  }
}

test("resume retains native or explicit profile selection and rejects a modified selected pack", () => temporary(async root => {
  const child = Bun.spawn([process.execPath, fileURLToPath(new URL("./fixtures/session-binding.ts", import.meta.url)), root], {
    stdout: "inherit", stderr: "inherit",
  });
  assert.equal(await child.exited, 0);
}), 30_000);

test("resume refuses to reuse a transcript after its recorded workspace disappears", () => temporary(async root => {
  const workspace = join(root, "former-workspace");
  await mkdir(workspace);
  const file = SessionManager.createEmptySessionFile(workspace);
  try {
    await rename(workspace, join(root, "moved-workspace"));
    await assert.rejects(prepareLocalSession({
      cwd: root, profilePath: join(root, "profile.json"), packageRoot: root, terminal: true, resume: file,
    }), /Workspace .*former-workspace is unavailable\. Restore that directory/);
  } finally {
    await rm(file, { force: true });
  }
}));
