'''One isolated source, two concurrent paired studies and a hard wall clock.'''
from concurrent.futures import ThreadPoolExecutor, as_completed
import json
import os
from pathlib import Path
import re
import subprocess as sp
import sys
import time
import tomllib
import traceback

from harness_builder import experience
from harness_builder.ledger import Ledger
import tasks
import results34


BASE = Path(__file__).resolve().parent
ROOT = BASE.parent
OLD = ROOT/'projects/hwe-source-auto'
HOUR = 3600
END = None
TARGETS = ('rtl', 'analog')


def log(*msg):
    print(time.strftime('%FT%TZ',time.gmtime()), *msg, flush=True)


def hb(out, label, *args, until=None):
    limit = min(until or time.time()+3600, END or float('inf')) - time.time() - 45
    if limit <= 0:
        raise TimeoutError(f'{label}: no remaining time')
    log(out.name, label)
    env = dict(os.environ, HB_SITE=str(out/'site.toml'), PYTHONPATH=str(BASE/'engine'),
               PYTHONDONTWRITEBYTECODE='1', PYTHONUNBUFFERED='1')
    path = out/(label+'.json')
    cmd = ['timeout','-k','25s',str(int(limit))+'s',sys.executable,'-B','-m','harness_builder','--json',*args]
    with path.open('wb') as stream:
        with sp.Popen(cmd, stdin=sp.DEVNULL, stdout=stream, cwd=out, env=env) as proc:
            while True:
                try:
                    rc = proc.wait(timeout=60)
                    break
                except sp.TimeoutExpired:
                    if label == 'validation':
                        log(out.name, 'validation results written',
                            len(list(out.glob('task-check/validation-*/*/result.json'))))
                    else:
                        log(out.name,label,'active; process elapsed minutes',
                            int((time.time()-path.stat().st_ctime)/60))
    try:
        result = json.loads(path.read_bytes())
    except ValueError:
        raise RuntimeError(f'{label}: exit {rc}, see {path}') from None
    if rc or result.get('ready') is False:
        raise RuntimeError(f'{label}: exit {rc}, {str(result.get("issues"))[:350]}, see {path}')
    return result


def qualify(out, site, assets):
    name = out.name
    ids = tasks.prepare(OLD, out, name, site, *assets)
    flags = ['--exam'] if name not in TARGETS else []
    plan = hb(out, 'validation', 'plan','--test',*flags, until=time.time()+5400)
    rows = plan.get('validation',{}).get('tasks',[])
    if (not plan.get('launch_ready') or set(ids) != {r['id'] for r in rows} or
            not all(r['passed'] and (r['reference'],r['nop'],r['replay'],r['product']) == (1,0,1,'ok') for r in rows)):
        raise ValueError(f'{name}: qualification incomplete')
    log(name, 'VALIDATED', len(rows))
    return plan


def setup(name, site):
    out = BASE/name
    out.mkdir()
    log(name, 'PREPARING')
    assets = ()
    if name in TARGETS:
        assets = tasks.build(out, name, tasks.checkout(ROOT,out,name))
    plan = qualify(out, site, assets)
    return plan, assets


def freeze_note(out):
    # Only the last cited standalone text note is eligible. No workspace, solver or exam logs.
    state = out/'state'
    history = Ledger(state/'ledger').verified_entries()
    if not any(e['kind']=='dev_session_started' for e in history):
        raise ValueError('No source development')
    for event in reversed(history):
        if event['kind'] != 'experience_cited':
            continue
        info = experience.inspect(state, event['data']['version'])
        if len(info['files']) != 1 or not info['citations']:
            continue
        file = info['files'][0]
        if file['path'] != 'GUIDE.md' or file['executable'] or file['bytes'] > 12000:
            continue
        text = (Path(info['directory'])/'GUIDE.md').read_text()
        if not text.startswith('# Observation\n') or '\n## Recheck when\n' not in text:
            continue
        if re.search(r'(?i)(sk-[a-z0-9_-]{12,}|bearer |api[_-]?key|password|```|diff --git|BEGIN .*PRIVATE KEY)',text):
            continue
        dest = BASE/'experience'
        dest.mkdir()
        (dest/'GUIDE.md').write_text(text)
        (BASE/'source.json').write_text(json.dumps(dict(source=out.name, note=info),indent=2))
        log('FROZEN',out.name,info['version'],info['hash'])
        return dest
    raise ValueError('No eligible, practice-cited experience note')


def source(name, plan, until):
    out = BASE/name
    try:
        hb(out, 'source-exam', 'go','--exam','--accept-plan',plan['plan_id'],until=until)
    except Exception:
        # A source exam failure cannot invalidate an already cited practice observation.
        failure(name)
    return freeze_note(out)


def study(name, note):
    out = BASE/name
    args = ['study','plan','--experience',str(note)]
    reg = hb(out,'proposal',*args)
    if ([s['arm'] for s in reg['rounds']] != ['fresh','inherited'] or
            reg['inputs']['limits']['parallel_runs'] != 3 or
            reg['inputs']['limits']['dev_seconds'] != 4*HOUR):
        raise ValueError('Unexpected registration')
    run = ['study','run','--experience',str(note),'--accept-plan',reg['plan_id']]
    dev_until = min(time.time()+16*HOUR, END-6*HOUR)
    hb(out,'development',*run,until=dev_until)
    sealed = hb(out,'sealed','study','seal')
    if sealed['runs']:
        hb(out,'exam','study','exam','--accept-plan',sealed['plan_id'],until=END)
    hb(out,'results','study','results')
    log(name,'FINISHED')


def failure(name):
    error = traceback.format_exc()
    with (BASE/(name+'.error')).open('a') as f:
        f.write(error)
    log(name,'FAILED',error.splitlines()[-1][:350])


def main():
    global END
    if (OLD/'started.utc').exists() or (OLD/'state').exists():
        raise ValueError('Old experiment started; not starting a second clock')
    site = tomllib.loads((OLD/'site.toml').read_text())
    log('VALIDATING; no model calls. Excluded ibex-pr-1735: reference replay failed before model use.')
    prepared = {}
    with ThreadPoolExecutor(max_workers=3) as pool:
        futures = {pool.submit(setup,n,site):n for n in ('ibex',*TARGETS)}
        for fut in as_completed(futures):
            name = futures[fut]
            try:
                prepared[name] = fut.result()
            except Exception:
                failure(name)
    targets = [n for n in TARGETS if n in prepared]
    if not targets:
        raise ValueError('No verified target')
    def reserve():
        if 'rtl' not in prepared:
            raise ValueError('Reserve source unavailable')
        log('RESERVE SOURCE: VerilogEval combinational logic; not Ibex')
        out = BASE/'logic'
        out.mkdir()
        prepared['logic'] = (qualify(out,site,prepared['rtl'][1]),())
    if 'ibex' not in prepared:
        reserve()
    start = time.time()
    END = start+34*HOUR-180
    (BASE/'started.utc').write_text(time.strftime('%FT%TZ\n',time.gmtime(start)))
    (BASE/'deadline.epoch').write_text(str(int(start+34*HOUR))+'\n')
    log('STARTING 34H CLOCK; targets:', *targets)
    note = None
    if 'ibex' in prepared:
        try:
            note = source('ibex',prepared['ibex'][0],start+8*HOUR)
        except Exception:
            failure('ibex')
    if not note:
        if 'logic' not in prepared:
            reserve()
        note = source('logic',prepared['logic'][0],min(start+11.8*HOUR,time.time()+4*HOUR))
    results34.write(BASE)
    with ThreadPoolExecutor(max_workers=2) as pool:
        futures = {pool.submit(study,n,note):n for n in targets}
        for fut in as_completed(futures):
            try:
                fut.result()
            except Exception:
                failure(futures[fut])
            results34.write(BASE)


if __name__ == '__main__':
    try:
        main()
    except Exception:
        failure('controller')
    finally:
        ok = results34.write(BASE)
        log('COMPLETE' if ok else 'INCOMPLETE', BASE/'RESULTS.md')
        (BASE/'status').write_text('COMPLETE\n' if ok else 'INCOMPLETE\n')
    sys.exit(0 if ok else 1)
