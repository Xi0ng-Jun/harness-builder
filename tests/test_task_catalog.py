"""Named catalogs are packaged metadata and must not silently redefine a split."""
from hashlib import sha256
import json
from pathlib import Path
import tomllib

import pytest
from harness_builder import project, task_catalog

CATALOG = Path(task_catalog.__file__).with_name('tasksets')


def test_package_splits_are_closed_and_family_disjoint():
    for path in CATALOG.glob('*.toml'):
        data = tomllib.loads(path.read_text())
        seen, families = set(), set()
        for members in data['sets'].values():
            assert len(members) == len(set(members)) and not seen.intersection(members)
            groups = {data['groups'][i] for i in members}
            assert not families.intersection(groups)
            families.update(groups)
            seen.update(members)
        assert set(data['groups']) == seen
    alw = tomllib.loads((CATALOG / 'alw.toml').read_text())
    facts = json.loads((CATALOG.parents[2] / 'scenarios/alw/facts.json').read_text())
    for side in ('practice', 'exam'):
        assert alw['sets'][side] == facts[side]
    assert len(alw['sets']['reserve']) == 14
    assert all(alw['groups'][k] == v for k, v in facts['groups'].items())


def test_project_can_load_named_alw_without_site_or_server(tmp_path):
    config = project.PROJECT_EXAMPLE.format(name='sample').replace('path = "tasks"', 'taskset = "alw"\npath = "tasks"').replace('["example-practice"]', '"practice"').replace('["example-exam"]', '"exam"')
    path = tmp_path / 'project.toml'
    path.write_text(config)
    loaded = project.load_project(path)
    assert list(map(len, loaded.split.values())) == [12, 14]
    assert loaded.check_reference == 'saved_artifact' and loaded.manifest_sha256
    assert loaded.task_options['artifacts'] == ['/alb-workspace/submission']
    wrong = loaded.split['exam'][0]
    path.write_text(config.replace('practice = "practice"', f'practice = ["{wrong}"]'))
    with pytest.raises(project.ConfigError, match='subset'):
        project.load_project(path)


def test_proposal_needs_exact_pin():
    name = 'analog-design-bench'
    base = dict(taskset=name, practice='practice', exam='exam')
    for pin in (None, '0' * 64):
        with pytest.raises(project.ConfigError, match='proposed split'):
            task_catalog.expand(dict(base, accepted_manifest_sha256=pin))
    pin = sha256((CATALOG / f'{name}.toml').read_bytes()).hexdigest()
    data, ref, digest = task_catalog.expand(dict(base, accepted_manifest_sha256=pin))
    assert (len(data['practice']), len(data['exam']), ref, digest) == (36, 14, 'oracle', pin)
