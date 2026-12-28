"""Frozen Stage 1.5 schedule / audit / analysis. No Docker, network or model calls."""
import collections, csv, hashlib, json, math, random, statistics, sys, tomllib
from pathlib import Path

HERE = Path(__file__).resolve().parent
SCHEDULE = HERE/'stage15-pairs.csv'
ARMS = {'DSH':('1a','2a'), 'Claude':('1c','3a')}
HASH = {'1a':'dabd6037dc1fcbe','2a':'cbfb1d28b10e511','1c':'df9e936a1456bb8','3a':'4bc0104fc8f2a9e'}
MODEL='deepseek-v4-1-flash-261017'

def require(cond, why):
    if not cond: raise SystemExit('STOP: '+str(why))

def plan():
    raw=Path('src/harness_builder/tasksets/cvdp-agentic-oss.toml').read_bytes()
    require(hashlib.sha256(raw).hexdigest()=='aa641b4b60fa0e5402e657f4943243135983ec14d7b93accd37a196a168cc8be','split hash')
    data=tomllib.loads(raw.decode()); tasks=sorted(data['sets']['exam']); groups=data['groups']
    require(len(tasks)==len(set(tasks))==68 and not set(tasks).intersection(data['sets']['practice']),'split')
    require(len({groups[t] for t in tasks})==47,'IP families')
    rows=[]
    for rep in (1,2,3):
        for pool,(a,b) in ARMS.items():
            rng=random.Random('20261228/%d/%s'%(rep,pool)); order=tasks[:]; rng.shuffle(order)
            first=[a]*34+[b]*34; rng.shuffle(first)
            for i,(t,x) in enumerate(zip(order,first),1):
                rows.append(dict(pair_id=f'R{rep}-{pool}-{i:02}',round=str(rep),pool=pool,position=str(i),task=t,ip=groups[t],first=x,second=b if x==a else a))
    return rows

def validate_schedule():
    with SCHEDULE.open(encoding='utf-8-sig',newline='') as f: rows=list(csv.DictReader(f))
    require(rows==plan(),'schedule changed; use the original file and Python 3.12')
    print('408 pairs; 816 slots; 68 tasks; 47 families. schedule sha256:',hashlib.sha256(SCHEDULE.read_bytes()).hexdigest())
    return rows

def old():
    out={}
    for a in HASH:
        path=Path('docs/experiment_archive/server_analysis_bundle/hb_cvdp_s1/experiments')/a/'exam-state/ledger_events.jsonl'
        ev=[json.loads(line) for line in path.read_text().splitlines()]; runs={z['data']['run']:z['data'] for z in ev if z['kind']=='run_finished'}
        for z in ev:
            r=z.get('data',{})
            if z['kind']!='baseline_run' or r['attempt']!=1:continue
            run=runs[r['run']]; key=(a,r['task'],str(r['repeat']))
            require(key not in out and run['harness_hash']==HASH[a] and run['task']==r['task'] and run['invalid']['verdict']==r['invalid'],key)
            out[key]=int(r['invalid']=='valid' and run['score']==1)
    return out

def read_results(rows,path):
    schedule={r['pair_id']:r for r in rows}; seen={}; scores={}; ids=set(); stamps=collections.defaultdict(dict); identity={}; counts=collections.Counter()
    for line in Path(path).read_text().splitlines():
        z=json.loads(line); p=z['pair_id']; a=z['arm']; r=schedule[p]; k=(a,r['task'],r['round'])
        require(a in ARMS[r['pool']] and z['task']==r['task'] and k not in scores and z['run_uid'] not in ids and z['attempt']==1,k)
        ids.add(z['run_uid']); h=z['harness_hash']; require(h.startswith(HASH[a]) and len(h)==64 and h==identity.setdefault(a,h),k)
        require(z['agent_seconds']==600 and z['effort']=='max' and z['plan_schema']==2 and z['infra_ok'] is True,k)
        require(z['verdict'] in ('valid','invalid') and z['score'] in (0,1,None) and (z['score'] is not None or z['verdict']=='invalid'),k)
        require(z['model']==MODEL or (z['model'] is None and z['successful_responses']==0 and z['verdict']=='invalid'),k)
        require(0<=z['errors']<=z['admitted'] and 0<=z['successful_responses']<=z['admitted'],k)
        if z['verdict']=='valid': require(z['successful_responses']>0,k)
        counts[a,'invalid']+=int(z['verdict']=='invalid'); counts[a,'errors']+=z['errors']; counts[a,'admitted']+=z['admitted']
        stamps[p][a]=float(z['started_unix']); seen[p,a]=float(z['finished_unix']); require(0<stamps[p][a]<seen[p,a]<math.inf,k)
        scores[k]=int(z['verdict']=='valid' and z['score']==1)
    require(len(scores)==816,'incomplete: %d/816'%len(scores))
    last=collections.defaultdict(float); barrier=0; late=collections.Counter()
    for r in rows:
        p=r['pair_id']; t=list(stamps[p].values()); require(len(t)==2 and max(t)-min(t)<=30,p+' start skew')
        late[r['pool']]+=int(max(t)-min(t)>5)
        require(late[r['pool']]<=10,'too many skewed starts')
        if r['position']=='1' and r['pool']=='DSH': barrier=max(last.values(),default=0)
        require(min(t)>=max(barrier,last[r['pool']]),p+' overlap or broken round barrier')
        last[r['pool']]=max(seen[p,a] for a in stamps[p])
    print('start gap >5s:', dict(late))
    for a in HASH:print(a,'invalid, errors, admitted:',*[counts[a,k] for k in ('invalid','errors','admitted')])
    return scores

def analyze(rows, scores):
    require(len(scores)==816,'wrong denominator')
    for pool,(a,b) in ARMS.items():
        gs=collections.defaultdict(list); wins=losses=sa=sb=0
        for r in rows:
            if r['pool']!=pool:continue
            x,y=[scores[arm,r['task'],r['round']] for arm in (a,b)];sa+=x;sb+=y;wins+=y>x;losses+=x>y;gs[r['ip']].append(y-x)
        clusters=[(sum(gs[g]),len(gs[g])) for g in sorted(gs)];rng=random.Random(20261228); dist=[]
        for _ in range(20000):
            sample=rng.choices(clusters,k=len(clusters)); dist.append(100*sum(s for s,n in sample)/sum(n for s,n in sample))
        dist.sort();lo,hi=dist[249],dist[19750]
        label='positive' if lo>0 else 'negative' if hi<0 else 'inconclusive'
        print(pool,a,sa,'/204',b,sb,'/204','wins/losses/ties',wins,losses,204-wins-losses,'delta pp %.3f, interval [%.3f, %.3f]'%(100*(sb-sa)/204,lo,hi),label)

if __name__=='__main__':
    op=sys.argv[1:]
    if op==['make']:
        rows=plan()
        with SCHEDULE.open('x',encoding='utf-8',newline='') as f:
            w=csv.DictWriter(f,fieldnames=list(rows[0]),lineterminator='\n');w.writeheader();w.writerows(rows)
    rows=validate_schedule()
    if op==['historical']:
        print('OLD unpaired ledger rehearsal ONLY. Not confirmatory evidence.');analyze(rows,old())
    elif len(op)==2 and op[0]=='analyze':analyze(rows,read_results(rows,op[1]))
    elif op not in [['make'],['check']]:raise SystemExit('check | historical | analyze FIRST.jsonl')
