"""Preregistered, paired development rounds followed by one separately approved exam."""
from __future__ import annotations

from argparse import Namespace
from dataclasses import replace
import json
import math

from . import authorization, delivery, evaluation, exam, go, method, report, scenario
from .harness_repo import tree_hash
from .ledger import Ledger
from .project_paths import ConfigError, disjoint
from .state import exclusive, open_state, read_state


def _require(condition, message):
    if not condition:
        raise ConfigError(message)


def _proposal(ns, plan):
    _require(plan.summary['ready'], 'Validate the evaluation with plan --test before registration')
    _require(ns.pairs > 0 and (ns.min_delta is None or math.isfinite(ns.min_delta)) and
             (ns.max_requests is None or ns.max_requests >= 0), 'Invalid study parameters')
    rounds = [{'name': f'r{i+1:03d}', 'method': name, 'method_id': method.load(name)['method_id']}
              for i, name in enumerate(('default', 'research-v1') * ns.pairs)]
    data = {'state': str(ns.state), 'rounds': rounds, 'inputs': plan.inputs,
            'models': plan.summary['models'], 'budget_per_round': {k:v for k,v in
            plan.summary['budget'].items() if k != 'exam'}, 'missing': 'count as undelivered, no score',
            'min_delta': ns.min_delta, 'max_requests': ns.max_requests}
    return dict(data, plan_id=evaluation.digest(data), next_action='confirm_study')


def _child(parent, spec, registration):
    dest = parent.root / 'rounds' / spec['name']
    _require(dest.resolve() == dest, 'Invalid round directory')
    selected = method.load(spec['method'])
    _require(selected['method_id'] == spec['method_id'], 'Registered method changed')
    scene = parent.scenario
    dev = dict(scene.developer, method=spec['method'], method_id=spec['method_id'])
    scene = replace(scene, developer=dev, config=dict(scene.config, developer=dev))
    child = open_state(dest, scene)
    marker = dict(spec, registration=registration)
    old = child.ledger.last('study_round')
    if not old:
        _require(not child.ledger.last('run_started') and not child.ledger.last('plan_accepted'),
                 'Round state is not empty')
        frozen = dest / 'frozen'
        frozen.mkdir()
        (frozen / 'method.json').write_text(json.dumps(selected))
        child.ledger.append('evaluation_frozen', evaluation_id=parent.ledger.last('evaluation_frozen')['data']['evaluation_id'],
                            snapshot_hash=tree_hash(frozen), method_id=spec['method_id'])
        inputs = dict(parent.ledger.last('plan_accepted')['data']['inputs'], method_id=spec['method_id'])
        child.ledger.append('plan_accepted', inputs=inputs, plan_id=registration, target='deliver')
        child.ledger.append('study_round', **marker)
    else:
        _require(old['data'] == marker, 'Round registration mismatch')

    def verify():
        parent.revalidate()
        _require(not parent.ledger.last('study_sealed') and not child.ledger.last('exam_started'),
                 'Study is no longer open for development')
        _require(tree_hash(dest / 'frozen') == child.ledger.last('evaluation_frozen')['data']['snapshot_hash'],
                 'Round method changed')
    child.revalidate = verify
    child.approved_materials = parent.approved_materials
    verify()
    return child


def _develop(parent, proposal, gateway):
    ledger = parent.ledger
    old = ledger.last('study_registered')
    if not old:
        ledger.append('study_registered', **proposal)
    else:
        _require(old['data'] == proposal, 'PLAN_CHANGED: study already registered')
    _require(not ledger.last('study_sealed'), 'Cannot add rounds after sealing')
    done = {e['data']['name'] for e in ledger.entries('round_finished')}
    for spec in proposal['rounds']:
        if spec['name'] in done:
            continue
        state = _child(parent, spec, proposal['plan_id'])
        if not state.ledger.last('round_outcome'):
            with gateway(state) as gw:
                code, result = go.run(state, gw, target='deliver', materials=state.approved_materials)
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
                 ledger.last('plan_accepted')['data']['inputs'] == dict(registration['inputs'], method_id=spec['method_id']) and
                 child.repo.verify('v0') and child.repo.get('v0')['hash'] == original and
                 outcome and outcome['hash'] == row['head'] == ledger.entries()[-1]['hash'] and
                 not ledger.last('exam_started'), 'Incomplete or inconsistent study round')
        passed = delivery.accepted(child)
        _require(passed == outcome['data']['delivery'] and (passed or outcome['data']['reason']),
                 'Missing delivery or reason')
        stats = report.build(child)
        source = dict(spec, head=row['head'], reason=outcome['data']['reason'], costs=stats['costs'],
                      seconds=stats['development']['sessions']['seconds'], delivery=passed)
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


def _results(parent, sealed):
    history = report.build(parent)['exams']
    sitting = history[-1] if history else {}
    scores = sitting.get('results') or {}
    baseline = scores.get('baseline', {})
    rows, methods = [], {}
    for row in sealed['rounds']:
        score = scores.get(row['name'], {})
        delta = None
        if score and not score['without_valid_run'] and not baseline['without_valid_run']:
            delta = score['aggregate'] - baseline['aggregate']
        rows.append(dict(row, score=score or None, delta=delta))
        m = methods.setdefault(row['method'], {'started':0, 'delivered':0})
        m['started'] += 1
        m['delivered'] += int(bool(row['delivery']))
        m['delivery_rate'] = m['delivered'] / m['started']
    return {'started':len(rows), 'delivered':sum(m['delivered'] for m in methods.values()),
            'methods':methods, 'rounds':rows, 'default_method':'default', 'exam':sitting or None,
            'next_action':'review_results'}


def execute(ns, gateway):
    root = ns.state
    disjoint(root, ns.scenario, 'study and scenario')
    opts = Namespace(**{**vars(ns), 'cmd':'go', 'materials':[], 'sandbox':'container', 'exam':False})
    if ns.action in ('plan','run'):
        plan = authorization._resolve(opts)
        proposal = _proposal(ns, plan)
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
            return _develop(authorization.start(opts), proposal, gateway)
        _require(registered, 'Study not registered')
        state = read_state(root, scenario.load(root / 'frozen/scenario'))
        old = ledger.last('study_sealed')
        if ns.action == 'results':
            _require(old, 'Seal the study first')
            return _results(state, old['data'])
        def verify():
            current = authorization._resolve(opts)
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
