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
    const sessionId = `custom-smoke-agent-v${revision}`;
    const control = frame => socket.send(JSON.stringify(frame));
    const input = frame => socket.send(Buffer.from('\x01' + JSON.stringify({ sessionId, ...frame }) + '\n'));
    control({ type: 'PREPARE_START', podUid: 'fixture-pod', launch, writerKey: sessionId });
    const decoder = new TextDecoder();
    const events = [];
    let finished, remainder = '';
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
      if (packet[0] === 3) continue;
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
    assert.equal(finished?.exitCode, 0, `Custom OMP v${revision} bridge exit`);
    return events;
  }

  const requests = [];
  const fixtureReply = 'custom bridge reply';
  function hasMessage(request, role, text) {
    return request.messages?.some(message => message.role === role &&
      (typeof message.content === 'string' ? message.content.includes(text)
        : message.content?.some(part => part.type === 'text' && part.text.includes(text))));
  }
  async function checkRequest(revision, instructions, prompt, persistence, priorPrompt) {
    const start = requests.length;
    const events = await session(revision, persistence, prompt);
    assert.ok(events.some(event => event.type === 'session.turn' && event.state === 'completed'),
      `Custom OMP v${revision} turn did not complete`);
    const request = requests.slice(start).find(request => hasMessage(request, 'user', prompt));
    assert.ok(request, `Custom OMP v${revision} chat request not received`);
    const systemMessages = request.messages.filter(message => message.role === 'system' || message.role === 'developer');
    assert.ok(systemMessages.length === 1 && systemMessages[0].content === instructions,
      `Custom OMP v${revision} request did not contain the exact revision instructions as its system prompt`);
    assert.equal(request.model, 'smoke');
    if (priorPrompt) {
      assert.ok(hasMessage(request, 'user', priorPrompt), 'Cold-restored request omitted the original user message');
      assert.ok(hasMessage(request, 'assistant', fixtureReply), 'Cold-restored request omitted the original assistant message');
    }
    return events;
  }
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
    chunk({ role: 'assistant', content: fixtureReply });
    chunk({}, 'stop');
    res.end('data: [DONE]\n\n');
  });
  model.listen(18765, '127.0.0.1');
  await once(model, 'listening');
  try {
    const prompt = 'Persist this exact prompt.';
    const first = await checkRequest(1, 'First revision.', prompt);
    const saved = first.find(event => event.type === 'session.opened')?.persistence;
    assert.equal(saved?.data.revision, 1);
    const second = await checkRequest(2, 'Second revision.', 'Start the next revision.');
    assert.equal(second.find(event => event.type === 'session.opened')?.persistence.data.revision, 2);
    const restored = await checkRequest(1, 'First revision.', 'Continue the original conversation.', saved, prompt);
    assert.deepEqual(restored.find(event => event.type === 'session.opened')?.persistence, saved);
    assert.ok(restored.some(event => event.type === 'timeline.item' && event.item.text === prompt),
      'Cold-restored timeline omitted the original user message');
    const absent = await session(3);
    assert.match(absent.find(event => event.type === 'request.failed')?.error.message ?? '', /bridge-smoke@3.*unavailable/);
    console.log('Custom OMP sent exact v1, v2 and cold-restored v1 system prompts and retained native history');
  } finally {
    model.closeAllConnections();
    model.close();
  }
}
