"""Offline contracts for the audio evaluation CLI and its scoring."""
import contextlib
import hashlib
import io
import json
import math
import os
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest import mock
import urllib.error
import urllib.request
import wave

import audio_eval as audio
from transcribe_core import parse_upload


class Metrics(unittest.TestCase):
    def test_normalized_micro_averages_count_insertions_and_keep_accents(self):
        normalize = audio.normalize
        self.assertEqual(normalize("  Ｌ’ÉCOLE—est ouverte!  "), "l'école est ouverte")
        self.assertEqual(normalize("l'e\u0301cole «bleue»"), "l'école bleue")
        pairs = [(normalize('A B C'), normalize('a d')), (normalize('É'), normalize('e e'))]
        self.assertEqual(audio.text_errors(pairs), {
            'wer': 1.0, 'word_edits': 4, 'words': 4, 'cer': 1.0, 'char_edits': 4, 'characters': 4,
        })
        self.assertEqual(audio.edit_distance(['a', 'b', 'a'], ['b', 'a', 'b', 'a']), 1)
        self.assertEqual(audio.edit_distance([], ['word']), 1)

    def test_long_form_preserves_full_utterances_and_detects_a_dropped_join(self):
        phrases = ['le soleil brille', 'dans le jardin', 'les roses poussent', 'et le vent souffle']
        clips = [audio.Clip(str(i), 'fixture', 'fr', text, bytes(8000)) for i, text in enumerate(phrases)]
        long = audio.make_long_clip(clips, 2)
        self.assertEqual(long.seconds, 2)
        self.assertEqual(long.reference, ' '.join(phrases))
        self.assertEqual(audio.boundary_drops(phrases, long.reference), {'joins': 3, 'dropped_joins': []})
        self.assertEqual(audio.boundary_drops(phrases, ' '.join([phrases[0], *phrases[2:]])),
                         {'joins': 3, 'dropped_joins': [1, 2]})
        repeated = ['a b c', 'd e f', 'a b c', 'd e g']
        self.assertEqual(audio.boundary_drops(repeated, 'a b c d e g a b c d e g'),
                         {'joins': 3, 'dropped_joins': []})

    def test_oracle_loss_is_paired_and_uses_the_shared_top_ten_metrics(self):
        qrels = {'q1': {'a': 1}, 'q2': {'b': 1}}
        oracle = audio.scoring.score(qrels, {'q1': ['a'], 'q2': ['b']})
        candidate = audio.scoring.score(qrels, {'q1': ['x', 'a'], 'q2': []})
        retrieval = audio.paired_retrieval(qrels, candidate, oracle)
        self.assertEqual(retrieval['queries'], 2)
        self.assertEqual(retrieval['candidate']['recall@10'], 0.5)
        self.assertEqual(retrieval['candidate']['mrr@10'], 0.25)
        loss = retrieval['oracle_minus_asr']['ndcg@10']
        self.assertAlmostEqual(loss['per_query_loss']['q1'], 1 - 1 / math.log2(3))
        self.assertEqual(loss['per_query_loss']['q2'], 1)
        self.assertAlmostEqual(loss['mean_loss'], 1 - 1 / (2 * math.log2(3)))

    def test_guardrails_are_strictly_above_limits_with_matched_asr_timing(self):
        clips = [audio.Clip(str(i), 'fixture', 'en', f'clip {i}', bytes(6400)) for i in range(50)]

        def arm(misses):
            def call(clip):
                if clip.dataset == 'silence':
                    return ('A word' if int(clip.id.split('/')[1]) <= misses else ' … '), 0.2
                return clip.reference, 0.2
            return call

        def rank(name, _, queries):
            missed = {'text-oracle': 0, 'at-limit': 1, 'above-limit': 2}[name]
            return {qid: [qid] for qid in list(queries)[missed:]}, name

        with mock.patch.object(audio.time, 'sleep', side_effect=AssertionError('unexpected wait')):
            arms, oracle = audio.measure(clips, clips[:2], 1, 100,
                                         {'at-limit': arm(1), 'above-limit': arm(2)}, rank, 3, 0)
        self.assertEqual(oracle, 'text-oracle')
        for name, metrics in arms.items():
            breached = name == 'above-limit'
            self.assertEqual(metrics['guardrails'], {'ndcg_loss_breach': breached,
                                                     'silence_hallucination_breach': breached})
        self.assertEqual(arms['at-limit']['silence']['hallucinated_clips'], ['silence/1'])
        self.assertEqual(len({clip.seconds for clip in audio.silence_clips(100)}), 100)
        latency = arms['at-limit']['latency']
        self.assertEqual(latency['first_request'], {'samples': 1, 'p50_seconds': 0.2, 'p95_seconds': 0.2, 'rtfx': 1})
        self.assertEqual(latency['warm']['samples'], 3)
        self.assertAlmostEqual(latency['warm']['rtfx'], 1)
        self.assertEqual(audio.timing([(1, 0.1), (1, 0.2), (1, 0.5), (1, 0.9)])['p95_seconds'], 0.9)


class Datasets(unittest.TestCase):
    def test_registry_and_archive_manifest_conventions(self):
        registry = audio.load_registry()
        self.assertEqual(set(registry), {'fleurs-fr_fr', 'fleurs-en_us', 'librispeech-test-clean', 'librispeech-test-other'})
        self.assertEqual({spec['license'] for spec in registry.values()}, {'CC-BY-4.0'})
        with tempfile.TemporaryDirectory() as directory:
            archive = Path(directory) / 'test.tar.gz'
            manifest = Path(directory) / 'test.tsv'
            manifest.write_text('42\t7.wav\tL’école est ouverte.\tl’école est ouverte\t1\tM\t\n', encoding='utf-8')
            content = {'test/7.wav': b'wave', 'LibriSpeech/test-clean/1/2/1-2.trans.txt': b'1-2-3 THE GARDEN\n',
                       'LibriSpeech/test-clean/1/2/1-2-3.flac': b'flac'}
            with tarfile.open(archive, 'w:gz') as bundle:
                for name, raw in content.items():
                    member = tarfile.TarInfo(name)
                    member.size = len(raw)
                    bundle.addfile(member, io.BytesIO(raw))
            with mock.patch.object(audio, 'cached_file', return_value=manifest):
                refs = audio.manifests(registry['fleurs-fr_fr'], archive, Path(directory))
            self.assertEqual(refs, {'7.wav': 'L’école est ouverte.'})
            self.assertEqual(audio.manifests(registry['librispeech-test-clean'], archive, Path(directory)),
                             {'1-2-3.flac': 'THE GARDEN'})
            self.assertEqual(audio.sampled_audio(archive, {'1-2-3.flac', '7.wav'}),
                             {'1-2-3.flac': b'flac', '7.wav': b'wave'})
            with self.assertRaisesRegex(ValueError, 'selected clips missing'):
                audio.sampled_audio(archive, {'missing.wav'})

    def test_cache_commits_only_verified_downloads_and_rechecks_reuse(self):
        raw = b'pinned data'
        pin = {'url': 'https://example.test/test.tar.gz', 'sha256': hashlib.sha256(raw).hexdigest()}
        with tempfile.TemporaryDirectory() as directory, mock.patch.dict(os.environ, {}, clear=True):
            cache = Path(directory)
            with mock.patch.object(audio.urllib.request, 'urlopen', return_value=io.BytesIO(b'bad')):
                with self.assertRaisesRegex(ValueError, 'checksum mismatch'):
                    audio.cached_file(pin, cache)
            self.assertFalse(any(p.is_file() for p in cache.rglob('*')))
            with mock.patch.object(audio.urllib.request, 'urlopen', return_value=io.BytesIO(raw)) as fetch:
                path = audio.cached_file(pin, cache)
                self.assertEqual(path.read_bytes(), raw)
                self.assertEqual(audio.cached_file(pin, cache), path)
                fetch.assert_called_once()
                path.write_bytes(b'bad cache')
                with self.assertRaisesRegex(ValueError, 'checksum mismatch for cached'):
                    audio.cached_file(pin, cache)


class Admission(unittest.TestCase):
    def test_live_cli_refuses_ci_and_production_before_opening_any_url(self):
        live = ['--endpoint-url', 'https://model-research.example', '--api-url', 'http://localhost:8080']
        cases = [
            ({'CI': 'true'}, live, 'disabled in CI'),
            ({'GITHUB_ACTIONS': 'TRUE'}, live, 'disabled in CI'),
            ({}, ['--endpoint-url', 'https://quivr-inference.research.example'], 'production'),
            ({}, ['--dry-run', '--api-url', 'https://research.example/%71uivr-inference'], 'production'),
            ({}, ['--endpoint-url', 'https://prod.example/?label=research'], 'research origin'),
            ({}, ['--endpoint-url', 'https://prod.example'], 'research label'),
        ]
        with mock.patch.object(audio.urllib.request.OpenerDirector, 'open') as transport:
            for env, args, message in cases:
                with self.subTest(args=args, env=env), mock.patch.dict(os.environ, env, clear=True):
                    stderr = io.StringIO()
                    with contextlib.redirect_stderr(stderr), self.assertRaises(SystemExit) as error:
                        audio.main(args)
                    self.assertEqual(error.exception.code, 2)
                    self.assertIn(message, stderr.getvalue())
            transport.assert_not_called()

    def test_modal_result_polling_keeps_credentials_on_the_research_origin(self):
        origin = audio.research_origin('https://example--quivr-transcribe-research-web.modal.run')
        req = urllib.request.Request(origin + '/v1/audio/transcriptions', data=b'wave',
                                     headers={'Authorization': 'Bearer example'})
        handler = audio.ModalPolling()
        result = handler.redirect_request(req, None, 303, '', {}, req.full_url + '?result=1')
        self.assertEqual(result.get_method(), 'GET')
        self.assertEqual(result.get_header('Authorization'), 'Bearer example')
        for target in ('https://quivr-inference.modal.run/v1/audio/transcriptions?result=1',
                       origin + '/different?result=1', req.full_url + '?quivr-inference=1'):
            with self.subTest(target=target), self.assertRaises(urllib.error.HTTPError):
                handler.redirect_request(req, None, 303, '', {}, target)

    def test_cli_dry_run_in_ci_writes_reports_without_opening_urls_or_overwriting(self):
        with tempfile.TemporaryDirectory() as directory:
            out = Path(directory) / 'report'
            with mock.patch.dict(os.environ, {'CI': 'true'}, clear=True), \
                 mock.patch.object(audio.urllib.request.OpenerDirector, 'open',
                                   side_effect=AssertionError('unexpected network call')) as transport, \
                 mock.patch.object(audio.time, 'sleep', side_effect=AssertionError('unexpected wait')) as sleep, \
                 contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(audio.main(['--dry-run', '--out', str(out)]), 0)
                with self.assertRaises(SystemExit) as error:
                    audio.main(['--dry-run', '--out', str(out)])
                self.assertEqual(error.exception.code, 2)
                transport.assert_not_called()
                sleep.assert_not_called()
            report = json.loads((out / 'report.json').read_text(encoding='utf-8'))
            self.assertEqual(report['status'], 'dry-run')
            self.assertEqual(len(report['validated_sets']), 4)
            arm = report['arms']['cohere-transcribe-2.0-vllm']
            self.assertEqual(arm['asr']['synthetic']['wer'], 1 / 8)
            self.assertTrue(arm['guardrails']['ndcg_loss_breach'])
            self.assertIn('Text oracle', (out / 'report.md').read_text(encoding='utf-8'))


class PublicSeams(unittest.TestCase):
    def test_quivr_poll_retries_only_explicit_transient_errors_within_deadline(self):
        client = audio.ResearchClient('http://127.0.0.1', '', 10)
        def unavailable(retryable):
            return urllib.error.HTTPError('http://127.0.0.1/v0/changes', 503, 'unavailable', {},
                                          FakeResponse(503, {'retryable': retryable}))

        with mock.patch.dict(os.environ, {}, clear=True), \
             mock.patch.object(client.opener, 'open', side_effect=[
                 unavailable(True), FakeResponse(200, {'next_cursor': 'ready'}), unavailable(False)]) as send, \
             mock.patch.object(audio.time, 'monotonic', return_value=1), \
             mock.patch.object(audio.time, 'sleep') as wait:
            self.assertEqual(client.poll('/v0/changes', 1.25), (200, {'next_cursor': 'ready'}))
            with self.assertRaises(urllib.error.HTTPError):
                client.poll('/v0/changes', 1.25)
            wait.assert_called_once_with(0.25)
            self.assertEqual(send.call_count, 3)
            self.assertEqual(send.call_args.kwargs['timeout'], 0.25)

    def test_transcription_multipart_matches_the_research_gateway(self):
        model = 'CohereLabs/cohere-transcribe-2.0-nano-vllm'
        clip = audio.Clip('fixture', 'fixture', 'fr', 'le jardin', bytes(3200))
        client = audio.ResearchClient('http://[::1]:9090', 'fixture', 30)
        with mock.patch.dict(os.environ, {}, clear=True), \
             mock.patch.object(client.opener, 'open', return_value=FakeResponse(200, {'text': 'le jardin'})) as send:
            transcript, elapsed = audio.transcribe(client, model, clip)
        self.assertEqual(transcript, 'le jardin')
        self.assertGreater(elapsed, 0)
        request = send.call_args.args[0]
        self.assertEqual(request.full_url, 'http://[::1]:9090/v1/audio/transcriptions')
        self.assertEqual(request.get_method(), 'POST')
        self.assertEqual(request.get_header('Authorization'), 'Bearer fixture')
        fields, (name, mime, binary) = parse_upload(request.get_header('Content-type').encode(), request.data, model)
        self.assertEqual(fields, {'model': model, 'response_format': 'json', 'temperature': '0', 'language': 'fr'})
        self.assertEqual((name, mime), ('audio.wav', 'audio/wav'))
        with wave.open(io.BytesIO(binary), 'rb') as stream:
            self.assertEqual((stream.getframerate(), stream.getsampwidth(), stream.getnchannels()), (16000, 2, 1))
            self.assertEqual(stream.readframes(stream.getnframes()), clip.pcm)

    def test_retrieval_indexes_transcripts_and_scores_unique_record_hits(self):
        client = audio.ResearchClient('http://127.0.0.1:8080', 'fixture', 5)
        replies = [
            FakeResponse(201, {'corpus_id': 'test-corpus'}),
            FakeResponse(200, {'next_cursor': 'head'}),
            FakeResponse(200, {'items': [{'receipt': {'receipt_id': 'receipt'}}]}),
            FakeResponse(200, {'next_cursor': 'tail', 'has_more': False, 'items': [
                {'type': 'record.enrichment_available', 'resource': {'id': 'r1'}}]}),
            FakeResponse(200, {'items': [{'record_id': 'r1', 'source': {'record_key': 'd1'}}]}),
            FakeResponse(200, {'items': [{'record_id': 'r1'}, {'record_id': 'r1'}, {'record_id': 'foreign'}]}),
        ]
        with mock.patch.dict(os.environ, {}, clear=True), \
             mock.patch.object(client.opener, 'open', side_effect=replies) as send, \
             mock.patch.object(audio.time, 'sleep', side_effect=AssertionError('unexpected wait')):
            ranking, corpus = audio.quivr_rankings(client, 'run', 'candidate', {'d1': 'spoken text', 'd2': ''},
                                                    {'q1': 'oracle words'}, 5)
        self.assertEqual((ranking, corpus), ({'q1': ['d1']}, 'test-corpus'))
        requests = [call.args[0] for call in send.call_args_list]
        batch = json.loads(requests[2].data)
        item, = batch['items']
        self.assertEqual(item['source'], {'corpus_id': 'test-corpus', 'namespace': 'audio-eval', 'record_key': 'd1'})
        self.assertEqual(item['content']['parts'][0]['content'], {'kind': 'text', 'text': 'spoken text'})
        self.assertIn('cursor=head', requests[3].full_url)
        self.assertTrue(requests[-1].full_url.endswith('/v0/search'))
        self.assertEqual(json.loads(requests[-1].data),
                         {'corpus_ids': ['test-corpus'], 'query': 'oracle words', 'mode': 'hybrid',
                          'profile': 'core.retrieve/default', 'limit': 50})


class FakeResponse(io.BytesIO):
    def __init__(self, status, body):
        super().__init__(json.dumps(body).encode())
        self.status = status


if __name__ == '__main__':
    unittest.main()
