import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('resident_smoke', Path(__file__).with_name('image-smoke.py'))
smoke = importlib.util.module_from_spec(spec)
spec.loader.exec_module(smoke)


class PublishedCandidate(unittest.TestCase):
    def test_release_tags_must_resolve_to_the_composition_that_passed(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = {repo: repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)}
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, COMMIT_SHA='a' * 40), \
                patch.object(smoke, 'pull_published', side_effect=lambda ref: digests[ref.split(':')[0]]), \
                patch.object(smoke, 'published_smoke_inputs', return_value='1' * 64) as inputs, \
                patch.object(smoke, 'run') as docker, patch.object(smoke, 'verify') as verify:
            docker.return_value.stdout = 'linux/amd64\n'
            proof = Path(tmp, 'proof.json')
            candidate = Path(tmp, 'candidate.json')
            main_args = ['smoke', *(repo + ':sha-aaaaaaa' for repo in repositories), '--record-proof', str(proof)]
            with patch.object(sys, 'argv', main_args):
                verify.side_effect = RuntimeError('native recovery failed')
                with self.assertRaises(RuntimeError):
                    smoke.main()
                self.assertFalse(proof.exists())
                verify.side_effect = None
                smoke.main()
                verify.assert_called_with(*digests.values(), False, None, False, False, False)
            release_args = ['smoke', *(repo + ':baseline-v9' for repo in repositories),
                            '--candidate', str(candidate), '--matrix-on-proof-miss']
            with patch.object(sys, 'argv', [*release_args, '--reuse-proof', str(proof),
                                            '--proof-source-commit', 'a' * 40]):
                verify.reset_mock()
                smoke.main()
                verify.assert_not_called()
                output = json.loads(candidate.read_text())
                self.assertEqual(output['agents']['omp'], {'repository': repositories[2], 'tag': 'baseline-v9'})
                self.assertEqual(output['workerSkillsVersion'], '1')
                candidate.unlink()
                inputs.return_value = '2' * 64
                smoke.main()
                verify.assert_called_once_with(*digests.values(), False, None, False, False, True)
                self.assertTrue(candidate.exists())
                candidate.unlink()
                verify.reset_mock()
                digests[repositories[2]] = repositories[2] + '@sha256:' + 'f' * 64
                with self.assertRaises(ValueError):
                    smoke.main()
                self.assertFalse(candidate.exists())
                verify.assert_not_called()
            with patch.object(sys, 'argv', release_args):
                smoke.main()
                verify.assert_called_once_with(*digests.values(), False, None, False, False, True)

    def test_main_reissues_exact_evidence_but_refreshes_changed_inputs_or_required_scope(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = [repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)]
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(smoke, 'pull_published', side_effect=lambda ref: digests[repositories.index(ref.split(':')[0])]), \
                patch.object(smoke, 'published_smoke_inputs', return_value='1' * 64) as inputs, \
                patch.object(smoke, 'run') as docker, patch.object(smoke, 'verify') as verify:
            docker.return_value.stdout = 'linux/amd64\n'
            prior = Path(tmp, 'prior.json')
            current = Path(tmp, 'current.json')
            image_args = ['smoke', *(repo + ':sha-aaaaaaa' for repo in repositories)]
            with patch.dict(os.environ, COMMIT_SHA='a' * 40), \
                    patch.object(sys, 'argv', [*image_args, '--record-proof', str(prior)]):
                smoke.main()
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


if __name__ == '__main__':
    unittest.main()
