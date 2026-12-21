"""Exercise the actual host, worker processes and verifier, without a container daemon."""
import json
from pathlib import Path
import shutil
import sys
import io

import pytest

from harness_builder import simple
from stub_model import StubModel
from test_operator_flow import operator


@pytest.fixture
def portable(tmp_path, monkeypatch, operator):
    root = tmp_path / 'native project'
    shutil.copytree(Path(simple.__file__).parent / 'examples/tickets', root)
    monkeypatch.chdir(root)
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.setenv('HOME', str(tmp_path))
    monkeypatch.setenv('PATH', '/usr/bin:/bin')
    model = StubModel().start()
    try:
        monkeypatch.setenv('ANTHROPIC_BASE_URL', model.url)
        monkeypatch.setenv('ANTHROPIC_AUTH_TOKEN', model.key)
        args = ('prepare', '--local', '--model', 'demo')
        assert operator(*args, code=1)['next_action'] == 'confirm_site'
        assert not Path('site.toml').exists()
        assert operator(*args, '--apply')['created']
        monkeypatch.setenv('HB_TRUSTED_NATIVE', '1')
        draft = operator('connect')['draft']
        draft['evaluation']['scores'] = [1, 0, 0]
        monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
        assert operator('connect', '--apply')['created']
        yield model
    finally:
        model.stop()


def test_portable_end_to_end(portable, operator):
    original = Path('prompt.txt').read_bytes()
    plan = operator('optimize', '--test')
    assert plan['scope']['sandbox'] == 'trusted-native'
    assert plan['isolation'] is False
    assert plan['validation']['covered'] == ['D01', 'D02', 'H01', 'H02']
    assert not portable.received
    portable.reply_text = json.dumps({'files': {'prompt.txt': 'New prompt'}, 'reason': 'test', 'queue': 'PAY'})
    operator('optimize', '--foreground', '--accept-plan', plan['plan_id'])
    result = operator('results')
    assert result['stage'] == 'delivered' and not result['exams']
    assert (Path(result['output']) / 'harness/prompt.txt').read_text() == 'New prompt'
    assert Path('prompt.txt').read_bytes() == original
    assert len(portable.received) >= 5


def test_portable_rejects_exam(portable, operator):
    assert 'exam' in str(operator('plan', '--exam', code=1)['issues']).lower()
    assert not portable.received


def test_no_consent_leaves_no_exposure_or_state(portable, operator, monkeypatch):
    monkeypatch.delenv('HB_TRUSTED_NATIVE')
    proposal = operator('try', 'D01', code=1)
    for args in [('try', 'D01', '--accept-plan', proposal['plan_id']), ('optimize', '--test')]:
        assert 'HB_TRUSTED_NATIVE' in str(operator(*args, code=1))
    assert not Path('.hb').exists() and not Path('task-check').exists() and not portable.received


def test_old_image_scenario_cannot_execute(stub_dir, edit_config):
    from harness_builder import native_plan, scenario
    edit_config(lambda cfg: cfg['developer'].update(image='legacy'))
    with pytest.raises(scenario.ScenarioError, match='Legacy execution'):
        native_plan.resolve(scenario.load(stub_dir), target='deliver', test=True)


def test_native_only(tmp_path, monkeypatch, operator):
    monkeypatch.chdir(tmp_path)
    monkeypatch.delenv('HB_SITE', raising=False)
    preview = operator('prepare', '--local', code=1)
    assert preview['backend'] == 'trusted-native'
    for args in [('prepare', '--install'), ('product', 'install', 'dsh', 'bin'),
                 ('go', '--sandbox', 'container'), ('plan', '--sandbox', 'container')]:
        assert operator(*args, code=2)['stage'] == 'arguments'
