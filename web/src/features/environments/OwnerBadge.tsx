import { useMemo, type CSSProperties } from 'react';
import { useQuery } from '@tanstack/react-query';
import { authedFetch, readJson, type Schemas } from '../../api/client';
import { getSession } from '../../shared/auth';

const OWNER_TONES = [
  'var(--tone-1)',
  'var(--tone-2)',
  'var(--tone-3)',
  'var(--tone-4)',
  'var(--tone-5)',
  'var(--tone-6)',
] as const;

// The ordinary-user directory excludes the current administrator; include the session.
export function useOwnerNames(management: boolean) {
  const session = useQuery({ queryKey: ['session'], queryFn: getSession, staleTime: Infinity });
  const users = useQuery({
    queryKey: ['users'],
    queryFn: async () => readJson<Schemas['AccountList']>(await authedFetch('/v1/users')),
    enabled: management && session.data?.admin === true,
    retry: false,
  });
  return useMemo(() => {
    const names = new Map<string, string>();
    if (session.data?.admin) {
      for (const user of users.data?.items ?? []) names.set(user.id, user.username);
    }
    if (session.data) names.set(session.data.id, session.data.username);
    return names;
  }, [session.data, users.data]);
}

export function OwnerBadge({ ownerId, names }: { ownerId?: string | null; names: ReadonlyMap<string, string> }) {
  let hash = 0;
  for (const character of ownerId ?? '') hash = (Math.imul(hash, 31) + character.charCodeAt(0)) | 0;
  hash = Math.imul(hash ^ (hash >>> 16), 0x45d9f3b);
  hash ^= hash >>> 16;
  const username = ownerId ? names.get(ownerId) : undefined;
  const tone = username ? OWNER_TONES[(hash >>> 0) % OWNER_TONES.length] : 'var(--ink-muted)';
  return (
    <span
      className="env-owner-badge"
      style={{ '--owner-tone': tone } as CSSProperties}
      title={ownerId ? `账号 ID：${ownerId}` : '尚未关联所有者账号'}
    >
      {username ?? (ownerId ? '姓名未确认' : '待迁移')}
    </span>
  );
}
