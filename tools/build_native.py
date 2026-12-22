"""Build a standalone static Linux amd64 Go release of hb-host."""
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


def audit(root):
    count = 0
    for file in root.rglob('*'):
        if file.is_symlink() or not file.is_file():
            continue
        with file.open('rb') as f:
            if f.read(4) != b'\x7fELF':
                continue
        count += 1
        if file != root / 'hb-host':
            raise SystemExit(f'Unexpected extra ELF in static release: {file}')
        info = subprocess.check_output(['readelf', '-WhldV', file], text=True, env=dict(os.environ, LC_ALL='C'))
        needed = set(re.findall(r'Shared library: \[(.*?)\]', info))
        if 'X86-64' not in info or needed or 'INTERP' in info:
            raise SystemExit(f'hb-host must be a static x86-64 ELF (needed={needed})')
        glibc = set(re.findall(r'Name: GLIBC_([^ ]+)', info))
        if glibc:
            raise SystemExit(f'hb-host must have no GLIBC symbol requirements (found {sorted(glibc)})')
    if count != 1:
        raise SystemExit(f'Expected exactly 1 ELF (hb-host), found {count}')
    print('Checked 1 static ELF (hb-host); no INTERP, no NEEDED, no GLIBC requirements')


def build(dest):
    name = f'hb-{VERSION}-linux-amd64-static'
    dest.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=dest) as tmp:
        root = Path(tmp) / name
        binary = root / 'hb-host'
        root.mkdir()
        subprocess.run(['go', 'build', '-buildvcs=false', '-trimpath', '-ldflags',
                        f'-s -w -X main.version={VERSION}', '-o', binary, '.'], cwd=ROOT, check=True,
                       env=dict(os.environ, GOOS='linux', GOARCH='amd64', GOAMD64='v1', CGO_ENABLED='0',
                                GOTOOLCHAIN='local', GOPROXY='off', GOFLAGS=''))
        shutil.copyfile(Path(subprocess.check_output(['go', 'env', 'GOROOT'], text=True).strip()) / 'LICENSE',
                        root / 'GO-LICENSE')
        toml_source = subprocess.check_output(['go', 'list', '-m', '-f', '{{.Dir}}',
            'github.com/pelletier/go-toml/v2'], text=True, cwd=ROOT, env=dict(os.environ, GOPROXY='off')).strip()
        shutil.copyfile(Path(toml_source) / 'LICENSE', root / 'GO-TOML-LICENSE')
        env = {'HOME': tmp, 'PATH': '/no-tools'}
        info = json.loads(subprocess.check_output([binary, '--json', 'system'], cwd=tmp, env=env))
        if info['runtime_present'] or info['runtime']:
            raise SystemExit('Static release must not report a bundled runtime')
        subprocess.run([binary, '--json', 'start'], cwd=tmp, check=True, env=env, stdout=subprocess.DEVNULL)
        audit(root)
        archive = dest / (name + '.tar.gz')
        subprocess.run(['tar', '--sort=name', '--mtime=@0', '--owner=0', '--group=0', '--numeric-owner',
                        '-czf', archive, '-C', tmp, name], check=True)
        with archive.open('rb') as f:
            digest = hashlib.file_digest(f, 'sha256').hexdigest()
        archive.with_suffix('.gz.sha256').write_text(f'{digest}  {archive.name}\n')
        print(archive)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--static', action='store_true', default=True,
                        help='build the standalone static Go release (sole supported mode)')
    parser.add_argument('--output', type=Path, default=ROOT / 'dist-release')
    args = parser.parse_args()
    build(args.output.resolve())
