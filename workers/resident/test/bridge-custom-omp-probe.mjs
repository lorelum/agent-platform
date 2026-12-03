import assert from 'node:assert/strict';
import { on, once } from 'node:events';
import { createServer } from 'node:http';

export async function smokeCustomOMP(WebSocket, read) {
  async function session(revision, persistence, prompt) {
    const socket = new WebSocket('wss://127.0.0.1:4601/v1/process', 'ap-worker-bridge.v2', {
      cert: read('central.pem'), key: read('central.key'), ca: read('ca.pem'),
    });
    await once(socket, 'open');
    const launch = 'omp-custom-agent';
    const sessionId = 'custom-smoke-agent';
    const control = frame => socket.send(JSON.stringify(frame));
    const input = frame => socket.send(Buffer.from('\x01' + JSON.stringify({ sessionId, ...frame }) + '\n'));
    control({ type: 'PREPARE_START', podUid: 'fixture-pod', launch, writerKey: sessionId });
    const decoder = new TextDecoder();
    const events = [];
    let finished, remainder = '', stderr = '';
    for await (const [packet, binary] of on(socket, 'message', { close: ['close'] })) {
      if (!binary) {
        const frame = JSON.parse(packet);
        if (frame.type === 'START_PREPARED') {
          control({ type: 'START', podUid: 'fixture-pod', cwd: '/workspace', launch,
            customOmp: { configId: 'bridge-smoke', revision } });
        } else if (frame.type === 'STARTED') {
          input({ type: 'session.open', requestId: 'open', persistence, history: persistence ? 'replay' : 'skip',
            config: { cwd: '/workspace', persist: true, env: {}, mcpServers: {}, settings: {} } });
        } else if (frame.type === 'FINISHED') {
          finished = frame;
        } else assert.ok(['STDIN_CREDIT', 'STDOUT_EOF', 'STDERR_EOF'].includes(frame.type), JSON.stringify(frame));
        continue;
      }
      if (packet[0] === 3) {
        stderr += packet.subarray(1).toString();
        continue;
      }
      assert.equal(packet[0], 2);
      remainder += decoder.decode(packet.subarray(1), { stream: true });
      for (let end; (end = remainder.indexOf('\n')) !== -1;) {
        const event = JSON.parse(remainder.slice(0, end));
        remainder = remainder.slice(end + 1);
        events.push(event);
        if (event.type === 'session.ready' && prompt) {
          input({ type: 'session.prompt', prompt: { clientMessageId: 'test-message', delivery: 'auto', input: { type: 'message',
            content: [{ type: 'text', text: prompt }] } } });
        } else if (event.type === 'session.ready' || (event.type === 'session.turn' && event.state === 'completed')) {
          input({ type: 'session.close', requestId: 'close' });
        } else if ((event.type === 'request.completed' && event.requestId === 'close') || event.type === 'request.failed' ||
                   (event.type === 'session.turn' && ['failed', 'canceled'].includes(event.state))) {
          control({ type: 'STDIN_EOF' });
        }
      }
    }
    assert.equal(finished?.exitCode, 0, `${JSON.stringify(finished)}\n${stderr}\n${JSON.stringify(events)}`);
    return events;
  }

  const requests = [];
  const model = createServer(async (req, res) => {
    let raw = '';
    for await (const chunk of req) raw += chunk;
    const request = JSON.parse(raw);
    requests.push(request);
    res.writeHead(200, { 'content-type': 'text/event-stream' });
    const chunk = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({
      id: 'custom-smoke', object: 'chat.completion.chunk', created: 1, model: request.model,
      choices: [{ index: 0, delta, finish_reason }],
    })}\n\n`);
    chunk({ role: 'assistant', content: 'custom bridge reply' });
    chunk({}, 'stop');
    res.end('data: [DONE]\n\n');
  });
  model.listen(18765, '127.0.0.1');
  await once(model, 'listening');
  try {
    const prompt = 'Persist this exact prompt.';
    const first = await session(1, undefined, prompt);
    const saved = first.find(event => event.type === 'session.opened')?.persistence;
    assert.equal(saved?.data.revision, 1, JSON.stringify(first));
    assert.ok(first.some(event => event.type === 'session.turn' && event.state === 'completed'), JSON.stringify(first));
    const actual = requests.find(request => JSON.stringify(request.messages).includes(prompt));
    assert.match(JSON.stringify(actual?.messages ?? []), /First revision\./);
    assert.equal(actual?.model, 'smoke');
    const second = await session(2);
    assert.equal(second.find(event => event.type === 'session.opened')?.persistence.data.revision, 2);
    const restored = await session(1, saved);
    assert.deepEqual(restored.find(event => event.type === 'session.opened')?.persistence, saved);
    assert.ok(restored.some(event => event.type === 'timeline.item' && event.item.text === prompt), JSON.stringify(restored));
    const absent = await session(3);
    assert.match(absent.find(event => event.type === 'request.failed')?.error.message ?? '', /bridge-smoke@3.*unavailable/);
    console.log('Custom OMP selected both revisions, restored original native history and rejected a missing revision');
  } finally {
    model.closeAllConnections();
    model.close();
  }
}
