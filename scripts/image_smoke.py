"""Exercise an actual image as its default user with a read-only root.

Release images run this check before signing. It needs Docker, but no paid
providers or infrastructure stack. Plugins must serve their exact manifest;
the engine must print its build identity without configuration.
"""
import argparse
import base64
import hashlib
import hmac
import json
import os
import pathlib
import re
import secrets
import subprocess
import sys
import tarfile
import time
import urllib.error
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parent.parent

_FORBIDDEN_TOOL = re.compile(
    r'pip(?:[0-9.]+)?|python(?:[0-9.]+)?-config|(?:apt|dpkg)(?:-.*)?')
_BUILD_TOOLS = frozenset({'go', 'gcc', 'g++', 'cc', 'make'})
_BINARY_DIRS = frozenset({'bin', 'sbin'})
_DISCOVERY_TIMEOUT = 20
_DISCOVERY_RETRY_SECONDS = 0.05
_RUNNING_INSPECT_SECONDS = 0.25


def docker(*args, env=None):
    return subprocess.check_output(['docker', *args], text=True, env=env).strip()


def forbidden_tool(path):
    return ('ensurepip' in path.parts or path.name == 'python-config.py'
            or (any(part in _BINARY_DIRS for part in path.parts)
                and (path.name in _BUILD_TOOLS or _FORBIDDEN_TOOL.fullmatch(path.name) is not None)))


def wait_for_discovery(port, plugin_id, secret, container):
    request = signed_request(port, plugin_id, secret)
    deadline = time.monotonic() + _DISCOVERY_TIMEOUT
    inspected_at = float('-inf')
    while True:
        try:
            with urllib.request.urlopen(request, timeout=1) as response:
                return json.load(response)
        except ValueError as error:
            raise RuntimeError(f'invalid discovery JSON: {container_logs(container)}') from error
        except (OSError, urllib.error.URLError):
            now = time.monotonic()
            if now - inspected_at >= _RUNNING_INSPECT_SECONDS:
                if now >= deadline or docker('inspect', '--format', '{{.State.Running}}', container) != 'true':
                    raise RuntimeError(f'plugin did not serve discovery: {container_logs(container)}')
                inspected_at = now
            elif now >= deadline:
                raise RuntimeError(f'plugin did not serve discovery: {container_logs(container)}')
            time.sleep(min(_DISCOVERY_RETRY_SECONDS, max(0.0, deadline - now)))


def signed_request(port, plugin_id, secret, target='/v0/discovery', payload=None):
    """Exercise a packaged SDK boundary with the actual signed body bytes."""
    def encode(value):
        return base64.urlsafe_b64encode(value).decode().rstrip('=')

    now = int(time.time())
    header = {'alg': 'HS256', 'typ': 'quivr-engine+jwt', 'kid': 'image-smoke'}
    body = json.dumps(payload).encode() if payload is not None else b''
    claims = {'aud': plugin_id, 'plugin_id': plugin_id,
              'contribution': 'ingestion' if payload is not None else 'discovery',
              'method': 'POST' if payload is not None else 'GET', 'target': target, 'iat': now, 'exp': now + 60,
              'body_sha256': hashlib.sha256(body).hexdigest()}
    message = encode(json.dumps(header).encode()) + '.' + encode(json.dumps(claims).encode())
    token = message + '.' + encode(hmac.digest(secret, message.encode(), 'sha256'))
    return urllib.request.Request(f'http://{port}{target}', data=body if payload is not None else None,
                                  headers={'Authorization': 'Bearer ' + token, 'Content-Type': 'application/json'})


def container_logs(container):
    return subprocess.check_output(["docker", "logs", container], stderr=subprocess.STDOUT, text=True).strip()


def check(args):
    if args.plugin and not args.plugin_id:
        raise ValueError('plugin smoke checks require the manifest plugin id')
    docker('pull', args.image) if '@sha256:' in args.image else None
    config = json.loads(docker('image', 'inspect', args.image))[0]['Config']
    if args.component:
        labels = config.get('Labels') or {}
        if labels.get('org.opencontainers.image.version') != args.version or labels.get('org.opencontainers.image.revision') != args.revision:
            raise RuntimeError('deployment component release identity mismatch')
        if args.component == 'core':
            output = docker('run', '--rm', '--read-only', '--tmpfs', '/tmp', '--network', 'none',
                            '--entrypoint', '/usr/local/bin/quivr', args.image, '--version')
            if output != f'quivr {args.version} (revision {args.revision}; API v0; plugin engine 0.2.0)':
                raise RuntimeError('bundled core build identity mismatch')
        print(args.component + ': deployment release identity checked; startup is owned by the Compose smoke')
        return
    if config['User'] != '10001:10001' or '/tmp' not in config.get('Volumes', {}):
        raise RuntimeError('image must default to UID/GID 10001 and declare /tmp')
    environment = os.environ.copy()
    secret = secrets.token_bytes(32)
    if args.plugin:
        environment['QUIVR_PLUGIN_SIGNING_KEYS'] = json.dumps({
            'active': 'image-smoke', 'keys': [{'id': 'image-smoke',
                'secret': base64.urlsafe_b64encode(secret).decode().rstrip('=')}],
        })
    # Pass the variable name, never the secret value, in command arguments.
    container = docker('create', '--read-only', '--tmpfs', '/tmp:rw,nosuid,nodev,size=64m',
                       *(['--env', 'QUIVR_PLUGIN_SIGNING_KEYS'] if args.plugin else []),
                       '-p', '127.0.0.1::8080', args.image,
                       *([] if args.plugin else ['--version']), env=environment)
    try:
        # Inspect the real filesystem, including inherited base layers.
        process = subprocess.Popen(['docker', 'export', container], stdout=subprocess.PIPE)
        try:
            with tarfile.open(fileobj=process.stdout, mode='r|') as archive:
                for member in archive:
                    path = pathlib.PurePosixPath(member.name)
                    if forbidden_tool(path):
                        raise RuntimeError(f'build tool in runtime: {path}')
        finally:
            process.stdout.close()
            if process.wait() != 0 and sys.exc_info()[0] is None:
                raise RuntimeError('cannot inspect image filesystem')
        if not args.plugin:
            output = docker('start', '--attach', container)
            expected = f'quivr {args.version} (revision {args.revision}; API v0; plugin engine 0.2.0)'
            if output != expected:
                raise RuntimeError(f'build identity: {output!r}, expected {expected!r}')
            if docker('inspect', '--format', '{{.State.ExitCode}}', container) != '0':
                raise RuntimeError('version command failed')
            print(output)
            return
        docker('start', container)
        port = docker('port', container, '8080/tcp')
        discovery = wait_for_discovery(port, args.plugin_id, secret, container)
        manifest = ROOT / 'plugins' / args.plugin / 'quivr-plugin.yaml'
        digest = 'sha256:' + hashlib.sha256(manifest.read_bytes()).hexdigest()
        if discovery['manifest_digest'] != digest:
            raise RuntimeError(f'image serves a different manifest: {discovery}')
        try:
            with urllib.request.urlopen(f'http://{port}/v0/health', timeout=2) as response:
                if response.status != 200 or json.load(response) != {"status": "ok"}:
                    raise RuntimeError('plugin health failed')
        except (OSError, ValueError, RuntimeError) as error:
            raise RuntimeError(f'plugin health failed: {container_logs(container)}') from error
        print(f'{args.plugin}: read-only signed discovery and health passed ({digest})')
    finally:
        docker('rm', '--force', container)
    if args.plugin == 'multimodal-embed':
        profile = json.loads((ROOT / 'plugins/core-ingest/profile.json').read_text())
        model = args.tokenizer.resolve()
        if not model.is_file() or hashlib.sha256(model.read_bytes()).hexdigest() != profile['tokenizer_sha256']:
            raise RuntimeError('prepare the pinned E5 tokenizer before hosted image smoke: python3 scripts/prepare_tokenizer.py')
        mounts = [(model, '/smoke/tokenizer.json'),
                  (ROOT / 'scripts/eval/embedding_configs/tei.json', '/smoke/tei.json'),
                  (ROOT / 'scripts/hosted_tokenizer_smoke.py', '/smoke/hosted_tokenizer_smoke.py'),
                  (ROOT / 'scripts/image_smoke.py', '/smoke/image_smoke.py')]
        output = docker('run', '--rm', '--network', 'none', '--read-only',
                        '--tmpfs', '/tmp:rw,nosuid,nodev,size=64m',
                        *[arg for source, target in mounts for arg in
                          ('--mount', f'type=bind,src={source},dst={target},readonly')],
                        '--entrypoint', '/opt/tokenizer/bin/python', args.image,
                        '/smoke/hosted_tokenizer_smoke.py', '/smoke/tokenizer.json', profile['tokenizer_sha256'])
        print(output)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('image')
    parser.add_argument('--plugin', default='')
    parser.add_argument('--plugin-id', default='')
    parser.add_argument('--component', default='')
    parser.add_argument('--tokenizer', type=pathlib.Path, default=ROOT / '.scratch/tokenizer/tokenizer.json')
    parser.add_argument('--version', required=True)
    parser.add_argument('--revision', required=True)
    check(parser.parse_args())
