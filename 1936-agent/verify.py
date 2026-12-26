"""Offline checks for design fixtures, not a production validator."""
from pathlib import Path
import json
from jsonschema import Draft202012Validator
from datetime import datetime, timedelta
from copy import deepcopy
root=Path(__file__).parent
def read(p):return json.loads((root/(p+'.json')).read_text())
for path in (root/'schemas').glob('*.json'):
    Draft202012Validator.check_schema(json.loads(path.read_text()))
def validate(name,x):
    Draft202012Validator(read('schemas/'+name)).validate(x)
def check_battle(data,available,ids):
    validate('battle',data)
    assert set(data['refs'])<=ids
    assert {s['side'] for s in data['sides']}=={'A','B'}
    for row in data['sides']+data['changes']+data['damage']:
        assert set(row['refs'])<=ids
    for side in data['sides']:
        if not side['refs']:
            assert data['outcome']=='insufficient' and not any(side[k] for k in ['losses','achieved','failed','breakthroughs'])
        totals={}
        for loss in side['losses']:
            assert set(loss['refs'])<=ids
            k=loss['pool']
            assert available[k][0]==side['side'] and available[k][1]==loss['unit']
            lo,hi=loss['min'],loss['max']
            assert (lo is None)==(hi is None)
            if lo is None:continue
            assert lo<=hi
            totals[k]=totals.get(k,0)+hi
            assert totals[k]<=available[k][2]
for name in ['npc_plan','npc_select','npc_write','answer','extract','review','battle']:
    assert (root/'prompts'/(name+'.system.txt')).is_file()
    inp=read('examples/'+name+'.input')
    out=read('examples/'+name+'.output')
    validate(name,out)
    assert json.loads((root/'prompts/input.user.tmpl').read_text().replace('{{json .Input}}',json.dumps(inp)))==dict(input=inp)
    if name=='extract':
        for row in out['effects']:assert row['quote'] in inp['source']['text']
    if name=='npc_write':
        assert 'S1' not in json.dumps([inp,out]) and 'restricted' not in inp
report=read('examples/battle.output')
def test(r):
    check_battle(r,{'A1':('A','people',200),'B1':('B','people',100)},set('T8 T9 G7 E101.1 E90.1'.split()))
test(report)
for bad in ('excess','same','refs','range','null','duplicate'):
    r=deepcopy(report)
    loss=r['sides'][0]['losses'][0]
    if bad=='excess':loss['max']=201
    if bad=='same':r['sides'][1]['side']='A'
    if bad=='refs':loss['refs']=['unknown']
    if bad=='range':loss['min']=1
    if bad=='null':loss['min']=None
    if bad=='duplicate':
        loss['max']=150
        r['sides'][0]['losses'].append(loss)
    try:test(r)
    except AssertionError:continue
    raise RuntimeError(bad)
slots=[(datetime(2026,12,26,h)+timedelta(minutes=5*i)).strftime('%H:%M') for h in [11,19] for i in range(13)]
assert len(set(slots))==26 and slots[12]=='12:00' and slots[-1]=='20:00'
print('Schemas OK. Seven stage examples OK. Six invalid battle cases rejected. Schedule OK.')

assets=read('examples/battle_assets.output')
check_battle(assets,{'A2-machines':('A','vehicles',10),'A2-people':('A','people',100),'B2-people':('B','people',120)},set('T20 T21 E11.1 N1'.split()))
assert {(r['owner'],r['asset'],r['state']) for r in assets['damage']}=={('A','F','damaged'),('B','Z','disabled')}
assert not assets['changes'] and assets['sides'][0]['breakthroughs']
import re
doc=(root/'1936-agent-task.md').read_text()
rows=re.findall(r'^\| [^|]+ \| ([A-Z]{2}) \| (\d\d:\d\d) \| (\d\d:\d\d) \|$', doc, re.M)
assert [c[0] for c in rows]=='ES PT PL CN AU CA BR AR NL BE TR IR MX'.split()
assert [c[1] for c in rows]+[c[2] for c in rows]==slots
assert len(re.findall(r'^\| \d\d \|',doc,re.M))==28
assert all(x in doc for x in ['/check GB DE','/resolve','/note B17','/secret DE GB','/bind_events'])
for p in (root/'prompts').glob('*.system.txt'):
    assert all(line in doc for line in p.read_text().splitlines() if line)
print('Telegram commands, 13 countries, 28 acceptance entries, prompt copies and asset fixture OK.')
assert len(re.findall(r'^\| T\d\d \|',doc,re.M))==10
routes=re.findall(r'^\| ((?:game|ai)\.v1\.[a-z.]+) \| (JetStream|Core) \|',doc,re.M)
assert len(routes)==18 and len(set(k for k,_ in routes))==18
assert {k for k,t in routes if t=='JetStream'}=={'ai.v1.jobs.'+x for x in ['npc','battle','answer','extract']}|{'ai.v1.results.extract','ai.v1.results.npc'}
assert ('game.v1.battle.deliver','Core') in routes
assert 'lease_token' not in doc and 'engine.proto' not in doc
print('18 NATS subjects and 10 transport acceptance entries OK.')
