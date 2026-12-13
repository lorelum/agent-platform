import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('resident_smoke', Path(__file__).with_name('image-smoke.py'))
smoke = importlib.util.module_from_spec(spec)
spec.loader.exec_module(smoke)


class PublishedCandidate(unittest.TestCase):
    def test_release_tags_must_resolve_to_the_composition_that_passed(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = {repo: repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)}

        def registry(*args, **kwargs):
            if args[:4] == ('docker', 'buildx', 'imagetools', 'inspect'):
                return SimpleNamespace(stdout=digests[args[4].rsplit(':', 1)[0]].split('@')[1])
            if args[:2] == ('docker', 'version'):
                return SimpleNamespace(stdout='linux/amd64\n')
            self.assertEqual(args[:2], ('docker', 'pull'))
            self.assertIn(args[2], digests.values())

        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, COMMIT_SHA='a' * 40), \
                patch.object(smoke, 'published_smoke_inputs', return_value='1' * 64) as inputs, \
                patch.object(smoke, 'run', side_effect=registry) as docker, patch.object(smoke, 'verify') as verify:
            proof = Path(tmp, 'proof.json')
            candidate = Path(tmp, 'candidate.json')
            main_args = ['smoke', *(repo + ':sha-aaaaaaa' for repo in repositories), '--record-proof', str(proof)]
            # A pushed the images, but its high-risk matrix failed.
            with patch.object(sys, 'argv', [*main_args, '--plugin-matrix']):
                verify.side_effect = RuntimeError('native recovery failed')
                with self.assertRaises(RuntimeError):
                    smoke.main()
                self.assertFalse(proof.exists())
            # B only changed docs; it reuses A's images, not a successful A proof.
            os.environ['COMMIT_SHA'] = 'b' * 40
            main_args = ['smoke', *(repo + ':sha-bbbbbbb' for repo in repositories), '--record-proof', str(proof)]
            with patch.object(sys, 'argv', main_args):
                with self.assertRaises(RuntimeError):
                    smoke.main()
                verify.assert_called_with(*digests.values(), False, None, False, False, True)
                self.assertFalse(proof.exists())
                docker.reset_mock()
                verify.side_effect = None
                smoke.main()
                verify.assert_called_with(*digests.values(), False, None, False, False, True)
                self.assertEqual(json.loads(proof.read_text())['scope'], 'matrix')
                self.assertEqual([c.args[2] for c in docker.call_args_list if c.args[:2] == ('docker', 'pull')],
                                 list(digests.values()))
            release_args = ['smoke', *(repo + ':baseline-v9' for repo in repositories),
                            '--candidate', str(candidate), '--matrix-on-proof-miss']
            with patch.object(sys, 'argv', [*release_args, '--reuse-proof', str(proof),
                                            '--proof-source-commit', 'b' * 40]):
                docker.reset_mock()
                verify.reset_mock()
                smoke.main()
                verify.assert_not_called()
                self.assertFalse(any(c.args[:2] == ('docker', 'pull') for c in docker.call_args_list))
                output = json.loads(candidate.read_text())
                self.assertEqual(output['agents']['omp'], {'repository': repositories[2], 'tag': 'baseline-v9'})
                self.assertEqual(output['workerSkillsVersion'], '1')
                self.assertEqual(output['ompCustomImageVolumeVersion'], '1')
                candidate.unlink()
                inputs.return_value = '2' * 64
                smoke.main()
                verify.assert_called_once_with(*digests.values(), False, None, False, False, True)
                self.assertTrue(candidate.exists())
                candidate.unlink()
                verify.reset_mock()
                docker.reset_mock()
                digests[repositories[2]] = repositories[2] + '@sha256:' + 'f' * 64
                with self.assertRaises(ValueError):
                    smoke.main()
                self.assertFalse(candidate.exists())
                verify.assert_not_called()
                self.assertFalse(any(c.args[:2] == ('docker', 'pull') for c in docker.call_args_list))
            with patch.object(sys, 'argv', release_args):
                smoke.main()
                verify.assert_called_once_with(*digests.values(), False, None, False, False, True)

    def test_main_reissues_exact_evidence_but_refreshes_changed_inputs_or_required_scope(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = [repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)]
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(smoke, 'resolve_published', side_effect=lambda ref: digests[repositories.index(ref.split(':')[0])]), \
                patch.object(smoke, 'published_smoke_inputs', return_value='1' * 64) as inputs, \
                patch.object(smoke, 'run') as docker, patch.object(smoke, 'verify') as verify:
            docker.return_value.stdout = 'linux/amd64\n'
            prior = Path(tmp, 'prior.json')
            current = Path(tmp, 'current.json')
            image_args = ['smoke', *(repo + ':sha-aaaaaaa' for repo in repositories)]
            with patch.dict(os.environ, COMMIT_SHA='a' * 40), \
                    patch.object(sys, 'argv', [*image_args, '--record-proof', str(prior)]):
                smoke.main()
            # The predecessor of the following cases has valid core-only evidence.
            prior.write_text(json.dumps(dict(json.loads(prior.read_text()), scope='core')))
            image_args = ['smoke', *(repo + ':sha-bbbbbbb' for repo in repositories)]
            args = [*image_args, '--record-proof', str(current), '--reuse-proof', str(prior),
                    '--proof-source-commit', 'a' * 40]
            with patch.dict(os.environ, COMMIT_SHA='b' * 40), patch.object(sys, 'argv', args):
                verify.reset_mock()
                smoke.main()
                verify.assert_not_called()
                self.assertEqual(json.loads(current.read_text())['commit'], 'b' * 40)
                inputs.return_value = '2' * 64
                smoke.main()
                verify.assert_called_once_with(*digests, False, None, False, False, False)
                inputs.return_value = '1' * 64
                verify.reset_mock()
                args.append('--plugin-matrix')
                smoke.main()
                verify.assert_called_once_with(*digests, False, None, False, False, True)
                self.assertEqual(json.loads(current.read_text())['scope'], 'matrix')
                current.unlink()
                verify.reset_mock()
                artifact = json.loads(prior.read_text())
                artifact['commit'] = 'c' * 40
                prior.write_text(json.dumps(artifact))
                with self.assertRaisesRegex(ValueError, 'wrong source commit'):
                    smoke.main()
                self.assertFalse(current.exists())
                verify.assert_not_called()

    def test_main_refreshes_older_proof_missing_new_capability_but_release_rejects_it(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = [repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)]
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(smoke, 'resolve_published', side_effect=lambda ref: digests[repositories.index(ref.split(':')[0])]), \
                patch.object(smoke, 'published_smoke_inputs', return_value='1' * 64), \
                patch.object(smoke, 'run') as docker, patch.object(smoke, 'verify') as verify:
            docker.return_value.stdout = 'linux/amd64\n'
            prior = Path(tmp, 'prior.json')
            current = Path(tmp, 'current.json')
            candidate = Path(tmp, 'candidate.json')
            image_args = ['smoke', *(repo + ':sha-aaaaaaa' for repo in repositories)]
            with patch.dict(os.environ, COMMIT_SHA='a' * 40), \
                    patch.object(sys, 'argv', [*image_args, '--record-proof', str(prior)]):
                smoke.main()
            # Simulate a valid proof recorded before ompCustomImageVolumeVersion existed.
            older = json.loads(prior.read_text())
            del older['composition']['ompCustomImageVolumeVersion']
            prior.write_text(json.dumps(older))

            # Main push CI must not crash; it must miss reuse, re-verify, and record the new schema.
            main_args = ['smoke', *(repo + ':sha-bbbbbbb' for repo in repositories),
                         '--record-proof', str(current), '--reuse-proof', str(prior),
                         '--proof-source-commit', 'a' * 40]
            with patch.dict(os.environ, COMMIT_SHA='b' * 40), patch.object(sys, 'argv', main_args):
                verify.reset_mock()
                smoke.main()
                verify.assert_called_once_with(*digests, False, None, False, False, False)
                recorded = json.loads(current.read_text())
                self.assertEqual(recorded['composition']['ompCustomImageVolumeVersion'], '1')

            # Tag release still fails closed when the reused proof lacks a required capability field.
            release_args = ['smoke', *(repo + ':baseline-v9' for repo in repositories),
                            '--candidate', str(candidate), '--reuse-proof', str(prior),
                            '--proof-source-commit', 'a' * 40]
            with patch.dict(os.environ, COMMIT_SHA='a' * 40), patch.object(sys, 'argv', release_args):
                verify.reset_mock()
                with self.assertRaisesRegex(ValueError, 'does not match the verified main composition'):
                    smoke.main()
                self.assertFalse(candidate.exists())
                verify.assert_not_called()

            # Unknown extra keys or missing core image keys still fail closed on main.
            for mutated in (
                {**older, 'composition': {**older['composition'], 'unexpectedKey': '1'}},
                {**older, 'composition': {k: v for k, v in older['composition'].items() if k != 'base'}},
                {**older, 'composition': {**older['composition'], 'agents': {'codex': older['composition']['agents']['codex']}}},
            ):
                prior.write_text(json.dumps(mutated))
                current.unlink(missing_ok=True)
                with patch.dict(os.environ, COMMIT_SHA='b' * 40), patch.object(sys, 'argv', main_args):
                    verify.reset_mock()
                    with self.assertRaisesRegex(ValueError, 'Invalid platform or composition'):
                        smoke.main()
                    self.assertFalse(current.exists())
                    verify.assert_not_called()


if __name__ == '__main__':
    unittest.main()
