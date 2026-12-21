"""Explicit, non-isolating execution for trusted file programs on shared Linux hosts."""
import os
from pathlib import Path
import platform
import sys

from .project_paths import ConfigError

ADAPTER = Path(__file__).parent / 'products/portable'
NATIVE_BINARY = (Path(sys.executable).absolute().parents[2] / 'hb-host'
                 if Path(__file__).with_name('_native_distribution').is_file() else None)
WARNING = ('TRUSTED NATIVE: programs and graders run as your user with host filesystem and network '
           'access. No isolation or blind exams. Use only reviewed projects and non-sensitive data.')


def capabilities():
    return dict(system=platform.system(), arch=platform.machine(), kernel=platform.release(),
                libc=os.confstr('CS_GNU_LIBC_VERSION'), python=platform.python_version(),
                executable=os.path.abspath(sys.executable), isolation=False, network='host')


def require_consent():
    if os.getenv('HB_TRUSTED_NATIVE') != '1':
        raise ConfigError(f'{WARNING} Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.')


def environment():
    # No shell profile, ambient API credentials, PYTHONPATH or loader overrides.
    return {'PATH': str(Path(sys.executable).parent) + os.pathsep + os.defpath,
            'PYTHONNOUSERSITE': '1', 'PYTHONDONTWRITEBYTECODE': '1', 'PYTHONUTF8': '1'}
