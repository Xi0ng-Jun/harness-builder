'''Summarize final held-out attempts only. Keep incomplete arms visible.'''
import csv
import json
from pathlib import Path

from harness_builder.ledger import Ledger


def events(state):
    if not (state/'ledger/ledger.jsonl').is_file():
        return []
    return Ledger(state/'ledger').verified_entries()


def summary(records, names):
    start, finish, runs = {}, {}, {}
    for e in records:
        d = e['data']
        if e['kind'] == 'exam_started':
            start, finish, runs = d, {}, {}
        elif e['kind'] == 'exam_run':
            runs[d['task'],d['object']] = d
        elif e['kind'] == 'exam_finished':
            finish = d
    ids = start.get('tasks',[])
    cells, totals = [], []
    trusted = bool(finish) and not finish['changed_since_start']
    for tid in ids:
        line = [tid]
        for name in names:
            run = runs.get((tid,name),{})
            line.append(run['score'] if run.get('outcome') == 'scored' else run.get('outcome','NA'))
        cells.append(line)
    for i,name in enumerate(names,1):
        scores = [r[i] for r in cells if isinstance(r[i],(int,float))]
        totals.append(sum(scores) if trusted and len(scores)==len(ids) and ids else None)
    return cells, totals


def cost(state):
    records = events(state)
    sessions = [e['data'] for e in records if e['kind']=='dev_session_finished']
    trials = [e['data'] for e in records if e['kind'] in ('run_finished','run_aborted')
              and e['data'].get('pool')=='dev']
    reviews = [e['data']['decision'] for e in records if e['kind']=='experience_reviewed']
    passed = [e['data']['version'] for e in records if e['kind']=='delivery_checked' and e['data']['outcome']=='passed']
    usage = [(r.get('usage') or {}) for r in sessions+trials]
    tokens = sum(u.get('total_tokens') or 0 for u in usage) if usage and all(
        u.get('total_tokens') is not None for u in usage) else 'NA'
    return [passed[-1] if passed else 'NA', round(sum(s['seconds'] for s in sessions)/60,1),
            len(trials),sum(u.get('requests',0) for u in usage),tokens,','.join(reviews) or '-']


def write(root):
    src = json.loads((root/'source.json').read_bytes()) if (root/'source.json').is_file() else {}
    origin = src.get('source','pending')
    title = '# HB34: transfer of developer experience'
    meta = [title,'',f'Source: {origin}. Note: {src.get("note",{}).get("version","NA")}.',
            'Ibex 1735 excluded before model use (replay failed). Source score uses the local adaptation.',
            'One paired development run per target, one attempt per exam cell plus invalid retries.',
            'Only the inherited developer receives the source note. This tests access, not adoption.','']
    table = [['Held-out domain','N','Original','Fresh','Inherited','Delta (pp)','W/T/L','Complete']]
    cases = [['dataset','id','original','fresh','inherited']]
    costs = [['Domain','Arm','Version','Dev min','Dev trials','Requests','Tokens','Note review']]
    complete = bool(src)
    for key, label in [(origin,'Source: '+origin),('rtl','VerilogEval'),('analog','CircuitRubric')]:
        state = root/key/'state'
        target = key in ('rtl','analog')
        names = ['baseline','r001','r002'] if target else ['baseline','delivered']
        try:
            data = events(state)
            rows, scores = summary(data,names)
            for arm,folder in ([('fresh','r001'),('inherited','r002')] if target else [('source',None)]):
                costs.append([label,arm,*cost(state/'rounds'/folder if folder else state)])
        except Exception as exc:
            meta.append(f'{key}: could not verify ledger ({type(exc).__name__}).')
            rows, scores = [], [None]*len(names)
        cases.extend([[key,*r]+([] if target else ['-']) for r in rows])
        n = len(rows)
        ok = n==(12 if target else 2) and None not in scores
        complete &= ok
        marks = [f'{v:g}/{n}' if v is not None else 'NA' for v in scores]
        if not target:
            marks.append('-')
        diff = wtl = '-'
        if ok:
            diff = f'{100*(scores[-1]-scores[-2])/n:+.1f}'
            changes = [r[-1]-r[-2] for r in rows]
            wtl = '/'.join(str(sum(1 for v in changes if (v>0)-(v<0)==s)) for s in (1,0,-1))
        table.append([label,n or 'NA',*marks,diff,wtl,'yes' if ok else 'no'])
    for dest, matrix in [('summary.csv',table),('cases.csv',cases),('costs.csv',costs)]:
        with (root/dest).open('w',newline='') as f:
            csv.writer(f).writerows(matrix)
    for matrix in (table,costs):
        for i,line in enumerate(matrix):
            meta.append('| '+' | '.join(map(str,line))+' |')
            if not i:
                meta.append('|'+'---|'*len(line))
        meta.append('')
    meta += ['Source: developed minus original. Targets: inherited minus fresh. W/T/L uses the same contrast.',
             'NA includes incomplete or missing scores. Inspect cases.csv; no zero imputation in this table.',
             'Per-arm time and costs cover development, not baseline/exam. One pair is exploratory.',
             'Failures: '+(', '.join(p.name for p in root.glob('*.error')) or 'none recorded')]
    tmp = root/'RESULTS.tmp'
    tmp.write_text('\n'.join(meta)+'\n')
    tmp.replace(root/'RESULTS.md')
    return complete


if __name__ == '__main__':
    write(Path(__file__).resolve().parent)
