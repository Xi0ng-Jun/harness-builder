import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder.products.claude_code import launch as claude
from harness_builder.products.dsh import launch as dsh

# Stands in for the product's program. It checks what the launcher gave it and
# echoes the task, so the test sees that stdin reached the product unchanged.
PRODUCT = '''
import json, os, sys
from pathlib import Path
args = sys.argv[1:]
logs = Path(os.environ['HB_LOGS'])
assert 'unit-key' not in ' '.join(args)
(logs / 'program').write_text(Path(sys.argv[0]).name)
if args[0] == 'headless':
    home = Path(os.environ['DSH_HOME'])
    assert home.parent == logs
    patches = [Path(args[i + 1]) for i, a in enumerate(args) if a == '--patch']
    assert patches[-1].parent == home and 'unit-key' not in patches[-1].read_text()
    (logs / 'patches').write_text(json.dumps([str(p) for p in patches[:-1]]))
    rows = {r['id']: r for r in json.loads(patches[-1].read_bytes())}
    config = rows['agent-default-model']['config']
    assert config['model'] == 'unit-model' and config['reasoningEffort'] == 'high'
    cfg = rows['llm-deepseek']['config']
    assert cfg['baseURL'] == 'http://127.0.0.1:12345' and os.environ[cfg['apiKeyEnv']] == 'unit-key'
    assert args[-1] == '-'
else:
    def value(name):
        assert args.count(name) == 1 and not any(a.startswith(name + '=') for a in args)
        return args[args.index(name) + 1]
    assert '--print' in args and '--verbose' in args and value('--output-format') == 'stream-json'
    assert value('--model') == 'unit-model' and value('--effort') == 'high'
    assert value('--permission-mode') == 'bypassPermissions'
    assert value('--append-system-prompt') == 'from the harness'
    assert os.environ['CLAUDE_CODE_MAX_OUTPUT_TOKENS'] == '2048' and os.environ['IS_SANDBOX'] == '1'
    assert os.environ['ANTHROPIC_BASE_URL'] == 'http://127.0.0.1:12345'
    assert os.environ['ANTHROPIC_API_KEY'] == 'unit-key' and 'ANTHROPIC_AUTH_TOKEN' not in os.environ
    assert {os.environ[k] for k in ('ANTHROPIC_MODEL', 'ANTHROPIC_SMALL_FAST_MODEL',
                                    'CLAUDE_CODE_SUBAGENT_MODEL')} == {'unit-model'}
    assert Path(os.environ['CLAUDE_CONFIG_DIR']).parent == logs
    assert os.environ['HARNESS_OWN'] == 'kept'
sys.stdout.buffer.write(sys.stdin.buffer.read())
'''
DRIVER = 'import sys,json,launch;launch.PRODUCT=sys.argv[2];launch.launch(json.loads(sys.argv[1]),sys.argv[3:])'


def start(tmp_path, adapter, harness, argv=(), **extra):
    """Run the adapter's launcher against a stand-in runtime folder; return (process, logs)."""
    runtime, logs = tmp_path / 'runtime', tmp_path / 'logs'
    (runtime / 'bin').mkdir(parents=True)
    logs.mkdir()
    for name in ('claude', 'dsh', 'dsh-from-snapshot'):
        program = runtime / 'bin' / name
        program.write_text(f'#!{sys.executable}\n' + PRODUCT)
        program.chmod(0o755)
    settings = {'reasoning_effort': 'high'}
    if adapter is claude:
        settings['max_output_tokens'] = '2048'
    fixed = json.dumps({'model': 'unit-model', 'settings': settings})
    env = dict(PATH=os.environ['PATH'], HB_MODEL_URL='http://127.0.0.1:12345', HB_MODEL_KEY='unit-key',
               HB_HARNESS=str(harness), HB_MODEL='ignore-me', HB_LOGS=str(logs), **extra)
    proc = subprocess.run([sys.executable, '-B', '-c', DRIVER, fixed, str(runtime), *argv],
                          cwd=Path(adapter.__file__).parent, env=env, input=b'literal task: $(text)\n',
                          capture_output=True, timeout=5)
    return proc, logs


@pytest.mark.parametrize('adapter', [claude, dsh])
def test_initial_harness_is_complete(adapter):
    root = Path(adapter.__file__).parent
    product = json.loads((root / 'product.json').read_bytes())
    harness = root / product['harness']
    assert os.access(harness / 'start', os.X_OK) and (harness / 'MANIFEST.md').stat().st_size
    assert (root / product['launcher']).is_file()


def test_claude_code_fixed_settings_win_over_the_harness(tmp_path):
    harness = Path(claude.__file__).parent / 'harness'
    # A harness may pass its own arguments and environment; the fixed ones are not its to set.
    argv = ['--model', 'another-model', '--effort=low', '--append-system-prompt', 'from the harness',
            '--permission-mode', 'plan', '--output-format=text']
    proc, logs = start(tmp_path, claude, harness, argv, HARNESS_OWN='kept', ANTHROPIC_MODEL='another-model',
                       ANTHROPIC_AUTH_TOKEN='not-the-run-key', CLAUDE_CODE_MAX_OUTPUT_TOKENS='999999')
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout == b'literal task: $(text)\n'
    assert (logs / 'program').read_text() == 'claude'


@pytest.mark.parametrize('edited', [False, True])
def test_dsh_reads_plugins_and_edited_source_from_the_harness(tmp_path, edited):
    harness = shutil.copytree(Path(dsh.__file__).parent / 'harness', tmp_path / 'harness')
    (harness / 'plugins').mkdir()
    (harness / 'plugins/tool.mjs').write_text('export default {}\n')
    patch = harness / 'plugins/cordis.patch.json'
    patch.write_text(json.dumps([{'insert': [{'id': 'hb-local-tool', 'name': './tool.mjs'}]}]))
    if edited:
        (harness / 'product').mkdir()
    proc, logs = start(tmp_path, dsh, harness)
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout == b'literal task: $(text)\n'
    assert json.loads((logs / 'patches').read_text()) == [str(patch)]
    assert (logs / 'program').read_text() == ('dsh-from-snapshot' if edited else 'dsh')
    assert (logs / 'dsh-home/route.yml').is_file()  # DSH's own files stay with the run's logs


@pytest.mark.parametrize('rows', [
    {'insert': []}, [{'disable': 'llm-deepseek'}], [{'insert': [{'id': 'llm-deepseek', 'name': './tool.mjs'}]}],
    [{'insert': [{'id': 'hb-local-tool', 'name': '../outside.mjs'}]}],
    [{'insert': [{'id': 'hb-local-tool', 'name': './absent.mjs'}]}]])
def test_dsh_refuses_a_patch_that_is_more_than_local_plugins(tmp_path, rows):
    harness = shutil.copytree(Path(dsh.__file__).parent / 'harness', tmp_path / 'harness')
    (harness / 'plugins').mkdir()
    (harness / 'plugins/tool.mjs').write_text('export default {}\n')
    (harness / 'plugins/cordis.patch.json').write_text(json.dumps(rows))
    proc, logs = start(tmp_path, dsh, harness)
    assert proc.returncode != 0 and not (logs / 'program').exists()


def test_dsh_takes_no_arguments(tmp_path):
    proc, logs = start(tmp_path, dsh, Path(dsh.__file__).parent / 'harness', ['--model', 'another'])
    assert proc.returncode != 0 and not (logs / 'program').exists()


@pytest.mark.parametrize('adapter', [claude, dsh])
def test_unknown_product_setting_rejected(adapter):
    with pytest.raises(ValueError, match='unsupported'):
        adapter.launch({'settings': {'typo': 'high'}}, [])


def test_dsh_manifest_documents_stdin_only_and_patch_schema():
    manifest = (Path(dsh.__file__).parent / 'harness' / 'MANIFEST.md').read_text(encoding='utf-8')
    assert 'stdin' in manifest
    assert 'no CLI arguments' in manifest
    assert 'hb-local-' in manifest
    assert 'cordis.patch.json' in manifest
    assert 'config' in manifest


DEV_STUB = '''
import json, os, sys
from pathlib import Path
out = Path(os.environ['DEV_RECORD'])
record = {
    'program': Path(sys.argv[0]).name,
    'args': sys.argv[1:],
    'brief': sys.stdin.read(),
    'home': os.environ['HOME'],
    'env': {k: v for k, v in os.environ.items()},
}
if Path(sys.argv[0]).name == 'dsh':
    patch = Path(sys.argv[sys.argv.index('--patch') + 1])
    record['route'] = json.loads(patch.read_text())
out.write_text(json.dumps(record))
'''


def _run_dev_launcher(tmp_path, product_name, argv=(), *, extra_env=None):
    staged = tmp_path / 'staged'
    src = Path(__file__).resolve().parent.parent / 'src/harness_builder/products' / product_name
    staged.mkdir()
    for item in src.iterdir():
        if item.is_file() and not item.name.endswith(('.pyc', '.pyo')):
            shutil.copyfile(item, staged / item.name)
    desc = json.loads((staged / 'product.json').read_bytes())
    assert desc['developer'] == 'developer.py'

    runtime_dir = tmp_path / 'runtime'
    (runtime_dir / 'bin').mkdir(parents=True)
    for name in ('claude', 'dsh', 'dsh-from-snapshot'):
        prog = runtime_dir / 'bin' / name
        prog.write_text(f'#!{sys.executable}\n' + DEV_STUB)
        prog.chmod(0o755)
    brief = tmp_path / 'BRIEF.md'
    brief.write_text('developer brief text\n')
    home = tmp_path / 'ws/.home'
    home.mkdir(parents=True)
    record = tmp_path / 'dev_record.json'
    env = {
        'PATH': os.environ['PATH'],
        'HOME': str(home),
        'HB_BRIEF': str(brief),
        'HB_MODEL_URL': 'http://127.0.0.1:23456',
        'HB_MODEL_KEY': 'dev-sandbox-key',
        'HB_MODEL': 'dev-unit-model',
        'HB_DEVELOPER_RUNTIME': str(runtime_dir),
        'DEV_RECORD': str(record),
        **(extra_env or {}),
    }
    proc = subprocess.run(
        [sys.executable, '-B', str(staged / desc['developer']), *argv],
        cwd=tmp_path / 'ws',
        env=env,
        capture_output=True,
        text=True,
        timeout=5,
    )
    return proc, json.loads(record.read_text()) if record.exists() else None


def test_claude_code_developer_launcher_contract(tmp_path):
    proc, rec = _run_dev_launcher(
        tmp_path, 'claude_code',
        ['--model', 'bad-model', '--effort', 'low', '--debug'],
        extra_env={'ANTHROPIC_AUTH_TOKEN': 'leaked', 'ANTHROPIC_MODEL': 'bad'},
    )
    assert proc.returncode == 0, proc.stderr
    assert rec['program'] == 'claude'
    assert rec['brief'] == 'developer brief text\n'
    assert '--debug' in rec['args']
    assert rec['args'][-7:] == ['--print', '--verbose', '--output-format', 'stream-json',
                                '--model', 'dev-unit-model', '--permission-mode', 'bypassPermissions'][-7:]
    assert 'bad-model' not in rec['args'] and 'low' not in rec['args']
    assert rec['env']['ANTHROPIC_BASE_URL'] == 'http://127.0.0.1:23456'
    assert rec['env']['ANTHROPIC_API_KEY'] == 'dev-sandbox-key'
    assert 'ANTHROPIC_AUTH_TOKEN' not in rec['env']
    assert rec['env']['ANTHROPIC_MODEL'] == 'dev-unit-model'
    assert rec['env']['CLAUDE_CONFIG_DIR'] == str(tmp_path / 'ws/.home/.claude')


@pytest.mark.parametrize('argv,expected_effort', [([], None), (['--effort', 'max'], 'max')])
def test_dsh_developer_launcher_contract(tmp_path, argv, expected_effort):
    harness = tmp_path / 'fake-harness'
    (harness / 'product').mkdir(parents=True)
    proc, rec = _run_dev_launcher(
        tmp_path, 'dsh', argv,
        extra_env={'HB_HARNESS': str(harness), 'DSH_STALE': 'drop', 'DEEPSEEK_OLD': 'drop'},
    )
    assert proc.returncode == 0, proc.stderr
    assert rec['program'] == 'dsh'  # never dsh-from-snapshot
    assert rec['brief'] == 'developer brief text\n'
    assert rec['args'][:2] == ['headless', '--patch']
    assert rec['args'].count('--patch') == 1  # no plugin_args
    assert rec['args'][3:] == ['--json', '--permission-mode', 'danger-full-access',
                               '--approval-policy', 'never', '-']
    assert rec['env']['DSH_HOME'] == str(tmp_path / 'ws/.home/.dsh')
    assert rec['env']['DSH_TELEMETRY_DISABLED'] == '1'
    assert rec['env']['DEEPSEEK_BASE_URL'] == 'http://127.0.0.1:23456'
    assert 'DSH_STALE' not in rec['env'] and 'DEEPSEEK_OLD' not in rec['env']
    rows = {r['id']: r for r in rec['route']}
    assert rows['session-title-llm']['disabled'] is True
    assert rows['session-log-deepseek']['disabled'] is True
    assert rows['plugin-package-inventory-deepseek']['disabled'] is True
    assert rows['agent-default-model']['config']['model'] == 'dev-unit-model'
    expected_provider = {'baseURL': 'http://127.0.0.1:23456', 'apiKeyEnv': 'HB_MODEL_KEY'}
    if expected_effort is None:
        assert rows['llm-deepseek']['config'] == expected_provider
        assert 'reasoningEffort' not in rows['agent-default-model']['config']
    else:
        assert rows['llm-deepseek']['config'] == {**expected_provider, 'reasoningEffort': expected_effort}
        assert rows['agent-default-model']['config']['reasoningEffort'] == expected_effort


@pytest.mark.parametrize('bad_argv', [['--model', 'x'], ['--effort', 'low'], ['--effort']])
def test_dsh_developer_rejects_unsupported_args(tmp_path, bad_argv):
    proc, rec = _run_dev_launcher(tmp_path, 'dsh', bad_argv)
    assert proc.returncode != 0 and rec is None
