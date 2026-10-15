// Mock OpenAI-compatible chat/completions endpoint (streaming SSE). No real model is called.
//
// Behaviour per request, decided from the message history:
//   - last message is a tool result -> assistant text "done";
//   - otherwise -> one `bash` tool call whose command is commands[<number of user messages> - 1]
//     (default: `echo ok`).
// Every request is recorded (headers + parsed body); GET /__requests returns them so the
// container smoke can assert on what Pi sent.

import http from "node:http";

export function startMock({ commands = [], port = 0, host = "127.0.0.1" } = {}) {
  const requests = [];
  const server = http.createServer((req, res) => {
    if (req.url === "/__requests") {
      res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(requests));
      return;
    }
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      let body = null;
      try {
        body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      } catch {
        /* recorded as null */
      }
      requests.push({ method: req.method, url: req.url, headers: req.headers, body });
      if (req.method !== "POST" || !req.url.endsWith("/chat/completions") || !body) {
        res.writeHead(404).end();
        return;
      }
      const messages = body.messages ?? [];
      const last = messages[messages.length - 1];
      const users = messages.filter((m) => m.role === "user").length;
      const base = { id: `mock-${requests.length}`, object: "chat.completion.chunk", created: 0, model: body.model };
      const frames = [];
      if (last?.role === "tool") {
        frames.push({ ...base, choices: [{ index: 0, delta: { role: "assistant", content: "done" }, finish_reason: null }] });
        frames.push({ ...base, choices: [{ index: 0, delta: {}, finish_reason: "stop" }] });
      } else {
        const command = commands[users - 1] ?? "echo ok";
        const call = { index: 0, id: `call_${requests.length}`, type: "function", function: { name: "bash", arguments: JSON.stringify({ command }) } };
        frames.push({ ...base, choices: [{ index: 0, delta: { role: "assistant", tool_calls: [call] }, finish_reason: null }] });
        frames.push({ ...base, choices: [{ index: 0, delta: {}, finish_reason: "tool_calls" }] });
      }
      frames.push({ ...base, choices: [], usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 } });
      res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
      for (const f of frames) res.write(`data: ${JSON.stringify(f)}\n\n`);
      res.end("data: [DONE]\n\n");
    });
  });
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(port, host, () => {
      const { port: p } = server.address();
      resolve({
        port: p,
        url: `http://${host}:${p}/v1`,
        requests,
        close: () => new Promise((r) => { server.closeAllConnections(); server.close(r); }),
      });
    });
  });
}

// Standalone (container smoke): MOCK_COMMANDS is a JSON array of bash commands per user turn.
if (process.argv[1]?.endsWith("mock-model.mjs")) {
  const commands = process.env.MOCK_COMMANDS ? JSON.parse(process.env.MOCK_COMMANDS) : [];
  const m = await startMock({ commands, port: Number(process.env.MOCK_PORT || 18080), host: "0.0.0.0" });
  console.log(`mock listening ${m.url}`);
}
