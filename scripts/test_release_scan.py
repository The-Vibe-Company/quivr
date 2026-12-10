"""Owner checks for release selection, scan policy, and image batches."""
from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
import os
from pathlib import Path
import subprocess
from tempfile import TemporaryDirectory
from threading import Barrier, Event, Lock
import unittest
from unittest.mock import patch

from scripts import release_scan, scan_image_batch
from scripts.release_scan import image_matrix, image_targets, latest_release, load_targets, newest_in_channel, scan_images


def image(slug, *, component='', plugin='', target=''):
    return {'image': f'example.org/{slug}', 'component': component, 'plugin': plugin,
            'target': target, 'file': 'Dockerfile', 'cached_inputs': False}


class ReleaseScanTest(unittest.TestCase):
    def test_newest_completed_release_including_prereleases(self):
        releases = [
            {'tag_name': 'v2.0.0-alpha.9', 'assets': [{'name': 'images.txt'}]},
            {'tag_name': 'v2.0.0-alpha.11', 'assets': []},
            {'tag_name': 'v2.0.0-alpha.10', 'assets': [{'name': 'images.txt'}], 'prerelease': True},
            {'tag_name': 'v2.0.0-alpha.12', 'assets': [{'name': 'images.txt'}], 'draft': True},
            {'tag_name': 'v1.0.0', 'assets': [{'name': 'images.txt'}]},
        ]
        self.assertEqual('v2.0.0-alpha.10', latest_release(releases))
        self.assertEqual('', latest_release([{'tag_name': 'v2.0.0-alpha.1', 'assets': []}]))

    def test_stable_release_ranks_above_its_alphas_and_older_stables(self):
        done = [{'name': 'images.txt'}]
        releases = [
            {'tag_name': 'v2.0.0-alpha.12', 'assets': done},
            {'tag_name': 'v2.0.0', 'assets': done},
            {'tag_name': 'v2.1.0', 'assets': []},
            {'tag_name': 'v2.0.10', 'assets': done},
            {'tag_name': 'v2.0.9', 'assets': done},
        ]
        self.assertEqual('v2.0.10', latest_release(releases))

    def test_rolling_alias_moves_only_to_the_newest_release_of_its_channel(self):
        done = [{'name': 'images.txt'}]
        releases = [{'tag_name': 'v2.0.0-alpha.7', 'assets': done}, {'tag_name': 'v2.0.1', 'assets': done}]
        self.assertEqual('v2.0.1', newest_in_channel(releases, 'v2.0.0'))
        self.assertEqual('v2.1.0', newest_in_channel(releases, 'v2.1.0'))
        # The first stable release is newest in its channel even though alphas exist.
        self.assertEqual('v2.0.0', newest_in_channel(releases[:1], 'v2.0.0'))
        self.assertEqual('v2.0.0-alpha.7', newest_in_channel(releases, 'v2.0.0-alpha.6'))

    def test_scan_targets_require_owned_unique_immutable_digests(self):
        digest = 'a' * 64
        engine = f'ghcr.io/the-vibe-company/quivr@sha256:{digest}'
        plugin = f'ghcr.io/the-vibe-company/quivr-plugin-core.ingest@sha256:{digest}'
        core = f'ghcr.io/the-vibe-company/quivr-core@sha256:{digest}'
        self.assertEqual({'include': [{'image': engine, 'name': 'quivr'},
                                     {'image': plugin, 'name': 'quivr-plugin-core.ingest'}]},
                         image_matrix(engine + '\n' + plugin + '\n', 'The-Vibe-Company/quivr'))
        self.assertEqual(image_matrix(core, 'The-Vibe-Company/quivr')['include'][0]['name'], 'quivr-core')
        for text in ['', engine + '\n' + engine, engine.replace(digest, 'abc'),
                     engine.replace('the-vibe-company', 'other'), engine.replace('@sha256:' + digest, ':latest-alpha')]:
            with self.subTest(text=text), self.assertRaises(ValueError):
                image_matrix(text, 'The-Vibe-Company/quivr')

    def test_scan_policy_accepts_sbom_and_image_sources(self):
        script = scan_image_batch.ROOT / 'scripts/scan_image.sh'
        with TemporaryDirectory() as temp:
            grype = Path(temp) / 'grype'
            grype.write_text("""#!/usr/bin/env bash
printf '%s\\n' "$@" > grype-args
echo '{"matches":[{"artifact":{"name":"sample","version":"1"},"vulnerability":{"severity":"Critical","id":"test-id","fix":{"versions":["2"]}}}]}'
exit 2
""")
            grype.chmod(0o755)
            env = dict(os.environ, PATH=temp + os.pathsep + os.environ['PATH'])
            for source in ('sbom:with spaces/sbom.syft.json', 'registry:example.org/image@sha256:' + 'a' * 64,
                           'docker:local-image:test'):
                with self.subTest(source=source):
                    result = subprocess.run(['bash', script, source], cwd=temp, env=env, capture_output=True, text=True)
                    self.assertEqual(result.returncode, 2, result.stderr)
                    self.assertEqual((Path(temp) / 'grype-args').read_text().splitlines(),
                                     [source, '--only-fixed', '--fail-on', 'critical', '--output', 'json'])
                    self.assertIn('name=sample version=1 id=test-id fix=2', (Path(temp) / 'scan-report.txt').read_text())

    def test_build_cache_scopes_match_release_and_exports_stay_bounded(self):
        for selected, scope in (
            (image('quivr'), 'scan-engine'),
            (image('quivr-core', component='core'), 'scan-core'),
            (image('quivr-web', component='web'), 'scan-web'),
            (image('quivr-plugin-go', plugin='sample-go', target='go-plugin'), 'scan-sample-go'),
            (image('quivr-plugin-ingest', plugin='core-ingest', target='core-ingest'), 'scan-core-ingest'),
            (image('quivr-plugin-embed', plugin='multimodal-embed', target='multimodal-embed'), 'scan-multimodal-embed'),
            (image('quivr-plugin-python', plugin='sample-python', target='python-plugin'), 'scan-sample-python'),
            (image('quivr-postgres', component='postgres'), None),
        ):
            for export_cache in (False, True):
                with self.subTest(image=selected['image'], export_cache=export_cache):
                    command = scan_image_batch.build_command(selected, 'builder', 'tag', 'revision', '/inputs', export_cache)
                    expected = [f'type=gha,scope={scope}'] if scope else []
                    if scope and export_cache:
                        expected.append(f'type=gha,mode=min,scope={scope}')
                    self.assertEqual([arg for arg in command if arg.startswith('type=gha,')], expected)

    def test_pipeline_reports_scan_and_build_failures_in_inventory_order(self):
        build_failed = Event()
        scan_commands = []
        digest = 'a' * 64

        def run(command, **kwargs):
            match command[:3]:
                case ['docker', 'buildx', 'build']:
                    tag = command[command.index('--tag') + 1]
                    if tag == 'localhost:5000/quivr-web:local':
                        build_failed.set()
                        raise subprocess.CalledProcessError(19, command)
                case ['syft', _, '--output']:
                    self.assertEqual(kwargs['env']['SYFT_GOLANG_CAPTURE_SYMBOLS'], 'all')
                    scan_commands.append(command)
                    for output in command[3::2]:
                        Path(output.split('=', 1)[1]).write_text('{}')
                case ['bash', script, source] if script.name == 'scan_image.sh':
                    scan_commands.append(command)
                    if kwargs['cwd'].name == 'quivr':
                        self.assertTrue(build_failed.wait(timeout=2), 'next build did not overlap this scan')
                        raise subprocess.CalledProcessError(2, command)
                case _:
                    scan_commands.append(command)

        def inspect(command):
            return json.dumps([f'{command[-1].removesuffix(":local")}@sha256:{digest}'])

        with TemporaryDirectory() as temp:
            root = Path(temp)
            summary = root / 'summary'
            env = {'SCAN_IMAGES': json.dumps([image('quivr'), image('quivr-web', component='web'),
                                              image('quivr-core', component='core')]),
                   'BUILDX_BUILDER': 'builder', 'REVISION': 'revision', 'RUNNER_TEMP': temp,
                   'EXPORT_SCAN_CACHE': 'false', 'GITHUB_STEP_SUMMARY': str(summary)}
            stdout, stderr = StringIO(), StringIO()
            with (patch.dict(os.environ, env),
                  patch.object(scan_image_batch, 'ROOT', root),
                  patch.object(scan_image_batch, 'MIN_FREE_BYTES', 0),
                  patch.object(scan_image_batch.subprocess, 'run', side_effect=run),
                  patch.object(scan_image_batch.subprocess, 'check_output', side_effect=inspect),
                  redirect_stdout(stdout), redirect_stderr(stderr)):
                self.assertEqual(scan_image_batch.main(), 1)

            rows = [line.split(' | ')[:2] for line in summary.read_text().splitlines()[4:]]
            self.assertEqual(rows, [['| engine', 'Failed'], ['| web', 'Failed'], ['| core', 'Passed']])
            self.assertIn('Failed image scans: engine, web', stderr.getvalue())
            syft = [command for command in scan_commands if command[0] == 'syft']
            evidence = root / '.scratch/image-scans'
            for command, slug in zip(syft, ('quivr', 'quivr-core'), strict=True):
                spdx = evidence / slug / 'sbom.spdx.json'
                native = evidence / slug / 'sbom.syft.json'
                source = f'localhost:5000/{slug}@sha256:{digest}'
                self.assertEqual(command, ['syft', f'registry:{source}', '--output', f'spdx-json={spdx}',
                                           '--output', f'syft-json={native}'])
                self.assertIn(['bash', root / 'scripts/scan_image.sh', f'sbom:{native}'], scan_commands)
                self.assertFalse(spdx.exists())
                self.assertFalse(native.exists())


class ReleaseScanBatchTest(unittest.TestCase):
    digest = 'a' * 64

    def targets(self, *names):
        return [{'image': f'ghcr.io/the-vibe-company/{name}@sha256:{self.digest}', 'name': name}
                for name in names]

    def test_image_targets_ignores_blank_lines_and_keeps_inventory_order(self):
        engine, core = self.targets('quivr', 'quivr-core')
        self.assertEqual(image_targets(engine['image'] + '\n\n' + core['image'] + '\n',
                                       'The-Vibe-Company/quivr'), [engine, core])
        self.assertEqual(image_matrix(engine['image'], 'The-Vibe-Company/quivr'), {'include': [engine]})

    def test_load_targets_accepts_a_matrix_or_a_plain_list(self):
        images = self.targets('quivr')
        self.assertEqual(load_targets({'include': images}), images)
        self.assertEqual(load_targets(images), images)

    def test_scan_images_uses_isolated_directories_and_registry_sources(self):
        images = self.targets('quivr', 'quivr-core')
        calls = []
        core_invoked = Event()
        scan_image = release_scan.scan_image

        def scan(image, output_dir):
            # Force subprocess invocation to differ from inventory order.
            if image['name'] == 'quivr':
                self.assertTrue(core_invoked.wait(timeout=5), 'quivr-core did not invoke its scan')
            return scan_image(image, output_dir)

        def run(command, **kwargs):
            calls.append((command, kwargs))
            (Path(kwargs['cwd']) / 'vulnerabilities.json').write_text('{}')
            core_invoked.set()
            return subprocess.CompletedProcess(command, 0)

        with (TemporaryDirectory() as temp,
              patch.object(release_scan, 'scan_image', side_effect=scan),
              patch.object(release_scan.subprocess, 'run', side_effect=run)):
            evidence = Path(temp) / 'evidence'
            self.assertEqual(scan_images(images, evidence), [])
            self.assertTrue((evidence / 'quivr' / 'vulnerabilities.json').is_file())
            self.assertTrue((evidence / 'quivr-core' / 'vulnerabilities.json').is_file())

        self.assertCountEqual(
            [(command[2], kwargs['cwd']) for command, kwargs in calls],
            [(f'registry:{image["image"]}', evidence / image['name']) for image in images],
        )
        self.assertTrue(all(kwargs['check'] for _, kwargs in calls))

    def test_scan_images_reports_every_failure_in_inventory_order_without_stopping(self):
        images = self.targets('one', 'two', 'three')

        def scan(image, output_dir):
            if image['name'] in {'one', 'three'}:
                raise subprocess.CalledProcessError(2, ['grype', image['image']])

        stderr = StringIO()
        with TemporaryDirectory() as temp, \
                patch.object(release_scan, 'scan_image', side_effect=scan), redirect_stderr(stderr):
            self.assertEqual(scan_images(images, temp), ['one', 'three'])
        self.assertIn('Scan failed for one', stderr.getvalue())
        self.assertIn('Scan failed for three', stderr.getvalue())

    def test_scan_images_runs_four_scans_at_the_same_time(self):
        images = self.targets(*(f'image-{index}' for index in range(4)))
        barrier = Barrier(4)
        lock = Lock()
        active = peak = 0

        def scan(image, output_dir):
            nonlocal active, peak
            with lock:
                active += 1
                peak = max(peak, active)
            try:
                barrier.wait(timeout=5)
            finally:
                with lock:
                    active -= 1

        with TemporaryDirectory() as temp, patch.object(release_scan, 'scan_image', side_effect=scan):
            self.assertEqual(scan_images(images, temp, workers=4), [])
        self.assertEqual(peak, 4)

    def test_scan_images_rejects_an_empty_batch_and_invalid_worker_count(self):
        with TemporaryDirectory() as temp, self.assertRaisesRegex(ValueError, 'empty'):
            scan_images([], temp)
        with TemporaryDirectory() as temp, self.assertRaisesRegex(ValueError, 'positive'):
            scan_images(self.targets('quivr'), temp, workers=0)

    def test_scan_summary_reports_every_image_before_the_failure_list(self):
        images = self.targets('engine', 'web', 'core')
        with TemporaryDirectory() as temp:
            summary = Path(temp) / 'summary.md'
            release_scan.report_summary(images, ['engine', 'web'], summary)
            lines = summary.read_text().splitlines()
        self.assertIn('| engine | Failed |', lines)
        self.assertIn('| web | Failed |', lines)
        self.assertIn('| core | Passed |', lines)
        self.assertEqual(lines[-1], 'Failed images: engine, web')

    def test_scan_mode_writes_the_summary_and_returns_failure(self):
        images = self.targets('engine', 'web')
        stderr, stdout = StringIO(), StringIO()
        with TemporaryDirectory() as temp:
            summary = Path(temp) / 'summary.md'
            with patch.object(release_scan.sys, 'argv',
                              ['release_scan.py', 'scan', '--output-dir', temp, '--workers', '2']), \
                    patch.object(release_scan.sys, 'stdin', StringIO(json.dumps(images))), \
                    patch.object(release_scan, 'scan_images', return_value=['web']) as scan, \
                    patch.dict(os.environ, {'GITHUB_STEP_SUMMARY': str(summary)}), \
                    redirect_stdout(stdout), redirect_stderr(stderr):
                self.assertEqual(release_scan.main(), 1)
            self.assertIn('| web | Failed |', summary.read_text())
        scan.assert_called_once_with(images, Path(temp), 2)
        self.assertIn('Failed image scans: web', stderr.getvalue())
