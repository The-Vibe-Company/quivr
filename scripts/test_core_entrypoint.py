"""The Railway core entrypoint: credential_key only when configured, connector and alert features only on opt-in,
and a worker that runs its plugin sidecars and stops with them."""
import importlib.util
import json
import os
import pathlib
import re
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = pathlib.Path(__file__).resolve().parent.parent
ENTRYPOINT = ROOT / 'deploy' / 'railway' / 'core-entrypoint.py'
spec = importlib.util.spec_from_file_location('core_entrypoint', ENTRYPOINT)
core_entrypoint = importlib.util.module_from_spec(spec)
spec.loader.exec_module(core_entrypoint)

# Obvious placeholder values; no real deployment variable is read.
ENV = {'QUIVR_API_KEY': 'placeholder-api-key', 'DATABASE_URL': 'postgres://placeholder',
       'QUIVR_CURSOR_KEY': 'placeholder-cursor-key', 'TEMPORAL_ADDRESS': 'temporal:7233',
       'WEAVIATE_URL': 'http://weaviate', 'TEI_URL': 'http://tei', 'S3_ENDPOINT': 'http://s3',
       'S3_ACCESS_KEY': 'placeholder-access', 'S3_SECRET_KEY': 'placeholder-secret'}


def negotiated_plugin_api(api_range):
    """The highest supported Plugin API the range admits, as the engine negotiates it (None if none):
    signing is required when that version speaks signed_calls (0.14), even for a range starting earlier."""
    generated = (ROOT / 'sdks' / 'python' / 'src' / 'quivr_plugin' / 'api_versions.py').read_text()
    supported = re.search(r'SUPPORTED_PLUGIN_API_VERSIONS = \(([^)]*)\)', generated).group(1)
    versions = [tuple(int(n) for n in v.split('.')) for v in re.findall(r'"([0-9.]+)"', supported)]
    tests = {'>=': lambda v, b: v >= b, '>': lambda v, b: v > b, '<=': lambda v, b: v <= b,
             '<': lambda v, b: v < b, '=': lambda v, b: v == b}
    comparators = [(op or '=', tuple(int(n) for n in bound.split('.')))
                   for op, bound in re.findall(r'(>=|<=|>|<|=)?\s*(\d+\.\d+\.\d+)', api_range)]
    admitted = [v for v in versions if all(tests[op](v, bound) for op, bound in comparators)]
    return max(admitted) if admitted else None


class CoreEntrypointTest(unittest.TestCase):
    def test_weaviate_transport_is_optional_and_keeps_the_address(self):
        self.assertNotIn('weaviate_grpc_address', core_entrypoint.build_config(ENV))
        self.assertNotIn('weaviate_grpc_address', core_entrypoint.build_config({**ENV, 'WEAVIATE_GRPC_ADDRESS': ' '}))
        env = {**ENV, 'WEAVIATE_GRPC_ADDRESS': ' weaviate:50051 '}
        self.assertEqual(core_entrypoint.build_config(env)['weaviate_grpc_address'], 'weaviate:50051')

    def test_single_machine_uses_private_cpu_provider_without_query_recording(self):
        env = {**ENV, 'QUIVR_SINGLE_MACHINE': '1', 'QUIVR_ORGANIZATION': 'example',
               'QUIVR_DEMO_EMBEDDING': 'gemma', 'QUIVR_DEMO_CORE_INGEST': '0',
               'EMBED_URL': 'http://embeddings:8080', 'EMBED_API_KEY': 'fixture-local-key',
               'QUIVR_OPERATOR_KEY': 'fixture-operator'}
        config = core_entrypoint.build_config(env)
        keys = core_entrypoint.engine_api_keys(env)
        self.assertEqual(keys[env['QUIVR_API_KEY']]['organization'], 'example')
        self.assertEqual(keys['fixture-operator']['organization'], 'example')
        self.assertFalse(config['observability']['record_query_text'])
        pins = [p for p in config['plugins'] if p['manifest'] == core_entrypoint.HOSTED_MANIFEST]
        self.assertEqual(pins[0]['configuration']['base_url'], 'http://embeddings:8080/v1')
        self.assertEqual(pins[0]['configuration']['batch_size'], 1)
        self.assertEqual(pins[0]['configuration']['max_concurrent_requests'], 1)
        self.assertEqual(config['ingestion']['default'], 'multimodal.embed')
        for endpoint in ('http://example.org:8080', 'http://embeddings:8080/path', 'http://user@embeddings:8080'):
            with self.subTest(endpoint=endpoint), self.assertRaises(ValueError):
                core_entrypoint.build_config({**env, 'EMBED_URL': endpoint})
        with self.assertRaises(ValueError):
            core_entrypoint.build_config({**env, 'QUIVR_SINGLE_MACHINE': '0'})
        self.assertTrue(core_entrypoint.build_config(ENV)['observability']['record_query_text'])

    def test_runtime_allows_workers_ten_minutes_for_api_migrations(self):
        self.assertEqual(core_entrypoint.build_config(ENV)['migration_wait'], '10m')

    def test_compose_api_delegates_migrations_to_the_one_shot_role(self):
        for external in ('0', '1'):
            with self.subTest(external=external), tempfile.TemporaryDirectory() as temporary:
                runtime = pathlib.Path(temporary) / 'runtime.json'
                real_path = type(runtime)
                with patch.dict(os.environ, {**ENV, 'QUIVR_ROLE': 'api', 'QUIVR_SINGLE_MACHINE': external}, clear=True), \
                        patch.object(core_entrypoint.pathlib, 'Path', side_effect=lambda value: runtime if value == '/tmp/quivr-runtime.json' else real_path(value)), \
                        patch.object(core_entrypoint.subprocess, 'run') as migrate, \
                        patch.object(core_entrypoint, 'supervise', return_value=0):
                    with self.assertRaises(SystemExit):
                        core_entrypoint.main()
                    self.assertEqual(migrate.call_count, 0 if external == '1' else 1)
                    self.assertEqual(json.loads(runtime.read_text())['migration_wait'], '10m')

    def test_local_text_encoder_runs_only_beside_api_without_changing_pins(self):
        env = {**ENV, 'QUIVR_DEMO_EMBEDDING': 'gemma',
               'EMBED_URL': 'https://example--embeddings.modal.run',
               'EMBED_API_KEY': 'fixture-modal-token'}
        original = core_entrypoint.build_config(env)
        for flag in (None, '0', '1'):
            selected = dict(env)
            if flag is not None:
                selected['QUIVR_LOCAL_QUERY_ENCODER'] = flag
            selected['QUIVR_QUERY_ENCODER_THREADS'] = '4'
            self.assertEqual(core_entrypoint.build_config(selected), original)
            for role in ('api', 'worker', 'migrate'):
                commands = core_entrypoint.sidecar_commands(selected, role)
                cpu = [item for item in commands if item[0] == 'text-encoder']
                expected = flag == '1' and role == 'api'
                self.assertEqual(bool(cpu), expected)
                hosted = [child for name, _, _, child in commands if name == 'multimodal-embed']
                if hosted:
                    self.assertEqual(hosted[0].get('QUIVR_HOSTED_QUERY_URL'),
                                     'http://127.0.0.1:9995/v1' if expected else None)
                if cpu:
                    _, argv, cwd, child = cpu[0]
                    self.assertEqual(argv[0], '/opt/query-encoder/venv/bin/python')
                    self.assertIn('deploy.cpu.text_encoder', argv)
                    self.assertEqual(cwd, '/app')
                    self.assertEqual(child['HF_HUB_OFFLINE'], '1')
                    self.assertEqual(child['TRANSFORMERS_OFFLINE'], '1')
                    self.assertEqual(child['OMP_WAIT_POLICY'], 'PASSIVE')
                    self.assertNotIn('EMBED_API_KEY', child)
                    self.assertNotIn('AZURE_FOUNDRY_KEY', child)
        with patch.dict(os.environ, {**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1', 'QUIVR_ROLE': 'api'}, clear=True), \
             patch.object(core_entrypoint.pathlib.Path, 'is_file', return_value=False):
            with self.assertRaisesRegex(ValueError, 'QUIVR_BUILD_LOCAL_QUERY_ENCODER=1'):
                core_entrypoint.main()
        with self.assertRaisesRegex(ValueError, 'QUIVR_LOCAL_QUERY_ENCODER'):
            core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                              'QUIVR_DEMO_EMBEDDING': ''}, 'api')
        for role in ('worker', 'migrate'):
            commands = core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                       'QUIVR_QUERY_ENCODER_THREADS': 'many'}, role)
            self.assertNotIn('text-encoder', [item[0] for item in commands])
        for threads in ('0', '33', 'many'):
            with self.assertRaisesRegex(ValueError, 'QUIVR_QUERY_ENCODER_THREADS'):
                core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                  'QUIVR_QUERY_ENCODER_THREADS': threads}, 'api')
        for backend in ('auto', 'onnx', 'pytorch'):
            commands = core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                         'QUIVR_QUERY_ENCODER_BACKEND': backend}, 'api')
            encoder_env = next(child for name, _, _, child in commands if name == 'text-encoder')
            self.assertEqual(encoder_env['QUIVR_QUERY_ENCODER_BACKEND'], backend)
        with self.assertRaisesRegex(ValueError, 'QUIVR_QUERY_ENCODER_BACKEND'):
            core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                              'QUIVR_QUERY_ENCODER_BACKEND': 'invalid'}, 'api')
        for max_running in ('1', '2', '8'):
            commands = core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                         'QUIVR_QUERY_ENCODER_MAX_RUNNING': max_running}, 'api')
            encoder_env = next(child for name, _, _, child in commands if name == 'text-encoder')
            self.assertEqual(encoder_env['QUIVR_QUERY_ENCODER_MAX_RUNNING'], max_running)
        for bad_running in ('0', '9', 'many'):
            with self.assertRaisesRegex(ValueError, 'QUIVR_QUERY_ENCODER_MAX_RUNNING'):
                core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                  'QUIVR_QUERY_ENCODER_MAX_RUNNING': bad_running}, 'api')
        for max_tokens in ('128', '256', '2048'):
            commands = core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                         'QUIVR_QUERY_ENCODER_MAX_TOKENS': max_tokens}, 'api')
            encoder_env = next(child for name, _, _, child in commands if name == 'text-encoder')
            self.assertEqual(encoder_env['QUIVR_QUERY_ENCODER_MAX_TOKENS'], max_tokens)
        for bad_tokens in ('0', '2049', 'many'):
            with self.assertRaisesRegex(ValueError, 'QUIVR_QUERY_ENCODER_MAX_TOKENS'):
                core_entrypoint.sidecar_commands({**env, 'QUIVR_LOCAL_QUERY_ENCODER': '1',
                                                  'QUIVR_QUERY_ENCODER_MAX_TOKENS': bad_tokens}, 'api')
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            python_bin = root / 'python'
            python_bin.write_text('#!/bin/sh\n')
            model_dir = root / 'model'
            model_dir.mkdir()
            lock_path = root / 'model-lock.json'
            self.assertIsNone(core_entrypoint._encoder_image_backend(model_dir, lock_path))

            # ONNX baked image: lock + ONNX file accepts auto/onnx and rejects pytorch.
            (model_dir / 'onnx').mkdir()
            (model_dir / 'onnx' / 'model_quantized.onnx').write_bytes(b'onnx')
            lock_path.write_text(json.dumps({
                'backend': 'onnx',
                'model_file': 'onnx/model_quantized.onnx',
                'files': {'onnx/model_quantized.onnx': {}},
            }))
            self.assertEqual(
                core_entrypoint._validate_encoder_runtime(
                    {}, python_path=python_bin, model_dir=model_dir, lock_path=lock_path),
                'onnx',
            )
            self.assertEqual(
                core_entrypoint._validate_encoder_runtime(
                    {'QUIVR_QUERY_ENCODER_BACKEND': 'onnx'},
                    python_path=python_bin, model_dir=model_dir, lock_path=lock_path),
                'onnx',
            )
            with self.assertRaisesRegex(ValueError, 'does not match the baked onnx'):
                core_entrypoint._validate_encoder_runtime(
                    {'QUIVR_QUERY_ENCODER_BACKEND': 'pytorch'},
                    python_path=python_bin, model_dir=model_dir, lock_path=lock_path)

            # Lock/asset mismatch refuses startup before launching the sidecar.
            (model_dir / 'onnx' / 'model_quantized.onnx').unlink()
            (model_dir / 'model.safetensors').write_bytes(b'pt')
            with self.assertRaisesRegex(ValueError, 'QUIVR_BUILD_LOCAL_QUERY_ENCODER=1'):
                core_entrypoint._validate_encoder_runtime(
                    {}, python_path=python_bin, model_dir=model_dir, lock_path=lock_path)

            # PyTorch baked fallback image accepts auto/pytorch and rejects onnx.
            lock_path.write_text(json.dumps({
                'backend': 'pytorch',
                'files': {'model.safetensors': {}},
            }))
            self.assertEqual(
                core_entrypoint._validate_encoder_runtime(
                    {'QUIVR_QUERY_ENCODER_BACKEND': 'pytorch'},
                    python_path=python_bin, model_dir=model_dir, lock_path=lock_path),
                'pytorch',
            )
            with self.assertRaisesRegex(ValueError, 'does not match the baked pytorch'):
                core_entrypoint._validate_encoder_runtime(
                    {'QUIVR_QUERY_ENCODER_BACKEND': 'onnx'},
                    python_path=python_bin, model_dir=model_dir, lock_path=lock_path)

    def test_core_processes_keep_runtime_config_without_provider_secret(self):
        # main owns environment inheritance; sidecar_commands alone cannot see this leak.
        with tempfile.TemporaryDirectory() as tmp:
            runtime = pathlib.Path(tmp) / 'runtime.json'
            manifest = pathlib.Path(tmp) / 'multimodal-embed' / 'quivr-plugin.yaml'
            real_path = type(runtime)
            fixture_secrets = {name: ENV[name] for name in
                               ('DATABASE_URL', 'S3_ACCESS_KEY', 'S3_SECRET_KEY', 'QUIVR_CURSOR_KEY', 'QUIVR_API_KEY')}
            fixture_secrets.update(QUIVR_CREDENTIAL_KEY='fixture-credential-key',
                                   WEAVIATE_API_KEY='fixture-weaviate-key', QUIVR_OPERATOR_KEY='fixture-operator',
                                   QUIVR_QUEUE_KEY='fixture-queue')
            signing_ring = {'active': 'primary', 'keys': [
                {'id': 'primary', 'secret': 'c3ludGhldGljLXNpZ25pbmcta2V5LXdpdGgtMzItYnl0ZXM'}]}
            signing_file = pathlib.Path(tmp) / 'engine-rings'
            signing_file.write_text(json.dumps({'connector.object_storage_archive': signing_ring}))
            secret_env = {'QUIVR_ENGINE_PLUGIN_KEYS_FILE': str(signing_file)}
            for name, value in fixture_secrets.items():
                secret = pathlib.Path(tmp) / name
                secret.write_bytes((value + '\r\n').encode())
                secret_env[name + '_FILE'] = str(secret)
            base_env = {name: value for name, value in ENV.items() if name not in fixture_secrets}
            for role in ('api', 'worker', 'migrate'):
                with self.subTest(role=role), patch.dict(os.environ, {
                    **base_env, **secret_env, 'QUIVR_ROLE': role, 'QUIVR_DEMO_JEV_RERANK': '1',
                    'TYPESAFE_API_KEY': 'fixture-typesafe-key', 'PATH': '/usr/bin',
                    'AZURE_FOUNDRY_KEY': 'fixture-foundry-key', 'QUIVR_DEMO_EMBEDDING': 'gemma',
                    'EMBED_URL': 'https://example--embeddings.modal.run', 'EMBED_API_KEY': 'fixture-modal-token',
                    'AZURE_FOUNDRY_ENDPOINT': 'https://resource.example.org', 'QUIVR_DEMO_HOSTED_EMBED': '1',
                }, clear=True), patch.object(core_entrypoint.pathlib, 'Path',
                    side_effect=lambda value: runtime if value == '/tmp/quivr-runtime.json' else manifest if value == core_entrypoint.HOSTED_MANIFEST else real_path(value)), \
                    patch.object(core_entrypoint.os, 'umask'), \
                    patch.object(core_entrypoint.subprocess, 'run') as migrate, \
                    patch.object(core_entrypoint, 'supervise', return_value=0) as supervise, \
                    patch.object(core_entrypoint.os, 'execvp', side_effect=SystemExit(0)) as inherited_exec, \
                    patch.object(core_entrypoint.os, 'execvpe', side_effect=SystemExit(0)) as explicit_exec:
                    with self.assertRaises(SystemExit) as stopped:
                        core_entrypoint.main()
                    self.assertEqual(stopped.exception.code, 0)
                    configure = migrate.call_args_list[0]
                    self.assertEqual(configure.args[0], ['/usr/local/bin/quivr-multimodal-embed', 'configure',
                                     str(manifest.parent / 'configuration.json')])
                    self.assertNotIn('AZURE_FOUNDRY_KEY', configure.kwargs['env'])
                    self.assertNotIn('EMBED_API_KEY', configure.kwargs['env'])
                    self.assertNotIn('fixture-modal-token', (manifest.parent / 'configuration.json').read_text())
                    self.assertNotIn('fixture-foundry-key', (manifest.parent / 'configuration.json').read_text())
                    if role == 'migrate':
                        effective = explicit_exec.call_args.args[2] if explicit_exec.called else dict(os.environ)
                    else:
                        commands = supervise.call_args.args[0]
                        core_env = next(child for name, _, _, child in commands if name == 'quivr ' + role)
                        effective = core_env if core_env is not None else dict(os.environ)
                        jev = [child for name, _, _, child in commands if name == 'jev-rerank']
                        hosted = [child for name, _, _, child in commands if name == 'multimodal-embed']
                        self.assertEqual(hosted[0]['EMBED_API_KEY'],
                                         'fixture-modal-token')
                        self.assertEqual(len(jev), 1 if role == 'api' else 0)
                        if jev:
                            self.assertEqual(jev[0]['TYPESAFE_API_KEY'], 'fixture-typesafe-key')
                    self.assertNotIn('TYPESAFE_API_KEY', effective)
                    self.assertNotIn('AZURE_FOUNDRY_KEY', effective)
                    self.assertNotIn('EMBED_API_KEY', effective)
                    self.assertEqual(effective['QUIVR_CONFIG'], str(runtime))
                    for name, value in fixture_secrets.items():
                        self.assertNotIn(value, runtime.read_text())
                        self.assertNotIn(name + '_FILE', effective)
                        if name not in ('QUIVR_API_KEY', 'QUIVR_OPERATOR_KEY', 'QUIVR_QUEUE_KEY'):
                            self.assertEqual(effective[name], value)
                    self.assertEqual(set(json.loads(effective['QUIVR_API_KEYS'])),
                                     {fixture_secrets[name] for name in
                                      ('QUIVR_API_KEY', 'QUIVR_OPERATOR_KEY', 'QUIVR_QUEUE_KEY')})
                    rings = json.loads(effective['QUIVR_ENGINE_PLUGIN_KEYS'])
                    self.assertEqual(rings['connector.object_storage_archive'], signing_ring)
                    self.assertNotIn('QUIVR_ENGINE_PLUGIN_KEYS_FILE', effective)
                    for ring in rings.values():
                        for key in ring['keys']:
                            self.assertNotIn(key['secret'], runtime.read_text())
                    if role == 'api':
                        migration_env = migrate.call_args.kwargs.get('env', dict(os.environ))
                        self.assertNotIn('TYPESAFE_API_KEY', migration_env)
                        self.assertNotIn('AZURE_FOUNDRY_KEY', migration_env)
                        self.assertNotIn('EMBED_API_KEY', migration_env)
                        self.assertEqual(migration_env['QUIVR_CONFIG'], str(runtime))
                    else:
                        self.assertEqual(migrate.call_count, 1)  # configure only; no migration

    def test_core_accepts_inline_credential_and_weaviate_keys(self):
        inline = {'QUIVR_CREDENTIAL_KEY': 'fixture-inline-credential',
                  'WEAVIATE_API_KEY': 'fixture-inline-index-token'}
        with tempfile.TemporaryDirectory() as tmp:
            runtime = pathlib.Path(tmp) / 'runtime.json'
            with patch.dict(os.environ, {**ENV, **inline, 'QUIVR_ROLE': 'migrate'}, clear=True), \
                    patch.object(core_entrypoint.pathlib, 'Path', return_value=runtime), \
                    patch.object(core_entrypoint.os, 'umask'), \
                    patch.object(core_entrypoint.os, 'execvpe', side_effect=SystemExit(0)) as launch, \
                    self.assertRaises(SystemExit):
                core_entrypoint.main()
            effective = launch.call_args.args[2]
            for name, value in inline.items():
                self.assertEqual(effective[name], value)
                self.assertNotIn(value, runtime.read_text())

    def test_refuses_secret_binding_errors_before_writing_config(self):
        for variables, message in (
            ({'DATABASE_URL': '', 'DATABASE_URL_FILE': '/missing/secret-path-sentinel'}, 'DATABASE_URL_FILE'),
            ({'DATABASE_URL_FILE': '/missing/secret-path-sentinel'}, 'Set either DATABASE_URL'),
            ({'QUIVR_CURSOR_KEY': ''}, 'Missing runtime secret: QUIVR_CURSOR_KEY'),
            ({'S3_ENDPOINT': 'http://user:secret-path-sentinel@s3'}, 'S3_ENDPOINT'),
        ):
            with self.subTest(message=message), patch.dict(os.environ, {**ENV, **variables}, clear=True), \
                    patch.object(core_entrypoint.pathlib.Path, 'write_text') as write:
                with self.assertRaisesRegex(ValueError, message) as caught:
                    core_entrypoint.main()
                self.assertNotIn('secret-path-sentinel', str(caught.exception))
                write.assert_not_called()

    def test_jev_adds_deep_beside_normal_search_and_runs_only_on_api(self):
        # Owns the deployment switch, process selection and secret boundary; no provider call.
        for switch, key, enabled in [('', 'fixture-typesafe-key', False), ('0', 'fixture-typesafe-key', False),
                                     ('true', 'fixture-typesafe-key', False), ('1', '', True),
                                     ('1', '  ', True), ('1', 'fixture-typesafe-key', True)]:
            with self.subTest(switch=switch, key_present=bool(key.strip())):
                env = {**ENV, 'QUIVR_DEMO_JEV_RERANK': switch, 'TYPESAFE_API_KEY': key}
                config = core_entrypoint.build_config(env)
                pins = {pathlib.PurePosixPath(p['manifest']).parent.name: p for p in config['plugins']}
                self.assertIn('core-retrieve', pins)
                self.assertEqual('jev-rerank' in pins, enabled)
                self.assertNotIn('TYPESAFE_API_KEY', json.dumps(config))
                if key.strip():
                    self.assertNotIn(key, json.dumps(config))
                api = {name: (argv, cwd, child) for name, argv, cwd, child in core_entrypoint.sidecar_commands(env, 'api')}
                self.assertIn('core-retrieve', api)
                self.assertEqual('jev-rerank' in api, enabled)
                self.assertEqual(api['core-retrieve'][2]['QUIVR_PLUGIN_PORT'], '9960')
                worker = {name: child for name, _, _, child in core_entrypoint.sidecar_commands(env, 'worker')}
                self.assertFalse({'jev-rerank', 'core-retrieve'} & worker.keys())
                for name, (_, _, child) in api.items():
                    if name != 'jev-rerank':
                        self.assertNotIn('TYPESAFE_API_KEY', child)
                if enabled:
                    self.assertEqual(config['retrieval']['profiles'], {
                        'default': 'core.retrieve/default', 'deep': 'jev.rerank/deep'})
                    self.assertEqual(len({p['endpoint'] for p in pins.values()}), len(pins))
                    self.assertEqual(pins['jev-rerank'], {
                        'manifest': '/app/plugins/jev-rerank/quivr-plugin.yaml',
                        'endpoint': 'http://127.0.0.1:9970',
                        'configuration': {'candidate_count': 30, 'trim_tokens': '256',
                                          'tokenizer_path': '/app/.scratch/tokenizer/tokenizer.json',
                                          'ranking': 'noul', 'cache_entries': 4096}})
                    argv, cwd, child = api['jev-rerank']
                    self.assertEqual(argv, ['/opt/quivr-plugins/bin/python', '-m', 'jev_rerank'])
                    self.assertEqual(cwd, '/app/plugins/jev-rerank')
                    self.assertEqual(child.get('TYPESAFE_API_KEY'), key if key.strip() else None)
                    self.assertEqual(child['QUIVR_PLUGIN_PORT'], '9970')
                    self.assertEqual(child['QUIVR_PLUGIN_MANIFEST'], pins['jev-rerank']['manifest'])
                    self.assertFalse(set(ENV.values()) & set(child.values()))
                else:
                    self.assertEqual(config, core_entrypoint.build_config(ENV))

    def test_retired_hosted_selectors_require_migration(self):
        for legacy in ({'QUIVR_DEMO_HOSTED_EMBED': '1'}, {'QUIVR_DEMO_EMBEDDING': 'cohere'}):
            with self.subTest(legacy=legacy), self.assertRaisesRegex(ValueError, 'requires migration'):
                core_entrypoint.build_config({**ENV, **legacy})

    def test_legacy_pin_retains_original_endpoint_without_routing_new_ingestion(self):
        env = {**ENV, 'QUIVR_DEMO_EMBEDDING': 'gemma',
               'EMBED_URL': 'https://embeddings.example.org', 'EMBED_API_KEY': 'fixture-new-key',
               'LEGACY_EMBED_API_KEY': 'fixture-legacy-key', 'QUIVR_LOCAL_QUERY_ENCODER': '1'}
        with tempfile.TemporaryDirectory() as directory:
            pin_path = pathlib.Path(directory) / 'legacy-pin.json'
            pin = {'manifest': '/migration/quivr-plugin.yaml', 'endpoint': 'http://127.0.0.1:9980',
                   'configuration': {'format': 'cohere'}}
            pin_path.write_text(json.dumps(pin))
            env['QUIVR_LEGACY_TEXT_EMBED_PIN'] = str(pin_path)
            config = core_entrypoint.build_config(env)
            self.assertEqual(config['ingestion'], {'default': 'multimodal.embed', 'retained': ['text.embed']})
            self.assertIn(pin, config['plugins'])
            hosted = next(p for p in config['plugins'] if p['manifest'] == core_entrypoint.HOSTED_MANIFEST)
            self.assertEqual(hosted['endpoint'], 'http://127.0.0.1:9981')
            signing = core_entrypoint.engine_signing_environment(env)
            for role in ('api', 'worker'):
                children = {name: (argv, child) for name, argv, _, child in
                            core_entrypoint.sidecar_commands(env, role, signing=signing)}
                argv, legacy = children['legacy-text-embed']
                self.assertEqual(argv, ['/usr/local/bin/quivr-multimodal-embed'])
                self.assertEqual(legacy['QUIVR_PLUGIN_MANIFEST'], pin['manifest'])
                self.assertEqual(legacy['QUIVR_PLUGIN_PORT'], '9980')
                self.assertEqual(legacy['EMBED_API_KEY'], 'fixture-legacy-key')
                self.assertNotIn('QUIVR_HOSTED_QUERY_URL', legacy)
                self.assertEqual(children['multimodal-embed'][1]['EMBED_API_KEY'], 'fixture-new-key')
                ring = json.loads(signing['QUIVR_ENGINE_PLUGIN_KEYS'])['text.embed']
                self.assertEqual(json.loads(legacy['QUIVR_PLUGIN_SIGNING_KEYS']), ring)

            pin['configuration'] = {'format': 'openai', 'model': 'google/embeddinggemma-2',
                                    'model_revision': '914f7f89142e33e7', 'dimensions': 768}
            pin_path.write_text(json.dumps(pin))
            for role in ('api', 'worker'):
                legacy = next(child for name, _, _, child in core_entrypoint.sidecar_commands(env, role)
                              if name == 'legacy-text-embed')
                self.assertEqual(legacy.get('QUIVR_HOSTED_QUERY_URL'),
                                 'http://127.0.0.1:9995/v1' if role == 'api' else None)

            pin['endpoint'] = 'https://legacy-embedding.example.org'
            pin_path.write_text(json.dumps(pin))
            remote_signing = core_entrypoint.engine_signing_environment(env)
            self.assertEqual(json.loads(remote_signing['QUIVR_ENGINE_PLUGIN_KEYS'])['text.embed'], ring)
            commands = core_entrypoint.sidecar_commands(env, 'api', signing=remote_signing)
            self.assertNotIn('legacy-text-embed', [name for name, *_ in commands])

            pin['configuration'] = []
            pin_path.write_text(json.dumps(pin))
            with self.assertRaisesRegex(ValueError, 'QUIVR_LEGACY_TEXT_EMBED_PIN'):
                core_entrypoint.build_config(env)


    def test_gemma_selects_modal_openai_embeddings_with_an_isolated_bearer_secret(self):
        # Deployment mapping owns model identity, prompt bytes and opt-in selection.
        env = {**ENV, 'QUIVR_DEMO_EMBEDDING': 'gemma',
               'EMBED_URL': 'https://example--embeddings.modal.run/', 'EMBED_API_KEY': 'fixture-modal-token',
               'AZURE_FOUNDRY_KEY': 'unused-placeholder-key'}
        config = core_entrypoint.build_config(env)
        pin = next(p for p in config['plugins'] if p['manifest'] == '/tmp/multimodal-embed/quivr-plugin.yaml')
        self.assertEqual(config['ingestion'], {'default': 'multimodal.embed'})
        self.assertEqual(pin['configuration'], {
            'format': 'openai', 'base_url': 'https://example--embeddings.modal.run/v1',
            'auth': 'bearer', 'model': 'google/embeddinggemma-2', 'dimensions': 768,
            'model_revision': '914f7f89142e33e7',
            'query_template': 'task: search result | query: {query}',
            'document_template': 'title: {title} | text: {text}', 'title_source': 'title',
            'body_tokens': 512, 'max_chunks': 256,
            'rebalance_tail': True, 'tail_min_fraction': 0.25,
            'tokenizer': {'python': '/app/.scratch/tokenizer/venv/bin/python',
                          'model': '/app/.scratch/tokenizer/embeddinggemma-2.json',
                          'sha256': '4d777ef5bdc1aa36227abdfb77c3e49e7b9c892d16e1b6bda41c393504828be4'},
            'max_tokens_per_segment': 2048,
            'batch_size': 32, 'max_batch_tokens': 65536, 'max_concurrent_requests': 16,
            'request_timeout_ms': 10000, 'call_budget_ms': 90000, 'usd_per_million_tokens': 0,
        })
        self.assertNotIn('fixture-modal-token', json.dumps(config))
        for role in ('api', 'worker'):
            child = next(child for name, _, _, child in core_entrypoint.sidecar_commands(env, role)
                         if name == 'multimodal-embed')
            self.assertEqual(child['EMBED_API_KEY'], 'fixture-modal-token')
            self.assertNotIn('AZURE_FOUNDRY_KEY', child)
            engine_ring = json.loads(core_entrypoint.engine_signing_environment(env)['QUIVR_ENGINE_PLUGIN_KEYS'])['multimodal.embed']
            self.assertEqual(json.loads(child['QUIVR_PLUGIN_SIGNING_KEYS']), engine_ring)
        for selection, endpoint in [('typo', env['EMBED_URL']), ('gemma', ''),
                                    ('gemma', 'http://example--embeddings.modal.run'),
                                    ('gemma', 'https://user:pass@example--embeddings.modal.run'),
                                    ('gemma', 'https://example--embeddings.modal.run/v1?key=value'),
                                    ('gemma', 'https://bad host.modal.run'),
                                    ('gemma', 'https://host.modal.run:not-a-port'),
                                    ('gemma', 'https://host.modal.run:65536')]:
            with self.subTest(selection=selection, endpoint=endpoint):
                with self.assertRaises(ValueError):
                    core_entrypoint.build_config({**ENV, 'QUIVR_DEMO_EMBEDDING': selection,
                                                'EMBED_URL': endpoint, 'EMBED_API_KEY': 'fixture-modal-token'})
        for key in ('', ' ', 'has space', 'has\nnewline', 'non-ascii-é'):
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, 'EMBED_API_KEY'):
                core_entrypoint.build_config({**env, 'EMBED_API_KEY': key})

    def test_gemma_sends_base64_embeddings_only_when_selected(self):
        env = {**ENV, 'QUIVR_DEMO_EMBEDDING': 'gemma',
               'EMBED_URL': 'https://example--embeddings.modal.run', 'EMBED_API_KEY': 'fixture-modal-token'}

        def embedding_config(env):
            config = core_entrypoint.build_config(env)
            return next(p for p in config['plugins']
                        if p['manifest'] == '/tmp/multimodal-embed/quivr-plugin.yaml')['configuration']

        omitted = embedding_config(env)
        self.assertNotIn('encoding_format', omitted)
        self.assertEqual(embedding_config({**env, 'EMBED_ENCODING_FORMAT': ' '}), omitted)
        self.assertEqual(embedding_config({**env, 'EMBED_ENCODING_FORMAT': 'float'}), {**omitted, 'encoding_format': 'float'})
        self.assertEqual(embedding_config({**env, 'EMBED_ENCODING_FORMAT': 'base64'}), {**omitted, 'encoding_format': 'base64'})
        for value in ('Base64', 'hex', 'int8'):
            with self.subTest(value=value), self.assertRaisesRegex(ValueError, 'EMBED_ENCODING_FORMAT'):
                core_entrypoint.build_config({**env, 'EMBED_ENCODING_FORMAT': value})

    def test_private_cpu_endpoint_explicitly_turns_off_image_embedding(self):
        env = {**ENV, 'QUIVR_DEMO_EMBEDDING': 'gemma', 'EMBED_API_KEY': 'fixture-token'}
        remote = {**env, 'EMBED_URL': 'https://embeddings.example.org'}
        private = {**env, 'QUIVR_SINGLE_MACHINE': '1', 'EMBED_URL': 'http://embeddings:8080'}

        def embedding_config(settings):
            return next(p['configuration'] for p in core_entrypoint.build_config(settings)['plugins']
                        if p['manifest'] == core_entrypoint.HOSTED_MANIFEST)

        self.assertNotIn('enable_images', embedding_config(remote))
        self.assertIs(embedding_config(private)['enable_images'], False)
        with self.assertRaisesRegex(ValueError, 'QUIVR_DEMO_ENABLE_IMAGES'):
            embedding_config({**private, 'QUIVR_DEMO_ENABLE_IMAGES': '1'})

    def test_demo_records_query_text(self):
        # The engine default is off; the demo's usage view lists its most frequent queries.
        self.assertIs(core_entrypoint.build_config(ENV)['observability']['record_query_text'], True)

    def test_operator_key_is_separate_and_opt_in(self):
        self.assertEqual(len(core_entrypoint.engine_api_keys(ENV)), 1)
        keys = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_OPERATOR_KEY': 'placeholder-operator-key'})
        for action in ('projections:rebuild', 'plugins:admin', 'operations:write', 'queues:read', 'corpora:archive', 'corpora:rename'):
            self.assertIn(action, keys['placeholder-operator-key']['actions'])
        # The web app's key never administers plugins, whatever else is enabled.
        everything = {**ENV, 'QUIVR_DEMO_CONNECTORS': '1', 'QUIVR_DEMO_PLUGINS': '1', 'QUIVR_OPERATOR_KEY': 'placeholder-operator-key'}
        for action in ('projections:rebuild', 'plugins:admin', 'operations:write', 'queues:read', 'corpora:archive', 'corpora:rename'):
            self.assertNotIn(action, core_entrypoint.engine_api_keys(everything)[ENV['QUIVR_API_KEY']]['actions'])

    def test_connector_permissions_are_opt_in(self):
        base = core_entrypoint.engine_api_keys(ENV)['placeholder-api-key']['actions']
        self.assertFalse({'connectors:read', 'connectors:write'} & set(base))
        self.assertIn('changes:read', base)
        for value in ('', '0', 'true'):
            actions = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_DEMO_CONNECTORS': value})['placeholder-api-key']['actions']
            self.assertEqual(actions, base, value)
        enabled = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_DEMO_CONNECTORS': '1'})['placeholder-api-key']['actions']
        self.assertEqual(set(enabled) - set(base), {'connectors:read', 'connectors:write'})

    def test_admin_read_is_opt_in(self):
        base = core_entrypoint.engine_api_keys(ENV)['placeholder-api-key']['actions']
        for value in ('', '0', 'true'):
            actions = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_DEMO_ADMIN': value})['placeholder-api-key']['actions']
            self.assertEqual(actions, base, value)
        enabled = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_DEMO_ADMIN': '1'})['placeholder-api-key']['actions']
        self.assertEqual(set(enabled) - set(base), {'observability:read'})
        operator = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_OPERATOR_KEY': 'placeholder-operator-key'})['placeholder-operator-key']
        self.assertIn('observability:read', operator['actions'])

    def test_queue_reader_key_is_read_only_and_separate(self):
        keys = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_QUEUE_KEY': ' fixture-queue-key '})
        self.assertEqual(keys['fixture-queue-key'], {
            'organization': 'quivr-demo', 'actions': ['queues:read'], 'corpora': ['*']})
        for existing in ('placeholder-api-key', 'placeholder-operator-key'):
            with self.subTest(existing=existing), self.assertRaises(ValueError):
                core_entrypoint.engine_api_keys({**ENV, 'QUIVR_OPERATOR_KEY': 'placeholder-operator-key',
                                                'QUIVR_QUEUE_KEY': existing})

    def test_worker_queue_environment_translation(self):
        # Literal external keys and omitted config preserve existing mixed workers.
        self.assertNotIn('worker', core_entrypoint.build_config(ENV))
        for queue in ('live', 'bulk', 'live,bulk'):
            config = core_entrypoint.build_config({**ENV, 'QUIVR_WORKER_QUEUES': queue,
                         'QUIVR_WORKER_LIVE_SLOTS': '3', 'QUIVR_WORKER_BULK_SLOTS': '7'})
            self.assertEqual(config['worker'], {'queues': queue.split(','),
                                               'slots': {'live': 3, 'bulk': 7}})
        for name, values in {
            'QUIVR_WORKER_QUEUES': ('', 'other', 'live,live', 'live,'),
            'QUIVR_WORKER_LIVE_SLOTS': ('0', '-1', '1025', 'many'),
            'QUIVR_WORKER_BULK_SLOTS': ('0', '-1', '1025', 'many'),
        }.items():
            for value in values:
                with self.subTest(name=name, value=value), self.assertRaises(ValueError):
                    core_entrypoint.build_config({**ENV, name: value})

    def test_plugins_are_opt_in(self):
        base = core_entrypoint.build_config(ENV)
        for value in ('', '0', 'true'):
            config = core_entrypoint.build_config({**ENV, 'QUIVR_DEMO_PLUGINS': value})
            self.assertEqual(config, base, value)
        self.assertNotIn('destinations', base)
        enabled = core_entrypoint.build_config({**ENV, 'QUIVR_DEMO_PLUGINS': '1'})
        actions = core_entrypoint.engine_api_keys({**ENV, 'QUIVR_DEMO_PLUGINS': '1'})[ENV['QUIVR_API_KEY']]['actions']
        self.assertEqual(set(actions) - set(core_entrypoint.engine_api_keys(ENV)[ENV['QUIVR_API_KEY']]['actions']), {'monitoring:read', 'monitoring:write'})
        self.assertNotIn('destinations', enabled)
        self.assertEqual(enabled['plugins'][:len(base['plugins'])], base['plugins'])

    def test_connector_plugins_are_pinned_and_run_without_any_flag(self):
        # Instances of their kinds keep polling once created: an unpinned kind would fail them.
        for env in (ENV, *({**ENV, 'QUIVR_DEMO_PLUGINS': value} for value in ('0', '1'))):
            pins = core_entrypoint.build_config(env)['plugins']
            newsml = next(p for p in pins if p['manifest'] == '/app/plugins/newsml-g2/quivr-plugin.yaml')
            self.assertEqual(newsml, {
                'manifest': '/app/plugins/newsml-g2/quivr-plugin.yaml',
                'endpoint': 'http://127.0.0.1:9905', 'configuration': {},
                'routes': [{'media_type': 'application/vnd.iptc.g2.newsitem+xml', 'mode': 'required'},
                           {'media_type': 'application/vnd.iptc.g2.newsmessage+xml', 'mode': 'required'}]})
            self.assertEqual(len({p['endpoint'] for p in pins}), len(pins))
            worker = {name: (argv, cwd, child) for name, argv, cwd, child in core_entrypoint.sidecar_commands(env)}
            argv, cwd, child = worker['newsml-g2']
            self.assertEqual(argv, ['/opt/quivr-plugins/bin/python', '-m', 'newsml_g2'])
            self.assertEqual(cwd, '/app/plugins/newsml-g2')
            self.assertEqual(child['QUIVR_PLUGIN_HOST'], '127.0.0.1')
            self.assertEqual(child['QUIVR_PLUGIN_PORT'], '9905')
            self.assertEqual(child['QUIVR_PLUGIN_MANIFEST'], newsml['manifest'])
            self.assertFalse(set(ENV.values()) & set(child.values()))
            # Plugin API 0.25 (signed calls): the sidecar verifies with the ring the engine signs with.
            engine_rings = json.loads(core_entrypoint.engine_signing_environment(env)['QUIVR_ENGINE_PLUGIN_KEYS'])
            self.assertEqual(json.loads(child['QUIVR_PLUGIN_SIGNING_KEYS']), engine_rings['newsml-g2'])
            self.assertNotIn('newsml-g2', {name for name, *_ in core_entrypoint.sidecar_commands(env, 'api')})
            connectors = [p for p in pins if p['endpoint'] in ('http://127.0.0.1:9920', 'http://127.0.0.1:9930')]
            self.assertEqual(connectors, [{'manifest': '/app/plugins/rss/quivr-plugin.yaml', 'endpoint': 'http://127.0.0.1:9920', 'configuration': {}},
                                          {'manifest': '/app/plugins/x-list/quivr-plugin.yaml', 'endpoint': 'http://127.0.0.1:9930', 'configuration': {}}])
            image_meta = next(p for p in pins if p['manifest'] == '/app/plugins/image-metadata/quivr-plugin.yaml')
            self.assertEqual(image_meta, {
                'manifest': '/app/plugins/image-metadata/quivr-plugin.yaml',
                'endpoint': 'http://127.0.0.1:9992', 'configuration': {},
                'routes': [{'media_type': 'image/jpeg', 'mode': 'required'},
                           {'media_type': 'image/png', 'mode': 'required'},
                           {'media_type': 'image/webp', 'mode': 'required'}]})
            prefix = next(p for p in pins if p['manifest'] == '/app/plugins/object-storage-prefix/quivr-plugin.yaml')
            self.assertEqual(prefix, {
                'manifest': '/app/plugins/object-storage-prefix/quivr-plugin.yaml',
                'endpoint': 'http://127.0.0.1:9993', 'configuration': {}})
            for sidecar_id, port, pin in (('image-metadata', '9992', image_meta),
                                          ('object-storage-prefix', '9993', prefix)):
                argv, cwd, child = worker[sidecar_id]
                self.assertEqual(argv, ['/usr/local/bin/quivr-' + sidecar_id])
                self.assertEqual(cwd, '/app/plugins/' + sidecar_id)
                self.assertEqual(child['QUIVR_PLUGIN_HOST'], '127.0.0.1')
                self.assertEqual(child['QUIVR_PLUGIN_PORT'], port)
                self.assertEqual(child['QUIVR_PLUGIN_MANIFEST'], pin['manifest'])
                self.assertFalse(set(ENV.values()) & set(child.values()))
                self.assertNotIn(sidecar_id, {name for name, *_ in core_entrypoint.sidecar_commands(env, 'api')})
        commands = {name: argv for name, argv, _, _ in core_entrypoint.sidecar_commands({**ENV, 'PATH': '/usr/bin'})}
        self.assertEqual(commands, {'rss': ['/usr/local/bin/quivr-rss'], 'x-list': ['/usr/local/bin/quivr-x-list'], 'm365-mail': ['/usr/local/bin/quivr-m365-mail'], 'object-storage-archive': ['/usr/local/bin/quivr-object-storage-archive'],
                                    'image-metadata': ['/usr/local/bin/quivr-image-metadata'], 'object-storage-prefix': ['/usr/local/bin/quivr-object-storage-prefix'],
                                    'core-ingest': ['/usr/local/bin/quivr-core-ingest'],
                                    'newsml-g2': ['/opt/quivr-plugins/bin/python', '-m', 'newsml_g2']})
        both = {name for name, *_ in core_entrypoint.sidecar_commands({**ENV, 'QUIVR_DEMO_PLUGINS': '1', 'PATH': '/usr/bin'})}
        self.assertEqual(both, {'rss', 'x-list', 'm365-mail', 'object-storage-archive', 'image-metadata', 'object-storage-prefix', 'core-ingest', 'newsml-g2', 'pdf-text', 'alerts'})
        # The API runs only the push connector plugins, to relay webhook deliveries to them,
        # the ingestion plugin, to encode queries, the retrieval plugin, to rank searches,
        # and the alerts plugin, for Subscription previews.
        api = {name for name, *_ in core_entrypoint.sidecar_commands({**ENV, 'QUIVR_DEMO_PLUGINS': '1', 'PATH': '/usr/bin'}, 'api')}
        self.assertEqual(api, {'x-list', 'core-ingest', 'core-retrieve', 'alerts'})
        api = {name for name, *_ in core_entrypoint.sidecar_commands({**ENV, 'PATH': '/usr/bin'}, 'api')}
        self.assertEqual(api, {'x-list', 'core-ingest', 'core-retrieve'})

    def test_core_ingest_can_be_dropped_once_hosted_embeddings_serve(self):
        def manifests(env):
            return {p['manifest'] for p in core_entrypoint.build_config(env)['plugins']}
        core = '/app/plugins/core-ingest/quivr-plugin.yaml'
        gemma = {**ENV, 'QUIVR_DEMO_EMBEDDING': 'gemma', 'EMBED_URL': 'https://embed.example', 'EMBED_API_KEY': 'k'}
        self.assertIn(core, manifests(gemma))
        self.assertNotIn(core, manifests({**gemma, 'QUIVR_DEMO_CORE_INGEST': '0'}))
        # Without a hosted space the engine still needs core.ingest.
        self.assertIn(core, manifests({**ENV, 'QUIVR_DEMO_CORE_INGEST': '0'}))

    def test_core_ingest_embeds_with_the_deployment_tei_and_the_image_tokenizer(self):
        # The engine segments and embeds nothing itself: api and worker refuse to start without it.
        pin = next(p for p in core_entrypoint.build_config(ENV)['plugins'] if p['manifest'] == '/app/plugins/core-ingest/quivr-plugin.yaml')
        self.assertEqual(pin['configuration']['tei_url'], ENV['TEI_URL'])
        self.assertEqual(pin['configuration']['tokenizer'], {'python': '/app/.scratch/tokenizer/venv/bin/python', 'model': '/app/.scratch/tokenizer/tokenizer.json'})
        self.assertNotIn('tokenizer', core_entrypoint.build_config(ENV))

    def test_public_url_is_passed_when_set(self):
        self.assertNotIn('public_url', core_entrypoint.build_config(ENV))
        self.assertNotIn('public_url', core_entrypoint.build_config({**ENV, 'QUIVR_PUBLIC_URL': ' '}))
        config = core_entrypoint.build_config({**ENV, 'QUIVR_PUBLIC_URL': 'https://quivr.example.com'})
        self.assertEqual(config['public_url'], 'https://quivr.example.com')

    def test_rebuild_concurrency_is_passed_when_set(self):
        self.assertNotIn('rebuild', core_entrypoint.build_config(ENV))
        config = core_entrypoint.build_config({**ENV, 'QUIVR_REBUILD_CONCURRENCY': '256'})
        self.assertEqual(config['rebuild'], {'concurrency': 256})
        for bad in ('abc', '0', '257'):
            with self.assertRaisesRegex(ValueError, 'QUIVR_REBUILD_CONCURRENCY'):
                core_entrypoint.build_config({**ENV, 'QUIVR_REBUILD_CONCURRENCY': bad})

    def test_connector_min_interval_environment_translation(self):
        for role in ('api', 'worker'):
            env = {**ENV, 'QUIVR_ROLE': role}
            with self.subTest(role=role):
                self.assertNotIn('connector_min_interval', core_entrypoint.build_config(env))
            # Parsing and positive-duration validation belong to the engine.
            for value, expected in [('10s', '10s'), (' 1m30s ', '1m30s'),
                                    ('invalid', 'invalid'), ('0s', '0s'), ('-1s', '-1s')]:
                with self.subTest(role=role, value=value):
                    config = core_entrypoint.build_config({**env, 'QUIVR_CONNECTOR_MIN_INTERVAL': value})
                    self.assertEqual(config.get('connector_min_interval'), expected)
            for value in ('', ' '):
                with self.subTest(role=role, value=value), self.assertRaisesRegex(
                        ValueError, 'QUIVR_CONNECTOR_MIN_INTERVAL must be a positive duration'):
                    core_entrypoint.build_config({**env, 'QUIVR_CONNECTOR_MIN_INTERVAL': value})

    def test_pinned_manifests_are_the_repository_plugins(self):
        # The pins name image paths; each must be a first-party plugin the image copies, with the same id.
        dockerfile = (ROOT / 'deploy' / 'railway' / 'core.Dockerfile').read_text()
        pins = core_entrypoint.build_config({**ENV, 'QUIVR_DEMO_PLUGINS': '1'})['plugins']
        self.assertEqual(sorted(p['endpoint'] for p in pins), ['http://127.0.0.1:9900', 'http://127.0.0.1:9905', 'http://127.0.0.1:9910', 'http://127.0.0.1:9920', 'http://127.0.0.1:9930', 'http://127.0.0.1:9940', 'http://127.0.0.1:9950', 'http://127.0.0.1:9960', 'http://127.0.0.1:9990', 'http://127.0.0.1:9992', 'http://127.0.0.1:9993'])
        ids = set()
        for pin in pins:
            source = pathlib.PurePosixPath(pin['manifest']).relative_to('/app')
            if (ROOT / source.parent / 'go.mod').exists():
                # Go connector plugins: the connectors stage copies each plugins/<id> with a go.mod.
                self.assertIn(f'COPY {source.parent} ./{source.parent}', dockerfile)
            else:
                self.assertIn(f'COPY {source.parent} /app/{source.parent}', dockerfile)
            ids.add(re.search(r'^id: (\S+)$', (ROOT / source).read_text(), re.M).group(1))
        # Every pin whose range admits Plugin API 0.14 (signed_calls) or later gets an engine signing
        # ring: without one, api and worker refuse to start (config_missing QUIVR_ENGINE_PLUGIN_KEYS).
        rings = json.loads(core_entrypoint.engine_signing_environment({**ENV, 'QUIVR_DEMO_PLUGINS': '1'})['QUIVR_ENGINE_PLUGIN_KEYS'])
        for pin in pins:
            text = (ROOT / pathlib.PurePosixPath(pin['manifest']).relative_to('/app')).read_text()
            api_range = re.search(r'plugin_api"?:\s*"([^"]+)"', text).group(1)
            plugin_id = re.search(r'^"?id"?:\s*"?([^\s",]+)', text, re.M).group(1)
            negotiated = negotiated_plugin_api(api_range)
            if negotiated is not None and negotiated >= (0, 14, 0):
                self.assertIn(plugin_id, rings, f"{pin['manifest']} negotiates {negotiated}")
        self.assertEqual(ids, {'alerts', 'pdf-text', 'newsml-g2', 'connector.rss', 'connector.x_list', 'connector.m365_mail', 'connector.object_storage_archive', 'image-metadata', 'connector.object_storage_prefix', 'core.ingest', 'core.retrieve'})
        pdf = next(p for p in pins if 'pdf-text' in p['manifest'])
        self.assertEqual(pdf['routes'], [{'media_type': 'application/pdf', 'mode': 'required'}])
        image_meta = next(p for p in pins if 'image-metadata' in p['manifest'])
        self.assertEqual(image_meta['routes'], [
            {'media_type': 'image/jpeg', 'mode': 'required'},
            {'media_type': 'image/png', 'mode': 'required'},
            {'media_type': 'image/webp', 'mode': 'required'},
        ])

    def test_sidecar_environment_carries_only_its_own_secret(self):
        env = {**ENV, 'QUIVR_DEMO_PLUGINS': '1', 'PATH': '/usr/bin', 'TYPESAFE_API_KEY': 'placeholder-typesafe-key'}
        children = {name: child for name, _, _, child in core_entrypoint.sidecar_commands(env)}
        for child in children.values():
            self.assertFalse(set(ENV.values()) & set(child.values()), child)
            self.assertEqual(child['QUIVR_PLUGIN_HOST'], '127.0.0.1')
        self.assertEqual(children['alerts']['TYPESAFE_API_KEY'], 'placeholder-typesafe-key')
        self.assertNotIn('TYPESAFE_API_KEY', children['pdf-text'])
        for value in ('', '  '):
            children = {name: child for name, _, _, child in core_entrypoint.sidecar_commands({**env, 'TYPESAFE_API_KEY': value})}
            self.assertNotIn('TYPESAFE_API_KEY', children['alerts'])

    def test_alerts_receives_classify_settings_only_with_the_url_beside_typesafe(self):
        # Literal external variable names protect deployment compatibility.
        classify = {'ALERTS_CLASSIFY_URL': 'https://classify.example/v1/classify',
                    'ALERTS_CLASSIFY_API_KEY': 'placeholder-classify-key',
                    'ALERTS_CLASSIFY_MODEL': 'example/reranker', 'ALERTS_CLASSIFY_ROLE_ORDER': 'article_first',
                    'ALERTS_CLASSIFY_CAL_A': '1.5', 'ALERTS_CLASSIFY_CAL_B': '-0.25',
                    'ALERTS_CLASSIFY_INSTRUCTION': 'Judge whether the article matches.',
                    'ALERTS_CLASSIFY_ARTICLE_PROBES': 'true', 'ALERTS_CLASSIFY_PROBE_INSTRUCTION': 'Is the statement true?',
                    'ALERTS_CLASSIFY_PROBE_WEIGHTS': '-0.1,-0.2',
                    'ALERTS_CLASSIFY_TITLE_NLI_MODEL_PATH': '/models/nli/model.onnx',
                    'ALERTS_CLASSIFY_TITLE_NLI_TOKENIZER_PATH': '/models/nli/tokenizer.json',
                    'ALERTS_CLASSIFY_TITLE_NLI_LABELS': 'entailment,neutral,contradiction',
                    'ALERTS_CLASSIFY_TITLE_NLI_WEIGHTS': '-0.3580,0.3528'}
        env = {**ENV, 'QUIVR_DEMO_PLUGINS': '1', 'PATH': '/usr/bin', 'TYPESAFE_API_KEY': 'placeholder-typesafe-key'}

        def children(extra, role='worker'):
            return {name: child for name, _, _, child in core_entrypoint.sidecar_commands({**env, **extra}, role=role)}

        for role in ('worker', 'api'):
            alerts = children(classify, role)['alerts']
            self.assertEqual({k: v for k, v in alerts.items() if k.startswith('ALERTS_CLASSIFY_')}, classify)
            self.assertEqual(alerts['TYPESAFE_API_KEY'], 'placeholder-typesafe-key')
        others = children(classify)
        for name, child in others.items():
            if name != 'alerts':
                self.assertFalse([k for k in child if k.startswith('ALERTS_CLASSIFY_')], name)
        # Tuning without the URL, or a blank URL, forwards nothing; the key alone is unchanged.
        for extra in ({k: v for k, v in classify.items() if k != 'ALERTS_CLASSIFY_URL'},
                      {**classify, 'ALERTS_CLASSIFY_URL': '  '}):
            alerts = children(extra)['alerts']
            self.assertFalse([k for k in alerts if k.startswith('ALERTS_CLASSIFY_')])
            self.assertEqual(alerts['TYPESAFE_API_KEY'], 'placeholder-typesafe-key')
        # Blank optional settings are left unset so the plugin keeps its defaults.
        alerts = children({'ALERTS_CLASSIFY_URL': classify['ALERTS_CLASSIFY_URL'], 'ALERTS_CLASSIFY_MODEL': ' ',
                           'ALERTS_CLASSIFY_API_KEY': ''})['alerts']
        self.assertEqual({k for k in alerts if k.startswith('ALERTS_CLASSIFY_')}, {'ALERTS_CLASSIFY_URL'})
        self.assertEqual(children({})['alerts']['TYPESAFE_API_KEY'], 'placeholder-typesafe-key')

    def test_classify_url_offers_described_alerts_and_keeps_the_key_out_of_the_core(self):
        def kinds(extra):
            pins = core_entrypoint.build_config({**ENV, 'QUIVR_DEMO_PLUGINS': '1', **extra})['plugins']
            return next(p['kinds'] for p in pins if pathlib.PurePosixPath(p['manifest']).parent.name == 'alerts')
        self.assertEqual(kinds({'ALERTS_CLASSIFY_URL': 'https://classify.example/v1/classify'}), ['keywords', 'described'])
        self.assertEqual(kinds({'ALERTS_CLASSIFY_URL': ' '}), ['keywords'])
        self.assertEqual(kinds({'ALERTS_CLASSIFY_API_KEY': 'placeholder-classify-key'}), ['keywords'])
        with tempfile.TemporaryDirectory() as directory:
            secret = pathlib.Path(directory) / 'classify-key'
            secret.write_text('file-classify-key\n')
            resolved = core_entrypoint.runtime_environment({**ENV, 'ALERTS_CLASSIFY_API_KEY_FILE': str(secret)})
        self.assertEqual(resolved['ALERTS_CLASSIFY_API_KEY'], 'file-classify-key')
        self.assertNotIn('ALERTS_CLASSIFY_API_KEY_FILE', resolved)
        self.assertIn('ALERTS_CLASSIFY_API_KEY', core_entrypoint.PLUGIN_SECRETS)  # kept out of the engine's environment

    def test_core_retrieve_receives_the_engine_ring_on_the_api(self):
        # core.retrieve speaks Plugin API 0.23, so the engine signs every search round.
        engine = json.loads(core_entrypoint.engine_signing_environment(ENV)['QUIVR_ENGINE_PLUGIN_KEYS'])
        children = {name: child for name, _, _, child in core_entrypoint.sidecar_commands(ENV, role='api')}
        self.assertEqual(json.loads(children['core-retrieve']['QUIVR_PLUGIN_SIGNING_KEYS']), engine['core.retrieve'])

    def test_negotiated_plugin_api_takes_the_highest_admitted_version(self):
        # A range starting before signed_calls (0.14) that extends through it negotiates a signed version.
        self.assertEqual(negotiated_plugin_api('>=0.12.0 <0.15.0'), (0, 14, 0))
        self.assertEqual(negotiated_plugin_api('>=0.1.0 <0.2.0'), (0, 1, 0))
        self.assertEqual(negotiated_plugin_api('>=0.25.0 <0.26.0'), (0, 25, 0))
        self.assertEqual(negotiated_plugin_api('>=0.12.0 <1.0.0'), max(
            tuple(int(n) for n in v.split('.')) for v in re.findall(r'"([0-9.]+)"', re.search(
                r'SUPPORTED_PLUGIN_API_VERSIONS = \(([^)]*)\)',
                (ROOT / 'sdks' / 'python' / 'src' / 'quivr_plugin' / 'api_versions.py').read_text()).group(1))))
        self.assertIsNone(negotiated_plugin_api('>=999.0.0'))

    def test_archive_signing_ring_is_shared_only_with_its_sidecar(self):
        plugin_id = 'connector.object_storage_archive'
        # Literal external key-ring fields protect deployment compatibility.
        ring = {'active': 'primary', 'keys': [{'id': 'primary', 'secret': 'c3ludGhldGljLXNpZ25pbmcta2V5LXdpdGgtMzItYnl0ZXM'}]}
        env = {**ENV, 'QUIVR_ENGINE_PLUGIN_KEYS': json.dumps({plugin_id: ring}),
               'QUIVR_PLUGIN_SIGNING_KEYS': 'unrelated-parent-ring'}
        engine = json.loads(core_entrypoint.engine_signing_environment(env)['QUIVR_ENGINE_PLUGIN_KEYS'])
        children = {name: child for name, _, _, child in core_entrypoint.sidecar_commands(env)}
        self.assertEqual(engine[plugin_id], ring)
        signed = {
            'object-storage-archive': 'connector.object_storage_archive',
            'image-metadata': 'image-metadata',
            'object-storage-prefix': 'connector.object_storage_prefix',
            'newsml-g2': 'newsml-g2',
        }
        self.assertEqual(json.loads(children['object-storage-archive']['QUIVR_PLUGIN_SIGNING_KEYS']), ring)
        secrets = set()
        for name, child in children.items():
            self.assertNotIn('QUIVR_ENGINE_PLUGIN_KEYS', child)
            if name in signed:
                child_ring = json.loads(child['QUIVR_PLUGIN_SIGNING_KEYS'])
                self.assertEqual(child_ring, engine[signed[name]])
                secrets.add(child_ring['keys'][0]['secret'])
            else:
                self.assertNotIn('QUIVR_PLUGIN_SIGNING_KEYS', child)
        self.assertEqual(len(secrets), len(signed))
        for ambiguous in ('{"same":{},"same":{}}',
                          '{"other":{"active":"one","active":"two","keys":[]}}'):
            with self.assertRaisesRegex(ValueError, 'Invalid engine plugin signing configuration: duplicate JSON member'):
                core_entrypoint.engine_signing_environment({**ENV, 'QUIVR_ENGINE_PLUGIN_KEYS': ambiguous})
        generated = core_entrypoint.engine_signing_environment(ENV)
        self.assertEqual(generated, core_entrypoint.engine_signing_environment(dict(ENV)))
        derived = json.loads(generated['QUIVR_ENGINE_PLUGIN_KEYS'])[plugin_id]['keys'][0]['secret']
        changed = {**ENV, 'QUIVR_CURSOR_KEY': 'another-synthetic-root-key'}
        self.assertNotEqual(derived, json.loads(core_entrypoint.engine_signing_environment(changed)['QUIVR_ENGINE_PLUGIN_KEYS'])[plugin_id]['keys'][0]['secret'])

    def test_described_alerts_are_offered_only_with_a_typesafe_key(self):
        def kinds(env):
            pins = core_entrypoint.build_config({**ENV, 'QUIVR_DEMO_PLUGINS': '1', **env})['plugins']
            return {pathlib.PurePosixPath(p['manifest']).parent.name: p.get('kinds') for p in pins}
        others = {'object-storage-archive': None, 'image-metadata': None, 'object-storage-prefix': None, 'newsml-g2': None, 'pdf-text': None, 'm365-mail': None, 'rss': None, 'x-list': None, 'core-ingest': None, 'core-retrieve': None}
        self.assertEqual(kinds({}), {'alerts': ['keywords'], **others})
        self.assertEqual(kinds({'TYPESAFE_API_KEY': ' '}), {'alerts': ['keywords'], **others})
        self.assertEqual(kinds({'TYPESAFE_API_KEY': 'placeholder-typesafe-key'})['alerts'], ['keywords', 'described'])

    def test_admin_listener_separates_admin_keys_from_functional_keys(self):
        admin_actions = {'plugins:admin', 'observability:read', 'queues:read', 'audit:read'}
        # QUIVR_DEMO_ADMIN_KEY must register observability:read even when QUIVR_DEMO_ADMIN is unset (default Railway web).
        sep_env = {
            **ENV,
            'QUIVR_ADMIN_LISTEN': '0.0.0.0:8082',
            'QUIVR_OPERATOR_KEY': 'placeholder-operator-key',
            'QUIVR_ADMIN_KEY': 'placeholder-admin-key',
            'QUIVR_QUEUE_KEY': 'placeholder-queue-key',
            'QUIVR_DEMO_ADMIN_KEY': 'placeholder-demo-admin-key',
        }
        separated = core_entrypoint.build_config(sep_env)
        sep_keys, sep_admin_keys = core_entrypoint.engine_key_sets(sep_env)
        self.assertEqual(separated['admin_listen'], '0.0.0.0:8082')
        self.assertNotIn('keys', separated)
        self.assertNotIn('admin_keys', separated)
        # Neither functional key receives any admin action when separated (even if QUIVR_DEMO_ADMIN=1).
        self.assertFalse(admin_actions & set(sep_keys[ENV['QUIVR_API_KEY']]['actions']))
        self.assertFalse(admin_actions & set(sep_keys['placeholder-operator-key']['actions']))
        demo_keys, _ = core_entrypoint.engine_key_sets({
            **ENV, 'QUIVR_ADMIN_LISTEN': '0.0.0.0:8082', 'QUIVR_DEMO_ADMIN': '1',
            'QUIVR_ADMIN_KEY': 'placeholder-admin-key',
        })
        self.assertFalse(admin_actions & set(demo_keys[ENV['QUIVR_API_KEY']]['actions']))
        # Operator key retains functional operator actions while dedicated keys own admin_keys.
        self.assertEqual(set(sep_keys), {ENV['QUIVR_API_KEY'], 'placeholder-operator-key'})
        self.assertIn('projections:rebuild', sep_keys['placeholder-operator-key']['actions'])
        self.assertEqual(set(sep_admin_keys), {'placeholder-admin-key', 'placeholder-queue-key', 'placeholder-demo-admin-key'})
        self.assertEqual(sep_admin_keys['placeholder-queue-key']['actions'], ['queues:read'])
        self.assertEqual(sep_admin_keys['placeholder-demo-admin-key']['actions'], ['observability:read'])
        self.assertEqual(set(sep_admin_keys['placeholder-admin-key']['actions']), admin_actions)
        # Without QUIVR_ADMIN_KEY, QUIVR_OPERATOR_KEY moves cleanly into admin_keys without token reuse.
        op_keys, op_admin_keys = core_entrypoint.engine_key_sets({
            **ENV, 'QUIVR_ADMIN_LISTEN': '0.0.0.0:8081', 'QUIVR_OPERATOR_KEY': 'placeholder-operator-key'})
        self.assertEqual(set(op_keys), {ENV['QUIVR_API_KEY']})
        self.assertEqual(set(op_admin_keys), {'placeholder-operator-key'})
        # QUIVR_ADMIN_LISTEN=off keeps combined mode.
        self.assertEqual(core_entrypoint.build_config({**ENV, 'QUIVR_ADMIN_LISTEN': 'off'}), core_entrypoint.build_config(ENV))
        self.assertEqual(core_entrypoint.engine_key_sets({**ENV, 'QUIVR_ADMIN_LISTEN': 'off'}), core_entrypoint.engine_key_sets(ENV))
        # Missing admin keys, port 8080, invalid bind, or key reuse fail fast.
        with self.assertRaisesRegex(ValueError, 'dedicated admin key'):
            core_entrypoint.engine_key_sets({**ENV, 'QUIVR_ADMIN_LISTEN': '0.0.0.0:8082'})
        for bad in ('0.0.0.0:8080', '127.0.0.1:8080', 'bad-host:8082', '0.0.0.0:0'):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, 'QUIVR_ADMIN_LISTEN'):
                core_entrypoint.build_config({**ENV, 'QUIVR_ADMIN_LISTEN': bad, 'QUIVR_ADMIN_KEY': 'placeholder-admin-key'})
        # Every credential variable must refuse token reuse against QUIVR_API_KEY and against each other.
        for env_var in ('QUIVR_ADMIN_KEY', 'QUIVR_OPERATOR_KEY', 'QUIVR_QUEUE_KEY', 'QUIVR_DEMO_ADMIN_KEY'):
            with self.subTest(reuse_api_key=env_var), self.assertRaisesRegex(ValueError, 'must differ'):
                core_entrypoint.engine_key_sets({**ENV, 'QUIVR_ADMIN_LISTEN': '0.0.0.0:8082', env_var: ENV['QUIVR_API_KEY']})
        for pair_var in ('QUIVR_OPERATOR_KEY', 'QUIVR_QUEUE_KEY', 'QUIVR_DEMO_ADMIN_KEY'):
            with self.subTest(reuse_admin_key=pair_var), self.assertRaisesRegex(ValueError, 'must differ'):
                core_entrypoint.engine_key_sets({
                    **ENV, 'QUIVR_ADMIN_LISTEN': '0.0.0.0:8082',
                    'QUIVR_ADMIN_KEY': 'shared-secret-value', pair_var: 'shared-secret-value'})

    def test_image_role_guard_matches_slim_targets_and_services(self):
        services = json.loads((ROOT / 'deploy' / 'railway' / 'services.json').read_text())
        self.assertEqual(services['api']['variables']['QUIVR_IMAGE_ROLE'], 'api')
        self.assertEqual(services['worker']['variables']['QUIVR_IMAGE_ROLE'], 'worker')
        self.assertEqual(services['worker-bulk']['variables']['QUIVR_IMAGE_ROLE'], 'worker')
        for image_role, mode in [('', 'api'), ('', 'worker'), ('core', 'api'), ('core', 'worker'), ('core', 'migrate'),
                                 ('api', 'api'), ('api', 'migrate'), ('worker', 'worker'), ('worker', 'migrate')]:
            with self.subTest(image_role=image_role, mode=mode):
                core_entrypoint.validate_image_role({'QUIVR_IMAGE_ROLE': image_role}, mode)
        for image_role, mode in [('api', 'worker'), ('worker', 'api'), ('other', 'api'), (' ', 'api'), (' api ', 'api')]:
            with self.subTest(rejected=(image_role, mode)), self.assertRaises(ValueError):
                core_entrypoint.validate_image_role({'QUIVR_IMAGE_ROLE': image_role}, mode)


class SuperviseTest(unittest.TestCase):
    def command(self, name, code):
        return (name, [sys.executable, '-c', code], None, None)

    def test_encoder_readiness_fences_core_startup_and_handles_failure(self):
        from unittest.mock import Mock
        commands = [('text-encoder', ['encoder'], None, {}), ('core', ['core'], None, {})]
        ready = {'name': 'text-encoder', 'url': 'http://127.0.0.1:9995/health',
                 'timeout': 120, 'model': 'google/embeddinggemma-2',
                 'model_revision': '914f7f89142e33e7',
                 'source_revision': '914f7f89142e33e77833254d9c9b90c3cef7303b', 'dimensions': 768}
        for outcome in ('ready', 'timeout', 'exit', 'signal', 'identity'):
            with self.subTest(outcome=outcome):
                encoder = Mock()
                encoder.poll.return_value = 3 if outcome == 'exit' else None
                encoder.returncode = 3 if outcome == 'exit' else None
                core = Mock()
                core.poll.return_value = 7
                core.returncode = 7
                callbacks = {}
                def register(sig, handler):
                    if callable(handler):
                        callbacks[sig] = handler
                def health(*args, **kwargs):
                    if outcome == 'signal':
                        callbacks[core_entrypoint.signal.SIGTERM](15, None)
                        raise OSError('cancelled')
                    if outcome == 'timeout':
                        raise OSError('not ready')
                    import io
                    metadata = {**ready, 'status': 'ok'}
                    if outcome == 'identity':
                        metadata['model_revision'] = 'other'
                    return io.BytesIO(json.dumps(metadata).encode())
                # Controlled clock/dependency events exercise startup without wall waits.
                with patch.object(core_entrypoint.subprocess, 'Popen', side_effect=[encoder, core]) as popen, \
                     patch.object(core_entrypoint.signal, 'signal', side_effect=register), \
                     patch.object(core_entrypoint.time, 'monotonic', side_effect=[0, 0, 121, 121, 121, 121]), \
                     patch.object(core_entrypoint.time, 'sleep'), \
                     patch.object(core_entrypoint, 'read_encoder_health', side_effect=health):
                    status = core_entrypoint.supervise(commands, readiness=ready)
                self.assertEqual(popen.call_count, 2 if outcome == 'ready' else 1)
                self.assertEqual(status, 0 if outcome == 'signal' else 7 if outcome == 'ready' else 1)
                if outcome != 'exit':
                    encoder.send_signal.assert_called()

    def test_first_exit_stops_the_others_with_its_status(self):
        status = core_entrypoint.supervise([self.command('long', 'import time; time.sleep(60)'),
                                            self.command('failing', 'import sys; sys.exit(3)')], poll=0.01)
        self.assertEqual(status, 3)

    def test_clean_exit_still_restarts_the_container(self):
        status = core_entrypoint.supervise([self.command('long', 'import time; time.sleep(60)'),
                                            self.command('done', 'pass')], poll=0.01)
        self.assertEqual(status, 1)

    def test_sigterm_stops_every_process_and_exits_cleanly(self):
        # The child asks for the stop itself, so no timer is involved.
        stopper = 'import os, signal, time; os.kill(os.getppid(), signal.SIGTERM); time.sleep(60)'
        status = core_entrypoint.supervise([self.command('long', 'import time; time.sleep(60)'),
                                            self.command('stopper', stopper)], poll=0.01)
        self.assertEqual(status, 0)


if __name__ == '__main__':
    unittest.main()
