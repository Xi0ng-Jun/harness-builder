"""Local integration: emulate Harbor mounts/downloads; keep HB and sockets real."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import threading

import pytest

from harness_builder.harbor.files import run
from harness_builder.products.claude_code import launch as claude
from harness_builder.products.dsh import launch as dsh


# Stand in for a task container: map mount destinations to the temp tree.
# Isolation itself is tested separately against representative docker inspect data.
HARBOR = '''
import json, shutil, sys
from pathlib import Path
from container.entry import run
cfg = Path(sys.argv[3]); job = json.loads(cfg.read_bytes())
service = json.loads((cfg.parent / 'compose.yaml').read_bytes())['services']['main']
mounts = {dst: Path(src) for src, dst, mode in (v.rsplit(':', 2) for v in service['volumes'])}
fixed = json.loads(mounts['/opt/hb/fixed.json'].read_bytes())
trial = Path(job['jobs_dir']) / job['job_name'] / 'trial'
work = trial / 'work'; work.mkdir(parents=True)
assert fixed['workdir'] == '/work'
fixed['workdir'] = str(work)
task = Path(job['tasks'][0]['path'])
with (task / 'instruction.md').open('rb') as prompt:
    run(fixed, mounts['/opt/hb-harness'], trial/'agent/hb', mounts['/opt/hb-bridge'], prompt)
art = trial / 'artifacts/work'; art.mkdir(parents=True)  # Harbor mirrors the container path
shutil.copyfile(work/'answer', art/'answer')
(art.parent/'manifest.json').write_text(json.dumps([
    {'source': '/work/answer', 'destination': 'artifacts/work/answer', 'type': 'file', 'status': 'ok'}]))
'''

PRODUCT = '''
import json, os, sys
from pathlib import Path
from urllib.request import Request, urlopen
args = sys.argv[1:]
if args[0] == 'headless':
    rows = {r['id']: r for r in json.loads(Path(args[args.index('--patch')+1]).read_bytes())}
    cfg = rows['llm-deepseek']['config']; url = cfg['baseURL']; key = os.environ[cfg['apiKeyEnv']]
    model = rows['agent-default-model']['config']['model']
else:
    url = os.environ['ANTHROPIC_BASE_URL']; key = os.environ['ANTHROPIC_API_KEY']; model = args[args.index('--model')+1]
body = json.dumps({'model': model, 'task': sys.stdin.read()}).encode()
with urlopen(Request(url+'/v1/messages', data=body, headers={'x-api-key': key}), timeout=4) as resp:
    Path('answer').write_bytes(resp.read())
'''


@pytest.mark.parametrize('adapter', [claude, dsh])
def test_product_roundtrip(tmp_path, adapter):
    stage = tmp_path / 'stage'
    shutil.copytree(run.HERE, stage, ignore=shutil.ignore_patterns('__pycache__'))
    product = Path(adapter.__file__).parent
    desc = json.loads((product / 'product.json').read_bytes())
    harness = shutil.copytree(product / desc['harness'], tmp_path / 'harness')
    out = tmp_path / 'out'; out.mkdir()
    runtime = tmp_path / 'runtime'
    binary = runtime / 'bin' / Path(desc['version_command'][0]).name
    binary.parent.mkdir(parents=True)
    binary.write_text(f'#!{sys.executable}\n' + PRODUCT); binary.chmod(0o755)
    # Translate only container-absolute path literals in disposable staged copies.
    launcher = stage / 'launch.py'
    launcher.write_text((product / desc['launcher']).read_text()
                        .replace("'/opt/hb/fixed.json'", repr(str(out / 'hb/fixed.json')))
                        .replace("'/opt/hb/product'", repr(str(runtime))))
    assert repr(str(runtime)) in launcher.read_text()
    start = harness / 'start'
    start.write_text(start.read_text().replace('/opt/hb/launch.py', str(launcher)))
    fake = tmp_path / 'harbor'
    fake.write_text(f'#!{sys.executable}\n' + HARBOR +
                    f"(cfg.parent/'isolation.json').write_text({json.dumps(dict.fromkeys(run.CHECKS, True))!r})\n")
    fake.chmod(0o755)
    task = stage / 'tasks/design'; task.mkdir(parents=True)
    prompt = 'Measure circuit $(text)\n\u7535\u8def\n'
    (task / 'instruction.md').write_text(prompt)
    (task / 'task.toml').write_text('artifacts=["/work/answer"]\n[agent]\ntimeout_sec=10\n'
                                   '[environment]\nworkdir="/work"\n')
    (stage / 'site.json').write_text(json.dumps(dict(tasks_dir='tasks', product_runtime=str(runtime),
                                                     harbor=str(fake), reserve_seconds=3, stop_grace_seconds=2)))
    answer = secrets.token_bytes(32)
    calls = []

    class Gateway(BaseHTTPRequestHandler):
        def do_POST(self):
            calls.append((self.path, self.headers['x-api-key'], json.loads(self.rfile.read(int(self.headers['Content-Length'])))))
            self.send_response(200); self.end_headers(); self.wfile.write(answer)

    with ThreadingHTTPServer(('127.0.0.1', 0), Gateway) as srv:
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        try:
            env = dict(PATH=os.environ['PATH'], HB_TASK='design', HB_MODEL='roundtrip', HB_HARNESS=str(harness),
                       HB_SETTING_reasoning_effort='high', HB_OUT=str(out), HB_MODEL_KEY='test-run-key',
                       HB_MODEL_URL=f'http://host.docker.internal:{srv.server_port}')
            result = subprocess.run([sys.executable, '-B', str(stage/'run.py')], env=env, cwd=stage,
                                    capture_output=True, timeout=20)
        finally:
            srv.shutdown()
    assert result.returncode == 0, result.stderr
    assert calls == [('/v1/messages', 'test-run-key', {'model': 'roundtrip', 'task': prompt})]
    assert (out / 'artifacts/work/answer').read_bytes() == answer
    assert json.loads((out / 'meta.json').read_bytes())['solver_exit_code'] == 0
    # The run keeps what the solver left and the product's own records, apart from the scored outputs.
    kept, = out.glob('harbor/*/trial/agent/hb')
    assert (kept / 'workdir/answer').read_bytes() == answer
    assert (kept / ('claude-config' if adapter is claude else 'dsh-home')).is_dir()
