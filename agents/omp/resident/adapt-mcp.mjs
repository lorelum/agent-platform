import { readFileSync, writeFileSync } from 'node:fs';

// The pinned SDK honors canonical literal policies, but its native provider
// drops them and expands all input first. Adapt only platform-owned entries.
const root = process.argv[2];
const file = `${root}/node_modules/@oh-my-pi/pi-coding-agent/src/discovery/builtin.ts`;
let source = readFileSync(file, 'utf8');
function replaceOnce(pattern, replacement) {
  const matches = source.match(new RegExp(pattern, 'g'));
  if (matches?.length !== 1) throw new Error('Pinned OMP native MCP adapter shape changed');
  source = source.replace(new RegExp(pattern), replacement);
}
replaceOnce('expandEnvVarsDeep\\(data\\.mcpServers\\)', `Object.fromEntries(Object.entries(data.mcpServers).map(([name, config]) => [name, /^(?:mcp|public)-[0-9a-f]{24}$/.test(name) && config.platformLiteral === true ? config : expandEnvVarsDeep(config)]))`);
replaceOnce('env: serverConfig\\.env as Record<string, string> \\| undefined,', `env: serverConfig.env as Record<string, string> | undefined,
                envPolicy: /^(?:mcp|public)-[0-9a-f]{24}$/.test(serverName) && serverConfig.platformLiteral === true ? "literal" : undefined,
                headerPolicy: /^(?:mcp|public)-[0-9a-f]{24}$/.test(serverName) && serverConfig.platformLiteral === true ? "origin-locked" : undefined,`);
writeFileSync(file, source);
writeFileSync(`${root}/platform-mcp-literal`, '19.1.1\n');
