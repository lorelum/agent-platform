import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import pino from 'pino';
import type { CentralOptions } from '@getpaseo/server/remote-workers';
import paseo from '../package.json' with { type: 'json' };
import { createAuthority } from './authority.ts';

const tlsDir = process.env.PASEO_CENTRAL_TLS_DIR ?? '/etc/paseo-central';
const read = (name: string) => readFileSync(join(tlsDir, name));
const pair = { cert: read('tls.crt'), key: read('tls.key') };
const options: CentralOptions = {
  authority: createAuthority(new URL(process.env.PASEO_CONTROL_PLANE_URL ?? ''), { ...pair, ca: read('control-ca.crt') }),
  workerTls: { ...pair, ca: read('worker-ca.crt') },
  // Match the desktop and hosted Web origins accepted by standalone workers.
  allowedOrigins: new Set(['paseo://app', 'https://app.paseo.sh']),
  previewBaseUrl: process.env.PASEO_CENTRAL_PREVIEW_BASE_URL,
  listen: { host: process.env.PASEO_CENTRAL_HOST ?? '0.0.0.0', port: Number(process.env.PASEO_CENTRAL_PORT ?? 6767) },
  logger: pino({}, process.stderr),
  version: paseo.version,
};
export default options;
