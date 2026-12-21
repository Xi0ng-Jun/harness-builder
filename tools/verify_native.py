"""Black-box test of the extracted distribution. No user site, credentials or external model."""
import json
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tests'))
from stub_model import StubModel


def verify(archive, root, model):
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
    cli('new', 'demo', '--example', 'tickets')
    cwd = root / 'demo'
    site = cli('prepare', '--local', '--apply', '--model', 'offline')
    assert Path(site['host']['executable']).is_relative_to(binary.parent)
    print('Interpreter libc:', site['host']['libc'], flush=True)
    if len(sys.argv) > 2:
        assert site['host']['libc'] == 'glibc 2.17'
    draft = cli('connect')['draft']
    draft['evaluation']['scores'] = [1, 0, 0]
    cli('connect', '--apply', data=draft)
    refusal = cli('optimize', '--test', code=1)
    assert 'HB_TRUSTED_NATIVE' in str(refusal) and not model.received
    env['HB_TRUSTED_NATIVE'] = '1'
    plan = cli('optimize', '--test')
    assert len(plan['validation']['covered']) == 4 and not model.received
    model.reply_text = json.dumps({'files': {'prompt.txt': 'Revised'}, 'reason': 'test', 'queue': 'PAY'})
    cli('optimize', '--accept-plan', plan['plan_id'])
    for _ in range(60):
        result = cli('results')
        if result['stage'] == 'delivered':
            break
        time.sleep(.25)
    assert result['stage'] == 'delivered' and not result['exams'], result
    assert (Path(result['output']) / 'harness/prompt.txt').read_text() == 'Revised'
    print('PASS: bundled runtime, consent, 4 cases, detached optimization, delivery')


if __name__ == '__main__':
    stub = StubModel().start()
    try:
        with tempfile.TemporaryDirectory(prefix='hb native ') as folder:
            verify(Path(sys.argv[1]).resolve(), Path(folder), stub)
    finally:
        stub.stop()
