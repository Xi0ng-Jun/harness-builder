"""Run the requested argv in the task's offline Harbor environment."""
import json
import os
from pathlib import Path
import shutil
import sys
from tempfile import TemporaryDirectory
from uuid import uuid4

if __package__:
    from .job import cleanup_job, configure_job, dump, invoke, task_config
    from .outcome import regular
else:
    from job import cleanup_job, configure_job, dump, invoke, task_config
    from outcome import regular


def main(argv):
    if not argv:
        raise ValueError('enter requires a command')
    site, task, spec = task_config()
    work = Path(os.environ['HB_WORK']).absolute()
    if work != work.resolve(strict=True) or not work.is_dir():
        raise ValueError('invalid exchange directory')
    with TemporaryDirectory(prefix='hb-enter-') as scratch:
        root = Path(scratch).resolve()
        if root.is_relative_to(work):
            raise ValueError('enter metadata must be outside the exchange directory')
        hb = root / 'hb'; hb.mkdir()
        dump(hb / 'argv.json', argv)
        name = 'hb-enter-' + uuid4().hex
        cfg = configure_job(site, task, root, name, {'import_path': 'enter_agent:CommandAgent'},
                            spec.get('environment', {}), [(work, '/hb-work', 'rw')], verify=False)
        with (root / 'harbor.log').open('xb') as log, cleanup_job(name):
            if invoke(site, cfg, stdout=log, stderr=log).returncode:
                raise RuntimeError('Harbor enter job failed')
        result = json.loads(regular(hb / 'command-result.json').read_bytes())
        trial, code = result['trial'], result['code']
        if Path(trial).name != trial or trial in ('', '.', '..') or type(code) is not int or not 0 <= code <= 255:
            raise ValueError('invalid enter command result')
        logs = root / 'harbor' / name / trial / 'agent'
        streams = [regular(logs / ('command.' + ext)) for ext in ('stdout', 'stderr')]
        for path, target in zip(streams, (sys.stdout.buffer, sys.stderr.buffer)):
            with path.open('rb') as stream:
                shutil.copyfileobj(stream, target)
        return code


if __name__ == '__main__':
    try:
        sys.exit(main(sys.argv[1:]))
    except (OSError, RuntimeError, ValueError, KeyError) as exc:
        print(f'enter: {exc}', file=sys.stderr)
        sys.exit(125)
