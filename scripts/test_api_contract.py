"""Owner test for rejecting schema-invalid Python fake API responses."""
import re
import time
import unittest
from unittest import mock

import api_contract
from api_contract import _contract, _resolve_route, check_response


def _legacy_matches(route_path, patterns):
    return [pattern for pattern in patterns
            if re.fullmatch('/'.join(
                '.+' if part == '{path}' and i == len(pattern.split('/')) - 1
                else '[^/]+' if part.startswith('{') else re.escape(part)
                for i, part in enumerate(pattern.split('/'))), route_path)]


def _legacy_resolve(route_path, paths):
    if route_path in paths:
        return route_path, []
    matches = _legacy_matches(route_path, paths)
    return (matches[0] if len(matches) == 1 else None), matches


def _sample_path(pattern):
    parts = pattern.split('/')
    last = len(parts) - 1
    return '/'.join(
        'nested/segments/here' if part == '{path}' and i == last
        else 'sample' if part.startswith('{') else part
        for i, part in enumerate(parts))


class RouteResolution(unittest.TestCase):
    def test_precompiled_matchers_match_legacy_resolution(self):
        paths = list(_contract()['paths'])
        probes = paths + [_sample_path(pattern) for pattern in paths] + [
            '/v0/connectors/connector_example/api/events/news',
            '/v0/connectors/connector_example/api/events/news/2026/01',
            '/v0/unknown',
        ]
        for probe in probes:
            expected_route, expected_matches = _legacy_resolve(probe, paths)
            route, matches = _resolve_route(probe)
            self.assertEqual(route, expected_route, probe)
            self.assertEqual(list(matches), expected_matches, probe)

    def test_terminal_path_absorbs_nested_segments(self):
        matcher = '/v0/connectors/{connector_id}/api/{path}'
        self.assertEqual(_resolve_route('/v0/connectors/connector_example/api/events/news')[0], matcher)
        self.assertEqual(_resolve_route('/v0/connectors/connector_example/api/events/news/2026/01')[0], matcher)
        self.assertIsNone(_resolve_route('/v0/connectors/connector_example/api')[0])

    def test_ambiguous_route_fails_instead_of_guessing(self):
        matcher = re.compile(r'/x/.+')
        self.addCleanup(api_contract._resolve_route.cache_clear)
        with mock.patch.object(api_contract, '_route_matchers',
                               return_value=(('/x/{a}', matcher), ('/x/{path}', matcher))):
            api_contract._resolve_route.cache_clear()
            with self.assertRaisesRegex(AssertionError,
                                        r"expected one contract route, got \['/x/\{a\}', '/x/\{path\}'\]"):
                check_response('GET', '/x/y', 404,
                               {'code': 'not_found', 'message': 'Missing', 'retryable': False})

    def test_unmatched_404_and_missing_method_use_router_error(self):
        error = {'code': 'not_found', 'message': 'Missing', 'retryable': False}
        self.assertEqual(check_response('GET', '/v0/unknown', 404, error), error)
        self.assertEqual(check_response('GET', '/v0/search', 405, error), error)
        with self.assertRaisesRegex(AssertionError, 'retryable'):
            check_response('GET', '/v0/unknown', 404, {'code': 'not_found', 'message': 'Missing'})
        with self.assertRaisesRegex(AssertionError, 'expected one contract route'):
            check_response('GET', '/v0/unknown', 200, error)

    def test_cached_resolution_skips_per_response_pattern_compilation(self):
        paths = list(_contract()['paths'])
        probe = '/v0/connectors/connector_example/api/events/news/2026/01'
        _resolve_route(probe)

        iterations = 200
        started = time.perf_counter()
        for _ in range(iterations):
            _legacy_resolve(probe, paths)
        recompiled_seconds = time.perf_counter() - started

        started = time.perf_counter()
        for _ in range(iterations):
            _resolve_route(probe)
        cached_seconds = time.perf_counter() - started

        self.assertLess(cached_seconds * 4, recompiled_seconds,
                        f'cached {cached_seconds:.6f}s vs recompiled {recompiled_seconds:.6f}s')


class ResponseContract(unittest.TestCase):
    def test_fake_response_must_match_its_operation(self):
        with self.assertRaisesRegex(AssertionError, r"POST /v0/search.*retrieval_profile"):
            check_response('POST', '/v0/search', 200, {'items': []})
        check_response('POST', '/v0/search', 200,
                       {'items': [], 'retrieval_profile': {'name': 'default', 'version': 'v1'}})
        # A templated route with a query string must choose the default error
        # schema, not the successful Corpus schema.
        check_response('GET', '/v0/corpora/corpus_example?limit=1', 404,
                       {'code': 'not_found', 'message': 'Missing corpus', 'retryable': False})
        check_response('POST', '/v0/connectors/connector_example/api/events/news?tag=1',
                       202, {'receipts': []})
        path = '/v0/connectors/connector_example/api/events/news'
        with self.assertRaisesRegex(AssertionError, 'media'):
            check_response('POST', path, 503, 'unavailable', 'text/plain')
        with self.assertRaisesRegex(AssertionError, 'retryable'):
            check_response('POST', path, 503, {'code': 'ingestion_unavailable', 'message': 'unavailable'})
        headers = {'Quivr-Response-Origin': 'plugin'}
        check_response('POST', path, 429, 'provider refusal', 'text/plain', headers)
        with self.assertRaisesRegex(AssertionError, 'status absent'):
            check_response('POST', path, 503, 'provider refusal', 'text/plain', headers)
        with self.assertRaises(AssertionError):
            check_response('POST', '/v0/search', 503, 'provider refusal', 'text/plain', headers)
        challenge = '/v0/connectors/connector_example/api/challenge'
        with self.assertRaisesRegex(AssertionError, '204 cannot carry'):
            check_response('GET', challenge, 204, 'body', 'text/plain', headers)
        check_response('GET', challenge, 204, '', 'text/plain', headers)


if __name__ == '__main__':
    unittest.main()
