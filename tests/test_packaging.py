"""The staged scenario files and product adapters are package data, not packages.

`setup` copies them out of the installed package, so every file under those folders
has to be matched by a package-data pattern, or an installed copy would lack it.
"""
from pathlib import Path
import tomllib

ROOT = Path(__file__).resolve().parent.parent
PACKAGE = ROOT / 'src/harness_builder'


def test_both_methods_are_self_contained():
    from harness_builder import method
    assert set(method.TEMPLATES) == {'default', 'research-v1', 'research-v2'}
    assert 'engineering.md' in method.load('research-v2')['templates']
    base = method.load('default')
    research = method.load('research-v1')
    assert set(base['tools']) < set(research['tools'])
    assert set(research['templates']) == {'brief.md', 'progress.md'}
    assert research['method_id'] != base['method_id']


def test_every_staged_file_is_listed_as_package_data():
    with (ROOT / 'pyproject.toml').open('rb') as stream:
        patterns = tomllib.load(stream)['tool']['setuptools']['package-data']['harness_builder']
    listed = {path for pattern in patterns for path in PACKAGE.glob(pattern)}
    staged = {path for folder in ('harbor', 'products', 'methods') for path in (PACKAGE / folder).rglob('*')
              if path.is_file() and '__pycache__' not in path.parts}
    assert staged and not sorted(str(p.relative_to(PACKAGE)) for p in staged - listed)
