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
from tools.hb34 import tasks, results34, pack


def test_release(tmp_path):
    (tmp_path/'.venv/bin').mkdir(parents=True)
    (tmp_path/'.venv/bin/python').symlink_to(sys.executable)
    folder = tmp_path/'projects/hwe-source-auto'
    folder.mkdir(parents=True)
    for name in ('site.toml','project.toml','started.utc'):
        (folder/name).touch()
    sp.run(['bash'],cwd=tmp_path,input=pack.package().encode(),check=True,
           env=dict(os.environ,HB34_ROOT=str(tmp_path),HB34_MODEL='test-model'))
    out = tmp_path/'hb34'
    assert (out/'status').read_text().strip()=='INCOMPLETE'
    assert 'second clock' in (out/'controller.error').read_text()
    for file in ('cli.py','experience.py','study.py','researcher.py','ops.py'):
        assert (out/'engine/harness_builder'/file).read_bytes()==(pack.TOP/'src/harness_builder'/file).read_bytes()


@pytest.mark.parametrize('deliver',[False,True])
def test_actual_pair(tmp_path,monkeypatch,capsys,deliver,make_harness,designate):
    from hashlib import sha256
    from contextlib import nullcontext
    site = tomllib.loads(SITE)
    site['developer']['image'] = 'sha256:'+'a'*64
    runtime = tmp_path/'dummy'
    make_runtime(runtime,'dsh')
    site['products']['dsh']['path'] = str(runtime)
    monkeypatch.setenv('HB_UPSTREAM_KEY','dummy')
    monkeypatch.setenv('HB34_MODEL','test-model')
    root = tmp_path/'rtl'
    root.mkdir()
    def make(t,repo,name,num,image,prompts):
        for d in ('solution','tests','environment'):
            (t/d).mkdir(parents=True)
        (t/'task.toml').write_text(tasks.dump_toml(dict(artifacts=['/work/output'],environment={'docker_image':image})))
        (t/'solution/solve.sh').touch()
        (t/'tests/test.sh').touch()
        (t/'instruction.md').write_text(str(num))
    monkeypatch.setattr(tasks,'prepare_task',make)
    tasks.prepare(None,root,'rtl',site,image=site['developer']['image'])
    config = tomllib.loads((root/'project.toml').read_text())
    assert config['developer']['model'] == config['solver']['model'] == 'test-model'
    monkeypatch.chdir(root)
    monkeypatch.setenv('HB_SITE',str(root/'site.toml'))
    def qualified(cfg,dest,row,*args):
        path = dest/row['id']
        path.mkdir()
        record=dict(reference=1,nop=0,replay=1,product='ok',passed=True)
        (path/'result.json').write_text(json.dumps(record))
        row.update(record)
    monkeypatch.setattr(tasks_check,'_run',qualified)
    monkeypatch.setattr(cli,'_gateway',lambda s:nullcontext())
    def invoke(*args):
        rc=cli.main(['--json',*args])
        res=capsys.readouterr()
        assert not rc, res
        return json.loads(res.out)
    assert invoke('plan','--test')['launch_ready']
    note=tmp_path/'experience'
    note.mkdir()
    (note/'GUIDE.md').write_text('Exam-free note')
    reg=invoke('study','plan','--experience',str(note))
    seen=[]
    def development(state,gateway,**kwargs):
        seen.append(len(list((state.root/'materials').rglob('GUIDE.md'))))
        state.revalidate()
        if deliver:
            folder=make_harness('correct',n=len(seen))
            (folder/'MANIFEST.md').write_text('mock')
            info=designate(state,folder)
            state.ledger.append('delivery_checked',outcome='passed',version=info['version'],hash=info['hash'],
                manifest_sha256=sha256(b'mock').hexdigest(),designation=state.ledger.last('delivery_designated')['seq'])
            return 0,dict(reached=True)
        return 1,dict(reason='mock')
    monkeypatch.setattr(go,'run',development)
    invoke('study','run','--experience',str(note),'--accept-plan',reg['plan_id'])
    assert seen == [0,1]
    seal=invoke('study','seal')
    if deliver:
        assert seal['runs']==36
        monkeypatch.setattr(exam.Runner,'run',lambda self,task,version,model:dict(run=task+version,version=version))
        monkeypatch.setattr(exam,'_outcome',lambda state,runner,rec:('scored',int(rec['version']=='v2')))
        invoke('study','exam','--accept-plan',seal['plan_id'])
        results34.write(tmp_path)
        assert 'VerilogEval,12,0/12,0/12,12/12,+100.0,12/0/0,yes' in (tmp_path/'summary.csv').read_text()
    else:
        assert not seal['runs']
    assert invoke('study','results')['transfer']['complete_pairs']==int(deliver)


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
