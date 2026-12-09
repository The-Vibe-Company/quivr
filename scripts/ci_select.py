"""Select CI from the complete merge-base diff and verify selected job results.

Unknown inputs keep broad verification. This is shared by PR, main and release verification;
measurements and the nightly upgrade proof are outside this inventory.
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tomllib

from image_context import context_sources, copied

ROOT = Path(__file__).resolve().parent.parent
CHEAP = ['guards', 'go', 'python']
RELEASE_METADATA = {'CHANGELOG.md', 'version.txt', '.release-please-manifest.json'}
ENGINE_PATHS = ('internal/', 'cmd/', 'client/', 'migrations/')
SELECTION_FLAGS = ('site', 'migration-compatibility', 'vulnerabilities', 'full',
                   'run_adapter_postgres', 'run_single_machine', 'run_image_context')


def catalog():
    import check
    import local
    import release_images
    return list(check.CI_GROUPS), list(local.parts()) + [local.DEMO], release_images.inventory(ROOT, 'The-Vibe-Company/quivr')['include']


def changed_paths(base, head='HEAD', root=ROOT):
    """NUL framing also covers spaces/newlines, deleted files and both rename names."""
    if not base:
        return None
    try:
        merge_base = subprocess.check_output(['git', 'merge-base', base, head], cwd=root, stderr=subprocess.DEVNULL).strip()
        raw = subprocess.check_output(['git', 'diff', '--name-status', '-z', '--find-renames', merge_base.decode(), head], cwd=root)
    except subprocess.CalledProcessError:
        return None
    fields = iter(raw.decode('utf-8', errors='surrogateescape').split('\0')[:-1])
    paths = []
    for status in fields:
        paths.append(next(fields))
        if status.startswith(('R', 'C')):
            paths.append(next(fields))
    return paths


def select(paths, full=False):
    all_groups, all_parts, all_images = catalog()
    groups, parts, images = {'guards'}, set(), set()
    site, migration, vulnerabilities = False, False, False
    adapter = single_machine = image_context = scan_all = full or paths is None
    reason = 'affected paths'
    if paths is None:
        full, reason = True, 'diff unavailable'
    documentation = tomllib.loads((ROOT / 'docs/inventory.toml').read_text())['pages']
    eval_groups = {g for g in all_groups if g.startswith('eval-')}
    connector_plugins = {'rss', 'x-list', 'm365-mail', 'object-storage-archive', 'object-storage-prefix'}
    for path in paths or []:
        name = path.rsplit('/', 1)[-1]
        dockerfile = name.endswith('Dockerfile') or name.startswith('Dockerfile.')
        compose = path.startswith('deploy/compose/')
        adapter |= (path.startswith((*ENGINE_PATHS, 'deploy/postgres/')) or compose or path in {
            'go.mod', 'go.sum', 'Makefile', '.github/workflows/verify.yml',
            'deploy/railway/postgres.Dockerfile', 'deploy/single-machine/compose.yaml',
            'scripts/adapter_postgres.py', 'scripts/fixtures/external-postgres.sql',
            'scripts/prepare_record_modality_masks.sql', 'scripts/record_catalog_modality_sync.sql',
        })
        single_machine |= dockerfile or compose or path.startswith((
            'deploy/single-machine/', 'deploy/railway/', 'scripts/single_machine_',
        )) or path in {'.dockerignore', '.github/workflows/verify-single-machine.yml'}
        image_context |= (dockerfile or path.endswith(('.dockerignore', '.go')) or name in {'go.mod', 'go.sum'}
                          or path.startswith(('plugins/', 'sdks/', 'deploy/plugins/')))

        if path in RELEASE_METADATA:
            continue
        if path.startswith('deploy/modal/'):
            groups.add('python')
            # This shared API module is copied into the Railway and CPU runtimes.
            if path == 'deploy/modal/embedding_api.py':
                images.update({'core', 'cpu-embeddings'})
            continue
        if path.startswith('scripts/plugin_') and path.endswith('_fixtures.py') and path.count('/') == 1:
            plugin = name.removeprefix('plugin_').removesuffix('_fixtures.py').replace('_', '-')
            groups.add('python')
            if (ROOT / 'plugins' / plugin / 'go.mod').exists():
                groups.add('sdk-go')
            parts.add('connectors' if plugin in connector_plugins else 'plugins')
            continue
        if path.startswith('scripts/') and path.endswith('.sql') and path.count('/') == 1:
            # Operator backfill scripts are separate from embedded migrations.
            groups.add('python')
            continue

        groups.update(CHEAP)
        if dockerfile:
            groups.update(all_groups)
            parts.update(all_parts)
            images.update(i.get('component', i['plugin']) for i in all_images if i['file'] == path)
            continue
        if path.startswith(('.agents/', '.claude/', '.codex/')):
            # Agent instructions are excluded from build contexts and checked by the guards.
            pass
        elif path.startswith('sdks/') and (path not in documentation or path == 'sdks/python/README.md'):
            language = path.split('/')[1]
            if language not in {'go', 'python'}:
                full, scan_all, reason = True, True, 'unknown SDK input'
                continue
            groups.add('sdk-' + language)
            groups.update(eval_groups)
            parts.update(all_parts)
            images.add('core')
            images.update(i['plugin'] for i in all_images if i['plugin']
                          and (i['target'] == 'python-plugin') == (language == 'python'))
            if language == 'go':
                vulnerabilities = True
            # The Python SDK packages its README as metadata.
            site |= path == 'sdks/python/README.md'
        elif path in documentation or path.startswith(('docs/', 'docs-site/')) or path in {
            'README.md', 'AGENTS.md', 'CLAUDE.md', 'CONTEXT.md', 'LICENSE',
            'scripts/docs.py', 'scripts/mintlify_site.py',
        }:
            site = True
        elif path.startswith('quivr-search/'):
            parts.add('demo')
            web = ROOT / 'deploy/railway/web.Dockerfile'
            if any(Path(path).match(source) or path.startswith(source.rstrip('/') + '/')
                   for source in context_sources(web.read_text())):
                images.add('web')
            # The server's import graph is checked separately from the Vite build.
            image_context |= (path.endswith(('.mjs', '.js', '.cjs'))
                              and not path.startswith(('quivr-search/tests/', 'quivr-search/journeys/')))
        elif path.startswith('scripts/eval/') or path.startswith('deploy/mlflow/'):
            groups.update(eval_groups)
        elif path.startswith('plugins/'):
            plugin = path.split('/')[1]
            entry = next((i for i in all_images if i['plugin'] == plugin), None)
            if entry is None:
                full, scan_all, reason = True, True, 'unknown plugin input'
                continue
            if not path.endswith('_test.go') and not path.startswith(f'plugins/{plugin}/tests/'):
                images.update({plugin, 'core'})
            if path.endswith('/quivr-plugin.yaml'):
                images.add('')
            if plugin in {'jev-rerank', 'core-ingest', 'core-retrieve', 'multimodal-embed'}:
                groups.update(eval_groups)
            is_go_plugin = (ROOT / 'plugins' / plugin / 'go.mod').exists()
            groups.add('sdk-go' if is_go_plugin else 'sdk-python')
            if is_go_plugin:
                vulnerabilities = True
            if plugin == 'alerts':
                parts.update({'plugins', 'monitoring', 'demo'})
            else:
                parts.add('connectors' if plugin in connector_plugins else 'plugins')
            # These plugins are also pinned by the default stack and its core proofs.
            if plugin in {'core-ingest', 'core-retrieve', 'multimodal-embed', 'pdf-text', 'newsml-g2'}:
                parts.update(all_parts)
        elif path.startswith('internal/monitoring/'):
            groups.update(eval_groups)
            parts.update({'monitoring', 'plugins', 'demo'})
            if not path.endswith('_test.go'):
                images.update({'', 'core'})
            vulnerabilities = True
        elif path.startswith('internal/connectors/'):
            groups.update(eval_groups)
            parts.update({'connectors', 'demo'})
            if not path.endswith('_test.go'):
                images.update({'', 'core'})
            vulnerabilities = True
        elif path in {'go.mod', 'go.sum'} or path.startswith(('internal/', 'cmd/', 'client/')):
            groups.update(eval_groups)
            parts.update(all_parts)
            if not path.endswith('_test.go'):
                images.update({'', 'core'})
            vulnerabilities = True
            if path in {'go.mod', 'go.sum'}:
                # Other release images use their own modules. Keep the engine's
                # dependency, generated-contract and upgrade compatibility checks.
                groups.update({'contracts', 'sdk-go', 'sdk-python'})
                migration = True
            elif path.startswith(('cmd/quivr-plugin-api/', 'cmd/quivr-reference/', 'internal/transport/generated/', 'client/')):
                groups.update({'contracts', 'sdk-go', 'sdk-python'})
            if path.startswith(('internal/adapters/postgres/', 'internal/app/', 'internal/secretinput/', 'cmd/quivr/')):
                migration = True
        elif path.startswith('migrations/'):
            groups.update(eval_groups)
            parts.update(all_parts)
            migration = True
            images.update({'', 'core'})
        elif path.startswith('contracts/'):
            groups.update(all_groups)
            parts.update(all_parts)
            images.update({'', 'core'})
            if path == 'contracts/http/v0/checks/requirements.txt':
                images.update(i['plugin'] for i in all_images if i['target'] == 'python-plugin')
            site = True
            if path.endswith(('.go', '/go.mod', '/go.sum')):
                vulnerabilities = True
        elif path.startswith(('scripts/measure_', 'tests/load/', 'conformance/')):
            # Local-only measurement inputs; the cheap lane validates Python/conformance.
            pass
        elif path.startswith('scripts/test_') and path.endswith('.py') and path.count('/') == 1:
            # The Python check discovers these tests on every PR.
            pass
        elif path == 'scripts/image_context.py':
            image_context = True
        elif compose or path.startswith(('deploy/single-machine/', 'deploy/railway/', 'deploy/postgres/',
                                         'deploy/cpu/', 'scripts/single_machine_')) or path == 'scripts/fixtures/external-postgres.sql':
            parts.update(all_parts)
            for image in all_images:
                if image.get('component') and copied(path, context_sources((ROOT / image['file']).read_text())):
                    images.add(image['component'])
                    image_context = True
        elif path in {'.gitignore', '.gitattributes', '.editorconfig', 'armada.toml', 'skills-lock.json',
                      'scripts/denylist.py', 'scripts/denylist.sha256'}:
            pass
        else:
            # Includes workflow/action, Go dependency, deployment, test and shared harness changes.
            full, scan_all, adapter, image_context = True, True, True, True
            reason = 'shared or unclassified input'
    if full:
        groups, parts = set(all_groups), set(all_parts)
        site = migration = vulnerabilities = True
    return {'groups': [g for g in all_groups if g in groups], 'parts': [p for p in all_parts if p in parts],
            'images': [i for i in all_images if scan_all or i.get('component', i['plugin']) in images], 'site': site,
            'migration-compatibility': migration, 'vulnerabilities': vulnerabilities,
            'run_adapter_postgres': adapter, 'run_single_machine': single_machine,
            'run_image_context': image_context, 'full': full, 'reason': reason}


def image_batches(images):
    """Share setup for a small PR and keep the full matrix evenly sized."""
    count = min(4, (len(images) + 1) // 2)
    batches = []
    for index in range(count):
        members = images[index::count]
        batches.append({'batch': index + 1, 'images': members,
                        'cached_inputs': any(image['cached_inputs'] for image in members)})
    return {'include': batches or [{'batch': 'unused', 'images': [], 'cached_inputs': False}]}


def complete(selected, results):
    """Every selected dependency must succeed; only explicitly irrelevant skips pass."""
    return results.get('paths-filter') == 'success' and all(
        results.get(job) == 'success' if needed else results.get(job) in {'success', 'skipped'}
        for job, needed in selected.items())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--aggregate', choices=['check', 'verify'])
    args = parser.parse_args()
    if args.aggregate:
        needs = json.loads(os.environ['CI_NEEDS'])
        outputs = needs.get('paths-filter', {}).get('outputs', {})
        if args.aggregate == 'verify' and any(outputs.get(key) not in {'true', 'false'} for key in
                                             ('has-parts', 'has-images', 'has-release-inputs', *SELECTION_FLAGS)):
            print('Missing or invalid selector outputs', file=sys.stderr)
            return 1
        selected = {'check-group': True} if args.aggregate == 'check' else {
            'check': True, 'adapter-postgres': outputs.get('run_adapter_postgres') == 'true',
            'part': outputs.get('has-parts') == 'true', 'site': outputs.get('site') == 'true',
            'migration-compatibility': outputs.get('migration-compatibility') == 'true',
            'vulnerabilities': outputs.get('vulnerabilities') == 'true',
            'image-inventory': outputs.get('has-images') == 'true',
            'release-inputs': outputs.get('has-release-inputs') == 'true',
            'image-vulnerabilities': outputs.get('has-images') == 'true',
            'single-machine': outputs.get('run_single_machine') == 'true',
        }
        results = {job: info['result'] for job, info in needs.items()}
        print(json.dumps({'selected': selected, 'results': results}, indent=2))
        return 0 if complete(selected, results) else 1
    event_name = os.environ.get('GITHUB_EVENT_NAME', '')
    event_path = os.environ.get('GITHUB_EVENT_PATH')
    event = json.loads(Path(event_path).read_text()) if event_path else {}
    pr = event.get('pull_request', {})
    labels = {label['name'] for label in pr.get('labels', [])}
    current_label = os.environ.get('CI_FULL_LABEL')
    full_label = current_label == 'true' if current_label else 'ci-full' in labels
    full = event_name != 'pull_request' or full_label
    # The workflow tests the checked-out merge commit, which may have a newer
    # base than the original event payload on a retry.
    resolved_base = os.environ.get('CI_DIFF_BASE')
    base = resolved_base or pr.get('base', {}).get('sha')
    head = 'HEAD' if resolved_base else pr.get('head', {}).get('sha', 'HEAD')
    selection = select([] if full else changed_paths(base, head), full=full)
    values = {'groups': json.dumps({'group': selection['groups']}),
              # Nonempty placeholders avoid matrix expansion errors on intentionally skipped jobs.
              'parts': json.dumps({'part': selection['parts'] or ['unused']}),
              'image-batches': json.dumps(image_batches(selection['images'])),
              'has-parts': str(bool(selection['parts'])).lower(), 'has-images': str(bool(selection['images'])).lower(),
              'has-release-inputs': str(selection['run_single_machine']
                                        or any(image['cached_inputs'] for image in selection['images'])).lower()}
    values.update({key: str(selection[key]).lower() for key in SELECTION_FLAGS})
    print(json.dumps(selection, indent=2))
    if os.environ.get('GITHUB_OUTPUT'):
        with open(os.environ['GITHUB_OUTPUT'], 'a') as output:
            for key, value in values.items():
                output.write(f'{key}={value}\n')
    if os.environ.get('GITHUB_STEP_SUMMARY'):
        with open(os.environ['GITHUB_STEP_SUMMARY'], 'a') as output:
            output.write('## Selected CI\n\n```json\n' + json.dumps(selection, indent=2) + '\n```\n')
    return 0


if __name__ == '__main__':
    sys.exit(main())
