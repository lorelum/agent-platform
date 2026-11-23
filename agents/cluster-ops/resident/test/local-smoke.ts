import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { Readable } from 'node:stream';
import { DeploymentPR } from '../src/deploy';
import { git, head, snapshot, recordCommit } from '../src/worktree';

const root = mkdtempSync(join(tmpdir(), 'cluster-ops-smoke-'));
const workspace = join(root, 'worktree');
const agent = join(root, 'omp');
mkdirSync(agent);
mkdirSync(workspace);
const model = { id: 'fixture', name: 'Fixture', reasoning: false, input: ['text'], contextWindow: 128_000, maxTokens: 4096, cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 } };
let promptCount = 0;
let sourceSha = '';
const requests: Array<{ tools?: { function: { name: string } }[]; messages: { role: string; content: string }[] }> = [];
const server = Bun.serve({ hostname: '127.0.0.1', port: 0, async fetch(request) {
  const body = await request.json();
  requests.push(body);
  const first = promptCount++ === 0;
  const delta = first ? { role: 'assistant', tool_calls: [{ index: 0, id: 'fixture-call', type: 'function', function: { name: 'source', arguments: JSON.stringify({ sha: sourceSha, path: 'README.md' }) } }] } : { role: 'assistant', content: 'Fixture inspected.' };
  const frame = (data: object, finish_reason: string | null) => `data: ${JSON.stringify({ id: 'fixture', object: 'chat.completion.chunk', model: body.model, choices: [{ index: 0, delta: data, finish_reason }] })}\n\n`;
  return new Response(`${frame(delta, null)}${frame({}, first ? 'tool_calls' : 'stop')}data: [DONE]\n\n`, { headers: { 'content-type': 'text/event-stream' } });
} });
writeFileSync(join(agent, 'config.yml'), JSON.stringify({ setupVersion: 2, enabledModels: ['fixture/fixture'] }));
writeFileSync(join(agent, 'models.yml'), JSON.stringify({ providers: { fixture: { api: 'openai-completions', baseUrl: server.url.href, apiKey: 'fixture', models: [model] } } }));

try {
  git(workspace, ['init', '-b', 'cluster-ops/fixture-001']);
  git(workspace, ['config', 'user.name', 'Fixture']);
  git(workspace, ['config', 'user.email', 'fixture@example.invalid']);
  writeFileSync(join(workspace, 'README.md'), 'fixture-source-marker\n');
  git(workspace, ['add', 'README.md']);
  git(workspace, ['commit', '-m', 'fixture base']);
  sourceSha = head(workspace);
  writeFileSync(join(workspace, 'new.txt'), 'untracked review marker\n');
  const staged = snapshot(workspace, sourceSha);
  assert.match(staged.patch, /\+untracked review marker/);
  assert.equal(git(workspace, ['diff', '--cached']), '');
  class LocalProposal extends DeploymentPR {
    override target() {
      return { repo: 'fixture/repo', repoId: 1, pushRepo: 'fixture/repo', pushRepoId: 1, base: 'main' };
    }
    override proposal() {
      return { local: head(workspace), pushed: undefined, pr: undefined, branch: 'cluster-ops/fixture-001',
        base: sourceSha, ...snapshot(workspace, sourceSha) };
    }
  }
  const proposal = new LocalProposal(workspace);
  const description = { title: 'Fixture', body: 'Fixture PR', impact: 'Fixture namespace only' };
  assert.deepEqual(await proposal.propose(description, async () => false), { state: 'cancelled' });
  assert.equal(head(workspace), sourceSha);
  await assert.rejects(proposal.propose(description, async () => {
    writeFileSync(join(workspace, 'new.txt'), 'changed after review\n');
    return true;
  }), /Proposal changed after review/);
  assert.equal(head(workspace), sourceSha);
  const commit = recordCommit(workspace, 'cluster-ops/fixture-001', sourceSha, staged.tree, 'fixture candidate');
  assert.match(git(workspace, ['show', `${commit}:new.txt`]), /untracked review marker/);
  assert.match(await Bun.file(join(workspace, 'new.txt')).text(), /changed after review/);

  const entry = new URL('../src/main.ts', import.meta.url);
  const child = Bun.spawn([process.execPath, Bun.fileURLToPath(entry), '--mode', 'rpc-ui', '--no-session', '--model', 'fixture/fixture'], {
    cwd: workspace, stdin: 'pipe', stdout: 'pipe', stderr: 'inherit',
    env: { ...process.env, PI_CODING_AGENT_DIR: agent, XDG_DATA_HOME: root, XDG_CACHE_HOME: root, XDG_STATE_HOME: root },
  });
  const timer = setTimeout(() => child.kill(), 20_000);
  try {
    for (const command of [{ id: 'state', type: 'get_state' }, { id: 'shell', type: 'bash', command: 'echo must-not-run' },
      { id: 'prompt', type: 'prompt', message: 'Inspect the fixture source.' }]) child.stdin.write(`${JSON.stringify(command)}\n`);
    child.stdin.flush();
    const responses = new Map();
    for await (const line of createInterface({ input: Readable.fromWeb(child.stdout) })) {
      const frame = JSON.parse(line);
      if (frame.id) responses.set(frame.id, frame);
      if (frame.type === 'prompt_result') break;
    }
    assert.equal(responses.get('state')?.data.model.id, 'fixture');
    assert.equal(responses.get('shell')?.success, false);
    assert.ok(requests.length >= 2, 'SDK did not dispatch and execute the source tool');
    const names = requests.flatMap(request => request.tools?.map(tool => tool.function.name) ?? []);
    assert.ok(names.includes('source'), `Model tool names: ${names.join(', ')}`);
    assert.ok(!names.some(name => ['bash', 'eval', 'task', 'read', 'write'].includes(name)));
    assert.ok(requests.some(request => request.messages.some(message => message.role === 'tool' && JSON.stringify(message.content).includes('fixture-source-marker'))));
    console.log('Local Git snapshot and real OMP RPC/source-tool execution passed against a loopback model fixture.');
  } finally {
    clearTimeout(timer);
    child.kill();
    await child.exited;
  }
} finally {
  server.stop(true);
  rmSync(root, { recursive: true, force: true });
}
