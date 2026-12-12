#!/usr/bin/env python3
"""Run the browser demo against an isolated, real local core."""
import argparse
from concurrent.futures import ThreadPoolExecutor, wait
from contextlib import suppress
import hashlib
import json
import os
import platform
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import urllib.request
import uuid
import ci_dependencies
import connector_plugin
import demo_journeys
import demo_perf
import fake_feeds
import gotest
import subscription_plugin
import verify_report
from local import ROOT, Stack, port, run


UNIT_TEST_TIMEOUT = 60
BROWSER_TEST_TIMEOUT = 420


def ci_dependencies_installed():
    # The Ubuntu x64 demo job runs npm ci in this checkout before verify.
    # Local installs may have different npm options or hand-edited packages.
    if not ci_dependencies.in_github_actions():
        return False
    if (platform.system(), platform.machine(), platform.libc_ver()[0]) != ('Linux', 'x86_64', 'glibc'):
        return False
    search = ROOT / 'quivr-search'
    lock = search / 'package-lock.json'
    installed_lock = search / 'node_modules/.package-lock.json'
    try:
        newest_input = max(path.stat().st_mtime_ns for path in (lock, search / 'package.json'))
        if installed_lock.stat().st_mtime_ns < newest_input:
            return False
        expected = json.loads(lock.read_text())['packages']
        installed = json.loads(installed_lock.read_text())['packages']
    except (OSError, ValueError, KeyError):
        return False

    # npm omits other platforms' bindings from its hidden lockfile. Check the
    # native bindings for this runner even though npm marks them as optional.
    runner = {'os': 'linux', 'cpu': 'x64', 'libc': 'glibc'}
    required = {
        path for path, package in expected.items()
        if path and (not package.get('optional')
                     or all(value in package.get(field, [value]) for field, value in runner.items()))
    }
    fields = ('version', 'resolved', 'integrity')
    return (
        (search / 'node_modules/.bin/playwright').is_file()
        and required <= installed.keys()
        and all(path in expected and (search / path).is_dir()
                and all(package.get(field) == expected[path].get(field) for field in fields)
                for path, package in installed.items())
    )


def chromium_installed():
    # Ask the installed Playwright version for the platform-specific paths,
    # including the headless shell used by the demo and its FFmpeg dependency.
    probe = '''
        const fs = require('node:fs');
        const path = require('node:path');
        const load = require('node:module').createRequire(path.resolve('quivr-search/package.json'));
        const { registry } = load('playwright-core/lib/coreBundle').registry;
        for (const name of ['chromium', 'chromium-headless-shell', 'ffmpeg']) {
            const browser = registry.findExecutable(name);
            const executable = browser.executablePath();
            if (!fs.statSync(executable).isFile()) process.exit(1);
            fs.accessSync(executable, fs.constants.X_OK);
            fs.accessSync(path.join(browser.directory, 'INSTALLATION_COMPLETE'));
        }
    '''
    return subprocess.run(['node', '-e', probe], cwd=ROOT,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0


def stop_test_processes(tests):
    # Playwright needs time to close Chromium, which runs in its own group.
    with suppress(ProcessLookupError):
        os.killpg(tests.pid, signal.SIGTERM)
        try:
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline:
                tests.poll()
                os.killpg(tests.pid, 0)
                time.sleep(.1)
        finally:
            os.killpg(tests.pid, signal.SIGKILL)


def run_frontend_tests(command, env, timeout, log=None):
    # Terminate the runner and its workers together on timeout or interruption.
    with subprocess.Popen(command, cwd=ROOT, env=env, stdout=log, stderr=log,
                          start_new_session=True) as tests:
        try:
            code = tests.wait(timeout=timeout)
        except (subprocess.TimeoutExpired, KeyboardInterrupt):
            stop_test_processes(tests)
            raise
        if code:
            raise subprocess.CalledProcessError(code, command)


def frontend_step(runner, command):
    # Node can mark an inherited pipe nonblocking while stack.up() writes to it.
    # Give each step its own log and forward diagnostics even on failure.
    with tempfile.TemporaryFile(mode='w+', errors='replace') as log:
        try:
            runner(command, stdout=log, stderr=subprocess.STDOUT)
        finally:
            log.seek(0)
            shutil.copyfileobj(log, sys.stdout)
            sys.stdout.flush()


def prepare_frontend(isolated):
    if ci_dependencies_installed():
        print('Reusing quivr-search dependencies installed by CI', flush=True)
    else:
        frontend_step(ci_dependencies.run_dependency, ['npm', 'ci', '--prefix', 'quivr-search'])
    frontend_step(run, ['npm', 'run', 'build', '--prefix', 'quivr-search'])
    if isolated and not chromium_installed():
        frontend_step(ci_dependencies.run_dependency,
                      ['quivr-search/node_modules/.bin/playwright', 'install', 'chromium'])


def start_stack(stack, verify, described):
    # The Alertes tab needs the alerts plugin, whatever QUIVR_ALERTS says. Described
    # alerts are judged by the fake System One server in verification, by TypeSafe
    # in `make demo` when TYPESAFE_API_KEY is set, and are not offered otherwise.
    subscription_plugin.select(stack, True, described)
    # The demo's feeds need the first-party connector plugins, whatever QUIVR_<ID> says.
    connector_plugin.select_first_party(stack, [row['id'] for row in connector_plugin.FIRST_PARTY])
    stack.up()


def prepare_and_start(isolated, stack, verify, described):
    # The frontend build and Playwright install never touch the local stack, so run
    # them alongside stack.up(). Wait for both before propagating an error so the
    # caller's finally block always tears the stack down deterministically.
    with ThreadPoolExecutor(max_workers=2) as pool:
        frontend = pool.submit(prepare_frontend, isolated)
        stack_up = pool.submit(start_stack, stack, verify, described)
        wait([frontend, stack_up])
        for future in (frontend, stack_up):
            future.result()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('command', choices=['dev', 'verify', 'perf', 'journeys', 'reset'])
    args = parser.parse_args()
    verify = args.command == 'verify'
    # verify, perf and journeys run on a stack of their own, removed afterwards.
    isolated = args.command in ('verify', 'perf', 'journeys')
    suffix = uuid.uuid4().hex[:10] if isolated else hashlib.sha256(str(ROOT).encode()).hexdigest()[:10]
    stack = Stack(f'quivr-demo-{args.command}-' + suffix if isolated else 'quivr-demo-' + suffix)
    stack.verifying = isolated
    if args.command == 'reset':
        stack.down(True)
        return
    process = None
    started = time.monotonic()
    status = 'failed'
    browser_report = stack.directory / 'playwright.json'
    failures = []
    def interrupted(*_):
        raise KeyboardInterrupt()
    signal.signal(signal.SIGTERM, interrupted)
    try:
        described = subscription_plugin.described_mode(verify)
        prepare_and_start(isolated, stack, verify, described)
        demo_port = port() if isolated else int(os.environ.get('DEMO_PORT', '5183'))
        demo_password = secrets.token_hex(24) if isolated else os.environ.get('DEMO_PASSWORD', '')
        env = {**os.environ, 'HOST': '127.0.0.1', 'PORT': str(demo_port),
               'QUIVR_API_URL': f"http://127.0.0.1:{stack.state['api_port']}",
               'QUIVR_API_KEY': stack.state['demo'], 'DEMO_PASSWORD': demo_password,
               'DEMO_SECURE_COOKIE': 'false', 'DEMO_STATE_FILE': str(stack.directory / 'demo-state.json'),
               # Keyword alerts use the pinned plugin and read Matches through the API.
               'QUIVR_DEMO_ALERTS_EVALUATOR': subscription_plugin.KEYWORD_EVALUATOR,
               'DEMO_DESCRIBED_ALERTS': 'true' if described != 'off' else ''}
        feeds_url = None
        if verify:
            # The Admin tab rereads the engine's rollups as often as the stack writes them (OBSERVABILITY_OVERRIDES).
            env['DEMO_STATS_MS'] = '200'
        if isolated:
            # Browser tests and the performance corpus use feeds from a local test site, never the internet.
            feeds_server, feeds_url = fake_feeds.start(port=port())
            env.update(DEMO_FEED_PRIVATE_ORIGINS=feeds_url, DEMO_FEED_SUGGESTIONS=json.dumps([
                {'title': 'Fil continu exemple', 'url': feeds_url + '/feeds/ticker.xml?run=suggested'},
                {'title': 'La Revue exemple — Monde', 'url': feeds_url + '/feeds/world.xml?run=suggested'}]))
        base = f'http://127.0.0.1:{demo_port}'
        with (stack.directory / 'demo-server.log').open('w') as log:
            process = subprocess.Popen(['node', str(ROOT / 'quivr-search/server.mjs')], env=env, stdout=log, stderr=log)
        deadline = time.monotonic() + 10
        while True:
            if process.poll() is not None:
                raise RuntimeError('demo server failed; inspect demo-server.log')
            try:
                with urllib.request.urlopen(base + '/healthz', timeout=1):
                    break
            except OSError:
                if time.monotonic() > deadline:
                    raise RuntimeError('demo readiness timed out')
                time.sleep(.1)
        if verify:
            test_env = {**os.environ, 'QUIVR_DEMO_URL': base, 'QUIVR_DEMO_PASSWORD': demo_password, 'QUIVR_DEMO_FEEDS_URL': feeds_url,
                        'QUIVR_DEMO_ARTIFACTS': str(stack.directory / 'browser')}
            print('Running frontend unit tests', flush=True)
            try:
                run_frontend_tests(['npm', 'run', 'test:unit', '--prefix', 'quivr-search'], test_env, UNIT_TEST_TIMEOUT)
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as error:
                message = (f'Unit test process exceeded {error.timeout}s' if isinstance(error, subprocess.TimeoutExpired)
                           else f'Unit test runner exited with status {error.returncode}')
                failures = [{'test': 'Frontend unit tests', 'seconds': None,
                             'excerpt': f'{message}. See the unit reporter output in the job log.'}]
                raise

            # The JSON report names each failed spec and times every spec (THE-755); list stays in browser.log.
            test_env['PLAYWRIGHT_JSON_OUTPUT_NAME'] = str(browser_report)
            browser_log = stack.directory / 'browser.log'
            command = ['npm', 'run', 'test:browser', '--prefix', 'quivr-search', '--', '--reporter=list,json']
            try:
                with browser_log.open('w') as log:
                    run_frontend_tests(command, test_env, BROWSER_TEST_TIMEOUT, log)
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as error:
                if isinstance(error, subprocess.TimeoutExpired):
                    test = f'Playwright timed out after {error.timeout}s'
                else:
                    test = 'Playwright'
                    failures = verify_report.browser_results(browser_report)[1]
                if not failures:
                    with browser_log.open('rb') as log:
                        size = log.seek(0, os.SEEK_END)
                        log.seek(max(0, size - 16_384))
                        excerpt = gotest.excerpt(log.read().decode(errors='replace').splitlines())
                    failures = [{'test': test, 'seconds': None, 'excerpt': excerpt}]
                for failure in failures:
                    failure['log'] = str(browser_log)
                    indented = '\n'.join('    ' + line for line in failure['excerpt'].splitlines())
                    with suppress(BrokenPipeError):
                        print(f"\n--- FAIL: {failure['test']} (log {browser_log})\n{indented}", flush=True)
                raise
        elif args.command == 'perf':
            demo_perf.run(base, demo_password, feeds_url, stack.directory, ROOT)
        elif args.command == 'journeys':
            demo_journeys.run(base, demo_password, feeds_url, ROOT)
        else:
            print(f'Demo: {base} — Ctrl+C to stop; texts persist until make demo-reset.', flush=True)
            process.wait()
        status = 'passed'
    except KeyboardInterrupt:
        if isolated:
            raise
    finally:
        if process is not None and process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
        try:
            stack.capture()
        finally:
            stack.down(isolated)
        # perf and journeys write their own reports; no return here, which would swallow a failure.
        if args.command not in ('perf', 'journeys'):
            (stack.directory / 'demo-report.json').write_text(json.dumps({
                'status': status, 'duration_seconds': round(time.monotonic() - started, 3),
                'scope': 'Real core + production demo facade + Chromium browser and HTTP tests',
                'tests': verify_report.browser_results(browser_report)[0], 'failures': failures,
            }, indent=2))
        print('Demo artifacts:', stack.directory)


if __name__ == '__main__':
    main()
