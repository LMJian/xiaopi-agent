#!/usr/bin/env python3
import argparse,json,os,pathlib,subprocess,tempfile,time
p=argparse.ArgumentParser();p.add_argument('--source',default='server');a=p.parse_args();repo=pathlib.Path.cwd();env=os.environ.copy()
config=repo/'.env.local'
if config.exists():
 for line in config.read_text().splitlines():
  if '=' in line and not line.startswith('#'):
   k,v=line.split('=',1)
   if k in ('DEEPSEEK_API_KEY','MODEL_NAME','MODEL_PROVIDER'):env.setdefault(k,v)
if not env.get('DEEPSEEK_API_KEY'):raise SystemExit('DEEPSEEK_API_KEY missing: real model test NOT executed')
for k in ('HTTP_PROXY','HTTPS_PROXY','ALL_PROXY','http_proxy','https_proxy','all_proxy'):env.pop(k,None)
env.update(GOPROXY='https://proxy.golang.org|https://goproxy.cn|direct',GOSUMDB='sum.golang.org',GOPRIVATE='none',GONOPROXY='none',GONOSUMDB='none')
start=time.monotonic()
with tempfile.TemporaryDirectory(prefix='personal-agent-live-') as t:
 binary=pathlib.Path(t)/'recovery'
 build=subprocess.run(['go','-C',str(pathlib.Path(a.source).resolve()),'build','-o',str(binary),'./experiments/recovery'],env=env,capture_output=True,text=True,timeout=120)
 if build.returncode:raise SystemExit('Live test binary build failed: '+build.stderr[-1000:])
 result=subprocess.run([str(binary),'live'],env=env,capture_output=True,text=True,timeout=30)
 if result.returncode:raise SystemExit(result.stderr[-500:])
 data=json.loads(result.stdout);assert data['passed'] and data['calls']==1 and data['oracle']=='M0_OK'
 data['elapsed_seconds']=round(time.monotonic()-start,3)
 output=repo/'.artifacts/current/live-model-result.json';output.parent.mkdir(parents=True,exist_ok=True);output.write_text(json.dumps(data,indent=2)+'\n')
 if env.get('HARNESS_METRICS_FILE'):
  pathlib.Path(env['HARNESS_METRICS_FILE']).write_text(json.dumps({'workload':{'requests':1,'max_output_tokens':32},'measurements':{'live.calls':{'value':data['calls'],'unit':'calls/test'},'live.output_tokens':{'value':data['completion_tokens'],'unit':'tokens/test'}}}))
 print(json.dumps(data))
