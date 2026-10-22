/** Paseo process operation: reload projected config by restarting the supervised daemon.
 * Local to this Pod; never asks the resource for a restart and never inspects Paseo state.
 */
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';

const execFileAsync = promisify(execFile);

/** Restart paseo-daemon through the Pod's supervisor; bounded by a 30s command timeout. */
export async function restartPaseo(): Promise<void> {
  await execFileAsync('supervisorctl', ['-c', '/etc/supervisor/supervisord.conf', 'restart', 'paseo-daemon'], { timeout: 30_000 });
}
