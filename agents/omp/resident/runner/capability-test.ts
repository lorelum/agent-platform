import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { Readable } from 'node:stream';
import { type } from '@oh-my-pi/omptype';
import { registeredTools, run } from './run';

if (process.argv[3] === 'fixture-runner') {
  await run({
    ...registeredTools,
    double: () => ({ tool: {
      name: 'double', label: 'Double', description: 'Double the requested number',
      parameters: type({ value: 'number' }), loadMode: 'essential',
      async execute(_id, args) {
        return { content: [{ type: 'text', text: String(Number(args.value) * 2) }], details: {} };
      },
    } }),
  });
} else {
  // Run inside the OMP asset test container with a disposable model projection.
  const root = await mkdtemp(join(tmpdir(), 'runner-capabilities-'));
  const projection = '/etc/omp-config/models.yml';
  const scenarios = new Map([
    ['result-only', { tools: ['save_result'], commands: ['save_result'], policy: 'allow' }],
    ['double-only', { tools: ['double'], commands: ['double'], policy: 'allow' }],
    ['both', { tools: ['save_result', 'double'], commands: ['double', 'save_result'], policy: 'allow' }],
    ['unknown-native', { tools: [], commands: [], policy: 'allow' }],
    ['denied', { tools: ['double'], commands: ['double'], policy: 'deny' }],
  ]);
  const remote = Bun.serve({ port: 0, async fetch(req) {
    if (req.method !== 'POST') return new Response(null, { status: 404 });
    const body = await req.json();
    const input = JSON.stringify(body.messages.findLast(message => message.role === 'user'));
    const scenario = [...scenarios].find(([name]) => input?.includes(`capability-fixture-${name}`))?.[1];
    if (!scenario) return new Response(null, { status: 400 });
    const tools = new Map(body.tools.map(({ function: tool }) => [tool.name, tool.parameters]));
    assert.deepEqual([...tools.keys()].sort(), [...scenario.tools].sort());
    if (scenario.tools.includes('double')) assert.equal(tools.get('double').properties.value.type, 'number');
    if (scenario.tools.includes('save_result')) assert.equal(tools.get('save_result').properties.markdown.type, 'string');
    const results = body.messages.filter(message => message.role === 'tool');
    for (const result of results) {
      if (result.tool_call_id === 'call_double') {
        if (scenario.policy === 'allow') assert.equal(result.content, '42');
        else assert.match(result.content, /fixture_denied/);
      } else {
        assert.match(result.content, /artifactId/);
      }
    }
    const next = scenario.commands[results.length];
    const args = next === 'double' ? { value: 21 } : { name: 'fixture.md', markdown: 'fixture result\n' };
    const delta = next ? { role: 'assistant', tool_calls: [{ index: 0, id: `call_${next}`, type: 'function',
      function: { name: next, arguments: JSON.stringify(args) } }] } : { role: 'assistant', content: 'fixture complete' };
    const event = (delta, finish_reason) => `data: ${JSON.stringify({ id: 'fixture-capability', object: 'chat.completion.chunk',
      created: 1, model: 'fixture', choices: [{ index: 0, delta, finish_reason }] })}\n\n`;
    return new Response(event(delta, null) + event({}, next ? 'tool_calls' : 'stop') + 'data: [DONE]\n\n',
      { headers: { 'content-type': 'text/event-stream' } });
  } });
  try {
    await mkdir('/etc/omp-config', { recursive: true });
    await mkdir('/run/agent/result', { recursive: true });
    await Bun.write(projection, JSON.stringify({ providers: { offline: { api: 'openai-completions',
      baseUrl: `http://127.0.0.1:${remote.port}/v1`, apiKey: 'fixture-only',
      models: [{ id: 'fixture', name: 'Fixture model', contextWindow: 100_000, maxTokens: 4000 }],
    } } }));
    for (const [name, scenario] of [...scenarios, ['unknown', { tools: ['missing'], commands: [], policy: 'allow' }]] as const) {
      const cwd = join(root, name);
      const history = join(cwd, 'history');
      await mkdir(history, { recursive: true });
      const proc = Bun.spawn([process.execPath, 'run', '--no-env-file', import.meta.path, history, 'fixture-runner'], {
        cwd, env: { ...process.env, HOME: cwd, OMP_DAEMON_IDLE_EXIT_GRACE_MS: '1' }, stdin: 'pipe', stdout: 'pipe', stderr: 'inherit',
      });
      const send = frame => { proc.stdin.write(JSON.stringify(frame) + '\n'); proc.stdin.flush(); };
      try {
        send({ model: 'offline/fixture', systemInstructions: 'Fixture instructions', runId: name, conversationId: 'fixture',
          mode: 'interactive', nativeTools: name === 'unknown-native' ? ['missing'] : [], tools: scenario.tools,
          toolPolicies: scenario.tools.length ? Object.fromEntries(scenario.tools.map(tool => [tool, scenario.policy])) : undefined });
        const lines = createInterface({ input: Readable.fromWeb(proc.stdout) });
        let terminal;
        let timedOut = false;
        const scenarioTimeoutMs = 30_000;
        const requested: string[] = [];
        const timeout = setTimeout(() => { timedOut = true; proc.kill(); }, scenarioTimeoutMs);
        try {
          for await (const line of lines) {
            const frame = JSON.parse(line);
            switch (frame.type) {
              case 'ready':
                send(`${name === 'double-only' ? '/tool:double ' : ''}capability-fixture-${name}`);
                break;
              case 'tool_request':
                assert.equal(frame.toolName, 'double');
                requested.push(frame.toolName);
                send({ action: 'tool_decision', callId: frame.callId, decision: scenario.policy, reason: 'fixture_denied' });
                break;
              case 'result_request':
                requested.push('save_result');
                send({ action: 'result_decision', callId: frame.artifact.callId, decision: 'allow', reason: '' });
                break;
              case 'result_committed':
                assert.equal(await readFile(`/run/agent/result/${frame.artifact.artifactId}/result.md`, 'utf8'), 'fixture result\n');
                break;
              case 'succeeded':
              case 'failed':
                terminal = frame;
                proc.stdin.end();
                break;
            }
          }
        } finally {
          clearTimeout(timeout);
        }
        assert.ok(!timedOut, `scenario ${name} timed out after ${scenarioTimeoutMs}ms without terminal frame`);
        assert.deepEqual(terminal, name === 'unknown' ? { type: 'failed', failure: 'custom_tool_unsupported' }
          : name === 'unknown-native' ? { type: 'failed', failure: 'native_tool_unsupported' }
          : { type: 'succeeded', result: 'fixture complete' });
        assert.deepEqual(requested, scenario.commands);
      } finally {
        proc.kill();
        await proc.exited;
      }
    }
    console.log('Real SDK custom tool schemas, executions, forced command, denial and unknown selection passed.');
  } finally {
    remote.stop(true);
    await rm(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  }
}
