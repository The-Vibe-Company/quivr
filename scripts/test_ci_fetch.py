"""Only a failed download may be attempted once more; tests never enter this wrapper."""
import os
import io
from pathlib import Path
import ssl
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
from urllib.error import URLError

import ci_fetch


class Fetch(unittest.TestCase):
    def test_tls_eof_retries_but_certificate_failure_stays_fatal(self):
        url = 'https://example.invalid/tokenizer.json'
        for error in (ssl.SSLEOFError(8, 'unexpected EOF'), URLError(ssl.SSLEOFError(8, 'unexpected EOF'))):
            with self.subTest(error=type(error)), \
                    mock.patch('urllib.request.urlopen', side_effect=[error, mock.mock_open(read_data=b'tokenizer')()]) as request, \
                    mock.patch('time.sleep') as delay:
                self.assertEqual(ci_fetch.fetch_url(url, 32), b'tokenizer')
                self.assertEqual(request.call_count, 2)
                delay.assert_called_once()
        certificate_error = ssl.SSLCertVerificationError(1, 'invalid certificate')
        for error in (certificate_error, URLError(certificate_error)):
            with self.subTest(error=type(error)), \
                    mock.patch('urllib.request.urlopen', side_effect=error) as request, \
                    mock.patch('time.sleep') as delay:
                with self.assertRaises(type(error)) as raised:
                    ci_fetch.fetch_url(url, 32)
                self.assertIs(raised.exception, error)
                request.assert_called_once()
                delay.assert_not_called()

    def test_cli_retries_network_failures_once_and_refuses_tests(self):
        script = Path(__file__).with_name('ci_fetch.py')
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            npm = root / 'npm'
            npm.write_text('#!/usr/bin/env python3\nimport os,pathlib,sys\np=pathlib.Path(os.environ["COUNT"])\nn=int(p.read_text())+1 if p.exists() else 1\np.write_text(str(n))\nassert os.environ["PIP_RETRIES"] == "0" and os.environ["npm_config_fetch_retries"] == "0"\nprint(os.environ["ERROR"])\nsys.exit(1)\n')
            npm.chmod(0o755)
            count = root / 'count'
            for error, expected in [('npm ERR! code ECONNRESET', '2'), ('package integrity mismatch', '1'), ('fixture.go:8: undefined: ECONNRESET', '1'), ('parser: unexpected EOF', '1'), ('Get https://example.invalid/module: unexpected EOF', '2'), ('Get "https://example.invalid/module": unexpected EOF', '2')]:
                count.unlink(missing_ok=True)
                result = subprocess.run([sys.executable, str(script), '--', 'npm', 'ci'],
                                        env={**os.environ, 'PATH':str(root)+os.pathsep+os.environ['PATH'], 'COUNT':str(count), 'ERROR':error}, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(count.read_text(), expected)
            count.unlink()
            result = subprocess.run([sys.executable, str(script), '--', 'npm', 'test'],
                                    env={**os.environ, 'PATH':str(root)+os.pathsep+os.environ['PATH'], 'COUNT':str(count), 'ERROR':'ECONNRESET'}, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(count.exists())

    def test_compose_pull_retries_only_registry_failures(self):
        command = ['docker', 'compose', 'pull', 'postgres']
        for error, retries in (
            ('toomanyrequests: You have reached your pull rate limit', True),
            ('You have reached your pull rate limit', True),
            ('error pulling image configuration: download failed after attempts=6', True),
            ('Get "https://example.invalid/v2/": TLS handshake timeout', True),
            ('Error response from daemon: Get "https://registry-1.docker.io/v2/chrislusf/seaweedfs/manifests/'
             'sha256:fc9f76fa993ad69966ffeb2f65d0318fcae39c6f8e20cf68ef7b3a5cb97769e5": '
             'unable to decode token response: context deadline exceeded '
             '(Client.Timeout or context cancellation while reading body)', True),
            ('unable to decode token response: invalid character in JSON', False),
            ('error pulling image configuration: checksum mismatch', False),
            ('error pulling image configuration: unsupported schema version', False),
            ('error pulling image configuration: x509: certificate signed by unknown authority', False),
            ('no matching manifest for linux/amd64', False),
        ):
            with self.subTest(error=error), mock.patch('sys.stdout', new_callable=io.StringIO) as output, \
                    mock.patch.object(ci_fetch.subprocess, 'run', side_effect=[
                        subprocess.CompletedProcess(command, 1, error + '\n'),
                        subprocess.CompletedProcess(command, 0, 'Pulled\n'),
                    ]) as fetch:
                self.assertEqual(ci_fetch.main(command), 0 if retries else 1)
                self.assertEqual(fetch.call_count, 2 if retries else 1)
                self.assertEqual('retrying once' in output.getvalue(), retries)

        with mock.patch('sys.stderr', new_callable=io.StringIO), mock.patch.object(ci_fetch.subprocess, 'run') as launch:
            self.assertEqual(ci_fetch.main(['docker', 'compose', 'up', '--wait']), 2)
            launch.assert_not_called()


if __name__ == '__main__':
    unittest.main()
