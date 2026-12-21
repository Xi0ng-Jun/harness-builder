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
        if result['stage'] == 'delivered':
            break
        time.sleep(.25)
    assert result['stage'] == 'delivered' and not result['exams'], result
    assert (Path(result['output']) / 'harness/prompt.txt').read_text() == 'Revised'
    assert (cwd / 'prompt.txt').read_text() == original_prompt
    frozen = cwd / '.hb/experiments/000001/state/frozen/scenario'
    config = json.loads((frozen / 'scenario.json').read_bytes())
    assert config['developer']['command'] == [str(binary), '_developer']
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
