"""Host-only approval gate shared by standalone stages, go and detached children."""
from __future__ import annotations

from dataclasses import replace
from importlib.metadata import PackageNotFoundError, version
import json
from pathlib import Path
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory

from . import bank, method, native_plan, planning, project, qualification, scenario, setup, simple
from .harness_repo import make_read_only, tree_hash
from .ledger import Ledger
from .project_paths import ConfigError, disjoint
from .state import State, exclusive, open_state


def _resolve(ns, *, test=False) -> planning.Plan:
    target = 'exam' if ns.cmd == 'exam' or getattr(ns, 'exam', False) else 'deliver'
    if ns.project is not None and ns.scenario == ns.project.scenario:
        if getattr(ns, 'file_program', False):
            result = simple.resolve_plan(ns.project.root, ns.site, exam=target == 'exam', test=test, options=ns)
            if not result.inputs:
                raise ConfigError(planning.describe(result.summary))
            return result
        config = project.load_project(ns.project.path, site_path=ns.site)
        site = project.load_site(project.find_site(ns.site, config.root))
        if ns.cmd != 'go' and not (ns.state / 'frozen').exists():
            setup.require_current(config, site)
        result = planning.resolve(config, site, target=target)
        if test and result.inputs:
            qualification.run(config, site, result.inputs)
            return _resolve(ns)
    else:
        result = native_plan.resolve(scenario.load(ns.scenario), target=target, test=test)
    if not result.inputs:
        raise ConfigError(planning.describe(result.summary))
    return planning.scoped(result, ns)


def _confirm(ns, plan: planning.Plan) -> str:
    accepted = ns.accept_plan
    if not accepted and not ns.json and sys.stdin.isatty():
        print(planning.describe(plan.summary))
        if input('Confirm these rules, checks, budgets and scope? [y/N] ').strip().lower() in ('y', 'yes'):
            accepted = plan.summary['plan_id']
    if not accepted:
        raise ConfigError('PLAN_CONFIRMATION_REQUIRED: use plan and confirm with --accept-plan ID')
    if accepted != plan.summary['plan_id']:
        raise ConfigError('PLAN_CHANGED: the accepted plan no longer matches these inputs or scope')
    return accepted


def _fixed(inputs: dict) -> dict:
    limits = {k: v for k, v in inputs['limits'].items() if k not in ('dev_seconds', 'dev_budget')}
    return {**inputs, 'limits': limits, 'target': 'deliver', 'scope': None}


def _budget_change(old: dict, new: dict) -> dict:
    before = {'seconds': old['dev_seconds'], **(old['dev_budget'] or {})}
    after = {'seconds': new['dev_seconds'], **(new['dev_budget'] or {})}
    if before == after:
        return {}
    if before.keys() != after.keys() or any(
            before[k] != v and (v is None or before[k] is None or v < before[k])
            for k, v in after.items()):
        raise ConfigError('Only an explicit increase to existing development limits is allowed')
    return {'before': before, 'after': after}


def _snapshot(ns, plan: planning.Plan, frozen: Path) -> None:
    if frozen.exists() or frozen.is_symlink():
        raise ConfigError('Unrecorded frozen inputs; preserve this state and use a new experiment')
    with TemporaryDirectory(dir=ns.state, prefix='.freezing-') as tmp:
        stage = Path(tmp) / 'frozen'
        stage.mkdir(mode=0o700)
        dest = stage / 'scenario'
        if plan.project is not None:
            # Rebuild from the approved sources, not from arbitrary edited setup outputs.
            source, site = plan.project, plan.site
            if getattr(ns, 'file_program', False):
                layout, _, _ = simple.layout_for(source.root, ns.site, experiment=plan.inputs.get('experiment'))
                folder = Path(tmp) / 'program'
                layout.publish(folder)
                site = project.load_site(folder / 'site.toml')
                source = project.load_project(folder / project.PROJECT_NAME, site_path=site.path)
                built = planning.resolve(source, site, target=plan.inputs['target'])
                if not built.inputs or any(built.inputs[k] != plan.inputs[k] for k in built.inputs):
                    raise ConfigError('Generated program inputs differ from the approved plan')
            private = replace(source, path=stage / project.PROJECT_NAME)
            setup.setup(private, site, qualification=True)
        else:
            shutil.copytree(ns.scenario, dest)
        if (not plan.project or ns.cmd != 'go') and tree_hash(dest) != tree_hash(ns.scenario):
            raise ConfigError('Prepared scenario differs from the approved inputs; run setup again')
        if plan.project:
            site_data = setup.site_data(dest)
            cfg = json.loads((dest / scenario.CONFIG_NAME).read_bytes())
            for role, section in [('solver', site_data), ('developer', cfg['developer'])]:
                runtime = Path(section['product_runtime'])
                copy = stage / 'runtimes' / role
                shutil.copytree(runtime, copy, symlinks=True, ignore=shutil.ignore_patterns('__pycache__'))
                if any(p.is_symlink() and not p.resolve().is_relative_to(copy) for p in copy.rglob('*')):
                    raise ConfigError(f'{role}: runtime includes links outside the product')
                if tree_hash(copy) != plan.inputs['products'][role]['runtime']:
                    raise ConfigError(f'{role}: runtime changed during approval')
                section['product_runtime'] = str(frozen / 'runtimes' / role)
            setup._json(dest / 'site.json', site_data)
            setup._json(dest / scenario.CONFIG_NAME, cfg)
        for index, source in enumerate(plan.folders):
            copy = stage / 'materials' / f'{index:06d}' / source.name
            if source.is_file():
                copy.mkdir(parents=True)
                shutil.copy2(source, copy / source.name)
            else:
                shutil.copytree(source, copy, symlinks=True, ignore=shutil.ignore_patterns('__pycache__'))
            if tree_hash(copy) != plan.inputs['material_files'][index]['hash']:
                raise ConfigError('Materials changed during approval')
        selected = method.load(plan.summary['method'])
        if selected['method_id'] != plan.inputs['method_id']:
            raise ConfigError('Developer method changed while preparing the experiment')
        for name, data in [('method', selected), ('evaluation', plan.evaluation),
                           ('validation', plan.summary['validation'])]:
            setup._json(stage / f'{name}.json', data)
        latest = _resolve(ns)
        planning.authorize(latest.summary, plan.summary['plan_id'], exam=plan.inputs['target'] == 'exam')
        if plan.project and plan.project.exam_group and ns.cmd == 'go':
            bank.record_use(plan.project)
        stage.rename(frozen)
        make_read_only(frozen)


def _reject_legacy(ledger: Ledger) -> None:
    if ledger.last('evaluation_frozen'):
        return
    for event in ledger.entries():
        if event['kind'] in ('baseline_run', 'dev_session_started', 'delivery_designated',
                             'delivery_checked', 'exam_started') or (
                event['kind'] == 'run_started' and event['data'].get('pool') != 'check'):
            raise ConfigError('LEGACY_READ_ONLY: historical experiment has no frozen evaluation')


def _snapshot_hash(frozen, plan, *, record=None):
    from .portable import NATIVE_BINARY
    expected = record['data'].get('snapshot_hash') if record is not None else None
    if frozen.is_symlink() or (record is not None and (not isinstance(expected, str) or len(expected) != 64)):
        raise ConfigError('Frozen snapshot changed; refusing to continue')
    if not NATIVE_BINARY:
        value = tree_hash(frozen)
        if expected is not None and expected != value:
            raise ConfigError('Frozen snapshot changed; refusing to continue')
        return value
    request = dict(root=str(frozen.absolute()), plan_id=plan.summary['plan_id'],
                   inputs=plan.inputs, snapshot_hash=expected or '')
    result = subprocess.run([NATIVE_BINARY, '_verify-approval'], env={}, capture_output=True,
                            input=json.dumps(request, allow_nan=False).encode())
    value = result.stdout.strip()
    if result.returncode or len(value) != 64 or not all(c in b'0123456789abcdef' for c in value):
        raise ConfigError(result.stderr.decode(errors='replace').strip() or 'Cannot verify frozen inputs')
    return value.decode('ascii')


def _start(ns, plan: planning.Plan) -> State:
    root = ns.state
    frozen = root / 'frozen'
    ledger = Ledger(root / 'ledger')
    ledger.check()
    record = ledger.last('evaluation_frozen')
    last = ledger.last('plan_accepted')
    change = {}
    if record is None:
        _reject_legacy(ledger)
        _snapshot(ns, plan, frozen)
        snapshot_hash = _snapshot_hash(frozen, plan)
    else:
        if last and last['data']['inputs']['material_files'] != plan.inputs['material_files']:
            raise ConfigError('Plan frozen; new materials are no longer accepted')
        if not last or _fixed(last['data']['inputs']) != _fixed(plan.inputs):
            raise ConfigError('Frozen inputs changed; start a new experiment')
        snapshot_hash = _snapshot_hash(frozen, plan, record=record)
        change = _budget_change(last['data']['inputs']['limits'], plan.inputs['limits'])
        if change and ledger.last('exam_started'):
            raise ConfigError('Cannot increase development limits after an exam has started')
    scene = scenario.load(frozen / 'scenario')
    if scene.limits != plan.inputs['limits']:
        scene = replace(scene, limits=plan.inputs['limits'], config={**scene.config, 'limits': plan.inputs['limits']})
    state = open_state(root, scene)
    if not state.repo.verify('v0') or tree_hash(scene.initial_harness) != state.repo.get('v0')['hash']:
        raise ConfigError('Stored initial harness does not match the approved version')
    if record is None:
        try:
            release = version('harness-builder')
        except PackageNotFoundError:
            release = 'source'
        record = ledger.append(
            'evaluation_frozen', evaluation_id=plan.inputs['evaluation_id'], hb_version=release,
            **({'program': plan.summary['program']} if 'program' in plan.summary else {}),
            method_id=plan.inputs['method_id'], snapshot_hash=snapshot_hash,
            protocol=method.load(plan.summary['method'])['protocol'],
            developer_command=scene.developer['command'], source=str(ns.scenario))
    if not last or last['data']['plan_id'] != plan.summary['plan_id']:
        ledger.append('plan_accepted', plan_id=plan.summary['plan_id'], inputs=plan.inputs,
                      target=plan.inputs['target'], budget_change=change)
    if imported := plan.inputs.get('baseline_import'):
        from . import baseline_import
        baseline_import.install(state, imported)

    def revalidate():
        latest = _resolve(ns)
        planning.authorize(latest.summary, plan.summary['plan_id'], exam=plan.inputs['target'] == 'exam')
        if ledger.last('plan_accepted')['data']['plan_id'] != plan.summary['plan_id']:
            raise ConfigError('Plan changed between stages')
        _snapshot_hash(frozen, latest, record=record)
    state.revalidate = revalidate
    state.approved_materials = tuple(sorted((frozen / 'materials').glob('*/*')))
    return state


def start(ns) -> State:
    disjoint(ns.state, ns.scenario, 'experiment and scenario')
    if (ns.state / 'ledger/ledger.jsonl').exists():
        ledger = Ledger(ns.state / 'ledger')
        ledger.check()
        _reject_legacy(ledger)
    plan = _resolve(ns)
    if plan.site and plan.site.native:
        from .portable import require_consent
        require_consent()
    accepted = _confirm(ns, plan)
    if ns.cmd == 'go' and plan.summary.get('launch_issues'):
        raise ConfigError('MODEL_ENV_REQUIRED: ' + ' '.join(i['message'] for i in plan.summary['launch_issues']))
    if (not plan.summary['ready'] and plan.summary.get('program', {}).get('mode') != 'paired'
            and plan.summary['issues'][0]['code'] == 'VALIDATION_REQUIRED'):
        plan = _resolve(ns, test=True)
    if not plan.summary['ready'] and plan.summary['issues']:
        issue = plan.summary['issues'][0]
        raise ConfigError(f"{issue['code']}: Validation required: {issue['message']}")
    exam = plan.inputs['target'] == 'exam'
    planning.authorize(plan.summary, accepted, exam=exam)
    if getattr(ns, 'detach', False) and not ns.accept_plan:
        ns._argv.extend(['--accept-plan', accepted])
    ns.state.mkdir(mode=0o700, parents=True, exist_ok=True)
    with exclusive(ns.state, 'verify experiment plan'):
        plan = _resolve(ns)
        planning.authorize(plan.summary, accepted, exam=exam)
        return _start(ns, plan)
