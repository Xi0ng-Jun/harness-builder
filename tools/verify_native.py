"""Black-box test of the extracted distribution. No user site, credentials or external model."""
import fcntl
import json
import shutil
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import time
import tomllib

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tests'))
from stub_model import StubModel
from verify_static import verify as verify_static


def compare_prepare(binary, root):
    python = binary.parent / 'runtime/bin/python3'
    reference = [python, '-I', '-B', '-m', 'harness_builder']
    env = dict(HOME=str(root), PATH='/no-tools', TEST_SERVICE='https://private-canary.invalid',
               TEST_KEY='private-canary')
    flags = ['--local', '--auth', 'bearer', '--url-env', 'TEST_SERVICE', '--key-env', 'TEST_KEY',
             '--model', 'offline model']

    def call(prefix, *args, code=0, extra=None):
        proc = subprocess.run([*prefix, '--json', 'prepare', *args], cwd=here, env={**env, **(extra or {})},
                              capture_output=True, text=True, timeout=10)
        assert 'private-canary' not in proc.stdout + proc.stderr
        assert proc.returncode == code, (proc.returncode, proc.stdout, proc.stderr)
        row = json.loads(proc.stdout)
        if 'host' in row:
            for k in ('executable', 'libc', 'python'):
                del row['host'][k]
            # The same embedded product has a filesystem path in the reference engine.
            assert row['products'][0]['name'] == 'portable' and row['products'][0]['action'] == 'reuse'
            del row['products'][0]['path']
        return row

    for name, writer in [('old site', reference), ('native site', [binary])]:
        here = root / name
        here.mkdir()
        assert call(reference, *flags, code=1) == call([binary], *flags, code=1)
        denied = call([binary], '--apply', '--local', code=1, extra={'HB_INTAKE_DEADLINE': '1900000000'})
        assert denied['issues'][0]['code'] == 'INTAKE_ONLY'
        assert call([binary], '--invalid', 'private-canary', code=2)['issues'][0]['code'] == 'USAGE_ERROR'
        assert not list(here.iterdir())
        assert call(writer, *flags, '--apply')['created']
        raw = (here / 'site.toml').read_bytes()
        assert b'private-canary' not in raw
        assert call(reference, *flags, '--apply') == call([binary], *flags, '--apply')
        assert call(reference, '--auth', 'x-api-key', code=1) == call([binary], '--auth', 'x-api-key', code=1)
        assert (here / 'site.toml').read_bytes() == raw
    print('PASS: cross-engine site creation, replay, conflicts, no credentials or intake writes')


def compare_workers(binary, root):
    """Exercise the two command adapters against identical private inputs."""
    package = Path(__file__).resolve().parents[1] / 'src/harness_builder'
    scene = root / 'comparison'
    shutil.copytree(package / 'harbor/files', scene)
    for name in ('native_worker.py', 'simple_grader.py'):
        shutil.copyfile(package / name, scene / name)
    task = scene / 'tasks/T1'
    tests = task / 'tests'
    for folder in (tests / 'case', tests / 'grading', task / 'environment', scene / 'product'):
        folder.mkdir(parents=True)
    (task / 'task.toml').write_text('artifacts = ["/work/answer"]\n[environment]\nhb_native = true\n')
    (scene / 'site.json').write_text(json.dumps(dict(backend='trusted-native', tasks_dir='tasks',
        product_runtime=str(scene / 'product'), native_artifacts={'T1': 'answer'})))
    (scene / 'product.json').write_text(json.dumps({'version_command': ['/opt/hb/product/start', '--version']}))
    start = scene / 'product/start'
    start.write_text('#!/bin/sh\nif [ "$1" = --version ]; then exit 0; fi\ncat > answer\n')
    start.chmod(0o700)
    (task / 'instruction.md').write_text('yes')
    (tests / 'case/label').write_text('yes')
    settings = dict(artifact='answer', command=['python3', 'score.py', '{label}', '{submission}'])
    (tests / 'grading.json').write_text(json.dumps(settings))
    grader = tests / 'grading/score.py'
    grader.write_text('''import json, sys
from pathlib import Path
label, answer = map(Path, sys.argv[1:])
print('private diagnostic', file=sys.stderr)
print(json.dumps({'score': -2 if not answer.exists() else int(label.read_bytes() == answer.read_bytes())}))
''')
    for sample, content in [('ref', 'yes'), ('wrong', 'no')]:
        path = scene / sample / 'artifacts/work'
        path.mkdir(parents=True)
        (path / 'answer').write_text(content)
    python = binary.parent / 'runtime/bin/python3'
    env = dict(PATH=str(python.parent) + ':/bin:/usr/bin', HB_TASK='T1', HB_HARNESS=str(start.parent),
               HB_REFERENCE_PRODUCT=str(scene / 'ref'), HB_WRONG_PRODUCT=str(scene / 'wrong'),
               HB_PRODUCT=str(scene / 'ref'), HB_MODEL='local', HB_MODEL_URL='test', HB_MODEL_KEY='test',
               HB_RUN=str(scene / 'run'), HB_WORK=str(scene / 'work'))

    def compare(action, *args, code=0):
        results = []
        for prefix in ([python, '-B', 'native_worker.py'], [binary, '_worker']):
            with tempfile.TemporaryDirectory(dir=root) as scratch:
                out, private = Path(scratch) / 'out', Path(scratch) / 'private'
                out.mkdir()
                private.mkdir()
                result = subprocess.run([*prefix, action, *args], cwd=scene, timeout=10,
                    env=dict(env, HB_OUT=str(out), HB_PRIVATE_SCORE=str(private)), capture_output=True)
                assert result.returncode == code, (action, result)
                if action == 'score':
                    assert not result.stdout and not result.stderr
                    assert 'private diagnostic' in (private / 'grader.log').read_text()
                files = {str(p.relative_to(out)): json.loads(p.read_bytes()) if p.suffix == '.json'
                         else p.read_bytes() for p in out.rglob('*') if p.is_file()}
                results.append((result.stdout, files))
        assert results[0] == results[1], (action, results)
        return results[0][1]

    check = compare('qualify')['result.json']
    assert check['passed'] and [check[k] for k in ('reference', 'nop', 'replay', 'wrong')] == [1, -2, 1, 0]
    assert compare('run')['artifacts/work/answer'] == b'yes'
    compare('enter', '/bin/sh', '-c', 'exit 7', code=7)
    compare('invalid', code=10)
    (scene / 'run/out').mkdir(parents=True)
    (scene / 'run/out/meta.json').write_text('{"model":"local"}')
    for model in ('local', 'other'):
        (scene / 'run/usage.json').write_text(json.dumps(dict(successful_responses=1, requests=1,
            request_params=[dict(requests=1, params={'model': model})])))
        compare('invalid', code=0 if model == 'local' else 10)
    assert compare('score') == {'score.json': {'score': 1}}
    for raw, field, code in [('{"score":1,"score":2}', '', 1), ('{"score":true}', '', 1),
                             ('{"metric":-0.5,"details":[1]}', 'metric', 0), ('0.25', '$', 0),
                             ('{"metric":1,"a":[{"x":0,"x":1}]}', 'metric', 1), ('NaN', '$', 1)]:
        (tests / 'grading.json').write_text(json.dumps(dict(settings, field=field)))
        grader.write_text(f'import sys\nprint("private diagnostic", file=sys.stderr)\nprint({raw!r})\n')
        assert bool(compare('score', code=code)) == (code == 0)
    print('PASS: Python and Go workers agree on all five actions and malformed scores')


def compare_discovery(binary, root, project):
    python = binary.parent / 'runtime/bin/python3'
    standalone = Path(shutil.copy2(binary, root / 'standalone'))
    env = dict(HOME=str(root), PATH='/no-tools')

    def compare(folder, code=0):
        rows = []
        for prefix in ([python, '-I', '-B', '-m', 'harness_builder'], [standalone]):
            proc = subprocess.run([*prefix, '--json', 'connect', '--agent', 'portable'], cwd=folder,
                                  env=env, capture_output=True, timeout=10)
            assert proc.returncode == code, proc
            rows.append(json.loads(proc.stdout))
        assert rows[0] == rows[1], rows
        assert not (folder / 'project.toml').exists()
        return rows[0]

    draft = compare(project)['draft']
    reference = [python, '-I', '-B', '-m', 'harness_builder']

    def submit(prefix, folder, flag, data, code=0):
        proc = subprocess.run([*prefix, '--json', '--site', 'site.toml', 'connect', flag],
                              cwd=folder, env=env, input=json.dumps(data).encode(),
                              capture_output=True, timeout=10)
        assert proc.returncode == code, proc
        return json.loads(proc.stdout)

    for prefix in (reference, [standalone]):
        invalid = submit(prefix, project, '--apply', draft, 1)
        assert invalid['issues'][0]['code'] == 'SAMPLE_SCORES_INVALID', invalid
        assert not (project / 'project.toml').exists()
    draft['evaluation']['scores'] = [1, 0, 0]
    custom = dict(draft, agent=dict(draft['agent'], editable=['@task'], hours_per_task=0.25),
                  limits=dict(parallel_runs=2, run_budget=dict(total_tokens=101)))
    for data in (draft, custom):
        a, b = [submit(p, project, '--check', data) for p in (reference, [standalone])]
        assert a == b, (a, b)
        assert not (project / 'project.toml').exists()
    old = root / 'old writer'
    shutil.copytree(project, old)
    a = submit(reference, old, '--apply', draft)
    b = submit([standalone], project, '--apply', draft)
    assert Path(a.pop('site')) == old / 'site.toml' and Path(b.pop('site')) == project / 'site.toml'
    assert a == b and a['created'], (a, b)
    assert all(tomllib.loads((folder / 'project.toml').read_text()) == draft for folder in (project, old))
    assert submit([standalone], project, '--apply', custom, 1)['issues'][0]['code'] == 'PROJECT_EXISTS'
    assert submit([standalone], project, '--check', custom) == submit(reference, project, '--check', custom)
    assert tomllib.loads((project / 'project.toml').read_text()) == draft
    compare_layout(standalone, python, root, project, env)
    print('PASS: standalone check and exclusive apply match Python budgets, split, scoring and project TOML')
    single = root / 'one case'
    shutil.copytree(project, single)
    (single / 'project.toml').unlink()
    for name in ('answers/dev/D02.json', 'tickets/dev/D02.txt'):
        (single / name).unlink()
    trial = dict(custom, tasks=dict(draft['tasks'], practice=['D01'], exam=[], exam_dir=''))
    view = submit([standalone], single, '--check', trial)
    assert view == submit(reference, single, '--check', trial), view
    assert view['budget']['per_run'] == dict(requests=3, total_tokens=101, seconds=180)
    saved = submit([standalone], single, '--apply', trial)
    assert saved['next_action'] == 'confirm_trial' and saved['next_command'][-2:] == ['try', 'D01']
    assert tomllib.loads((single / 'project.toml').read_text()) == trial
    print('PASS: one public case offers trial only, with capped time and requests and unchanged draft')
    copy = root / 'test discovery'
    shutil.copytree(project, copy)
    (copy / 'project.toml').unlink()
    (copy / 'tickets/dev/D01.txt').rename(copy / 'tickets/dev/工单一.txt')
    (copy / 'tickets/unused').mkdir()
    assert compare(copy)['cases'][1].startswith('case-')
    rule = copy / 'weights.score.json'
    rule.unlink()
    assert compare(copy, 1)['next_action'] == 'request_scoring_rule'
    (copy / 'score.py').write_text('raise AssertionError()')
    assert compare(copy)['draft']['evaluation']['rule'] == 'score.py'
    rule.write_text('{}')
    assert compare(copy, 1)['issues'][0]['code'] == 'SCORER_UNRESOLVED'
    print('PASS: standalone read-only portable discovery matches Python, including Unicode and ambiguous rules')


def compare_layout(standalone, python, root, project, env):
    def layout(**request):
        return json.loads(subprocess.check_output([standalone, '_paired-layout'], cwd=project,
                          env=env, input=json.dumps(request).encode(), timeout=10))

    preview = layout()
    directory = Path(layout(parent=str(root), **preview)['directory'])
    # Force the reference implementation, even inside the native distribution.
    compare = '''
from pathlib import Path
from harness_builder import simple, evaluation, project
from harness_builder.harness_repo import tree_hash
import json, sys
simple.LAYOUT_BINARY = None
root, folder = Path.cwd(), Path(sys.argv[1])
layout, data, machine = simple.layout_for(root)
assert not layout.native_tasks
config = project.parse_project(root / 'project.toml', data, '', site_path=machine.path, generated=True)
grading = evaluation.manifest(config, machine, layout=layout)
checks = evaluation.checks(config, grading, layout=layout)
for tid, item in grading['tasks'].items():
    assert evaluation.task_identity(folder / 'tasks' / tid) == item
    for key in ('reference', 'wrong'):
        assert tree_hash(folder / 'private' / tid / key) == checks[tid][key]
print(json.dumps(dict(tasks=grading['tasks'], checks=checks)))
'''
    actual = subprocess.check_output([python, '-I', '-B', '-c', compare, directory], cwd=project,
                                     env=env, timeout=10)
    assert json.loads(actual) == preview
    invalid = dict(preview, tasks={}, parent=str(root))
    proc = subprocess.run([standalone, '_paired-layout'], input=json.dumps(invalid).encode(),
                          cwd=project, env=env, capture_output=True, timeout=10)
    assert proc.returncode and list(root.glob('hb-tasks-*')) == [directory]
    print('PASS: standalone projected tasks and samples match Python and staged trees, changed preview refused')


def compare_weighted(binary, root, project):
    # Exercise the extracted static executable without the bundled engine or tools on PATH.
    standalone = root / 'standalone'
    scene = root / 'weighted'
    tests = scene / 'tasks/D01/tests'
    for name in ('case', 'grading'):
        (tests / name).mkdir(parents=True)
    label = project / 'answers/dev/D01.json'
    shutil.copyfile(label, tests / 'case/label')
    shutil.copyfile(project / 'weights.score.json', tests / 'grading/rule.json')
    (tests / 'grading.json').write_text(json.dumps(dict(artifact='result.json', command=['@weighted-strings-v1'])))
    (scene / 'site.json').write_text(json.dumps(dict(backend='trusted-native', tasks_dir='tasks',
        product_runtime=str(root), native_artifacts={'D01': 'result.json'})))
    (scene / 'product.json').write_text(json.dumps(dict(version_command=['/opt/hb/product/standalone', '--version'])))
    for name, src in [('reference', label), ('wrong', project / 'wrong.json')]:
        target = scene / name / 'artifacts/work'
        target.mkdir(parents=True)
        shutil.copyfile(src, target / 'result.json')
    env = dict(PATH='/no-tools', HB_TASK='D01', HB_REFERENCE_PRODUCT=str(scene / 'reference'),
               HB_WRONG_PRODUCT=str(scene / 'wrong'), HB_OUT=str(scene))
    subprocess.run([standalone, '_worker', 'qualify'], cwd=scene, env=env, check=True, timeout=10)
    row = json.loads((scene / 'result.json').read_bytes())
    assert row['passed'] and [row[k] for k in ('reference', 'wrong', 'nop', 'replay')] == [1, 0, 0, 1], row
    original = Path(__file__).resolve().parents[1] / 'src/harness_builder/examples/tickets/score.py'
    for index, content in enumerate([None, '{}', 'bad JSON', label.read_text(),
                                     '{"queue":"PAY","priority":"other"}',
                                     '{"queue":"other","priority":"P1"}',
                                     '{"queue":"PAY","priority":"P1","extra":1}']):
        run = scene / str(index)
        answer = run / 'artifacts/work/result.json'
        answer.parent.mkdir(parents=True)
        if content is not None:
            answer.write_text(content)
        expected = subprocess.check_output([binary.parent / 'runtime/bin/python3', '-I', '-B', original,
                                            label, answer], env=env, timeout=10)
        subprocess.run([standalone, '_worker', 'score'], cwd=scene, check=True, timeout=10,
                       env=dict(env, HB_PRODUCT=str(run), HB_PRIVATE_SCORE=str(run), HB_OUT=str(run)))
        assert json.loads((run / 'score.json').read_bytes()) == json.loads(expected)
    print('PASS: standalone qualification and seven weighted scores match original ticket scorer')


def compare_approval(binary, frozen, root):
    ledger = frozen.parent / 'ledger/ledger.jsonl'
    entries = {e['kind']: e['data'] for e in map(json.loads, ledger.read_bytes().splitlines())}
    approval = entries['plan_accepted']
    expected = entries['evaluation_frozen']['snapshot_hash']
    python = binary.parent / 'runtime/bin/python3'
    old = subprocess.check_output([python, '-I', '-B', '-c',
        'import sys; from harness_builder.harness_repo import tree_hash; print(tree_hash(sys.argv[1]))', frozen],
        text=True, env={}).strip()
    assert old == expected
    request = dict(root=str(frozen), snapshot_hash=expected, inputs=approval['inputs'], plan_id=approval['plan_id'])

    def verify_request(data, reason=None):
        p = subprocess.run([binary, '_verify-approval'], env={}, capture_output=True, timeout=10,
                           input=json.dumps(data), text=True)
        if reason is None:
            assert p.returncode == 0 and p.stdout.strip() == expected, p
        else:
            assert p.returncode == 1 and not p.stdout and reason in p.stderr, p

    verify_request(request)
    changed = json.loads(json.dumps(request))
    changed['inputs']['limits']['dev_seconds'] += 1
    verify_request(changed, 'PLAN_CHANGED')
    changed = json.loads(json.dumps(request))
    changed['inputs']['target'] = 'exam'
    verify_request(changed, 'PLAN_CHANGED')
    # Exercise mutations on a separate copy. The real experiment remains read-only.
    copy = root / 'frozen copy'
    shutil.copytree(frozen, copy, symlinks=True)
    request['root'] = str(copy)
    verify_request(request)
    prompt = copy / 'scenario/harness/prompt.txt'
    mode = prompt.stat().st_mode
    prompt.chmod(mode ^ 0o100)
    verify_request(request, 'Frozen snapshot changed')
    prompt.chmod(mode)
    request['snapshot_hash'] = ''
    for name in ('method', 'evaluation'):
        file = copy / f'{name}.json'
        original = file.read_bytes()
        file.chmod(0o600)
        file.write_text(json.dumps(dict(json.loads(original), changed=True)))
        verify_request(request, f'frozen {name} differs')
        file.write_bytes(original)
    print('PASS: matching approval and tree identities, rejected altered scope, budget, method, evaluation and executable bit')


def verify(archive, root, model, *, builtin=False):
    with tarfile.open(archive) as tar:
        tar.extractall(root, filter='data')
    binary, = root.glob('*/hb-host')
    if len(sys.argv) > 2:
        libc = Path(sys.argv[2]).resolve(strict=True)
        python = binary.parent / 'runtime/bin/python3.13'
        subprocess.run(['patchelf', '--set-interpreter', libc / 'ld-2.17.so', '--set-rpath', libc,
                        '--force-rpath', python], check=True)
    cwd = root
    env = dict(HOME=str(root), PATH='/usr/bin:/bin', ANTHROPIC_BASE_URL=model.url,
               ANTHROPIC_AUTH_TOKEN=model.key, PYTHONHOME='/nonexistent', PYTHONPATH='/nonexistent')

    def cli(*args, data=None, code=0):
        p = subprocess.run([binary, '--json', *args], input=json.dumps(data), text=True,
                           cwd=cwd, env=env, capture_output=True, timeout=45)
        if p.returncode != code:
            raise RuntimeError((args, p.returncode, p.stdout, p.stderr))
        return json.loads(p.stdout)

    assert cli('system')['runtime_present']
    subprocess.run([binary.parent / 'runtime/bin/python3', '-I', '-B', '-c',
                    'from harness_builder.gateway import Gateway; assert Gateway.__name__ == "NativeGateway"'],
                   check=True, cwd=cwd, env=env)
    cli('new', 'demo', '--example', 'tickets-native' if builtin else 'tickets')
    cwd = root / 'demo'
    site = cli('prepare', '--local', '--apply', '--model', 'offline')
    assert Path(site['host']['executable']) == binary and site['host']['libc'] == 'static'
    assert site['products'][0]['path'] == '@portable'
    libc_version = subprocess.check_output([binary.parent / 'runtime/bin/python3', '-I', '-B', '-c',
        'import os; print(os.confstr("CS_GNU_LIBC_VERSION"))'], text=True, cwd=cwd, env=env).strip()
    print('Interpreter libc:', libc_version, flush=True)
    if len(sys.argv) > 2:
        assert libc_version == 'glibc 2.17'
    if not builtin:
        compare_prepare(binary, root)
        compare_workers(binary, root)
        with tempfile.TemporaryDirectory(dir=root) as folder:
            verify_static(binary, Path(folder), reference=binary)
    agent = ['--agent', 'portable'] if builtin else []
    draft = cli('connect', *agent)['draft']
    if builtin:
        assert not list(cwd.rglob('*.py'))
        assert draft['evaluation']['rule'] == 'weights.score.json'
        assert draft['agent']['runtime'] == '@portable'
        compare_discovery(binary, root, cwd)
        compare_weighted(binary, root, cwd)
    original_prompt = (cwd / 'prompt.txt').read_text()
    draft['evaluation']['scores'] = [1, 0, 0]
    if not builtin:
        cli('connect', '--apply', data=draft)
    refusal = cli('optimize', '--test', code=1)
    assert 'HB_TRUSTED_NATIVE' in str(refusal) and not model.received
    env['HB_TRUSTED_NATIVE'] = '1'
    if builtin:
        one = cli('plan', '--test-one', 'D02')
        assert one['sample']['passed'] and not one['ready'] and not one['launch_ready']
        assert cli('plan', code=1)['validation_progress']['reported'] == 1
        assert not model.received
    plan = cli('optimize', '--test')
    assert len(plan['validation']['covered']) == 4 and not model.received
    if builtin:
        assert plan['validation']['resumed'] == ['D02'], plan['validation']
        print('PASS: single check did not authorize launch; full qualification reused only D02')
        rule = cwd / 'weights.score.json'
        source = rule.read_bytes()
        rule.write_bytes(source.replace(b'"queue":7', b'"queue":6'))
        assert cli('optimize', '--accept-plan', plan['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        assert not model.received
        rule.write_bytes(source)
    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return json.dumps({'queue': 'PAY', 'priority': 'normal'})
        context = json.loads(body['messages'][0]['content'])
        if 'feedback' not in context:
            return json.dumps({'files': {'prompt.txt': 'Candidate'}, 'reason': 'trial', 'test': 'D01'})
        return json.dumps({'files': {'prompt.txt': 'Revised'}, 'reason': 'after practice'})

    model.reply_text = reply
    log = cwd / '.hb/experiments/000001/state/ledger'
    path = log / 'ledger.jsonl'
    pending = log / 'pending.jsonl'

    def encode(obj):
        return json.dumps(obj, separators=(',', ':')).encode()

    def interrupt_last_write():
        rows = path.read_bytes().splitlines(keepends=True)
        final = json.loads((log / 'head.json').read_bytes())
        prefix = b''.join(rows[:-1])
        pending.write_bytes(encode(dict(offset=len(prefix), final=final)) + b'\n' + rows[-1])
        if prefix:
            previous = dict(count=len(rows)-1, hash=json.loads(rows[-2])['hash'])
            (log / 'head.json').write_bytes(encode(previous))
        else:
            (log / 'head.json').unlink()
        torn = prefix + rows[-1][:10]
        path.write_bytes(torn)
        return torn

    if builtin:
        log.mkdir(parents=True)
        deadline = int(time.time()) + plan['experiment']['seconds']
        started = dict(experiment=plan['experiment'], plan_id=plan['plan_id'], deadline=deadline)
        request = dict(action='append', dir=str(log), entries=[dict(kind='experiment_started', data=started)])
        first = subprocess.check_output([binary, '_ledger'], input=encode(request), env={}, timeout=10)
        assert json.loads(first)[0]['data'] == started
        torn = interrupt_last_write()
        resume = ('optimize', '--resume', '000001')
        assert cli(*resume)['plan_id'] == plan['plan_id']
        denied = cli(*resume, '--accept-plan', 'wrong', code=1)
        assert 'PLAN_CHANGED' in str(denied) and not model.received
        assert pending.exists() and path.read_bytes() == torn
        cli(*resume, '--accept-plan', plan['plan_id'])
        with (log / 'lock').open('rb') as guard:
            fcntl.flock(guard, fcntl.LOCK_SH)
            assert not pending.exists()
            assert json.loads(path.read_bytes().splitlines()[0])['data'] == started
        print('PASS: approved resume repairs interrupted first record with original deadline')
    else:
        cli('optimize', '--accept-plan', plan['plan_id'])
    for _ in range(60):
        result = cli('results')
        # Acceptance is recorded before the detached worker publishes the files.
        if (result['stage'] == 'delivered' and result['output'] and
                cli('results', '--list')['experiments'][0]['stage'] == 'delivered'):
            break
        time.sleep(.25)
    assert result['stage'] == 'delivered' and result['output'] and not result['exams'], result
    assert (Path(result['output']) / 'harness/prompt.txt').read_text() == 'Revised'
    assert (cwd / 'prompt.txt').read_text() == original_prompt
    frozen = cwd / '.hb/experiments/000001/state/frozen/scenario'
    compare_approval(binary, frozen.parent, root)
    config = json.loads((frozen / 'scenario.json').read_bytes())
    assert config['developer']['command'] == [str(binary), '_developer']
    assert config['commands'] == {op: [str(binary), '_worker', op]
                                  for op in ('run', 'score', 'enter', 'invalid')}
    assert not (frozen / 'native_worker.py').exists()
    site_data = json.loads((frozen / 'site.json').read_bytes())
    if builtin:
        assert site_data['native_solver'] == [str(binary), '_solver', 'prompt.txt']
        assert not list((frozen / 'tasks').rglob('verify.py'))
        assert not list((frozen / 'tasks').rglob('test.sh'))
        assert len(list((frozen / 'tasks').rglob('grading.json'))) == 4
        assert any(r['body'].get('system', '').startswith('Revised\n\n') for r in model.received)
    else:
        assert 'native_solver' not in site_data
    edits = [json.loads(r['body']['messages'][0]['content']) for r in model.received
             if 'This is the portable file editor.' in r['body'].get('system', '')]
    assert len(edits) == 2 and {key.split('/')[0] for key in edits[0]['practice']} == {'D01', 'D02'}
    assert edits[1]['files']['prompt.txt'] == 'Candidate'
    assert edits[1]['feedback']['task'] == 'D01' and 'score.json' in edits[1]['feedback']['score']
    assert result['development_runs'] == 1
    # Simulate losing power during the final journaled event, in a test project only.
    torn = interrupt_last_write()
    requests = len(model.received)
    assert cli('results')['stage'] == 'delivered'
    assert cli('results', '--list')['experiments'][0]['stage'] == 'delivered'
    denied = cli('optimize', '--resume', '000001', '--accept-plan', plan['plan_id'], code=1)
    assert 'ALREADY_DELIVERED' in str(denied) and len(model.received) == requests, denied
    assert pending.exists() and path.read_bytes() == torn
    print('PASS: interrupted publication remains readable; no re-launch or implicit repair')
    original = subprocess.check_output([binary.parent / 'runtime/bin/python3', '-I', '-B', '-m',
                                        'harness_builder', '--json', 'results', '--list'], cwd=cwd, env=env)
    binary = Path(shutil.copy2(binary, root / 'standalone'))
    assert not cli('system')['runtime_present']
    assert not cli('prepare', '--local', '--apply', '--model', 'offline')['created']
    assert cli('prepare', '--local', '--model', 'other', code=1)['issues'][0]['code'] == 'SITE_CONFLICT'
    project = cwd
    cwd = root / 'fresh'
    cwd.mkdir()
    assert cli('prepare', '--local', code=1)['next_action'] == 'confirm_site'
    assert not (cwd / 'site.toml').exists()
    assert cli('prepare', '--local', '--apply')['created']
    assert model.key not in (cwd / 'site.toml').read_text()
    cwd = project
    listing = cli('results', '--list')
    assert listing == json.loads(original), listing
    number = listing['experiments'][0]['id']
    first = cli('events', number, '--limit', '1')
    assert first['has_more'] and first['next_seq'] == 1
    assert first['events'][0]['kind'] == 'experiment_started'
    page = cli('events', number, '--from', '1')
    assert page['events'][0]['seq'] == 1
    assert all(set(row) == {'seq', 'kind', 'time'} for row in page['events'])
    print('PASS: standalone binary, matching experiment list, paged event metadata')
    print('PASS: native developer,', 'native solver' if builtin else 'external Python solver',
          'consent, 4 cases, detached optimization, delivery')


if __name__ == '__main__':
    for builtin in (False, True):
        stub = StubModel().start()
        try:
            with tempfile.TemporaryDirectory(prefix='hb native ') as folder:
                verify(Path(sys.argv[1]).resolve(), Path(folder), stub, builtin=builtin)
        finally:
            stub.stop()
