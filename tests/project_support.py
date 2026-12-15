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
