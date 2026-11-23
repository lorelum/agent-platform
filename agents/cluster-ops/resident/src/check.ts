import { randomUUID } from 'node:crypto';
import { isAbsolute } from 'node:path';
import { spawnSync } from 'node:child_process';

const immutable = /^(?:[a-z0-9][a-z0-9._-]*\/)+[a-z0-9][a-z0-9._-]*@sha256:[a-f0-9]{64}$/;

export function checkImage(image: string, port: number, path: string, expected: string) {
  const docker = process.env.CLUSTER_OPS_CHECK_DOCKER;
  const prober = process.env.CLUSTER_OPS_CHECK_PROBE_IMAGE;
  if (!docker || !isAbsolute(docker) || !prober || !immutable.test(prober)) {
    throw new Error('No authorized local container runner and immutable probe image are configured. Runtime behavior remains unverified.');
  }
  if (!immutable.test(image) || !Number.isInteger(port) || port < 1 || port > 65535 ||
      !/^\/[a-zA-Z0-9/_.-]*$/.test(path) || !expected || expected.length > 300) throw new Error('Expected an immutable local image and exact HTTP version check');
  const name = `cluster-ops-check-${randomUUID()}`;
  // The engine and local images are supplied by the operator. No pulls, mounts,
  // host environment forwarding, cluster identity, or network routes reach the workload.
  const common = ['--pull=never', '--read-only', '--cap-drop=ALL', '--security-opt=no-new-privileges', '--memory=256m', '--pids-limit=64'];
  const env = { PATH: process.env.PATH, SystemRoot: process.env.SystemRoot, USERPROFILE: process.env.USERPROFILE, HOME: process.env.HOME };
  const call = (args: string[], timeout: number) => spawnSync(docker, args, { env, timeout, stdio: 'ignore' }).status;
  const program = `const [port,path,expected] = process.argv.slice(1); (async () => { for (let i=0;i<20;i++) { try { const response=await fetch('http://127.0.0.1:'+port+path,{redirect:'error',signal:AbortSignal.timeout(1200)}); if(response.ok && (await response.text()).trim()===expected) return; } catch {} await new Promise(resolve=>setTimeout(resolve,300)); } process.exitCode=1; })()`;
  const probe = `${name}-http`;
  try {
    if (call(['run', '-d', '--name', name, '--network=none', ...common, image], 10_000) !== 0) {
      throw new Error('The approved image did not start in the credential-free local container runner; check that it is preloaded and runnable without host resources');
    }
    if (call(['run', '--rm', '--name', probe, `--network=container:${name}`, ...common, '--entrypoint=node', prober, '-e', program, String(port), path, expected], 38_000) !== 0) {
      throw new Error('The isolated check did not observe the expected HTTP version');
    }
    return { image, port, path, version: expected, network: 'isolated local loopback' };
  } finally {
    call(['rm', '-f', probe, name], 10_000);
  }
}
