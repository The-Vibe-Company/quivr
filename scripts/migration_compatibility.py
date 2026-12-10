#!/usr/bin/env python3
"""Run the merge-base API/worker and its acceptance cases on candidate expand SQL.

The previous checkout supplies its own harness/configuration/plugins. The
candidate supplies only the migrate binary. No release/image workflow is used.
"""
import argparse
from functools import partial
import json
import os
import pathlib
import re
import runpy
import shutil
import signal
import subprocess
import sys
import tarfile
import time
import uuid

ROOT = pathlib.Path(__file__).resolve().parents[1]
PATTERN = '^(TestInlineMaterialization|TestInlineIdentityAndAuthorization|TestLexicalSearchCanonicalExcerpt|TestLexicalScopeLimitsAndReplay)$'


def run(args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--base', default='origin/main')
    parser.add_argument('--previous-source', type=pathlib.Path, help=argparse.SUPPRESS)
    parser.add_argument('--candidate', type=pathlib.Path, help=argparse.SUPPRESS)
    parser.add_argument('--output', type=pathlib.Path, help=argparse.SUPPRESS)
    args = parser.parse_args()
    if args.previous_source:
        exercise(args)
        return
    if not args.base or set(args.base) == {'0'}:
        parser.error('--base has no previous revision; bootstrap pushes cannot prove compatibility')
    base = subprocess.check_output(['git', 'merge-base', 'HEAD', args.base], cwd=ROOT, text=True).strip()
    output = ROOT / '.scratch' / ('quivr-compatibility-'+uuid.uuid4().hex[:10])
    output.mkdir(parents=True, mode=0o700)
    source = output / 'previous'
    source.mkdir()
    archive = output / 'previous.tar'
    run(['git', 'archive', '--format=tar', '-o', str(archive), base], cwd=ROOT)
    with tarfile.open(archive) as files:
        files.extractall(source, filter='data')
    archive.unlink()
    # Reuse only immutable model/tokenizer caches, never database state.
    (source / '.scratch').mkdir()
    for cache in ('e5-model', 'tokenizer'):
        target = ROOT / '.scratch' / cache
        target.mkdir(parents=True, exist_ok=True)
        (source / '.scratch' / cache).symlink_to(target, target_is_directory=True)
    candidate = output / 'candidate'
    run([os.environ.get('GO', 'go'), 'build', '-o', str(candidate), './cmd/quivr'], cwd=ROOT)
    report = {'previous_commit': base, 'candidate_commit': subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=ROOT, text=True).strip(), 'acceptance_pattern': PATTERN, 'result': 'failed'}
    start = time.monotonic()
    # The previous checkout installs its own locks, so it must not inherit the candidate's pip constraints.
    env = dict(os.environ)
    if 'PIP_CONSTRAINT' in env:
        constraints = source / 'scripts' / 'ci-constraints.txt'
        if constraints.is_file():
            env['PIP_CONSTRAINT'] = str(constraints)
        else:
            env.pop('PIP_CONSTRAINT', None)
    try:
        run([sys.executable, str(pathlib.Path(__file__).resolve()), '--previous-source', str(source), '--candidate', str(candidate), '--output', str(output)], cwd=source, env=env)
        report['result'] = 'passed'
    finally:
        report['seconds'] = round(time.monotonic()-start, 3)
        (output / 'report.json').write_text(json.dumps(report, indent=2)+'\n')
        # The archive/configs contain local random credentials; only copied
        # logs and the commit/report metadata are uploaded by CI.
        shutil.rmtree(source)
        print('Compatibility evidence:', output, flush=True)


def _owns_stack_process(stack, pid):
    """Verify that pid still belongs to this stack's quivr binary before signaling."""
    owns = getattr(stack, 'owns_process', None)
    if callable(owns):
        return bool(owns(pid))
    directory = getattr(stack, 'directory', None)
    if directory is None:
        return False
    expected = str(pathlib.Path(directory) / 'quivr').encode()
    try:
        if sys.platform == 'darwin':
            cmd = subprocess.check_output(['ps', '-o', 'comm=', '-p', str(pid)], text=True, stderr=subprocess.DEVNULL).strip().encode()
        else:
            cmd = pathlib.Path(f'/proc/{pid}/cmdline').read_bytes().split(b'\0')[0]
        return cmd == expected
    except (OSError, subprocess.SubprocessError):
        return False


def _force_cleanup_stack(stack):
    """Force-terminate verified host processes and tear down Compose volumes on failed shutdown."""
    state = getattr(stack, 'state', None)
    pids = list(state.get('pids', [])) if isinstance(state, dict) else []
    signal_owned = getattr(stack, 'signal_owned', None)
    for pid in pids:
        try:
            if callable(signal_owned):
                signal_owned(pid, signal.SIGKILL)
            elif _owns_stack_process(stack, pid):
                os.kill(pid, signal.SIGKILL)
        except (OSError, ProcessLookupError, PermissionError):
            pass
    launched = getattr(stack, 'launched', None)
    if isinstance(launched, dict):
        for proc in launched.values():
            try:
                if callable(getattr(proc, 'poll', None)) and proc.poll() is None and callable(getattr(proc, 'kill', None)):
                    proc.kill()
                proc.wait(timeout=1)
            except Exception:
                pass
    try:
        stack.compose('down', '--volumes')
    except Exception:
        pass


def mirror_docker_hub_images(stack, mirror):
    config = stack.compose('config', '--format', 'json', capture_output=True, text=True, timeout=30)
    services = {}
    for name, service in json.loads(config.stdout)['services'].items():
        image = service.get('image', '')
        if not image:
            continue
        first, slash, rest = image.partition('/')
        if first in {'docker.io', 'index.docker.io', 'registry-1.docker.io'} and slash:
            image = rest
        elif slash and ('.' in first or ':' in first or first == 'localhost'):
            continue
        if not re.fullmatch(r'[^@]+@sha256:[0-9a-f]{64}', image):
            raise ValueError(f'Previous Compose service {name!r} must pin its Docker Hub image by digest')
        if '/' not in image:
            image = 'library/' + image
        services[name] = {'image': f'{mirror}/{image}'}
    if services:
        overlay = stack.directory / 'registry-mirror.json'
        overlay.write_text(json.dumps({'services': services}))
        # Use the same references for the base's pulls, startup, and teardown.
        stack.compose = partial(stack.compose, '-f', str(overlay))


def exercise(args):
    sys.path.insert(0, str(args.previous_source / 'scripts'))
    import local
    stack = local.Stack('quivr-compat-'+uuid.uuid4().hex[:10])
    stack.verifying = True
    try:
        if mirror := os.environ.get('QUIVR_MIGRATION_DOCKER_HUB_MIRROR'):
            mirror_docker_hub_images(stack, mirror)
        if not hasattr(stack, 'pull_dependencies'):
            # The base harness may predate retryable pulls. Use the candidate
            # helper without shadowing the base's ci_fetch import.
            fetch = runpy.run_path(str(ROOT / 'scripts' / 'ci_fetch.py'))
            fetch['pull_compose'](stack.compose)
        stack.up()
        # Apply candidate expansion while the prior API and worker are live.
        migrate_env = stack.engine_environment('config.json') if hasattr(stack, 'engine_environment') else {**os.environ, 'QUIVR_CONFIG': str(stack.directory / 'config.json')}
        with (args.output / 'candidate-migrate.log').open('w') as log:
            run([str(args.candidate), 'migrate'], env=migrate_env, stdout=log, stderr=log)
        for key in ('probe_port', 'worker_probe_port'):
            stack.await_ready(key)
        stack.tests(PATTERN)
        shutil.copyfile(stack.directory / 'acceptance.log', args.output / 'serving-previous.log')
        # A rollback also has to start successfully, not just keep old processes
        # alive. Reuse the old configuration and worker on the expanded schema.
        stack.stop_processes()
        # Give the reused acceptance journeys a fresh Organization after restart
        # so they prove new writes instead of merely replaying stored receipts.
        updated_keys_files = set()
        for config in ('config.json', 'worker.json'):
            path = stack.directory / config
            cfg = json.loads(path.read_text())
            if 'keys' in cfg:
                for scope in cfg['keys'].values():
                    scope['organization'] += '_rollback'
                path.write_text(json.dumps(cfg))
                continue
            keys_file = pathlib.Path(stack.engine_environment(config)['QUIVR_API_KEYS_FILE'])
            if keys_file not in updated_keys_files:
                keys = json.loads(keys_file.read_text())
                for scope in keys.values():
                    scope['organization'] += '_rollback'
                keys_file.write_text(json.dumps(keys))
                updated_keys_files.add(keys_file)
        stack.start_processes()
        stack.tests(PATTERN)
        shutil.copyfile(stack.directory / 'acceptance.log', args.output / 'restarted-previous.log')
    finally:
        try:
            for log in stack.directory.glob('*-startup.log'):
                shutil.copyfile(log, args.output / ('previous-' + log.name))
        finally:
            try:
                stack.down(reset=True)
            except Exception:
                _force_cleanup_stack(stack)
                raise


if __name__ == '__main__':
    main()
