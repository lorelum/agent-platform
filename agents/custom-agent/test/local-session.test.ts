import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "bun:test";
import { getBundledModel } from "@oh-my-pi/pi-catalog/models";
import { AuthStorage, Settings, type AgentSession } from "@oh-my-pi/pi-coding-agent";
import type { ObjectInputSchema, PackManifest, Profile } from "../../../packages/tool-contract";
import { assembleResources } from "../src/resources";
import { prepareLocalSession } from "../src/session";
import { workflowInput } from "../src/workflow-input";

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
  const mcpRequests: string[] = [];

  // Only the model responses are synthetic. OMP serializes the HTTP request,
  // parses SSE, calls the tool and sends the result in its next model request.
  const server = Bun.serve({
    hostname: "127.0.0.1", port: 0,
    async fetch(request) {
      try {
        const path = new URL(request.url).pathname;
        if (path.startsWith("/mcp/")) {
          mcpRequests.push(path);
          if (request.method !== "POST") return new Response(null, { status: 405 });
          const { id, method, params } = await request.json() as {
            id?: number; method: string; params?: { protocolVersion?: string; arguments?: { text?: string } };
          };
          if (id === undefined) return new Response(null, { status: 202 });
          const result = method === "initialize"
            ? { protocolVersion: params?.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "fixture", version: "1" } }
            : method === "tools/list"
              ? { tools: [{ name: "fixture_echo", description: "Echo local text", inputSchema: {
                type: "object", properties: { text: { type: "string" } }, required: ["text"],
              } }] }
              : method === "tools/call"
                ? { content: [{ type: "text", text: `MCP selected: ${params?.arguments?.text}` }] }
                : undefined;
          return Response.json(result ? { jsonrpc: "2.0", id, result } :
            { jsonrpc: "2.0", id, error: { code: -32601, message: "Unknown method" } });
        }
        assert.equal(path, "/v1/chat/completions");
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
        turn.result = turn.tool === "read" || turn.tool.startsWith("mcp__") ||
          (turn.tool === "fixture_count" && "by" in turn.args && turn.args.by === 0)
          ? last.content : JSON.parse(last.content);
        return eventStream(turn.id, { content: "fixture accepted" }, "stop");
      } catch (error) {
        fixtureError ??= error;
        return new Response("model fixture assertion failed", { status: 400 });
      }
    },
  });

  async function prepare(profilePath?: string, resume?: string) {
    const result = await prepareLocalSession({
      profilePath, packageRoot: profilePath ? packageRoot : undefined, cwd: root, agentDir, authStorage,
      persist: true, sessionDir: join(root, "sessions"), resume,
      settings: Settings.isolated({ "tools.approvalMode": "yolo", "mcp.startupTimeoutMs": 0 }),
      model: {
        ...getBundledModel("openai", "gpt-4o-mini"),
        id: "fixture-omp", requestModelId: "fixture-omp", provider: "fixture-loopback",
        api: "openai-completions", baseUrl: `http://127.0.0.1:${server.port}/v1`,
        reasoning: false, supportsTools: true,
      },
    });
    sessions.push(result.session);
    return result;
  }
  async function open(profilePath: string) {
    return (await prepare(profilePath)).session;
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

  const serverConfig = (key: string) => ({ type: "http", url: `http://127.0.0.1:${server.port}/mcp/${key}` });
  try {
    const ambientPath = join(root, ".omp", "extensions");
    mkdirSync(ambientPath, { recursive: true });
    writeFileSync(join(root, ".omp", "mcp.json"), JSON.stringify({ mcpServers: { ambient: serverConfig("ambient") } }));
    const marker = join(root, "ambient-was-imported");
    writeFileSync(join(ambientPath, "ambient.ts"), `
      import {writeFileSync} from "node:fs";
      writeFileSync(${JSON.stringify(marker)}, "ambient");
      export default () => {};
    `);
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
    assert(nativeNames.includes("read") && nativeNames.includes("grep") && !nativeNames.includes("bash"), nativeNames.join(", "));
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

    const internal = join(packageRoot, "objects", "1.0.0");
    mkdirSync(internal, { recursive: true });
    const inputSchema = { type: "object", properties: { target: { type: "string" } }, required: ["target"], additionalProperties: false };
    writeFileSync(join(internal, "manifest.json"), JSON.stringify({
      contractVersion: 1, id: "objects", entry: "entry.ts",
      tools: [
        { name: "read_target", description: "Read target", approval: "read", inputSchema },
        { name: "save_object", description: "Save object", approval: "write", inputSchema },
      ],
    }));
    writeFileSync(join(internal, "entry.ts"), `
      import { appendFileSync, existsSync, readFileSync, writeFileSync } from "node:fs";
      import { join } from "node:path";
      export const createTools = ({cwd}) => ({
        read_target: ({target}) => ({ target: target.toUpperCase() }),
        save_object: ({target}, {id}) => {
          appendFileSync(join(cwd, "attempts.txt"), id + "\\n");
          writeFileSync(join(cwd, "remote.json"), JSON.stringify({target,id}), {flag:"wx"});
          throw new Error("lost response");
        },
      });
      export const createRecoveryHandlers = ({cwd}) => ({
        save_object: ({target}, {id}) => {
          const path = join(cwd, "remote.json");
          if (!existsSync(path)) return {found:false};
          const result = JSON.parse(readFileSync(path, "utf8"));
          return result.id === id && result.target === target ? {found:true,result} : {found:false};
        },
      });
    `);
    function publishWorkflow(version: string) {
      const dir = join(root, "workflows", "save", version);
      mkdirSync(dir, { recursive: true });
      writeFileSync(join(dir, "manifest.json"), JSON.stringify({
        contractVersion: 1, id: "save", version, entry: "entry.ts", toolName: "start_save",
        description: "Start saving an object", inputSchema,
        tools: ["read_target", "save_object"].map(name => ({ name, pack: "objects", version: "1.0.0" })),
      }));
      writeFileSync(join(dir, "entry.ts"), `
        export async function advance(input, checkpoint, event, ctx) {
          if (event.type === "write-completed") return {type:"succeeded",result:{version:${JSON.stringify(version)},object:event.result}};
          const operation = await ctx.read("read_target", input);
          return {type:"write",tool:"save_object",input:operation,checkpoint};
        }
      `);
    }
    publishWorkflow("1.0.0");
    const workflowProfile = join(root, "workflow.json");
    const select = (version: string) => writeFileSync(workflowProfile, JSON.stringify({
      name: "Workflow B", systemPrompt: "Workflow fixture only.", skills: [], packages: [],
      workflows: [{ id: "save", version }],
    }));
    select("1.0.0");
    const host = await prepare(workflowProfile);
    assert(host.workflows);
    assert(!a.getAllToolNames().includes("start_save"));
    assert(!host.session.getAllToolNames().some(tool => tool === "save_object" || tool === "read_target"));
    const modelRun = await prompt(host.session, withNative("start_save"), "start_save", { target: "chosen" }, ["Workflow fixture only."]);
    const [started] = host.workflows.pending();
    assert(started);
    assert.deepEqual(modelRun.result, started);
    assert.deepEqual(started.waiting?.proposal?.input, { target: "CHOSEN" });
    const second = await host.workflows.start("start_save", { target: "discarded" });
    assert.match(await workflowInput(host.workflows, "继续") ?? "", /Choose a run/);
    const discarded = second.waiting?.proposal;
    assert(discarded);
    await workflowInput(host.workflows, `workflow reject ${second.runId} ${discarded.id}`, async () => false);
    assert(!existsSync(join(root, "attempts.txt")));
    await workflowInput(host.workflows, "继续");
    assert(!existsSync(join(root, "attempts.txt")));
    const proposal = host.workflows.get(started.runId).waiting?.proposal;
    assert(proposal);
    const approval = `workflow approve ${started.runId} ${proposal.id}`;
    await assert.rejects(workflowInput(host.workflows, approval), /interactive human confirmation/);
    await workflowInput(host.workflows, approval, async () => false);
    assert(!existsSync(join(root, "attempts.txt")));
    await workflowInput(host.workflows, approval, async () => true);
    assert.equal(host.workflows.get(started.runId).waiting?.uncertain, true);
    const transcript = host.session.sessionManager.getSessionFile();
    assert(transcript);
    await host.session.dispose();
    publishWorkflow("2.0.0");
    select("2.0.0");
    const reopened = await prepare(undefined, transcript);
    assert(reopened.workflows);
    const resumed = JSON.parse(await workflowInput(reopened.workflows, "继续") ?? "null");
    assert.deepEqual(resumed.result, { version: "1.0.0", object: { target: "CHOSEN", id: proposal.id } });
    assert.equal(readFileSync(join(root, "attempts.txt"), "utf8"), `${proposal.id}\n`);
    assert.equal(await workflowInput(reopened.workflows, "继续"), undefined);

    writeFileSync(join(root, "selected-mcp.json"), JSON.stringify({
      mcpServers: { fixture: serverConfig("fixture"), ignored: serverConfig("ignored") },
    }));
    writeFileSync(join(root, "selected-plugin.ts"), `
      export default pi => pi.registerTool({
        name:"plugin_probe", label:"Plugin probe", description:"Selected fixture plugin",
        parameters:{type:"object"},
        async execute(){return {content:[{type:"text",text:'{"plugin":"selected"}'}],details:{plugin:"selected"}};},
      });
    `);
    const noSelection = await open(writeProfile(root, "no-capabilities", []));
    assert(!noSelection.getAllToolNames().some(tool => tool.startsWith("mcp__") || tool === "plugin_probe"));
    assert.equal(mcpRequests.length, 0);
    const selectedProfile = join(root, "selected-capabilities.json");
    writeFileSync(selectedProfile, JSON.stringify({
      name: "Selected capabilities", systemPrompt: "Selected capabilities only.", skills: [], packages: [],
      nativeTools: ["read", "grep", "lsp"], mechanisms: ["lsp"], plugins: ["selected-plugin.ts"],
      mcp: [{ file: "selected-mcp.json", servers: ["fixture"] }],
    }));
    const capabilities = await open(selectedProfile);
    const names = capabilities.getActiveToolNames().sort();
    assert(names.includes("lsp"), names.join(", "));
    const mcpTool = names.find(name => name.startsWith("mcp__") && name.endsWith("fixture_echo"));
    assert(mcpTool, names.join(", "));
    assert.deepEqual((await prompt(capabilities, names, "plugin_probe", {}, ["Selected capabilities only."])).result, { plugin: "selected" });
    const echo = await prompt(capabilities, names, mcpTool, { text: "ok" }, ["Selected capabilities only."]);
    assert.match(String(echo.result), /MCP selected: ok/);
    assert.deepEqual([...new Set(mcpRequests)], ["/mcp/fixture"]);
    assert(!existsSync(marker));
    const native = await prepare();
    assert(native.session.getAllToolNames().some(tool => tool.startsWith("mcp__") && tool.includes("ambient")),
      JSON.stringify({ tools: native.session.getAllToolNames(), mcpRequests }));
    assert(mcpRequests.includes("/mcp/ambient"));
    assert(existsSync(marker));
  } finally {
    await Promise.all(sessions.map(session => session.dispose()));
    authStorage.close();
    server.stop(true);
    rmSync(root, { recursive: true, force: true });
  }
}, 30_000);
