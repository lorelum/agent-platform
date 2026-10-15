import { createPrivateKey, createPublicKey, timingSafeEqual } from 'node:crypto';

/** Validate actual mounted input before native Paseo can attempt regeneration. */
export function validatePaseoIdentity(contents: Buffer): void {
  try {
    const value: unknown = JSON.parse(contents.toString('utf8'));
    if (typeof value !== 'object' || value === null || !('v' in value) || value.v !== 2 ||
        !('publicKeyB64' in value) || typeof value.publicKeyB64 !== 'string' ||
        !('secretKeyB64' in value) || typeof value.secretKeyB64 !== 'string') throw new Error();
    const publicKey = Buffer.from(value.publicKeyB64, 'base64');
    const secretKey = Buffer.from(value.secretKeyB64, 'base64');
    if (publicKey.length !== 32 || secretKey.length !== 32 ||
        publicKey.toString('base64') !== value.publicKeyB64.replace(/[\r\n]/g, '') ||
        secretKey.toString('base64') !== value.secretKeyB64.replace(/[\r\n]/g, '')) throw new Error();
    // PKCS#8 X25519 wraps the raw NaCl box secret (RFC 8410).
    const privateKey = createPrivateKey({
      key: Buffer.concat([Buffer.from('302e020100300506032b656e04220420', 'hex'), secretKey]),
      format: 'der', type: 'pkcs8',
    });
    const derived = createPublicKey(privateKey).export({ format: 'der', type: 'spki' }).subarray(-32);
    if (!timingSafeEqual(publicKey, derived)) throw new Error();
  } catch {
    // Parser/crypto errors may contain input fragments; never propagate them.
    throw new Error('Paseo identity input is missing or invalid');
  }
}
