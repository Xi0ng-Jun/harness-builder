"""Run the original workflow tests against the real Go gateway process."""
from pathlib import Path
import sys

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'src'))
from harness_builder import gateway
from harness_builder.gateway_native import NativeGateway

NativeGateway.binary = Path(sys.argv[1]).resolve(strict=True)
gateway.Gateway = NativeGateway
sys.exit(pytest.main(sys.argv[2:] or ['-q', 'tests/test_gateway.py']))
