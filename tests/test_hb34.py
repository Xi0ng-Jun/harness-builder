import json
import os
from pathlib import Path
import subprocess as sp
import sys
import tomllib
import pytest

from harness_builder import cli, tasks_check, go, exam
from harness_builder.ledger import Ledger
from project_support import SITE, make_runtime
from tools.hb34 import tasks, results34


def test_results(tmp_path):
    (tmp_path/'source.json').write_text(json.dumps(dict(source='ibex')))
    for name in ('ibex','rtl','analog'):
        ledger = Ledger(tmp_path/name/'state/ledger')
        ids = tasks.SPLITS[name][1]
        ledger.append('exam_started',tasks=ids)
        for tid in ids:
            for key in (['baseline','delivered'] if name=='ibex' else ['baseline','r001','r002']):
                ledger.append('exam_run', task=tid,object=key,score=int(key=='r002'),outcome='scored')
        ledger.append('exam_finished',changed_since_start=[])
    assert results34.write(tmp_path)
    assert '12/0/0' in (tmp_path/'RESULTS.md').read_text()
    ledger.append('exam_started',tasks=ids)
    assert not results34.write(tmp_path)
    assert 'CircuitRubric,12,NA,NA,NA' in (tmp_path/'summary.csv').read_text()


@pytest.mark.skipif(not os.getenv('HB34_VE'),reason='set HB34_VE and HB34_CR for offline upstream test fixtures')
def test_benchmark_grading(tmp_path, monkeypatch):
    from tools.hb34.grade import grade
    cr = Path(os.environ['HB34_CR'])
    monkeypatch.syspath_prepend(str(cr))
    from circuitrubric import load_task
    prompts = {d.name:t.prompt for d in (cr/'fixtures').iterdir() if d.is_dir()
               for t in load_task(d) if t.prompt_id=='verbose'}
    for name in ('analog','rtl','logic'):
        out = tmp_path/name
        out.mkdir()
        repo = cr if name=='analog' else Path(os.environ['HB34_VE'])
        for n in sum(tasks.SPLITS[name],[]):
            folder=out/str(n)
            tasks.prepare_task(folder,repo,name,n,'sha256:'+'b'*64,prompts)
            work=folder/'work'
            work.mkdir()
            tests=folder/'tests'
            assert not grade(work,tests)
            shell=(folder/'solution/solve.sh').read_text().replace('/work',str(work))
            sp.run(['sh','-c',shell],check=True)
            assert grade(work,tests), (name,n)
            next(work.iterdir()).write_text('invalid submission')
            assert not grade(work,tests)
