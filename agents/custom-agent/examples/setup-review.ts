import { mkdtemp, mkdir, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

const root = await mkdtemp(join(tmpdir(), "custom-agent-review-"));
const pack = join(root, "packs", "review-note");
const workspace = join(root, "work");
await mkdir(pack, { recursive: true });
await mkdir(workspace);
await writeFile(join(workspace, "note.txt"), "original\n");
const writeJson = (path: string, data: unknown) => writeFile(path, JSON.stringify(data, null, 2));
const profile = {
  name: "review-note",
  systemPrompt: "For review call review_note with the requested replacement. To apply call apply_note only after an explicit confirmation of the current review. To cancel call cancel_note. A bare ‘continue’ never confirms a write. Report the tool result. After reopening, ask for a new review before applying.",
  skills: [],
  packages: ["review-note"],
};
await writeJson(join(root, "review.json"), profile);
await writeJson(join(root, "empty.json"), { ...profile, name: "no-tools", systemPrompt: "Reply without tools.", packages: [] });
const emptySchema = { type: "object", additionalProperties: false };
await writeJson(join(pack, "manifest.json"), {
  contractVersion: 1, id: "review-note", entry: "entry.ts",
  tools: [
    { name: "review_note", description: "Show current note and stage a replacement in this session.", approval: "read", inputSchema: {
      ...emptySchema, properties: { replacement: { type: "string" } }, required: ["replacement"],
    } },
    { name: "apply_note", description: "Apply the staged replacement after explicit review confirmation.", approval: "write", inputSchema: emptySchema },
    { name: "cancel_note", description: "Discard the in-memory review.", approval: "read", inputSchema: emptySchema },
  ],
});
await writeFile(join(pack, "note.ts"), 'export const filename = "note.txt";\n');
await writeFile(join(pack, "entry.ts"), `
import { readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { filename } from "./note";

export function createTools({ cwd }: { cwd: string }) {
  const path = join(cwd, filename);
  let review: { before: string; replacement: string } | undefined;
  return {
    review_note({ replacement }: { replacement: string }) {
      review = { before: readFileSync(path, "utf8"), replacement };
      return review;
    },
    apply_note() {
      const current = review;
      review = undefined;
      if (!current) return { status: "review-required" };
      if (readFileSync(path, "utf8") !== current.before) return { status: "content-changed-review-required" };
      writeFileSync(path, current.replacement);
      return { status: "applied" };
    },
    cancel_note() {
      review = undefined;
      return { status: "cancelled" };
    },
  };
}
`);
console.log(root);

if (process.argv.includes("--serve")) {
  const agent = join(root, "agent");
  await mkdir(agent);
  await writeFile(join(agent, "approval.yml"), "tools:\n  approvalMode: always-ask\n");
  const server = Bun.serve({
    hostname: "127.0.0.1", port: 0,
    async fetch(request) {
      if (new URL(request.url).pathname !== "/v1/chat/completions") return new Response(null, { status: 404 });
      const body = await request.json() as {
        messages: { role: string; content: string | { type: string; text?: string }[] }[];
        tools?: { function: { name: string } }[];
      };
      const names = body.tools?.map(tool => tool.function.name).sort() ?? [];
      const last = body.messages.at(-1);
      const content = last?.content;
      const text = (Array.isArray(content) ? content.filter(part => part.type === "text").map(part => part.text).join("\n") : content ?? "").trim();
      console.log(JSON.stringify({ tools: names, role: last?.role, content: text }));
      const command = text.split("\n").at(-1) ?? "";
      const call = last?.role !== "user" || text.includes("<composer-prediction>") ? undefined
        : /^review /i.test(command) ? { name: "review_note", args: { replacement: `${command.slice(7)}\n` } }
        : command === "confirm" || command === "probe stale confirmation" ? { name: "apply_note", args: {} }
        : command === "cancel" ? { name: "cancel_note", args: {} }
        : undefined;
      const id = crypto.randomUUID();
      const sendTool = call && names.includes(call.name);
      const delta = sendTool
        ? { tool_calls: [{ index: 0, id, type: "function", function: { name: call.name, arguments: JSON.stringify(call.args) } }] }
        : { content: last?.role === "tool" ? text : names.includes("review_note") ? "Request a fresh review or explicitly confirm." : "No review tools selected." };
      const chunk = (delta: object, finish_reason: string | null) =>
        `data: ${JSON.stringify({ id, object: "chat.completion.chunk", created: 1, model: "local-review", choices: [{ index: 0, delta, finish_reason }] })}\n\n`;
      return new Response(chunk({ role: "assistant", ...delta }, null) + chunk({}, sendTool ? "tool_calls" : "stop") + "data: [DONE]\n\n", {
        headers: { "content-type": "text/event-stream" },
      });
    },
  });
  await writeJson(join(agent, "models.yml"), { providers: {
    "fixture-loopback": {
      baseUrl: `http://127.0.0.1:${server.port}/v1`,
      api: "openai-completions",
      apiKey: "fixture-placeholder",
      models: [{ id: "local-review", name: "Review fixture", contextWindow: 8192, maxTokens: 1024 }],
    },
  } });
  console.log("Loopback model fixture is ready.");
}
