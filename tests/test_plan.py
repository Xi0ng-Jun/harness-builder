"""Preview projects without opening the formal experiment."""
from harness_builder import cli


def test_project_starts_without_formal_state(configured):
    root, site = configured
    assert not (root / 'state').exists()
    assert not (root / 'scenario').exists()
    assert cli.main(['--site', str(site), 'setup']) == 0
    assert (root / 'scenario/scenario.json').is_file()
