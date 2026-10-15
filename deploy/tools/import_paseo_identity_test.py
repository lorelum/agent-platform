import base64
import importlib.util
import json
import pathlib
import secrets
import os
import subprocess
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('importer', pathlib.Path(__file__).with_name('import-paseo-identity.py'))
importer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(importer)


class ImportIdentityTest(unittest.TestCase):
    def test_stage_and_conflicts_without_workload_mutation(self):
        # The native probe owns cryptographic validation; mock only kubectl transport.
        identity = secrets.token_bytes(64)
        labels = {'app.kubernetes.io/managed-by':'agent-platform',
                  'agentplatform.io/container-id':'ctr-test', 'worker':'worker-old',
                  'agentplatform.io/framework':'codex'}
        dep = {'metadata': {'labels': labels}, 'spec': {'template': {'spec': {'containers':[{'name':'codex'}]}}}}
        pods = {'items':[{'metadata':{'name':'worker-pod','labels':labels},'status':{'phase':'Running'}}]}
        for existing in ['absent', 'same', 'different', 'foreign']:
            calls = []
            created = []
            def run(namespace, *args, data=None):
                calls.append(args[0])
                if args[:2] == ('get','deployment'): return json.dumps(dep).encode()
                if args[:2] == ('get','pods'): return json.dumps(pods).encode()
                if args[0] == 'exec': return identity
                if args[:2] == ('get','secret'):
                    if existing == 'absent': return b''
                    owner = dict(labels)
                    if existing == 'foreign': owner['worker'] = 'another-worker'
                    value = identity if existing != 'different' else secrets.token_bytes(64)
                    return json.dumps({'metadata':{'labels':owner},'immutable':True,
                                       'data':{'daemon-keypair.json':base64.b64encode(value).decode()}}).encode()
                if args[0] == 'create': created.append(json.loads(data)); return b'secret/ctr-test-paseo-identity'
                raise AssertionError('unexpected command')
            with self.subTest(existing=existing), patch.object(importer, 'kubectl', side_effect=run):
                if existing in ['different','foreign']:
                    with self.assertRaises(RuntimeError): importer.stage('agents','worker-old','ctr-test')
                else:
                    self.assertEqual(importer.stage('agents','worker-old','ctr-test'),'ctr-test-paseo-identity')
                self.assertFalse(set(calls) - {'get','exec','create'})
                self.assertEqual(len(created), 1 if existing == 'absent' else 0)
                if created:
                    self.assertIs(created[0]['immutable'], True)
                    self.assertTrue(base64.b64decode(created[0]['data']['daemon-keypair.json']) == identity)


    @unittest.skipUnless(os.environ.get('PASEO_IDENTITY_TEST_IMAGE'), 'requires final Linux worker image')
    def test_native_reader_with_real_image(self):
        setup = "import {loadOrCreateDaemonKeyPair} from '/opt/worker-deps/node_modules/@getpaseo/server/dist/server/server/daemon-keypair.js';"
        for case in ['valid', 'missing', 'mismatched', 'noncanonical']:
            script = setup
            if case != 'missing':
                script += "await loadOrCreateDaemonKeyPair('/root/.paseo');"
            if case == 'mismatched':
                script += "const f=await import('node:fs');const file='/root/.paseo/daemon-keypair.json';const id=JSON.parse(f.readFileSync(file));id.publicKeyB64=Buffer.alloc(32).toString('base64');f.writeFileSync(file,JSON.stringify(id));"
            if case == 'noncanonical':
                script += "const f=await import('node:fs');const file='/root/.paseo/daemon-keypair.json';const id=JSON.parse(f.readFileSync(file));id.secretKeyB64+='?';f.writeFileSync(file,JSON.stringify(id));"
            script += importer.NATIVE_READ
            with self.subTest(case=case):
                result = subprocess.run(['docker','run','--rm','--network=none','--entrypoint','node',
                                         os.environ['PASEO_IDENTITY_TEST_IMAGE'],'--input-type=module','-e',script],
                                        capture_output=True, timeout=30)
                self.assertEqual(result.returncode, 0 if case == 'valid' else 1)
                if case == 'valid':
                    self.assertTrue(json.loads(result.stdout)['v'] == 2)
                else:
                    self.assertTrue(result.stdout == b'')
                    self.assertTrue(b'Native Paseo identity is unavailable or invalid' in result.stderr)


if __name__ == '__main__':
    unittest.main()
