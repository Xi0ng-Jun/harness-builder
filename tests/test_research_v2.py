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


def test_job_socket_uses_writable_short_temp_directory(monkeypatch):
    from harness_builder import research_runtime as rt

    with rt.tempfile.TemporaryDirectory(dir='/var/tmp') as short:
        monkeypatch.setattr(rt.tempfile, 'gettempdir', lambda: short)
        with rt._jobs_directory() as folder:
            assert Path(folder).parent == Path(short)
        long = Path(short) / ('x' * 100)
        long.mkdir()
        monkeypatch.setattr(rt.tempfile, 'gettempdir', lambda: str(long))
        with rt._jobs_directory() as folder:
            assert len(os.fsencode(Path(folder) / 'jobs.sock')) < 104
            assert not list(long.iterdir())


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
    from harness_builder import report
    assert report.build(v2)['development']['researcher']['sessions'] == []
    rec = dev.run()
    assert rec['agent_result']['exit_code'] == 42 and rec['rolled_back']
    assert repo.active() == 'r0'
    page = report.build(v2)
    session, = page['development']['researcher']['sessions']
    assert session['researcher'] == version and session['rolled_back'] and session['exit_code'] == 42
    assert session['requests'] == 0 and session['records'][0] < session['records'][1]
    assert '已回退' in report.render(page)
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


DEV_IMAGE = 'sha256:' + 'a' * 64


def test_dsh_private_build_modes(tmp_path):
    root = tmp_path / 'hb-dsh'
    root.mkdir()
    runtime = root / 'runtime'
    runtime.mkdir(mode=0o700)
    loader = root / 'run.mjs'
    loader.touch(mode=0o600)
    node = runtime / 'node'
    node.touch(mode=0o700)
    dep = runtime / 'dep.js'
    dep.touch(mode=0o640)
    outside = tmp_path / 'outside'
    outside.touch(mode=0o600)
    (runtime / 'link').symlink_to(outside)
    subprocess.run(['find', root, *alw.DSH_PERMISSIONS], check=True)
    assert [p.stat().st_mode & 0o777 for p in (runtime, loader, node, dep)] == [0o755, 0o644, 0o755, 0o644]
    assert (runtime / 'link').is_symlink() and outside.stat().st_mode & 0o777 == 0o600


@pytest.mark.parametrize('failure', [None, 'permissions', 'version', 'headless', 'help', 'image'])
def test_dsh_developer_image(tmp_path, monkeypatch, failure):
    (tmp_path / 'harness/product/packages').mkdir(parents=True)
    monkeypatch.setattr(os, 'getuid', lambda: 1005)
    monkeypatch.setattr(os, 'getgid', lambda: 1006)
    calls = []
    cid = 'b' * 64

    tag = f'hb-alw-dev:{cid[:16]}'

    def docker(argv, **kwargs):
        calls.append(argv)
        assert argv[0] == 'docker'
        if argv[1] == 'create':
            assert '--pull=never' in argv and argv[argv.index('--network') + 1] == 'none'
            assert '--mount' not in argv and '-v' not in argv and '-e' not in argv
            assert argv[argv.index('--entrypoint') + 1:] == ['find', alw.IMAGE, '/opt/hb-dsh', *alw.DSH_PERMISSIONS]
            return cid
        if argv[1] == 'start':
            assert argv[-1] == cid
            return ''
        if argv[1] == 'inspect':
            assert argv[-1] == cid
            return 'exited 1' if failure == 'permissions' else 'exited 0'
        if argv[1] == 'commit':
            assert argv[-2:] == [cid, tag] and 'USER 1005:1006' in argv and alw.IMAGE not in argv
            return alw.IMAGE if failure == 'image' else DEV_IMAGE
        if argv[1:3] == ['image', 'inspect']:
            assert argv[-1] == DEV_IMAGE
            return DEV_IMAGE
        if argv[1] == 'rm':
            assert argv[-1] == cid
            return cid
        if argv[1] == 'run':
            assert argv[argv.index('--user') + 1] == '1005:1006'
            assert argv[argv.index('--network') + 1] == 'none' and '--pull=never' in argv
            assert argv[argv.index('--mount') + 1].endswith(',readonly')
            assert DEV_IMAGE in argv and alw.IMAGE not in argv
            assert '--version' in argv[-3] and 'headless --help' in argv[-3]
            if failure == 'headless':
                raise subprocess.CalledProcessError(1, argv, stderr='EACCES: runtime')
            if failure == 'help':
                return '0.2.2-rc.3\nUsage: dsh'
            return 'wrong\n--approval-policy' if failure == 'version' else '0.2.2-rc.3\n--approval-policy'
        raise AssertionError(argv)

    monkeypatch.setattr(subprocess, 'check_output', docker)
    removed = []
    monkeypatch.setattr(subprocess, 'run', lambda argv, **kwargs: removed.append(argv))
    if failure:
        errors = {'headless': 'EACCES', 'version': 'version', 'permissions': 'permissions',
                  'help': 'headless help', 'image': 'pin the local'}
        with pytest.raises(alw.ConfigError, match=errors[failure]):
            alw.check_dsh(tmp_path, 'python3')
        if failure == 'permissions':
            assert not any(c[1] in ('commit', 'run') for c in calls)
    else:
        assert alw.check_dsh(tmp_path, 'python3') == DEV_IMAGE
    assert sum(c[1] == 'rm' for c in calls) == 1
    assert removed == ([['docker', 'image', 'rm', tag]] if failure in ('version', 'headless', 'help') else [])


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
    monkeypatch.setattr(alw, 'check_dsh', lambda *a: DEV_IMAGE)
    site = {'alw_repo':str(tmp_path), 'agent_image':alw.IMAGE}
    alw.configure_v2(stub_dir, cfg, site)
    alw.write(stub_dir/'scenario.json', cfg)
    scene = scenario.load(stub_dir)
    assert list(scene.exam) == sets['exam'] + sets['reserve'] and len(scene.practice) == 12
    assert scene.developer['product'] == 'dsh' and scene.developer['delivery_check'] == 'static'
    assert scene.developer['image'] == DEV_IMAGE and site['agent_image'] == alw.IMAGE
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
    description = planning.describe(plan.summary)
    assert '20 h, no request cap' in description
    assert 'Delivery: static files and hash only' in description
    assert 'Legacy go' not in description
