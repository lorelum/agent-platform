import type { GatewayProtocol } from '../api/client';

export const PROTOCOLS: GatewayProtocol[] = ['responses', 'chat', 'messages'];

export const PROTOCOL_LABEL: Record<GatewayProtocol, string> = {
  responses: 'Responses',
  chat: 'Chat Completions',
  messages: 'Messages',
};
