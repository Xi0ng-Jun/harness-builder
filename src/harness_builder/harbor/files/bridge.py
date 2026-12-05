"""Host half of the offline solver's model route. No upstream credentials here."""
from contextlib import contextmanager, nullcontext
import os
from pathlib import Path
import re
import socket
import socketserver
import tempfile
import threading

if __package__:
    from .container.forward import pump
else:  # setup copies these files into a self-contained scenario
    from container.forward import pump


def gateway_port(url):
    match = re.fullmatch(r'http://host\.docker\.internal:([0-9]{1,5})/?', url)
    if not match or not 1 <= int(match[1]) <= 65535:
        raise ValueError('expected HB gateway http://host.docker.internal:<port>')
    return int(match[1])


@contextmanager
def bridge_for(url, run_key, *, watch=nullcontext):
    """Expose only HB's local gateway, with optional cleanup after abrupt exit."""
    port = gateway_port(url)

    class Handler(socketserver.BaseRequestHandler):
        def handle(self):
            with socket.create_connection(('127.0.0.1', port), timeout=10) as upstream:
                upstream.settimeout(None)
                reader = threading.Thread(target=pump, args=(upstream, self.request), daemon=True)
                reader.start()
                pump(self.request, upstream)
                reader.join()

    class Relay(socketserver.ThreadingUnixStreamServer):
        daemon_threads = True

    with tempfile.TemporaryDirectory(dir='/tmp', prefix='hb-bridge-') as directory, watch(Path(directory)):
        root = Path(directory)
        fd = os.open(root / 'credential', os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        with os.fdopen(fd, 'w', encoding='utf-8') as stream:
            stream.write(run_key)
        with Relay(str(root / 'gateway.sock'), Handler) as relay:
            worker = threading.Thread(target=relay.serve_forever, daemon=True)
            worker.start()
            try:
                yield root
            finally:
                relay.shutdown()
                worker.join()
