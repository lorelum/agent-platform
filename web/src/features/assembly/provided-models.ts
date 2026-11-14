import type { GatewayProtocol, Schemas } from '../../api/client';
import { authedFetch, readJson } from '../../api/client';

export function providedBindings(protocol: GatewayProtocol = 'responses'): Promise<Schemas['ProvidedBindings']> {
  return authedFetch(`/v1/model-bindings?protocol=${protocol}`).then(readJson<Schemas['ProvidedBindings']>);
}
export function providedModels(alias?: string, protocol: GatewayProtocol = 'responses'): Promise<Schemas['UpstreamModelList']> {
  const params = new URLSearchParams({ protocol });
  if (alias) params.set('alias', alias);
  return authedFetch(`/v1/provided-models?${params}`).then(readJson<Schemas['UpstreamModelList']>);
}
