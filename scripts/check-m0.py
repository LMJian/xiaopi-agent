#!/usr/bin/env python3
"""Real local PG + OS processes. Only the external LLM is deterministic.
No shared database, GUI, Docker daemon, company network, or real side effect.
"""
import argparse,base64,json,os,pathlib,secrets,signal,socket,subprocess,sys,tempfile,time,urllib.request,urllib.error
repo=pathlib.Path(__file__).resolve().parents[1]
p=argparse.ArgumentParser();p.add_argument('--source',default='server');args=p.parse_args()
source=pathlib.Path(args.source).resolve(); original_repo=pathlib.Path(os.environ.get('PERSONAL_AGENT_REPO',os.getcwd()))
env=os.environ.copy()
for name in ('HTTP_PROXY','HTTPS_PROXY','ALL_PROXY','http_proxy','https_proxy','all_proxy'):env.pop(name,None)
env['TZ']='GMT'
env.update(GOPROXY='https://proxy.golang.org|https://goproxy.cn|direct',GOSUMDB='sum.golang.org',GOPRIVATE='none',GONOPROXY='none',GONOSUMDB='none')
pg=pathlib.Path(env.get('PG_BIN','/opt/homebrew/opt/postgresql@17/bin'))
if not (pg/'initdb').exists():
 pg=original_repo/'.tools/pg-bottles/postgresql@17/17.12/bin'
 env['DYLD_LIBRARY_PATH']=str(original_repo/'.tools/pg-libs')+':/opt/homebrew/opt/icu4c@79/lib:/opt/homebrew/opt/zstd/lib:/opt/homebrew/opt/gettext/lib'
if not (pg/'initdb').exists():raise SystemExit('Install PostgreSQL 17 or set PG_BIN; test was NOT executed')
def command(argv,**kwargs):
 if len(argv)>1 and pathlib.Path(str(argv[0])).name=="recovery" and str(argv[1])=="resume":observed["resume_attempts"]=observed.get("resume_attempts",0)+1
 r=subprocess.run([str(x) for x in argv],env=env,capture_output=True,text=True,timeout=kwargs.pop('timeout',120),**kwargs)
 if r.returncode:raise AssertionError('command failed: '+str(argv[0])+'\n'+r.stdout[-2000:]+'\n'+r.stderr[-2000:])
 return r.stdout.strip()
def freeport():
 with socket.socket() as s:s.bind(('127.0.0.1',0));return s.getsockname()[1]
def get(url):
 try:
  with urllib.request.urlopen(url,timeout=2) as r:return r.status,json.load(r)
 except urllib.error.HTTPError as e:return e.code,json.load(e)
def wait_for(fn,timeout=15):
 end=time.monotonic()+timeout
 while time.monotonic()<end:
  try:
   val=fn()
   if val:return val
  except (OSError,ValueError,urllib.error.URLError):pass
  time.sleep(.1)
 raise AssertionError('bounded readiness timeout')
started=time.monotonic();observed={};postgres=None;service=None
with tempfile.TemporaryDirectory(prefix='personal-agent-m0-') as tmp:
 t=pathlib.Path(tmp);pw=t/'pg-password';pw.write_text(secrets.token_urlsafe(24));pw.chmod(0o600)
 env['PGPASSWORD']=pw.read_text();port=freeport();httpport=freeport()
 env['APP_DATA_KEY']=base64.b64encode(secrets.token_bytes(32)).decode();env['HTTP_ADDR']=f'127.0.0.1:{httpport}'
 admin=f'postgres://agent_test:{env["PGPASSWORD"]}@127.0.0.1:{port}/postgres?sslmode=disable'
 runtime=f'postgres://agent_runtime:{env["PGPASSWORD"]}@127.0.0.1:{port}/postgres?sslmode=disable'
 env['DATABASE_URL']=runtime
 share=next(pg.parent.glob('share/**/postgres.bki'),None)
 if share:share=share.parent
 init=[pg/'initdb','-D',t/'pg','-U','agent_test','--auth-local=trust','--auth-host=scram-sha-256','--pwfile',pw,'--no-locale','--encoding=UTF8']
 if share and share.exists():init+=['-L',share]
 command(init)
 log=(t/'postgres.log').open('w+')
 postgres=subprocess.Popen([str(pg/'postgres'),'-D',str(t/'pg'),'-h','127.0.0.1','-p',str(port),'-k',str(t)],env=env,stdout=log,stderr=log)
 def sql(statement):return command([pg/'psql',admin,'-X','-A','-t','-v','ON_ERROR_STOP=1','-c',statement])
 try:
  wait_for(lambda: subprocess.run([str(pg/'pg_isready'),'-h','127.0.0.1','-p',str(port)],env=env,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL).returncode==0)
  sql("CREATE ROLE agent_runtime LOGIN PASSWORD '"+env['PGPASSWORD']+"'; GRANT CONNECT ON DATABASE postgres TO agent_runtime;")
  binary=t/'personal-agent';probe=t/'recovery'
  command(['go','-C',source,'build','-o',binary,'./cmd/personal-agent'],timeout=240)
  command(['go','-C',source,'build','-o',probe,'./experiments/recovery'],timeout=240)
  # Readiness uses disposable signing configuration and makes no Apple authentication requests.
  apple_key=t/'readiness-only-apple-key.p8'
  command(['openssl','genpkey','-algorithm','EC','-pkeyopt','ec_paramgen_curve:P-256',
           '-pkeyopt','ec_param_enc:named_curve','-out',apple_key])
  apple_key.chmod(0o600)
  env.update(APPLE_TEAM_ID='SYNTHETIC1',APPLE_KEY_ID='SYNTHETIC2',
             APPLE_CLIENT_ID='app.personalagent.ios.bp5264ss8h',APPLE_PRIVATE_KEY_FILE=str(apple_key))
  api_log=(t/'service.log').open('w+')
  service=subprocess.Popen([str(binary),'serve'],env=env,stdout=api_log,stderr=api_log)
  wait_for(lambda:get('http://'+env['HTTP_ADDR']+'/healthz')[0]==200)
  assert get('http://'+env['HTTP_ADDR']+'/readyz')[0]==503,'empty DB incorrectly ready'
  observed['empty_schema_ready_status']=503
  saved=env['DATABASE_URL'];env['DATABASE_URL']=admin
  command([binary,'migrate']);command([binary,'migrate']);env['DATABASE_URL']=saved
  expected_migrations=sorted(path.name for path in (source/'internal/store/migrations').glob('*.sql'))
  assert expected_migrations and sql('SELECT name FROM schema_migrations ORDER BY name').splitlines()==expected_migrations,'migration repeated'
  assert sql("SELECT string_agg(column_name,',' ORDER BY column_name) FROM information_schema.columns WHERE table_schema='public' AND table_name='users'") == 'active,created_at,email,id,version','unexpected clean-install user schema'
  assert sql("SELECT to_regclass('public.apple_identities')::text") == 'apple_identities','Apple identity table missing'
  checksum=sql("SELECT checksum FROM schema_migrations WHERE name='001_checkpoints.sql'")
  sql("UPDATE schema_migrations SET checksum='intentional-test-mismatch' WHERE name='001_checkpoints.sql'")
  rejected=subprocess.run([str(binary),'migrate'],env={**env,'DATABASE_URL':admin},capture_output=True,text=True,timeout=10)
  assert rejected.returncode!=0 and 'migration checksum changed' in rejected.stderr,'changed migration accepted'
  assert sql("SELECT count(*) FROM information_schema.tables WHERE table_name='checkpoints'")=='1','checksum failure damaged completed migration'
  sql("UPDATE schema_migrations SET checksum='"+checksum+"' WHERE name='001_checkpoints.sql'")
  observed['migration_drift_rejected']=True
  sql('GRANT USAGE ON SCHEMA public TO agent_runtime; GRANT SELECT ON schema_migrations TO agent_runtime; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO agent_runtime;')
  wait_for(lambda:get('http://'+env['HTTP_ADDR']+'/readyz')[0]==200)
  # Experiment-only ledger is deliberately outside product migrations.
  sql("CREATE TABLE recovery_experiment(run_id text PRIMARY KEY,state text NOT NULL,interrupt_id text NOT NULL DEFAULT '',answer text NOT NULL DEFAULT '',tool_calls integer NOT NULL DEFAULT 0); GRANT SELECT,INSERT,UPDATE ON recovery_experiment TO agent_runtime;")
  a=json.loads(command([probe,'start','restart-case']))
  assert a['state']=='interrupted'
  assert sql("SELECT tool_calls FROM recovery_experiment WHERE run_id='restart-case'")=='0'
  cp_bytes=int(sql("SELECT sum(octet_length(encrypted_payload)) FROM checkpoints WHERE run_id='restart-case'"))
  assert 0<cp_bytes<=65536,'unexpected checkpoint size'
  b=json.loads(command([probe,'resume','restart-case']))
  assert b['state']=='completed' and b['answer']=='Recovery completed: stretch' and b['tool_calls']==1
  assert a['pid']!=b['pid'],'not a fresh OS process'
  again=json.loads(command([probe,'resume','restart-case']))
  assert again['replayed'] and again['tool_calls']==1,'duplicate resume reran tool'
  observed.update(start_pid=a['pid'],resume_pid=b['pid'],result=b['answer'],tool_calls=1,duplicate_resume_tool_calls=again['tool_calls'],checkpoint_bytes=cp_bytes)
  env['TEST_DATABASE_URL']=runtime
  command(['go','-C',source,'test','-race','./internal/checkpoint','./internal/config','./internal/contracts','./internal/auth','./internal/agent','./internal/jobs','./internal/app','./internal/store','./experiments/recovery'],timeout=240)
  observed['tenant_key_integrity_and_config_tests']='passed'
  badenv=env.copy();badenv['APP_DATA_KEY']=''
  bad=subprocess.run([str(binary),'serve'],env=badenv,capture_output=True,text=True,timeout=5)
  assert bad.returncode!=0 and 'APP_DATA_KEY' in bad.stderr,'missing key accepted'
  for _ in range(10):assert get('http://'+env['HTTP_ADDR']+'/healthz')[0]==200
  service.terminate();assert service.wait(timeout=10)==0;service=None
  # Start the same executable again; data remains available and no extra business service is needed.
  service=subprocess.Popen([str(binary),'serve'],env=env,stdout=api_log,stderr=api_log)
  wait_for(lambda:get('http://'+env['HTTP_ADDR']+'/readyz')[0]==200)
  postgres.send_signal(signal.SIGINT);postgres.wait(timeout=10);postgres=None
  assert get('http://'+env['HTTP_ADDR']+'/readyz')[0]==503
  assert get('http://'+env['HTTP_ADDR']+'/healthz')[0]==200
  observed['database_down_ready_status']=503
  service.terminate();assert service.wait(timeout=10)==0;service=None
 finally:
  for proc in (service,postgres):
   if proc and proc.poll() is None:
    proc.terminate()
    try:proc.wait(timeout=10)
    except subprocess.TimeoutExpired:proc.kill();proc.wait()
  log.close()
observed['elapsed_seconds']=round(time.monotonic()-started,3)
output=pathlib.Path(os.environ.get('M0_RESULTS_FILE',str(original_repo/'.artifacts/current/m0-results.json')));output.parent.mkdir(parents=True,exist_ok=True);output.write_text(json.dumps(observed,indent=2)+'\n')
if os.environ.get('HARNESS_METRICS_FILE'):
 metrics={'workload':{'checkpoints':1,'resume_attempts':2,'health_requests':10},'measurements':{
 'checkpoint.bytes':{'value':observed['checkpoint_bytes'],'unit':'bytes/checkpoint'},
 'tool.calls':{'value':observed['tool_calls'],'unit':'calls/logical-operation'},
 'duplicate.tool_calls':{'value':observed['duplicate_resume_tool_calls']-1,'unit':'calls/duplicate'},
 'suite.seconds':{'value':observed['elapsed_seconds'],'unit':'seconds'},
 'resume.attempts':{'value':observed['resume_attempts'],'unit':'attempts/logical-operation'},
 }}
 pathlib.Path(os.environ['HARNESS_METRICS_FILE']).write_text(json.dumps(metrics))
print(json.dumps(observed))
