"""Smoke-test a real, installed Claude Code CLI against a synthetic local Messages endpoint.

Run on Linux: PYTHONPATH=src python3 tools/verify_intake.py /path/to/claude
No existing projects, user credentials, cloud model or Docker daemon are required.
"""
import fcntl
import http.server
import json
import os
from pathlib import Path
import pty
import re
import select
import signal
import shlex
import struct
import sys
import tempfile
import termios
import threading
import time


class Messages(http.server.BaseHTTPRequestHandler):
    matched = threading.Event()

    def log_message(self, *args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        context = str(request.get('messages'))
        action = 'Intake request: local-smoke' in context and 'INTAKE ONLY' in str(request.get('system'))
        if action and request.get('model') == 'hb-local-test' and 'tool_result' in context:
            if 'inventory' in context and 'catalog.csv' in context and 'guide_command' in context:
                self.matched.set()
            action = False
        print('Local Messages request:', request.get('model'), 'tool result:', 'tool_result' in context, flush=True)
        block = (dict(type='tool_use', id='toolu_test', name='Bash',
                      input=dict(command='hb-host --json start', description='Read the local intake inventory'))
                 if action else dict(type='text', text='HB_INTRO_RECEIVED'))
        message = dict(id='msg_local', type='message', role='assistant', content=[], model='hb-local-test',
                       usage=dict(input_tokens=1, output_tokens=1), stop_reason=None, stop_sequence=None)
        reason = 'tool_use' if action else 'end_turn'
        self.send_response(200)
        self.send_header('Content-Type', 'text/event-stream' if request.get('stream') else 'application/json')
        self.end_headers()
        if not request.get('stream'):
            self.wfile.write(json.dumps(dict(message, content=[block], stop_reason=reason)).encode())
            return
        def send(kind, **values):
            data = json.dumps(dict(type=kind, **values))
            self.wfile.write(f'event: {kind}\ndata: {data}\n\n'.encode())
        send('message_start', message=message)
        start = dict(block, input={}) if action else dict(block, text='')
        send('content_block_start', index=0, content_block=start)
        delta = dict(type='input_json_delta', partial_json=json.dumps(block['input'])) if action else dict(
            type='text_delta', text=block['text'])
        send('content_block_delta', index=0, delta=delta)
        send('content_block_stop', index=0)
        send('message_delta', delta=dict(stop_reason=reason, stop_sequence=None), usage=dict(output_tokens=1))
        send('message_stop')


def check(root, binary, server):
    (root / 'cli/bin').mkdir(parents=True)
    (root / 'cli/bin/claude').symlink_to(binary)
    (root / 'catalog.csv').write_text('id,split,input,label\n1,dev,one,1\n2,test,two,2\n')
    program = root / 'cli/bin/hb-host'
    source = Path(__file__).resolve().parents[1] / 'src'
    setup = ('export PYTHONPATH=' + shlex.quote(str(source)) + '\n') if (source / 'harness_builder/cli.py').is_file() else ''
    program.write_text('#!/bin/sh\n' + setup + 'exec ' + shlex.quote(sys.executable) + ' -B -m harness_builder "$@"\n')
    program.chmod(0o755)
    (root / 'site.toml').write_text(f'''harbor = "harbor"
reserve_seconds = 20
stop_grace_seconds = 10
[models]
upstream_url = "http://127.0.0.1:{server.server_port}"
upstream_key_env = "LOCAL_STUB"
[developer]
image = "python@sha256:{'1' * 64}"
args = []
[products.claude-code]
path = "cli"
''')
    env = dict(HOME=str(root), PATH=str(program.parent) + ':' + os.defpath, LOCAL_STUB='synthetic', LANG='C.UTF-8', TERM='xterm-256color',
               NO_PROXY='127.0.0.1',
               HTTPS_PROXY='http://127.0.0.1:1', HTTP_PROXY='http://127.0.0.1:1', DISABLE_AUTOUPDATER='1')
    if setup:
        env['PYTHONPATH'] = str(source)
    child, fd = pty.fork()
    if not child:
        os.chdir(root)
        fcntl.ioctl(1, termios.TIOCSWINSZ, struct.pack('HHHH', 40, 140, 0, 0))
        os.execve(sys.executable, [sys.executable, '-B', '-m', 'harness_builder', 'start', '--interactive', '--model',
                                   'hb-local-test', '--time-limit', '45s', 'local-smoke'], env)
    until = time.monotonic() + 12
    output = plain = ''
    answered = set()
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        while time.monotonic() < until:
            if Messages.matched.is_set():
                print('PASS: Claude Code received the guide, ran hb-host --json start and returned the file inventory.')
                return
            if not select.select([fd], [], [], .25)[0]:
                continue
            try:
                part = os.read(fd, 65536).decode(errors='replace')
            except OSError:
                break
            output += part
            if '\x1b[6n' in part:
                os.write(fd, b'\x1b[1;1R')
            plain = re.sub(r'\x1b\[[0-9;?<>:]*[A-Za-z]', '', output)
            condensed = ''.join(plain.lower().split())
            for prompt, answer in [('authorizeintakemodelcalls?', b'yes\r'), ('choosethetextstyle', b'\r'),
                                   ('doyouwanttousethisapikey?', b'\x1b[A\r'),
                                   ('pressentertocontinue', b'\r'),
                                   ('yes,itrustthisfolder', b'\x1b[B\r' if '❯no,exit' in condensed else b'\r'),
                                   ('doyouwanttoproceed?', b'\r')]:
                if prompt in condensed and prompt not in answered:
                    print('Terminal prompt:', prompt, flush=True)
                    time.sleep(.25)
                    if len(answer) > 1 and answer.startswith(b'\x1b'):
                        os.write(fd, answer[:-1])
                        time.sleep(.15)
                        answer = answer[-1:]
                    os.write(fd, answer)
                    answered.add(prompt)
        raise SystemExit('No matching request. Last local TTY output: ' + repr(plain[-520:]))
    finally:
        os.close(fd)
        try:
            os.killpg(child, signal.SIGTERM)
        except ProcessLookupError:
            pass
        os.waitpid(child, 0)
        server.shutdown()


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as tmp, http.server.ThreadingHTTPServer(('127.0.0.1', 0), Messages) as server:
        check(Path(tmp), Path(sys.argv[1]).resolve(strict=True), server)
