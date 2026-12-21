"""Build a static Linux CLI or a compatibility release with a private CPython prefix."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import tomllib

ROOT = Path(__file__).resolve().parents[1]
VERSION = tomllib.loads((ROOT / 'pyproject.toml').read_text())['project']['version']
LIBS = {'libc.so.6', 'libpthread.so.0', 'libdl.so.2', 'libm.so.6', 'librt.so.1', 'libutil.so.1'}


def audit(root):
    count = 0
    highest = (0,)
    for file in root.rglob('*'):
        if file.is_symlink() or not file.is_file():
            continue
        with file.open('rb') as f:
            if f.read(4) != b'\x7fELF':
                continue
        count += 1
        info = subprocess.check_output(['readelf', '-WhldV', file], text=True, env=dict(os.environ, LC_ALL='C'))
        needed = set(re.findall(r'Shared library: \[(.*?)\]', info))
        if 'X86-64' not in info or needed - LIBS:
            raise SystemExit(f'Unexpected platform or library: {file}: {needed - LIBS}')
        if file == root / 'hb-host' and (needed or 'INTERP' in info):
            raise SystemExit('hb-host must be static')
        for name in set(re.findall(r'Name: GLIBC_([^ ]+)', info)):
            if not re.fullmatch(r'[0-9]+(?:\.[0-9]+)+', name):
                raise SystemExit(f'Unexpected GLIBC requirement {name}: {file}')
            version = tuple(map(int, name.split('.')))
            if version > (2, 17):
                raise SystemExit(f'{file} needs GLIBC_{name}')
            highest = max(highest, version)
    print(f'Checked {count} ELF files; highest GLIBC requirement: {highest}')


def bundle_runtime(prefix, runtime):
    (runtime / 'bin').mkdir(parents=True)
    python = runtime / 'bin/python3.13'
    shutil.copy2(prefix / 'bin/python3.13', python)
    for alias in ('python3', 'python'):
        (python.parent / alias).symlink_to(python.name)
    lib = runtime / 'lib/python3.13'
    shutil.copytree(prefix / 'lib/python3.13', lib, ignore=shutil.ignore_patterns(
        'site-packages', '__pycache__', '*.pyc', 'ensurepip', 'idlelib', 'tkinter', '_tkinter*', 'turtledemo'))
    shutil.copytree(ROOT / 'src/harness_builder', lib / 'site-packages/harness_builder',
                    ignore=shutil.ignore_patterns('__pycache__', '*.pyc', 'tiny', 'install'))
    (lib / 'site-packages/harness_builder/_native_distribution').touch()
    shutil.copytree(ROOT / 'skills/hb-operator', runtime / 'share/harness-builder')


def build(prefix, dest):
    compat = prefix is not None
    name = f'hb-{VERSION}-linux-amd64' + ('' if compat else '-static')
    dest.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=dest) as tmp:
        root = Path(tmp) / name
        binary = root / 'hb-host'
        runtime = root / 'runtime'
        root.mkdir()
        tags = ['-tags=hb_compat'] if compat else []
        subprocess.run(['go', 'build', *tags, '-buildvcs=false', '-trimpath', '-ldflags',
                        f'-s -w -X main.version={VERSION}', '-o', binary, '.'], cwd=ROOT, check=True,
                       env=dict(os.environ, GOOS='linux', GOARCH='amd64', GOAMD64='v1', CGO_ENABLED='0',
                                GOTOOLCHAIN='local', GOPROXY='off', GOFLAGS=''))
        shutil.copyfile(Path(subprocess.check_output(['go', 'env', 'GOROOT'], text=True).strip()) / 'LICENSE',
                        root / 'GO-LICENSE')
        toml_source = subprocess.check_output(['go', 'list', '-m', '-f', '{{.Dir}}',
            'github.com/pelletier/go-toml/v2'], text=True, cwd=ROOT, env=dict(os.environ, GOPROXY='off')).strip()
        shutil.copyfile(Path(toml_source) / 'LICENSE', root / 'GO-TOML-LICENSE')
        if compat:
            bundle_runtime(prefix, runtime)
        else:
            # A project beside the binary may have its own runtime/ directory.
            runtime.mkdir()
        env = {'HOME': tmp, 'PATH': '/no-tools'}
        info = json.loads(subprocess.check_output([binary, '--json', 'system'], cwd=tmp, env=env))
        if info['runtime_present'] != compat or bool(info['runtime']) != compat:
            raise SystemExit('Release selected the wrong engine')
        if not compat:
            subprocess.run([binary, '--json', 'start'], cwd=tmp, check=True, env=env, stdout=subprocess.DEVNULL)
            runtime.rmdir()
        audit(root)
        if compat:
            subprocess.run([binary, 'prepare', '--help'], check=True, cwd=tmp, stdout=subprocess.DEVNULL,
                           env={'HOME': tmp, 'PATH': '/usr/bin:/bin'})
        archive = dest / (name + '.tar.gz')
        subprocess.run(['tar', '--sort=name', '--mtime=@0', '--owner=0', '--group=0', '--numeric-owner',
                        '-czf', archive, '-C', tmp, name], check=True)
        with archive.open('rb') as f:
            digest = hashlib.file_digest(f, 'sha256').hexdigest()
        archive.with_suffix('.gz.sha256').write_text(f'{digest}  {archive.name}\n')
        print(archive)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('prefix', type=Path, nargs='?', help='compatibility release: standalone CPython 3.13 prefix')
    parser.add_argument('--static', action='store_true', help='standalone Go release without a bundled runtime')
    parser.add_argument('--output', type=Path, default=ROOT / 'dist-release')
    args = parser.parse_args()
    if args.static == bool(args.prefix):
        parser.error('select either --static or a CPython prefix')
    build(args.prefix.resolve() if args.prefix else None, args.output.resolve())
