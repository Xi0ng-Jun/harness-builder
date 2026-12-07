"""Compare the old and native score commands on one archived ALW practice submission."""
import argparse
from decimal import Decimal
from hashlib import file_digest, sha256
import json
import os
from pathlib import Path
import shutil
import stat
import sys
import tomllib

from . import scenario
from .gateway import secret_envs
from .harbor.files.artifacts import declared
from .harbor.files.job import HOST_ENV, outputs
from .project_paths import ConfigError, disjoint, resolve


LAYOUT = 'alb-workspace/submission'
SCORES = {'legacy': 'verify/verifier/evaluation/metrics.json', 'native': 'score.json'}


def _digest(root):
    """Hash relative names, entry kinds and every file's bytes (including dotfiles)."""
    digest = sha256()
    files = 0
    for path in sorted(Path(root).rglob('*')):
        mode = path.lstat().st_mode
        name = os.fsencode(path.relative_to(root))
        digest.update(len(name).to_bytes(8, 'big') + name)
        if stat.S_ISDIR(mode):
            digest.update(b'D')
        elif stat.S_ISLNK(mode):
            digest.update(b'L' + os.fsencode(os.readlink(path)))
        else:
            with path.open('rb') as f:
                digest.update(b'F' + bytes([bool(mode & 0o111)]) + file_digest(f, 'sha256').digest())
            files += 1
    return digest.hexdigest(), files


def _result(side, scene, task, product, root):
    out, logs, private = (root / k for k in ('out', 'logs', 'private'))
    for p in (out, private):
        p.mkdir(mode=0o700)
    secrets = set(secret_envs(scene.models))
    env = {k: os.environ[k] for k in HOST_ENV if k in os.environ and k not in secrets}
    env.update(HB_SCENARIO=str(scene.root), HB_TASK=task, HB_PRODUCT=str(product), HB_OUT=str(out),
               HB_PRIVATE_SCORE=str(private), PYTHONDONTWRITEBYTECODE='1')
    result = scenario.call(scene.commands['score'], cwd=scene.root, env=env, logs=logs,
                           name='score', timeout=scene.limits['score_seconds'])
    record = {'exit_code': result.exit_code, 'timed_out': result.timed_out, 'score': None}
    if result.exit_code == 0 and not result.timed_out:
        try:
            p = out / SCORES[side]
            st = p.lstat()
            if stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_size <= 8 * 1024**2:
                value = json.loads(p.read_bytes(), parse_int=Decimal, parse_float=Decimal)['score']
                if isinstance(value, Decimal) and value.is_finite():
                    record['score'] = str(value)
        except (OSError, ValueError, TypeError, KeyError, ArithmeticError, ConfigError, RecursionError):
            pass  # Failure to obtain a score is never zero or a match.
    return record


def _expected(value):
    try:
        number = json.loads(value, parse_int=Decimal, parse_float=Decimal)
    except (ValueError, ArithmeticError, RecursionError):
        number = None
    if not isinstance(number, Decimal) or not number.is_finite():
        raise ValueError('--expected-score must be a finite JSON number')
    return number


def compare(legacy, native, task, submission, audit, *, expected_score=None, check_empty=False):
    expected = _expected(expected_score) if expected_score is not None else None
    legacy, native, submission, audit = [resolve(Path.cwd(), p)
                                         for p in (legacy, native, submission, audit)]
    disjoint(legacy, native, 'scenario roots')
    scenes = {k: scenario.load(p) for k, p in [('legacy', legacy), ('native', native)]}
    for side, scene in scenes.items():
        if task not in scene.practice:
            raise ValueError('select a task in both practice splits')
        if scene.config['score'] != {'file': SCORES[side], 'key': 'score'}:
            raise ValueError('unexpected ALW score contract for ' + side)
    sites = {k: json.loads((s.root / 'site.json').read_bytes()) for k, s in scenes.items()}
    old_repo = resolve(legacy, sites['legacy']['alw_repo'])
    new_tasks = resolve(native, sites['native']['tasks_dir'])
    for p in (legacy, native, submission, new_tasks, old_repo):
        disjoint(audit, p, 'audit directory and inputs')
    old_task = old_repo / 'tasks' / task
    new_task = new_tasks / task
    task_hash, _ = _digest(old_task)
    if _digest(new_task)[0] != task_hash:
        raise ValueError('task files differ between the two scenarios')
    with (new_task / 'task.toml').open('rb') as f:
        artifacts = declared(outputs(sites['native'], tomllib.load(f))[0])
    if set(artifacts) != {'/' + LAYOUT}:
        raise ValueError('native task does not score just the ALW submission directory')
    if not submission.is_dir():
        raise ValueError(f'archived submission {submission} is not a folder')
    audit.mkdir(mode=0o700)  # Never merge into any previous run, even an empty one.
    snapshot = audit / 'snapshot'
    digest, count = _digest(submission)
    if not count:
        raise ValueError('archived submission has no files')
    # The caller supplies an archived (quiescent) tree. Do not dereference links
    # if it changes between validation and copying; verify the staged content.
    shutil.copytree(submission, snapshot, symlinks=True)
    if _digest(snapshot) != (digest, count):
        raise ValueError('archived submission changed during snapshot')
    report = {'task': task, 'submission_sha256': digest, 'submission_files': count,
              'task_sha256': task_hash, 'verdict': 'incomplete', 'scorers': {}}
    for side, scene in scenes.items():
        root = audit / side
        product = root / 'product'
        placed = product / ('submission' if side == 'legacy' else 'artifacts/' + LAYOUT)
        placed.parent.mkdir(parents=True)
        shutil.copytree(snapshot, placed)
        if _digest(placed)[0] != digest:
            raise ValueError('scorer input differs from snapshot')
        report['scorers'][side] = _result(side, scene, task, product, root)
    def score(name):
        value = report['scorers'][name]['score']
        return None if value is None else Decimal(value)

    old, new = score('legacy'), score('native')
    checks = {'parity': None if old is None or new is None else old == new}
    if expected is not None:
        report['expected_score'] = str(expected)
        checks['history'] = None if old is None or new is None else old == new == expected
    if check_empty:
        root = audit / 'native_empty'
        product = root / 'product'
        product.mkdir(parents=True)  # No declared artifact: exercise the actual missing-output path.
        report['scorers']['native_empty'] = _result('native', scenes['native'], task, product, root)
        empty = score('native_empty')
        checks['above_empty'] = None if new is None or empty is None else new > empty
    if expected is not None or check_empty:
        report['checks'] = checks
    if None not in checks.values():
        report['verdict'] = 'match' if all(checks.values()) else 'mismatch'
    (audit / 'comparison.json').write_text(json.dumps(report, indent=2) + '\n')
    return report


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    for name in ('legacy', 'native', 'task', 'submission', 'audit'):
        p.add_argument('--' + name, required=True)
    p.add_argument('--expected-score', help='require both scores to equal this archived numeric score')
    p.add_argument('--check-empty', action='store_true',
                   help='also require native scoring of no submission to yield a strictly lower score')
    try:
        report = compare(**vars(p.parse_args(argv)))
    except (OSError, ValueError, KeyError, TypeError, ConfigError, scenario.ScenarioError) as exc:
        print(f'cannot compare: {exc}', file=sys.stderr)
        return 2
    print(json.dumps(report))
    return {'match': 0, 'mismatch': 1, 'incomplete': 2}[report['verdict']]


if __name__ == '__main__':
    sys.exit(main())
