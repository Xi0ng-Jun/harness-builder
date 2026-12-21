"""Replay each existing qualification read through both engines."""
from pathlib import Path
import sys

import pytest

root = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(root / 'src'), str(root)]
from harness_builder import qualification

binary = Path(sys.argv[1]).resolve(strict=True)
original = qualification.read
calls = 0


def compare(*args, **kwargs):
    global calls
    with pytest.MonkeyPatch.context() as patch:
        patch.setattr(qualification, 'EVIDENCE_BINARY', None)
        reference = original(*args, **kwargs)
    actual = original(*args, **kwargs)
    assert actual == reference, (actual, reference)
    calls += 1
    return actual


qualification.EVIDENCE_BINARY = binary
qualification.read = compare
status = pytest.main(sys.argv[2:] or ['-q', 'tests/test_evaluation.py'])
print(f'{calls} qualification comparisons')
sys.exit(status or int(not calls))
