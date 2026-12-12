"""Timing summaries: the numbers the query-vector cache decision reads (THE-873)."""
import contextlib
import io
import importlib.util
import json
import pathlib
import tempfile
import types
import unittest
from unittest import mock

import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1]))
from api_contract import check_response, checked_fake

import jev
import run
import scoring
import trec


def timing(encoding, elapsed):
    return {'client_ms': elapsed + 2.0, 'elapsed_ms': elapsed, 'query_encoding_ms': encoding, 'index_query_ms': 1, 'hydration_ms': 1, 'plugin_rounds_ms': 1}


class DocumentParts(unittest.TestCase):
    def test_submit_only_available_text_without_changing_roles_or_offsets(self):
        for title, body, expected in (
                ('A heading', '', [('title', 'A heading')]),
                ('', '  A line', [('body', '  A line')]),
                ('A heading', 'A line', [('title', 'A heading'), ('body', 'A line')])):
            with self.subTest(title=title, body=body):
                command = run.command('corpus', 'sample', 'doc', {'title': title, 'text': body})
                parts = command['content']['parts']
                self.assertEqual([(p['role'], p['content']['text']) for p in parts], expected)
        with self.assertRaisesRegex(trec.SetError, 'row-42'):
            run.command('corpus', 'sample', 'row-42', {'title': '', 'text': '   '})


class DatasetCLI(unittest.TestCase):
    def test_ci_previews_the_licence_tiers_without_preparing_data(self):
        # CLI admission has its own owner; prepare owns restriction and conversion.
        for restricted in (False, True):
            args = ['eval', '--list-sets'] + (['--include-restricted'] if restricted else [])
            output = io.StringIO()
            with self.subTest(restricted=restricted), \
                 mock.patch('sys.argv', args), \
                 mock.patch.dict('os.environ', {'CI': 'true'}), \
                 mock.patch.object(run.public_sets, 'prepare') as prepare, \
                 contextlib.redirect_stdout(output):
                run.main()
            prepare.assert_not_called()
            registry = json.loads(output.getvalue())
            if restricted:
                self.assertFalse(registry['nfcorpus']['promotion_eligible'])
            else:
                self.assertTrue(all(spec['tier'] == 'default' for spec in registry.values()))


    def test_corpus_config_and_reuse_with_selected_plugins_and_judgment_sidecars(self):
        profiles = {
            'core.retrieve/default': ['default'],
            'example.retrieve/default': [],
            'example.retrieve/deep': ['deep'],
            'other.retrieve/deep': [],
        }
        requests = []
        coverage_checks = 0
        extra_record = False

        def call(client, method, path, body=None, **kwargs):
            nonlocal coverage_checks
            requests.append((method, path, body))
            if path == '/v0/corpora/existing/vector-spaces':
                coverage_checks += 1
                ready = coverage_checks > 1
                return 200, {'items': [{'role': 'served', 'query_modalities': ['text'],
                                       'coverage': {'segments': 2 if ready else 1, 'total_segments': 2,
                                                    'versions_covered': 2 if ready else 1}}]}
            if path == '/v0/search/profiles':
                return 200, {'items': [
                    {'name': name.split('/')[1], 'full_name': name, 'aliases': aliases,
                     'provider': {'plugin_id': name.split('/')[0]}}
                    for name, aliases in profiles.items()]}
            if path == '/v0/corpora':
                return 201, {'corpus_id': 'existing'}
            if path == '/v0/records/batch':
                return 200, {'items': [{'receipt': {'receipt_id': 'receipt'}} for _ in body['items']]}
            if path.startswith('/v0/changes?'):
                return 200, {'next_cursor': 'cursor', 'has_more': False, 'items': [
                    {'type': 'record.enrichment_available', 'resource': {'id': record}} for record in ('r1', 'r2')]}
            if path.startswith('/v0/records?'):
                if 'page_cursor=' not in path:
                    return 200, {'items': [{'record_id': 'r1', 'source': {'record_key': 'd1'}}],
                                 'next_page_cursor': 'second/page'}
                self.assertIn('page_cursor=second%2Fpage', path)
                records = [{'record_id': 'r2', 'source': {'record_key': 'd2'}}]
                if extra_record:
                    records.append({'record_id': 'r3', 'source': {'record_key': 'foreign'}})
                return 200, {'items': records}
            self.assertEqual((method, path), ('POST', '/v0/search'))
            self.assertEqual(body['corpus_ids'], ['existing'])
            if body['profile'] == 'example.retrieve/deep' and body['limit'] == 1 and body['mode'] == 'lexical':
                return 422, {'code': 'unsupported_mode'}
            return 200, {'retrieval_profile': {'version': body['profile']},
                         'items': [{'record_id': 'r2'}, {'record_id': 'r1'}]}

        with tempfile.TemporaryDirectory() as temporary:
            root = pathlib.Path(temporary)
            dataset = root / 'set'
            trec.write(dataset, {doc: {'text': doc} for doc in ('d1', 'd2')},
                       {'q1': 'find a record'}, {'q1': {'d1': 2, 'd2': 0}})
            (dataset / 'qrels-extra.tsv').write_text('query-id\tcorpus-id\tscore\nq1\td1\t1\n')
            (dataset / 'judgment-metadata.json').write_text('{"q1":{"d2":{"category":"wrong topic"}}}')
            config = root / 'config.json'
            config.write_text('{"fields":[{"name":"title","part_role":"title","type":"string",'
                              '"roles":["search"],"analyzer":"french_light","boost":2}]}')
            state = root / 'corpus-state.json'
            output = root / 'output'
            args = ['eval', '--sets', '', '--private', str(dataset), '--api-url', 'http://127.0.0.1',
                    '--out', str(output), '--cache', str(root / 'cache'),
                    '--profiles', 'default,example.retrieve/default', '--profiles', 'deep,other.retrieve/deep']
            with mock.patch.dict('os.environ', {'QUIVR_EVAL_API_KEY': 'test-key'}, clear=True), \
                 mock.patch.object(run.Client, 'call', autospec=True, side_effect=call), \
                 mock.patch.object(run.time, 'sleep') as sleep, \
                 contextlib.redirect_stdout(io.StringIO()):
                with mock.patch('sys.argv', args + ['--corpus-config', str(config)]):
                    run.main()
                created = next(body for method, path, body in requests if path == '/v0/corpora')
                self.assertEqual(created['retrieval']['fields'][0]['analyzer'], 'french_light')
                self.assertEqual(created['retrieval']['fields'][0]['boost'], 2)

                requests.clear()
                with mock.patch('sys.argv', args + ['--corpus-id', 'existing', '--corpus-state', str(state)]):
                    run.main()
                self.assertEqual(sum(path.startswith('/v0/records?') for _, path, _ in requests), 2)
                first_search = next(i for i, (_, path, _) in enumerate(requests) if path == '/v0/search')
                self.assertEqual(sum(path.endswith('/vector-spaces') for _, path, _ in requests[:first_search]), 2)
                sleep.assert_called_once()
                self.assertFalse(any(path in ('/v0/corpora', '/v0/records/batch') for _, path, _ in requests))

                requests.clear()
                with mock.patch('sys.argv', args + ['--corpus-state', str(state)]):
                    run.main()
                self.assertTrue(all(path in ('/v0/search/profiles', '/v0/search', '/v0/corpora/existing/vector-spaces')
                                    for _, path, _ in requests))
                measured = {(body['profile'], body['mode'], body['limit']) for method, path, body in requests
                            if path == '/v0/search' and body['query'] == 'find a record'}
                self.assertEqual({profile for profile, _, _ in measured}, set(profiles))
                self.assertIn(('example.retrieve/deep', 'semantic', 50), measured)
                report = json.loads((output / 'report.json').read_text())
                result = report['sets']['private']
                self.assertTrue(result['ingestion']['reused'])
                system = result['systems']['hybrid/example.retrieve/deep']
                self.assertEqual(system['mean']['judged@10'], .2)
                self.assertEqual(system['mean']['recall@50'], 1.)
                self.assertEqual(system['auxiliary_qrels']['extra']['queries'], 1)
                self.assertEqual(system['error_diagnostics']['categories'], {'wrong topic': 1})
                markdown = (output / 'report.md').read_text()
                for label in ('Judged@10', 'Recall@50', 'Auxiliary qrels', 'False-positive categories', 'wrong topic'):
                    self.assertIn(label, markdown)

                extra_record = True
                with mock.patch('sys.argv', args + ['--corpus-id', 'existing']):
                    with self.assertRaisesRegex(ValueError, 'exactly one active record'):
                        run.main()

                (dataset / 'topics.json').write_text('{}')
                requests.clear()
                with mock.patch('sys.argv', args + ['--corpus-state', str(state)]):
                    with self.assertRaisesRegex(ValueError, 'fingerprint'):
                        run.main()
                self.assertFalse(any(path != '/v0/search/profiles' for _, path, _ in requests))


class LocalStack(unittest.TestCase):
    def test_ambient_reranker_key_requires_explicit_paid_set(self):
        with tempfile.TemporaryDirectory() as directory:
            for sets, expected_key in [([], ''), (['--sets', 'miracl-fr'], 'test-key')]:
                with self.subTest(sets=sets), \
                     mock.patch('sys.argv', ['eval', '--out', directory, *sets]), \
                     mock.patch.dict('os.environ', {'TYPESAFE_API_KEY': 'test-key'}, clear=True), \
                     mock.patch.object(run, 'resolve_sets', return_value=[]), \
                     mock.patch.object(run, 'start_stack', side_effect=RuntimeError('stop before starting')) as start, \
                     contextlib.redirect_stdout(io.StringIO()):
                    with self.assertRaisesRegex(RuntimeError, 'stop before starting'):
                        run.main()
                    self.assertEqual(start.call_args.kwargs['typesafe_key'], expected_key)

    def test_candidate_pin_keeps_core_default_on_apple_silicon(self):
        class Stack:
            def __init__(self, name, source):
                self.directory = directory
                self.state = {'api_port': 1234, 'admin': 'test-key'}

            def config(self):
                for name in ('config.json', 'worker.json'):
                    (self.directory / name).write_text(json.dumps({'plugins': [{'manifest': 'core.yaml'}],
                                                                  'retrieval': {'coverage_refresh': '10s'}}))

            def migrate(self):
                self.config()

            def compose(self, *args):
                compose(*args)

            def check_disk(self):
                pass

            def start_processes(self):
                pass

        with tempfile.TemporaryDirectory() as temporary:
            directory = pathlib.Path(temporary)
            (directory / 'candidate.yaml').touch()
            pin_path = directory / 'pin.json'
            pin_path.write_text('{"manifest":"candidate.yaml","endpoint":"http://127.0.0.1:1235",'
                                '"configuration":{"weight":2}}')
            compose = mock.Mock()
            local = types.SimpleNamespace(Stack=Stack, GO='go', run=mock.Mock())
            connector = types.SimpleNamespace(CORE=['core-ingest', 'core-retrieve'], select=mock.Mock(),
                                              select_first_party=mock.Mock(), start_first_party=mock.Mock())
            modules = {'local': local, 'connector_plugin': connector,
                       'normalizer_plugin': types.SimpleNamespace(select=mock.Mock()),
                       'subscription_plugin': types.SimpleNamespace(select=mock.Mock()),
                       'prepare_embeddings': types.SimpleNamespace(prepare=mock.Mock()),
                       'prepare_tokenizer': types.SimpleNamespace(prepare=lambda: {})}
            with mock.patch.dict('sys.modules', modules), \
                 mock.patch.object(run.platform, 'system', return_value='Darwin'), \
                 mock.patch.object(run.platform, 'machine', return_value='arm64'), \
                 mock.patch.object(run.subprocess, 'run', return_value=types.SimpleNamespace(returncode=0)) as docker:
                run.start_stack({}, [], retrieval=run.load_retrieval_pin(pin_path))
                docker.assert_called_once_with(['docker', 'info'], capture_output=True, timeout=15)
                docker.side_effect = FileNotFoundError
                with self.assertRaisesRegex(SystemExit, 'install and start Docker'):
                    run.start_stack({}, [])
            compose.assert_called_once_with('up', '-d', '--wait', '--wait-timeout', '300')
            for name in ('config.json', 'worker.json'):
                config = json.loads((directory / name).read_text())
                self.assertEqual(config['retrieval'], {'coverage_refresh': '10s',
                                                       'profiles': {'default': 'core.retrieve/default'}})
                self.assertEqual(config['plugins'], [{'manifest': 'core.yaml'},
                                                     {'manifest': str(directory / 'candidate.yaml'),
                                                      'endpoint': 'http://127.0.0.1:1235',
                                                      'configuration': {'weight': 2}}])


class TimeSummary(unittest.TestCase):
    def test_encoding_share_is_over_the_searches_that_report_phases(self):
        older = {'client_ms': 500.0}  # an installation that reports no usage
        s = run.time_summary([timing(10, 40), timing(30, 60), older], failures=2)
        self.assertEqual(s['query_encoding_share'], 0.4)
        self.assertEqual(s['query_encoding_ms'], {'p50': 10, 'p95': 30})
        self.assertEqual(s['client_ms'], {'p50': 62.0, 'p95': 500.0})
        self.assertEqual((s['searches'], s['failures']), (3, 2))

        s = run.time_summary([{'client_ms': 5.0}], failures=0)
        self.assertIsNone(s['query_encoding_share'])
        self.assertEqual(s['hydration_ms'], {'p50': None, 'p95': None})


class Polling(unittest.TestCase):
    def test_dependency_polls_retry_until_deadline_but_terminal_errors_fail_once(self):
        # Network-only fake: drive the real Client from each polling endpoint.
        paths = ['/v0/corpora/corpus/vector-spaces', '/v0/changes?corpus_id=corpus',
                 '/v0/records?corpus_id=corpus', '/v0/ingestion-receipts/receipt']
        clock = [0.0]
        def sleep(seconds):
            clock[0] += seconds
        def response(status, body):
            return run.urllib.error.HTTPError('http://localhost', status, '', {},
                                              io.BytesIO(json.dumps(body).encode()))
        for path in paths:
            with self.subTest(path=path), mock.patch.object(run.time, 'monotonic', side_effect=lambda: clock[0]), \
                 mock.patch.object(run.time, 'sleep', side_effect=sleep):
                client = run.Client('http://localhost', 'fixture')
                clock[0] = 0
                answers = [response(503, {'code': 'dependency_unavailable', 'retryable': True}) for _ in range(6)]
                answers.append(response(200, {'items': []}))
                with mock.patch.object(run.urllib.request, 'urlopen', side_effect=answers) as transport:
                    self.assertEqual(client.poll(path, deadline=60), (200, {'items': []}))
                    self.assertEqual(transport.call_count, 7)
                for status, retryable in [(503, False), (400, True), (503, None)]:
                    with mock.patch.object(run.urllib.request, 'urlopen',
                                           return_value=response(status, {'retryable': retryable})) as transport:
                        with self.assertRaisesRegex(RuntimeError, str(status)):
                            client.poll(path, deadline=clock[0] + 60)
                        self.assertEqual(transport.call_count, 1)
                clock[0] = 0
                with mock.patch.object(run.urllib.request, 'urlopen',
                                       side_effect=lambda *a, **k: response(503, {'retryable': True})) as transport:
                    with self.assertRaisesRegex(RuntimeError, 'deadline'):
                        client.poll(path, deadline=3)
                    self.assertEqual(clock[0], 3)
                    self.assertEqual(transport.call_count, 2)
                    self.assertLessEqual(transport.call_args.kwargs['timeout'], 2)


class EvaluationSelection(unittest.TestCase):
    def test_evaluation_search_contract_selects_owner_and_collapses_offsets(self):
        class Client:
            def __init__(self):
                self.requests = []

            def call(self, method, path, body=None, **kwargs):
                self.requests.append((method, path, body))
                return 200, {'items': [
                    {'record_id': 'r1', 'excerpt': {'start': 0}},
                    {'record_id': 'r1', 'excerpt': {'start': 12}},
                    {'record_id': 'r2', 'excerpt': {'start': 0}},
                ], 'usage': {}}

        client = Client()
        client.evaluation = {'plugin': 'plugin.eval', 'space': 'model@1'}
        ranked, _, error = run.search(client, 'corpus', 'query', 'lexical', 'default',
                                      {'r1': 'doc-1', 'r2': 'doc-2'})

        self.assertIsNone(error)
        self.assertEqual(ranked, ['doc-1', 'doc-2'])
        self.assertEqual(client.requests, [
            ('POST', '/v0/search', {'query': 'query', 'corpus_ids': ['corpus'], 'mode': 'lexical',
                                    'profile': 'default', 'limit': 50,
                                    'evaluation_plugin': 'plugin.eval', 'evaluation_space': 'model@1'})
        ])

    def test_evaluation_cuts_share_ingestion_and_measure_each_owners_coverage(self):
        clock = [0.]
        class Client(run.Client):
            def __init__(self):
                super().__init__('http://127.0.0.1', 'test-key')
                self.requests = []
                self.corpora = 0

            @checked_fake
            def call(self, method, path, body=None, **kwargs):
                self.requests.append((method, path, body))
                if path == '/v0/corpora':
                    self.corpora += 1
                    return 201, {'corpus_id': 'corpus', 'name': 'Evaluation', 'effective_retrieval': {}}
                if path == '/v0/corpora/corpus/vector-spaces':
                    return 200, {'projection_generation_id': 'generation', 'segments': 1, 'items': [
                        {'name': 'model', 'vector_space_id': 'model@1', 'version': '1',
                         'owner': {'kind': 'plugin', 'plugin_id': owner, 'plugin_version': '1'},
                         'model': 'model', 'dimensions': 2, 'metric': 'cosine', 'indexes': ['text'],
                         'query_modalities': ['text'], 'role': 'evaluation',
                         'coverage': {'segments': int(clock[0] >= ready), 'versions_covered': int(clock[0] >= ready)}}
                        for owner, ready in [('plugin.eval', 2), ('plugin.other', 10)]]}
                if path == '/v0/search/profiles':
                    return 200, {'items': [{'name': 'default', 'full_name': 'example.retrieve/default', 'aliases': ['default'],
                                            'provider': {'kind': 'plugin', 'plugin_id': 'example.retrieve', 'plugin_version': '0.1.0'}}]}
                return 200, {'retrieval_profile': {'name': 'default', 'version': 'engine/default'},
                             'items': [{'record_id': 'r1', 'version_id': 'v1', 'part_key': 'body', 'segment_id': 's1',
                                        'segmentation_id': 'sg1', 'projection_generation_id': 'pg1', 'rank': 1,
                                        'excerpt': {'text': 'a record', 'start': 0, 'end': 8,
                                                    'coordinate_system': 'unicode_codepoint'},
                                        'availability': {'state': 'retrieval_ready', 'is_current': True, 'searchable': True}},
                                       {'record_id': 'r1', 'version_id': 'v1', 'part_key': 'body', 'segment_id': 's2',
                                        'segmentation_id': 'sg1', 'projection_generation_id': 'pg1', 'rank': 2,
                                        'excerpt': {'text': 'record', 'start': 15, 'end': 21,
                                                    'coordinate_system': 'unicode_codepoint'},
                                        'availability': {'state': 'retrieval_ready', 'is_current': True, 'searchable': True}}],
                             'usage': {'rounds': 1, 'elapsed_ms': 0, 'paid_calls': 0, 'cost_cents': 0}}

        with tempfile.TemporaryDirectory() as directory:
            directory = pathlib.Path(directory)
            trec.write(directory, {'d1': {'title': '', 'text': 'a record. More record content'}}, {'q1': 'find a record'}, {'q1': {'d1': 1}})
            client = Client()
            options = types.SimpleNamespace(ingest_timeout=60, stall=60, paid_calls=0, live_paid=False,
                                            evaluation=[{'plugin': owner, 'space': 'model@1'} for owner in ['plugin.eval', 'plugin.other']])
            def ingested(*args, progress):
                clock[0] = 2
                progress(60)
                clock[0] = 10
                return {'r1': 'd1'}, {'searchable_with_vectors_seconds': 10}
            with mock.patch.object(run, 'ingest', side_effect=ingested) as ingestion, \
                 mock.patch.object(run.time, 'monotonic', side_effect=lambda: clock[0]), \
                 mock.patch.object(scoring, 'score_set', return_value={'mean': {}, 'per_query': {}}), \
                 mock.patch.object(run, 'compare_within'), contextlib.redirect_stdout(io.StringIO()):
                result, = run.measure_set([client], 'tiny', directory, 'run', options)

        self.assertEqual(client.corpora, 1)
        self.assertEqual(result['systems']['hybrid/default']['profile'], 'example.retrieve/default')
        self.assertEqual(ingestion.call_count, 1)
        self.assertEqual(result['evaluation_ingestion'], {
            'evaluation/plugin.eval/model@1': {'owner_vectors_seconds': 2},
            'evaluation/plugin.other/model@1': {'owner_vectors_seconds': 10}})
        self.assertTrue(all(value['paid_calls_per_query'] is None
                            for system, value in result['systems'].items() if '/evaluation/' in system))
        self.assertEqual(set(result['systems']), {
            'lexical/default', 'semantic/default', 'hybrid/default',
            'lexical/evaluation/plugin.eval/model@1',
            'semantic/evaluation/plugin.eval/model@1',
            'hybrid/evaluation/plugin.eval/model@1',
            'lexical/evaluation/plugin.other/model@1',
            'semantic/evaluation/plugin.other/model@1',
            'hybrid/evaluation/plugin.other/model@1',
        })
        searches = [body for method, path, body in client.requests
                    if method == 'POST' and path == '/v0/search' and body.get('query') == 'find a record']
        self.assertTrue(searches)
        served = [body for body in searches if 'evaluation_plugin' not in body]
        evaluation = [body for body in searches if 'evaluation_plugin' in body]
        self.assertTrue(served)
        self.assertTrue(evaluation)
        self.assertTrue(all(body['profile'] == 'example.retrieve/default' for body in evaluation))
        self.assertTrue(all('evaluation_space' not in body for body in served))
        self.assertTrue(all(body['evaluation_plugin'] in {'plugin.eval', 'plugin.other'} and body['evaluation_space'] == 'model@1'
                            for body in evaluation))
        self.assertEqual({body['mode'] for body in evaluation}, set(run.MODES))

    @unittest.skipUnless(importlib.util.find_spec('scipy'), 'measurement lane installs scipy')
    def test_evaluation_significance_uses_the_same_served_mode(self):
        values = lambda value: {key: {'q1': value, 'q2': value} for key in scoring.METRICS}
        result = {'systems': {'semantic/default': {'per_query': values(.5)},
                              'hybrid/default': {'per_query': values(.25)},
                              'semantic/evaluation/example.embedding/model@1': {'per_query': values(.75)},
                              'hybrid/evaluation/example.embedding/model@1': {'per_query': values(.5)}}}
        run.compare_within(result)
        self.assertEqual(set(result['against_served_mode']), {
            'semantic/evaluation/example.embedding/model@1', 'hybrid/evaluation/example.embedding/model@1'})
        for key, comparison in result['against_served_mode'].items():
            for metric in scoring.METRICS:
                self.assertEqual(comparison[metric]['queries'], 2)
                self.assertEqual(comparison[metric]['delta'], .25)
        # Historical within-run baseline remains hybrid/default.
        self.assertEqual(result['against_baseline_system']['semantic/evaluation/example.embedding/model@1']['mrr@10']['delta'], .5)

    def test_paid_admission_is_run_wide_and_missing_telemetry_stays_reserved(self):
        class Response:
            status = 200

            def __enter__(self):
                return self

            def __exit__(self, *args):
                pass

            def read(self):
                body = {'items': [], 'retrieval_profile': {'name': 'deep', 'version': 'v1'},
                        'usage': {'rounds': 1, 'elapsed_ms': 0, 'paid_calls': 1, 'cost_cents': 0}}
                check_response('POST', '/v0/search', self.status, body)
                return json.dumps(body).encode()

        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(io.StringIO()):
            log = pathlib.Path(directory) / 'plugin.log'
            log.touch()
            budget = jev.Budget()
            clients = [run.Client('http://127.0.0.1', 'fixture-key') for _ in range(2)]
            for client in clients:
                client.budget, client.jev_log = budget, log
            count = 0
            verified = False

            def received(request, **kwargs):
                nonlocal count
                count += 1
                if count <= 3 or verified:
                    event = {'event': 'jev_rerank', 'profile': 'deep',
                             'input_tokens': 1000 if count == 1 or verified else 65536 if count == 2 else 0,
                             'estimated_tokens': 65536 if count == 2 and not verified else 0,
                             'reason': 'deadline' if count == 3 and not verified else ''}
                    with log.open('a') as stream:
                        stream.write(json.dumps(event) + '\n')
                return Response()

            with mock.patch.object(run.urllib.request, 'urlopen', side_effect=received) as transport:
                for index in range(27):
                    clients[index % 2].call('POST', '/v0/search', {'profile': 'jev.rerank/deep'})
                for client in clients:
                    with self.assertRaisesRegex(RuntimeError, 'run input token budget exhausted'):
                        client.call('POST', '/v0/search', {'profile': 'jev.rerank/deep'})
                self.assertEqual(transport.call_count, 27)
                clients[0].call('POST', '/v0/search', {'profile': 'default'})
            totals = budget.summary()
            self.assertEqual(totals['actual_input_tokens'], 1000)
            self.assertEqual(totals['reserved_input_tokens'], 65536 + 25 * 196608)
            self.assertLessEqual(totals['budgeted_input_tokens'], 5_000_000)
            self.assertAlmostEqual(totals['actual_cost_cents'], .0042)
            self.assertEqual(totals['blocked_searches'], 2)
            clients[0].budget = jev.Budget()
            count, verified = 0, True
            with mock.patch.object(run.urllib.request, 'urlopen', side_effect=received) as transport:
                for _ in range(150):
                    clients[0].call('POST', '/v0/search', {'profile': 'jev.rerank/deep'})
                with self.assertRaisesRegex(RuntimeError, 'run input token budget exhausted'):
                    clients[0].call('POST', '/v0/search', {'profile': 'jev.rerank/deep'})
                self.assertEqual(transport.call_count, 150)
            self.assertEqual(clients[0].budget.summary()['actual_input_tokens'], 150_000)

    def test_comparisons_require_matching_scored_page_sizes(self):
        import scoring
        metrics = {metric: {'q1': 0.5} for metric in scoring.METRICS}
        baseline = {'sets': {'tiny': {'manifest': {'fingerprint': 'fixture'},
                    'systems': {'hybrid/default': {'per_query': metrics}}}}}
        current = {'sets': {'tiny': {'manifest': {'fingerprint': 'fixture'},
                   'systems': {'hybrid/default': {'per_query': metrics, 'scored_limit': 10}}}}}
        with mock.patch.object(scoring, 'paired', return_value={'delta': 0}) as paired:
            run.compare_runs(current, baseline)
            self.assertEqual(current['sets']['tiny']['against_baseline_run'], {})
            paired.assert_not_called()
            baseline['sets']['tiny']['systems']['hybrid/default']['scored_limit'] = 10
            run.compare_runs(current, baseline)
            self.assertEqual(set(current['sets']['tiny']['against_baseline_run']), {'hybrid/default'})
            self.assertEqual(paired.call_count, len(scoring.METRICS))

    def test_matrix_switches_deep_configuration_after_default_and_replays_each_scored_pass_separately(self):
        class Stack:
            def __init__(self, directory):
                self.directory = directory
                self.state = {'jev_pin': {'manifest': '/plugins/jev-rerank/quivr-plugin.yaml',
                                          'configuration': {'tokenizer_path': '/tokenizer.json'}}}
                self.started = []
                self.active = {}

            def stop_processes(self):
                pass

            def save(self):
                pass

            def config(self):
                for name in ['config.json', 'worker.json']:
                    (self.directory / name).write_text(json.dumps({'plugins': [self.state['jev_pin']]}))
                jev.configure(self)

            def start_processes(self):
                self.active = json.loads((self.directory / 'config.json').read_text())['plugins'][0]['configuration']
                self.started.append(dict(self.active))

        class Client(run.Client):
            def __init__(self, stack, enabled, log):
                super().__init__('http://127.0.0.1', 'test-key')
                self.stack, self.deep_enabled, self.jev_log = stack, enabled, log
                if log is not None:
                    log.touch()
                self.searches = []
                self.corpora = 0

            @checked_fake
            def call(self, method, path, body=None, **kwargs):
                if path == '/v0/corpora':
                    self.corpora += 1
                    return 201, {'corpus_id': 'corpus', 'name': 'Example corpus', 'effective_retrieval': {}}
                if path == '/v0/search/profiles':
                    return 200, {'items': [
                        {'name': name, 'full_name': f'{plugin}/{name}', 'aliases': [name],
                         'provider': {'kind': 'plugin', 'plugin_id': plugin, 'plugin_version': '0.1.0'}}
                        for plugin, name in [('jev.rerank', 'deep'), ('core.retrieve', 'default')]]}
                config = dict(self.stack.active) if self.stack else {}
                self.searches.append({**body, 'configuration': config})
                usage = {'rounds': 1, 'elapsed_ms': 0, 'paid_calls': int(body['profile'] == 'jev.rerank/deep'), 'cost_cents': .1 if body['profile'] == 'jev.rerank/deep' else 0}
                if body['profile'] == 'jev.rerank/deep':
                    with self.jev_log.open('a') as output:
                        output.write(json.dumps({'event': 'jev_rerank', 'profile': 'deep', **usage,
                                                 'input_tokens': 100, 'pairs': config.get('candidate_count', 30),
                                                 'cache_hits': 0, 'fallback': False}) + '\n')
                return 200, {'retrieval_profile': {'name': body['profile'].split('/')[-1], 'version': 'test-version'},
                             'items': [{'record_id': 'r1', 'version_id': 'v1', 'part_key': 'body', 'segment_id': 's1',
                                        'segmentation_id': 'sg1', 'projection_generation_id': 'pg1', 'rank': 1,
                                        'excerpt': {'text': 'a record', 'start': 0, 'end': 8, 'coordinate_system': 'unicode_codepoint'},
                                        'availability': {'state': 'retrieval_ready', 'is_current': True, 'searchable': True}}], 'usage': usage}

        for enabled, allow_paid in [(False, True), (True, True), (True, False)]:
            with self.subTest(enabled=enabled, allow_paid=allow_paid), tempfile.TemporaryDirectory() as directory:
                directory = pathlib.Path(directory)
                queries = {f'q{index:03d}': f'find a record {index}' for index in range(151)}
                trec.write(directory, {'d1': {'title': '', 'text': 'a record. More record content'}}, queries, {query: {'d1': 1} for query in queries})
                stack = Stack(directory)
                baseline = Client(None, False, None)
                current = Client(stack, enabled, directory / 'plugin.log' if enabled else None)
                options = types.SimpleNamespace(ingest_timeout=1, stall=1, paid_calls=0, live_paid=enabled)
                scores = []

                def capture_scores(data, ranking):
                    scores.append(dict(ranking))
                    return {'mean': {}, 'per_query': {}}

                with mock.patch.object(run, 'ingest', return_value=({'r1': 'd1'}, {})), \
                     mock.patch.object(scoring, 'score_set', side_effect=capture_scores), \
                     mock.patch.object(jev, 'restart'), \
                     mock.patch.object(run, 'compare_within'), contextlib.redirect_stdout(io.StringIO()):
                    before, result = run.measure_set([baseline, current], 'miracl-fr', directory, 'run', options, allow_paid=allow_paid)
                selected = sorted(queries)[:150] if enabled and allow_paid else sorted(queries)
                self.assertEqual((before['queries'], result['queries']), (len(selected), len(selected)))
                self.assertEqual((baseline.corpora, current.corpora), (1, 1))
                self.assertEqual(set(before['systems']), {'lexical/default', 'semantic/default', 'hybrid/default'})
                self.assertTrue(all(search['profile'] == 'core.retrieve/default' for search in baseline.searches))
                for value in before['systems'].values():
                    self.assertEqual(value['scored_limit'], 10 if enabled and allow_paid else 50)
                for name, value in result['systems'].items():
                    if name.endswith('/default'):
                        self.assertEqual(value['scored_limit'], 10 if enabled and allow_paid else 50)
                if not enabled or not allow_paid:
                    self.assertEqual(set(result['systems']), set(before['systems']))
                    self.assertIn('TYPESAFE_API_KEY absent' if allow_paid else 'restricted', result['profiles']['refused']['jev.rerank/deep'])
                    self.assertTrue(all(search['profile'] == 'core.retrieve/default' for search in current.searches))
                    self.assertEqual(stack.started, [])
                    continue
                deep = [(name, value) for name, value in result['systems'].items() if name.startswith('hybrid/deep-')]
                self.assertEqual(len(deep), 1)
                self.assertEqual(len(stack.started), 1)
                scored_searches = [search for search in current.searches if search['query'] in queries.values()]
                first_deep = next(index for index, search in enumerate(scored_searches) if search['profile'] == 'jev.rerank/deep')
                self.assertTrue(all(search['profile'] == 'core.retrieve/default' for search in scored_searches[:first_deep]))
                matrix_searches = scored_searches[first_deep:]
                self.assertTrue(all(search['profile'] == 'jev.rerank/deep' and search['mode'] == 'hybrid' and search['limit'] == 10
                                    for search in matrix_searches))
                self.assertEqual(len(matrix_searches), len(selected))
                self.assertTrue(all(search['configuration'] == stack.started[0] for search in matrix_searches))
                self.assertEqual(stack.started[0], {'tokenizer_path': '/tokenizer.json', 'candidate_count': 30,
                                                  'trim_tokens': '256', 'ranking': 'noul'})
                for name, value in deep:
                    self.assertEqual(set(value['time_by_limit']), {'10'})
                    self.assertEqual(value['scored_limit'], 10)
                    self.assertEqual(value['paid_calls_per_query'], 1)
                    self.assertEqual(set(value['accounting']), {'scored'})
                    for phase in ['scored']:
                        self.assertEqual(value['accounting'][phase]['searches'], len(selected))
                        self.assertEqual(value['accounting'][phase]['log_records'], len(selected))
                self.assertTrue(all(ranking == {query: ['d1'] for query in selected} for ranking in scores))


if __name__ == '__main__':
    unittest.main()
