"""Black-box test of the extracted distribution. No user site, credentials or external model."""
import json
import shutil
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tests'))
from stub_model import StubModel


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
    cli('new', 'demo', '--example', 'tickets')
    cwd = root / 'demo'
    site = cli('prepare', '--local', '--apply', '--model', 'offline')
    assert Path(site['host']['executable']).is_relative_to(binary.parent)
    print('Interpreter libc:', site['host']['libc'], flush=True)
    if len(sys.argv) > 2:
        assert site['host']['libc'] == 'glibc 2.17'
    if not builtin:
        compare_workers(binary, root)
    agent = ['--agent', 'portable'] if builtin else []
    draft = cli('connect', *agent)['draft']
    original_prompt = (cwd / 'prompt.txt').read_text()
    draft['evaluation']['scores'] = [1, 0, 0]
    cli('connect', '--apply', data=draft)
    refusal = cli('optimize', '--test', code=1)
    assert 'HB_TRUSTED_NATIVE' in str(refusal) and not model.received
    env['HB_TRUSTED_NATIVE'] = '1'
    plan = cli('optimize', '--test')
    assert len(plan['validation']['covered']) == 4 and not model.received
    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return json.dumps({'queue': 'PAY', 'priority': 'normal'})
        context = json.loads(body['messages'][0]['content'])
        if 'feedback' not in context:
            return json.dumps({'files': {'prompt.txt': 'Candidate'}, 'reason': 'trial', 'test': 'D01'})
        return json.dumps({'files': {'prompt.txt': 'Revised'}, 'reason': 'after practice'})

    model.reply_text = reply
    cli('optimize', '--accept-plan', plan['plan_id'])
    for _ in range(60):
        result = cli('results')
        # Acceptance is recorded before the detached worker publishes the files.
        if result['stage'] == 'delivered' and result['output']:
            break
        time.sleep(.25)
    assert result['stage'] == 'delivered' and result['output'] and not result['exams'], result
    assert (Path(result['output']) / 'harness/prompt.txt').read_text() == 'Revised'
    assert (cwd / 'prompt.txt').read_text() == original_prompt
    frozen = cwd / '.hb/experiments/000001/state/frozen/scenario'
    config = json.loads((frozen / 'scenario.json').read_bytes())
    assert config['developer']['command'] == [str(binary), '_developer']
    assert config['commands'] == {op: [str(binary), '_worker', op]
                                  for op in ('run', 'score', 'enter', 'invalid')}
    assert not (frozen / 'native_worker.py').exists()
    site_data = json.loads((frozen / 'site.json').read_bytes())
    if builtin:
        assert site_data['native_solver'] == [str(binary), '_solver', 'prompt.txt']
        assert any(r['body'].get('system', '').startswith('Revised\n\n') for r in model.received)
    else:
        assert 'native_solver' not in site_data
    edits = [json.loads(r['body']['messages'][0]['content']) for r in model.received
             if 'This is the portable file editor.' in r['body'].get('system', '')]
    assert len(edits) == 2 and {key.split('/')[0] for key in edits[0]['practice']} == {'D01', 'D02'}
    assert edits[1]['files']['prompt.txt'] == 'Candidate'
    assert edits[1]['feedback']['task'] == 'D01' and 'score.json' in edits[1]['feedback']['score']
    assert result['development_runs'] == 1
    original = subprocess.check_output([binary.parent / 'runtime/bin/python3', '-I', '-B', '-m',
                                        'harness_builder', '--json', 'results', '--list'], cwd=cwd, env=env)
    binary = Path(shutil.copy2(binary, root / 'standalone'))
    assert not cli('system')['runtime_present']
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
