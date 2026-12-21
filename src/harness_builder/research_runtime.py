"""Standalone sandbox-side entry point. Never execute developer code in the host service."""
import json
import os
from pathlib import Path
import re
import signal
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time


def launch():
    env = os.environ
    base = json.loads((Path(env['HB_BIN']) / 'base.json').read_text())
    folder = Path(env['HB_RESEARCHER'])
    if sys.argv[1:] == ['base']:
        os.execvp(base[0], base)
    start = folder / 'start'
    if start.is_file():
        os.execv(str(start), [str(start)])
    os.execvp(base[0], base)


def run_job(name, prompt, timeout, stopping):
    env = os.environ.copy()
    ws = Path(env['HB_WORKSPACE'])
    if name == 'draft':
        folder = ws / 'researcher'
    elif re.fullmatch('r[0-9]+', name):
        folder = Path(env['HB_RESEARCHERS']) / name
    else:
        raise ValueError('Expected --researcher rN or draft')
    if not folder.is_dir() or (timeout is not None and (type(timeout) is not int or timeout <= 0)):
        raise ValueError('Unknown researcher or non-positive timeout')
    guide = folder / 'GUIDE.md'
    if guide.is_file():
        prompt += '\nResearch notes (advisory):\n' + guide.read_text(encoding='utf-8')
    workers = ws / 'research/workers'
    workers.mkdir(parents=True, exist_ok=True)
    job = Path(tempfile.mkdtemp(prefix='worker-', dir=workers))
    home = job / 'home'
    home.mkdir()
    brief = job / 'brief.md'
    brief.write_text('You are a delegated developer in a shared sandbox. Follow the fixed rules in '
                     '$HB_ROOT_BRIEF. Do not nominate, change the active researcher, or overwrite '
                     'other work. Write your findings to result.md in the current directory.\n' + prompt)
    env.update(HB_BRIEF=str(brief), HB_RESEARCHER=str(folder), HB_WORKER=job.name, HOME=str(home))
    started = time.monotonic()
    info = dict(directory=str(job), researcher=name, started=time.time())
    (job / 'request.json').write_text(json.dumps(info))
    with (job / 'stdout').open('wb') as out, (job / 'stderr').open('wb') as err:
        proc = subprocess.Popen([env['HB_PYTHON'], '-B', __file__, 'child'], cwd=job, env=env,
                                stdin=subprocess.DEVNULL, stdout=out, stderr=err,
                                start_new_session=True)
        expired = False
        try:
            while not stopping.is_set() and proc.poll() is None:
                if timeout is not None and time.monotonic() - started >= timeout:
                    expired = True
                    break
                stopping.wait(0.1)
        finally:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.wait()
    info.update(ok=not expired and proc.returncode == 0, exit_code=proc.returncode,
                seconds=round(time.monotonic() - started, 3), timed_out=expired)
    (job / 'receipt.json').write_text(json.dumps(info))
    return info


class Jobs(socketserver.StreamRequestHandler):
    def handle(self):
        try:
            self.connection.settimeout(5)
            data = json.loads(self.rfile.readline(1024 * 1024))
            info = run_job(data['researcher'], data['brief'], data['timeout'], self.server.stopping)
        except (OSError, ValueError, TypeError, KeyError) as exc:
            info = dict(ok=False, error=str(exc))
        try:
            self.wfile.write(json.dumps(info).encode() + b'\n')
        except BrokenPipeError:
            pass  # The caller can still read the receipt in the job directory.


def _jobs_directory():
    # Keep the Unix socket path short even when a runner sets a deep TMPDIR.
    for parent in dict.fromkeys((tempfile.gettempdir(), '/tmp', '/var/tmp')):
        try:
            directory = tempfile.TemporaryDirectory(prefix='hb-jobs-', dir=parent)
        except (PermissionError, FileNotFoundError, NotADirectoryError):
            continue
        if len(os.fsencode(Path(directory.name) / 'jobs.sock')) < 104:
            return directory
        directory.cleanup()
    raise RuntimeError('Set TMPDIR to a short writable path for the developer job socket')


def main():
    if sys.argv[1:] in (['base'], ['child']):
        launch()
    # Let the coordinator unwind and reap worker groups on host timeout, too.
    signal.signal(signal.SIGTERM, lambda signum, frame: sys.exit(128 + signum))
    # DSH intentionally strips model credentials from shell tools. Launch each
    # worker as a sibling with the original sandbox environment, not from a tool.
    with _jobs_directory() as tmp:
        path = str(Path(tmp) / 'jobs.sock')
        os.environ['HB_WORKER_SOCKET'] = path
        with socketserver.ThreadingUnixStreamServer(path, Jobs) as server:
            server.stopping = threading.Event()
            thread = threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True)
            thread.start()
            try:
                return subprocess.call([sys.executable, '-B', __file__, 'child'])
            finally:
                server.stopping.set()
                server.shutdown()
                thread.join()


def worker(args):
    """One blocking child; callers can schedule several concurrently via subprocess."""
    active = Path(os.environ['HB_RESEARCHER']).name
    name = args.researcher or ('draft' if active == 'researcher' else active)
    try:
        data = dict(researcher=name, brief=Path(args.brief).read_text(encoding='utf-8'), timeout=args.timeout)
        request = json.dumps(data, ensure_ascii=False).encode() + b'\n'
        if len(request) > 1024 * 1024:
            raise ValueError('Use a shorter worker assignment (<=1 MiB)')
        with socket.socket(socket.AF_UNIX) as sock:
            sock.connect(os.environ['HB_WORKER_SOCKET'])
            sock.sendall(request)
            with sock.makefile('rb') as stream:
                info = json.loads(stream.readline())
    except (OSError, ValueError, KeyError) as exc:
        info = dict(ok=False, error=str(exc))
    print(json.dumps(info))
    return 0 if info['ok'] else 1


if __name__ == '__main__':
    sys.exit(main())
