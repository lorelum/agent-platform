// Run inside the OMP asset image. Loopback inference only; no Worker workspace writes by OMP.
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { once } from 'node:events';
import { randomUUID } from 'node:crypto';
import { createInterface } from 'node:readline';
import { spawn } from 'node:child_process';
import { join } from 'node:path';
import { tmpdir } from 'node:os';

const home = await mkdtemp(join(tmpdir(), 'omp-document-'));
const cwd = join(home, 'workspace');
const requestBodies = [];
const image = { type: 'image', mimeType: 'image/png', data: 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aN9sAAAAASUVORK5CYII=' };
const steerText = 'File: source.go\nSteering attachment: @other.md\n  next line  \n\n[End of file]';
let acceptSteer;
const steered = new Promise(resolve => { acceptSteer = resolve; });
const server = createServer(async (req, res) => {
  let data = ''; for await (const chunk of req) data += chunk;
  requestBodies.push(JSON.parse(data));
  if (requestBodies.length === 1) {
    child.stdin.write(JSON.stringify({ id: 'steer', type: 'ap_literal_steer', message: steerText }) + '\n');
    await steered;
  }
  res.writeHead(200, { 'Content-Type': 'text/event-stream' });
  for (const [delta, finish_reason] of [[{ role: 'assistant', content: 'ok' }, null], [{}, 'stop']]) {
    res.write(`data: ${JSON.stringify({ id: 'response', object: 'chat.completion.chunk', choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
  }
  res.end('data: [DONE]\n\n');
});
server.listen(0, '127.0.0.1'); await once(server, 'listening');
const witness = randomUUID();
const text = '/* reference @other.md */\n/compact\n  source end  \n';
let child;
try {
  const config = join(home, '.omp', 'agent');
  await mkdir(config, { recursive: true }); await mkdir(cwd);
  await writeFile(join(cwd, 'other.md'), witness);
  await writeFile(join(config, 'models.yml'), JSON.stringify({ providers: { fixture: { api: 'openai-completions', baseUrl: `http://127.0.0.1:${server.address().port}/v1`, apiKey: randomUUID(), models: [{ id: 'fixture', name: 'fixture', reasoning: false, input: ['text', 'image'], contextWindow: 65536, maxTokens: 2048, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } }] } } }));
  const asset = '/opt/agent-assets/omp';
  child = spawn(`${asset}/bin/bun`, [`${asset}/node_modules/@oh-my-pi/pi-coding-agent/src/cli.ts`, '--mode', 'rpc-ui', '--model', 'fixture/fixture', '--no-session'], { cwd, env: { ...process.env, HOME: home, PI_CODING_AGENT_DIR: config }, stdio: ['pipe','pipe','inherit'] });
  const timeout = setTimeout(() => child.kill('SIGKILL'), 45000);
  let sent = false;
  try {
    for await (const line of createInterface({ input: child.stdout })) {
      const frame = JSON.parse(line);
      if (frame.type === 'ready' && !sent) {
        sent = true; child.stdin.write(JSON.stringify({ id: 'document', type: 'ap_literal_prompt', message: text, images: [image] }) + '\n');
      }
      if (frame.type === 'response' && frame.id === 'document') assert.notEqual(frame.success, false, frame.error);
      if (frame.type === 'response' && frame.id === 'steer') {
        assert.notEqual(frame.success, false, frame.error); acceptSteer();
      }
      if (requestBodies.length >= 2 && frame.type === 'agent_end') break;
    }
    assert.ok(requestBodies.some(body => JSON.stringify(body.messages).includes(JSON.stringify(text).slice(1,-1))), 'model did not receive the literal document');
    // Native OMP may normalize a PNG into WebP before inference.
    const user = requestBodies[0].messages.find(message => message.role === 'user' && Array.isArray(message.content) && message.content.some(block => block.text === text));
    assert.match(user?.content.find(block => block.type === 'image_url')?.image_url.url ?? '', /^data:image\/(?:webp|png);base64,[A-Za-z0-9+/]{32,}/);
    assert.ok(JSON.stringify(requestBodies.at(-1).messages).includes(JSON.stringify(steerText).slice(1,-1)), 'missing literal steer');
    assert.ok(!JSON.stringify(requestBodies).includes(witness), 'native @file expansion read an unrelated workspace file');
  } finally { clearTimeout(timeout); }
} finally {
  acceptSteer();
  if (child && child.exitCode === null && child.signalCode === null) { const closed = once(child,'close'); child.kill('SIGKILL'); await closed; }
  server.close(); await rm(home, { recursive: true, force: true });
}
