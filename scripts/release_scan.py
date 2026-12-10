"""Select the newest completed image release, validate its digest list, and scan it."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import subprocess
import sys

SCAN_SCRIPT = Path(__file__).resolve().parent / 'scan_image.sh'
MAX_SCAN_WORKERS = 4


def release_key(tag):
    """Sort key for a Quivr 2 release tag, or None: a stable release ranks above its alphas."""
    match = re.fullmatch(r'v2\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-alpha\.(0|[1-9][0-9]*))?', tag)
    if not match:
        return None
    minor, patch, alpha = match.groups()
    return (int(minor), int(patch), alpha is None, int(alpha or 0))


def completed(releases):
    return [release['tag_name'] for release in releases
            if release_key(release['tag_name']) and not release.get('draft')
            and any(asset['name'] == 'images.txt' for asset in release.get('assets', []))]


def latest_release(releases):
    tags = completed(releases)
    return max(tags, key=release_key) if tags else ''


def newest_in_channel(releases, candidate):
    """The newest completed release in the candidate's channel (stable or alpha), counting the candidate."""
    stable = release_key(candidate)[2]
    tags = [tag for tag in completed(releases) if release_key(tag)[2] == stable] + [candidate]
    return max(tags, key=release_key)


def image_targets(text, repository):
    """Validate an images.txt inventory and return the immutable image targets it names."""
    prefix = f'ghcr.io/{repository.split("/")[0].lower()}/'
    images = []
    for line in text.splitlines():
        if not line.strip():
            continue
        if not re.fullmatch(re.escape(prefix) + r'quivr(?:-plugin-[a-z0-9._-]+|-(?:core|web|cpu-embeddings|postgres|seaweed|tei))?@sha256:[0-9a-f]{64}', line):
            raise ValueError(f'invalid release image digest: {line!r}')
        images.append({'image': line, 'name': line.split('@')[0].rsplit('/', 1)[1]})
    if not images or len({item['name'] for item in images}) != len(images):
        raise ValueError('release image list must be nonempty with unique image names')
    return images


def image_matrix(text, repository):
    return {'include': image_targets(text, repository)}


def scan_image(image, output_dir):
    """Scan one image in its own evidence directory so concurrent reports never collide."""
    directory = Path(output_dir) / image['name']
    directory.mkdir(parents=True, exist_ok=False)
    subprocess.run(['bash', str(SCAN_SCRIPT), f'registry:{image["image"]}'],
                   cwd=directory, check=True)
    return directory


def scan_images(images, output_dir, workers=MAX_SCAN_WORKERS):
    """Scan every image concurrently and return the names that failed, without stopping early."""
    if not images:
        raise ValueError('image scan batch is empty')
    if workers < 1:
        raise ValueError('scan workers must be positive')
    output_dir = Path(output_dir)
    output_dir.mkdir(parents=True, exist_ok=True)
    failures = []
    with ThreadPoolExecutor(max_workers=min(workers, len(images))) as executor:
        pending = [(image, executor.submit(scan_image, image, output_dir)) for image in images]
        for image, future in pending:
            try:
                future.result()
            except (subprocess.CalledProcessError, OSError) as error:
                failures.append(image['name'])
                print(f'::error title=Scan failed for {image["name"]}::{error}', file=sys.stderr)
    return failures


def report_summary(images, failures, destination):
    failed = set(failures)
    lines = ['## Release image vulnerability scan', '', '| Image | Result |', '| --- | --- |']
    lines += [f'| {image["name"]} | {"Failed" if image["name"] in failed else "Passed"} |' for image in images]
    lines += ['', f'Failed images: {", ".join(failures)}' if failures else 'All images passed.']
    if destination == '-':
        print('\n'.join(lines))
    else:
        with open(destination, 'a') as output:
            output.write('\n'.join(lines) + '\n')


def load_targets(payload):
    if isinstance(payload, dict):
        return payload['include']
    return payload


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=['release', 'matrix', 'images', 'scan', 'newest'])
    parser.add_argument('--repository', default='The-Vibe-Company/quivr')
    parser.add_argument('--candidate', help='newest mode: the release being published')
    parser.add_argument('--output-dir', type=Path, help='scan mode: evidence directory')
    parser.add_argument('--workers', type=int, default=MAX_SCAN_WORKERS)
    args = parser.parse_args()
    if args.mode == 'release':
        print(latest_release(json.load(sys.stdin)))
    elif args.mode == 'newest':
        if not args.candidate or not release_key(args.candidate):
            parser.error('newest needs --candidate with a Quivr 2 release tag')
        print(newest_in_channel(json.load(sys.stdin), args.candidate))
    elif args.mode == 'images':
        print(json.dumps(image_targets(sys.stdin.read(), args.repository)))
    elif args.mode == 'scan':
        if args.output_dir is None:
            parser.error('scan needs --output-dir')
        images = load_targets(json.load(sys.stdin))
        failures = scan_images(images, args.output_dir, args.workers)
        summary = os.environ.get('GITHUB_STEP_SUMMARY')
        if summary:
            report_summary(images, failures, summary)
        else:
            report_summary(images, failures, '-')
        if failures:
            print(f'Failed image scans: {", ".join(failures)}', file=sys.stderr)
        return int(bool(failures))
    else:
        print(json.dumps(image_matrix(sys.stdin.read(), args.repository)))
    return 0


if __name__ == '__main__':
    sys.exit(main())
