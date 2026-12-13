# Python reference goldens

Source commit: `95c44cafdf4f83128b61f342cf30d8733acb0033`. Generated offline with the installed venv
interpreter; no database or network calls. Files retain exact stdout, including
the final newline. Outputs over 256 KiB retain SHA-256 of exact stdout instead.

Generation: copy a quoted snippet below to `/tmp/reference.py`, then run its
command from the repository root. The JSON argument array records exact argv.
Set `REFERENCE_PYTHON` to the absolute path of the reference checkout's
virtualenv interpreter. The command uses Ruby only to decode argv and launch the reference interpreter
with an isolated environment. Redirect stdout to the named golden (or pipe to
`shasum -a 256` for `.sha256`). No Go output is used to generate fixtures.

## command_text_classify_golden_test-1

```python
import json
from dataclasses import asdict
from app.review_profiles import ChangedFile,DiffSnapshot,classify
cases=[]
for text in ('İnstall x','ınstall x','ſecurity','toKen','security日本','日本auth','access\u3000control','hello\r\nworld','x'*65537):
 file=ChangedFile('notes.txt','M','100644','100644','old',text)
 cases.append((file,))
normal=ChangedFile('notes.txt','M','100644','100644','old','new')
cases += [(normal,)*4,(ChangedFile('notes.txt','R','100644','100644','old','new'),),(ChangedFile('notes.txt','M','100644','100755','old','new'),),(ChangedFile('.notes.txt','M','100644','100644','old','new'),),()]
out=[]
for files in cases:
 snapshots=tuple(DiffSnapshot('a'*40,'b'*40,'diff',1,1,files) for _ in range(2)) if files else ()
 out.append({'snapshots':[asdict(s) for s in snapshots],'assessment':classify(snapshots)})
print(json.dumps(out,ensure_ascii=True))
```

Arguments (JSON):

```json
null
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' null
```

## command_text_command_evidence_golden_test-1

```python
import json,sys
from app.review_profiles import has_command_evidence
print(json.dumps([has_command_evidence(json.loads(x)) for x in json.loads(sys.argv[1])]))
```

Arguments (JSON):

```json
["[\"{\\\"commands\\\":[{\\\"command\\\":\\\"x\\\",\\\"outcome\\\":\\\"ok\\\"}]}\",\"{\\\"commands\\\":[{\\\"command\\\":\\\"x\\\",\\\"outcome\\\":\\\"ok\\\"}],\\\"outcomes\\\":null}\",\"{\\\"commands\\\":[\\\"x\\\"],\\\"outcomes\\\":[\\\"ok\\\"]}\",\"{\\\"commands\\\":[\\\"\\\\u001c\\\"],\\\"outcomes\\\":[\\\"ok\\\"]}\",\"{\\\"commands\\\":[\\\"x\\\"],\\\"outcomes\\\":[\\\"\\\\u3000\\\"]}\",\"{\\\"commands\\\":[\\\"x\\\"],\\\"outcomes\\\":[]}\",\"{\\\"commands\\\":[1],\\\"outcomes\\\":[\\\"ok\\\"]}\",\"{\\\"commands\\\":[],\\\"outcomes\\\":[]}\",\"{\\\"commands\\\":[{\\\"command\\\":\\\"x\\\",\\\"outcome\\\":null}]}\"]"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"\[\\\"\{\\\\\\\"commands\\\\\\\":\[\{\\\\\\\"command\\\\\\\":\\\\\\\"x\\\\\\\",\\\\\\\"outcome\\\\\\\":\\\\\\\"ok\\\\\\\"\}\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\{\\\\\\\"command\\\\\\\":\\\\\\\"x\\\\\\\",\\\\\\\"outcome\\\\\\\":\\\\\\\"ok\\\\\\\"\}\],\\\\\\\"outcomes\\\\\\\":null\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\\\\\\\"x\\\\\\\"\],\\\\\\\"outcomes\\\\\\\":\[\\\\\\\"ok\\\\\\\"\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\\\\\\\"\\\\\\\\u001c\\\\\\\"\],\\\\\\\"outcomes\\\\\\\":\[\\\\\\\"ok\\\\\\\"\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\\\\\\\"x\\\\\\\"\],\\\\\\\"outcomes\\\\\\\":\[\\\\\\\"\\\\\\\\u3000\\\\\\\"\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\\\\\\\"x\\\\\\\"\],\\\\\\\"outcomes\\\\\\\":\[\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[1\],\\\\\\\"outcomes\\\\\\\":\[\\\\\\\"ok\\\\\\\"\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\],\\\\\\\"outcomes\\\\\\\":\[\]\}\\\",\\\"\{\\\\\\\"commands\\\\\\\":\[\{\\\\\\\"command\\\\\\\":\\\\\\\"x\\\\\\\",\\\\\\\"outcome\\\\\\\":null\}\]\}\\\"\]\"\]
```

## review_text_finding_hashes_golden_test-1

```python
import json,sys;from app.review_protocol import finding_candidate_id,finding_sha256
finding=json.loads(sys.argv[1]);print(json.dumps([finding_candidate_id(finding),finding_sha256(finding)]))
```

Arguments (JSON):

```json
["{\"contract\":\"Required fixture behavior\",\"description\":\"Concrete reachable failure\",\"evidence\":\"Observed fixture evidence\",\"id\":\"fixture\",\"location\":\"content:1\",\"severity\":\"HİGH\",\"title\":\"\\u001c\\u001d\\u001e\\u001f 　Straße ﬁle İ Σ　 \\u001f\\u001e\\u001d\\u001c\"}"]
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' \[\"\{\\\"contract\\\":\\\"Required\ fixture\ behavior\\\",\\\"description\\\":\\\"Concrete\ reachable\ failure\\\",\\\"evidence\\\":\\\"Observed\ fixture\ evidence\\\",\\\"id\\\":\\\"fixture\\\",\\\"location\\\":\\\"content:1\\\",\\\"severity\\\":\\\"H\İGH\\\",\\\"title\\\":\\\"\\\\u001c\\\\u001d\\\\u001e\\\\u001f\\ \　Stra\ße\ \ﬁle\ \İ\ \Σ\　\ \\\\\u001f\\\\u001e\\\\u001d\\\\u001c\\\"\}\"\]
```

## review_text_protocol_tables_golden_test-1

```python
import copy,json
from app.review_protocol import external_requirement,normalize_external_requirements,validate_manager_result,finding_candidate_id
from app.review_service import normalize_review_result,select_optional_lenses,validate_request,validate_optional_routing,SEVERITY_ORDER
from app.review_profiles import specification,validate_specification
cases=[]
def add(op,*args):
 args=copy.deepcopy(args)
 try:
  if op=='external': result=external_requirement(*args)
  elif op=='external-normalize': result=normalize_external_requirements(*args)
  elif op=='summary':
   import re
   summary=args[0].casefold(); result=any(w in summary for w in ('accepted','rejected','escalated')) and any(re.search(r'(?<![\w-])'+re.escape(x)+r'(?![\w-])',summary) for x in ('f1','sec-1'))
  elif op=='manager': result=validate_manager_result(args[0],args[1],allow_resolved_verification=args[2])
  elif op=='normalize': result=normalize_review_result(*args)
  elif op=='optional': result=select_optional_lenses(*args)
  elif op=='request': result=validate_request(*args)
  elif op=='specification': result=validate_specification(*args)
  elif op=='routing': result=validate_optional_routing(*args)
  elif op=='severity': result=SEVERITY_ORDER.get(args[0].lower(),0)
  cases.append(dict(op=op,args=args,result=result))
 except Exception as error: cases.append(dict(op=op,args=args,error=type(error).__name__))
texts=['PR CIの実行時間を確認','PR CI確認','確認: PR CI','日本PR CI results','required: PR CIの test results','required: PR CI test results','日本missing local tests for PR CI','émissing local tests for PR CI','missing local tests for PR CI','missingの local tests for PR CI','missing local testsの結果 for PR CI','PR CI٣','PR CI²','PR CI\u0301','PR\u00a0CI','PR CI\u3000results',"PR\u0027s CI",'PR’s own CI','pull request CI','CI timingの確認','CI_job durations','ſupervisor-owned','Supervisor veriﬁes','SUPERVISOR CHECKS','missing\nlocal tests for PR CI','PRのCIが失敗']
texts += ['Missing worktree filesystem checks for PR CI','required worktree filesy for PR CI','PR CI missing worktree fileの checks','required worktreeの filesystem checks for PR CI','missing worktree files for PR CI']
for cp in [0x0c5c,0x0cdc,0x323b0]:
 ch=chr(cp)
 texts += [ch+'missing local tests for PR CI','PR CI'+ch,'missing'+ch+' local tests for PR CI']
# Cover every finite dependency/PR-CI alternative and bounded shorter matches.
for dependency in ['local test','local tests','unit test','unit tests','test file','test files','test result','test results','test evidence','worktree','worktree file','worktree files','hash','hashes','sha256 hash','sha256 hashes','sha-256 hash','sha-256 hashes']:
 for suffix in ['', 'y', 'の', '\u0301']:
  texts += ['missing '+dependency+suffix+' for PR CI', 'PR CI required '+dependency+suffix]
for producer in ['pr','pull request']:
 for possessive in ['', "'s", '’s']:
  for own in ['', 'own ']:
   texts += [producer+possessive+' '+own+'ci']
for text in texts:
 add('external',text)
 add('external-normalize',dict(status='blocked',blocker_kind='verification',must_fix=[],optional=[],verification=[text],unverifiable_external=[],dispositions=[],summary='Evidence gap'))
for text in ['accepted f1','accepted xf1','accepted 本f1','accepted ٣f1','accepted f1の','accepted -f1','accepted f1-','accepted f1_','accepted f1\u0301','accepted (f1)','accepted sec-1','accepted sec-10','accepted \u0c5cf1','accepted f1\u0cdc','accepted \U000323b0sec-1']:add('summary',text)
for severity in ['low','medium','high','critical','HİGH','HIGH','unknown']:add('severity',severity)
finding=dict(id='f1',title='Straße ﬁle İ Σ',description='description',location='file:1',severity='medium',evidence='evidence',contract='contract')
candidate=dict(candidate_id=finding_candidate_id(finding),source_lenses=['requirements'],source_categories=['must_fix'],finding=finding)
disposition=dict(candidate_id=candidate['candidate_id'],source_lenses=['requirements'],disposition='accepted_must_fix',reason='Concrete reason',result_finding_index=0)
manager=dict(status='fix_required',must_fix=[finding],optional=[],verification=[],unverifiable_external=[],summary='One defect',blocker_kind=None,protocol='serial-manager-dispositions/v2',triage_owner='serial_manager',dispositions=[disposition])
add('manager',manager,[candidate],False)
for key in manager:
 d=copy.deepcopy(manager);del d[key];add('manager',d,[candidate],False)
for changes in [dict(status='clean'),dict(protocol='wrong'),dict(dispositions=[]),dict(summary='accepted f1'),dict(verification=['same','same']),dict(dispositions=[disposition,disposition])]:
 d={**manager,**changes};add('manager',d,[candidate],False)
for key,value in [('candidate_id','sha256:'+'g'*64),('source_lenses',['requirements','requirements']),('source_lenses',['security']),('disposition','unsupported'),('result_finding_index',True),('result_finding_index',-1),('result_finding_index',1),('reason',' ')]:
 d=copy.deepcopy(manager);d['dispositions'][0][key]=value;add('manager',d,[candidate],False)
other={**finding,'id':'sec-1','title':'Another finding'};other_candidate={**candidate,'candidate_id':finding_candidate_id(other),'finding':other};escalated={**disposition,'candidate_id':other_candidate['candidate_id'],'disposition':'escalated','result_finding_index':None}
blocked={**manager,'status':'blocked','blocker_kind':'verification','verification':['Run local tests'],'dispositions':[disposition,escalated]}
add('manager',blocked,[candidate,other_candidate],False)
resolved=validate_manager_result(blocked,[candidate,other_candidate]);add('manager',resolved,[candidate,other_candidate],False);add('manager',resolved,[candidate,other_candidate],True)
for severity in ['low','high','HİGH',1]:
 d=copy.deepcopy(manager);d['must_fix'].append({**finding,'id':'second','severity':severity});d['verification']=['check','check'];add('normalize',{},d)
for key in ['must_fix','optional','status','verification']:
 d=copy.deepcopy(manager);del d[key];add('normalize',{},d)
standard=specification('standard/v1');light=specification('lightweight/v1')
for p in [standard,light]:
 add('specification',p)
 for key in p:
  d=copy.deepcopy(p);del d[key];add('specification',d)
 for value in [True,-1,1.0]:add('specification',{**p,'optional_cap':value})
 d=copy.deepcopy(p);d['manager']=['codex','gpt-astra','low'];add('specification',d)
request=dict(contract='AC',verification='Tests',diff='diff',lenses=['requirements','correctness','security','resilience','reuse','concurrency'],optional_lenses=dict(resilience=dict(criterion='contract_evidence',evidence=' concrete '),reuse=dict(criterion='floor_confirmation',evidence='concrete'),concurrency=dict(criterion='manager_high_risk',evidence='concrete')),dropped_lenses={})
add('request',request)
for key in request:
 d=copy.deepcopy(request);del d[key];add('request',d)
for key,value in [('lenses',['requirements','security','correctness']),('contract','\u001c'),('prior_decisions',{}),('optional_lenses',{}),('review_profile',light)]:add('request',{**request,key:value})
for has_finding in (False,True):
 for launch in (False,True):
  for routing in [None,dict(concurrency=dict(launch=launch,reason='confirmed mechanism'))]:add('optional',request,dict(requirements=dict(must_fix=[finding] if has_finding else [])),routing)
route=dict(decisions=[dict(lens='concurrency',launch=True,reason=' concrete ')])
add('routing',route,['concurrency']);add('routing',route,[]);add('routing',dict(decisions=[]),['concurrency']);add('routing',dict(decisions=[route['decisions'][0]]*2),['concurrency'])
for key,value in [('launch',1),('reason',' '),('lens',1)]:add('routing',dict(decisions=[{**route['decisions'][0],key:value}]),['concurrency'])
print(json.dumps(cases,ensure_ascii=False))
```

Arguments (JSON):

```json
null
```

```sh
rtk proxy ruby -rjson -e 'args = JSON.parse(ARGV.fetch(0) == "null" ? "[]" : ARGV.fetch(0)); exec({"PATH"=>"/usr/bin:/bin", "HOME"=>"/tmp"}, ENV.fetch("REFERENCE_PYTHON"), "-B", "/tmp/reference.py", *args, unsetenv_others: true)' null
```
