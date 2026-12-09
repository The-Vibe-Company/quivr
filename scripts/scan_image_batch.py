"""Build and verify the selected release images on one runner."""
from concurrent.futures import ThreadPoolExecutor, wait
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from time import monotonic

ROOT = Path(__file__).resolve().parent.parent
CACHE_SCOPES = {'': 'scan-engine', 'core': 'scan-core', 'web': 'scan-web'}
CACHED_PLUGIN_TARGETS = {'go-plugin', 'core-ingest', 'multimodal-embed', 'python-plugin'}
MIN_FREE_BYTES = 12 * 1024 ** 3


def build_command(image, builder, tag, revision, release_inputs, export_cache):
    plugin = image['plugin']
    command = [
        'docker', 'buildx', 'build', '--builder', builder, '--file', image['file'],
        '--platform', 'linux/amd64', '--load', '--tag', tag,
        '--build-arg', 'VERSION=dev', '--build-arg', f'REVISION={revision}', '--build-arg', f'PLUGIN={plugin}',
        '--label', 'org.opencontainers.image.version=dev',
        '--label', f'org.opencontainers.image.revision={revision}',
    ]
    if image['target']:
        command += ['--target', image['target']]
    if image['target'] in {'go-plugin', 'core-ingest', 'multimodal-embed'} or image['file'] == 'deploy/images/quivr.Dockerfile':
        command += ['--network', 'none']
    if image['cached_inputs']:
        command += ['--build-arg', 'QUIVR_INPUTS=offline', '--build-context', f'release-inputs={release_inputs}',
                    '--add-host', 'proxy.golang.org:127.0.0.1', '--add-host', 'sum.golang.org:127.0.0.1',
                    '--add-host', 'huggingface.co:127.0.0.1']
    else:
        command += ['--build-arg', 'QUIVR_INPUTS=online']
    # Match release-images.yml, with a separate scope per plugin to avoid overwrites.
    scope = CACHE_SCOPES.get(image.get('component', ''))
    if plugin:
        scope = f'scan-{plugin}' if image['target'] in CACHED_PLUGIN_TARGETS else None
    if scope:
        command += ['--cache-from', f'type=gha,scope={scope}']
        if export_cache:
            command += ['--cache-to', f'type=gha,mode=min,scope={scope}']
    return command + ['.']


def scan(image, slug, tag, revision, release_inputs, evidence):
    workdir = evidence / slug
    workdir.mkdir()
    repository = f'localhost:5000/{slug}'
    sbom = workdir / 'sbom.spdx.json'
    syft_sbom = workdir / 'sbom.syft.json'
    key = workdir / 'image-check'
    try:
        if image['plugin'] == 'multimodal-embed':
            subprocess.run([
                sys.executable, ROOT / 'scripts/image_smoke.py', tag, '--plugin', image['plugin'],
                '--plugin-id', image['plugin_id'], '--version', 'dev', '--revision', revision,
                '--tokenizer', release_inputs / 'tokenizers/tokenizer.json',
            ], check=True)
        subprocess.run(['docker', 'push', tag], check=True)
        repo_digests = json.loads(subprocess.check_output(
            ['docker', 'image', 'inspect', '--format', '{{json .RepoDigests}}', tag]))
        digests = [digest for digest in (repo_digests or []) if digest.startswith(repository + '@sha256:')]
        if len(digests) != 1:
            raise RuntimeError(f'expected one registry digest for {tag}, found {len(digests)}')
        digest, = digests
        # Match Grype's inline Go symbol capture so SBOM scans retain function-level matching.
        subprocess.run([
            'syft', f'registry:{digest}', '--output', f'spdx-json={sbom}', '--output', f'syft-json={syft_sbom}',
        ], env=dict(os.environ, SYFT_GOLANG_CAPTURE_SYMBOLS='all'), check=True)
        subprocess.run(['bash', ROOT / 'scripts/scan_image.sh', f'sbom:{syft_sbom}'], cwd=workdir, check=True)
        subprocess.run(['timeout', '--kill-after=5s', '15s', 'cosign', 'generate-key-pair',
                        '--timeout', '10s', '--output-key-prefix', key], check=True)
        subprocess.run(['timeout', '--kill-after=5s', '280s', 'bash', ROOT / 'scripts/sign_image.sh',
                        digest, sbom, key.with_suffix('.key'), key.with_suffix('.pub')], check=True)
    finally:
        sbom.unlink(missing_ok=True)
        syft_sbom.unlink(missing_ok=True)
        key.with_suffix('.key').unlink(missing_ok=True)
        key.with_suffix('.pub').unlink(missing_ok=True)


def scan_batch(images, builder, revision, release_inputs, export_cache, evidence):
    def start_build(image):
        slug = image['image'].rsplit('/', 1)[-1]
        tag = f'localhost:5000/{slug}:local'
        command = build_command(image, builder, tag, revision, release_inputs, export_cache)
        return slug, tag, monotonic(), builds.submit(subprocess.run, command, cwd=ROOT, check=True)

    failed = []
    summary = []
    with ThreadPoolExecutor(max_workers=1) as builds:
        pending = None
        for index, image in enumerate(images):
            name = image.get('component') or image['plugin'] or 'engine'
            slug, tag, started, build = pending or start_build(image)
            pending = None
            status = 'Passed'
            try:
                try:
                    build.result()
                    # When disk space is low, finish this image and clean up before starting another.
                    if index + 1 < len(images) and shutil.disk_usage(evidence).free >= MIN_FREE_BYTES:
                        pending = start_build(images[index + 1])
                    print(f'Scanning {name}', flush=True)
                    scan(image, slug, tag, revision, release_inputs, evidence)
                finally:
                    subprocess.run(['docker', 'image', 'rm', tag], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                    if shutil.disk_usage(evidence).free < MIN_FREE_BYTES:
                        # Never prune the shared builder during a build.
                        if pending:
                            wait([pending[3]])
                        subprocess.run(['docker', 'buildx', 'prune', '--builder', builder,
                                        '--force', '--min-free-space', '15gb'])
            except (subprocess.CalledProcessError, OSError, RuntimeError, ValueError) as error:
                failed.append(name)
                status = 'Failed'
                print(f'::error title=Scan failed for {name}::{error}', flush=True)
            summary.append(f'| {name} | {status} | {monotonic() - started:.1f}s |')
    return failed, summary


def main():
    images = json.loads(os.environ['SCAN_IMAGES'])
    if not images:
        raise ValueError('image scan batch is empty')
    builder = os.environ['BUILDX_BUILDER']
    revision = os.environ['REVISION']
    release_inputs = Path(os.environ['RUNNER_TEMP']) / 'release-inputs'
    export_cache = os.environ['EXPORT_SCAN_CACHE'] == 'true'
    evidence = ROOT / '.scratch/image-scans'
    evidence.mkdir(parents=True, exist_ok=True)
    failed, summary = scan_batch(images, builder, revision, release_inputs, export_cache, evidence)
    with open(os.environ['GITHUB_STEP_SUMMARY'], 'a') as output:
        output.write('## Image scans\n\n| Image | Result | Duration |\n| --- | --- | ---: |\n')
        output.write('\n'.join(summary) + '\n')
    if failed:
        print(f'Failed image scans: {", ".join(failed)}', file=sys.stderr)
    return int(bool(failed))


if __name__ == '__main__':
    sys.exit(main())
