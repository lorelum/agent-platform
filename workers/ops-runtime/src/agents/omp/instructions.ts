import { stat } from 'node:fs/promises';

export const ompInstructions = {
 root: '/var/lib/omp-state/instructions', nativePath: '/root/.omp/agent/AGENTS.md', mount: '/var/lib/omp-state',
 async inspect(): Promise<string> {
  if (process.env.PI_CODING_AGENT_DIR || process.env.OMP_PROFILE || process.env.PI_PROFILE) throw new Error('non-default-omp-user-scope');
  await stat('/opt/agents/omp/bin/omp');
  return 'Native adoption unconfirmed: native/context-file may be disabled per project or session; empty content can expose other user sources; project context remains native';
 },
};
