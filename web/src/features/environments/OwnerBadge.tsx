import type { CSSProperties } from 'react';

const OWNER_TONES = [
  'var(--tone-1)',
  'var(--tone-2)',
  'var(--tone-3)',
  'var(--tone-4)',
  'var(--tone-5)',
  'var(--tone-6)',
] as const;

export function OwnerBadge({ ownerUserId, username }: { ownerUserId?: string | null; username?: string | null }) {
  let hash = 0;
  for (const character of ownerUserId ?? '') hash = (Math.imul(hash, 31) + character.charCodeAt(0)) | 0;
  hash = Math.imul(hash ^ (hash >>> 16), 0x45d9f3b);
  hash ^= hash >>> 16;
  const displayName = username?.trim() || undefined;
  const tone = displayName ? OWNER_TONES[(hash >>> 0) % OWNER_TONES.length] : 'var(--ink-muted)';
  return (
    <span
      className="env-owner-badge"
      style={{ '--owner-tone': tone } as CSSProperties}
      title={ownerUserId ? `账号 ID：${ownerUserId}` : '尚未关联所有者账号'}
    >
      {displayName ?? (ownerUserId ? '姓名未确认' : '待迁移')}
    </span>
  );
}
