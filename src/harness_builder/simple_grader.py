"""Standalone verifier copied into each private Harbor tests directory."""
import json
import math
import os
from pathlib import Path
import shutil
import subprocess
from tempfile import TemporaryDirectory


def _score(pairs):
    if len(pairs) != 1 or pairs[0][0] != 'score':
        raise ValueError('expected exactly one score')
    return dict(pairs)


def _unique(pairs):
    if len(dict(pairs)) != len(pairs):
        raise ValueError('ambiguous duplicate score or detail field')
    return dict(pairs)


def weights_from(path):
    rule = json.loads(path.read_text(encoding='utf-8'), object_pairs_hook=_unique)
    weights = rule.get('weights') if isinstance(rule, dict) else None
    if (not isinstance(weights, dict) or not weights or len(rule) != 2
            or rule.get('type') != 'weighted-strings-v1'
            or any(not k.strip() or type(w) is not int or w < 1 for k, w in weights.items())
            or sum(weights.values()) > 1_000_000_000):
        raise ValueError('Expected weighted-strings-v1 and positive integer weights totaling at most 1000000000')
    return weights


def _reject_constant(value):
    raise ValueError(value)


def _weighted(tests, submission):
    weights = weights_from(tests / 'grading/rule.json')
    label = json.loads((tests / 'case/label').read_text(encoding='utf-8'), object_pairs_hook=_unique)
    if not isinstance(label, dict) or label.keys() != weights.keys() or not all(
            isinstance(v, str) for v in label.values()):
        raise ValueError('Label must contain exactly the declared string fields')
    try:
        answer = json.loads(submission.read_text(encoding='utf-8'), object_pairs_hook=_unique,
                            parse_constant=_reject_constant)
    except (FileNotFoundError, ValueError):
        return 0
    if not isinstance(answer, dict) or answer.keys() != weights.keys():
        return 0
    return sum(w for k, w in weights.items() if answer[k] == label[k]) / sum(weights.values())


def grade(tests: Path, work: Path, *, python=None):
    settings = json.loads((tests / 'grading.json').read_bytes())
    artifact = settings['artifact']
    source = work / artifact
    with TemporaryDirectory() as tmp:
        root = Path(tmp)
        case, submitted = root / 'case', root / 'submission'
        shutil.copytree(tests / 'case', case)
        submitted.mkdir()
        if source.is_symlink() or (source.exists() and not source.is_file()):
            raise ValueError('expected a regular submission file')
        if source.is_file():
            shutil.copyfile(source, submitted / artifact)
        if settings['command'] == ['@weighted-strings-v1'] and not settings.get('field'):
            return _weighted(tests, submitted / artifact)
        for folder in (case, submitted):
            for path in [*folder.rglob('*'), folder]:
                path.chmod(0o555 if path.is_dir() else 0o444)
        env = {'PATH': os.defpath + ':/usr/local/bin', 'HB_CASE_DIR': str(case),
               'HB_SUBMISSION_DIR': str(submitted), 'PYTHONDONTWRITEBYTECODE': '1'}
        try:
            command = settings['command']
            if 'field' in settings or command == ['python3', 'score.py', '{label}', '{submission}']:
                paths = {'{label}': str(case / 'label'), '{submission}': str(submitted / artifact)}
                command = [paths.get(a, a) for a in command]
            if command[0].startswith('./') and '..' not in Path(command[0]).parts:
                env['PATH'] = os.defpath
            elif python:
                if command[0] != 'python3':
                    raise ValueError('expected a project-local executable or Python scorer')
                command = [python, '-B', *command[1:]]
                env.update(PATH=str(Path(python).parent) + ':' + os.defpath, PYTHONNOUSERSITE='1', PYTHONUTF8='1')
            proc = subprocess.run(command, cwd=tests / 'grading', env=env,
                                  stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, check=True)
        finally:
            for folder in (case, submitted):
                folder.chmod(0o755)
        field = settings.get('field')
        row = json.loads(proc.stdout, object_pairs_hook=_unique if field else _score)
    value = row if field == '$' else row.get(field or 'score') if isinstance(row, dict) else None
    if type(value) not in (int, float) or (type(value) is float and not math.isfinite(value)):
        raise ValueError('expected a finite numeric score')
    return value


if __name__ == '__main__':
    score = grade(Path(__file__).resolve().parent, Path('/work'))
    out = Path('/logs/verifier/reward.txt')
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(str(score))
