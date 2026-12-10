import assert from 'node:assert/strict';
import { readFile, readlink, writeFile } from 'node:fs/promises';
import { nativeTools } from '/opt/agents/omp/runner/native-tools.ts';

const tools = Object.fromEntries(nativeTools(['read', 'write', 'edit', 'bash']).map(tool => [tool.name, tool.execute]));
const call = (name, params) => tools[name](`fixture-${name}`, params);
assert.equal(process.env.NATIVE_FIXTURE_SECRET, 'outside-canary');
await writeFile('native-probe.txt', 'workspace-canary\n');
const initial = await call('read', { path: 'native-probe.txt' });
assert.match(JSON.stringify(initial), /workspace-canary/);
const snapshot = initial.content[0].text.match(/\[native-probe\.txt#([0-9A-F]{4})\]/)?.[1];
assert.ok(snapshot);
await call('edit', {
  input: `*** Begin Patch\n[native-probe.txt#${snapshot}]\nPUT 1.=1:\n+native-edit\n*** End Patch`,
});
assert.equal(await readFile('native-probe.txt', 'utf8'), 'native-edit\n');
const parentNetwork = await readlink('/proc/self/ns/net');
assert.match(parentNetwork, /^net:\[\d+\]$/);
assert.match(JSON.stringify(await call('bash', {
  command: `test -z "\${NATIVE_FIXTURE_SECRET:-}" && test "$(readlink /proc/self/ns/net)" != '${parentNetwork}' && cat native-probe.txt`,
})), /native-edit/);
for (const path of ['/etc/omp-config/models.yml', '/run/agent/history/native-canary', '/run/agent/home/native-canary', '/run/agent/result/native-canary']) {
  assert.doesNotMatch(JSON.stringify(await call('read', { path }).catch(error => error.message)), /outside-canary/);
  assert.match(JSON.stringify(await call('bash', { command: `test ! -e ${path} && printf invisible` })), /invisible/);
}
await call('write', { path: 'native-written.txt', content: 'native-write\n' });
assert.equal(await readFile('native-written.txt', 'utf8'), 'native-write\n');
console.log('Native read, bash, write, and edit used the isolated workspace');
