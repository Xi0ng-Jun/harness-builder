"""Exercise the four bundled tickets with a local runtime and no model credentials."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
from tempfile import mkdtemp
import time


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--no-program', action='store_true',
                        help='use Claude Code directly on paired cases, without the example Python program')
    parser.add_argument('--runtime-dir', type=Path, default=Path.home() / '.local/share/harness-builder/runtimes',
                        help='existing parent of claude-code/ (read only)')
    args = parser.parse_args()
    env = {k: os.environ[k] for k in ('PATH', 'HOME', 'USER', 'LANG', 'LC_ALL', 'DOCKER_HOST', 'DOCKER_CONFIG')
           if k in os.environ}
    env['PYTHONPATH'] = str(Path(__file__).resolve().parents[1] / 'src')
    lab = Path(mkdtemp(prefix='hb-accept.', dir=Path.home()))
    print(f'Isolated acceptance directory: {lab}', flush=True)
    project = lab / 'support'
    cli = [sys.executable, '-B', '-P', '-m', 'harness_builder']

    def run(*command, cwd=lab, data=None):
        result = subprocess.run(command, env=env, cwd=cwd, text=True, stdout=subprocess.PIPE,
                                input=json.dumps(data) if data is not None else '')
        if result.returncode:
            print(result.stdout, file=sys.stderr)
            raise SystemExit(result.returncode)
        return result.stdout

    run('docker', 'info')
    run('docker', 'compose', 'version')
    run('harbor', '--version')
    prepared = json.loads(run(*cli, '--json', 'prepare', '--local', '--product', 'claude-code',
                              '--runtime-dir', args.runtime_dir.expanduser().resolve(), '--apply'))
    run('docker', 'image', 'inspect', prepared['developer_image'])
    env['HB_SITE'] = str(lab / 'site.toml')
    run(*cli, 'new', 'support', '--example', 'tickets')
    flags = []
    if args.no_program:
        # This is the freshly created fixture, not the source checkout or a user project.
        (project / 'route.py').rename(lab / 'unused-route.py')
        flags = ['--agent', 'claude-code']
    start = time.monotonic()
    draft = json.loads(run(*cli, '--json', 'connect', *flags, cwd=project))['draft']
    draft['agent']['model'] = draft['developer']['model'] = 'validation-only'
    draft['evaluation']['scores'] = [1, 0, 0]  # Fixed by the bundled tickets, not an inferred default.
    run(*cli, '--json', 'connect', '--check', cwd=project, data=draft)
    run(*cli, '--json', 'connect', '--apply', '--time-limit', '30m', cwd=project, data=draft)
    try:
        sample = json.loads(run(*cli, '--json', 'plan', '--test-one', 'D01', cwd=project))
        if sample['ready'] or sample['launch_ready'] or not sample['sample']['passed']:
            raise SystemExit('Unexpected one-case validation result.')
        print(f'First public grading check: {time.monotonic() - start:.1f}s', flush=True)
        print(run(*cli, 'plan', '--test', cwd=project))
    finally:
        print(f'Connect + validation: {time.monotonic() - start:.1f}s', flush=True)
    preview = json.loads(run(*cli, '--json', 'plan', cwd=project))
    if args.no_program and preview['program'].get('product') != 'claude-code':
        raise SystemExit('Expected direct product integration.')
    if (not preview['ready'] or preview['launch_ready'] or (project / 'state').exists() or (project / '.hb').exists() or
            preview['validation'].get('resumed') != ['D01'] or
            set(preview['validation']['covered']) != {'D01', 'D02', 'H01', 'H02'}):
        raise SystemExit('Unexpected coverage or experiment state; inspect the retained directory.')
    print('PASS: 4/4 tickets validated. No model or formal experiment started.')


if __name__ == '__main__':
    try:
        main()
    except OSError as exc:
        sys.exit(str(exc))
