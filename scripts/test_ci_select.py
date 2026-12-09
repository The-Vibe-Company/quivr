"""Owner of changed-path routing and selected-job completion contracts."""
import io
import json
import os
import re
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import yaml

import ci_select
import scan_image_batch


class Selection(unittest.TestCase):
    def test_release_modal_fixture_and_operator_sql_changes_stay_in_their_lanes(self):
        cases = [
            (['CHANGELOG.md', 'version.txt', '.release-please-manifest.json'], ['guards'], []),
            (['deploy/modal/test_embeddinggemma.py'], ['guards', 'python'], []),
            (['scripts/backfill_record_modality_masks.sql'], ['guards', 'python'], []),
            (['scripts/plugin_x_list_fixtures.py'], ['guards', 'python', 'sdk-go'], ['connectors']),
            (['scripts/plugin_audio_transcribe_fixtures.py'], ['guards', 'python', 'sdk-go'], ['plugins']),
        ]
        for paths, groups, parts in cases:
            with self.subTest(paths=paths):
                selected = ci_select.select(paths)
                self.assertEqual(selected['groups'], groups)
                self.assertEqual(selected['parts'], parts)
                self.assertEqual(selected['images'], [])
                for flag in ci_select.SELECTION_FLAGS:
                    self.assertFalse(selected[flag], flag)

    def test_heavy_checks_and_image_scans_follow_their_inputs(self):
        for path, adapter, single, context, images in [
            ('quivr-search/src/App.tsx', False, False, False, ['web']),
            ('quivr-search/server.mjs', False, False, True, ['web']),
            ('quivr-search/tests/server.test.mjs', False, False, False, []),
            ('deploy/modal/embedding_api.py', False, False, False, ['core', 'cpu-embeddings']),
            ('deploy/railway/postgres.Dockerfile', True, True, True, ['postgres']),
            ('deploy/single-machine/compose.yaml', True, True, False, []),
            ('deploy/compose/compose.yaml', True, True, False, []),
            ('deploy/postgres/init.sql', True, False, True, ['postgres']),
            ('scripts/fixtures/external-postgres.sql', True, False, False, []),
            ('scripts/prepare_record_modality_masks.sql', True, False, False, []),
            ('scripts/record_catalog_modality_sync.sql', True, False, False, []),
            ('scripts/image_context.py', False, False, True, []),
            ('internal/retrieval/retrieval.go', True, False, True, ['', 'core']),
            ('internal/adapters/azureblob/storage_test.go', True, False, True, []),
        ]:
            with self.subTest(path=path):
                selected = ci_select.select([path])
                self.assertEqual(selected['run_adapter_postgres'], adapter)
                self.assertEqual(selected['run_single_machine'], single)
                self.assertEqual(selected['run_image_context'], context)
                self.assertEqual([i.get('component', i['plugin']) for i in selected['images']], images)
        self.assertTrue(ci_select.select(['.github/workflows/verify.yml'])['run_adapter_postgres'])
        self.assertFalse(ci_select.select(['.github/workflows/verify.yml'])['run_single_machine'])
        self.assertTrue(ci_select.select(['Makefile'])['run_adapter_postgres'])

    def test_docs_front_eval_and_plugin_select_only_affected_expensive_lanes(self):
        cases = [
            (['docs-site/guides/search.mdx'], [], [], True),
            (['contracts/http/v0/README.md'], [], [], True),
            (['third_party/README.md'], [], [], True),
            (['conformance/README.md'], [], [], True),
            (['scripts/docs.py'], [], [], True),
            (['scripts/mintlify_site.py'], [], [], True),
            (['scripts/test_ci_select.py'], [], [], False),
            (['scripts/denylist.sha256'], [], [], False),
            (['.agents/skills/example/README.md'], [], [], False),
            (['quivr-search/src/App.tsx'], ['demo'], [], False),
            (['scripts/denylist.py', 'docs/start/contributor.md'], [], [], True),
            (['scripts/eval/campaign.py'], [], ['eval-1', 'eval-2', 'eval-3'], False),
            (['plugins/rss/connector.go'], ['connectors'], ['sdk-go'], False),
        ]
        for paths, parts, extra_groups, site in cases:
            with self.subTest(paths=paths):
                selected = ci_select.select(paths)
                self.assertEqual(selected['parts'], parts)
                self.assertEqual(selected['groups'], ['guards', 'go', 'python', *extra_groups])
                self.assertEqual(selected['site'], site)
                if paths[0].startswith('plugins/'):
                    self.assertEqual([i.get('component', i['plugin']) for i in selected['images']], ['rss', 'core'])
                elif paths[0].startswith('quivr-search/'):
                    self.assertEqual([i['component'] for i in selected['images']], ['web'])
                else:
                    self.assertEqual(selected['images'], [])

    def test_evaluation_dependencies_and_engine_manifest_inputs_are_selected(self):
        for path in ['plugins/jev-rerank/cache.py', 'plugins/core-retrieve/main.go',
                     'plugins/core-ingest/main.go', 'plugins/multimodal-embed/main.go',
                     'migrations/expansion.sql', 'internal/retrieval/retrieval.go']:
            with self.subTest(path=path):
                self.assertTrue({'eval-1', 'eval-2', 'eval-3'} <= set(ci_select.select([path])['groups']))
        self.assertEqual([i.get('component', i['plugin']) for i in ci_select.select(['plugins/rss/quivr-plugin.yaml'])['images']], ['', 'rss', 'core'])
        self.assertEqual([i.get('component', i['plugin']) for i in ci_select.select(['plugins/rss/connector.go'])['images']], ['rss', 'core'])
        self.assertTrue(ci_select.select(['tests/fixtures/runtime.md'])['full'])

    def test_go_retrieval_plugin_outside_evaluation_selects_its_own_lanes(self):
        # plugins/http-rerank is a Go retrieval plugin that scripts/eval only reaches through a
        # user-supplied --retrieval-config pin: sdk-go certifies it, without eval shards or the full stack.
        for path in ['plugins/http-rerank/plugin/retrieval.go', 'plugins/http-rerank/go.sum']:
            with self.subTest(path=path):
                selected = ci_select.select([path])
                self.assertFalse(selected['full'])
                self.assertEqual(selected['groups'], ['guards', 'go', 'python', 'sdk-go'])
                self.assertEqual(selected['parts'], ['plugins'])
                self.assertEqual([i.get('component', i['plugin']) for i in selected['images']], ['http-rerank', 'core'])
                self.assertTrue(selected['vulnerabilities'])
                self.assertFalse(selected['migration-compatibility'])
        manifest = ci_select.select(['plugins/http-rerank/quivr-plugin.yaml'])
        self.assertEqual([i.get('component', i['plugin']) for i in manifest['images']], ['', 'http-rerank', 'core'])

    def test_engine_sources_and_root_go_dependencies_select_engine_and_core_images(self):
        for path in ['internal/retrieval/retrieval.go', 'go.mod', 'go.sum']:
            with self.subTest(path=path):
                selected = ci_select.select([path])
                self.assertEqual(selected['parts'], ['core', 'monitoring', 'plugins', 'connectors', 'demo'])
                self.assertEqual([i.get('component', i['plugin']) for i in selected['images']], ['', 'core'])
                self.assertTrue(selected['vulnerabilities'])
                self.assertFalse(selected['full'])
                if path in {'go.mod', 'go.sum'}:
                    self.assertIn('contracts', selected['groups'])
                    self.assertTrue(selected['migration-compatibility'])

    def test_sdk_sources_select_images_using_that_language(self):
        for path, group, included, excluded in [
            ('sdks/go/go.sum', 'sdk-go', {'rss', 'core-ingest', 'multimodal-embed'}, {'pdf-text', 'jev-rerank'}),
            ('sdks/python/README.md', 'sdk-python', {'pdf-text', 'jev-rerank'}, {'rss', 'core-ingest', 'multimodal-embed'}),
        ]:
            with self.subTest(path=path):
                selected = ci_select.select([path])
                images = {i.get('component', i['plugin']) for i in selected['images']}
                self.assertTrue(included | {'core'} <= images)
                self.assertFalse(images & (excluded | {'', 'web', 'postgres'}))
                self.assertIn(group, selected['groups'])
                self.assertEqual(selected['site'], path.endswith('README.md'))
                self.assertEqual(selected['vulnerabilities'], path.startswith('sdks/go/'))

    def test_go_vulnerabilities_migration_and_part_routing_cover_all_affected_lanes(self):
        # Go SDK, Go plugins, and Go contract files/modules all enable vulnerabilities.
        for path in [
            'sdks/go/quivrplugin/plugin.go',
            'plugins/rss/connector.go',
            'plugins/core-retrieve/main.go',
            'contracts/http/v0/embed.go',
            'contracts/http/v0/checks/go.mod',
            'contracts/http/v0/checks/go.sum',
        ]:
            with self.subTest(vuln_path=path):
                self.assertTrue(ci_select.select([path])['vulnerabilities'])
        # Pure Python plugins and non-Go contract schemas do not trigger Go govulncheck.
        for path in ['plugins/alerts/src/alerts/__init__.py', 'contracts/http/v0/openapi.yaml']:
            with self.subTest(no_vuln_path=path):
                self.assertFalse(ci_select.select([path])['vulnerabilities'])

        # Parts routing for core-retrieve, plugins/alerts, internal/monitoring, internal/connectors.
        self.assertEqual(ci_select.select(['plugins/core-retrieve/main.go'])['parts'],
                         ['core', 'monitoring', 'plugins', 'connectors', 'demo'])
        self.assertEqual(ci_select.select(['plugins/alerts/src/alerts/__init__.py'])['parts'],
                         ['monitoring', 'plugins', 'demo'])
        self.assertEqual(ci_select.select(['internal/monitoring/rule.go'])['parts'],
                         ['monitoring', 'plugins', 'demo'])
        self.assertEqual(ci_select.select(['internal/connectors/sync.go'])['parts'],
                         ['connectors', 'demo'])

        # Migration compatibility covers postgres adapter, app wiring, secretinput, and cmd/quivr.
        for path in [
            'internal/adapters/postgres/store.go',
            'internal/app/run.go',
            'internal/secretinput/secret.go',
            'cmd/quivr/main.go',
        ]:
            with self.subTest(migration_path=path):
                self.assertTrue(ci_select.select([path])['migration-compatibility'])
        self.assertFalse(ci_select.select(['internal/retrieval/retrieval.go'])['migration-compatibility'])

    def test_shared_inputs_and_missing_diff_fail_closed(self):
        for paths in [None, ['scripts/local.py'], ['scripts/prepare_tokenizer.py'],
                      ['tools/cosign/go.sum'], ['.github/workflows/verify.yml'],
                      ['unclassified/README.md'], ['plugins/new-plugin/main.go']]:
            with self.subTest(paths=paths):
                selected = ci_select.select(paths)
                self.assertTrue(selected['full'])
                self.assertTrue(selected['site'])
                self.assertTrue(selected['migration-compatibility'])
                self.assertTrue(selected['vulnerabilities'])
                self.assertIn('eval-3', selected['groups'])
                self.assertIn('postgres', {image.get('component') for image in selected['images']})

    def test_git_diff_covers_deleted_and_both_rename_paths_and_missing_base(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            def git(*args):
                return subprocess.check_output(['git', *args], cwd=root, text=True).strip()
            git('init', '-q')
            git('config', 'user.email', 'fixture@example.invalid')
            git('config', 'user.name', 'Fixture')
            git('config', 'commit.gpgsign', 'false')
            (root / 'old.txt').write_text('retained\n')
            (root / 'deleted.txt').write_text('removed\n')
            git('add', '.')
            git('commit', '-qm', 'fixture baseline')
            base = git('rev-parse', 'HEAD')
            git('mv', 'old.txt', 'new.txt')
            git('rm', 'deleted.txt')
            git('commit', '-qm', 'fixture changed')
            self.assertEqual(set(ci_select.changed_paths(base, 'HEAD', root)), {'old.txt', 'new.txt', 'deleted.txt'})
            self.assertIsNone(ci_select.changed_paths('missing-base', 'HEAD', root))

    def test_stdlib_cli_selects_full_matrix_for_main_label_and_release(self):
        for event in [{'event_name': 'push'}, {'event_name': 'workflow_call'},
                      {'event_name': 'workflow_dispatch'},
                      {'event_name': 'release'},
                      {'event_name': 'pull_request', 'pull_request': {'labels': [{'name': 'ci-full'}]}}]:
            with self.subTest(event=event), tempfile.TemporaryDirectory() as folder:
                event_file = Path(folder) / 'event.json'
                event_file.write_text(json.dumps(event))
                output = Path(folder) / 'outputs'
                result = subprocess.run([sys.executable, '-ES', str(ci_select.ROOT / 'scripts/ci_select.py')],
                                        env={**os.environ, 'GITHUB_EVENT_NAME': event['event_name'],
                                             'GITHUB_EVENT_PATH': str(event_file), 'GITHUB_OUTPUT': str(output)},
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                values = dict(line.split('=', 1) for line in output.read_text().splitlines())
                self.assertEqual(json.loads(values['parts'])['part'], ['core', 'monitoring', 'plugins', 'connectors', 'demo'])
                for flag in ci_select.SELECTION_FLAGS:
                    self.assertEqual(values[flag], 'true', flag)
                batches = json.loads(values['image-batches'])['include']
                sizes = [len(batch['images']) for batch in batches]
                self.assertEqual(sorted(sizes), [6, 6, 6, 7])
                self.assertCountEqual([image for batch in batches for image in batch['images']], ci_select.catalog()[2])
                for batch in batches:
                    self.assertEqual(batch['cached_inputs'], any(image['cached_inputs'] for image in batch['images']))

    def test_scoped_pr_puts_one_or_two_images_in_one_batch(self):
        for path, expected, cached in [
            ('quivr-search/src/App.tsx', ['web'], False),
            ('plugins/rss/connector.go', ['rss', 'core'], True),
        ]:
            with self.subTest(path=path), tempfile.TemporaryDirectory() as folder:
                output = Path(folder) / 'outputs'
                env = {'GITHUB_EVENT_NAME': 'pull_request', 'GITHUB_OUTPUT': str(output)}
                with mock.patch.dict(os.environ, env, clear=True), \
                        mock.patch.object(ci_select, 'changed_paths', return_value=[path]), \
                        mock.patch('sys.argv', ['ci_select.py']), mock.patch('sys.stdout'):
                    self.assertEqual(ci_select.main(), 0)
                values = dict(line.split('=', 1) for line in output.read_text().splitlines())
                self.assertEqual(values['has-images'], 'true')
                self.assertEqual(values['has-release-inputs'], str(cached).lower())
                batch, = json.loads(values['image-batches'])['include']
                self.assertCountEqual([image.get('component', image['plugin']) for image in batch['images']], expected)
                self.assertEqual(batch['cached_inputs'], cached)

    def test_single_machine_gets_release_inputs_without_scans(self):
        with tempfile.TemporaryDirectory() as folder:
            output = Path(folder) / 'outputs'
            env = {**os.environ, 'GITHUB_EVENT_NAME': 'pull_request', 'GITHUB_OUTPUT': str(output)}
            env.pop('GITHUB_EVENT_PATH', None)
            with mock.patch.dict(os.environ, env, clear=True), \
                    mock.patch.object(ci_select, 'changed_paths', return_value=['deploy/compose/compose.yaml']), \
                    mock.patch('sys.argv', ['ci_select.py']), mock.patch('sys.stdout'):
                self.assertEqual(ci_select.main(), 0)
            values = dict(line.split('=', 1) for line in output.read_text().splitlines())
            self.assertEqual(values['run_single_machine'], 'true')
            self.assertEqual(values['has-release-inputs'], 'true')
            self.assertEqual(values['has-images'], 'false')


class Aggregation(unittest.TestCase):
    def test_only_explicitly_irrelevant_skips_pass(self):
        selection = {'part': False, 'site': True}
        self.assertTrue(ci_select.complete(selection, {'paths-filter': 'success', 'part': 'skipped', 'site': 'success'}))
        for job, result in [('paths-filter', 'failure'), ('part', 'failure'), ('site', 'skipped'),
                            ('site', 'cancelled'), ('site', 'failure')]:
            with self.subTest(job=job, result=result):
                results = {'paths-filter': 'success', 'part': 'skipped', 'site': 'success', job: result}
                self.assertFalse(ci_select.complete(selection, results))
        self.assertFalse(ci_select.complete(selection, {'paths-filter': 'success', 'part': 'skipped'}))
        flags = ['has-parts', 'has-images', 'has-release-inputs', *ci_select.SELECTION_FLAGS]
        needs = {'paths-filter': {'result': 'success', 'outputs': {key: 'false' for key in flags}},
                 'check': {'result': 'success'},
                 **{key: {'result': 'skipped'} for key in ['adapter-postgres', 'part', 'site', 'migration-compatibility',
                                                         'vulnerabilities', 'image-inventory', 'image-vulnerabilities', 'release-inputs', 'single-machine']}}
        for value, expected in [('false', 0), ('true', 1), ('invalid', 1), (None, 1)]:
            with self.subTest(output=value):
                needs['paths-filter']['outputs']['has-images'] = value
                result = subprocess.run(['python3', str(ci_select.ROOT / 'scripts/ci_select.py'), '--aggregate', 'verify'],
                                        env={**os.environ, 'CI_NEEDS': json.dumps(needs)}, capture_output=True)
                self.assertEqual(result.returncode, expected)
        needs['paths-filter']['outputs']['has-images'] = 'false'
        for flag, job in [('run_single_machine', 'single-machine'), ('run_adapter_postgres', 'adapter-postgres'),
                          ('has-release-inputs', 'release-inputs'), ('vulnerabilities', 'vulnerabilities'),
                          ('has-images', 'image-vulnerabilities')]:
            needs['paths-filter']['outputs'][flag] = 'true'
            if flag == 'has-images':
                needs['image-inventory']['result'] = 'success'
            for state, expected in [('skipped', 1), ('failure', 1), ('cancelled', 1), ('success', 0)]:
                with self.subTest(selected=job, state=state):
                    needs[job]['result'] = state
                    result = subprocess.run(['python3', str(ci_select.ROOT / 'scripts/ci_select.py'),
                                             '--aggregate', 'verify'],
                                            env={**os.environ, 'CI_NEEDS': json.dumps(needs)}, capture_output=True)
                    self.assertEqual(result.returncode, expected)
            needs['paths-filter']['outputs'][flag] = 'false'
            needs[job]['result'] = 'skipped'


class ImageBatch(unittest.TestCase):
    def test_grype_failure_keeps_image_evidence_and_checks_later_images(self):
        images = [image for image in ci_select.catalog()[2] if image.get('component') in {'web', 'postgres'}]
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            summary = root / 'summary'
            env = {'SCAN_IMAGES': json.dumps(images), 'BUILDX_BUILDER': 'builder', 'REVISION': 'sha',
                   'RUNNER_TEMP': folder, 'EXPORT_SCAN_CACHE': 'false', 'GITHUB_STEP_SUMMARY': str(summary)}
            attestations = []
            removed = []

            def docker_inspect(command):
                return json.dumps([command[-1].removesuffix(':local') + '@sha256:' + 'a' * 64]).encode()

            def run(command, **kwargs):
                if command[:3] == ['docker', 'image', 'rm']:
                    removed.append(command[-1])
                if command[0] == 'bash' and command[1].name == 'scan_image.sh' and kwargs['cwd'].name == 'quivr-web':
                    (kwargs['cwd'] / 'scan-report.txt').write_text('Critical fixed findings')
                    raise subprocess.CalledProcessError(1, command)
                if command[0] == 'timeout' and 'bash' in command:
                    attestations.append(command[5])

            with mock.patch.dict(os.environ, env, clear=True), mock.patch.object(scan_image_batch, 'ROOT', root), \
                    mock.patch.object(subprocess, 'run', side_effect=run), \
                    mock.patch.object(subprocess, 'check_output', side_effect=docker_inspect), \
                    mock.patch('sys.stdout', new_callable=io.StringIO) as log, mock.patch('sys.stderr'):
                self.assertEqual(scan_image_batch.main(), 1)
            self.assertIn('Scan failed for web', log.getvalue())
            self.assertIn('| web | Failed |', summary.read_text())
            self.assertIn('| postgres | Passed |', summary.read_text())
            self.assertTrue((root / '.scratch/image-scans/quivr-web/scan-report.txt').is_file())
            self.assertEqual(attestations, ['localhost:5000/quivr-postgres@sha256:' + 'a' * 64])
            self.assertEqual(removed, ['localhost:5000/quivr-web:local', 'localhost:5000/quivr-postgres:local'])


class Workflow(unittest.TestCase):
    def test_image_scans_use_their_producer_output_on_reruns(self):
        prefixes = set()
        for file, producer, consumer in [
            ('verify.yml', 'image-inventory', 'image-vulnerabilities'),
            ('release-images.yml', 'prepare', 'build'),
        ]:
            with self.subTest(file=file):
                jobs = yaml.safe_load((ci_select.ROOT / '.github/workflows' / file).read_text())['jobs']
                build = next(s for s in jobs[producer]['steps'] if s.get('uses') == './.github/actions/grype-database')
                self.assertEqual(jobs[producer]['outputs']['artifact-id'], '${{ steps.' + build['id'] + '.outputs.artifact-id }}')
                prefixes.add(build['with']['artifact-prefix'])
                restore = next(s for s in jobs[consumer]['steps'] if s.get('uses') == './.github/actions/grype-database-restore')
                self.assertIn(producer, jobs[consumer]['needs'])
                # A failed-only rerun retains the successful producer's job outputs.
                self.assertEqual(restore['with']['artifact-id'], '${{ needs.' + producer + '.outputs.artifact-id }}')
                self.assertIs(jobs[consumer]['env']['GRYPE_DB_VALIDATE_AGE'], True)
        self.assertEqual(len(prefixes), 2, 'release publishing and verification share a workflow run')

    def test_metadata_events_cannot_emit_verification_check_names(self):
        workflow = yaml.safe_load((ci_select.ROOT / '.github/workflows/verify.yml').read_text())
        self.assertEqual(set(workflow['on']['pull_request']['types']),
                         {'opened', 'synchronize', 'reopened'})
        required_names = {job.get('name', name) for name, job in workflow['jobs'].items()}
        metadata = yaml.safe_load((ci_select.ROOT / '.github/workflows/verify-metadata.yml').read_text())
        self.assertEqual(set(metadata['on']['pull_request']['types']), {'labeled', 'unlabeled', 'edited'})
        for name, job in metadata['jobs'].items():
            emitted = job.get('name', name)
            self.assertNotIn('${{', emitted, 'metadata check names must be fixed')
            for required in required_names:
                pattern = '.*'.join(re.escape(part) for part in re.split(r'\$\{\{.*?\}\}', required))
                self.assertNotRegex(emitted, '^' + pattern + '$')
            self.assertNotIn('uses', job, 'metadata must dispatch, not call verification jobs inline')

        def evaluate(value, context, condition=False):
            def expression(match):
                def reference(match):
                    current = context
                    for key in match.group().split('.'):
                        current = current.get(key, '') if isinstance(current, dict) else ''
                    return repr(current)
                source = re.sub(r'\b(?:github|inputs|needs|matrix)\.[\w.-]+', reference, match.group(1))
                return eval('(' + source.replace('&&', ' and ').replace('||', ' or ') + ')',
                            {'__builtins__': {}, 'format': lambda template, *args: template.format(*args)})
            if condition and not value.strip().startswith('${{'):
                value = '${{ ' + value + ' }}'
            if value.strip().startswith('${{') and value.strip().endswith('}}'):
                return expression(re.fullmatch(r'\s*\$\{\{(.*?)\}\}\s*', value, re.S))
            return re.sub(r'\$\{\{(.*?)\}\}', lambda match: str(expression(match)), value, flags=re.S)

        cases = [(action, {'label': {'name': label}}, label == 'ci-full')
                 for action in ['labeled', 'unlabeled'] for label in ['ci-full', 'ready-to-merge']]
        cases += [('edited', {'changes': changes}, relevant) for changes, relevant in [
            ({'base': {'ref': {'from': 'main'}}}, True),
            ({'body': {'from': 'old description'}}, False),
            ({'title': {'from': 'old title'}}, False), ({}, False),
        ]]
        for action, fields, relevant in cases:
            with self.subTest(action=action, fields=fields):
                context = {'github': {'event': {'action': action, **fields}}}
                self.assertEqual(evaluate(metadata['jobs']['request-verification']['if'], context, True), relevant)
        for event, inputs, pr_number, expected, cancel in [
            ('pull_request', {}, 42, 'verify-42', True),
            ('pull_request', {}, 43, 'verify-43', True),
            ('workflow_dispatch', {}, '', 'verify-12', False),
            ('push', {}, '', 'verify-refs/heads/main', True),
            ('release', {'ref': 'release-ref'}, '', 'verify-release-ref', False),
        ]:
            with self.subTest(event=event, inputs=inputs):
                context = {'github': {'event_name': event, 'ref': 'refs/heads/main', 'run_id': 12,
                                     'event': {'pull_request': {'number': pr_number}}}, 'inputs': inputs}
                self.assertEqual(evaluate(workflow['concurrency']['group'], context), expected)
                self.assertEqual(evaluate(workflow['concurrency']['cancel-in-progress'], context), cancel)
        checkout_ref = workflow['jobs']['paths-filter']['steps'][0]['with']['ref']
        for event, attempt, inputs, expected in [
            ('pull_request', 1, {}, 'original-merge'),
            ('pull_request', 2, {}, 'refs/pull/42/merge'),
            ('workflow_call', 2, {'ref': 'release-sha'}, 'release-sha'),
            ('workflow_dispatch', 1, {}, 'original-merge'),
        ]:
            with self.subTest(checkout_event=event, attempt=attempt):
                context = {'github': {'event_name': event, 'run_attempt': attempt, 'sha': 'original-merge',
                                     'event': {'pull_request': {'number': 42}}}, 'inputs': inputs}
                self.assertEqual(evaluate(checkout_ref, context), expected)

        scan = next(step for step in workflow['jobs']['image-vulnerabilities']['steps']
                    if step.get('name') == 'Build, scan and attest each image')
        images = {image.get('component', image['plugin']): image for image in ci_select.catalog()[2]}
        for event, ref, exports in [
            ('push', 'refs/heads/main', True),
            ('push', 'refs/heads/topic', False),
            ('pull_request', 'refs/pull/42/merge', False),
            ('release', 'refs/tags/v2.0.0', False),
            ('workflow_dispatch', 'refs/heads/main', False),
        ]:
            context = {'github': {'event_name': event, 'ref': ref}}
            export_cache = evaluate(scan['env']['EXPORT_SCAN_CACHE'], context)
            self.assertEqual(export_cache, exports)
            for name, image in images.items():
                with self.subTest(cache_event=event, ref=ref, image=name):
                    command = scan_image_batch.build_command(image, 'builder', 'local', 'sha', '/inputs', export_cache)
                    scope = image['plugin'] or {'': 'engine', 'core': 'core', 'web': 'web'}.get(name)
                    for flag, expected in [
                        ('--cache-from', f'type=gha,scope=scan-{scope}' if scope else None),
                        ('--cache-to', f'type=gha,mode=min,scope=scan-{scope}' if exports and scope else None),
                    ]:
                        self.assertEqual(command.count(flag), int(expected is not None))
                        if expected is not None:
                            self.assertEqual(command[command.index(flag) + 1], expected)

        migration_command = next(step['run'] for step in workflow['jobs']['migration-compatibility']['steps']
                                 if step.get('run', '').startswith('make migration-compatibility'))
        for base, before, expected in [('current-base', 'push-before', 'current-base'),
                                       ('', 'push-before', 'push-before'), ('', '', 'HEAD^')]:
            with self.subTest(migration_base=base, before=before):
                context = {'needs': {'paths-filter': {'outputs': {'base': base}}},
                           'github': {'event': {'before': before, 'pull_request': {'base': {'sha': 'stale-base'}}}}}
                self.assertEqual(evaluate(migration_command, context),
                                 f"make migration-compatibility args='--base {expected}'")

    def test_metadata_reruns_only_current_head_pull_request_verification(self):
        metadata = yaml.safe_load((ci_select.ROOT / '.github/workflows/verify-metadata.yml').read_text())
        job = metadata['jobs']['request-verification']
        # GitHub may spend five minutes forcibly canceling the prior run.
        self.assertGreater(job['timeout-minutes'], 5)
        self.assertFalse(any('uses' in step for step in job['steps']))
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            gh = root / 'gh'
            gh.write_text('\n'.join([
                '#!/usr/bin/env python3', 'import json, os, pathlib, sys',
                'args = sys.argv[1:]',
                'with open(os.environ["CALLS"], "a") as log: log.write(json.dumps(args) + "\\n")',
                'if args == ["api", "repos/example/repo/pulls/7"]:',
                '    print(pathlib.Path(os.environ["FIXTURE_PR"]).read_text())',
                'elif args == ["api", "repos/example/repo/actions/workflows/verify.yml/runs?event=pull_request&head_sha=head-sha&per_page=100"]:',
                '    print(pathlib.Path(os.environ["FIXTURE_RUNS"]).read_text())',
                'else:',
                '    assert args in [["run", "cancel", "21", "--repo", "example/repo"], ["run", "watch", "21", "--interval", "1", "--repo", "example/repo"],',
                '                    ["api", "--method", "POST", "repos/example/repo/actions/runs/21/rerun"]], args',
            ]) + '\n')
            gh.chmod(0o755)
            pr, runs, calls = root / 'pr.json', root / 'runs-response.json', root / 'calls.jsonl'
            def invoke():
                calls.write_text('')
                return subprocess.run(['bash', '-e', '-o', 'pipefail', '-c', job['steps'][0]['run']],
                                      capture_output=True, text=True,
                                      env={**os.environ, 'PATH': str(root) + os.pathsep + os.environ['PATH'],
                                           'GITHUB_REPOSITORY': 'example/repo', 'PR_NUMBER': '7',
                                           'RUNNER_TEMP': str(root), 'FIXTURE_PR': str(pr),
                                           'FIXTURE_RUNS': str(runs), 'CALLS': str(calls)})
            pr.write_text(json.dumps({'number': 7, 'state': 'open', 'head': {'sha': 'head-sha',
                                      'repo': {'full_name': 'example/repo'}}}))
            for status in ['completed', 'in_progress', 'queued']:
                with self.subTest(status=status):
                    runs.write_text(json.dumps({'workflow_runs': [
                        {'id': 25, 'event': 'workflow_dispatch', 'head_sha': 'head-sha', 'status': 'completed', 'pull_requests': [{'number': 7}]},
                        {'id': 24, 'event': 'pull_request', 'head_sha': 'stale-head', 'status': 'completed', 'pull_requests': [{'number': 7}]},
                        {'id': 23, 'event': 'pull_request', 'head_sha': 'head-sha', 'status': 'completed', 'pull_requests': [{'number': 8}]},
                        {'id': 21, 'event': 'pull_request', 'head_sha': 'head-sha', 'status': status, 'pull_requests': [{'number': 7}]},
                        {'id': 20, 'event': 'pull_request', 'head_sha': 'head-sha', 'status': 'completed', 'pull_requests': [{'number': 7}]},
                    ]}))
                    result = invoke()
                    self.assertEqual(result.returncode, 0, result.stderr)
                    emitted = [json.loads(line) for line in calls.read_text().splitlines()]
                    expected = [['api', 'repos/example/repo/pulls/7'],
                                ['api', 'repos/example/repo/actions/workflows/verify.yml/runs?event=pull_request&head_sha=head-sha&per_page=100']]
                    if status != 'completed':
                        expected += [['run', 'cancel', '21', '--repo', 'example/repo'], ['run', 'watch', '21', '--interval', '1', '--repo', 'example/repo']]
                    expected += [['api', '--method', 'POST', 'repos/example/repo/actions/runs/21/rerun']]
                    self.assertEqual(emitted, expected)
            runs.write_text(json.dumps({'workflow_runs': []}))
            self.assertNotEqual(invoke().returncode, 0)
            self.assertFalse(any('POST' in json.loads(line) for line in calls.read_text().splitlines()))
            pr.write_text(json.dumps({'number': 7, 'state': 'closed'}))
            self.assertEqual(invoke().returncode, 0)
            self.assertEqual(len(calls.read_text().splitlines()), 1)

    def test_rerun_checks_bind_current_merge_to_original_pr_head(self):
        workflow = yaml.safe_load((ci_select.ROOT / '.github/workflows/verify.yml').read_text())
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            def git(*args):
                return subprocess.check_output(['git', *args], cwd=root, text=True).strip()
            git('init', '-q', '--initial-branch=base')
            git('config', 'user.email', 'fixture@example.invalid')
            git('config', 'user.name', 'Fixture')
            git('config', 'commit.gpgsign', 'false')
            (root / 'base.txt').write_text('base\n')
            git('add', 'base.txt')
            git('commit', '-qm', 'fixture base')
            git('switch', '-qc', 'feature')
            (root / 'CHANGELOG.md').write_text('release notes\n')
            git('add', 'CHANGELOG.md')
            git('commit', '-qm', 'fixture head')
            head = git('rev-parse', 'HEAD')
            git('switch', '-q', 'base')
            (root / 'base.txt').write_text('advanced base\n')
            git('commit', '-qam', 'fixture advanced base')
            base = git('rev-parse', 'HEAD')
            git('merge', '--no-edit', 'feature')
            merge = git('rev-parse', 'HEAD')
            checkout = root / 'checkout'
            git('clone', '-q', '--depth', '2', root.as_uri(), str(checkout))
            resolver = next(step for step in workflow['jobs']['paths-filter']['steps'] if step.get('id') == 'resolve')
            for target, expected in [(head, 0), (base, 1)]:
                with self.subTest(target=target):
                    output = root / 'output'
                    output.write_text('')
                    result = subprocess.run(['bash', '-e', '-c', resolver['run']], cwd=checkout,
                                            env={**os.environ, 'PR_HEAD': target, 'EVENT_NAME': 'pull_request',
                                                 'RUN_ATTEMPT': '2', 'GITHUB_OUTPUT': str(output)}, capture_output=True)
                    self.assertEqual(result.returncode, expected)
                    self.assertEqual(output.read_text(), f'base={base}\nref={merge}\n' if expected == 0 else '')
            event = Path(folder) / 'event.json'
            env = {'GITHUB_EVENT_NAME': 'pull_request', 'GITHUB_RUN_ATTEMPT': '2',
                   'GITHUB_EVENT_PATH': str(event), 'CI_DIFF_BASE': base}
            diff = ci_select.changed_paths
            for original, current, full in [([], '', False), ([], 'true', True),
                                            ([{'name': 'ci-full'}], 'false', False)]:
                with self.subTest(original=original, current=current):
                    event.write_text(json.dumps({'pull_request': {'base': {'sha': 'stale-base'},
                                                                  'head': {'sha': head}, 'labels': original}}))
                    with mock.patch.dict(os.environ, {**env, 'CI_FULL_LABEL': current}, clear=True), \
                            mock.patch('sys.argv', ['ci_select.py']), mock.patch('sys.stdout', new_callable=io.StringIO) as stdout, \
                            mock.patch.object(ci_select, 'changed_paths', side_effect=lambda base, head: diff(base, head, checkout)):
                        self.assertEqual(ci_select.main(), 0)
                    selected = json.loads(stdout.getvalue())
                    self.assertEqual(selected['full'], full)
                    groups, _, images = ci_select.catalog()
                    self.assertEqual(selected['groups'], groups if full else ['guards'])
                    self.assertEqual(selected['images'], images if full else [])
            filter_job = workflow['jobs']['paths-filter']
            select_step = next(step for step in filter_job['steps'] if step.get('id') == 'select')
            self.assertEqual(select_step['env']['CI_DIFF_BASE'], '${{ steps.resolve.outputs.base }}')
            self.assertEqual(select_step['env']['CI_FULL_LABEL'], '${{ steps.labels.outputs.full }}')
            for job, flag in [('adapter-postgres', 'run_adapter_postgres'), ('single-machine', 'run_single_machine')]:
                self.assertIn('paths-filter', workflow['jobs'][job]['needs'])
                self.assertEqual(workflow['jobs'][job]['if'], f"needs.paths-filter.outputs.{flag} == 'true'")
            for name, job in workflow['jobs'].items():
                if name == 'paths-filter':
                    continue
                if job.get('uses'):
                    self.assertEqual(job['with']['ref'], '${{ needs.paths-filter.outputs.ref || inputs.ref || github.sha }}')
                    child = yaml.safe_load((ci_select.ROOT / job['uses'].removeprefix('./')).read_text())
                    for child_job in child['jobs'].values():
                        for step in child_job['steps']:
                            if step.get('uses', '').startswith('actions/checkout@'):
                                self.assertEqual(step['with']['ref'], '${{ inputs.ref }}')
                    continue
                for step in job['steps']:
                    if step.get('uses', '').startswith('actions/checkout@'):
                        self.assertEqual(step['with']['ref'], '${{ needs.paths-filter.outputs.ref || inputs.ref || github.sha }}')

    def test_artifact_overwrite_digest_mismatch_and_image_scan_revision(self):
        expected_ref = '${{ needs.paths-filter.outputs.ref || inputs.ref || github.sha }}'
        verify = yaml.safe_load((ci_select.ROOT / '.github/workflows/verify.yml').read_text())
        release = yaml.safe_load((ci_select.ROOT / '.github/workflows/release-images.yml').read_text())
        single = yaml.safe_load((ci_select.ROOT / '.github/workflows/verify-single-machine.yml').read_text())

        # Every failure-* upload in verify.yml allows rerun overwrites.
        verify_uploads = [
            step for job in verify['jobs'].values() for step in job.get('steps', [])
            if step.get('uses', '').startswith('actions/upload-artifact@')
            and str(step.get('with', {}).get('name', '')).startswith('failure-')
        ]
        self.assertGreaterEqual(len(verify_uploads), 6)
        for step in verify_uploads:
            self.assertIs(step['with'].get('overwrite'), True, step['with']['name'])

        # Every sbom-*/image-* upload in release-images.yml allows rerun overwrites.
        release_uploads = [
            step for job in release['jobs'].values() for step in job.get('steps', [])
            if step.get('uses', '').startswith('actions/upload-artifact@')
            and str(step.get('with', {}).get('name', '')).startswith(('sbom-', 'image-'))
        ]
        self.assertEqual(len(release_uploads), 2)
        for step in release_uploads:
            self.assertIs(step['with'].get('overwrite'), True, step['with']['name'])

        # Artifact downloads in release-images.yml and verify-single-machine.yml fail on digest mismatch.
        for name, wf, expected_count in [('release-images.yml', release, 2), ('verify-single-machine.yml', single, 1)]:
            downloads = [
                step for job in wf['jobs'].values() for step in job.get('steps', [])
                if step.get('uses', '').startswith('actions/download-artifact@')
            ]
            self.assertEqual(len(downloads), expected_count, name)
            for step in downloads:
                self.assertEqual(step['with'].get('digest-mismatch'), 'error', name)

        # image-vulnerabilities uses the resolved checkout ref for REVISION build-arg, OCI label, and smoke check.
        scan_steps = verify['jobs']['image-vulnerabilities']['steps']
        scan = next(s for s in scan_steps if s.get('name') == 'Build, scan and attest each image')
        self.assertEqual(scan['env']['REVISION'], expected_ref)

        # Publish advances the rolling `stable` branch only for the newest stable release, fast-forward only.
        publish_steps = release['jobs']['publish']['steps']
        advance = next(s for s in publish_steps if 'Advance the rolling tag' in s.get('name', ''))
        script = advance['run']
        expected_block = '\n'.join([
            'if [ "$newest" = "$RELEASE_TAG" ]; then',
            '  while IFS= read -r image; do',
            '    docker buildx imagetools create --prefer-index=false --tag "${image%@*}:$alias" "$image"',
            '  done < images.txt',
            '  if [ "$alias" = "latest" ]; then',
            '    if current=$(gh api "repos/$GITHUB_REPOSITORY/git/ref/heads/stable" --jq .object.sha 2>stable.err); then',
            '      if [ "$current" != "$REVISION" ]; then',
            '        gh api --method PATCH "repos/$GITHUB_REPOSITORY/git/refs/heads/stable" -f sha="$REVISION" -F force=false',
            '      fi',
            '    elif grep -q \'HTTP 404\' stable.err; then',
            '      gh api --method POST "repos/$GITHUB_REPOSITORY/git/refs" -f ref="refs/heads/stable" -f sha="$REVISION"',
            '    else',
            '      cat stable.err >&2',
            '      exit 1',
            '    fi',
            '  fi',
            'fi',
        ])
        self.assertIn(expected_block, script)


if __name__ == '__main__':
    unittest.main()
