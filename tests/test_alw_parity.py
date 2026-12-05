"""ALW parity with synthetic submissions and local Python scorer processes only."""
import json
from pathlib import Path
import shutil
import sys

import pytest

from harness_builder import alw_parity as parity


@pytest.fixture
def study(stub_dir, tmp_path, monkeypatch):
    monkeypatch.setenv('HB_MODEL_KEY', 'do-not-pass')
    old, new = stub_dir, tmp_path / 'native'
    shutil.copytree(old, new)
    repo = tmp_path / 'repo'
    src = tmp_path / 'archived'
    src.mkdir()
    (src / 'answer').write_text('14')
    for side, scene in [('legacy', old), ('native', new)]:
        site = {'alw_repo': str(repo)} if side == 'legacy' else {'tasks_dir': 'private-tasks'}
        tasks = repo / 'tasks' if side == 'legacy' else new / 'private-tasks'
        t = tasks / 'p1'
        t.mkdir(parents=True)
        (t / 'task.toml').write_text('artifacts = ["/alb-workspace/submission"]')
        (scene / 'site.json').write_text(json.dumps(site))
        cfg = json.loads((scene / 'scenario.json').read_bytes())
        where = parity.SCORES[side]
        cfg['score'] = {'file': where, 'key': 'score'}
        cfg['commands']['score'] = [sys.executable, '-B', 'fake.py']
        (scene / 'scenario.json').write_text(json.dumps(cfg))
        rel = 'submission' if side == 'legacy' else 'artifacts/alb-workspace/submission'
        (scene / 'fake.py').write_text(f'''import os
from pathlib import Path
assert 'HB_MODEL_KEY' not in os.environ
src = Path(os.environ['HB_PRODUCT']) / {rel!r} / 'answer'
s = src.read_text()
src.write_text('modified by scorer')
out = Path(os.environ['HB_OUT']) / {where!r}
out.parent.mkdir(exist_ok=True, parents=True)
out.write_text('{{"score":' + s + '}}')
''')
    return dict(legacy=old, native=new, task='p1', submission=src, audit=tmp_path / 'audit')


def invoke(study, *extra):
    return parity.main([arg for k, v in study.items() for arg in ('--' + k, str(v))] + list(extra))


def test_real_score_adapters_without_docker(study, tmp_path, monkeypatch):
    """Exercise the actual adapter scripts; only the external tools are stand-ins."""
    from harness_builder.harbor.files import job

    tools = tmp_path / 'bin'
    tools.mkdir()
    monkeypatch.setenv('PATH', str(tools))  # Never contact a real Docker daemon.

    def executable(name, body):
        path = tools / name
        path.write_text(f'#!{sys.executable}\nimport json, sys\nfrom pathlib import Path\n' + body)
        path.chmod(0o755)
        return str(path)

    executable('docker', 'pass\n')
    alw = executable('alw', '''
s = Path(sys.argv[sys.argv.index('--submission') + 1], 'answer').read_text()
where = Path(sys.argv[sys.argv.index('--out') + 1], 'verifier/evaluation')
where.mkdir(parents=True)
(where / 'metrics.json').write_text(json.dumps({'score': int(s)}))
''')
    harbor = executable('harbor', '''
p = Path(sys.argv[sys.argv.index('--config') + 1])
cfg = json.loads(p.read_bytes())
assert cfg['verifier'] == {'disable': False}
manifest = json.loads((p.parent / 'submission.json').read_bytes())
entry = manifest['/alb-workspace/submission']
s = (p.parent / 'inputs' / entry / 'answer').read_text() if entry is not None else '3'
trial = Path(cfg['jobs_dir'], cfg['job_name'], 'trial')
trial.mkdir(parents=True)
(trial / 'result.json').write_text(json.dumps({'verifier_result': {'rewards': {'reward': int(s)}}}))
''')
    for side in ('legacy', 'native'):
        stage = study[side]
        src = Path(__file__).resolve().parents[1] / 'scenarios/alw' if side == 'legacy' else job.HERE
        for file in src.glob('*.py'):
            shutil.copyfile(file, stage / file.name)
        cfg = json.loads((stage / 'scenario.json').read_bytes())
        cfg['commands']['score'] = [sys.executable, '-B', 'score.py']
        (stage / 'scenario.json').write_text(json.dumps(cfg))
        site = json.loads((stage / 'site.json').read_bytes())
        site.update({'alw': alw, 'verify_cpus': 1, 'verify_memory': '1g', 'agent_image': 'stand-in'}
                    if side == 'legacy' else {'harbor': harbor})
        (stage / 'site.json').write_text(json.dumps(site))
    assert invoke(study, '--expected-score', '14.00', '--check-empty') == 0
    report = json.loads((study['audit'] / 'comparison.json').read_bytes())
    assert [r['score'] for r in report['scorers'].values()] == ['14', '14', '3']
    assert report['checks'] == {'parity': True, 'history': True, 'above_empty': True}


@pytest.mark.parametrize('expected', ['true', 'null', 'NaN', 'Infinity', '"14"', '1/2'])
def test_reject_invalid_history_before_scoring(study, expected):
    assert invoke(study, '--expected-score', expected) == 2
    assert not study['audit'].exists()


def test_identical_scores_can_disagree_with_history(study):
    assert invoke(study, '--expected-score', '14.000000000000000001') == 1
    report = json.loads((study['audit'] / 'comparison.json').read_bytes())
    assert report['checks'] == {'parity': True, 'history': False}
    assert not (study['audit'] / 'native_empty').exists()


@pytest.mark.parametrize('baseline,code,check', [('0', 1, False), ('1', 1, False), ('-1', 0, True),
                                                ('null', 2, None)])
def test_empty_score_is_measured_not_assumed(study, baseline, code, check):
    (study['submission'] / 'answer').write_text('0')
    script = study['native'] / 'fake.py'
    script.write_text(script.read_text().replace('s = src.read_text()',
                      f's = src.read_text() if src.exists() else {baseline!r}').replace(
                      "src.write_text('modified by scorer')", ''))
    assert invoke(study, '--check-empty') == code
    report = json.loads((study['audit'] / 'comparison.json').read_bytes())
    assert report['checks'] == {'parity': True, 'above_empty': check}
    assert report['verdict'] == {0: 'match', 1: 'mismatch', 2: 'incomplete'}[code]


def test_match_isolated_and_no_overwrite(study):
    assert invoke(study) == 0
    audit = study['audit']
    report = json.loads((audit / 'comparison.json').read_bytes())
    assert report['verdict'] == 'match' and report['submission_files'] == 1
    assert all(r['score'] == '14' for r in report['scorers'].values())
    assert (study['submission'] / 'answer').read_text() == (audit / 'snapshot/answer').read_text() == '14'
    assert audit.stat().st_mode & 0o777 == 0o700
    assert invoke(study) == 2


@pytest.mark.parametrize('suffix,code', [("out.write_text('{\"score\":14.00000000000000001}')", 1),
                                         ("out.write_text('{\"score\":false}')", 2),
                                         ("out.write_text('{\"score\":NaN}')", 2),
                                         ('raise SystemExit(1)', 2)])
def test_no_false_match(study, suffix, code):
    with (study['native'] / 'fake.py').open('a') as f:
        f.write(suffix)
    assert invoke(study) == code
    report = json.loads((study['audit'] / 'comparison.json').read_bytes())
    assert report['verdict'] == ('mismatch' if code == 1 else 'incomplete')


@pytest.mark.parametrize('case', ['exam', 'task drift', 'linked input', 'overlap'])
def test_refuse_invalid_inputs(study, case):
    if case == 'exam':
        study['task'] = 'e1'
    elif case == 'task drift':
        (study['native'] / 'private-tasks/p1/extra').touch()
    elif case == 'linked input':
        (study['submission'] / 'linked').symlink_to('answer')
    else:
        study['audit'] = study['legacy'] / 'new-dir'
    assert invoke(study) == 2
    assert not (study['audit'] / 'legacy/logs').exists()
