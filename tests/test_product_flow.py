"""Offline product path, substituting the external container and developer product."""
from contextlib import nullcontext
import json
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder import cli, go, scenario, simple
from harness_builder.harness_repo import tree_hash
from harness_builder.ledger import Ledger
from test_simple import signoff, install_harbor_stub


def _install_products(signoff, monkeypatch):
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    monkeypatch.setattr(cli, '_gateway', lambda _: nullcontext())
    monkeypatch.setattr(go.check, 'sandbox_probe', lambda *_: (True, {}))
    def run_bot(runtime, harness, work):
        work.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(signoff / 'cases/a/input/value', work / 'value')
        subprocess.run([runtime / 'bin/signoff-bot', harness], input='Check a', text=True,
                       cwd=work, timeout=5, check=True)
    def call(self, name, args, logs, timeout, env):
        assert env.get('HB_TASK', 'a') == 'a'
        if name == 'run':
            run_bot(self.root.parent / 'runtimes/solver', Path(env['HB_HARNESS']), Path(env['HB_OUT']))
        elif name == 'score':
            score = simple.grade(self.root / 'tasks/a/tests', Path(env['HB_PRODUCT']))
            (Path(env['HB_OUT']) / 'score.json').write_text(json.dumps({'score': score}))
        return scenario.CommandResult((name,), 0, False, '2026-12-15', .01, logs / 'out.log', logs / 'err.log')
    monkeypatch.setattr(scenario.Scenario, '_call', call)
    def develop(self):
        lay = self.prepare()
        assert not (lay.tasks / 'b').exists()
        assert not (lay.tasks / 'a/tests').exists()
        folder = lay.workspace / 'harness'
        (folder / 'config.json').write_text('{"revision":1}')
        meta = self.state.repo.save(folder)
        self.state.ledger.append('delivery_designated', version=meta['version'], hash=meta['hash'])
        return {'session': 's1', 'agent_result': {'timed_out': False}, 'usage': {'requests': 1}}
    monkeypatch.setattr(go.DevSession, 'run', develop)
    monkeypatch.setattr(go.DevSession, 'exhausted', lambda self: None)
    return run_bot


@pytest.mark.parametrize('detach', [False, True])
def test_four_commands_and_exported_program(signoff, tmp_path, monkeypatch, capsys, detach):
    install_harbor_stub(signoff, tmp_path)
    monkeypatch.chdir(signoff)
    def sources():
        return [tree_hash(signoff / d) for d in ('runtime', 'grading', 'private', 'cases')] + [
            (signoff / 'config.json').read_bytes(), (signoff / 'project.toml').read_bytes()]
    original = sources()
    assert cli.main(['init']) == 0
    assert cli.main(['plan']) == 0
    assert 'Plan:' in capsys.readouterr().out
    monkeypatch.setattr(cli.sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr('builtins.input', lambda _: 'yes')
    run_bot = _install_products(signoff, monkeypatch)
    children = []
    if detach:
        # The detached interpreter needs the same product fixtures as its parent.
        popen = subprocess.Popen
        def spawn(argv, *args, **kwargs):
            if argv[:3] == [sys.executable, '-m', 'harness_builder']:
                script = ('import sys, pytest; from pathlib import Path; '
                          f'sys.path.insert(0, {str(Path(__file__).parent)!r}); '
                          'from test_product_flow import _install_products, cli; '
                          '_install_products(Path.cwd(), pytest.MonkeyPatch()); sys.exit(cli.main())')
                proc = popen([sys.executable, '-B', '-c', script, *argv[3:]], *args, **kwargs)
                children.append(proc)
                return proc
            return popen(argv, *args, **kwargs)
        monkeypatch.setattr(subprocess, 'Popen', spawn)
    assert cli.main(['go', '--detach'] if detach else ['go']) == 0
    if detach:
        child, = children
        capsys.readouterr()
        assert cli.main(['--json','results']) == 0
        assert json.loads(capsys.readouterr().out)['stage'] in ('running','delivered')
        assert child.wait(timeout=30) == 0, (signoff / 'state/go.log').read_text()
    capsys.readouterr()
    assert cli.main(['--json', 'results']) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload['stage'] == 'delivered' and payload['exams'] == []
    assert not Ledger(signoff / 'state/ledger').entries('exam_started')
    exported = Path(payload['output']) / 'harness'
    assert json.loads((exported / 'config.json').read_text())['revision'] == 1
    for folder in (exported, signoff):
        run_bot(signoff / 'runtime', folder, tmp_path / 'consume')
        assert simple.grade(signoff / 'state/frozen/scenario/tasks/a/tests', tmp_path / 'consume') == 1
    assert original == sources()
    (signoff / 'runtime').rename(signoff / 'moved-runtime')
    assert cli.main(['results']) == 0
