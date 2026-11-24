import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "bun:test";
import { getBundledModel } from "@oh-my-pi/pi-catalog/models";
import { AuthStorage, Settings, type AgentSession } from "@oh-my-pi/pi-coding-agent";
import type { ObjectInputSchema, PackManifest, Profile } from "../../../packages/tool-contract";
import { assembleResources } from "../src/resources";
import { openLocalSession } from "../src/session";

const countSchema = {
  type: "object",
  properties: { by: { type: "integer", minimum: 1 } },
  required: ["by"], additionalProperties: false,
} satisfies ObjectInputSchema;
const emptySchema: ObjectInputSchema = { type: "object", additionalProperties: false };

function writePack(root: string, id: string, tool: string, inputSchema: ObjectInputSchema, module: string) {
  const dir = join(root, id);
  mkdirSync(dir, { recursive: true });
  const manifest: PackManifest = {
    contractVersion: 1, id, entry: "entry.ts",
    tools: [{ name: tool, description: "Return fixture data.", approval: "read", inputSchema }],
  };
  writeFileSync(join(dir, "manifest.json"), JSON.stringify(manifest));
  writeFileSync(join(dir, manifest.entry), module);
}

function writeProfile(root: string, name: string, packages: string[], skills: string[] = []) {
  const path = join(root, `${name}.json`);
  const profile: Profile = { name, packages, skills, systemPrompt: `System fixture for ${name}` };
  writeFileSync(path, JSON.stringify(profile));
  return path;
}

test("an invalid later manifest is rejected before importing the first pack", async () => {
  const root = mkdtempSync(join(tmpdir(), "custom-agent-invalid-"));
  try {
    writePack(root, "first", "duplicate", emptySchema, 'throw new Error("entry was imported");');
    writePack(root, "later", "duplicate", emptySchema, 'throw new Error("entry was imported");');
    const profile = writeProfile(root, "invalid", ["first", "later"]);
    await assert.rejects(
      assembleResources(profile, root, { cwd: root, sessionId: "invalid" }),
      /Duplicate tool name "duplicate": project pack first and project pack later/,
    );
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

type WireMessage = { role: string; content: string; tool_call_id?: string };
type RequestBody = {
  model: string;
  tools?: { function: { name: string; parameters: ObjectInputSchema } }[];
  messages: WireMessage[];
};
type Turn = {
  id: string;
  names: string[];
  tool: string;
  args: object;
  systemText: string[];
  requests: number;
  result?: unknown;
};

function chunk(id: string, delta: object, finish: string | null) {
  return `data: ${JSON.stringify({ id, object: "chat.completion.chunk", created: 1, model: "fixture-omp", choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`;
}

function eventStream(id: string, delta: object, finish: string) {
  return new Response(chunk(id, { role: "assistant", ...delta }, null) + chunk(id, {}, finish) + "data: [DONE]\n\n", {
    headers: { "content-type": "text/event-stream" },
  });
}

test("OMP keeps native tools and context while profile tools and pack state stay session-local", async () => {
  const root = mkdtempSync(join(tmpdir(), "custom-agent-omp-"));
  const packageRoot = join(root, "packs");
  const agentDir = join(root, "agent");
  mkdirSync(agentDir);
  const authStorage = await AuthStorage.create(join(agentDir, "fixture-auth.db"));
  // Public placeholder, used only by the loopback model fixture.
  authStorage.keys.setRuntime("fixture-loopback", "fixture-placeholder");
  const sessions: AgentSession[] = [];
  let turn: Turn | undefined;
  let fixtureError: unknown;
  let callNumber = 0;

  // Only the model responses are synthetic. OMP serializes the HTTP request,
  // parses SSE, calls the tool and sends the result in its next model request.
  const server = Bun.serve({
    hostname: "127.0.0.1", port: 0,
    async fetch(request) {
      try {
        assert.equal(new URL(request.url).pathname, "/v1/chat/completions");
        assert(turn, "unexpected model request");
        const wire = await request.json() as RequestBody;
        assert.equal(wire.model, "fixture-omp");
        const names = (wire.tools ?? []).map(tool => tool.function.name).sort();
        assert.deepEqual(names, turn.names);
        const system = wire.messages.filter(message => message.role === "system").map(message => message.content).join("\n");
        for (const part of turn.systemText) assert(system.includes(part), `missing ${part} in system prompt`);
        if (!turn.systemText.includes("Fixture skill text for A only")) {
          assert(!system.includes("Fixture skill text for A only"), "unselected skill reached the model");
        }
        const last = wire.messages.at(-1);
        if (++turn.requests === 1) {
          assert.equal(last?.role, "user");
          const tool = wire.tools?.find(tool => tool.function.name === turn?.tool);
          assert(tool, "selected tool not sent to model");
          if (turn.tool === "fixture_count") {
            // Provider schema normalization may omit constraints on the wire.
            assert.ok(tool.function.parameters.properties && "by" in Object(tool.function.parameters.properties));
            assert.deepEqual(tool.function.parameters.required, countSchema.required);
          }
          const call = { id: turn.id, index: 0, type: "function", function: { name: turn.tool, arguments: JSON.stringify(turn.args) } };
          return eventStream(turn.id, { tool_calls: [call] }, "tool_calls");
        }
        assert.equal(turn.requests, 2);
        assert(last?.role === "tool", "expected the SDK tool result");
        assert.equal(last.tool_call_id, turn.id);
        turn.result = turn.tool === "read" || (turn.tool === "fixture_count" && "by" in turn.args && turn.args.by === 0)
          ? last.content : JSON.parse(last.content);
        return eventStream(turn.id, { content: "fixture accepted" }, "stop");
      } catch (error) {
        fixtureError ??= error;
        return new Response("model fixture assertion failed", { status: 400 });
      }
    },
  });

  async function open(profilePath: string) {
    const session = await openLocalSession({
      profilePath, packageRoot, cwd: root, agentDir, authStorage,
      settings: Settings.isolated({ "tools.approvalMode": "always-ask" }),
      model: {
        ...getBundledModel("openai", "gpt-4o-mini"),
        id: "fixture-omp", requestModelId: "fixture-omp", provider: "fixture-loopback",
        api: "openai-completions", baseUrl: `http://127.0.0.1:${server.port}/v1`,
        reasoning: false, supportsTools: true,
      },
    });
    sessions.push(session);
    return session;
  }

  async function prompt(session: AgentSession, names: string[], tool: string, args: object, systemText: string[]) {
    const current: Turn = { id: `call_${++callNumber}`, names, tool, args, systemText, requests: 0 };
    turn = current;
    try {
      await session.prompt(`Run fixture ${current.id}.`);
      if (fixtureError) throw fixtureError;
      const last = session.messages.at(-1);
      assert(last?.role === "assistant" && last.stopReason === "stop", JSON.stringify(last));
      assert(last.content.some(item => item.type === "text" && item.text === "fixture accepted"));
      assert.equal(current.requests, 2);
      return { id: current.id, result: current.result };
    } finally {
      turn = undefined;
    }
  }

  try {
    writePack(packageRoot, "common", "fixture_count", countSchema, `
      export function createTools({ cwd, sessionId }) {
        let count = 0;
        return { fixture_count: ({ by }, { id, signal }) => {
          signal?.throwIfAborted();
          return { count: count += by, cwd, sessionId, id };
        } };
      }
    `);
    for (const key of ["a", "b"]) {
      writePack(packageRoot, key, `only_${key}`, emptySchema,
        `export const createTools = () => ({ only_${key}: () => ({ key: ${JSON.stringify(key)} }) });`);
    }
    writeFileSync(join(root, "SKILL.md"), "Fixture skill text for A only");
    writeFileSync(join(root, "AGENTS.md"), "Native project context fixture.");
    writeFileSync(join(root, "native.txt"), "native read fixture");
    const empty = await open(writeProfile(root, "empty", []));
    const nativeNames = empty.getActiveToolNames().sort();
    assert(nativeNames.includes("read") && nativeNames.includes("bash"), nativeNames.join(", "));
    const nativeContext = ["You are omp's trusted coding assistant.", "Native project context fixture."];
    const nativeRead = await prompt(empty, nativeNames, "read", { path: "native.txt" }, [...nativeContext, "System fixture for empty"]);
    assert.match(String(nativeRead.result), /native read fixture/);
    writePack(packageRoot, "conflict", "read", emptySchema, 'export const createTools = () => ({ read: () => "not native" });');
    await assert.rejects(open(writeProfile(root, "conflict", ["conflict"])), /Duplicate tool name "read": project pack conflict and <builtin:read>/);
    const withNative = (...project: string[]) => [...nativeNames, ...project].sort();
    const a = await open(writeProfile(root, "A", ["common", "a"], ["SKILL.md"]));
    const b = await open(writeProfile(root, "B", ["common", "b"]));
    const runA = (by: number) => prompt(a, withNative("fixture_count", "only_a"), "fixture_count", { by }, [...nativeContext, "System fixture for A", "Fixture skill text for A only"]);
    const aFirst = await runA(2);
    const invalid = await runA(0);
    assert.match(String(invalid.result), /minimum|>=\s*1|at least 1/i);
    const bFirst = await prompt(b, withNative("fixture_count", "only_b"), "fixture_count", { by: 1 }, ["System fixture for B"]);
    const aAgain = await runA(3);
    const cwd = realpathSync(root);
    const aId = a.sessionManager.getSessionId();
    const bId = b.sessionManager.getSessionId();
    assert.notEqual(aId, bId);
    assert.deepEqual(aFirst.result, { count: 2, cwd, sessionId: aId, id: aFirst.id });
    assert.deepEqual(bFirst.result, { count: 1, cwd, sessionId: bId, id: bFirst.id });
    assert.deepEqual(aAgain.result, { count: 5, cwd, sessionId: aId, id: aAgain.id });

    const suffix = randomUUID().replaceAll("-", "");
    const name = `new_${suffix}`;
    writePack(packageRoot, `new-${suffix}`, name, emptySchema,
      `export const createTools = () => ({ ${name}: async () => ["new-pack"] });`);
    const c = await open(writeProfile(root, "C", [`new-${suffix}`]));
    assert.deepEqual((await prompt(c, withNative(name), name, {}, ["System fixture for C"])).result, ["new-pack"]);
  } finally {
    await Promise.all(sessions.map(session => session.dispose()));
    authStorage.close();
    server.stop(true);
    rmSync(root, { recursive: true, force: true });
  }
}, 30_000);
