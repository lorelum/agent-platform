import { LspTool } from '@oh-my-pi/pi-coding-agent/lsp';
import { configCache } from '@oh-my-pi/pi-coding-agent/lsp/config';
import { lspSchema } from '@oh-my-pi/pi-coding-agent/lsp/types';

const modules = '/opt/agents/omp/runner/lsp-server/node_modules';
const readOnlySchema = lspSchema.pick('file', 'line', 'symbol', 'query', 'timeout').merge({
  action: "'definition' | 'type_definition' | 'implementation' | 'references' | 'hover' | 'symbols' | 'diagnostics' | 'status' | 'capabilities'",
});

type Session = ConstructorParameters<typeof LspTool>[0];

export function createReadonlyLsp(session: Session) {
  const tool = new LspTool({ ...session, lspReadOnly: true });
  return {
    name: tool.name,
    label: tool.label,
    description: 'Query the bundled TypeScript and JavaScript language server. Use a workspace file and, for position-based actions, a 1-indexed line and symbol. Diagnostics require a file or a glob such as **/*.ts.',
    parameters: readOnlySchema,
    execute(id: string, params: typeof readOnlySchema.infer, signal?: AbortSignal) {
      if (params.action === 'diagnostics' && params.file === '*') {
        throw new Error('Use a file or a glob for read-only LSP diagnostics');
      }
      // The SDK normally loads workspace and user lsp.* files and discovers executables locally.
      // Supply the complete server map for every source policy before it can do either.
      const config = {
        servers: {
          'typescript-language-server': {
            command: '/usr/local/bin/node',
            args: [`${modules}/typescript-language-server/lib/cli.mjs`, '--stdio'],
            fileTypes: ['.ts', '.tsx', '.mts', '.cts', '.js', '.jsx', '.mjs', '.cjs'],
            rootMarkers: [],
            initOptions: {
              disableAutomaticTypingAcquisition: true,
              tsserver: { path: `${modules}/typescript/lib/tsserver.js` },
            },
          },
        },
      };
      configCache.set(session.cwd, new Map(['00', '01', '10', '11'].map(key => [key, config])));
      return tool.execute(id, params, signal);
    },
  };
}
