"""Named catalogs are packaged metadata and must not silently redefine a split."""
from hashlib import sha256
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
    assert len(alw['sets']['practice']) == 12
    assert len(alw['sets']['exam']) == 14
    assert len(alw['sets']['reserve']) == 14
    assert alw['status'] == 'established'
    assert alw['reference'] == 'saved_artifact'


def test_project_can_load_named_alw_without_site_or_server(tmp_path):
    config = project.PROJECT_EXAMPLE.format(name='sample', practice='"practice"', exam='"exam"').replace(
        'path = "tasks"', 'taskset = "alw"\npath = "tasks"')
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


def test_proposal_is_usable_without_a_pin():
    data, ref, digest, status = task_catalog.expand(
        dict(taskset='analog-design-bench', practice='practice', exam='exam'))
    pin = sha256((CATALOG / 'analog-design-bench.toml').read_bytes()).hexdigest()
    assert (len(data['practice']), len(data['exam']), ref, digest, status) == (36, 14, 'oracle', pin, 'proposed')
    assert 'accepted_manifest_sha256' not in data


def test_cvdp_oss_splits_are_disjoint_across_stages():
    s1, ref1, _, st1 = task_catalog.expand(
        dict(taskset='cvdp-agentic-oss', practice='practice', exam='exam'))
    s2, ref2, _, st2 = task_catalog.expand(
        dict(taskset='cvdp-heavy-oss', practice='practice', exam='exam'))
    assert (len(s1['practice']), len(s1['exam']), ref1, st1) == (24, 68, 'saved_artifact', 'proposed')
    assert (len(s2['practice']), len(s2['exam']), ref2, st2) == (20, 55, 'saved_artifact', 'proposed')
    assert set(s1['groups'].values()).isdisjoint(set(s2['groups'].values()))
