"""Prepare a new native ALW research run from the audited first DSH baseline."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tomllib
from tempfile import TemporaryDirectory

from harness_builder import baseline_import, evaluation, method, runtime, scenario, split_lock
from harness_builder.harness_repo import tree_hash
from harness_builder.ledger import Ledger, LedgerError
from harness_builder.project_paths import ConfigError


# Anchors from the independent baseline-v0 and development ledger exports.
BASELINE_HEAD = '5aa3ecb596395629eac78cf5dbbe2ca3c79c858584b294ba99d1bbf304effa03'
CODE = 'f22d8218610c6659b0f723e381efd2558c39afaa'
ALW = 'd5236c886fefb5f5cedb0c755f3b3a949f1f2423'
IMAGE = 'sha256:74c0ef7ebc645070b9e25a46cb715e74b82b958d6eea61ecbab1d18276d4dd03'
SPLIT = '33a3762d6d73688bb10415c58d7ab78eca258b286fd242e759933b1fe37cdec4'
V0 = 'dabd6037dc1fcbe106124f95e0f4ef0f066f9fd0bae94a398f5566ba887bab8b'
MODEL_SHA256 = '15e4d914b9f96e214d6187f91fda86a9eed8668e1a758c9f9cfd7d23f1b2c3f6'
# digest({task: [final_valid_run_id, official_score, layout_gds_sha256]})
RESULTS = 'e46fc80b274cda7fc55232b07a37c5a77df202963f03d9d1f868cfd677723ee8'
REFERENCE = 'sky130-adb-ota-5t-gain40-pm60-noise50uv-pvt-layout'
METRICS = 'verify/verifier/evaluation/metrics.json'

# Only copy up files that need new permission bits. The pinned dependency tree
# is large; do not follow its symlinks or make ordinary source files executable.
DSH_PERMISSIONS = [
    '(', '-type', 'd', '!', '-perm', '-055',
    '-o', '-type', 'f', '!', '-perm', '-044',
    '-o', '-type', 'f', '-perm', '/111', '!', '-perm', '-011', ')',
    '-exec', 'chmod', 'a+rX', '{}', '+',
]


def require(ok, reason):
    if not ok:
        raise ConfigError(reason)


def regular(p):
    require(p.resolve() == p and p.is_file(), f'Expected a regular file: {p}')
    return p


def read(p):
    return json.loads(regular(p).read_bytes())


def write(p, data):
    p.write_text(json.dumps(data, allow_nan=False, indent=1) + '\n')


def check_benchmark(site):
    def output(*args):
        return subprocess.check_output(args, text=True).strip()
    repo = site['alw_repo']
    require(output('git', '-C', repo, 'rev-parse', 'HEAD') == ALW and not output(
        'git', '--no-optional-locks', '-C', repo, 'status', '--porcelain', '--untracked-files=normal', '--', 'tasks'),
        'ALW revision or task files differ from the original benchmark')
    for key in ('alw', 'harbor'):
        require(os.access(site[key], os.X_OK), f'Missing executable: {key}')
    require(output('docker', 'image', 'inspect', '--format', '{{.Id}}', site['agent_image']) == IMAGE,
            'Original ALW DSH image missing or changed')


def check_environment(site, dev):
    check_benchmark(site)
    require(dev['image'] == 'ssap-alw-agent:2.1.302' and '/opt/claude-code/bin/claude' in
            ' '.join(dev['command']), 'Unexpected Claude Code developer')
    dev['image'] = subprocess.check_output(['docker', 'image', 'inspect', '--format', '{{.Id}}',
                                             dev['image']], text=True).strip()


def developer_image(user):
    # Derive from the local image ID, without a registry, build context or host
    # mounts. Only this disposable permission-fix step runs as container root.
    def docker(*args):
        return subprocess.check_output(['docker', *args], text=True, timeout=300).strip()

    cid = docker('create', '--pull=never', '--network', 'none', '--no-healthcheck', '--user', '0:0',
                 '--entrypoint', 'find', IMAGE, '/opt/hb-dsh', *DSH_PERMISSIONS)
    require(re.fullmatch('[0-9a-f]{64}', cid), 'Unexpected Docker container ID')
    tag = f'hb-alw-dev:{cid[:16]}'
    try:
        docker('start', '-a', cid)
        require(docker('inspect', '--format', '{{.State.Status}} {{.State.ExitCode}}', cid) == 'exited 0',
                'Cannot prepare DSH developer permissions')
        image = docker('commit', '--change', f'USER {user}', '--change', 'ENTRYPOINT ["/bin/sh"]',
                       '--change', 'CMD ["-i"]', cid, tag)
    finally:
        docker('rm', '-fv', cid)
    require(re.fullmatch('sha256:[0-9a-f]{64}', image) and image != IMAGE and
            docker('image', 'inspect', '--format', '{{.Id}}', image) == image,
            'Cannot pin the local DSH developer image')
    return image, tag


def probe_dsh(root, python, user, image):
    command = ['docker', 'run', '--rm', '--pull=never', '--network', 'none', '--user', user,
               '--mount', f'type=bind,src={root / "harness"},dst=/stock,readonly',
               '-e', 'HB_HARNESS=/stock', '-e', 'HOME=/tmp', '-e', 'DSH_TELEMETRY_DISABLED=1',
               '-w', '/tmp', '--entrypoint', 'sh', image, '-ec',
               '"$1" -B -V >&2\n/opt/hb-dsh/bin/dsh-from-snapshot --version\n'
               'exec /opt/hb-dsh/bin/dsh-from-snapshot headless --help', 'probe', python]
    try:
        output = subprocess.check_output(command, text=True, stderr=subprocess.PIPE, timeout=120)
    except subprocess.CalledProcessError as exc:
        raise ConfigError(f'DSH developer probe failed as {user} in {image}: {exc.stderr[-2000:]}') from exc
    version, _, help_text = output.partition('\n')
    require(version.strip() == '0.2.2-rc.3', 'Unexpected DSH snapshot version: ' + version)
    require('--approval-policy' in help_text, 'Expected DSH headless help')
    print(f'Developer: DSH {version} headless OK as {user}, {image}', flush=True)


def check_dsh(root, python):
    require((root / 'harness/product/packages').is_dir(), 'Expected original DSH source in v0')
    require(os.getuid() != 0, 'Start the ALW experiment as a non-root user')
    user = f'{os.getuid()}:{os.getgid()}'
    print(f'Preparing local developer image for {user} (offline)...', flush=True)
    image, tag = developer_image(user)
    try:
        probe_dsh(root, python, user, image)
    except (ConfigError, OSError, subprocess.SubprocessError):
        subprocess.run(['docker', 'image', 'rm', tag], stdout=subprocess.DEVNULL, check=False)
        raise
    return image


def configure_v2(root, cfg, site):
    check_benchmark(site)
    catalog = Path(scenario.__file__).parent / 'tasksets/alw.toml'
    with catalog.open('rb') as stream:
        data = tomllib.load(stream)
    sets, groups = data['sets'], data['groups']
    practice, exam, reserve = (sets[name] for name in ('practice', 'exam', 'reserve'))
    require([len(practice), len(exam), len(reserve)] == [12, 14, 14] and
            len(set(practice + exam + reserve)) == 40 and
            set(cfg['split']['practice']) == set(practice) and set(cfg['split']['exam']) == set(exam)
            and all(row['group'] == groups[row['id']] for row in cfg['tasks']),
            'Expected original ALW 12/14 split and 14 separate reserve tasks')
    for task in practice + exam + reserve:
        regular(Path(site['alw_repo']) / 'tasks' / task / 'task.toml')
    cfg['tasks'].extend(dict(id=task, group=groups[task]) for task in reserve)
    cfg['split']['exam'].extend(reserve)
    cfg['exam'].update(compare={}, without_model=False, repeats=1, uses=1)
    cfg['limits'].update(dev_seconds=20*3600, dev_budget=None, run_budget=None)
    dev = cfg['developer']
    image = check_dsh(root, dev['python'])
    adapter = root / 'developer'
    adapter.mkdir()
    for name in ('product.json', 'launch.py', 'developer.py'):
        shutil.copyfile(runtime.built_in('dsh') / name, adapter / name)
    # This pinned image ships only the snapshot loader. Both the developer and
    # solver start from the audited DSH tree; later researcher revisions are separate.
    command = '''export HB_DEVELOPER_RUNTIME=/opt/hb-dsh HB_DSH_STOCK="$HB_VERSIONS/v0"
export PATH="$PATH:/opt/analog-layout/python/bin:/opt/analog-layout/tools/bin:/opt/analog-layout/agent/bin:/opt/hb-dsh/bin"
export PYTHONPATH=/opt/analog-layout/pdks/sky130/python NO_PROXY=127.0.0.1,localhost no_proxy=127.0.0.1,localhost
exec "$HB_PYTHON" -B "$HB_BIN/developer/developer.py" --effort max'''
    dev.update(image=image, product='dsh', adapter='developer', method='research-v2',
               method_id=method.load('research-v2')['method_id'], command=['sh', '-c', command],
               delivery_check='static')


def select(old, scene):
    state = old / 'state'
    for name in ('lock', 'ledger.jsonl', 'head.json'):
        regular(state / 'ledger' / name)
    ledger = Ledger(state / 'ledger')
    ledger.check()
    entries = ledger.entries()
    original = None
    active = None
    baseline_head = None
    slots = {}
    records = {}
    for e in entries:
        if e['kind'] == 'dev_session_started':
            break
        row = e['data']
        if e['kind'] == 'scenario':
            active = row
        if e['kind'] == 'run_finished' and row['area'] == 'dev' and row['pool'] == 'baseline':
            if original is None:
                original = active
            require(original and active['hash'] == original['hash'], 'Scenario changed between baseline attempts')
            records[row['run']] = row
        if e['kind'] != 'baseline_run':
            continue
        baseline_head = e['hash']
        task, rid = row['task'], row['run']
        require(task in scene.practice and row['area'] == 'dev' and row['version'] == 'v0'
                and row['repeat'] == 1 and re.fullmatch(r'r[0-9]+', rid), 'Invalid baseline slot')
        attempts = slots.setdefault(task, [])
        require(row['attempt'] == len(attempts) + 1 and (not attempts or attempts[-1]['invalid'] == 'invalid'),
                f'Ambiguous attempts for {task}')
        attempts.append(row)
    require(original and set(slots) == set(scene.practice), 'Incomplete historical practice set')
    require(baseline_head == BASELINE_HEAD, 'Historical baseline ledger differs from export')
    selected = {}
    for task, attempts in slots.items():
        final = attempts[-1]
        record = records[final['run']]
        require(final['invalid'] == record['invalid']['verdict'] == 'valid' and record['task'] == task,
                f'No valid baseline for {task}')
        selected[task] = record
    return original, selected


def export_run(old, folder, row):
    rid = row['run']
    src = old / 'state/dev/runs' / rid
    require(read(src / 'record.json') == row and read(src / 'usage.json') == row['usage'],
            f'{rid}: historical ledger and run disagree')
    require(row['usage']['response_models'] == ['deepseek-v4-1-flash-261017'],
            f'{rid}: unexpected model response')
    dest = folder / rid
    traces = list(src.glob('out/harbor/*/*/agent/hb/dsh.ndjson'))
    require(len(traces) == 1 and regular(traces[0]).stat().st_size, f'{rid}: missing or ambiguous DSH trace')
    # Never expose an entire old job, developer workspace or private verifier directory.
    for rel in ('out/submission/layout.gds', 'score/' + METRICS, 'usage.json', traces[0].relative_to(src)):
        (dest / rel).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(regular(src / rel), dest / rel)
    metrics = read(dest / 'score' / METRICS)
    layout = hashlib.sha256((dest / 'out/submission/layout.gds').read_bytes()).hexdigest()
    require(metrics['snapshot_hashes']['submission']['layout.gds'] == layout and
            metrics['scoring_version'] == 'analoglayoutworld-paper-v1' and metrics['score_valid'] is True,
            f'{rid}: scoring receipt mismatch')
    write(dest / 'record.json', dict(row, score=metrics['score']))
    return [rid, metrics['score'], layout]


def prepare(old, dest, *, v2=False):
    old, dest = old.resolve(strict=True), dest.resolve()
    require(not dest.exists() and not dest.is_relative_to(old), 'Choose a fresh destination outside the old run')
    for name, expected in [('code.rev', CODE), ('alw.rev', ALW), ('solver-image.id', IMAGE), ('baseline.exit', '0')]:
        require(regular(old / name).read_text().strip() == expected, f'Historical {name} mismatch')
    source = old / 'scenario'
    require(not any(p.is_symlink() for p in source.rglob('*')), 'Linked scenario input')
    scene = scenario.load(source)
    original, selected = select(old, scene)
    require(split_lock.split_hash(split_lock.split_of(scene)) == SPLIT and tree_hash(scene.initial_harness) == V0,
            'Practice split or initial DSH harness changed')
    model = scene.models['solver']
    require(hashlib.sha256(model.encode()).hexdigest() == MODEL_SHA256 and
            scene.solver_settings == {'reasoning_effort': 'max'} and
            scene.limits['run_seconds'] == 11700 and not scene.limits['run_budget'] and
            scene.limits['parallel_runs'] == 4, 'Solver conditions changed')
    with TemporaryDirectory(dir=dest.parent) as tmp:
        work = Path(tmp) / 'run'
        work.mkdir(mode=0o700)
        root = shutil.copytree(source, work / 'scenario')
        # Old development changed scenario.json limits after the baseline. Reconstruct
        # the exact original tree before trusting any launcher or verifier from it.
        cfg = read(root / 'scenario.json')
        for key in ('dev_seconds', 'dev_budget'):
            cfg['limits'][key] = original['config']['limits'][key]
        require(cfg == original['config'], 'Historical config changed beyond development limits')
        for indent, ending in ((1, ''), (2, '\n'), (1, '\n'), (2, '')):
            (root / 'scenario.json').write_text(json.dumps(cfg, indent=indent) + ending)
            if tree_hash(root) == original['hash']:
                break
        else:
            raise ConfigError('Historical scenario files changed since baseline')
        site = read(root / 'site.json')
        if v2:
            configure_v2(root, cfg, site)
        else:
            check_environment(site, cfg['developer'])
            cfg['developer'].update(method='research-v1', product='claude-code')
            cfg['limits'].update(dev_seconds=86400, dev_budget={'requests': 12000})
        cfg['models'] = dict(solver=model, developer=model, upstream_url='${ANTHROPIC_BASE_URL}',
                             upstream_key_env='ANTHROPIC_AUTH_TOKEN', url_host='host.docker.internal')
        write(root / 'scenario.json', cfg)
        archive = root / 'private/baseline'
        archive.mkdir(parents=True)
        fingerprints = {task: export_run(old, archive, row) for task, row in selected.items()}
        require(evaluation.digest(fingerprints) == RESULTS, 'Baseline scores or layout hashes differ from export')
        current = scenario.load(root)
        runs = {task: row['run'] for task, row in selected.items()}
        write(archive / 'manifest.json', dict(runs=runs, contract=baseline_import.contract(current),
              source=dict(experiment=old.name, code=CODE, benchmark=ALW, image=IMAGE,
                          scenario=original['hash'], ledger=BASELINE_HEAD, results=RESULTS)))
        digest = baseline_import.archive_hash(archive)
        baseline_import.inspect(current, digest)
        product = 'solver_product = "dsh"\n' if v2 else ''
        (root / 'evaluation.toml').write_text(
            f'{product}rule = "analoglayoutworld-paper-v1"\nbaseline_sha256 = "{digest}"\n'
            f'[checks.{REFERENCE}]\nreference = "private/baseline/{runs[REFERENCE]}/out"\nscore = 0.3\n')
        work.rename(dest)
    mode = ('research-v2, DSH / DSH max, 20h development only, no HB request/token caps, '
            'static delivery, 28 delivered-only exam tasks with go --exam' if v2 else
            'research-v1, 24h / 12000 requests')
    print(f'Prepared {dest}: {len(runs)} reused DSH v0 runs, {mode}. No run started.')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('old', type=Path)
    parser.add_argument('dest', type=Path)
    parser.add_argument('--v2', action='store_true', help='20h DSH research-v2, static delivery, hold out all other 28 tasks')
    args = parser.parse_args()
    try:
        prepare(args.old, args.dest, v2=args.v2)
    except (ConfigError, LedgerError, scenario.ScenarioError, OSError, ValueError, KeyError, subprocess.SubprocessError) as e:
        parser.exit(1, f'Cannot prepare ALW: {e}\n')
