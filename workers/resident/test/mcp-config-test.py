import importlib.machinery
import importlib.util
import json
from pathlib import Path
import tempfile
import tomllib
import unittest

loader = importlib.machinery.SourceFileLoader('mcp_config', '/usr/local/bin/mcp-config')
spec = importlib.util.spec_from_loader(loader.name, loader)
mcp = importlib.util.module_from_spec(spec)
loader.exec_module(mcp)


class NativeMCPFiles(unittest.TestCase):
    def test_exact_inputs_never_persist_and_removal_preserves_unrelated_servers(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            mcp.HOME = root / 'home'
            mcp.ROOT = root / 'memory'
            codex = mcp.HOME / '.codex'
            omp = mcp.HOME / '.omp/agent'
            codex.mkdir(parents=True)
            omp.mkdir(parents=True)
            (codex / 'config.toml').write_text('model = "unchanged"\n[mcp_servers.other]\ncommand = "other"\n')
            (omp / 'mcp.json').write_text(json.dumps({'otherSetting': True, 'mcpServers': {'other': {'command': 'other'}}}))
            name = 'mcp-' + '1' * 24
            source = {'id': name, 'enabled': True, 'transport': 'stdio', 'command': 'npx', 'args': ['package', 'two words', ''], 'cwd': '/workspace', 'env': {'LITERAL': '!not-a-command', 'EMPTY': '', 'REFERENCE': '${NOT_EXPANDED}'}}
            accepted = {'agents': {'codex': [source], 'omp': [source]}, 'owned': {'codex': [name], 'omp': [name]}}
            for agent in ['codex', 'omp']:
                mcp.apply_agent(accepted, agent)
            codex_live = tomllib.loads((codex / 'config.toml').read_text())
            omp_live = json.loads((omp / 'mcp.json').read_text())
            self.assertEqual(codex_live['mcp_servers'][name]['env'], source['env'])
            self.assertEqual(codex_live['mcp_servers'][name]['args'], source['args'])
            self.assertEqual(omp_live['mcpServers'][name]['env'], source['env'])
            self.assertTrue(omp_live['mcpServers'][name]['platformLiteral'])
            self.assertNotIn(name, tomllib.loads((codex / '.platform-mcp-base.toml').read_text())['mcp_servers'])
            self.assertNotIn(name, json.loads((omp / '.platform-mcp-base.json').read_text())['mcpServers'])
            accepted['agents']['codex'] = []
            mcp.apply_agent(accepted, 'codex')
            remaining = tomllib.loads((codex / 'config.toml').read_text())
            self.assertEqual(remaining['model'], 'unchanged')
            self.assertEqual(remaining['mcp_servers'], {'other': {'command': 'other'}})
            self.assertEqual(json.loads((omp / 'mcp.json').read_text()), omp_live)
            # A replacement Pod loses only volatile output, not accepted input.
            (mcp.ROOT / 'codex.toml').unlink()
            accepted['agents']['codex'] = [source]
            mcp.apply_agent(accepted, 'codex')
            self.assertEqual(tomllib.loads((codex / 'config.toml').read_text())['mcp_servers'][name]['env'], source['env'])
            (mcp.ROOT / 'omp.json').unlink()
            mcp.apply_agent(accepted, 'omp')
            self.assertEqual(json.loads((omp / 'mcp.json').read_text()), omp_live)


if __name__ == '__main__':
    unittest.main()
