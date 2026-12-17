"""A single wall-clock stop time for file-program qualification and execution."""
from contextlib import contextmanager
from datetime import datetime, timezone
import os
import re
import signal
import time

from .project_paths import ConfigError

# SIGALRM reaches the CLI thread only. The operation workers share its stop time.
_stop_at = None
_development_end = None


def remaining_seconds():
    end = earliest(_stop_at, _development_end)
    return None if end is None else max(0, end - time.monotonic())


def cleanup_seconds(grace):
    # A development cutoff still needs SIGTERM cleanup (e.g. Harbor teardown).
    # Only the outer, whole-project deadline can shorten this grace period.
    return grace if _stop_at is None else max(0, min(grace, _stop_at - time.monotonic()))


@contextmanager
def development(end):
    """Bound in-flight command workers too, without firing the project-wide alarm."""
    global _development_end
    previous = _development_end
    _development_end = earliest(previous, end)
    try:
        yield
    finally:
        _development_end = previous


class Expired(BaseException):
    """Unwind the active subprocess and sandbox cleanup handlers, not a trial failure."""


def duration(value):
    if not re.fullmatch(r'[1-9][0-9]{0,6}[smh]', value):
        raise ConfigError('Use --time-limit 30m, 2h or 90s.')
    return int(value[:-1]) * {'s': 1, 'm': 60, 'h': 3600}[value[-1]]


def start(value):
    return int(time.time()) + duration(value)


def check(value):
    if type(value) is not int or not 0 < value < 253402300799:
        raise ConfigError('Invalid project deadline; expected Unix seconds.')
    return datetime.fromtimestamp(value, timezone.utc).isoformat()


def intake_deadline():
    value = os.environ.get('HB_INTAKE_DEADLINE')
    if value is None:
        return None
    if not value.isascii() or not value.isdecimal() or len(value) > 12:
        raise ConfigError('Invalid intake deadline.')
    check(int(value))
    return int(value)


def earliest(*deadlines):
    return min((d for d in deadlines if d is not None), default=None)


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
