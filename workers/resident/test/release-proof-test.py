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
                verify.assert_called_with(*digests.values(), False, None, False, False)
            release_args = ['smoke', *(repo + ':baseline-v9' for repo in repositories), '--reuse-proof', str(proof), '--candidate', str(candidate)]
            with patch.object(sys, 'argv', release_args):
                verify.reset_mock()
                smoke.main()
                verify.assert_not_called()
                output = json.loads(candidate.read_text())
                self.assertEqual(output['agents']['omp'], {'repository': repositories[2], 'tag': 'baseline-v9'})
                self.assertEqual(output['workerSkillsVersion'], '1')
                candidate.unlink()
                digests[repositories[2]] = repositories[2] + '@sha256:' + 'f' * 64
                with self.assertRaises(ValueError):
                    smoke.main()
                self.assertFalse(candidate.exists())


if __name__ == '__main__':
    unittest.main()
