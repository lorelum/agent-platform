/**
 * Derive a valid kebab-case resource ID (matching ^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$)
 * from a display name, falling back to a short prefixed random suffix when the name
 * contains no ASCII letters/digits (e.g. pure Chinese names).
 */
export function slugifyId(name: string, prefix: string): string {
  const base = name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 44)
    .replace(/-+$/g, '');
  if (base.length >= 2) return base;
  const suffix = Math.random().toString(36).slice(2, 8);
  const cleanPrefix = prefix.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'cfg';
  return `${cleanPrefix}-${base ? `${base}-` : ''}${suffix}`.slice(0, 48).replace(/-+$/g, '');
}
