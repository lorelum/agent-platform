import { useQuery } from '@tanstack/react-query';
import type { GatewayProtocol, Schemas } from '@/api/client';
import { ApiError } from '@/api/client';
import { queryKeys } from '@/api/queryKeys';
import { getGatewayOverview } from './api';

export type GatewayConfigView = Schemas['GatewayConfigView'];
export type GatewayGroup = Schemas['GatewayUpstreamGroup'];
export type GatewayProtocolOverview = Schemas['GatewayProtocolOverview'];

export { PROTOCOLS, PROTOCOL_LABEL } from '@/lib/protocols';

export const gatewayKeys = {
  overview: queryKeys.gateway.overview(),
  groups: queryKeys.gateway.upstreams(),
  config: (protocol: GatewayProtocol) => queryKeys.gateway.config(protocol),
  upstreams: (protocol: GatewayProtocol) => queryKeys.gateway.upstreams(protocol),
};

/** 一次获取全部协议槽与共享预置上游组。 */
export function useGatewayOverview() {
  return useQuery({
    queryKey: gatewayKeys.overview,
    queryFn: getGatewayOverview,
  });
}

/** 客户端预校验，对齐服务端 origin-only 规则（ADR 0003）。 */
export function validateOrigin(value: string): string | null {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return '请输入合法的 http(s) 地址。';
  }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return '仅支持 http(s) 地址。';
  if (url.username !== '' || url.password !== '') return '地址不能包含用户名或密码。';
  if ((url.pathname !== '' && url.pathname !== '/') || url.search !== '' || url.hash !== '') {
    return '只填写 origin，不带路径、查询或片段。';
  }
  return null;
}

/** 规范化 origin；不可解析或非 origin-only 时原样返回，用于与服务端“先规范化再比较”对齐。 */
export function normalizeOrigin(value: string): string {
  const trimmed = value.trim();
  let url: URL;
  try {
    url = new URL(trimmed);
  } catch {
    return trimmed;
  }
  if (
    (url.pathname !== '' && url.pathname !== '/') ||
    url.search !== '' ||
    url.hash !== '' ||
    url.username !== '' ||
    url.password !== ''
  ) {
    return trimmed;
  }
  return url.origin;
}

/** 写结果未知（可能已生效）时不得自动重试。 */
export function isUnknownWrite(error: unknown): boolean {
  if (!(error instanceof ApiError)) return false;
  return (
    error.code === 'GATEWAY_CONFIG_WRITE_UNKNOWN' ||
    error.code === 'config_write_unknown' ||
    (error.status === 504 && error.message.includes('结果未知'))
  );
}
