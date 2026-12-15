export function formatNativeLogin(url?: string) {
  if (!url) return null;
  let endpoint: URL;
  try {
    endpoint = new URL(url);
  } catch {
    return null;
  }

  const { protocol, hostname, port } = endpoint;
  if (protocol !== 'https:' && protocol !== 'http:') return null;

  const ssl = protocol === 'https:';
  return { authority: `${hostname}:${port || (ssl ? '443' : '80')}`, ssl };
}

/**
 * Format a one-click Paseo Desktop connection URL:
 * `tcp://host:port?ssl=true&password=...`
 */
export function formatPaseoConnectionUrl(url?: string, password?: string): string | null {
  const login = formatNativeLogin(url);
  if (!login || !password) return null;
  return `tcp://${login.authority}?ssl=${login.ssl ? 'true' : 'false'}&password=${encodeURIComponent(password)}`;
}
