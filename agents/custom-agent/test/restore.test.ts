import assert from "node:assert/strict";
import { mkdir, mkdtemp, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "bun:test";
import { SessionManager } from "@oh-my-pi/pi-coding-agent";
import { compositionEntry, describeChanges, previousComposition } from "../src/composition";
import { assembleResources } from "../src/resources";
import { prepareLocalSession } from "../src/session";

async function temporary(run: (dir: string) => Promise<void>) {
  const dir = await mkdtemp(join(tmpdir(), "custom-agent-restore-"));
  try {
    await run(dir);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

test("native transcript detects an edited pack helper when its entry and tool names stay unchanged", () => temporary(async root => {
  const pack = join(root, "demo");
  await mkdir(pack);
  const profile = join(root, "profile.json");
  const helper = join(pack, "helper.ts");
  await writeFile(profile, JSON.stringify({ name: "demo", systemPrompt: "Demo", packages: ["demo"], skills: [] }));
  await writeFile(join(pack, "manifest.json"), JSON.stringify({ contractVersion: 1, id: "demo", entry: "entry.ts", tools: [] }));
  await writeFile(join(pack, "entry.ts"), 'import "./helper"; export const createTools = () => ({});');
  await writeFile(helper, "export const version = 1;");
  const file = SessionManager.createEmptySessionFile(root);
  try {
    const manager = await SessionManager.open(file);
    const context = { cwd: root, sessionId: manager.getSessionId() };
    const before = await assembleResources(profile, root, context, { fingerprint: true });
    manager.appendCustomEntry(compositionEntry, before.composition);
    await manager.flush();
    await manager.close();
    await writeFile(helper, "export const version = 2;");
    const resumed = await SessionManager.open(file);
    try {
      const after = await assembleResources(profile, root, context, { fingerprint: true });
      assert.deepEqual(describeChanges(previousComposition(resumed), after.composition), ["packs changed: demo"]);
    } finally {
      await resumed.close();
    }
  } finally {
    await rm(file, { force: true });
  }
}));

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

test("resume resolves the default profile inside the recorded workspace", () => temporary(async root => {
  const workspace = join(root, "project");
  await mkdir(workspace);
  await writeFile(join(workspace, "custom-agent.json"), JSON.stringify({
    name: "project", systemPrompt: "Project", skills: [], packages: ["project-tools"],
  }));
  const file = SessionManager.createEmptySessionFile(workspace);
  try {
    // The missing pack error must name the project-relative default, even
    // though the transcript is opened from outside the workspace.
    await assert.rejects(
      prepareLocalSession({ terminal: true, resume: file }),
      error => error instanceof Error && error.message.includes(join(workspace, "tools")),
    );
  } finally {
    await rm(file, { force: true });
  }
}));
