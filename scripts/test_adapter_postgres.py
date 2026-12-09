"""make adapter-postgres isolation and cleanup (THE-699).

These run without Docker: Compose and `go test` are replaced by recorders, so
they prove which project is started and removed on success, failure and
interrupt. The live proof is `make adapter-postgres` itself (CI job
adapter-postgres).
"""
import io, json, os, shutil, stat, sys, unittest
from pathlib import Path
from unittest import mock

with mock.patch.object(sys, 'path', [str(Path(__file__).resolve().parent), *sys.path]):
    import adapter_postgres as ap
    import verify_report as vr


class Recorder:
    """Stands in for one project's Compose calls; `fail` names the subcommand that fails."""
    def __init__(self, fail=None, raises=None):
        self.calls, self.fail, self.raises = [], fail, raises

    def __call__(self, *args, **kwargs):
        self.calls.append(args)
        if args[0] == self.fail:
            raise self.raises or RuntimeError(args[0] + ' failed')
        if args[0] == 'port':
            return mock.Mock(stdout='127.0.0.1:54321\n')
        if 'stdout' in kwargs and hasattr(kwargs['stdout'], 'write'):
            kwargs['stdout'].write('captured ' + args[0] + '\n')
        return mock.Mock(stdout='')

    def verbs(self):
        return [c[0] for c in self.calls]


class AdapterPostgres(unittest.TestCase):
    def setUp(self):
        self.projects = []
        for stream in ('stdout', 'stderr'):
            patcher = mock.patch('sys.' + stream, io.StringIO())
            patcher.start()
            self.addCleanup(patcher.stop)

    def tearDown(self):
        for p in self.projects:
            shutil.rmtree(p.directory, ignore_errors=True)

    def project(self, recorder):
        p = ap.Project()
        self.projects.append(p)
        p.compose = recorder
        return p

    def test_each_run_has_its_own_project_secret_and_private_directory(self):
        a, b = self.project(Recorder()), self.project(Recorder())
        self.assertNotEqual(a.name, b.name)
        self.assertTrue(a.name.startswith('quivr-adapter-pg-'))
        self.assertNotEqual(a.password, b.password)
        self.assertGreaterEqual(len(a.password), 32)
        self.assertEqual(stat.S_IMODE(a.directory.stat().st_mode), 0o700)

    def test_config_names_only_this_database_and_stays_private(self):
        p = self.project(Recorder())
        config = p.start()
        self.assertEqual(json.loads(config.read_text()), {'database_url': f'postgres://quivr:{p.password}@127.0.0.1:54321/quivr?sslmode=disable'})
        self.assertEqual(stat.S_IMODE(config.stat().st_mode), 0o600)
        self.assertEqual(p.compose.calls[0], ('up', '-d', '--wait', '--wait-timeout', '120', 'postgres'))

    def test_ci_gives_only_the_adapter_database_more_cpu(self):
        for github_actions in ('true', 'false'):
            with self.subTest(github_actions=github_actions), \
                    mock.patch.dict(os.environ, {'GITHUB_ACTIONS': github_actions}), \
                    mock.patch.object(ap.subprocess, 'run') as compose:
                project = ap.Project()
                self.projects.append(project)
                project.compose('up', 'postgres')
                files = ['-f', ap.COMPOSE]
                if github_actions == 'true':
                    override = project.directory / 'ci-resources.json'
                    self.assertEqual(json.loads(override.read_text()), {
                        'services': {'postgres': {'deploy': {'resources': {'limits': {'cpus': '2'}}}}},
                    })
                    files.extend(['-f', str(override)])
                self.assertEqual(compose.call_args.args[0],
                                 ['docker', 'compose', '-p', project.name, *files, 'up', 'postgres'])

    def run_main(self, recorder, tests):
        p = self.project(recorder)
        with mock.patch.object(ap.Project, 'test', tests), mock.patch.object(ap, 'Project', return_value=p):
            return p, ap.main([])

    def test_success_captures_logs_then_removes_only_its_project(self):
        p, code = self.run_main(Recorder(), lambda self, config, args: None)
        self.assertEqual(code, 0)
        self.assertEqual(p.compose.verbs()[-3:], ['logs', 'ps', 'down'])
        self.assertEqual(p.compose.calls[-1], ('down', '--volumes'))
        self.assertTrue((p.directory / 'postgres.log').exists())
        self.assertFalse((p.directory / 'config.json').exists(), 'credentials outlive the database')

    def test_tuning_runs_after_both_settings_checks_without_another_restart(self):
        compose = mock.Mock(wraps=Recorder())
        p = self.project(compose)
        p.start()

        smoke = (ap.ROOT / 'deploy/postgres/check-settings.sql').read_text()
        psql = ('exec', '-T', 'postgres', 'psql', '-U', 'quivr', '-d', 'quivr')
        smoke_call = mock.call(*psql, input=smoke, text=True)
        tune_call = mock.call(
            *psql, '-v', 'ON_ERROR_STOP=1',
            '-c', "ALTER SYSTEM SET synchronous_commit = 'off'",
            '-c', "ALTER SYSTEM SET wal_writer_delay = '200ms'",
            '-c', "ALTER ROLE quivr SET synchronous_commit = 'off'",
            '-c', 'SELECT pg_reload_conf()',
        )
        lifecycle = [call for call in compose.call_args_list
                     if call in (smoke_call, tune_call) or call.args[0] == 'restart']
        self.assertEqual(lifecycle, [smoke_call, mock.call('restart', 'postgres'), smoke_call, tune_call])

    def test_parallelism_defaults_only_without_an_explicit_flag(self):
        p = self.project(Recorder())
        for flags, expected in (
            (['-race'], ['-parallel=3', '-race']),
            (['-parallel', '4'], ['-parallel', '4']),
            (['-parallel=2', '-race'], ['-parallel=2', '-race']),
            (['--test.parallel=1'], ['--test.parallel=1']),
        ):
            with self.subTest(flags=flags), mock.patch.object(ap.subprocess, 'Popen') as popen:
                popen.return_value.stdout = iter(())
                popen.return_value.wait.return_value = 0
                p.test(p.directory / 'config.json', flags)
                self.assertEqual(popen.call_args.args[0],
                                 [ap.GO, 'test', '-count=1', *expected, ap.PACKAGES])

    def test_failed_tests_still_capture_and_clean_up(self):
        def failing(self, config, args):
            raise ap.subprocess.CalledProcessError(1, 'go test')
        p, code = self.run_main(Recorder(), failing)
        self.assertEqual(code, 1)
        self.assertEqual(p.compose.verbs()[-3:], ['logs', 'ps', 'down'])

    def test_failed_start_still_cleans_up(self):
        p, code = self.run_main(Recorder(fail='up'), lambda self, config, args: None)
        self.assertEqual(code, 1)
        self.assertEqual(p.compose.verbs()[-1], 'down')

    def test_interrupt_cleans_up_and_reports_interruption(self):
        def interrupted(self, config, args):
            raise KeyboardInterrupt
        p, code = self.run_main(Recorder(), interrupted)
        self.assertEqual(code, 130)
        self.assertEqual(p.compose.verbs()[-1], 'down')

    def test_sigterm_cleans_up(self):
        def terminated(self, config, args):
            raise vr.Interrupted()
        p, code = self.run_main(Recorder(), terminated)
        self.assertEqual(code, 130)
        self.assertEqual(p.compose.verbs()[-1], 'down')

    def test_keep_on_failure_keeps_the_project(self):
        def failing(self, config, args):
            raise ap.subprocess.CalledProcessError(1, 'go test')
        with mock.patch.dict(os.environ, {'QUIVR_KEEP_ON_FAILURE': '1'}):
            p, code = self.run_main(Recorder(), failing)
        self.assertEqual(code, 1)
        self.assertNotIn('down', p.compose.verbs())

    def test_logs_are_redacted(self):
        p = self.project(Recorder())
        def leaky(self, config, args):
            (self.directory / 'adapter-postgres.log').write_text('dsn ' + self.password + '\n')
        with mock.patch.object(ap.Project, 'test', leaky), mock.patch.object(ap, 'Project', return_value=p):
            ap.main([])
        self.assertNotIn(p.password, (p.directory / 'adapter-postgres.log').read_text())


if __name__ == '__main__':
    unittest.main()
