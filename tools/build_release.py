"""Build the offline kit from committed HEAD using local pip, setuptools and wheel.

Usage (from a checkout): python tools/build_release.py OUTPUT_DIRECTORY
"""
import argparse
import hashlib
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
DOCS = ('project-setup', 'task-preflight', 'task-bank', 'author-a-task', 'server-acceptance', 'research-v2')
SKILL = 'skills/hb-operator/SKILL.md'
CONNECT = 'website/tutorials/connect.md'
FIRST_USE = ('docs/assessments/first-use/README.md', 'docs/assessments/first-use/probe.py',
             'tools/verify_intake.py', 'tools/verify_program.py')


def git(*args):
    return subprocess.check_output(['git', *args], cwd=ROOT)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('output', type=Path)
    output = parser.parse_args().output.resolve()
    revision = git('rev-parse', 'HEAD').decode().strip()
    print(f'Packaging committed revision {revision}', flush=True)
    with tempfile.TemporaryDirectory(prefix='hb-release-') as temp:
        stage = Path(temp)
        # git archive extracts no build caches, working files or experiment state.
        files = ('README.md', 'core.md', 'pyproject.toml', 'src', 'tools/offline_demo.py', SKILL, CONNECT, *FIRST_USE,
                 *(f'docs/{name}.md' for name in DOCS))
        with zipfile.ZipFile(io.BytesIO(git('archive', '--format=zip', revision, *files))) as source:
            for item in source.infolist():
                target = Path(source.extract(item, stage))
                if not item.is_dir():
                    target.chmod((item.external_attr >> 16) & 0o777 or 0o644)
        dist = stage / 'dist'
        subprocess.run([sys.executable, '-m', 'pip', 'wheel', '--no-index', '--no-deps',
                        '--no-build-isolation', '-w', str(dist), '.'], cwd=stage, check=True,
                       env={**os.environ, 'PIP_DISABLE_PIP_VERSION_CHECK': '1',
                            'SOURCE_DATE_EPOCH': git('show', '-s', '--format=%ct', revision).decode().strip()})
        wheel, = dist.glob('*.whl')
        content = {wheel.name: wheel.read_bytes(), 'REVISION.txt': (revision+'\n').encode()}
        for file in ('README.md', 'core.md', 'tools/offline_demo.py', SKILL, CONNECT, *FIRST_USE, 'src/harness_builder/examples/tiny/README.md',
                     *(f'docs/{n}.md' for n in DOCS)):
            content[file] = (stage/file).read_bytes()
        for pattern in ('tasksets/*.toml', 'methods/research-v2/*.md'):
            for file in sorted((stage / 'src/harness_builder').glob(pattern)):
                content[file.relative_to(stage).as_posix()] = file.read_bytes()
        content['SHA256SUMS'] = ''.join(f'{hashlib.sha256(v).hexdigest()}  {k}\n'
                                        for k, v in sorted(content.items())).encode()
        output.mkdir(parents=True, exist_ok=True)
        archive = output / f'harness-builder-{revision[:7]}-offline.zip'
        with zipfile.ZipFile(archive, 'x') as bundle:
            for name, data in sorted(content.items()):
                bundle.writestr(zipfile.ZipInfo(name), data, compress_type=zipfile.ZIP_DEFLATED)
    print(f'{hashlib.sha256(archive.read_bytes()).hexdigest()}  {archive}')


if __name__ == '__main__':
    main()
