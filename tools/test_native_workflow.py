"""Run reference scenarios with Go scheduling against Python-written histories."""
from pathlib import Path
import sys

import pytest

root = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(root / 'src'), str(root)]
from harness_builder import go

go.WORKFLOW_BINARY = Path(sys.argv[1]).resolve(strict=True)
sys.exit(pytest.main(sys.argv[2:] or ['-q', 'tests/test_go.py']))
