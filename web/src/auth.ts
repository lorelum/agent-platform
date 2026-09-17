// 管理员 token 持有（#137）。
// 边界：localStorage 仅作为本期 port-forward 运维联调的凭证持有方案；
// 公网部署前必须另行处理凭证存储、XSS 防护与登出策略（issue #137 非目标，
// 挂靠 ADR 0008 的公网暴露后续）。
const TOKEN_KEY = 'ap-console-token';

export function getStoredToken(): string | null {
  const token = window.localStorage.getItem(TOKEN_KEY)?.trim() ?? '';
  return token === '' ? null : token;
}

export function storeToken(token: string): void {
  window.localStorage.setItem(TOKEN_KEY, token);
}

export function clearToken(): void {
  window.localStorage.removeItem(TOKEN_KEY);
}
