import assert from "node:assert/strict";
import { mkdir, writeFile } from "node:fs/promises";
import { join } from "node:path";
import { Settings } from "@oh-my-pi/pi-coding-agent";
import { getBundledModel } from "@oh-my-pi/pi-catalog/models";
import { prepareLocalSession } from "../../src/session";

async function check(root: string) {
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
    const { session, composition } = await prepareLocalSession({
      cwd: root, persist: true, sessionDir: join(root, "sessions"), agentDir: join(root, "agent"), profilePath, resume,
      model: getBundledModel("openai", "gpt-4o-mini"), settings: Settings.isolated({}),
    });
    try {
      const file = session.sessionManager.getSessionFile();
      assert(file);
      return { file, profileDigest: composition?.profileDigest, tools: session.getActiveToolNames() };
    } finally {
      await session.dispose();
    }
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
}

await check(process.argv[2]);
process.exit(0);
