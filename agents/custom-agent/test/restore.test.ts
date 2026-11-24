import assert from "node:assert/strict";
import { mkdir, mkdtemp, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "bun:test";
import { SessionManager } from "@oh-my-pi/pi-coding-agent";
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
  const pack = join(root, "tools", "demo");
  await mkdir(pack, { recursive: true });
  const profile = join(root, "custom-agent.json");
  const helper = join(pack, "helper.ts");
  await writeFile(profile, JSON.stringify({ name: "demo", systemPrompt: "Demo", packages: ["demo"], skills: [], nativeTools: ["read"] }));
  await writeFile(join(pack, "manifest.json"), JSON.stringify({
    contractVersion: 1, id: "demo", entry: "entry.ts",
    tools: [{ name: "fixture_demo", description: "Fixture", approval: "read", inputSchema: { type: "object" } }],
  }));
  await writeFile(join(pack, "entry.ts"), 'import { version } from "./helper"; export const createTools = () => ({ fixture_demo: () => version });');
  await writeFile(helper, "export const version = 1;");
  async function open(profilePath?: string, resume?: string) {
    const child = Bun.spawn([process.execPath, "-e", `
      import { prepareLocalSession } from ${JSON.stringify(new URL("../src/session.ts", import.meta.url).href)};
      import { getBundledModel } from "@oh-my-pi/pi-catalog/models";
      import { Settings } from "@oh-my-pi/pi-coding-agent";
      const options = ${JSON.stringify({
        cwd: root, persist: true, sessionDir: join(root, "sessions"), agentDir: join(root, "agent"), profilePath, resume,
      })};
      const { session, composition } = await prepareLocalSession({
        ...options, model: getBundledModel("openai", "gpt-4o-mini"), settings: Settings.isolated({}),
      });
      try {
        console.log(JSON.stringify({
          file: session.sessionManager.getSessionFile(),
          profileDigest: composition?.profileDigest,
          tools: session.getActiveToolNames(),
        }));
      } finally { await session.dispose(); }
    `], { stdout: "pipe", stderr: "pipe", cwd: fileURLToPath(new URL("..", import.meta.url)) });
    const [out, error, code] = await Promise.all([new Response(child.stdout).text(), new Response(child.stderr).text(), child.exited]);
    if (code !== 0) throw new Error(error);
    const result: { file: string; profileDigest?: string; tools: string[] } = JSON.parse(out);
    return result;
  }
  const native = await open();
  assert(native.tools.includes("bash"));
  assert(!native.tools.includes("fixture_demo"));
  const selected = await open(profile);
  assert(selected.tools.includes("fixture_demo"));
  assert(!selected.tools.includes("bash"));
  await writeFile(profile, "{ not valid JSON");
  const reopenedNative = await open(undefined, native.file);
  assert.equal(reopenedNative.profileDigest, undefined);
  assert.deepEqual(reopenedNative.tools, native.tools);
  const reopenedProfile = await open(undefined, selected.file);
  assert.equal(reopenedProfile.profileDigest, selected.profileDigest);
  assert.deepEqual(reopenedProfile.tools, selected.tools);
  await writeFile(helper, "export const version = 2;");
  await assert.rejects(open(undefined, selected.file), /Selected skill or tool pack revision changed/);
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
