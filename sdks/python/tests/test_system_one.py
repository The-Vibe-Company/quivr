"""Provider transport owns endpoint admission, DNS caching, keep-alive and deadline cleanup."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import socket
import subprocess
import threading
import time
import unittest
from unittest.mock import patch

from quivr_plugin import system_one
from quivr_plugin.system_one import MAX_REQUEST_BYTES, MODEL, SystemOne


class Batching(unittest.TestCase):
    def reference_batches(self, state, questions):
        groups = []
        for name, question in questions.items():
            if len(system_one.payload(state, {name: question})) > MAX_REQUEST_BYTES:
                raise ValueError("single question exceeds request size bound")
            if groups and len(system_one.payload(state, {**groups[-1], name: question})) <= MAX_REQUEST_BYTES:
                groups[-1][name] = question
            else:
                groups.append({name: question})
        return groups

    def assert_reference_parity(self, state, questions):
        groups = system_one.batches(state, questions)
        self.assertEqual(groups, self.reference_batches(state, questions))
        self.assertEqual(
            [item for group in groups for item in group.items()],
            list(questions.items()),
        )
        for group in groups:
            self.assertLessEqual(len(system_one.payload(state, group)), MAX_REQUEST_BYTES)
        return groups

    def sized_question(self, state, name, target_bytes, prefix=""):
        value = {"text": prefix}
        padding = target_bytes - len(system_one.payload(state, {name: value}))
        self.assertGreaterEqual(padding, 0)
        value["text"] = prefix + "x" * padding
        self.assertEqual(len(system_one.payload(state, {name: value})), target_bytes)
        return value

    def pair_at_size(self, state, target_bytes):
        first = {"text": "x" * 64}
        padding = target_bytes - len(system_one.payload(state, {"q0": first, "q1": {"text": ""}}))
        self.assertGreaterEqual(padding, 0)
        second = {"text": "x" * padding}
        self.assertEqual(len(system_one.payload(state, {"q0": first, "q1": second})), target_bytes)
        return {"q0": first, "q1": second}

    def test_ascii_parity_and_order(self):
        state = {"article": {"text": "plain ascii", "tags": ["a", "b"]}}
        questions = {"q0": {"text": "first" * 3}, "q1": {"text": "second"}, "q2": {}}
        self.assert_reference_parity(state, questions)

    def test_unicode_and_escape_parity(self):
        state = {"article": {"text": "café 日本語 😀", "tags": ["naïve", "北京"]}}
        questions = {
            "plain": {"text": "hello"},
            "unicode": {"text": "naïve café 日本語 😀"},
            "quotes": {"text": 'he said "hi" \\ and\nnewline'},
            "combined": {"text": 'a\\b"c\n\t' + "é" * 10},
        }
        self.assert_reference_parity(state, questions)

    def test_many_questions_split_without_exceeding_cap(self):
        state = {"article": {"text": "x" * 1000}}
        questions = {f"q{i}": {"text": "y" * 20_000} for i in range(12)}
        groups = self.assert_reference_parity(state, questions)
        self.assertGreater(len(groups), 1)

    def test_single_question_exact_cap_fits_and_one_byte_over_raises(self):
        state = {"article": {"text": "state"}}
        exact = self.sized_question(state, "q", MAX_REQUEST_BYTES)
        groups = self.assert_reference_parity(state, {"q": exact})
        self.assertEqual(len(groups), 1)
        self.assertEqual(len(system_one.payload(state, groups[0])), MAX_REQUEST_BYTES)

        over = self.sized_question(state, "q", MAX_REQUEST_BYTES + 1)
        with self.assertRaises(ValueError):
            system_one.batches(state, {"q": over})

    def test_pair_exact_cap_stays_together_and_one_byte_over_splits(self):
        state = {"article": {"text": "state"}}
        exact = self.pair_at_size(state, MAX_REQUEST_BYTES)
        groups = self.assert_reference_parity(state, exact)
        self.assertEqual(len(groups), 1)
        self.assertEqual(len(system_one.payload(state, groups[0])), MAX_REQUEST_BYTES)

        over = self.pair_at_size(state, MAX_REQUEST_BYTES + 1)
        groups = self.assert_reference_parity(state, over)
        self.assertEqual(len(groups), 2)
        self.assertEqual([list(group) for group in groups], [["q0"], ["q1"]])

    def test_unicode_exact_cap_boundaries(self):
        state = {"article": {"text": "café 日本語 😀"}}
        prefix = 'naïve "quoted" \\ 日本語 '
        exact = self.sized_question(state, "q", MAX_REQUEST_BYTES, prefix=prefix)
        groups = self.assert_reference_parity(state, {"q": exact})
        self.assertEqual(len(groups), 1)
        self.assertEqual(len(system_one.payload(state, groups[0])), MAX_REQUEST_BYTES)

        over = self.sized_question(state, "q", MAX_REQUEST_BYTES + 1, prefix=prefix)
        with self.assertRaises(ValueError):
            system_one.batches(state, {"q": over})

    def test_oversized_question_raises_even_mid_batch(self):
        state = {"article": {"text": "state"}}
        over = self.sized_question(state, "big", MAX_REQUEST_BYTES + 1)
        with self.assertRaises(ValueError):
            system_one.batches(state, {"ok": {"text": "small"}, "big": over})

    def test_empty_questions_returns_no_groups(self):
        self.assertEqual(system_one.batches({"article": {"text": "state"}}, {}), [])


class Transport(unittest.TestCase):
    def tearDown(self):
        system_one._close_pool()
        with system_one._DNS_LOCK:
            system_one._DNS_CACHE.clear()

    def test_dns_timeout_retains_no_paid_work_or_concurrency_slot(self):
        client = SystemOne('fixture-key', 'https://example.invalid/v1/systemone')
        lookups = []
        def timeout(*args, **kwargs):
            lookups.append((args, kwargs))
            raise subprocess.TimeoutExpired(args[0], kwargs['timeout'])
        with patch('subprocess.run', side_effect=timeout), \
             patch('quivr_plugin.system_one.socket.getaddrinfo', side_effect=AssertionError('DNS must be cancellable')):
            for _ in range(9):
                result = client.judge({}, {'q': {}}, time.monotonic() + 1)
                self.assertEqual(result.reason, 'deadline')
                self.assertTrue(result.retryable)
                self.assertEqual((result.scores, result.paid_calls, result.cost_cents), ({}, 0, 0))
        self.assertEqual(len(lookups), 9)
        for args, kwargs in lookups:
            self.assertGreater(kwargs['timeout'], 0)
            self.assertLessEqual(kwargs['timeout'], 1)
            self.assertNotIn('fixture-key', repr((args, kwargs)))
        # A subsequent request must still be admitted after timed-out hostname lookups.
        with patch('quivr_plugin.system_one.http.client.HTTPConnection.connect', side_effect=OSError):
            result = SystemOne('fixture-key', 'http://127.0.0.1').judge({}, {'q': {}}, time.monotonic() + 1)
        self.assertEqual(result.reason, 'transport failure')

    def test_bearer_credentials_require_https_or_numeric_loopback(self):
        for endpoint, allowed in [
            ('http://example.invalid', False), ('http://192.0.2.1', False),
            ('http://localhost', False), ('ftp://example.invalid', False),
            ('https://user:password@example.invalid', False),
            ('https://example.invalid', True), ('http://127.0.0.1', True), ('http://[::1]', True),
        ]:
            with self.subTest(endpoint=endpoint), \
                 patch('quivr_plugin.system_one.http.client.HTTPConnection.connect', side_effect=OSError) as connect:
                result = SystemOne('fixture-key', endpoint).judge({}, {'q': {}}, time.monotonic() + 1)
                self.assertEqual(result.reason, 'transport failure' if allowed else 'invalid endpoint')
                self.assertEqual(connect.call_count, int(allowed))
                self.assertEqual(result.paid_calls, 0)

    def test_dns_cache_reuses_successful_lookup_and_evicts_on_connect_failure(self):
        listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        listener.bind(('127.0.0.1', 0))
        listener.listen(4)
        self.addCleanup(listener.close)
        port = listener.getsockname()[1]
        resolved = [[int(socket.AF_INET), int(socket.SOCK_STREAM), 0, '', ['127.0.0.1', port]]]

        def fake_dns(*args, **kwargs):
            return subprocess.CompletedProcess(args[0], 0, stdout=json.dumps(resolved), stderr='')

        with patch('subprocess.run', side_effect=fake_dns) as run_dns:
            s1 = system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            peer1, _ = listener.accept()
            s1.close()
            peer1.close()
            s2 = system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            peer2, _ = listener.accept()
            s2.close()
            peer2.close()
            self.assertEqual(run_dns.call_count, 1)

            # Once connecting to the cached address fails, the entry is evicted and re-resolved.
            listener.close()
            with self.assertRaises(OSError):
                system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            self.assertEqual(run_dns.call_count, 1)
            with self.assertRaises(OSError):
                system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            self.assertEqual(run_dns.call_count, 2)

    def test_keep_alive_reuses_connection_discards_closed_idle_socket_and_never_resends_post(self):
        accepted = []
        received_posts = []
        drop_after_read = threading.Event()

        class KeepAliveServer(ThreadingHTTPServer):
            def get_request(self):
                conn, addr = super().get_request()
                accepted.append(conn)
                return conn, addr

        class Handler(BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'

            def log_message(self, *args):
                pass

            def do_POST(self):
                length = int(self.headers.get('Content-Length') or 0)
                body = json.loads(self.rfile.read(length))
                received_posts.append(body)
                if drop_after_read.is_set():
                    self.close_connection = True
                    return
                answers = {qid: {'type': 'noul', 'noul': 0.75} for qid in body['questions']}
                payload = json.dumps({'model': MODEL, 'answers': answers, 'usage': {'input_tokens': 10}}).encode()
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        server = KeepAliveServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=server.serve_forever, kwargs={'poll_interval': 0.02}, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.addCleanup(system_one._close_pool)
        url = f'http://127.0.0.1:{server.server_address[1]}/v1/systemone'

        # Separate SystemOne instances share the pooled keep-alive socket.
        for _ in range(3):
            res = SystemOne('fixture-key', url).judge({'article': {'text': 'hi'}}, {'q0': {}}, time.monotonic() + 5)
            self.assertEqual(res.reason, '')
            self.assertEqual(res.scores, {'q0': 0.75})
            self.assertEqual(res.paid_calls, 1)
        self.assertEqual(len(accepted), 1)

        # Force the server side to close the idle socket before the next call:
        # _checkout_connection detects the peer FIN before sending and opens a fresh socket.
        accepted[0].shutdown(socket.SHUT_RDWR)
        accepted[0].close()
        deadline = time.monotonic() + 1.0
        pool_key = ('http', '127.0.0.1', server.server_address[1])
        while time.monotonic() < deadline:
            with system_one._POOL_LOCK:
                bucket = system_one._POOL.get(pool_key)
                alive = bool(bucket) and system_one._is_socket_alive(bucket[-1][1])
            if not alive:
                break
            time.sleep(0.005)
        res = SystemOne('fixture-key', url).judge({'article': {'text': 'hi'}}, {'q0': {}}, time.monotonic() + 5)
        self.assertEqual(res.reason, '')
        self.assertEqual(res.scores, {'q0': 0.75})
        self.assertEqual(res.paid_calls, 1)
        self.assertEqual(len(accepted), 2)

        # If the server drops the pooled connection AFTER reading the POST body,
        # SystemOne must never resend the paid POST or hide paid_calls/input_tokens.
        posts_before = len(received_posts)
        drop_after_read.set()
        res = SystemOne('fixture-key', url).judge({'article': {'text': 'hi'}}, {'q0': {}}, time.monotonic() + 5)
        self.assertEqual(res.reason, 'transport failure')
        self.assertTrue(res.retryable)
        self.assertEqual(res.paid_calls, 1)
        self.assertEqual(res.input_tokens, system_one.MAX_TOKENS)
        self.assertEqual(len(received_posts) - posts_before, 1)
