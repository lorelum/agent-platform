import { readFileSync } from 'node:fs';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { validatePaseoIdentity } from './identity.js';

try {
  const home = process.env.PASEO_HOME ?? join(homedir(), '.paseo');
  validatePaseoIdentity(readFileSync(join(home, 'daemon-keypair.json')));
} catch {
  process.stderr.write('Paseo identity input is missing or invalid\n');
  process.exitCode = 1;
}
