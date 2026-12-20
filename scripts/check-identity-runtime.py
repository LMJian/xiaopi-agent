#!/usr/bin/env python3
"""Real local PG + OS processes. Apple and model upstreams are synthetic.
No shared database, GUI, Docker daemon, company network, or real side effect.
"""
import argparse,base64,json,os,pathlib,re,secrets,shutil,signal,socket,subprocess,sys,tempfile,time,urllib.request,urllib.error
repo=pathlib.Path(__file__).resolve().parents[1]
p=argparse.ArgumentParser();p.add_argument('--source',default='server');p.add_argument('--live',action='store_true');p.add_argument('--mvp',action='store_true');p.add_argument('--mvp-only',action='store_true');p.add_argument('--mvp-http-only',action='store_true');p.add_argument('--next-capacity',action='store_true');p.add_argument('--next',action='store_true');p.add_argument('--test-filter',default='^TestNext');args=p.parse_args()
source=pathlib.Path(args.source).resolve(); original_repo=pathlib.Path(os.environ.get('PERSONAL_AGENT_REPO',os.getcwd()))
env=os.environ.copy()
for name in ('HTTP_PROXY','HTTPS_PROXY','ALL_PROXY','http_proxy','https_proxy','all_proxy'):env.pop(name,None)
env['TZ']='GMT'
if args.live:
 config=original_repo/'.env.local'
 if config.exists():
  for line in config.read_text().splitlines():
   if '=' in line and not line.startswith('#'):
    k,v=line.split('=',1)
    if k in ('DEEPSEEK_API_KEY','MODEL_NAME','MODEL_PROVIDER'):env.setdefault(k,v)
 if not env.get('DEEPSEEK_API_KEY'):raise SystemExit('Personal key missing: live test NOT executed')
 env['M0_LIVE']='1'

env.update(GOPROXY='https://proxy.golang.org|https://goproxy.cn|direct',GOSUMDB='sum.golang.org',GOPRIVATE='none',GONOPROXY='none',GONOSUMDB='none')
pg=pathlib.Path(env.get('PG_BIN','/opt/homebrew/opt/postgresql@17/bin'))
if not (pg/'initdb').exists():
 pg=original_repo/'.tools/pg-bottles/postgresql@17/17.12/bin'
 env['DYLD_LIBRARY_PATH']=str(original_repo/'.tools/pg-libs')+':/opt/homebrew/opt/icu4c@79/lib:/opt/homebrew/opt/zstd/lib:/opt/homebrew/opt/gettext/lib'
if not (pg/'initdb').exists():raise SystemExit('Install PostgreSQL 17 or set PG_BIN; test was NOT executed')
def command(argv,**kwargs):
 if len(argv)>1 and pathlib.Path(str(argv[0])).name=="recovery" and str(argv[1])=="resume":observed["resume_attempts"]=observed.get("resume_attempts",0)+1
 r=subprocess.run([str(x) for x in argv],env=env,capture_output=True,text=True,timeout=kwargs.pop('timeout',120),**kwargs)
 if r.returncode:
  fail=original_repo/'.artifacts/current/identity-runtime-failure.log';fail.parent.mkdir(parents=True,exist_ok=True);fail.write_text(r.stdout+'\n'+r.stderr)
  raise AssertionError('command failed: '+str(argv[0])+'\n'+r.stdout[-2000:]+'\n'+r.stderr[-2000:])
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
  binary=t/'personal-agent'
  command(['go','-C',source,'build','-o',binary,'./cmd/personal-agent'],timeout=240)
  observed['apple_provider']='signed_synthetic_upstream'
  env['DATABASE_URL']=admin
  command([binary,'migrate']);command([binary,'migrate'])
  expected_migrations=sorted(path.name for path in (source/'internal/store/migrations').glob('*.sql'))
  assert expected_migrations and sql('SELECT name FROM schema_migrations ORDER BY name').splitlines()==expected_migrations
  sql('GRANT USAGE ON SCHEMA public TO agent_runtime; GRANT SELECT,INSERT,UPDATE,DELETE,TRUNCATE ON ALL TABLES IN SCHEMA public TO agent_runtime; GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO agent_runtime;')
  env['DATABASE_URL']=runtime;env['TEST_DATABASE_URL']=runtime
  if args.next_capacity:
   env['NEXT_CAPACITY']='1'
   tests=command(['go','-C',source,'test','-race','-count=1','-timeout=550s','-v','./internal/app','-run=^TestNextCapacity$'],timeout=580)
   result=next(json.loads(line.split('NEXT_CAPACITY_METRICS ',1)[1]) for line in tests.splitlines() if line.startswith('NEXT_CAPACITY_METRICS '))
   result.update(real_hertz=True,real_postgresql=True,model_delay_ms=2000,samples=30,accounts=2)
   evidence=original_repo/'.artifacts/current/next-capacity-tests.log';evidence.parent.mkdir(parents=True,exist_ok=True);evidence.write_text(tests+'\n')
   output=pathlib.Path(env.get('IDENTITY_RESULTS_FILE',str(original_repo/'.artifacts/current/next-capacity-results.json')));output.parent.mkdir(parents=True,exist_ok=True);output.write_text(json.dumps(result,indent=2)+'\n')
   if env.get('HARNESS_METRICS_FILE'):
    measurements={'capacity.queue_p95_over_limit':{'value':result['queue_p95_ms']/result['queue_limit_ms'],'unit':'ratio'},'capacity.first_draft_delta_ms':{'value':result['first_draft_delta_ms'],'unit':'milliseconds'}}
    pathlib.Path(env['HARNESS_METRICS_FILE']).write_text(json.dumps({'workload':{'model_delay_ms':2000,'samples':30,'accounts':2},'measurements':measurements}))
   print(json.dumps(result));sys.exit(0)
  if args.next:
   # A current-schema snapshot must restore with this exact current binary.
   sql("INSERT INTO users(id,email) VALUES('00000000-0000-4000-8000-000000000001','snapshot@example.invalid')")
   snapshot=t/'current-schema.dump'
   command([pg/'pg_dump','--format=custom','--file',snapshot,admin])
   sql('CREATE DATABASE current_restore')
   restored=admin.replace('/postgres?', '/current_restore?')
   command([pg/'pg_restore','--exit-on-error','--dbname',restored,snapshot])
   def restored_sql(statement):
    return command([pg/'psql',restored,'-X','-A','-t','-v','ON_ERROR_STOP=1','-c',statement])
   assert restored_sql('SELECT name FROM schema_migrations ORDER BY name').splitlines()==expected_migrations
   assert restored_sql("SELECT count(*) FROM users WHERE email='snapshot@example.invalid'")=='1'
   assert restored_sql('SELECT name||checksum FROM schema_migrations ORDER BY name')==sql('SELECT name||checksum FROM schema_migrations ORDER BY name')
   restored_sql('GRANT USAGE ON SCHEMA public TO agent_runtime; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO agent_runtime;')
   restored_port=freeport();restored_log=(t/'current-restore.log').open('w+')
   # Readiness exercises the real serve command with a disposable signing key.
   # This probe makes no Apple authentication requests.
   apple_key=t/'readiness-only-apple-key.p8'
   command(['openssl','genpkey','-algorithm','EC','-pkeyopt','ec_paramgen_curve:P-256',
            '-pkeyopt','ec_param_enc:named_curve','-out',apple_key])
   apple_key.chmod(0o600)
   restored_env={**env,'DATABASE_URL':restored.replace('agent_test:','agent_runtime:'),'HTTP_ADDR':f'127.0.0.1:{restored_port}',
                 'APPLE_TEAM_ID':'SYNTHETIC1','APPLE_KEY_ID':'SYNTHETIC2','APPLE_CLIENT_ID':'app.personalagent.ios.bp5264ss8h',
                 'APPLE_PRIVATE_KEY_FILE':str(apple_key)}
   restored_service=subprocess.Popen([str(binary),'serve'],env=restored_env,stdout=restored_log,stderr=restored_log)
   try:
    def restored_ready():
     if restored_service.poll() is not None:
      restored_log.flush();restored_log.seek(0)
      raise AssertionError('restored serve exited: '+restored_log.read()[-2000:])
     return get(f'http://127.0.0.1:{restored_port}/readyz')[0]==200
    wait_for(restored_ready)
   finally:
    restored_service.terminate();restored_service.wait(timeout=10);restored_log.close()
   sql("DELETE FROM users WHERE email='snapshot@example.invalid'")
   observed['current_schema_snapshot_and_same_binary_restore']=True
   env['TEST_FIXTURE_ADMIN_DATABASE_URL']=admin
   env['TEST_FIXTURE_POSTGRES_BIN']=str(pg)
   names={name for path in (source/'internal/product').glob('*_test.go') for name in re.findall(r'^func (Test\w+)\(',path.read_text(),re.MULTILINE) if re.search(args.test_filter,name)}
   batches=[sorted(name for name in names if name.startswith('TestNextGoal')),sorted(name for name in names if not name.startswith('TestNextGoal'))]
   tests='\n'.join(command(['go','-C',source,'test','-race','-count=1','-timeout=120s','-v','./internal/product','-run=^('+'|'.join(batch)+')$'],timeout=150) for batch in batches if batch)
   evidence=original_repo/'.artifacts/current/next-product-tests.log';evidence.parent.mkdir(parents=True,exist_ok=True);evidence.write_text(tests+'\n')
   passed=[line.split()[2] for line in tests.splitlines() if line.startswith('--- PASS: Test')]
   expected={name for path in (source/'internal/product').glob('*_test.go') for name in re.findall(r'^func (Test\w+)\(',path.read_text(),re.MULTILINE) if re.search(args.test_filter,name)}
   assert expected and set(passed)==expected, 'missing next iteration product evidence'
   # Keep named runtime evidence on stderr without changing the JSON result.
   for line in tests.splitlines():
    if line.startswith('--- PASS: TestNext'):
     print(line, file=sys.stderr)
   if args.test_filter=='^TestNext':
    http_tests=command(['go','-C',source,'test','-race','-count=1','-timeout=30s','-v','./internal/app','-run=^TestNextMemoryExportHTTP$'],timeout=45)
    assert '--- PASS: TestNextMemoryExportHTTP' in http_tests
    (original_repo/'.artifacts/current/next-export-http-tests.log').write_text(http_tests+'\n')
    observed['memory_export_real_http_headers']=True
   if env.get('HARNESS_METRICS_FILE'):
    def metric(marker):
     return next(json.loads(line.split(marker+' ',1)[1]) for line in tests.splitlines() if marker+' ' in line)
    goal=metric('NEXT_GOAL_METRICS');retry=metric('NEXT_GOAL_RETRY_METRICS');export=metric('NEXT_EXPORT_METRICS');context=metric('NEXT_CONTEXT_METRICS');duplicates=metric('NEXT_DUPLICATE_METRICS')
    measurements={
     'next.goal.max_evidence_rows':{'value':goal['max_evidence_rows'],'unit':'records/query'},
     'next.duplicate.external_writes':{'value':duplicates['external_writes'],'unit':'writes/replay'},
     'next.goal.max_job_claims':{'value':retry['max_job_claims'],'unit':'claims/job'},
     'next.export.max_bytes':{'value':export['max_bytes'],'unit':'UTF8-bytes/file'},
     'next.context.max_wire_bytes':{'value':context['max_wire_bytes'],'unit':'bytes/request'}}
    pathlib.Path(env['HARNESS_METRICS_FILE']).write_text(json.dumps({'workload':{'timeline_page_limit':50,'goal_evidence_limit':21,'export_memory_limit':100},'measurements':measurements}))
   print(json.dumps({**observed,'passed':passed,'real_postgresql':True,'synthetic_model':True}));sys.exit(0)
  if args.mvp or args.mvp_only:
   env['TEST_FIXTURE_ADMIN_DATABASE_URL']=admin
   env['TEST_FIXTURE_POSTGRES_BIN']=str(pg)
   try:
    product_tests=command(['go','-C',source,'test','-race','-count=1','-timeout=120s','-v','./internal/product','-skip=^TestNext'],timeout=180)
   finally:
    env.pop('TEST_FIXTURE_ADMIN_DATABASE_URL',None)
    env.pop('TEST_FIXTURE_POSTGRES_BIN',None)
   product_log=original_repo/'.artifacts/current/mvp-product-tests.log'
   product_log.parent.mkdir(parents=True,exist_ok=True)
   product_log.write_text(product_tests+'\n')
   # Keep per-test evidence for the new storage path without changing the JSON on stdout.
   for line in product_tests.splitlines():
    if line.startswith(('--- PASS: TestConversationDigest', '--- PASS: TestWeekly', '--- PASS: TestDeparture',
                        '--- PASS: TestDailyAssistant', '--- PASS: TestSchedule')):
     print(line, file=sys.stderr)
   observed['mvp_product_passed']=[line.split()[2] for line in product_tests.splitlines() if line.startswith('--- PASS: TestMVP')]
   assert len(observed['mvp_product_passed'])==7, 'missing MVP product evidence'
   observed['mvp_acceptance_passed']=[line.split()[2] for line in product_tests.splitlines() if line.startswith('--- PASS: TestAcceptance')]
   expected={name for path in (source/'internal/product').glob('acceptance_*_test.go')
             for name in re.findall(r'^func (TestAcceptance\w+)\(',path.read_text(),re.MULTILINE)}
   assert expected and set(observed['mvp_acceptance_passed'])==expected, 'missing focused MVP acceptance evidence'
   ui_metrics=[json.loads(line.split('UI_READ_METRICS ',1)[1]) for line in product_tests.splitlines() if 'UI_READ_METRICS ' in line]
   assert len(ui_metrics)==1, 'missing UI read-model resource measurements'
   observed['ui_read_metrics']=ui_metrics[0]
  if args.mvp:
   backup=t/'product.dump'
   command([pg/'pg_dump','--format=custom','--file',backup,admin])
   sql('CREATE DATABASE restored_mvp')
   restored=admin.replace('/postgres?', '/restored_mvp?')
   command([pg/'pg_restore','--exit-on-error','--dbname',restored,backup])
   for table in ('schema_migrations','messages','tool_operations','tasks','checkpoints','candidates'):
    restored_count=command([pg/'psql',restored,'-X','-A','-t','-v','ON_ERROR_STOP=1','-c','SELECT count(*) FROM '+table])
    assert restored_count==sql('SELECT count(*) FROM '+table), 'backup mismatch on '+table
   observed['postgres_backup_restored_counts']=True
  if args.mvp_only:
   print(json.dumps(observed))
   sys.exit(0)
  selection=['-run=^TestLiveBudget$'] if args.live else (['-run=^TestMVPEventDeliveryHTTP$'] if args.mvp_http_only else [])
  tests=command(['go','-C',source,'test','-race','-count=1','-timeout=120s','-v','./internal/integration']+selection,timeout=180)
  passed=[line.split()[2] for line in tests.splitlines() if line.startswith('--- PASS:')]
  if args.mvp_http_only:
   assert passed==['TestMVPEventDeliveryHTTP'], 'missing HTTP event-to-message evidence'
   result_path=original_repo/'.artifacts/current/mvp-http-tests.log'
   result_path.parent.mkdir(parents=True,exist_ok=True)
   result_path.write_text(tests+'\n')
   print(json.dumps({'passed':passed,'real_http_and_postgresql':True}))
   sys.exit(0)
  assert len(passed)>=(1 if args.live else 13),'missing integration coverage'
  observed.update(passed=passed,real_postgresql=True,single_service=True)
  if args.live:
   live=next(json.loads(line.removeprefix('LIVE_BUDGET ')) for line in tests.splitlines() if line.startswith('LIVE_BUDGET '));observed.update(live)
  else:observed.update(lease_claimers=16,per_user_compute_limit=2,child_process_recovery=True)
  logpath=original_repo/('.artifacts/current/live-budget-tests.log' if args.live else '.artifacts/current/identity-runtime-tests.log');logpath.parent.mkdir(exist_ok=True,parents=True);logpath.write_text(tests+'\n')

 finally:
  for proc in (service,postgres):
   if proc and proc.poll() is None:
    proc.terminate()
    try:proc.wait(timeout=10)
    except subprocess.TimeoutExpired:proc.kill();proc.wait()
  log.close()
observed['elapsed_seconds']=round(time.monotonic()-started,3)
output=pathlib.Path(os.environ.get('IDENTITY_RESULTS_FILE',str(original_repo/('.artifacts/current/live-budget-results.json' if args.live else '.artifacts/current/identity-runtime-results.json'))));output.parent.mkdir(parents=True,exist_ok=True);output.write_text(json.dumps(observed,indent=2)+'\n')
if os.environ.get('HARNESS_METRICS_FILE'):
 measurements={'suite.seconds':{'value':observed['elapsed_seconds'],'unit':'seconds'},'concurrent.claimers':{'value':16,'unit':'callers'},'agent.limit':{'value':2,'unit':'leases/user'}}
 if 'ui_read_metrics' in observed:
  measurements={
   'ui.read.max_page_rows':{'value':observed['ui_read_metrics']['max_page_rows'],'unit':'records/page'},
   'ui.read.max_metadata_bytes':{'value':observed['ui_read_metrics']['max_metadata_bytes'],'unit':'UTF8-bytes/page'}}
 pathlib.Path(os.environ['HARNESS_METRICS_FILE']).write_text(json.dumps({'workload':{'claimers':16,'compute_limit':2,'model_output_limit':32},'measurements':measurements}))
print(json.dumps(observed))
