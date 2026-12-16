"""A single wall-clock stop time for file-program qualification and execution."""
from contextlib import contextmanager
from datetime import datetime, timezone
import re
import signal
import time

from .project_paths import ConfigError

# SIGALRM reaches the CLI thread only. The operation workers share its stop time.
_stop_at = None


def remaining_seconds():
    end = _stop_at
    return None if end is None else max(0, end - time.monotonic())


class Expired(BaseException):
    """Unwind the active subprocess and sandbox cleanup handlers, not a trial failure."""


def start(value):
    if not re.fullmatch(r'[1-9][0-9]{0,6}[smh]', value):
        raise ConfigError('Use --time-limit 30m, 2h or 90s.')
    seconds = int(value[:-1]) * {'s': 1, 'm': 60, 'h': 3600}[value[-1]]
    return int(time.time()) + seconds


def check(value):
    if type(value) is not int or not 0 < value < 253402300799:
        raise ConfigError('Invalid project deadline; expected Unix seconds.')
    return datetime.fromtimestamp(value, timezone.utc).isoformat()


@contextmanager
def enforce(deadline):
    global _stop_at
    if deadline is None:
        yield
        return
    check(deadline)
    remaining = deadline - time.time()
    if remaining <= 0:
        raise Expired

    def stop(*_):
        raise Expired

    if signal.getitimer(signal.ITIMER_REAL)[0]:
        raise ConfigError('Cannot enforce the project deadline while another timer is active.')
    previous = signal.signal(signal.SIGALRM, stop)
    try:
        _stop_at = time.monotonic() + remaining
        signal.setitimer(signal.ITIMER_REAL, remaining)
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        _stop_at = None
        signal.signal(signal.SIGALRM, previous)
