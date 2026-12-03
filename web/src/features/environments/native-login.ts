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
