import json
from pathlib import Path
import subprocess
import sys

import pytest

from harness_builder.harbor.files.container import entry


@pytest.mark.parametrize(('action', 'code', 'timeout'), [
    ('exit 0', 0, False), ('exit 7', 7, False), ('exec sleep 30', -15, True)])
def test_entry_keeps_partial_answer(tmp_path, action, code, timeout):
    (tmp_path / 'credential').write_text('unit-test-token')
    work = tmp_path / 'workspace'
    work.mkdir()
    (tmp_path / 'private').write_text('outside the working directory')
    (work / 'link').symlink_to(tmp_path / 'private')
    start = tmp_path / 'start'
    start.write_text('#!/bin/sh\nset -eu\n'
                     'test "$HB_MODEL" = test-model\n'
                     'test "$HB_SETTING_effort" = high\n'
                     'test "$HB_MODEL_KEY" = unit-test-token\n'
                     'test -d "$HB_LOGS"\n'
                     'cat > answer\n' + action + '\n')
    start.chmod(0o755)
    driver = '''
import json, sys
from pathlib import Path
from entry import run
root = Path(sys.argv[1])
sys.exit(run(json.loads(sys.argv[2]), root, root / 'logs', root, sys.stdin.buffer))
'''
    fixed = dict(agent_seconds=.5 if timeout else 5, workdir=str(work),
                 model='test-model', settings={'effort': 'high'})
    payload = b'task $(literal)\n\xff'
    result = subprocess.run([sys.executable, '-B', '-c', driver, str(tmp_path), json.dumps(fixed)],
                            cwd=Path(entry.__file__).parent, input=payload, capture_output=True, timeout=10)
    assert result.returncode == 0, result.stderr
    record = json.loads((tmp_path / 'logs/run.json').read_bytes())
    assert record['started'] and record['returncode'] == code
    assert record['timed_out'] is timeout
    assert (work / 'answer').read_bytes() == payload
    # What the solver left is kept for the reader of the run; links are not followed.
    assert record['workdir_copy'] == 'complete'
    assert [p.name for p in (tmp_path / 'logs/workdir').iterdir()] == ['answer']
    assert (tmp_path / 'logs/workdir/answer').read_bytes() == payload
