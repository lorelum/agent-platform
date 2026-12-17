import { createHash } from 'node:crypto';
import { closeSync, constants, fsyncSync, lstatSync, mkdtempSync, openSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { type } from '@oh-my-pi/omptype';
import type { AgentToolResult } from '@oh-my-pi/pi-agent-core';
import type { CustomTool } from '@oh-my-pi/pi-coding-agent/extensibility/custom-tools/types';

const root = '/run/agent/result';
const parameters = type({ name: 'string', markdown: 'string', '+': 'reject' });
const hash = (bytes: string | Uint8Array) => createHash('sha256').update(bytes).digest('hex');
const result = (details: object, isError = false): AgentToolResult<object> => ({
  content: [{ type: 'text' as const, text: JSON.stringify(details) }], details, isError,
});

type Decision = { decision: string; reason: string };
type Manifest = { artifactId: string; callId: string; name: string; size: number; sha256: string };

export interface ResultTool {
  tool: CustomTool<typeof parameters>;
  decide(callId: string, decision: Decision): void;
}

function file(path: string, bytes: string | Uint8Array) {
  const fd = openSync(path, 'wx', 0o600);
  try {
    writeFileSync(fd, bytes);
    fsyncSync(fd);
  } finally {
    closeSync(fd);
  }
}

function syncDir(path: string) {
  const fd = openSync(path, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
  try {
    fsyncSync(fd);
  } finally {
    closeSync(fd);
  }
}

function publish(manifest: Manifest, bytes: Uint8Array) {
  const destination = join(root, manifest.artifactId);
  if (lstatSync(destination, { throwIfNoEntry: false })) throw new Error('result identity already published');
  const temporary = mkdtempSync(join(root, '.pending-'));
  try {
    file(join(temporary, 'result.md'), bytes);
    file(join(temporary, 'complete.json'), JSON.stringify(manifest));
    syncDir(temporary);
    renameSync(temporary, destination);
    syncDir(root);
  } finally {
    rmSync(temporary, { recursive: true, force: true });
  }
}

export function resultTool(conversationId: string, runId: string, send: (frame: object) => Promise<void>): ResultTool {
  const pending = new Map<string, (decision: Decision) => void>();
  const calls = new Map<string, { manifest: Manifest; outcome: Promise<AgentToolResult<object>> }>();
  const tool: CustomTool<typeof parameters> = {
    name: 'save_result', label: 'Save Markdown result', loadMode: 'essential', strict: true,
    description: 'Save a Markdown result file as an attachment to this run. Pass one plain filename ending in .md and the exact Markdown content to deliver.',
    parameters,
    async execute(callId, { name, markdown }, _update, _context, signal) {
      const size = Buffer.byteLength(markdown);
      if (!/^[!-~]{1,128}$/.test(callId) || name.trim() !== name || !name.endsWith('.md') ||
          !name.slice(0, -3).trim() || /[\\/:\p{Cc}\p{Cf}]/u.test(name) || Buffer.byteLength(name) > 255 || size > 1024 * 1024) {
        return result({ reason: 'invalid_result' }, true);
      }
      const manifest: Manifest = { artifactId: hash(`${conversationId}\n${runId}\n${callId}`), callId, name, size, sha256: hash(markdown) };
      const prior = calls.get(callId);
      if (prior) {
        if (prior.manifest.name !== name || prior.manifest.size !== size || prior.manifest.sha256 !== manifest.sha256) {
          return result({ reason: 'call_conflict' }, true);
        }
        return prior.outcome;
      }
      const outcome = (async () => {
        if (signal?.aborted) return result({ reason: 'cancelled' }, true);
        const waiting = Promise.withResolvers<Decision>();
        const abort = () => waiting.resolve({ decision: 'deny', reason: 'cancelled' });
        signal?.addEventListener('abort', abort, { once: true });
        pending.set(callId, waiting.resolve);
        try {
          await send({ type: 'result_request', artifact: manifest });
          const decision = await waiting.promise;
          if (decision.decision !== 'allow' || signal?.aborted) return result({ reason: signal?.aborted ? 'cancelled' : decision.reason }, true);
          try {
            publish(manifest, Buffer.from(markdown));
          } catch {
            return result({ reason: 'result_not_delivered' }, true);
          }
          await send({ type: 'result_committed', artifact: manifest });
          return result({ name, size, artifactId: manifest.artifactId, sha256: manifest.sha256 });
        } finally {
          pending.delete(callId);
          signal?.removeEventListener('abort', abort);
        }
      })();
      calls.set(callId, { manifest, outcome });
      return outcome;
    },
  };
  return { tool, decide: (callId: string, decision: Decision) => pending.get(callId)?.(decision) };
}
