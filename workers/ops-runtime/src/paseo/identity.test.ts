import test from 'node:test';
import assert from 'node:assert/strict';
import { generateKeyPairSync } from 'node:crypto';
import { mkdtempSync, writeFileSync, readdirSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';
import { validatePaseoIdentity } from './identity.js';

function identity() {
  const pair = generateKeyPairSync('x25519');
  return { v: 2,
    publicKeyB64: pair.publicKey.export({ format: 'der', type: 'spki' }).subarray(-32).toString('base64'),
    secretKeyB64: pair.privateKey.export({ format: 'der', type: 'pkcs8' }).subarray(-32).toString('base64'),
  };
}

test('mounted identity accepts native X25519 and rejects invalid inputs without exposure', () => {
  const good = identity();
  validatePaseoIdentity(Buffer.from(JSON.stringify(good)));
  for (const value of [null, {}, { ...good, v: 1 },
    { ...good, publicKeyB64: identity().publicKeyB64 },
    { ...good, secretKeyB64: good.secretKeyB64 + '?' },
    { ...good, secretKeyB64: '' }]) {
    assert.throws(() => validatePaseoIdentity(Buffer.from(JSON.stringify(value))),
      { message: 'Paseo identity input is missing or invalid' });
  }
  assert.throws(() => validatePaseoIdentity(Buffer.from('{')),
    { message: 'Paseo identity input is missing or invalid' });
});

test('startup check fails closed, writes no state and redacts malformed credential input', () => {
  const home = mkdtempSync(join(tmpdir(), 'paseo-identity-'));
  try {
    for (const kind of ['missing', 'invalid', 'valid']) {
      if (kind !== 'missing') writeFileSync(join(home, 'daemon-keypair.json'),
        JSON.stringify(kind === 'valid' ? identity() : { secretKeyB64: identity().secretKeyB64 }), { mode: 0o600 });
      const result = spawnSync(process.execPath, ['dist/paseo/check-identity.js'], {
        env: { ...process.env, PASEO_HOME: home }, encoding: 'utf8', timeout: 5000,
      });
      assert.equal(result.status, kind === 'valid' ? 0 : 1);
      assert.equal(result.stdout, '');
      assert.equal(result.stderr, kind === 'valid' ? '' : 'Paseo identity input is missing or invalid\n');
    }
    assert.deepEqual(readdirSync(home), ['daemon-keypair.json']);
  } finally {
    rmSync(home, { recursive: true, force: true });
  }
});


test('identity Base64 policy rejects nonzero padding bits for both keys and permits CRLF', () => {
  const good = identity();
  const alphabet = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';
  for (const field of ['publicKeyB64', 'secretKeyB64'] as const) {
    const original = good[field];
    const index = alphabet.indexOf(original[42]);
    const changed = original.slice(0, 42) + alphabet[index | 1] + '=';
    assert.deepEqual(Buffer.from(changed, 'base64'), Buffer.from(original, 'base64'));
    for (const invalid of [changed, original.slice(0, 43), original.slice(0, 8) + ' ' + original.slice(8)]) {
      assert.throws(() => validatePaseoIdentity(Buffer.from(JSON.stringify({ ...good, [field]: invalid }))),
        { message: 'Paseo identity input is missing or invalid' });
    }
    validatePaseoIdentity(Buffer.from(JSON.stringify({ ...good,
      [field]: original.slice(0, 8) + '\r\n' + original.slice(8) })));
  }
});
