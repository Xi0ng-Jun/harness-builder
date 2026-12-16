"""Method selection is independent of the chosen developer product."""
import hashlib
import shutil
import string

import pytest

from harness_builder import project, scenario
from harness_builder.project_paths import ConfigError
from project_support import call


def test_default_preserves_original_brief(configured):
    root, site = configured
    from harness_builder import method
    default = method.load('default')
    assert default['tools'] == ['run', 'score', 'enter', 'deliver', 'status']
    brief = default['templates']['brief.md']
    values = {k: k for _, k, _, _ in string.Formatter().parse(brief) if k}
    # Rendered by v0.1.0 at cc6b005 with the same fixed values.
    assert hashlib.sha256(brief.format(**values).encode()).hexdigest() == (
        '75b384bef65b260dd336ca71cb507eb0c811b2d8d32fa47f1a0ad288edf4f6d3')
    for setting in ('', 'method = "default"'):
        path = root / 'project.toml'
        path.write_text(path.read_text().replace('[developer]', '[developer]\n' + setting))
        assert call(site, 'setup') == 0
        dev = scenario.load(root / 'scenario').developer
        assert dev['method'] == 'default'
        assert dev['method_id'] == default['method_id']


@pytest.mark.parametrize('name', ['../default', 'other', 'research-v99'])
def test_method_is_registered_not_a_path(configured, name):
    root, site = configured
    path = root / 'project.toml'
    path.write_text(path.read_text().replace('[developer]', f'[developer]\nmethod = "{name}"'))
    with pytest.raises(ConfigError, match='unknown developer method'):
        project.load_project(site_path=site)


def test_method_identity_depends_on_static_resources_only(tmp_path, monkeypatch):
    from harness_builder import method
    original = method.load('default')['method_id']
    folder = tmp_path / 'methods'
    shutil.copytree(method.ROOT, folder)
    monkeypatch.setattr(method, 'ROOT', folder)
    assert method.load('default')['method_id'] == original
    manifest = folder / 'default/method.toml'
    text = manifest.read_text()
    manifest.write_text(text.replace(', "status"', ''))
    assert method.load('default')['method_id'] != original
    manifest.write_text(text)
    template = folder / 'default/brief.md'
    template.write_text(template.read_text() + 'New instructions.\n')
    assert method.load('default')['method_id'] != original
    template.unlink()
    with pytest.raises(ConfigError, match='brief.md'):
        method.load('default')
