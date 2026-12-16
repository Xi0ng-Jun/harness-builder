"""Read timing metadata from the first-use lab. Never launch jobs or print logs."""
from datetime import datetime
import json
from pathlib import Path


ROOT = Path(__file__).resolve().parent


def seconds(record):
    try:
        start, end = (datetime.fromisoformat(record[k]) for k in ('started_at', 'finished_at'))
        return f'{(end - start).total_seconds():.1f}'
    except (ValueError, TypeError, KeyError):
        return '-'


def read(path):
    try:
        data = json.loads(path.read_bytes())
        return data if isinstance(data, dict) else {}
    except (ValueError, OSError):
        return {}


def report(root):
    try:
        start = int((root / '.deadline').read_text()) - 1800
    except (ValueError, OSError):
        start = None
    print('Seconds: t+ from shared start, wall~ config to job file (approx), trial and phases from Harbor.')
    print('arm       try case phase    t+  wall~  trial    env  setup   exec  grade  trial-state')
    for arm in ('manual', 'delegated'):
        attempts = (root / arm / 'task-check').glob('validation-*')
        ordered = sorted((p for p in attempts if p.is_dir()), key=lambda p: p.stat().st_mtime)
        if not ordered:
            print(arm, 'no validation directories')
        for i, attempt in enumerate(ordered, 1):
            count = 0
            for case in ('D01', 'D02', 'H01', 'H02'):
                for phase in ('nop', 'replay', 'wrong', 'version'):
                    base = attempt / case / phase
                    if not base.is_dir():
                        continue
                    count += 1
                    job = base / 'private' if phase in ('replay', 'wrong') else base
                    config = job / 'hb/harbor_job.json'
                    at = config.stat().st_mtime if config.is_file() else base.stat().st_mtime
                    offset = f'{at-start:.0f}' if start is not None else '-'
                    trial = next((job / 'harbor').glob('*/*/result.json'), None)
                    row = read(trial) if trial else {}
                    state = 'error' if row.get('exception_info') else (
                        'finished' if row.get('finished_at') else 'unfinished/unknown')
                    summary = trial.parent.parent / 'result.json' if trial else None
                    wall = (f'{summary.stat().st_mtime-at:.1f}' if summary and config.is_file()
                            and read(summary).get('finished_at') else '-')
                    steps = ('environment_setup', 'agent_setup', 'agent_execution', 'verifier')
                    times = [seconds(row), *(seconds(row.get(k)) for k in steps)]
                    print(f'{arm:9} {i:3} {case:4} {phase:7} {offset:4} {wall:6}',
                          ' '.join(f'{s:6}' for s in times), state)
            if not count:
                print(arm, i, 'no phase directories')


if __name__ == '__main__':
    report(ROOT)
