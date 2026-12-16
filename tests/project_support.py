import json
from pathlib import Path

from harness_builder import cli, runtime

SITE = '''harbor = "/usr/bin/true"
reserve_seconds = 20
stop_grace_seconds = 10
gateway_wait_share_max = 0.9

[models]
upstream_url = "https://example.invalid"
upstream_key_env = "HB_UPSTREAM_KEY"

[developer]
image = "example-developer-image"
args = []

[products.dsh]
path = "study/runtimes/dsh"

[products.claude-code]
path = "study/runtimes/claude-code"
'''


def make_runtime(folder: Path, name: str) -> Path:
    entry = folder / runtime.executable(runtime.built_in(name))
    entry.parent.mkdir(parents=True)
    entry.write_text('#!/bin/sh\nexit 99\n')
    entry.chmod(0o755)
    return entry


def make_task(root: Path, tid: str, prompt: str) -> Path:
    task = root / tid
    task.mkdir(parents=True)
    (task / 'instruction.md').write_text(prompt)
    (task / 'task.toml').write_text('artifacts = ["/out/report"]\n')
    for part in ('solution', 'tests', 'environment'):
        (task / part).mkdir()
        (task / part / 'canary').write_text(f'{tid} {part}')
    return task


def fill(project_toml: Path, practice='["example-practice"]', exam='["example-exam"]'):
    text = project_toml.read_text()
    project_toml.write_text(text.replace('practice = []', f'practice = {practice}', 1)
                            .replace('exam = []', f'exam = {exam}', 1)
                            .replace('<做题模型名>', 'solver-model', 1)
                            .replace('<开发模型名>', 'developer-model', 1))


def call(site, *args):
    return cli.main(['--site', str(site), *args])


def native_samples(root):
    reference = root / 'private/reference'
    reference.mkdir(parents=True, exist_ok=True)
    fields = json.loads((root / 'tasks/p1/task.json').read_text())['fields']
    (reference / 'answer.json').write_text(json.dumps(fields))
    wrong = root / 'private/wrong'
    wrong.mkdir(exist_ok=True)
    (wrong / 'answer.json').write_text('{"color": "blue"}')
    (root / 'evaluation.toml').write_text('''
rule = "Exact fraction of correct fields per task"
[checks.p1]
reference = "private/reference"
score = 1
empty_score = 0
wrong = "private/wrong"
wrong_score = 0
''')


def approved(root, args, state=None):
    """Explicitly approve the selected scope in trusted offline CLI tests only."""
    from harness_builder import native_plan, scenario, planning
    if not set(args) & {'baseline', 'develop', 'deliver', 'exam', 'go'}:
        return list(args)
    if not (root / 'evaluation.toml').exists():
        native_samples(root)
    target = 'exam' if 'exam' in args or '--exam' in args else 'deliver'
    plan = native_plan.resolve(scenario.load(root), target=target)
    options = cli._parser().parse_args(['--scenario', str(root), *args])
    options.state = state
    try:
        plan = planning.scoped(plan, options)
    except (planning.ConfigError, OSError):
        return [*args, '--accept-plan', 'invalid']
    assert plan.summary['plan_id'], plan.summary
    return [*args, '--accept-plan', plan.summary['plan_id']]
