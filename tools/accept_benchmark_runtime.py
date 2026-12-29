"""Run explicit, serial acceptance checks; never prepare images or accounts."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def run_tests(out, env, package, names):
    roots = sorted({n.split('/')[0] for n in names})
    pattern = '^(' + '|'.join(roots) + ')$'
    cmd = ['go', 'test', '-json', '-count=1', '-p=1', '-parallel=1',
           '-timeout=30m', '-run', pattern, package]
    passed, skipped = set(), set()
    log = out / (roots[0] + '.jsonl')
    with log.open('x') as stream, subprocess.Popen(cmd, env=env, stdout=subprocess.PIPE,
                                                   stderr=subprocess.STDOUT, text=True) as proc:
        for line in proc.stdout:
            stream.write(line)
            try:
                row = json.loads(line)
            except ValueError:
                continue
            if row.get('Action') == 'pass':
                passed.add(row.get('Test', ''))
            elif row.get('Action') == 'skip':
                skipped.add(row.get('Test', package))
    missing = sorted(set(names) - passed)
    if proc.returncode or skipped or missing:
        raise RuntimeError(f'{log.name}: exit={proc.returncode}, skipped={sorted(skipped)}, missing={missing}')
    return sorted(passed - {''})


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--suite', choices=('all', 'native', 'docker', 'exam'), default='all')
    parser.add_argument('--out', type=Path, required=True, help='new private directory for evidence')
    parser.add_argument('--preflight', action='store_true', help='check prerequisites only, never report PASS')
    args = parser.parse_args()
    native = args.suite in ('all', 'native')
    docker = args.suite in ('all', 'docker')
    exam = args.suite in ('all', 'exam')
    out = args.out.resolve()
    out.mkdir(mode=0o700, parents=True, exist_ok=False)
    report = {'suite': args.suite, 'status': 'UNVERIFIED', 'passed': [], 'errors': []}
    env = {k: os.environ[k] for k in ('PATH', 'HOME', 'USER', 'LANG', 'GOPATH', 'GOMODCACHE',
           'GOCACHE', 'XDG_RUNTIME_DIR', 'HB_TEST_GRADER', 'HB_TEST_DOCKER_IMAGE',
           'HB_EXAM_TEST_RUNAS', 'HARBOR_PYTHON') if k in os.environ}
    env.update(CGO_ENABLED='0', GOAMD64='v1', GOFLAGS='-p=1', GOMAXPROCS='2',
               GOTOOLCHAIN='local', GOPROXY='off', PYTHONDONTWRITEBYTECODE='1')
    errors = report['errors']
    lock = Path('adapters/harbor/testdata/upstream/images.lock.json')
    try:
        if os.geteuid() == 0:
            errors.append('use a non-root acceptance account')
        if not shutil.which('go'):
            errors.append('Go not found')
        if Path('.git').exists() and shutil.which('git'):
            rev = subprocess.run(['git', 'rev-parse', '--verify', 'HEAD'], capture_output=True, text=True)
            if rev.returncode == 0:
                report['commit'] = rev.stdout.strip()
                state = subprocess.run(['git', '--no-optional-locks', 'status', '--porcelain'],
                                       check=True, capture_output=True, text=True)
                report['dirty'] = bool(state.stdout)
        elif re.fullmatch(r'hb-[0-9a-f]{40}', Path.cwd().name):
            report['archive_label'] = Path.cwd().name
        if docker:
            report['image_lock_sha256'] = digest(lock)
            env['HB_TEST_DOCKER'] = '1'
            image = env.get('HB_TEST_DOCKER_IMAGE', '')
            if not re.fullmatch('sha256:[0-9a-f]{64}', image):
                errors.append('HB_TEST_DOCKER_IMAGE must be a local Python image ID')
            if not shutil.which('docker'):
                errors.append('Docker CLI not found')
            elif os.getenv('DOCKER_HOST') or os.getenv('DOCKER_CONTEXT'):
                errors.append('Docker overrides not supported; use a dedicated local default daemon')
            elif subprocess.run(['docker', 'context', 'show'], env=env, capture_output=True,
                                timeout=10, text=True).stdout.strip() != 'default':
                errors.append('expected the local default Docker context')
            elif subprocess.run(['docker', 'info'], env=env, capture_output=True, timeout=15).returncode:
                errors.append('local Docker daemon unavailable')
            else:
                images = json.loads(lock.read_text())['images']
                pins = [(image, image)]
                for pin in images.values():
                    pins.append((pin['docker_image'], pin['image_id']))
                    if 'verifier_image_id' in pin:
                        pins.append((pin['verifier_docker_image'], pin['verifier_image_id']))
                for tag, approved in pins:
                    live = subprocess.run(['docker', 'image', 'inspect', '--format', '{{.Id}}', tag],
                                          env=env, capture_output=True, text=True, timeout=15)
                    if live.returncode or live.stdout.strip() != approved:
                        errors.append(f'missing or changed image: {tag}')
            py = env.get('HARBOR_PYTHON')
            if not py or not shutil.which(py) or subprocess.run(
                    [py, '-B', '-c', 'import harbor; print(harbor.__version__)'], env=env,
                    capture_output=True, timeout=30, text=True).stdout.strip() != '0.24.0':
                errors.append('set HARBOR_PYTHON to a Python with harbor==0.24.0')
        if exam:
            import pwd
            env['HB_TEST_BENCHMARK_EXAM'] = '1'
            grader = env.get('HB_TEST_GRADER', '')
            if not grader or pwd.getpwnam(grader).pw_uid in (0, os.geteuid()):
                errors.append('HB_TEST_GRADER must be a separate non-root account')
        if not errors and args.preflight:
            report['status'] = 'PREFLIGHT_ONLY'
        elif not errors:
            report['status'] = 'FAIL'
            # Short paths are required for the Unix socket bridge. All mutable
            # test state is temporary; only evidence is kept in the output dir.
            with tempfile.TemporaryDirectory(prefix='ha-', dir=os.environ.get('TMPDIR') or '/tmp') as tmp:
                env['TMPDIR'] = tmp
                def check(package, *names):
                    print('checking', *names, file=sys.stderr, flush=True)
                    report['passed'].extend(run_tests(out, env, package, names))
                if native:
                    check('./internal/exam', 'TestPairedIncompleteBudget', 'TestPairedLateHardConfirmation')
                    check('./internal/experiment', 'TestPairedStartSkewUsesRealStartNotObservation',
                          'TestPairedRecoveryStartupMarkerMatrix', 'TestBenchmarkTransfer')
                    check('.', 'TestBenchmarkClosedLoop', 'TestRescoreNoModel', 'TestPairedRecovery',
                          'TestPairedSkew', 'TestCompareFrozen', 'TestExternalAdapterNoRebuild',
                          'TestBenchmarkExamBinding', 'TestBenchmarkExamLeak', 'TestBenchmarkSharedDockerRefusesBlind')
                if docker:
                    check('./internal/executor', 'TestDockerLifecycle')
                    check('.', 'TestBenchmarkProductMatrix', 'TestBenchmarkProductMatrix/docker',
                          'TestLiveDockerNonRootOwnershipWorkdirLogsExecScore')
                    check('.', 'TestHarbor024ConformanceAndMismatchBlocksPlan', 'TestHarborContainer')
                if exam:
                    check('.', 'TestBenchmarkExamOSIsolation')
            report['status'] = 'PASS'
    except (OSError, RuntimeError, ValueError, KeyError, subprocess.SubprocessError) as exc:
        errors.append(str(exc))
    finally:
        if 'image_lock_sha256' in report and (not lock.is_file() or digest(lock) != report['image_lock_sha256']):
            errors.append('image lock changed during acceptance')
            report['status'] = 'FAIL'
        text = json.dumps(report, indent=2)
        (out / 'report.json').write_text(text + '\n')
        print(text)
    return int(report['status'] not in ('PASS', 'PREFLIGHT_ONLY'))


if __name__ == '__main__':
    sys.exit(main())
