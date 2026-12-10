"""Attempt a dependency fetch at most twice, only after a recognizable network failure.

Use this around downloads/installations, never a build or test command. Integrity,
resolution, compilation and test failures do not qualify for another attempt.
"""
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
import errno
import http.client
import os
from pathlib import Path
import re
import socket
import ssl
import subprocess
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
import urllib.request

NETWORK = re.compile(
    r'ECONNRESET|ETIMEDOUT|EAI_AGAIN|ECONNREFUSED|ENETUNREACH|connection (?:reset|timed out|refused)'
    r'|temporary failure in name resolution|TLS handshake timeout'
    r'|(?:Get|Post|Head) "?https?://[^\n]+(?:unexpected EOF|i/o timeout)'
    r'|unable to decode token response: context deadline exceeded\b'
    r'|HTTP(?:Error:\s*|/\S*\s+| error\s+)(?:408|429|500|502|503|504)\b'
    r'|408 Request Timeout|429 Too Many Requests|500 Internal Server Error|502 Bad Gateway'
    r'|503 Service Unavailable|504 Gateway Timeout'
    r'|toomanyrequests|pull rate limit|error pulling image configuration',
    re.I,
)
NON_NETWORK = re.compile(
    r'(?:^|\n)(?:#\s+\S+|[^\s:]+\.(?:go|c|h)(?::\d+){1,2}:)'
    r'|EINTEGRITY|(?:hash(?:es)?|checksum|digest) (?:do(?:es)? not match|mismatch)|SECURITY ERROR'
    r'|filesystem layer verification failed'
    r'|Failed building wheel|Could not find a version that satisfies|No matching distribution found'
    r'|401 Unauthorized|403 Forbidden|404 Not Found|410 Gone'
    r'|\b(?:unauthorized|denied|manifest unknown|name unknown|unsupported (?:media type|schema)|schema\s*1|x509|certificate verify failed)\b',
    re.I,
)
HTTP_TRANSIENT = {408, 429, 500, 502, 503, 504}
TRANSIENT_ERRNOS = {errno.ECONNRESET, errno.ETIMEDOUT, errno.ECONNREFUSED, errno.ENETUNREACH, socket.EAI_AGAIN}
MAX_RETRY_DELAY = 60
PREFIXES = [('npm', 'ci'), ('npm', 'install'), ('pip', 'install'), ('python3', '-m', 'pip', 'install'), ('python', '-m', 'pip', 'install'),
            ('python3', '-m', 'pip', 'download'),
            ('go', 'mod', 'download'), ('go', 'install'), ('docker', 'pull'), ('docker', 'compose', 'pull'),
            ('playwright', 'install', 'chromium')]


def retry_delay(retry_after):
    if retry_after:
        try:
            if re.fullmatch(r'[0-9]+', retry_after.strip()):
                return int(retry_after)
            date = parsedate_to_datetime(retry_after)
            return max(0, (date - datetime.now(timezone.utc)).total_seconds())
        except (ValueError, TypeError, OverflowError):
            pass
    return 1


def fetch_url(url, limit):
    for attempt in range(2):
        try:
            with urllib.request.urlopen(url, timeout=60) as response:
                return response.read(limit + 1)
        except (HTTPError, URLError, OSError, http.client.HTTPException) as error:
            if isinstance(error, HTTPError):
                status = f'HTTP {error.code}'
                transient = error.code in HTTP_TRANSIENT
                delay = retry_delay(error.headers.get('Retry-After'))
                error.close()
            else:
                reason = error.reason if isinstance(error, URLError) else error
                status = type(reason).__name__
                transient = (isinstance(reason, (TimeoutError, ssl.SSLEOFError, http.client.IncompleteRead,
                                                 http.client.RemoteDisconnected))
                             or getattr(reason, 'errno', None) in TRANSIENT_ERRNOS)
                delay = retry_delay(None)
            if attempt or not transient or delay > MAX_RETRY_DELAY:
                raise
            print(f'{urlsplit(url).hostname}: {status}; retrying once in {delay:.3g}s', file=sys.stderr)
            time.sleep(delay)


def _retry_fetch(fetch):
    for attempt in range(2):
        result = fetch()
        print(result.stdout, end='', flush=True)
        if result.returncode == 0 or attempt or NON_NETWORK.search(result.stdout) or not NETWORK.search(result.stdout):
            return result
        header = re.search(r'^Retry-After:\s*([^\r\n]+)', result.stdout, re.I | re.M)
        delay = retry_delay(header.group(1)) if header else 0
        if delay > MAX_RETRY_DELAY:
            return result
        print(f'Network download failure: retrying once in {delay:.3g}s', flush=True)
        if delay:
            time.sleep(delay)


def pull_compose(compose, *services):
    """Fetch images using the stack's Compose project, files, and environment."""
    result = _retry_fetch(lambda: compose(
        'pull', '--policy', 'missing', '--include-deps', *services,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=300, check=False,
    ))
    result.check_returncode()


def main(argv=None):
    command = list(sys.argv[1:] if argv is None else argv)
    if command[:1] == ['--']:
        command.pop(0)
    normalized = [Path(command[0]).name, *command[1:]] if command else []
    if normalized and normalized[0].startswith('python3.'):
        normalized[0] = 'python3'
    if not any(tuple(normalized[:len(prefix)]) == prefix for prefix in PREFIXES):
        print('ci_fetch accepts dependency downloads/installations only', file=sys.stderr)
        return 2
    # Disable nested pip/npm retry loops: this wrapper owns the single retry.
    environment = {**os.environ, 'PIP_RETRIES': '0', 'npm_config_fetch_retries': '0'}
    try:
        result = _retry_fetch(lambda: subprocess.run(
            command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=300, env=environment,
        ))
    except subprocess.TimeoutExpired:
        print('Dependency fetch exceeded its 300-second deadline', file=sys.stderr)
        return 1
    return result.returncode


if __name__ == '__main__':
    sys.exit(main())
