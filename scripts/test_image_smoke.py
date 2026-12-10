"""Deterministic checks for image smoke matching, retries and request reuse."""
import contextlib
import io
import json
import pathlib
import unittest
from unittest import mock

if __package__:
    from . import image_smoke as smoke
else:
    import image_smoke as smoke


def response(payload):
    return contextlib.closing(io.BytesIO(json.dumps(payload).encode()))


class Clock:
    def __init__(self):
        self.now = 0.0
        self.slept = []

    def monotonic(self):
        return self.now

    def sleep(self, seconds):
        self.slept.append(seconds)
        self.now += seconds


class ForbiddenTools(unittest.TestCase):
    def test_compiled_pattern_matches_the_original_build_tool_names(self):
        for name in ('pip', 'pip3', 'pip3.11', 'python-config', 'python3.11-config',
                     'apt', 'apt-get', 'dpkg', 'dpkg-query'):
            with self.subTest(name=name):
                self.assertIsNotNone(smoke._FORBIDDEN_TOOL.fullmatch(name))
        for name in ('python3.11', 'pipx', 'pipeline', 'aptitude', 'pip.conf'):
            with self.subTest(name=name):
                self.assertIsNone(smoke._FORBIDDEN_TOOL.fullmatch(name))

    def test_helper_keeps_binary_directories_and_special_cases(self):
        forbidden = ('/usr/bin/go', '/usr/sbin/gcc', '/usr/bin/g++', '/usr/bin/cc', '/usr/bin/make',
                     '/usr/local/bin/pip3.11', '/usr/local/bin/python3.11-config',
                     '/usr/local/bin/apt-get', '/usr/local/bin/dpkg-query',
                     '/usr/bin/python-config.py', '/opt/ensurepip/_bundled/pip')
        allowed = ('/opt/go/bin', '/usr/bin/python3.11', '/usr/bin/pipx', '/usr/bin/aptitude',
                   '/opt/tools/make', '/usr/bin/make-wrapper')
        for path in forbidden:
            with self.subTest(path=path):
                self.assertTrue(smoke.forbidden_tool(pathlib.PurePosixPath(path)))
        for path in allowed:
            with self.subTest(path=path):
                self.assertFalse(smoke.forbidden_tool(pathlib.PurePosixPath(path)))

    def test_helper_uses_the_module_level_pattern(self):
        with mock.patch.object(smoke.re, 'fullmatch', side_effect=AssertionError('regex compiled per path')):
            self.assertTrue(smoke.forbidden_tool(pathlib.PurePosixPath('/usr/bin/pip3')))


class Discovery(unittest.TestCase):
    def test_reuses_one_signed_request_and_throttles_running_inspects(self):
        clock = Clock()
        request = object()
        failures = [OSError('not ready') for _ in range(6)]
        with mock.patch.object(smoke.time, 'monotonic', clock.monotonic), \
                mock.patch.object(smoke.time, 'sleep', clock.sleep), \
                mock.patch.object(smoke, 'signed_request', return_value=request) as signed, \
                mock.patch.object(smoke.urllib.request, 'urlopen',
                                  side_effect=[*failures, response({'manifest_digest': 'sha256:abc'})]) as request_url, \
                mock.patch.object(smoke, 'docker', return_value='true') as docker, \
                mock.patch.object(smoke, 'container_logs') as logs:
            discovery = smoke.wait_for_discovery('127.0.0.1:1234', 'plugin', b'secret', 'container')
        self.assertEqual(discovery, {'manifest_digest': 'sha256:abc'})
        signed.assert_called_once_with('127.0.0.1:1234', 'plugin', b'secret')
        self.assertTrue(all(call.args[0] is request for call in request_url.call_args_list))
        self.assertEqual(docker.call_count, 2)
        self.assertEqual(clock.slept, [smoke._DISCOVERY_RETRY_SECONDS] * 6)
        logs.assert_not_called()

    def test_stopped_container_keeps_its_error_diagnostic(self):
        clock = Clock()
        with mock.patch.object(smoke.time, 'monotonic', clock.monotonic), \
                mock.patch.object(smoke.time, 'sleep', clock.sleep), \
                mock.patch.object(smoke, 'signed_request', return_value=object()) as signed, \
                mock.patch.object(smoke.urllib.request, 'urlopen', side_effect=OSError('refused')), \
                mock.patch.object(smoke, 'docker', return_value='false') as docker, \
                mock.patch.object(smoke, 'container_logs', return_value='container output') as logs:
            with self.assertRaisesRegex(RuntimeError, 'plugin did not serve discovery: container output'):
                smoke.wait_for_discovery('127.0.0.1:1234', 'plugin', b'secret', 'container')
        signed.assert_called_once()
        docker.assert_called_once_with('inspect', '--format', '{{.State.Running}}', 'container')
        logs.assert_called_once_with('container')

    def test_deadline_skips_the_running_inspect_and_keeps_the_timeout(self):
        with mock.patch.object(smoke.time, 'monotonic', side_effect=[0.0, float(smoke._DISCOVERY_TIMEOUT)]), \
                mock.patch.object(smoke.time, 'sleep') as sleep, \
                mock.patch.object(smoke, 'signed_request', return_value=object()), \
                mock.patch.object(smoke.urllib.request, 'urlopen', side_effect=OSError('refused')), \
                mock.patch.object(smoke, 'docker') as docker, \
                mock.patch.object(smoke, 'container_logs', return_value='container output'):
            with self.assertRaisesRegex(RuntimeError, 'plugin did not serve discovery: container output'):
                smoke.wait_for_discovery('127.0.0.1:1234', 'plugin', b'secret', 'container')
        docker.assert_not_called()
        sleep.assert_not_called()

    def test_invalid_discovery_json_keeps_its_error_diagnostic(self):
        clock = Clock()
        with mock.patch.object(smoke.time, 'monotonic', clock.monotonic), \
                mock.patch.object(smoke, 'signed_request', return_value=object()) as signed, \
                mock.patch.object(smoke.urllib.request, 'urlopen',
                                  return_value=contextlib.closing(io.BytesIO(b'{'))), \
                mock.patch.object(smoke, 'docker') as docker, \
                mock.patch.object(smoke, 'container_logs', return_value='container output') as logs:
            with self.assertRaisesRegex(RuntimeError, 'invalid discovery JSON: container output'):
                smoke.wait_for_discovery('127.0.0.1:1234', 'plugin', b'secret', 'container')
        signed.assert_called_once()
        docker.assert_not_called()
        logs.assert_called_once_with('container')


if __name__ == '__main__':
    unittest.main()
