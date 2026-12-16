import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tomllib

import pytest

from harness_builder import delivery, method, native_plan, planning, project, runtime, scenario
from harness_builder.develop import DevSession
from harness_builder.harness_repo import HarnessError
from harness_builder.ledger import Ledger
from harness_builder.researcher import Researchers
from harness_builder.sandbox import ContainerSandbox, LocalSandbox
from harness_builder.state import exclusive
from test_go import host
from tools import prepare_alw_research as alw


@pytest.fixture
def v2(edit_config, open_stub_state):
    edit_config(lambda c: c['developer'].update(method='research-v2', delivery_check='static'))
    return open_stub_state()


def test_developer_switch_and_concurrent_workers(v2, make_gateway):
    gateway = make_gateway()
    product = v2.root / 'runtime'
    (product / 'bin').mkdir(parents=True)
    # Execute the real adapter with stand-in executables; exercise the real shared model gateway.
    body = '''
import json, os, subprocess, sys, urllib.request
from pathlib import Path
def hb(*args):
    return json.loads(subprocess.check_output(['hb', *args], timeout=10))['result']
env = os.environ
brief = sys.stdin.read()
stock = Path(sys.argv[0]).name == 'dsh'
assert '--patch' in sys.argv
assert json.loads(Path(sys.argv[-7]).read_text())[-1]['config']['reasoningEffort'] == 'max'
if stock:
    assert 'engineering.md' in brief
    draft = Path('researcher')
    (draft/'GUIDE.md').write_text('Use reusable capability')
    (draft/'product').mkdir()
    (draft/'product/marker').write_text('modified source')
    (draft/'plugins').mkdir()
    (draft/'plugins/test.mjs').write_text('export default {}')
    (draft/'plugins/cordis.patch.json').write_text('[{"insert":[{"id":"hb-local-test","name":"./test.mjs"}]}]')
    version = hb('researcher', 'save')['version']
    assert version == 'r1'
    assert hb('researcher', 'list')['selected'] == 'r0'
    assert hb('researcher', 'diff', 'r0', 'r1')['changes']
    hb('researcher', 'restore', 'r1', '--to', 'candidates/research')
    assert Path('candidates/research/product/marker').exists()
    (draft/'GUIDE.md').write_text('not selected')
    Path('job.md').write_text('delegated job')
    jobs = [subprocess.Popen(['hb','worker','--brief','job.md','--researcher',version],
                             stdout=subprocess.PIPE) for _ in range(2)]
    replies = [json.loads(job.communicate(timeout=15)[0]) for job in jobs]
    assert all(r['ok'] for r in replies) and len({r['directory'] for r in replies}) == 2
    assert all((Path(r['directory'])/'result.md').is_file() for r in replies)
    hb('researcher','use',version)
else:
    assert 'Use reusable capability' in brief and 'not selected' not in brief
    assert sys.argv.count('--patch') == 2
    assert (Path(env['HB_HARNESS'])/'product/marker').read_text() == 'modified source'
    if 'HB_WORKER' in env:
        assert 'delegated job' in brief and Path(env['HOME']) == Path.cwd()/'home'
        Path('result.md').write_text('result')
    else:
        assert 'active researcher is' in brief and Path('researcher/GUIDE.md').read_text() == 'not selected'
    data = json.dumps(dict(model=env['HB_MODEL'],messages=[dict(role='user',content='hello')],max_tokens=8)).encode()
    req = urllib.request.Request(env['HB_MODEL_URL']+'/v1/messages',data=data,
          headers={'content-type':'application/json','x-api-key':env['HB_MODEL_KEY']})
    with urllib.request.urlopen(req, timeout=5) as r:
        assert r.status == 200
'''
    for name in ('dsh', 'dsh-from-snapshot'):
        exe = product / 'bin' / name
        exe.write_text(f'#!{sys.executable}\n' + body)
        exe.chmod(0o755)
    for i, expected in enumerate([2, 1]):
        session = DevSession(v2, gateway, LocalSandbox(product_runtime=product),
            command=[sys.executable, '-B', str(runtime.built_in('dsh')/'developer.py'), '--effort', 'max'])
        result = session.run()
        logs = v2.root / 'sessions' / result['session']
        assert result['agent_result']['exit_code'] == 0, (logs / 'agent.stderr').read_text()
        assert result['researcher'] == f'r{i}' and result['usage']['requests'] == expected
    assert len(v2.repo.versions()) == 1 and gateway.pool_usage('dev')['requests'] == 3
    assert not v2.ledger.last('delivery_designated')


def test_researcher_fail_closed_and_rollback(v2, make_gateway, tmp_path):
    dev = DevSession(v2, make_gateway(), LocalSandbox(), command=['false'])
    lay = dev.prepare()
    repo = Researchers(v2)
    draft = lay.workspace / 'researcher'
    bad = draft / 'start'
    bad.symlink_to(tmp_path)
    with pytest.raises(HarnessError, match='links'):
        repo.operate({'action':'save'}, lay.workspace)
    bad.unlink()
    bad.write_text('#!/bin/sh\nexit 42\n')
    bad.chmod(0o755)
    version = repo.operate({'action':'save'}, lay.workspace)['version']
    repo.select(version)
    rec = dev.run()
    assert rec['agent_result']['exit_code'] == 42 and rec['rolled_back']
    assert repo.active() == 'r0'
    with pytest.raises(HarnessError):
        repo.select('v0')
    box = ContainerSandbox('offline')
    lay = DevSession(v2, make_gateway(), box).prepare()
    argv = box.docker_argv(lay, ['true'], [], 'test')
    assert str(lay.researchers) + ':/researchers:ro' in argv
    assert 'e1' not in lay.brief.read_text().split() and 'exam' not in box.view(lay)


def test_live_status(host, v2, make_gateway):
    DevSession(v2, make_gateway(), LocalSandbox()).prepare()
    with exclusive(v2.root, 'development session'):
        v2.ledger.append('dev_session_started', session='s0001', remaining_seconds=72000, researcher='r0')
        data = json.loads(host('--json', 'status')[1])['development']
        assert data['sessions']['seconds'] == 0
        assert data['live']['researcher'] == 'r0' and 71900 <= data['live']['remaining_seconds'] <= 72000
        assert 'live:        s0001 (r0)' in host('status')[1]
    assert 'live' not in json.loads(host('--json', 'status')[1])['development']


def test_development_timeout_stops_worker(edit_config, open_stub_state, make_gateway, tmp_path):
    edit_config(lambda c: c['developer'].update(method='research-v2'))
    edit_config(lambda c: c['limits'].update(dev_seconds=2))
    state = open_stub_state()
    main = tmp_path/'main.py'
    main.write_text('''
import os, subprocess, time
from pathlib import Path
if 'HB_WORKER' in os.environ:
    Path('pid').write_text(str(os.getpid()))
    time.sleep(60)
else:
    Path('job.md').write_text('Wait')
    subprocess.run(['hb', 'worker', '--brief', 'job.md'])
''')
    result = DevSession(state, make_gateway(), LocalSandbox(), command=[sys.executable, str(main)]).run()
    assert result['agent_result']['timed_out']
    worker, = (state.root/'workspace/research/workers').iterdir()
    assert not json.loads((worker/'receipt.json').read_text())['ok']
    with pytest.raises(ProcessLookupError):
        os.kill(int((worker/'pid').read_text()), 0)


@pytest.mark.parametrize('stop', ['early', 'timeout', 'missing'])
def test_static_delivery_and_auto_exam(host, edit_config, tmp_path, stop):
    script = tmp_path / 'developer.py'
    script.write_text('''
from pathlib import Path
import json, subprocess, time
Path('harness/settings.json').write_text('{"answer":"correct","model_calls":1}')
Path('harness/MANIFEST.md').write_text('test')
def hb(*args):
    return json.loads(subprocess.check_output(['hb', *args]))['result']
assert hb('save')['version'] == 'v1'
''' + ('' if stop == 'missing' else "hb('fallback','--version','v1')\n") + '''
Path('harness/settings.json').write_text('{"answer":"wrong","model_calls":1}')
assert hb('save')['version'] == 'v2'
''' + ("hb('deliver','--version','v1')" if stop == 'early' else 'time.sleep(30)'))

    def configure(c):
        c['developer'].update(command=[sys.executable, str(script)], method='research-v2', delivery_check='static')
        c['limits'].update(dev_seconds=3, run_budget=None, parallel_runs=4)
        c['exam'].update(compare={}, repeats=1)
        if stop == 'early':
            for i in range(4, 29):
                tid = f'e{i}'
                shutil.copytree(host.scenario/'tasks/e1', host.scenario/'tasks'/tid)
                c['split']['exam'].append(tid)
                c['tasks'].append(dict(id=tid, files=f'tasks/{tid}'))
    edit_config(configure)
    code, out, err = host('--json', 'go', '--exam', '--sandbox', 'local')
    ledger = Ledger(host.state / 'ledger')
    assert ledger.verify() == []
    assert not [e for e in ledger.entries('run_started') if e['data']['area'] == 'dev/trial']
    if stop == 'missing':
        assert code == 1 and not ledger.last('exam_started') and not ledger.last('delivery_designated')
        return
    assert code == 0, (out, err)
    assert ledger.last('dev_session_finished')['data']['agent_result']['timed_out'] == (stop == 'timeout')
    assert ledger.last('delivery_checked')['data']['mode'] == 'static'
    assert ledger.last('delivery_checked')['data']['run'] is None
    assert ledger.last('delivery_designated')['data']['version'] == 'v1'
    assert len(ledger.entries('exam_run')) == (28 if stop == 'early' else 3)
    assert all(e['data']['version'] == 'v1' for e in ledger.entries('exam_run'))
    assert ledger.last('exam_finished')['data']['results']['delivered']['aggregate'] == 1
    status = json.loads(host('--json', 'status')[1])
    total = 28 if stop == 'early' else 3
    assert status['exams'][0]['progress'] == dict(finished=total, total=total, attempts=total)
    assert status['development']['researcher']['fallback'] == 'v1'
    assert 'solver fallback: v1' in host('status')[1]
    if stop == 'early':
        launcher = Path(alw.__file__).with_name('alw_v2.sh')
        lab = tmp_path/'lab'
        (lab/'.venv').mkdir(parents=True)
        (lab/'.venv/bin').symlink_to(Path(sys.executable).parent)
        env = dict(os.environ, HB_LAB=str(lab), HB_V2_RUN=str(host.state.parent))
        assert '28/28 complete' in subprocess.check_output(['bash', launcher, 'status'], env=env, text=True)
        existed = subprocess.run(['bash', launcher, 'start'], env=dict(env, ANTHROPIC_AUTH_TOKEN='stub',
            ANTHROPIC_BASE_URL='http://127.0.0.1'), capture_output=True, text=True)
        assert existed.returncode and 'Existing run' in existed.stderr
    assert json.loads(host('--json', 'verify')[1])['researcher_versions'] == []
    (host.state / 'researcher/versions/r0.json').unlink()
    assert host('verify')[0] == 1
    assert not list((host.state.parent/'output').rglob('researcher'))


def test_static_still_verifies_nomination(v2):
    v2.ledger.append('delivery_designated', version='v0', hash='wrong')
    assert delivery.check(v2, None)['outcome'] == 'failed'
    assert not delivery.accepted(v2)


def test_v2_project_time_only(configured):
    root, site = configured
    path = root / 'project.toml'
    path.write_text(path.read_text().replace('requests = 6000', 'method = "research-v2"')
                    .replace('run_budget = { requests = 1000 }', 'run_budget = {}'))
    limits = project.load_project(path, site_path=site).limits
    assert not limits['dev_budget'] and not limits['run_budget'] and limits['dev_seconds'] == 86400


def test_v2_alw_profile(stub_dir, tmp_path, monkeypatch):
    with (Path(scenario.__file__).parent/'tasksets/alw.toml').open('rb') as stream:
        data = tomllib.load(stream)
    cfg = alw.read(stub_dir / 'scenario.json')
    groups, sets = data['groups'], data['sets']
    cfg['split'] = dict(practice=sets['practice'], exam=list(sets['exam']))
    cfg['tasks'] = [dict(id=t, group=groups[t]) for t in sets['practice'] + sets['exam']]
    cfg['developer'].update(python='python3', command=['old'])
    cfg['limits'].update(dev_budget={'requests':12000}, parallel_runs=4, run_seconds=11700)
    for tid in groups:
        task = tmp_path / 'tasks' / tid
        task.mkdir(parents=True)
        (task/'task.toml').touch()
    monkeypatch.setattr(alw, 'check_benchmark', lambda site: None)
    monkeypatch.setattr(alw, 'check_dsh', lambda *a: None)
    alw.configure_v2(stub_dir, cfg, {'alw_repo':str(tmp_path)})
    alw.write(stub_dir/'scenario.json', cfg)
    scene = scenario.load(stub_dir)
    assert list(scene.exam) == sets['exam'] + sets['reserve'] and len(scene.practice) == 12
    assert scene.developer['product'] == 'dsh' and scene.developer['delivery_check'] == 'static'
    assert scene.developer['method_id'] == method.load('research-v2')['method_id']
    assert '--effort max' in scene.developer['command'][-1]
    assert not scene.limits['dev_budget'] and not scene.limits['run_budget']
    assert scene.limits['dev_seconds'] == 72000
    (stub_dir/'private/known').mkdir(parents=True)
    (stub_dir/'evaluation.toml').write_text(f'rule="fixed"\nsolver_product="dsh"\n[checks.{scene.practice[0]}]\nreference="private/known"\nscore=1\n')
    plan = native_plan.resolve(scene, target='exam')
    assert plan.summary['solver'] == plan.summary['developer'] == 'dsh'
    assert plan.summary['budget']['exam'] == {'runs':28,'max_runs':56}
    assert plan.summary['budget']['delivery_per_nomination']['max_runs'] == 0
    assert '20 h, no request cap' in planning.describe(plan.summary)
