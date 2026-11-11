import importlib.machinery
import importlib.util
import json
import multiprocessing
import os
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

    def test_manual_name_collision_is_never_adopted(self):
        for agent in ('codex', 'omp'):
            with self.subTest(agent=agent), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                mcp.HOME, mcp.ROOT = root / 'home', root / 'memory'
                path = mcp.HOME / ('.codex/config.toml' if agent == 'codex' else '.omp/agent/mcp.json')
                path.parent.mkdir(parents=True)
                name = 'mcp-' + '2' * 24
                original = ('[mcp_servers."' + name + '"]\ncommand = "manual"\n') if agent == 'codex' else json.dumps({'mcpServers': {name: {'command': 'manual'}}})
                path.write_text(original)
                snapshot = {'owned': {agent: [name]}, 'agents': {agent: [{'id': name, 'enabled': True, 'transport': 'stdio', 'command': 'replacement'}]}}
                with self.assertRaises(ValueError):
                    mcp.apply_agent(snapshot, agent)
                self.assertEqual(path.read_text(), original)
                self.assertFalse(mcp.ROOT.exists())

    def test_inspect_masks_values_reports_drift_and_never_writes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            mcp.HOME, mcp.ROOT = root / 'home', root / 'memory'
            mcp.INPUT, mcp.DESCRIPTOR = root / 'input', root / 'digest'
            mcp.INPUT.mkdir()
            codex, omp = mcp.HOME / '.codex', mcp.HOME / '.omp/agent'
            codex.mkdir(parents=True)
            omp.mkdir(parents=True)
            (codex / 'config.toml').write_text('model = "retained"\n')
            name = 'mcp-' + '3' * 24
            source = {'id': name, 'enabled': True, 'transport': 'http', 'url': 'https://user:credential@example.test/?token=secret', 'headers': {'Authorization': 'private-value'}}
            snapshot = {'owned': {'codex': [name], 'omp': [name]}, 'agents': {'codex': [source], 'omp': [source]}}
            content = json.dumps(snapshot).encode()
            digest = mcp.hashlib.sha256(content).hexdigest()
            (mcp.INPUT / (digest + '.json')).write_bytes(content)
            mcp.DESCRIPTOR.write_text(digest)
            for agent in ('codex', 'omp'):
                mcp.apply_agent(snapshot, agent)
            omp_path = omp / 'mcp.json'
            value = json.loads(omp_path.read_text())
            value['mcpServers'][name]['headers']['Authorization'] = 'changed-private'
            value['mcpServers']['manual'] = {'command': 'secret-command', 'args': ['secret-argument'], 'env': {'TOKEN': 'secret-env'}}
            omp_path.write_text(json.dumps(value))
            before = {p: p.read_bytes() for p in root.rglob('*') if p.is_file()}
            observed = mcp.inspect_agents(['codex', 'omp'])
            self.assertEqual(observed['codex']['entries'][0]['state'], 'current')
            by_name = {entry['name']: entry for entry in observed['omp']['entries']}
            self.assertEqual(by_name[name]['state'], 'different')
            self.assertEqual(by_name['manual']['source'], 'native')
            self.assertEqual(by_name[name]['config']['headers']['Authorization'], '********')
            serialized = json.dumps(observed)
            for sensitive in ('credential', 'private-value', 'changed-private', 'secret-command', 'secret-argument', 'secret-env'):
                self.assertNotIn(sensitive, serialized)
            self.assertEqual(before, {p: p.read_bytes() for p in root.rglob('*') if p.is_file()})
            value['mcpServers'].pop(name)
            omp_path.write_text(json.dumps(value))
            entries = {entry['name']: entry for entry in mcp.inspect_agents(['omp'])['omp']['entries']}
            self.assertEqual(entries[name]['state'], 'missing')
            self.assertEqual(entries[name]['source'], 'platform')
            projection = mcp.INPUT / (digest + '.json')
            projection.unlink()
            os.mkfifo(projection)
            context = multiprocessing.get_context('fork')
            reader, writer = context.Pipe(duplex=False)
            process = context.Process(target=lambda: writer.send(mcp.inspect_agents(['codex', 'omp'])))
            process.start()
            try:
                process.join(3)
                self.assertEqual(process.exitcode, 0, 'read-only inspection blocked on a non-regular projection')
                self.assertEqual(reader.recv(), {
                    agent: {'status': 'unknown', 'entries': [], 'connection': 'unknown'}
                    for agent in ('codex', 'omp')
                })
            finally:
                if process.is_alive():
                    process.kill()
                    process.join()
                process.close()
                reader.close()
                writer.close()


if __name__ == '__main__':
    unittest.main()
