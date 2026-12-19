import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('resident_smoke', Path(__file__).with_name('image-smoke.py'))
smoke = importlib.util.module_from_spec(spec)
spec.loader.exec_module(smoke)


class PublishedCandidate(unittest.TestCase):
    @staticmethod
    def sample_composition():
        return {
            'base': 'registry/base@sha256:' + '0' * 64,
            'agents': {
                'codex': 'registry/codex@sha256:' + '1' * 64,
                'omp': 'registry/omp@sha256:' + '2' * 64,
            },
            'ghVersion': '2.97.0',
            'mcpVersion': '1',
            'larkVersion': '1.0.99',
            'pluginInstallVersion': '2',
            'workerTerminalVersion': '1',
            'workerSkillsVersion': '1',
            'ompCustomImageVolumeVersion': '1',
        }

    def test_release_tags_must_resolve_to_the_composition_that_passed(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = {repo: repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)}
        manifest = smoke.load_resident_agents()

        def expected_agents():
            return {'codex': digests['registry/codex'], 'omp': digests['registry/omp']}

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
                verify.assert_called_with(digests['registry/base'], expected_agents(), manifest, False, None, False, False, True)
                self.assertFalse(proof.exists())
                docker.reset_mock()
                verify.side_effect = None
                smoke.main()
                verify.assert_called_with(digests['registry/base'], expected_agents(), manifest, False, None, False, False, True)
                self.assertEqual(json.loads(proof.read_text())['scope'], 'matrix')
                self.assertEqual([c.args[2] for c in docker.call_args_list if c.args[:2] == ('docker', 'pull')],
                                 list(digests.values()))
            release_args = ['smoke', *(repo + ':baseline-v9' for repo in repositories),
                            '--candidate', str(candidate), '--matrix-on-proof-miss']
            with patch.object(sys, 'argv', [*release_args, '--reuse-proof', str(proof),
                                            '--proof-source-commit', 'b' * 40]):
                docker.reset_mock()
                verify.reset_mock()
                with patch.object(sys, 'argv', [*sys.argv, '--reuse-only']):
                    smoke.main()
                verify.assert_not_called()
                self.assertFalse(any(c.args[:2] == ('docker', 'pull') for c in docker.call_args_list))
                output = json.loads(candidate.read_text())
                self.assertEqual(output['agents']['omp'], {'repository': repositories[2], 'tag': 'baseline-v9'})
                self.assertEqual(output['workerSkillsVersion'], '1')
                self.assertEqual(output['ompCustomImageVolumeVersion'], '1')
                candidate.unlink()
                inputs.return_value = '2' * 64
                with patch.object(sys, 'argv', [*sys.argv, '--reuse-only']), self.assertRaises(SystemExit) as miss:
                    smoke.main()
                self.assertEqual(miss.exception.code, 42)
                self.assertFalse(candidate.exists())
                verify.assert_not_called()
                self.assertFalse(any(c.args[:2] == ('docker', 'pull') for c in docker.call_args_list))
                smoke.main()
                verify.assert_called_once_with(digests['registry/base'], expected_agents(), manifest, False, None, False, False, True)
                self.assertTrue(candidate.exists())
                candidate.unlink()
                verify.reset_mock()
                docker.reset_mock()
                digests[repositories[2]] = repositories[2] + '@sha256:' + 'f' * 64
                with patch.object(sys, 'argv', [*sys.argv, '--reuse-only']), self.assertRaises(ValueError):
                    smoke.main()
                self.assertFalse(candidate.exists())
                verify.assert_not_called()
                self.assertFalse(any(c.args[:2] == ('docker', 'pull') for c in docker.call_args_list))
            with patch.object(sys, 'argv', release_args):
                smoke.main()
                verify.assert_called_once_with(digests['registry/base'], expected_agents(), manifest, False, None, False, False, True)

    def test_main_reissues_exact_evidence_but_refreshes_changed_inputs_or_required_scope(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = [repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)]
        manifest = smoke.load_resident_agents()
        expected_agents = {'codex': digests[1], 'omp': digests[2]}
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
                with patch.object(sys, 'argv', [*args, '--reuse-only']):
                    smoke.main()
                verify.assert_not_called()
                self.assertEqual(json.loads(current.read_text())['commit'], 'b' * 40)
                inputs.return_value = '2' * 64
                smoke.main()
                verify.assert_called_once_with(digests[0], expected_agents, manifest, False, None, False, False, False)
                inputs.return_value = '1' * 64
                verify.reset_mock()
                args.append('--plugin-matrix')
                current.unlink()
                with patch.object(sys, 'argv', [*args, '--reuse-only']), self.assertRaises(SystemExit) as miss:
                    smoke.main()
                self.assertEqual(miss.exception.code, 42)
                self.assertFalse(current.exists())
                verify.assert_not_called()
                smoke.main()
                verify.assert_called_once_with(digests[0], expected_agents, manifest, False, None, False, False, True)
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
        manifest = smoke.load_resident_agents()
        expected_agents = {'codex': digests[1], 'omp': digests[2]}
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
                verify.assert_called_once_with(digests[0], expected_agents, manifest, False, None, False, False, False)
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

    def test_agent_cli_arguments_match_manifest_strictly(self):
        repositories = ['registry/base', 'registry/codex', 'registry/omp']
        digests = {repo: repo + '@sha256:' + str(i) * 64 for i, repo in enumerate(repositories)}
        manifest = smoke.load_resident_agents()
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(smoke, 'resolve_published', side_effect=lambda ref: digests[ref.rsplit(':', 1)[0]]), \
                patch.object(smoke, 'published_smoke_inputs', return_value='1' * 64), \
                patch.object(smoke, 'run') as docker, patch.object(smoke, 'verify') as verify:
            docker.return_value.stdout = 'linux/amd64\n'
            candidate = Path(tmp, 'candidate.json')

            # Repeatable --agent works in any order and produces the complete candidate.
            with patch.object(sys, 'argv', [
                'smoke', 'registry/base:v1',
                '--agent', 'omp=registry/omp:v1',
                '--agent', 'codex=registry/codex:v1',
                '--candidate', str(candidate),
            ]):
                smoke.main()
                verify.assert_called_once_with(
                    digests['registry/base'],
                    {'codex': digests['registry/codex'], 'omp': digests['registry/omp']},
                    manifest,
                    False, None, False, False, False,
                )
                output = json.loads(candidate.read_text(encoding='utf-8'))
                self.assertEqual(list(output['agents'].keys()), ['codex', 'omp'])
                self.assertEqual(output['agents']['codex'], {'repository': 'registry/codex', 'tag': 'v1'})
                self.assertEqual(output['agents']['omp'], {'repository': 'registry/omp', 'tag': 'v1'})

            # Missing, extra, unknown, duplicate, mixed, and malformed agent arguments must all fail closed.
            bad_invocations = (
                ['smoke', 'registry/base:v1', '--agent', 'codex=registry/codex:v1'],
                ['smoke', 'registry/base:v1', 'registry/codex:v1'],
                ['smoke', 'registry/base:v1', 'registry/codex:v1', 'registry/omp:v1', 'registry/extra:v1'],
                ['smoke', 'registry/base:v1', '--agent', 'codex=registry/codex:v1',
                 '--agent', 'omp=registry/omp:v1', '--agent', 'agy=registry/agy:v1'],
                ['smoke', 'registry/base:v1', '--agent', 'codex=registry/codex:v1',
                 '--agent', 'codex=registry/codex:v2', '--agent', 'omp=registry/omp:v1'],
                ['smoke', 'registry/base:v1', 'registry/codex:v1', '--agent', 'omp=registry/omp:v1'],
                ['smoke', 'registry/base:v1', '--agent', 'codex', '--agent', 'omp=registry/omp:v1'],
                ['smoke', 'registry/base:v1', '--agent', 'codex=', '--agent', 'omp=registry/omp:v1'],
            )
            for argv in bad_invocations:
                candidate.unlink(missing_ok=True)
                verify.reset_mock()
                stderr = io.StringIO()
                with patch.object(sys, 'argv', [*argv, '--candidate', str(candidate)]), \
                        patch.object(sys, 'stderr', stderr):
                    with self.assertRaises(SystemExit) as ctx:
                        smoke.main()
                    self.assertEqual(ctx.exception.code, 2, argv)
                self.assertFalse(candidate.exists(), argv)
                verify.assert_not_called()

    def test_published_smoke_inputs_binds_real_manifest_git_commit(self):
        repo_root = Path(__file__).resolve().parents[3]
        manifest_rel = Path(smoke.MANIFEST_RELPATH)
        original_manifest = (repo_root / manifest_rel).read_text(encoding='utf-8')

        with tempfile.TemporaryDirectory() as tmp:
            git_dir = Path(tmp, 'repo')
            git_dir.mkdir()

            def git(*args):
                subprocess.run(['git', *args], cwd=git_dir, check=True, capture_output=True, text=True)

            git('init')
            git('config', 'user.email', 'test@example.com')
            git('config', 'user.name', 'Test User')
            git('config', 'commit.gpgsign', 'false')

            # Seed minimal tracked files matching published_smoke_inputs() paths.
            for rel_path, content in (
                ('workers/resident/test/placeholder.txt', 'smoke\n'),
                ('.dockerignore', '*.log\n'),
                ('.github/workflows/ci.yml', 'name: CI\n'),
                ('scripts/resident_agents.py', 'MANIFEST = True\n'),
                ('agents/omp/resident/runner/capability-test.ts', 'export {};\n'),
                ('internal/controlplane/native/codex/defaults/model-catalog.json', '{}\n'),
                (smoke.MANIFEST_RELPATH, original_manifest),
            ):
                target = git_dir / rel_path
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(content, encoding='utf-8')
            git('add', '.')
            git('commit', '-m', 'commit 1: initial manifest')

            # Call the REAL published_smoke_inputs() without mocking hash computation.
            hash_v1 = smoke.published_smoke_inputs(root=git_dir)
            self.assertEqual(len(hash_v1), 64)

            # Mutate ONLY resident-agents.json and commit.
            mutated = json.loads(original_manifest)
            mutated['agents'][0]['displayName'] = 'Codex Updated'
            (git_dir / manifest_rel).write_text(json.dumps(mutated, indent=2) + '\n', encoding='utf-8')
            git('add', smoke.MANIFEST_RELPATH)
            git('commit', '-m', 'commit 2: manifest changed only')

            hash_v2 = smoke.published_smoke_inputs(root=git_dir)
            self.assertEqual(len(hash_v2), 64)
            self.assertNotEqual(hash_v1, hash_v2)

            # Identical images, platform, and scope must NOT reuse prior proof across manifest change.
            commit = 'a' * 40
            composition = self.sample_composition()
            prior_path = Path(tmp, 'prior-proof.json')
            prior_path.write_text(json.dumps({
                'commit': commit,
                'platform': 'linux/amd64',
                'composition': composition,
                'smokeInputs': hash_v1,
                'scope': 'matrix',
            }), encoding='utf-8')
            current_record = {
                'commit': commit,
                'platform': 'linux/amd64',
                'composition': composition,
                'smokeInputs': hash_v2,
                'scope': 'core',
            }
            for release in (False, True):
                scope, reused = smoke.proof_decision(prior_path, commit, current_record, release=release)
                self.assertFalse(reused, f'release={release} must not reuse proof when manifest hash changed')
                self.assertEqual(scope, 'core')

    def test_corrupted_and_agent_mismatched_proofs_rejected_on_both_main_and_release(self):
        commit = 'a' * 40
        base_comp = self.sample_composition()
        record = {
            'commit': commit,
            'platform': 'linux/amd64',
            'composition': base_comp,
            'smokeInputs': '1' * 64,
            'scope': 'core',
        }
        with tempfile.TemporaryDirectory() as tmp:
            proof = Path(tmp, 'proof.json')

            # Corrupted JSON, duplicate keys in an otherwise valid proof, missing required agent, extra agent:
            # rejected in BOTH main and release.
            valid_json = json.dumps(record)
            duplicate_key_valid_proof = valid_json[:-1] + f', "commit": "{commit}"}}'
            bad_payloads = (
                '{not valid json',
                duplicate_key_valid_proof,
                json.dumps({**record, 'composition': {**base_comp, 'agents': {'codex': base_comp['agents']['codex']}}}),
                json.dumps({**record, 'composition': {**base_comp, 'agents': {**base_comp['agents'], 'extra': 'registry/extra@sha256:' + '3' * 64}}}),
            )
            for payload in bad_payloads:
                proof.write_text(payload, encoding='utf-8')
                for release in (False, True):
                    with self.assertRaises(ValueError, msg=f'release={release}, payload={payload!r}'):
                        smoke.proof_decision(proof, commit, record, release=release)

            # Legal prior proof with different image digest: main re-verifies, release rejects.
            changed_digest = {
                **record,
                'composition': {
                    **base_comp,
                    'agents': {**base_comp['agents'], 'omp': 'registry/omp@sha256:' + '9' * 64},
                },
            }
            proof.write_text(json.dumps(changed_digest), encoding='utf-8')
            scope, reused = smoke.proof_decision(proof, commit, record, release=False)
            self.assertFalse(reused)
            self.assertEqual(scope, 'core')
            with self.assertRaisesRegex(ValueError, 'does not match the verified main composition'):
                smoke.proof_decision(proof, commit, record, release=True)


if __name__ == '__main__':
    unittest.main()
