"""Concurrent frontend preparation and stack startup in demo.py."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import demo


class Overlap(unittest.TestCase):
    def test_build_cannot_make_the_stack_log_nonblocking(self):
        # Simulate Node changing its inherited pipe flags while Compose is logging.
        with tempfile.TemporaryDirectory() as directory:
            npm = Path(directory) / 'npm'
            npm.write_text(
                f'#!{sys.executable}\n'
                'import os, sys\n'
                'if sys.argv[1] == "run":\n'
                '    os.set_blocking(1, False)\n'
                '    print("build diagnostic")\n'
                '    sys.exit(7)\n'
            )
            npm.chmod(0o755)
            probe = (
                'import demo, subprocess, sys\n'
                'try:\n'
                '    demo.prepare_frontend(False)\n'
                'except subprocess.CalledProcessError as error:\n'
                '    sys.exit(error.returncode)\n'
            )
            read, write = os.pipe()
            with os.fdopen(read) as output:
                with os.fdopen(write, 'w') as log:
                    result = subprocess.run(
                        [sys.executable, '-c', probe], cwd=Path(__file__).parent, stdout=log,
                        env={**os.environ, 'PATH': directory, 'GITHUB_ACTIONS': 'false'},
                    )
                    self.assertEqual(result.returncode, 7)
                    self.assertTrue(os.get_blocking(write))
                self.assertIn('build diagnostic', output.read())

    def test_frontend_preparation_overlaps_stack_up(self):
        frontend_started = threading.Event()
        stack_started = threading.Event()
        seen = []

        def frontend(isolated):
            seen.append('frontend')
            frontend_started.set()
            self.assertTrue(stack_started.wait(5), 'frontend never overlapped stack.up')

        def start_stack(stack, verify, described):
            self.assertTrue(frontend_started.wait(5), 'stack.up never overlapped frontend')
            stack_started.set()
            seen.append('stack')

        with mock.patch.object(demo, 'prepare_frontend', frontend), \
                mock.patch.object(demo, 'start_stack', start_stack):
            demo.prepare_and_start(True, object(), True, 'off')

        self.assertEqual(seen, ['frontend', 'stack'])


class ErrorPropagation(unittest.TestCase):
    def test_frontend_error_propagates_after_stack_finishes(self):
        frontend_failed = threading.Event()
        stack_finished = threading.Event()

        def frontend(isolated):
            frontend_failed.set()
            raise RuntimeError('frontend failed')

        def start_stack(stack, verify, described):
            self.assertTrue(frontend_failed.wait(5), 'stack.up did not start')
            stack_finished.set()

        with mock.patch.object(demo, 'prepare_frontend', frontend), \
                mock.patch.object(demo, 'start_stack', start_stack):
            with self.assertRaisesRegex(RuntimeError, 'frontend failed'):
                demo.prepare_and_start(False, object(), False, 'off')

        self.assertTrue(stack_finished.is_set())

    def test_stack_error_propagates_after_frontend_finishes(self):
        frontend_finished = threading.Event()

        def frontend(isolated):
            frontend_finished.set()

        def start_stack(stack, verify, described):
            self.assertTrue(frontend_finished.wait(5), 'frontend did not finish')
            raise RuntimeError('stack failed')

        with mock.patch.object(demo, 'prepare_frontend', frontend), \
                mock.patch.object(demo, 'start_stack', start_stack):
            with self.assertRaisesRegex(RuntimeError, 'stack failed'):
                demo.prepare_and_start(False, object(), False, 'off')

        self.assertTrue(frontend_finished.is_set())


class Cleanup(unittest.TestCase):
    def test_stack_is_torn_down_when_either_side_fails(self):
        for failing in ('frontend', 'stack'):
            with self.subTest(failing=failing), tempfile.TemporaryDirectory() as directory:
                stack = mock.Mock()
                stack.directory = Path(directory)
                with mock.patch.object(demo, 'Stack', return_value=stack), \
                        mock.patch.object(demo, 'prepare_and_start',
                                          side_effect=RuntimeError(failing + ' failed')), \
                        mock.patch.object(sys, 'argv', ['demo.py', 'verify']):
                    with self.assertRaisesRegex(RuntimeError, failing + ' failed'):
                        demo.main()

                stack.capture.assert_called_once_with()
                stack.down.assert_called_once_with(True)
                report = json.loads((Path(directory) / 'demo-report.json').read_text())
                self.assertEqual(report['status'], 'failed')
                self.assertEqual(report['failures'], [])


if __name__ == '__main__':
    unittest.main()
