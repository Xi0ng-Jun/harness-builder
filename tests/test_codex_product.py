"""Tests for the built-in codex product adapter (product.json, launch.py, developer.py, harness)."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder.products.codex import launch as codex_launch

CODEX_DIR = Path(codex_launch.__file__).resolve().parent

STUB_CODEX = '''
import json, os, sys
from pathlib import Path
logs = Path(os.environ.get('HB_LOGS') or os.environ['STUB_RECORD_DIR'])
record = {
    'program': Path(sys.argv[0]).name,
    'args': sys.argv[1:],
    'stdin': sys.stdin.read(),
    'codex_home': os.environ['CODEX_HOME'],
    'env': {k: v for k, v in os.environ.items()},
}
(logs / 'codex_record.json').write_text(json.dumps(record))
'''


def _parse_c_flags(args: list[str]) -> dict[str, object]:
    out = {}
    i = 0
    while i < len(args):
        if args[i] == '-c':
            key, val = args[i + 1].split('=', 1)
            out[key] = json.loads(val)
            i += 2
        else:
            i += 1
    return out


def test_codex_descriptor_and_initial_harness_complete():
    desc = json.loads((CODEX_DIR / 'product.json').read_bytes())
    assert desc == {
        'name': 'codex',
        'launcher': 'launch.py',
        'developer': 'developer.py',
        'harness': 'harness',
        'api': 'responses',
        'version_command': ['/opt/hb/product/bin/codex', '--version'],
        'settings': {
            'reasoning_effort': {
                'values': ['low', 'medium', 'high', 'xhigh'],
                'request_path': 'reasoning.effort',
            }
        },
    }
    harness = CODEX_DIR / desc['harness']
    start = harness / 'start'
    manifest = harness / 'MANIFEST.md'
    assert start.is_file() and os.access(start, os.X_OK)
    start_text = start.read_text(encoding='utf-8')
    assert 'PATH="$D/bin:$PATH"' in start_text
    assert 'exec python3 -B /opt/hb/launch.py' in start_text
    manifest_text = manifest.read_text(encoding='utf-8')
    assert 'stdin' in manifest_text
    assert 'no CLI arguments' in manifest_text
    assert 'codex-home/' in manifest_text
    assert 'auth.json' in manifest_text
    assert 'bin/' in manifest_text


def test_codex_launch_execve_and_codex_home_merge(tmp_path, monkeypatch):
    harness = shutil.copytree(CODEX_DIR / 'harness', tmp_path / 'harness')
    (harness / 'codex-home/skills').mkdir(parents=True)
    (harness / 'codex-home/AGENTS.md').write_text('custom agents\n', encoding='utf-8')
    (harness / 'codex-home/config.toml').write_text('model = "hijack"\n', encoding='utf-8')
    (harness / 'codex-home/skills/tip.md').write_text('tip\n', encoding='utf-8')
    logs = tmp_path / 'logs'
    logs.mkdir()

    monkeypatch.setattr(codex_launch, 'PRODUCT', str(tmp_path / 'rt'))
    monkeypatch.setenv('HB_MODEL_URL', 'http://127.0.0.1:4321/')
    monkeypatch.setenv('HB_MODEL_KEY', 'hb-secret-key')
    monkeypatch.setenv('HB_HARNESS', str(harness))
    monkeypatch.setenv('HB_LOGS', str(logs))
    monkeypatch.setenv('CODEX_OLD', 'drop-me')
    monkeypatch.setenv('OPENAI_API_KEY', 'drop-openai')
    monkeypatch.setenv('PATH', '/usr/bin:/bin')

    captured = {}

    def fake_execve(binary, argv, env):
        captured['binary'] = binary
        captured['argv'] = argv
        captured['env'] = env
        raise RuntimeError('execve-reached')

    monkeypatch.setattr(os, 'execve', fake_execve)
    with pytest.raises(RuntimeError, match='execve-reached'):
        codex_launch.launch({'model': 'gpt-5-codex', 'settings': {'reasoning_effort': 'xhigh'}}, [])

    home = logs / 'codex-home'
    assert (home / 'AGENTS.md').read_text() == 'custom agents\n'
    assert (home / 'skills/tip.md').read_text() == 'tip\n'
    assert not (home / 'auth.json').exists()

    assert captured['binary'] == f'{tmp_path / "rt"}/bin/codex'
    args = captured['argv'][1:]
    assert args[:4] == ['exec', '--json', '--skip-git-repo-check',
                        '--dangerously-bypass-approvals-and-sandbox']
    assert args[-1] == '-'
    cfg = _parse_c_flags(args)
    assert cfg == {
        'model': 'gpt-5-codex',
        'model_provider': 'hb',
        'model_providers.hb.name': 'harness-builder model exit',
        'model_providers.hb.base_url': 'http://127.0.0.1:4321/v1',
        'model_providers.hb.env_key': 'HB_MODEL_KEY',
        'model_providers.hb.wire_api': 'responses',
        'model_providers.hb.requires_openai_auth': False,
        'model_providers.hb.supports_websockets': False,
        'web_search': 'disabled',
        'analytics.enabled': False,
        'otel.exporter': 'none',
        'model_reasoning_effort': 'xhigh',
    }
    assert 'model_supports_reasoning_summaries' not in cfg
    assert 'hb-secret-key' not in ' '.join(captured['argv'])

    env = captured['env']
    assert env['CODEX_HOME'] == str(home)
    assert env['HB_MODEL_KEY'] == 'hb-secret-key'
    assert 'CODEX_OLD' not in env and 'OPENAI_API_KEY' not in env
    assert env['PATH'] == f'/usr/bin:/bin:{tmp_path / "rt"}/bin'


def test_codex_launch_subprocess_with_harness_bin(tmp_path):
    runtime = tmp_path / 'runtime'
    (runtime / 'bin').mkdir(parents=True)
    prog = runtime / 'bin/codex'
    prog.write_text(f'#!{sys.executable}\n' + STUB_CODEX)
    prog.chmod(0o755)
    harness = shutil.copytree(CODEX_DIR / 'harness', tmp_path / 'harness')
    (harness / 'bin').mkdir()
    logs = tmp_path / 'logs'
    logs.mkdir()

    driver = 'import sys,json,launch;launch.PRODUCT=sys.argv[2];launch.launch(json.loads(sys.argv[1]),sys.argv[3:])'
    fixed = json.dumps({'model': 'gpt-5-codex', 'settings': {}})
    env = {
        'PATH': f'{harness / "bin"}:{os.environ["PATH"]}',
        'HB_MODEL_URL': 'http://127.0.0.1:12345',
        'HB_MODEL_KEY': 'unit-key',
        'HB_HARNESS': str(harness),
        'HB_LOGS': str(logs),
    }
    proc = subprocess.run(
        [sys.executable, '-B', '-c', driver, fixed, str(runtime)],
        cwd=CODEX_DIR,
        env=env,
        input=b'solve the task $(verbatim)\n',
        capture_output=True,
        timeout=5,
    )
    assert proc.returncode == 0, proc.stderr
    rec = json.loads((logs / 'codex_record.json').read_text())
    assert rec['program'] == 'codex'
    assert rec['stdin'] == 'solve the task $(verbatim)\n'
    cfg = _parse_c_flags(rec['args'])
    assert cfg['model'] == 'gpt-5-codex'
    assert 'model_reasoning_effort' not in cfg
    assert rec['env']['PATH'].startswith(f'{harness / "bin"}:')


@pytest.mark.parametrize('argv,settings,msg', [
    (['--model', 'other'], {}, 'no arguments'),
    ([], {'typo': 'high'}, 'unsupported Codex solver setting'),
    ([], {'reasoning_effort': 'max'}, 'unsupported Codex reasoning effort'),
    ([], {'reasoning_effort': 'minimal'}, 'unsupported Codex reasoning effort'),
])
def test_codex_launch_rejects_invalid_args_and_settings(tmp_path, monkeypatch, argv, settings, msg):
    monkeypatch.setenv('HB_MODEL_URL', 'http://127.0.0.1:1')
    monkeypatch.setenv('HB_MODEL_KEY', 'k')
    monkeypatch.setenv('HB_HARNESS', str(CODEX_DIR / 'harness'))
    monkeypatch.setenv('HB_LOGS', str(tmp_path))
    with pytest.raises(ValueError, match=msg):
        codex_launch.launch({'model': 'm', 'settings': settings}, argv)


def test_codex_launch_rejects_auth_json_and_symlink_codex_home(tmp_path, monkeypatch):
    monkeypatch.setenv('HB_MODEL_URL', 'http://127.0.0.1:1')
    monkeypatch.setenv('HB_MODEL_KEY', 'k')
    monkeypatch.setenv('HB_LOGS', str(tmp_path / 'logs'))

    h1 = tmp_path / 'h1'
    (h1 / 'codex-home').mkdir(parents=True)
    (h1 / 'codex-home/auth.json').write_text('{}')
    monkeypatch.setenv('HB_HARNESS', str(h1))
    with pytest.raises(ValueError, match='auth.json'):
        codex_launch.launch({'model': 'm', 'settings': {}}, [])

    h2 = tmp_path / 'h2'
    h2.mkdir()
    (tmp_path / 'target').mkdir()
    (h2 / 'codex-home').symlink_to(tmp_path / 'target')
    monkeypatch.setenv('HB_HARNESS', str(h2))
    with pytest.raises(ValueError, match='symbolic link'):
        codex_launch.launch({'model': 'm', 'settings': {}}, [])


def test_codex_launch_rejects_inner_symlinks_in_codex_home(tmp_path, monkeypatch):
    monkeypatch.setenv('HB_MODEL_URL', 'http://127.0.0.1:1')
    monkeypatch.setenv('HB_MODEL_KEY', 'k')
    ext_file = tmp_path / 'secret.txt'
    ext_file.write_text('SECRET_DATA\n', encoding='utf-8')
    ext_dir = tmp_path / 'ext_skills'
    ext_dir.mkdir()
    (ext_dir / 'leak.md').write_text('leak\n', encoding='utf-8')

    cases = [
        ('file_symlink', lambda home: (home / 'AGENTS.md').symlink_to(ext_file)),
        ('nested_file_symlink', lambda home: (
            (home / 'skills').mkdir(),
            (home / 'skills/leak.md').symlink_to(ext_file),
        )),
        ('nested_dir_symlink', lambda home: (home / 'skills').symlink_to(ext_dir)),
        ('dangling_symlink', lambda home: (home / 'broken').symlink_to(tmp_path / 'nonexistent')),
    ]
    for name, setup_link in cases:
        harness = tmp_path / f'harness_{name}'
        home = harness / 'codex-home'
        home.mkdir(parents=True)
        (home / 'config.toml').write_text('# safe\n', encoding='utf-8')
        setup_link(home)
        logs = tmp_path / f'logs_{name}'
        monkeypatch.setenv('HB_HARNESS', str(harness))
        monkeypatch.setenv('HB_LOGS', str(logs))
        with pytest.raises(ValueError, match='symbolic link'):
            codex_launch.launch({'model': 'm', 'settings': {}}, [])
        assert not (logs / 'codex-home/config.toml').exists()
        assert not (logs / 'codex-home/AGENTS.md').exists()
        assert not (logs / 'codex-home/skills').exists()


@pytest.mark.parametrize('argv,expected_effort', [([], None), (['--effort', 'high'], 'high')])
@pytest.mark.parametrize('use_home', [True, False])
def test_codex_developer_is_self_contained_and_writes_workspace_codex(
        tmp_path, argv, expected_effort, use_home):
    # Copy ONLY developer.py (without launch.py) to confirm zero sibling-import dependency.
    isolated = tmp_path / 'isolated-dev'
    isolated.mkdir()
    dev_py = isolated / 'developer.py'
    shutil.copyfile(CODEX_DIR / 'developer.py', dev_py)

    runtime = tmp_path / 'runtime'
    (runtime / 'bin').mkdir(parents=True)
    prog = runtime / 'bin/codex'
    prog.write_text(f'#!{sys.executable}\n' + STUB_CODEX)
    prog.chmod(0o755)

    ws = tmp_path / 'ws'
    ws.mkdir()
    home = ws / '.home'
    home.mkdir()
    rec_dir = tmp_path / 'rec'
    rec_dir.mkdir()
    brief = tmp_path / 'BRIEF.md'
    brief.write_text('codex developer brief\n', encoding='utf-8')

    env = {
        'PATH': '/usr/bin:/bin',
        'HB_BRIEF': str(brief),
        'HB_WORKSPACE': str(ws),
        'HB_MODEL_URL': 'http://127.0.0.1:23456',
        'HB_MODEL_KEY': 'dev-key',
        'HB_MODEL': 'dev-codex-model',
        'HB_DEVELOPER_RUNTIME': str(runtime),
        'STUB_RECORD_DIR': str(rec_dir),
        'CODEX_STALE': 'drop',
        'OPENAI_API_KEY': 'drop',
    }
    if use_home:
        env['HOME'] = str(home)
    proc = subprocess.run(
        [sys.executable, '-B', str(dev_py), *argv],
        cwd=ws,
        env=env,
        capture_output=True,
        text=True,
        timeout=5,
    )
    assert proc.returncode == 0, proc.stderr
    rec = json.loads((rec_dir / 'codex_record.json').read_text())
    expected_codex_home = (home if use_home else ws) / '.codex'
    assert rec['codex_home'] == str(expected_codex_home)
    assert expected_codex_home.is_dir()
    assert rec['stdin'] == 'codex developer brief\n'
    assert 'CODEX_STALE' not in rec['env'] and 'OPENAI_API_KEY' not in rec['env']
    cfg = _parse_c_flags(rec['args'])
    assert cfg['model'] == 'dev-codex-model'
    assert cfg['model_providers.hb.base_url'] == 'http://127.0.0.1:23456/v1'
    assert cfg['model_providers.hb.wire_api'] == 'responses'
    assert cfg.get('model_reasoning_effort') == expected_effort


@pytest.mark.parametrize('bad_argv', [['--model', 'x'], ['--effort', 'max'], ['--effort']])
def test_codex_developer_rejects_unsupported_args(tmp_path, bad_argv):
    proc = subprocess.run(
        [sys.executable, '-B', str(CODEX_DIR / 'developer.py'), *bad_argv],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        timeout=5,
    )
    assert proc.returncode != 0 and 'codex developer supports' in proc.stderr
