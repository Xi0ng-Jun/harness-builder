"""Preregistered, paired development rounds followed by one separately approved exam."""
from __future__ import annotations

from argparse import Namespace
from dataclasses import replace
import json
import math
from pathlib import Path
import re
import shutil
from statistics import fmean
from tempfile import TemporaryDirectory

from . import authorization, baseline, baseline_import, delivery, evaluation, exam, go, method, report, scenario
from .develop import add_materials
from .experience import inventory, recorded_snapshot, source_info
from .harness_repo import make_read_only, tree_hash
from .ledger import Ledger
from .materials import Materials
from .project_paths import ConfigError, check_materials, disjoint
from .researcher import Researchers
from .state import exclusive, holder, open_state, read_state


def _require(condition, message):
    if not condition:
        raise ConfigError(message)


_SNAPSHOTS = {'experience': 'experience', 'researcher': 'initial-researcher'}


def _transfer_input(ns, plan, prior):
    if ns.compare_tool is not None or 'compare_tool' in prior:
        tool = ns.compare_tool if ns.compare_tool is not None else prior['compare_tool']
        adapter = None if plan.project else plan.inputs['developer'].get('adapter')
        _require(ns.sandbox == 'local' and not plan.project and adapter and ns.researcher is None
                 and ns.experience is None and re.fullmatch('[a-z][a-z0-9_-]*', tool),
                 'Tool comparisons require a trusted native local adapter and no transfer input')
        try:
            descriptor = json.loads((ns.scenario / adapter / 'product.json').read_text())
        except ValueError as exc:
            raise ConfigError('Invalid developer adapter product.json') from exc
        tools = descriptor.get('study_tools') if isinstance(descriptor, dict) else None
        _require(isinstance(tools, list) and tool in tools, 'Adapter does not declare this study tool')
        return {'compare_tool': tool}
    if ns.experience is None and ns.researcher is None:
        return {key: prior[key] for key in _SNAPSHOTS if key in prior}
    key = 'experience' if ns.experience is not None else 'researcher'
    keep = [('study', ns.state), ('scenario', ns.scenario),
            ('private qualification', ns.scenario.parent / f'.{ns.scenario.name}-qualification'),
            *(('shared material', p) for p in plan.folders)]
    if plan.project:
        keep.extend(plan.project.keep_apart())
        keep.append(('project state', plan.project.state))
    source = getattr(ns, key).expanduser()
    check_materials([source], '--' + key, keep)
    if key == 'researcher':
        path = source.absolute()
        _require(path.parent.name == 'versions' and path.parent.parent.name == 'researcher'
                 and path.name != 'r0' and path.resolve() == path,
                 'Use a reviewed researcher/versions/rN snapshot other than r0')
        snapshot = recorded_snapshot(path, Researchers)
        Researchers.validate(path)
        files = snapshot['files']
        _require(ns.sandbox != 'local' or (len(files) == 1 and files[0]['path'] == 'GUIDE.md'
                                           and not files[0]['executable'] and not (path / 'start').exists()),
                 'Local researcher studies accept only a non-executable GUIDE.md; use a container for code')
        info = {k: snapshot[k] for k in ('version', 'record', 'hash')}
        info['files'] = files
    else:
        info = dict(source_info(source), name='experience')
    digest = info['hash']
    _require(digest != plan.inputs['harness'] and
             all(digest != m['hash'] for m in plan.inputs['material_files']),
             'Transfer input duplicates the initial solver or a shared material')
    return {key: info}


def _verify_snapshot(folder, key, expected):
    inventory(folder)
    _require(tree_hash(folder) == expected['hash'], f'Frozen {key} changed')
    if key == 'researcher':
        Researchers.validate(folder)


def _freeze_experience(root, source, expected):
    _freeze_snapshot(root, source, 'experience', expected)


def _freeze_snapshot(root, source, key, expected):
    # Keep this out of the parent materials: every round inherits those.
    dest = root / _SNAPSHOTS[key]
    with TemporaryDirectory(dir=root) as tmp:
        stage = shutil.copytree(source.expanduser(), Path(tmp) / key, symlinks=True)
        _verify_snapshot(stage, key, expected)
        _require(not dest.exists() and not dest.is_symlink(), f'Unregistered {key} snapshot')
        # Moving a copied read-only eN across directories needs write access to update '..'.
        stage.chmod(0o700)
        stage.rename(dest)
        make_read_only(dest)


def _round_inputs(registration, spec):
    inputs = dict(registration['inputs'], method_id=spec['method_id'])
    if spec.get('arm') == 'inherited' and 'experience' in registration:
        material = {k: registration['experience'][k] for k in ('name', 'hash')}
        inputs['material_files'] = [*inputs['material_files'], material]
    return inputs


def _verify_materials(child, inputs):
    store = Materials(child.root / 'materials', child.ledger, create=False)
    expected = list(dict.fromkeys(m['hash'] for m in inputs['material_files']))
    entries = store.entries()
    _require(store.root.is_dir() and not store.root.is_symlink() and
             not any(p.is_symlink() or p.name == '__pycache__' for p in store.root.rglob('*')) and
             not store.verify() and [entry['hash'] for entry in entries] == expected,
             'Round materials differ from the registered study')


def _proposal(ns, plan, prior):
    _require(plan.summary['ready'], 'Validate the evaluation with plan --test before registration')
    _require(ns.pairs > 0 and (ns.min_delta is None or math.isfinite(ns.min_delta)) and
             (ns.max_requests is None or ns.max_requests >= 0), 'Invalid study parameters')
    transfer = _transfer_input(ns, plan, prior)
    rounds = []
    for i in range(ns.pairs):
        if transfer:
            arms = ('without', 'with') if 'compare_tool' in transfer else ('fresh', 'inherited')
            for arm in (arms if i % 2 == 0 else reversed(arms)):
                rounds.append(dict(name=f'r{len(rounds)+1:03d}', method='research-v2',
                                   method_id=method.load('research-v2')['method_id'], pair=i+1, arm=arm))
                if 'compare_tool' in transfer:
                    rounds[-1]['tool'] = transfer['compare_tool']
        else:
            for name in ('default', 'research-v1'):
                rounds.append(dict(name=f'r{len(rounds)+1:03d}', method=name, method_id=method.load(name)['method_id']))
    data = {'state': str(ns.state), 'rounds': rounds, 'inputs': plan.inputs,
            'models': plan.summary['models'], 'budget_per_round': {k:v for k,v in
            plan.summary['budget'].items() if k != 'exam'}, 'missing': 'count as undelivered, no score',
            'min_delta': ns.min_delta, 'max_requests': ns.max_requests}
    data.update(transfer)
    return dict(data, plan_id=evaluation.digest(data), next_action='confirm_study')


def _verify_round(child, registration, spec):
    if 'arm' not in spec:
        return
    _verify_materials(child, _round_inputs(registration, spec))
    if 'tool' in spec:
        expected = spec['tool'] if spec['arm'] == 'without' else None
        _require(all(e['data'].get('disabled_tool', '') == expected
                     for e in child.ledger.entries('dev_session_started')), 'Developer tool condition changed')
    if 'researcher' not in registration or spec['arm'] != 'inherited':
        return
    expected = registration['researcher']
    folder = child.root / 'researcher/versions/r1'
    _require(folder.is_dir(), 'Missing initial researcher snapshot')
    history = child.ledger.verified_entries()
    actual = recorded_snapshot(folder, Researchers, history)
    selections = [e for e in history if e['kind'] == 'researcher_selected']
    _require(actual['hash'] == expected['hash'] and selections and selections[0]['data'] == dict(
        version='r1', hash=expected['hash'], previous='r0', reason='study initial researcher'),
        'Initial researcher differs from the registered study')


def _child(parent, spec, registration):
    dest = parent.root / 'rounds' / spec['name']
    _require(dest.resolve() == dest, 'Invalid round directory')
    selected = method.load(spec['method'])
    _require(selected['method_id'] == spec['method_id'], 'Registered method changed')
    scene = parent.scenario
    dev = dict(scene.developer, method=spec['method'], method_id=spec['method_id'])
    scene = replace(scene, developer=dev, config=dict(scene.config, developer=dev))
    marker = dict(spec, registration=registration['plan_id'])
    inputs = _round_inputs(registration, spec)
    if not dest.exists():
        # Never publish a half-registered round on interruption.
        dest.parent.mkdir(exist_ok=True)
        with TemporaryDirectory(dir=dest.parent) as tmp:
            stage = Path(tmp) / 'round'
            child = open_state(stage, scene)
            frozen = stage / 'frozen'
            frozen.mkdir()
            (frozen / 'method.json').write_text(json.dumps(selected))
            child.ledger.append('evaluation_frozen', evaluation_id=registration['inputs']['evaluation_id'],
                                snapshot_hash=tree_hash(frozen), method_id=spec['method_id'])
            child.ledger.append('plan_accepted', inputs=inputs, plan_id=registration['plan_id'], target='deliver')
            child.ledger.append('study_round', **marker)
            if 'researcher' in registration and spec['arm'] == 'inherited':
                # Seed exactly once. A resumed developer may already have switched or rolled back.
                repo = Researchers(child)
                with TemporaryDirectory(dir=stage) as empty:
                    repo.save(empty, note='original developer')
                imported = repo.save(parent.root / _SNAPSHOTS['researcher'], note='study initial researcher')
                _require(imported['hash'] == registration['researcher']['hash'], 'Initial researcher changed')
                repo.select('r1', reason='study initial researcher')
            stage.rename(dest)
    child = read_state(dest, scene)
    old = child.ledger.last('study_round')
    _require(old and old['data'] == marker and child.ledger.last('plan_accepted')['data']['inputs'] == inputs,
             'Round registration mismatch')

    def verify():
        parent.revalidate()
        _require(not parent.ledger.last('study_sealed') and not child.ledger.last('exam_started'),
                 'Study is no longer open for development')
        _require(tree_hash(dest / 'frozen') == child.ledger.last('evaluation_frozen')['data']['snapshot_hash'],
                 'Round method changed')
        _verify_round(child, registration, spec)
    child.revalidate = verify
    child.approved_materials = parent.approved_materials
    if 'arm' in spec:
        if 'experience' in registration and spec['arm'] == 'inherited':
            child.approved_materials += (parent.root / 'experience',)
        add_materials(child, child.approved_materials, note='frozen study')
        if imported := inputs.get('baseline_import'):
            baseline_import.install(child, imported)
    verify()
    return child


def _develop(parent, proposal, gateway):
    ledger = parent.ledger
    _require(not ledger.last('study_sealed'), 'Cannot add rounds after sealing')
    done = {e['data']['name'] for e in ledger.entries('round_finished')}
    for spec in proposal['rounds']:
        if spec['name'] in done:
            continue
        state = _child(parent, spec, proposal)
        if not state.ledger.last('round_outcome'):
            with gateway(state) as gw:
                code, result = go.run(state, gw, target='deliver', materials=state.approved_materials,
                                      sandbox=proposal['inputs']['scope']['sandbox'])
            passed = delivery.accepted(state)
            _require(passed or (code and result.get('reason')), 'Unfinished round')
            state.ledger.append('round_outcome', delivery=passed, reason=None if passed else result['reason'])
        ledger.append('round_finished', name=spec['name'], head=state.ledger.last('round_outcome')['hash'])
    return {'rounds': proposal['rounds'], 'next_action': 'seal'}


def seal(rounds: list[dict]) -> dict:
    """Check each source against the parent registration, not a caller-supplied score."""
    _require(rounds, 'No registered rounds')
    parent = rounds[0]['parent']
    registration = parent.ledger.last('study_registered')['data']
    _require([r['spec'] for r in rounds] == registration['rounds'], 'Incomplete round list')
    original = parent.repo.get('v0')['hash']
    _require(parent.repo.verify('v0') and original == registration['inputs']['harness'], 'Original changed')
    objects = [{'name': 'baseline', 'version': 'v0', 'hash': original}]
    sources = []
    for row in rounds:
        spec = row['spec']
        root = parent.root / 'rounds' / spec['name']
        child = read_state(root, parent.scenario)
        ledger = child.ledger
        marker = ledger.last('study_round')
        frozen = ledger.last('evaluation_frozen')
        outcome = ledger.last('round_outcome')
        _require(marker and marker['data'] == dict(spec, registration=registration['plan_id']) and
                 frozen and frozen['data']['evaluation_id'] == registration['inputs']['evaluation_id'] and
                 frozen['data']['snapshot_hash'] == tree_hash(root / 'frozen') and
                 ledger.last('plan_accepted')['data']['inputs'] == _round_inputs(registration, spec) and
                 child.repo.verify('v0') and child.repo.get('v0')['hash'] == original and
                 outcome and outcome['hash'] == row['head'] == ledger.entries()[-1]['hash'] and
                 not ledger.last('exam_started'), 'Incomplete or inconsistent study round')
        _verify_round(child, registration, spec)
        if 'arm' in spec and (imported := registration['inputs'].get('baseline_import')):
            baseline_import.install(child, imported, verify_only=True)
        passed = delivery.accepted(child)
        _require(passed == outcome['data']['delivery'] and (passed or outcome['data']['reason']),
                 'Missing delivery or reason')
        stats = report.build(child)
        source = dict(spec, head=row['head'], reason=outcome['data']['reason'], costs=stats['costs'],
                      seconds=stats['development']['sessions']['seconds'], delivery=passed)
        if 'researcher' in registration or 'tool' in spec:
            source['researcher_sessions'] = stats['development'].get('researcher', {}).get('sessions', [])
        if 'arm' in spec:
            if reviews := stats['development'].get('experience_reviews'):
                source['experience_reviews'] = reviews
            attempts = baseline.attempts_by_slot(ledger)
            gaps = [task for task in parent.scenario.practice
                    if not attempts.get((task, 1)) or attempts[task, 1][-1]['invalid'] == 'invalid']
            if gaps:
                source['practice_baseline_gaps'] = gaps
        if passed:
            info = stats['delivery']['delivered']
            _require(info['folder_matches_hash'] and info['manifest_matches_hash'] and
                     child.repo.verify(passed['version']), 'Changed delivery')
            meta = parent.repo.save(child.repo.path(passed['version']), note=spec['name'])
            _require(meta['hash'] == passed['hash'] and parent.repo.verify(meta['version']), 'Copy failed')
            objects.append({'name': spec['name'], 'version': meta['version'], 'hash': meta['hash']})
        sources.append(source)
    scene = parent.scenario
    start = {'exam':'x0001', 'objects':objects, 'tasks':list(scene.exam), 'settings':scene.config['exam'],
             'limits':scene.limits, 'solver_model':scene.models['solver'], 'solver_settings':scene.solver_settings,
             'scenario_hash':parent.ledger.last('scenario')['data']['hash']}
    runs = len(exam.slots(start)) if len(objects) > 1 else 0
    data = {'registration': registration['plan_id'], 'start': start, 'rounds': sources,
            'runs': runs, 'max_runs': runs * (1 + scene.exam_settings['invalid_reruns'])}
    return dict(data, plan_id=evaluation.digest(data) if runs else None,
                next_action='confirm_common_exam' if runs else 'results')


def _paired(rows, sitting):
    control, treatment = ('without', 'with') if 'tool' in rows[0] else ('fresh', 'inherited')
    pairs = {}
    for row in rows:
        pairs.setdefault(row['pair'], {})[row['arm']] = row
    comparisons, deltas = [], []
    for pair, arms in pairs.items():
        left, right = arms[control], arms[treatment]
        reason = delta = None
        if not left['delivery'] or not right['delivery']:
            reason = 'undelivered'
        elif sitting.get('status') != 'finished':
            reason = 'exam_incomplete'
        elif sitting['changed_since_start']:
            reason = 'changed_exam_objects'
        elif any(not r['score'] or r['score']['without_valid_run'] or r['score']['aggregate'] is None
                 for r in arms.values()):
            reason = 'incomplete_scores'
        else:
            delta = right['score']['aggregate'] - left['score']['aggregate']
            deltas.append(delta)
        comparison = {'pair': pair, control: left['name'], treatment: right['name'], 'delta': delta, 'reason': reason}
        gaps = {arm: row.get('practice_baseline_gaps', []) for arm, row in arms.items()}
        if any(gaps.values()):
            comparison['practice_baseline_gaps'] = gaps
        comparisons.append(comparison)
    summary = dict(total_pairs=len(pairs), complete_pairs=len(deltas), pairs=comparisons,
                   mean_delta=fmean(deltas) if deltas else None, contrast=f'{treatment} - {control}')
    if 'tool' in rows[0]:
        return {'tool_effect': dict(summary, tool=rows[0]['tool'])}
    return {'transfer': summary}


def _results(parent, sealed):
    history = report.build(parent)['exams']
    sitting = history[-1] if history else {}
    transfer = 'arm' in sealed['rounds'][0]
    if transfer and history:
        _require(len(history) == 1 and parent.ledger.last('exam_started')['data'] == sealed['start'],
                 'Unexpected study exam')
    scores = sitting.get('results') or {}
    baseline = scores.get('baseline', {})
    rows, methods = [], {}
    for row in sealed['rounds']:
        score = scores.get(row['name'], {})
        delta = None
        if (score and baseline and score['aggregate'] is not None and baseline['aggregate'] is not None
                and not score['without_valid_run'] and not baseline['without_valid_run']
                and not sitting['changed_since_start'] and sitting['status'] == 'finished'):
            delta = score['aggregate'] - baseline['aggregate']
        rows.append(dict(row, score=score or None, delta=delta))
        m = methods.setdefault(row.get('arm', row['method']), {'started':0, 'delivered':0})
        m['started'] += 1
        m['delivered'] += int(bool(row['delivery']))
        m['delivery_rate'] = m['delivered'] / m['started']
    result = {'started':len(rows), 'delivered':sum(m['delivered'] for m in methods.values()),
              'rounds':rows, 'exam':sitting or None, 'next_action':'review_results'}
    if transfer:
        registration = parent.ledger.last('study_registered')['data']
        result.update(arms=methods, **_paired(rows, sitting))
        result.update({k: registration[k] for k in _SNAPSHOTS if k in registration})
    else:
        result.update(methods=methods, default_method='default')
    return result


def _baseline_scores(entries):
    # Only compare the final attempt of the registered first repeat. No missing-score penalty here.
    practice = next(e['data']['split']['practice'] for e in entries if e['kind'] == 'split_locked')
    recorded = {e['data']['run']: e['data'] for e in entries if e['kind'] == 'run_finished'
                and e['data'].get('pool') == 'baseline' and e['data'].get('area') == 'dev'}
    scores = dict.fromkeys(practice)
    for event in entries:
        slot = event['data']
        if event['kind'] != 'baseline_run' or slot['repeat'] != 1:
            continue
        run = recorded.get(slot['run'], {})
        scores[slot['task']] = (run.get('score') if slot['invalid'] in ('valid', 'no_condition')
                                and run.get('task') == slot['task'] else None)
    return scores


def _round_status(root, registration, spec, head):
    row = dict(name=spec['name'], arm=spec.get('arm', spec['method']), pair=spec.get('pair'),
               phase='pending', selected=None, launched=[], delivery=None, score=None)
    if 'tool' in spec:
        row['tool'] = spec['tool']
    folder = root / 'rounds' / spec['name'] / 'ledger'
    if not folder.exists() and not head:
        return row
    _require(folder.resolve() == folder and folder.is_dir(), 'Missing or invalid round ledger')
    entries = Ledger(folder).verified_entries()
    last = {e['kind']: e['data'] for e in entries}
    _require(last.get('study_round') == dict(spec, registration=registration['plan_id']),
             'Round registration mismatch')
    row['last_event'] = entries[-1]['time']
    row['launched'] = [e['data']['researcher'] for e in entries
                       if e['kind'] == 'dev_session_started' and 'researcher' in e['data']]
    if 'researcher_saved' in last:
        row['selected'] = last.get('researcher_selected', {}).get('version', 'r0')
    sessions = [e['data'] for e in entries if e['kind'] == 'dev_session_finished']
    trials = [e['data'] for e in entries if e['kind'] in ('run_finished', 'run_aborted')
              and e['data'].get('area') == 'dev' and e['data'].get('pool') != 'baseline']
    if sessions or trials:
        row['seconds'] = round(sum(s['seconds'] for s in sessions), 3)
        row['requests'] = sum((r.get('usage') or {}).get('requests', 0) for r in sessions + trials)
        row['in_flight_at_close'] = sum((r.get('usage') or {}).get('in_flight_at_close', 0)
                                        for r in sessions + trials)
        row['timeouts'] = [dict(session=s['session'], agent_seconds=s['agent_result']['seconds'], seconds=s['seconds'])
                           for s in sessions if (s.get('agent_result') or {}).get('timed_out')]
        row['no_request_sessions'] = [s['session'] for s in sessions
                                      if (s.get('usage') or {}).get('requests') == 0
                                      and not s['usage'].get('in_flight_at_close')]
    if 'arm' in spec and (head or 'dev_session_started' in last):
        row['baseline_scores'] = _baseline_scores(entries)
    if head:
        _require(entries[-1]['hash'] == head and entries[-1]['kind'] == 'round_outcome',
                 'Finished round has changed')
        delivery = last['round_outcome']['delivery']
        row.update(phase='delivered' if delivery else 'undelivered',
                   delivery=delivery['version'] if delivery else None)
    elif 'delivery_designated' in last or 'dev_session_started' in last:
        stages = {'delivery_designated': 'nominated', 'dev_session_started': 'development'}
        row['phase'] = next(stages[e['kind']] for e in reversed(entries) if e['kind'] in stages)
    elif 'check_finished' in last and last['check_finished']['ok']:
        row['phase'] = 'baseline'
    else:
        row['phase'] = 'setup'
    return row


def status(root):
    """A read-only ledger snapshot. Never take the study writer lock or load a scenario."""
    folder = root / 'ledger'
    _require(folder.is_dir() and not folder.is_symlink(), 'Study not registered')
    entries = Ledger(folder).verified_entries()
    last = {e['kind']: e['data'] for e in entries}
    reg = last.get('study_registered')
    _require(reg, 'Study not registered')
    heads = {e['data']['name']: e['data']['head'] for e in entries if e['kind'] == 'round_finished'}
    rows = [_round_status(root, reg, spec, heads.get(spec['name'])) for spec in reg['rounds']]
    busy = holder(root, 'study.lock') is not None
    result = dict(busy=busy, total=len(rows), finished=len(heads), delivered=sum(bool(r['delivery']) for r in rows),
                  rounds=rows, exam=None, next_action='seal' if len(heads) == len(rows) else 'run')
    if 'arm' in reg['rounds'][0]:
        result['baseline_comparison'] = []
        for first, second in zip(rows[::2], rows[1::2], strict=True):
            a, b = first.get('baseline_scores'), second.get('baseline_scores')
            if a is None or b is None:
                continue
            missing = {t for t in a.keys() | b.keys() if a.get(t) is None or b.get(t) is None}
            different = sorted(t for t in a.keys() - missing if a[t] != b[t])
            result['baseline_comparison'].append(dict(pair=first['pair'], different=different, unavailable=sorted(missing)))
    if sealed := last.get('study_sealed'):
        runs = [e['data'] for e in entries if e['kind'] == 'exam_run' and e['data']['exam'] == sealed['start']['exam']]
        limit = sealed['start']['settings']['invalid_reruns']
        done = sum(group[-1]['outcome'] != 'invalid' or len(group) > limit
                   for group in exam.attempts_by_slot(runs).values())
        result['exam'] = dict(finished=done, total=sealed['runs'], attempts=len(runs))
        end = last.get('exam_finished') or last.get('exam_closed')
        result['next_action'] = ('results' if end or not sealed['runs'] else
                                 'exam' if 'study_exam_approved' in last else 'confirm_common_exam')
        for row, source in zip(rows, sealed['rounds'], strict=True):
            row.update(seconds=source['seconds'], requests=source['costs']['development']['total']['requests'])
        if end:
            _require(last.get('exam_started') == sealed['start'], 'Unexpected study exam')
            sitting = dict(end, status='finished' if 'exam_finished' in last else 'closed')
            result['exam']['baseline_missing'] = end['results']['baseline']['without_valid_run']
            for row in rows:
                score = end['results'].get(row['name'])
                if score and not score['without_valid_run'] and not end['changed_since_start'] and sitting['status'] == 'finished':
                    row['score'] = score['aggregate']
            if 'arm' in sealed['rounds'][0]:
                result.update(_paired([dict(r, score=end['results'].get(r['name']))
                                       for r in sealed['rounds']], sitting))
    if busy:
        result['next_action'] = 'status'
    return result


def execute(ns, gateway):
    root = ns.state
    _require((ns.experience is None and ns.researcher is None and ns.compare_tool is None) or ns.action in ('plan', 'run'),
             '--experience, --researcher and --compare-tool apply to study plan and run only')
    if ns.action == 'status':
        return status(root)
    if ns.scenario is not None:
        disjoint(root, ns.scenario, 'study and scenario')
    _require(ns.sandbox != 'local' or ns.project is None,
             'Local study requires an explicit trusted native --scenario; no container isolation')
    opts = Namespace(**{**vars(ns), 'cmd':'go', 'materials':[], 'exam':False})
    if ns.action in ('plan','run'):
        plan = authorization._resolve(opts)
        prior = {}
        if ns.action == 'run' and (root / 'ledger/ledger.jsonl').is_file():
            ledger = Ledger(root / 'ledger')
            ledger.check()
            if existing := ledger.last('study_registered'):
                prior = existing['data']
        proposal = _proposal(ns, plan, prior)
        if ns.action == 'plan':
            return proposal
        _require(ns.accept_plan == proposal['plan_id'], 'PLAN_CHANGED: confirm study plan')
        opts.accept_plan = plan.summary['plan_id']
        root.mkdir(parents=True, exist_ok=True, mode=0o700)
    _require(root.is_dir(), 'Study not registered')
    with exclusive(root, 'study', 'study.lock'):
        ledger = Ledger(root / 'ledger')
        ledger.check()
        registered = ledger.last('study_registered')
        if ns.action == 'run':
            _require(not ledger.entries() or (registered and registered['data'] == proposal),
                     'Use a new state for a different study')
            if not registered:
                for name in _SNAPSHOTS.values():
                    _require(not (root / name).exists() and not (root / name).is_symlink(),
                             f'Unregistered {name} snapshot')
                ledger.append('study_registered', **proposal)
            for key, name in _SNAPSHOTS.items():
                if key not in proposal:
                    continue
                if not (root / name).exists():
                    source = getattr(ns, key)
                    _require(source is not None and not ledger.last('evaluation_frozen'),
                             f'Missing frozen {key}; initial setup requires --{key}')
                    if key == 'experience':
                        _freeze_experience(root, source, proposal[key])
                    else:
                        _freeze_snapshot(root, source, key, proposal[key])
                _verify_snapshot(root / name, key, proposal[key])
            state = authorization.start(opts)
            return _develop(state, proposal, gateway)
        _require(registered, 'Study not registered')
        state = read_state(root, scenario.load(root / 'frozen/scenario'))
        old = ledger.last('study_sealed')
        if ns.action == 'results':
            _require(old, 'Seal the study first')
            return _results(state, old['data'])
        def verify():
            current = authorization._resolve(opts)
            for key, name in _SNAPSHOTS.items():
                if key in registered['data']:
                    _verify_snapshot(root / name, key, registered['data'][key])
            _require(current.summary['ready'] and current.inputs == registered['data']['inputs'],
                     'PLAN_CHANGED: study inputs or validation changed')
            _require(tree_hash(root / 'frozen') == ledger.last('evaluation_frozen')['data']['snapshot_hash'],
                     'Frozen evaluation changed')
        verify()
        state.revalidate = verify
        heads = {e['data']['name']:e['data']['head'] for e in ledger.entries('round_finished')}
        specs = registered['data']['rounds']
        _require(len(heads) == len(specs), 'Unfinished study rounds')
        sealed = seal([dict(parent=state, spec=s, head=heads.get(s['name'])) for s in specs])
        if old:
            _require(old['data'] == sealed, 'Sealed objects changed')
        if ns.action == 'seal':
            if not old:
                ledger.append('study_sealed', **sealed)
            return sealed
        _require(old and sealed['runs'] and ns.accept_plan == sealed['plan_id'],
                 'PLAN_CHANGED: confirm the sealed common exam')
        _require(not ledger.last('exam_finished') and not ledger.last('exam_closed'), 'Exam already ended')
        if not ledger.last('study_exam_approved'):
            ledger.append('study_exam_approved', plan_id=ns.accept_plan, start=sealed['start'])
        with gateway(state) as gw:
            exam.run(state, gw, common=sealed['start'])
        return _results(state, sealed)
