import json
from pathlib import Path
import sys


def grade(label, submission):
    expected = json.loads(label.read_text(encoding='utf-8'))
    try:
        actual = json.loads(submission.read_text(encoding='utf-8'))
    except (FileNotFoundError, ValueError):
        return 0
    if not isinstance(actual, dict) or actual.keys() != expected.keys():
        return 0
    return (7 * (actual['queue'] == expected['queue']) + 3 * (actual['priority'] == expected['priority'])) / 10


if __name__ == '__main__':
    print(json.dumps({'score': grade(*map(Path, sys.argv[1:]))}))
