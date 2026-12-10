#!/usr/bin/env python3
"""Prepare pinned offline tokenizers for core.ingest or hosted models; never download weights or execute model code."""
import argparse, hashlib, json, os, pathlib, platform, re, subprocess, sys, tempfile, venv
from concurrent.futures import ThreadPoolExecutor

from ci_fetch import fetch_url
ROOT=pathlib.Path(__file__).resolve().parents[1]
PROFILE=json.loads((ROOT/'plugins/core-ingest/profile.json').read_text())
# The hosts the local stack (make dev) runs on, each with the hash-pinned tokenizers wheel it installs.
SUPPORTED={('Linux','x86_64'):'requirements-linux-x86_64.txt',('Darwin','arm64'):'requirements-macos-arm64.txt'}

def requirements(host=None):
    """The pinned wheel requirements of this host; any other host fails fast, naming the supported ones."""
    system,machine=host or (platform.system(),platform.machine())
    if (system,machine) not in SUPPORTED:
        raise RuntimeError(f'The local stack runs on Linux x86_64 and on macOS with Apple Silicon (arm64); this machine is {system} {machine}.')
    return ROOT/'third_party/tokenizer'/SUPPORTED[system,machine]

def _venv_python_version(python):
    """The exact major.minor of a venv interpreter, read without executing it."""
    venv = python.parent.parent
    declared = None
    try:
        for line in (venv/'pyvenv.cfg').read_text(encoding='utf-8', errors='replace').splitlines():
            key, separator, value = line.partition('=')
            if separator and key.strip().lower() in {'version', 'version_info'}:
                match = re.match(r'(\d+)\.(\d+)', value.strip())
                if match:
                    declared = f'{match.group(1)}.{match.group(2)}'
                break
    except OSError:
        pass
    # A host upgrade can leave pyvenv.cfg stale while the interpreter symlink moves on; a mismatch is ambiguous.
    match = re.fullmatch(r'python(\d+)\.(\d+)', pathlib.Path(os.path.realpath(python)).name)
    linked = f'{match.group(1)}.{match.group(2)}' if match else None
    if declared and linked and declared != linked:
        return None
    return declared or linked


def _runtime_metadata_matches(python):
    """A warm venv carries the pinned version in tokenizers' dist-info stamp for its own interpreter."""
    version = _venv_python_version(python)
    if not version:
        return False
    expected = f'Version: {PROFILE["implementation_version"]}'
    for metadata in python.parent.parent.glob(f'lib*/python{version}/site-packages/tokenizers-*.dist-info/METADATA'):
        try:
            text = metadata.read_text(encoding='utf-8', errors='replace')
        except OSError:
            continue
        # Only the RFC-822 header section is authoritative; stop at the first blank line.
        for line in text.splitlines():
            if not line.strip():
                break
            if line.strip() == expected:
                return True
    return False

def prepare_runtime(hosted=False):
    pinned=requirements()
    work=ROOT/'.scratch/tokenizer';work.mkdir(parents=True,exist_ok=True)
    python=work/'venv/bin/python'
    # Standalone Pythons on Linux and macOS resolve libpython beside the original interpreter; copying it breaks that lookup.
    if not python.exists():venv.EnvBuilder(with_pip=True,symlinks=True).create(work/'venv')
    if not _runtime_metadata_matches(python):
        check=subprocess.run([str(python),'-c',f'import tokenizers;assert tokenizers.__version__=="{PROFILE["implementation_version"]}"'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        if check.returncode:
            options = {'stdout': sys.stderr} if hosted else {}
            command = [str(python), '-m', 'pip', 'install', '--only-binary=:all:',
                       '--no-deps', '--require-hashes', '-r', str(pinned)]
            # CI checkouts use the bounded fetch wrapper for pip.
            if os.environ.get('GITHUB_ACTIONS') == 'true':
                command = [sys.executable, str(ROOT/'scripts/ci_fetch.py'), '--', *command]
            subprocess.run(command, check=True, **options)
    return python

def _file_sha256(path):
    with pathlib.Path(path).open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()

def prepare_asset(repository, revision, sha256, target, *, limit, offline=False):
    if target.exists() and _file_sha256(target) == sha256:
        print(f'tokenizer cache hit: {target.name} ({sha256})', file=sys.stderr)
        return
    if offline:
        raise RuntimeError(f'missing or invalid cached tokenizer: {target}')
    url = f'https://huggingface.co/{repository}/resolve/{revision}/tokenizer.json'
    print(f'tokenizer cache miss: {target.name} ({sha256}); fetching from huggingface.co', file=sys.stderr)
    data = fetch_url(url, limit)
    if len(data) > limit:
        raise RuntimeError(f'tokenizer exceeds {limit} bytes')
    if hashlib.sha256(data).hexdigest() != sha256:
        raise RuntimeError('tokenizer checksum mismatch')
    target.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=target.parent, delete=False) as staged:
        staged_path = pathlib.Path(staged.name)
        try:
            staged.write(data)
            staged.flush()
            staged_path.chmod(0o644)
            staged_path.replace(target)
        finally:
            staged_path.unlink(missing_ok=True)


def prepare_core_asset(target, offline=False):
    prepare_asset(PROFILE['model_repository'], PROFILE['model_revision'], PROFILE['tokenizer_sha256'],
                  target, limit=32 * 1024 * 1024, offline=offline)


def gemma_pin():
    lock = json.loads((ROOT / 'third_party/query-encoder/model-lock.json').read_text())
    return lock['model'], lock['source_revision'], lock['files']['tokenizer.json']['sha256']


def _prepare_together(asset, runtime):
    with ThreadPoolExecutor(max_workers=2) as pool:
        model = pool.submit(asset)
        python = pool.submit(runtime)
    # Asset failures take precedence: an invalid tokenizer must not hide behind a runtime error.
    model_result = model.result()
    return python.result(), model_result

def prepare(offline=False):
    target = ROOT / '.scratch/tokenizer/tokenizer.json'
    if offline:
        # Validate the cached bytes first so an offline miss never creates a venv or reaches pip.
        prepare_core_asset(target, offline=True)
        python = prepare_runtime()
    else:
        python, _ = _prepare_together(lambda: prepare_core_asset(target, offline), prepare_runtime)
    return dict(python=str(python), model=str(target))


def prepare_hosted(repository, revision, sha256, output=None, *, offline=False):
    # Only immutable repository snapshots, never a URL or moving branch.
    parts = repository.split('/')
    if (len(parts) not in (1, 2) or len(repository) > 96 or '--' in repository or '..' in repository
            or repository.endswith('.git')
            or any(not re.fullmatch(r'[A-Za-z0-9_](?:[A-Za-z0-9_.-]*[A-Za-z0-9_])?', part) for part in parts)):
        raise ValueError('repository must be a Hugging Face model or owner/model name')
    if not re.fullmatch(r'[0-9a-f]{40}', revision):
        raise ValueError('revision must be a full lowercase commit SHA')
    if not re.fullmatch(r'[0-9a-f]{64}', sha256):
        raise ValueError('sha256 must be a lowercase SHA-256 checksum')
    target = pathlib.Path(output).resolve() if output else ROOT / '.scratch/tokenizer' / (sha256 + '.json')
    if offline:
        # Validate the cached bytes first so an offline miss never creates a venv or reaches pip.
        prepare_asset(repository, revision, sha256, target, limit=64 * 1024 * 1024, offline=True)
        python = prepare_runtime(hosted=True)
    else:
        python, _ = _prepare_together(
            lambda: prepare_asset(repository, revision, sha256, target, limit=64 * 1024 * 1024, offline=offline),
            lambda: prepare_runtime(hosted=True),
        )
    return dict(python=str(python), model=str(target), sha256=sha256)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--hosted', action='store_true', help='Prepare a configured hosted model tokenizer')
    mode.add_argument('--gemma', action='store_true', help='Prepare the pinned EmbeddingGemma 2 tokenizer')
    mode.add_argument('--prefetch', type=pathlib.Path, metavar='DIRECTORY',
                      help='Stage the release tokenizers without installing their runtime')
    parser.add_argument('--offline', action='store_true', help='Require SHA-256-verified local tokenizer bytes')
    parser.add_argument('--repository', help='Hugging Face model or owner/model containing tokenizer.json')
    parser.add_argument('--revision', help='Full immutable repository commit SHA')
    parser.add_argument('--sha256', help='Expected tokenizer.json SHA-256')
    parser.add_argument('--output', type=pathlib.Path, help='Optional tokenizer.json destination')
    args = parser.parse_args(argv)
    if args.hosted:
        if not all([args.repository, args.revision, args.sha256]):
            parser.error('--hosted requires --repository, --revision and --sha256')
        try:
            config = prepare_hosted(args.repository, args.revision, args.sha256, args.output, offline=args.offline)
        except ValueError as error:
            parser.error(str(error))
    else:
        if any([args.repository, args.revision, args.sha256]) or (args.output and not args.gemma):
            parser.error('model pins require --hosted and --output requires --hosted or --gemma')
        if args.prefetch:
            with ThreadPoolExecutor(max_workers=2) as pool:
                downloads = [
                    pool.submit(prepare_core_asset, args.prefetch / 'tokenizer.json', args.offline),
                    pool.submit(prepare_asset, *gemma_pin(), args.prefetch / 'embeddinggemma-2.json',
                                limit=64 * 1024 * 1024, offline=args.offline),
                ]
                for download in downloads:
                    download.result()
            return
        if args.gemma:
            target = args.output or ROOT / '.scratch/tokenizer/embeddinggemma-2.json'
            config = prepare_hosted(*gemma_pin(), target, offline=args.offline)
        else:
            config = prepare(args.offline)
    print(json.dumps(config))


if __name__=='__main__':
    main()
