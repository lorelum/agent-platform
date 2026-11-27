import { inspectPaseoLink } from './link.js';

try {
  const status = await inspectPaseoLink();
  if (!status.ready || status.serverId !== process.env.PASEO_EXPECTED_SERVER_ID) process.exitCode = 1;
} catch {
  process.exitCode = 1;
}
