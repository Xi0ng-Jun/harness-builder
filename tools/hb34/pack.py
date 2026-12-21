'''Generate the paste-once launch text. No host config, task answers or keys embedded.'''
import base64
from hashlib import sha256
import lzma
from pathlib import Path
import subprocess as sp
import sys
import textwrap

HERE = Path(__file__).resolve().parent
TOP = HERE.parents[1]


def package():
    scripts = ['tools/hb34/'+name for name in ('grade.py','tasks.py','run.py','results34.py')]
    packet = sp.check_output(['git','archive','--format=tar','HEAD','src/harness_builder',*scripts],cwd=TOP)
    data = lzma.compress(packet)
    return BOOT.replace('DIGEST',sha256(data).hexdigest()).replace('PAYLOAD',
        '\n'.join(textwrap.wrap(base64.b64encode(data).decode(), 112)))


BOOT = r'''(
R="${HB34_ROOT:?Set HB34_ROOT to the preflight directory}"
export HB34_MODEL="${HB34_MODEL:?Set HB34_MODEL to the model name}"
cd "$R" || exit 1
umask 077
".venv/bin/python" -IBu - <<'HB34_RELEASE'
import base64, fcntl, hashlib, io, os, subprocess as sp, sys, tarfile, tempfile, time
from pathlib import Path
data=base64.b64decode(''' + "'''" + r'''
PAYLOAD
''' + "'''" + r''')
if hashlib.sha256(data).hexdigest()!='DIGEST': sys.exit('INCOMPLETE PASTE: stopped')
base=Path.cwd()
out=base/'hb34'
old=base/'projects/hwe-source-auto'
if not (old/'site.toml').is_file() or not (old/'project.toml').is_file(): sys.exit('Missing previous preflight')
lock=open(old/'launch.lock','a')
fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
if out.exists(): sys.exit('Already installed: inspect hb34/launch.log. No duplicate started.')
with tempfile.TemporaryDirectory(dir=base) as tmp:
    with tarfile.open(fileobj=io.BytesIO(data),mode='r:xz') as tar:
        tar.extractall(tmp,filter='data')
    stage=Path(tmp)/'tools/hb34'
    (Path(tmp)/'src').rename(stage/'engine')
    pkg=stage/'engine/harness_builder'
    # This experiment submits an entire repository. No submission means the unmodified image (NOP).
    score=pkg/'harbor/files/score_agent.py'
    src=score.read_text()
    marker="            await sh('rm', '-rf', '--', remote)"
    if src.count(marker)!=1: sys.exit('Unexpected grading adapter')
    score.write_text(src.replace(marker,"            if remote == '/home/ibex' and rel is None:\n                continue\n"+marker))
    brief=pkg/'methods/research-v2/brief.md'
    brief.write_text('Read the protocol in {materials}/*-protocol/STUDY.md now. Follow its reporting requirement. '
                     'For a SOURCE study, publishing the practice-cited standalone note with hb researcher share '
                     'is a required deliverable. Do so early and confirm success via hb researcher list. '
                     'Use hb fallback --version v0 early for expiry, then update as warranted. '
                     'Allow time to deliver.\n\n'+brief.read_text())
    env=dict(os.environ,PYTHONPATH=str(pkg.parent),PYTHONDONTWRITEBYTECODE='1')
    sp.run([sys.executable,'-B','-c','import run, results34, harness_builder.study'],env=env,cwd=stage,check=True)
    stage.rename(out)
env['PYTHONPATH']=str(out/'engine')
with (out/'launch.log').open('ab') as log:
    p=sp.Popen([sys.executable,'-Bu',out/'run.py'],env=env,cwd=out,stdin=sp.DEVNULL,
               stdout=log,stderr=sp.STDOUT,start_new_session=True,pass_fds=(lock.fileno(),))
(out/'controller.pid').write_text(str(p.pid)+'\n')
time.sleep(2)
print('QUEUED' if p.poll() is None else 'CHECK LOG',out/'launch.log')
print((out/'launch.log').read_text(errors='replace')[-550:])
HB34_RELEASE
) || echo 'HB34: not queued'
'''


if __name__ == '__main__':
    target = Path(sys.argv[1])
    target.write_text(package(),encoding='ascii')
    print(target,target.stat().st_size)
