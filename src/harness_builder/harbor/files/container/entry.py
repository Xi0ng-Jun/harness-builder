"""Linux task-container supervisor. Harbor downloads the declared outputs afterwards."""
import ctypes
import json
import math
import os
from pathlib import Path
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import threading
import time

if __package__:
    from .forward import Handler, Server
else:
    from forward import Handler, Server


def kill_children(sig):
    # The supervisor is a subreaper. Detached grandchildren are reparented to it
    # when their parent dies, so a process-group signal alone is insufficient.
    parents = {}
    for path in Path('/proc').glob('[0-9]*/stat'):
        try:
            parent = int(path.read_bytes().rsplit(b')', 1)[1].split()[1])
            parents.setdefault(parent, []).append(int(path.parent.name))
        except (OSError, ValueError, IndexError):
            continue
    pending = list(parents.get(os.getpid(), []))
    while pending:
        pid = pending.pop()
        pending.extend(parents.get(pid, []))
        try:
            os.kill(pid, sig)
        except ProcessLookupError:
            pass


def copy_tree(src, dst):
    """Copy regular files and folders. Links and special files are left out, never followed."""
    mode = src.lstat().st_mode
    if stat.S_ISDIR(mode):
        dst.mkdir()
        for child in src.iterdir():
            copy_tree(child, dst / child.name)
    elif stat.S_ISREG(mode):
        shutil.copyfile(src, dst)


def run(fixed, harness, logs, bridge, stdin):
    seconds = float(fixed['agent_seconds'])
    if not math.isfinite(seconds) or seconds <= 0:
        raise ValueError('invalid agent_seconds')
    if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), 'cannot supervise solver descendants')
    logs.mkdir(parents=True, exist_ok=True)
    record = dict(started=False, timed_out=False, returncode=None, seconds=0)

    def save():
        with tempfile.NamedTemporaryFile(mode='w', dir=logs, delete=False) as out:
            json.dump(record, out)
        Path(out.name).replace(logs / 'run.json')

    save()
    with Server(('127.0.0.1', 0), Handler) as proxy, tempfile.TemporaryDirectory() as tmp:
        proxy.target = str(bridge / 'gateway.sock')
        thread = threading.Thread(target=proxy.serve_forever, daemon=True)
        thread.start()
        try:
            env = {k: v for k, v in os.environ.items() if not k.startswith('HB_')}
            env.update(HB_HARNESS=str(harness), HB_MODEL=fixed['model'],
                       HB_MODEL_URL=f'http://127.0.0.1:{proxy.server_address[1]}',
                       HB_MODEL_KEY=(bridge / 'credential').read_text(), TMPDIR=tmp,
                       HB_AGENT_SECONDS=str(seconds), HB_LOGS=str(logs), NO_PROXY='localhost,127.0.0.1',
                       no_proxy='localhost,127.0.0.1')
            env.update({f'HB_SETTING_{k}': str(v) for k, v in fixed['settings'].items()})
            with (logs / 'product.stdout').open('xb') as stdout, (logs / 'product.stderr').open('xb') as stderr:
                start = time.monotonic()
                proc = subprocess.Popen([str(harness / 'start')], cwd=fixed.get('workdir'),
                                        env=env, stdin=stdin, stdout=stdout, stderr=stderr,
                                        start_new_session=True)
                try:
                    record['started'] = True
                    save()
                    proc.wait(timeout=seconds)
                except subprocess.TimeoutExpired:
                    record['timed_out'] = True
                    kill_children(signal.SIGTERM)
                    try:
                        proc.wait(timeout=2)
                    except subprocess.TimeoutExpired:
                        pass
                finally:
                    kill_children(signal.SIGKILL)
                    record.update(returncode=proc.wait(), seconds=round(time.monotonic()-start, 3))
                    save()
            if fixed.get('workdir'):
                # For whoever reads the run afterwards. It is not scoring input:
                # only the task's declared outputs are, and Harbor collects those.
                try:
                    copy_tree(Path(fixed['workdir']), logs / 'workdir')
                    record['workdir_copy'] = 'complete'
                except OSError as exc:
                    record['workdir_copy'] = f'incomplete: {type(exc).__name__}'
                save()
        finally:
            proxy.shutdown()
            thread.join()
    return 0  # a nonzero solver exit may still have produced a scoreable answer


if __name__ == '__main__':
    sys.exit(run(json.loads(Path('/opt/hb/fixed.json').read_bytes()), Path('/opt/hb-harness'),
                 Path('/logs/agent/hb'), Path('/opt/hb-bridge'), sys.stdin.buffer))
