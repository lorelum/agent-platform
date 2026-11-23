import { expect, test } from 'bun:test';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { DeploymentPR } from '../src/deploy';
import { git, head } from '../src/worktree';
import { releaseRuns } from '../src/release';

// The executable fixture stands in for the external gh process. Git state and PR recovery use production code.
test.skipIf(process.platform === 'win32')('release discovery uses repo metadata, and a lost create receipt never repeats the write', async () => {
  const root = mkdtempSync(join(tmpdir(), 'cluster-ops-remote-'));
  const cwd = join(root, 'work');
  mkdirSync(cwd);
  const previous = { PATH: process.env.PATH, GH_FIXTURE: process.env.GH_FIXTURE, GIT_CONFIG_GLOBAL: process.env.GIT_CONFIG_GLOBAL };
  const repo = 'fixture/source';
  try {
    process.env.PATH = `${root}:${previous.PATH}`;
    process.env.GH_FIXTURE = root;
    process.env.GIT_CONFIG_GLOBAL = join(root, 'git-config');
    git(cwd, ['init', '-b', 'main']);
    git(cwd, ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '--allow-empty', '-m', 'base']);
    git(cwd, ['clone', '--bare', '.', join(root, 'remote.git')]);
    const base = head(cwd);
    git(cwd, ['config', '--global', `url.file://${join(root, 'remote.git')}.insteadOf`, `https://github.com/${repo}.git`]);
    const branch = 'cluster-ops/receipt-lost';
    git(cwd, ['switch', '-c', branch]);
    writeFileSync(join(cwd, 'candidate.yaml'), 'kind: ConfigMap\n');
    git(cwd, ['add', 'candidate.yaml']);
    git(cwd, ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-m', 'candidate']);
    const local = head(cwd);
    const pr = { number: 1, html_url: 'https://github.com/fixture/source/pull/1', state: 'open', draft: false, merged: false, merged_at: null, merge_commit_sha: null,
      head: { sha: local, ref: branch, repo: { id: 1, full_name: repo } }, base: { sha: base, ref: 'main', repo: { id: 1, full_name: repo } } };
    git(cwd, ['push', `https://github.com/${repo}.git`, `HEAD:refs/heads/${branch}`]);
    writeFileSync(join(root, 'gh'), `#!${process.execPath}\nimport {appendFileSync,existsSync,readFileSync,writeFileSync} from 'node:fs';\nconst root=process.env.GH_FIXTURE;\nconst endpoint=process.argv.find(a=>a.startsWith('repos/'));\nconst receipt=root+'/receipt';\nif(process.argv.includes('--input')) { appendFileSync(root+'/writes',endpoint+'\\n'); if(endpoint.endsWith('/pulls'))writeFileSync(receipt,${JSON.stringify(JSON.stringify(pr))});process.exit(1); }\nif(endpoint.includes('/actions/runs?')) console.log(JSON.stringify({workflow_runs:[{id:35760987047,name:'Release',head_sha:${JSON.stringify(base)},head_branch:'main',event:'push',status:'completed',conclusion:'success',html_url:'fixture',repository:{full_name:'fixture/source'}}]}));\nelse if(endpoint.includes('/pulls?'))console.log(existsSync(receipt)?'[['+readFileSync(receipt,'utf8')+']]':'[[]]');\nelse if(endpoint.endsWith('/pulls/1'))console.log(readFileSync(receipt,'utf8'));\nelse console.log(JSON.stringify({id:1,full_name:'fixture/source',default_branch:'main'}));\n`, { mode: 0o755 });
    class FixturePR extends DeploymentPR {
      override target() { return { repo, repoId: 1, pushRepo: repo, pushRepoId: 1, base: 'main' }; }
    }
    expect(releaseRuns(cwd, repo, base)).toEqual([{ id: 35760987047, name: 'Release', sha: base, status: 'completed', conclusion: 'success', url: 'fixture' }]);
    const spec = { title: 'Fixture change', body: 'Reviewed exact change', impact: 'Isolated' };
    expect(await new FixturePR(cwd).propose(spec, async () => true)).toEqual(pr);
    expect(await new FixturePR(cwd).propose(spec, async () => { throw new Error('Recovered PR must not ask again'); })).toEqual(pr);
    expect(await Bun.file(join(root, 'writes')).text()).toBe(`repos/${repo}/pulls\n`);
  } finally {
    for (const [key, value] of Object.entries(previous)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
    rmSync(root, { recursive: true, force: true });
  }
});
