"""Unit tests for defaults.toml inheritance and stdlib TOML serialization."""
import datetime
import tomllib

import pytest

from harness_builder import task_toml
from harness_builder.project_paths import ConfigError


def test_defaults_for_and_load_errors(tmp_path):
    task_dir = tmp_path / 'tasks/t1'
    task_dir.mkdir(parents=True)
    assert task_toml.defaults_for(task_dir) is None

    defaults_path = tmp_path / 'tasks/defaults.toml'
    defaults_path.symlink_to(tmp_path / 'missing.toml')
    assert task_toml.defaults_for(task_dir) == defaults_path
    with pytest.raises(ConfigError, match='cannot read it'):
        task_toml.load_defaults(defaults_path)

    defaults_path.unlink()
    defaults_path.write_bytes(b'\xff\xfe')
    with pytest.raises(ConfigError, match='not UTF-8 text'):
        task_toml.load_defaults(defaults_path)

    defaults_path.write_text('a = 1\nb = = 2\n', encoding='utf-8')
    with pytest.raises(ConfigError) as exc:
        task_toml.load_defaults(defaults_path)
    assert str(defaults_path) in str(exc.value)
    assert 'TOML syntax error' in str(exc.value)
    assert 'line 2, column 5' in str(exc.value)


def test_load_defaults_drops_top_level_schema_version_only(tmp_path):
    defaults_path = tmp_path / 'defaults.toml'
    defaults_path.write_text(
        'schema_version = 1\n'
        '[task]\n'
        'schema_version = "keep"\n'
        '[environment]\n'
        'cpus = 8\n',
        encoding='utf-8',
    )
    loaded = task_toml.load_defaults(defaults_path)
    assert 'schema_version' not in loaded
    assert loaded['task'] == {'schema_version': 'keep'}
    assert loaded['environment'] == {'cpus': 8}


def test_merge_defaults_recursive_and_non_mutating():
    defaults = {
        'environment': {'cpus': 8, 'memory_mb': 4096, 'nested': {'a': 1, 'b': 2}},
        'tags': ['d1', 'd2'],
    }
    spec = {
        'schema_version': '1.3',
        'environment': {'cpus': 4, 'nested': {'b': 20, 'c': 30}},
        'tags': ['override'],
    }
    merged = task_toml.merge_defaults(defaults, spec)
    assert merged == {
        'schema_version': '1.3',
        'environment': {'cpus': 4, 'memory_mb': 4096, 'nested': {'a': 1, 'b': 20, 'c': 30}},
        'tags': ['override'],
    }
    merged['environment']['nested']['a'] = 999
    merged['tags'].append('x')
    assert defaults['environment']['nested']['a'] == 1
    assert defaults['tags'] == ['d1', 'd2']
    assert spec['tags'] == ['override']


def test_dump_toml_round_trip_types_and_structures():
    data = {
        'flag_true': True,
        'flag_false': False,
        'count_zero': 0,
        'count_one': 1,
        'count_neg': -42,
        'count_big': 2**60,
        'flt_zero': 0.0,
        'flt_neg': -0.5,
        'flt_big': 1800.0,
        'flt_sci': 1e-5,
        'text': 'a\\b"c\bd\te\nf\fg\rh\x00i\x1fj\x7fk-中文',
        'dt': datetime.datetime(2026, 12, 7, 6, 52, 40, tzinfo=datetime.timezone.utc),
        'd': datetime.date(2026, 12, 7),
        't': datetime.time(6, 52, 40),
        'empty_list': [],
        'scalar_list': ['x', 'y'],
        'mixed_list': [1, 'two', True, {'inline': 3}],
        'nested_list': [[1, 2], ['a', 'b']],
        '': 'empty-key',
        'a.b': 'dotted-key',
        'with space': 'spaced-key',
        'quote"key': 'quoted-key',
        'slash/key': 'slashed-key',
        'empty_table': {},
        'a': {
            'x': 10,
            'b': {
                'c': {'y': 'deep'},
                'empty': {},
            },
        },
        'steps': [
            {'name': 's1', 'meta': {'retries': 2}},
            {},
            {'name': 's2', 'sub': [{'k': 'v'}]},
        ],
        'outer': {
            'items': [
                {'id': 1, 'opts': {'fast': True}},
            ],
        },
    }
    rendered = task_toml.dump_toml(data)
    parsed = tomllib.loads(rendered)
    assert parsed == data
    assert type(parsed['flag_true']) is bool
    assert type(parsed['flag_false']) is bool
    assert type(parsed['count_zero']) is int
    assert type(parsed['count_one']) is int


@pytest.mark.parametrize('bad', [float('nan'), float('inf'), float('-inf')])
def test_dump_toml_rejects_non_finite_floats(bad):
    with pytest.raises(ValueError, match='non-finite'):
        task_toml.dump_toml({'x': bad})


def test_dump_toml_rejects_unsupported_types_and_offset_time():
    with pytest.raises(TypeError):
        task_toml.dump_toml({'x': None})
    with pytest.raises(ValueError, match='offset times'):
        task_toml.dump_toml({'t': datetime.time(1, 2, 3, tzinfo=datetime.timezone.utc)})


def test_effective_spec_with_and_without_defaults(tmp_path):
    task_dir = tmp_path / 'tasks/t1'
    task_dir.mkdir(parents=True)
    spec = {'schema_version': '1.3', 'artifacts': ['/work/answer']}

    merged_none, rendered_none = task_toml.effective_spec(task_dir, spec)
    assert merged_none is spec
    assert rendered_none is None

    (tmp_path / 'tasks/defaults.toml').write_text(
        'schema_version = 1\n[verifier]\nenvironment_mode = "separate"\n',
        encoding='utf-8',
    )
    merged, rendered = task_toml.effective_spec(task_dir, spec)
    assert rendered is not None
    assert merged == {
        'schema_version': '1.3',
        'artifacts': ['/work/answer'],
        'verifier': {'environment_mode': 'separate'},
    }
    assert tomllib.loads(rendered) == merged
