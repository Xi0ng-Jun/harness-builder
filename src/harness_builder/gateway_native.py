"""Temporary control adapter while the workflow scheduler migrates to Go."""
import json
import os
from pathlib import Path
import subprocess
import sys
import threading
import time

from . import window
from .gateway import CLOSE_WAIT_SECONDS, Credential, GatewayError, ReferenceGateway


def endpoint(up):
    return dict(url=up.u.geturl(), key=up.key, header=up.auth_header, prefix=up.auth_prefix)


def environment():
    return {k: os.environ[k] for k in ('SSL_CERT_FILE', 'SSL_CERT_DIR') if k in os.environ}


class NativeGateway(ReferenceGateway):
    binary = Path(sys.executable).absolute().parents[2] / 'hb-host'
    _process = None
    _started = False

    def _settings(self):
        return dict(solver=endpoint(self._up['solver']), timeout=self.upstream_timeout,
                    developer=endpoint(self._up['developer']) if 'developer' in self._up else None)

    def ask(self, model, upstream='solver', api='messages', *, prompt=None):
        if upstream not in ('solver', 'developer'):
            raise ValueError('unknown upstream role')
        if api not in ('messages', 'responses'):
            raise ValueError('unknown API format')
        data = self._settings()
        data['probe'] = dict(model=model, role=upstream, api=api, prompt=prompt)
        try:
            raw = subprocess.check_output([self.binary, '_gateway'], input=json.dumps(data).encode(),
                                          env=environment())
            reply = json.loads(raw)['result']
            return reply['status'], reply['body']
        except (OSError, subprocess.CalledProcessError, ValueError, KeyError):
            raise GatewayError('upstream request failed') from None

    def _request(self, **data):
        with self._control:
            proc = self._process
            if proc is None:
                raise GatewayError('gateway not started')
            try:
                proc.stdin.write(json.dumps(data).encode() + b'\n')
                proc.stdin.flush()
                reply = json.loads(proc.stdout.readline())
            except (OSError, ValueError):
                self.stop()
                raise GatewayError('native gateway disconnected') from None
            except BaseException:
                # Never associate an interrupted operation's reply with another call.
                self.stop()
                raise
            if 'error' in reply:
                raise GatewayError(reply['error'])
            return reply['result']

    def start(self):
        if self._process is not None or self._creds:
            raise GatewayError('start a fresh gateway before issuing keys')
        self._control = threading.RLock()
        self._process = subprocess.Popen([self.binary, '_gateway'], stdin=subprocess.PIPE,
                                         stdout=subprocess.PIPE, env=environment())
        self._started = True
        try:
            self._url = self._request(**self._settings(), listen=f'{self.listen_host}:{self.listen_port}',
                                      host=self.url_host, log=str(self.log_path or ''))
            for pool, caps in self._pool_caps.items():
                self.set_pool_caps(pool, caps)
            self.sync_deadline()
            return self
        except BaseException:
            self.stop()
            raise

    def sync_deadline(self):
        left = window.remaining_seconds()
        self._request(op='deadline', deadline=0 if left is None else time.time_ns() + int(left * 1e9))

    @property
    def url(self):
        if self._process is None:
            raise GatewayError('gateway not started')
        self.sync_deadline()
        return self._url

    def stop(self):
        if self._process is None:
            return
        with self._control:
            proc, self._process = self._process, None
            if proc is None:
                return
            try:
                proc.stdin.close()
            except BrokenPipeError:
                pass
            proc.stdout.close()
            try:
                proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()

    def start_unix(self, path):
        self._request(op='unix', path=str(path))

    def stop_unix(self):
        if self._process is not None:
            self._request(op='stop_unix')

    def set_pool_caps(self, pool, caps):
        if not self._started:
            return super().set_pool_caps(pool, caps)
        self._request(op='caps', pool=pool, caps=caps or {})

    def issue(self, owner, pool, model, caps=None, *, upstream='solver'):
        if not self._started:
            return super().issue(owner, pool, model, caps, upstream=upstream)
        key = self._request(op='issue', owner=owner, pool=pool, model=model, caps=caps or {}, role=upstream)
        self._creds[key] = Credential(owner, pool, model, caps or {}, upstream=upstream)
        return key

    def close(self, key, wait=CLOSE_WAIT_SECONDS):
        if not self._started:
            return super().close(key, wait)
        self._creds[key].open = False
        return self._request(op='close', key=key, seconds=wait)

    def wait_idle(self, timeout=None):
        return self._request(op='idle', seconds=timeout)

    def pool_usage(self, pool):
        if not self._started:
            return super().pool_usage(pool)
        return self._request(op='usage', pool=pool)

    def pool_inflight(self, pool):
        if not self._started:
            return super().pool_inflight(pool)
        return self._request(op='inflight', pool=pool)

    def pool_exceeded(self, pool):
        if not self._started:
            return super().pool_exceeded(pool)
        return self._request(op='exceeded', pool=pool)
