#!/usr/bin/env python3
"""Explicitly stage an existing native identity in its immutable Secret.

Never changes a Deployment, restarts a worker, or removes the old PVC file.
Run only in the documented maintenance procedure, with the CP stopped.
"""
import argparse
import base64
import json
import subprocess
import sys

NATIVE_READ = r"""
import fs from 'node:fs';
import nacl from '/opt/worker-deps/node_modules/tweetnacl/nacl-fast.js';
try {
  const path='/root/.paseo/daemon-keypair.json';
  if(!fs.lstatSync(path).isFile()) throw new Error();
  const raw=fs.readFileSync(path);
  const value=JSON.parse(raw);
  if(value.v!==2 || typeof value.publicKeyB64!=='string' || typeof value.secretKeyB64!=='string') throw new Error();
  const publicKey=Buffer.from(value.publicKeyB64,'base64');
  const secretKey=Buffer.from(value.secretKeyB64,'base64');
  if(publicKey.length!==32 || secretKey.length!==32 ||
     publicKey.toString('base64')!==value.publicKeyB64.replace(/[\r\n]/g,'') ||
     secretKey.toString('base64')!==value.secretKeyB64.replace(/[\r\n]/g,'') ||
     !publicKey.equals(Buffer.from(nacl.box.keyPair.fromSecretKey(secretKey).publicKey))) throw new Error();
  process.stdout.write(raw);
} catch {
  process.stderr.write('Native Paseo identity is unavailable or invalid\n');
  process.exit(1);
}
"""


def kubectl(namespace, *args, data=None):
    # Do not surface child stdout/stderr on failure: they may contain a Secret.
    try:
        result = subprocess.run(
            ['kubectl', '--namespace', namespace, '--request-timeout=15s', *args],
            input=data, capture_output=True, timeout=30, check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as error:
        raise RuntimeError('kubectl operation unavailable or timed out') from error
    if result.returncode:
        raise RuntimeError('kubectl operation failed; no credential output was printed')
    return result.stdout


def stage(namespace, deployment, container_id):
    dep = json.loads(kubectl(namespace, 'get', 'deployment', deployment, '-o', 'json'))
    expected = {
        'app.kubernetes.io/managed-by': 'agent-platform',
        'agentplatform.io/container-id': container_id,
        'worker': deployment,
    }
    labels = dep['metadata'].get('labels', {})
    if any(labels.get(k) != v for k, v in expected.items()):
        raise RuntimeError('deployment ownership mismatch')
    framework = labels.get('agentplatform.io/framework')
    if not framework:
        raise RuntimeError('deployment framework label missing')
    expected['agentplatform.io/framework'] = framework
    containers = dep['spec']['template']['spec']['containers']
    if len(containers) != 1:
        raise RuntimeError('unsupported worker container topology')
    env = {item['name']: item for item in containers[0].get('env', [])}
    home = env.get('PASEO_HOME')
    if ((home is not None and (home.get('value') != '/root/.paseo' or home.get('valueFrom')))
            or (home is None and 'HOME' in env and env['HOME'].get('value') != '/root')):
        raise RuntimeError('custom Paseo home requires an explicit migration plan')
    pods = json.loads(kubectl(namespace, 'get', 'pods', '-l', 'worker='+deployment, '-o', 'json'))['items']
    pods = [p for p in pods if p.get('status', {}).get('phase') == 'Running'
            and not p['metadata'].get('deletionTimestamp')]
    if len(pods) != 1 or any(pods[0]['metadata'].get('labels', {}).get(k) != v for k, v in expected.items()):
        raise RuntimeError('exactly one owned running source Pod is required')
    raw = kubectl(namespace, 'exec', pods[0]['metadata']['name'], '-c', containers[0]['name'],
                  '--', 'node', '--input-type=module', '-e', NATIVE_READ)
    # Native validation above includes the public/private pair, without logging it.
    name = container_id+'-paseo-identity'
    existing = kubectl(namespace, 'get', 'secret', name, '--ignore-not-found', '-o', 'json')
    if existing.strip():
        secret = json.loads(existing)
        if (any(secret['metadata'].get('labels', {}).get(k) != v for k, v in expected.items())
                or secret.get('immutable') is not True
                or secret.get('data', {}).get('daemon-keypair.json') != base64.b64encode(raw).decode()):
            raise RuntimeError('existing identity Secret conflicts; refusing to overwrite it')
        return name
    secret = {
        'apiVersion': 'v1', 'kind': 'Secret', 'type': 'Opaque', 'immutable': True,
        'metadata': {'name': name, 'namespace': namespace, 'labels': expected},
        'data': {'daemon-keypair.json': base64.b64encode(raw).decode()},
    }
    # Create, not apply/replace. A concurrent creation fails rather than rotating identity.
    kubectl(namespace, 'create', '-f', '-', '-o', 'name', data=json.dumps(secret).encode())
    return name


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--namespace', required=True)
    parser.add_argument('--deployment', required=True)
    parser.add_argument('--container-id', required=True)
    args = parser.parse_args()
    try:
        name = stage(args.namespace, args.deployment, args.container_id)
    except (RuntimeError, ValueError, KeyError, TypeError) as error:
        # Never print JSON parser exception text (it can include credential fragments).
        message = str(error) if isinstance(error, RuntimeError) else 'unexpected cluster response'
        print('Identity import stopped: '+message, file=sys.stderr)
        return 1
    print('Identity staged in Secret '+name+'; workload and PVC were not changed.')
    return 0


if __name__ == '__main__':
    sys.exit(main())
