#!/usr/bin/env python3
"""Isolated PG + production Hertz/Workers + real iPhone Simulator UI tests.
The model HTTP transport and explicit event/network faults are test doubles.
No personal environment files or credentials are read.
"""
import argparse
import base64
import json
import os
from pathlib import Path
import plistlib
import secrets
import socket
import subprocess
import tempfile
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
OUTPUT = ROOT / '.artifacts/current/ui'
OUTPUT.mkdir(parents=True, exist_ok=True)
UI_SUITE_TIMEOUT_SECONDS = 1350
DAILY_ASSISTANT_TIMEOUT_SECONDS = 300
NEW_JOURNEY_TIMEOUT_SECONDS = 300
# Charge new methods separately while retaining the existing suite, daily
# assistant and total xcodebuild timeouts. Existing methods keep their budgets.
NEW_JOURNEY_TESTS = frozenset({
    'testCalendarLocalRescheduleAndRemoval', 'testReminderWeeklyAndDeparture',
    'testOverviewTodayDraftAndPrivacy', 'testPersonalProfileCorrection',
})
DAILY_ASSISTANT_TESTS = frozenset({
    'testDailyAssistantCalendarAvailability',
    'testDailyAssistantHealthCompletions',
    'testDailyAssistantTimedReminderAndGoalProgress',
})
parser = argparse.ArgumentParser()
parser.add_argument('--read-models', action='store_true')
parser.add_argument('--serve', action='store_true')
parser.add_argument('--only-test', action='append', default=[], help='Test method to run, repeatable')
parser.add_argument('--simulator', help='Use an explicitly supplied clean test simulator; by default create a disposable iPhone')
args = parser.parse_args()
outcome_path = OUTPUT / 'ui-outcome.json'
if not (args.read_models or args.serve):
    outcome_path.unlink(missing_ok=True)
env = os.environ.copy()
for name in ('HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'http_proxy', 'https_proxy', 'all_proxy'):
    env.pop(name, None)
pg = Path(env.get('PG_BIN', '/opt/homebrew/opt/postgresql@17/bin'))
if not (pg / 'initdb').exists():
    raise SystemExit('PostgreSQL 17 is required; set PG_BIN')

def run(argv, name, *, timeout=300):
    path = OUTPUT / (name + '.log')
    with path.open('w') as log:
        result = subprocess.run([str(x) for x in argv], cwd=ROOT, env=env, stdout=log, stderr=subprocess.STDOUT, timeout=timeout)
    if result.returncode:
        raise RuntimeError(name + ' failed; see ' + str(path))
    return path

def test_results(bundle, requested):
    def read(kind):
        return json.loads(subprocess.check_output([
            'xcrun', 'xcresulttool', 'get', 'test-results', kind, '--path', str(bundle)
        ], env=env, text=True, timeout=30))

    summary = read('summary')
    invalid_frames = sum(warning['message'].startswith('Invalid frame dimension')
                         for warning in summary.get('runtimeWarnings', []))
    if invalid_frames:
        raise RuntimeError(f'Invalid frame dimension reported {invalid_frames} time(s); see {bundle}')
    passed = summary.get('passedTests', 0)
    skipped = summary.get('skippedTests', 0)
    if not passed or summary.get('failedTests', 0) or passed + skipped != summary.get('totalTestCount'):
        raise RuntimeError(f'Expected tests did not execute successfully; see {bundle}')
    nodes = list(read('tests')['testNodes'])
    methods = {}
    while nodes:
        node = nodes.pop()
        if node.get('nodeType') == 'Test Case':
            methods[node['nodeIdentifierURL'].rsplit('/', 1)[-1]] = node
        nodes.extend(node.get('children', []))
    if requested:
        if skipped or set(methods) != set(requested) or any(node['result'] != 'Passed' for node in methods.values()):
            raise RuntimeError(f'Selected tests did not all pass; see {bundle}')
        return passed, skipped, {}
    if skipped:
        devices = summary['devicesAndConfigurations']
        older_runtime = devices and all(int(item['device']['osVersion'].split('.')[0]) < 27 for item in devices)
        skipped_methods = {name for name, node in methods.items() if node['result'] == 'Skipped'}
        if not older_runtime or skipped != 1 or skipped_methods != {'testConversationVoiceOverAnnouncesSpeakers'}:
            raise RuntimeError(f'Unexpected skipped tests; see {bundle}')
    if not DAILY_ASSISTANT_TESTS <= set(methods) or any(methods[name]['result'] != 'Passed' for name in DAILY_ASSISTANT_TESTS):
        raise RuntimeError(f'Expected all added daily assistant journeys to pass; see {bundle}')
    added_seconds = sum(methods[name]['durationInSeconds'] for name in DAILY_ASSISTANT_TESTS)
    if any(methods.get(name, {}).get('result') != 'Passed' for name in NEW_JOURNEY_TESTS):
        raise RuntimeError(f'Missing or failed personal assistant journey; see {bundle}')
    new_seconds = sum(methods[name]['durationInSeconds'] for name in NEW_JOURNEY_TESTS)
    baseline_seconds = summary['finishTime'] - summary['startTime'] - added_seconds - new_seconds
    if (baseline_seconds > UI_SUITE_TIMEOUT_SECONDS or added_seconds > DAILY_ASSISTANT_TIMEOUT_SECONDS
            or new_seconds > NEW_JOURNEY_TIMEOUT_SECONDS):
        raise RuntimeError(f'UI time budget exceeded ({baseline_seconds:.1f}s existing, {added_seconds:.1f}s daily, {new_seconds:.1f}s new); see {bundle}')
    return passed, skipped, {'existing_and_overhead': round(baseline_seconds, 3), 'daily_assistant': round(added_seconds, 3), 'new_journeys': round(new_seconds, 3)}


def simulator_profile():
    listing = json.loads(subprocess.check_output(['xcrun', 'simctl', 'list', '-j', 'runtimes'], env=env, text=True))
    runtimes = sorted(
        (item for item in listing['runtimes'] if item['isAvailable'] and item['name'].startswith('iOS ')),
        key=lambda item: tuple(map(int, item['version'].split('.'))), reverse=True,
    )
    for device_name in ('iPhone 18 Pro', 'iPhone 17 Pro'):
        for runtime in runtimes:
            for device in runtime.get('supportedDeviceTypes', []):
                if device['name'] == device_name:
                    return device['identifier'], runtime['identifier'], device_name, runtime['name']
    for runtime in runtimes:
        for device in runtime.get('supportedDeviceTypes', []):
            if device['name'].startswith('iPhone '):
                return device['identifier'], runtime['identifier'], device['name'], runtime['name']
    raise RuntimeError('No available iOS runtime supports an iPhone simulator')

def port():
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        return sock.getsockname()[1]

def wait(probe, timeout=20):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            if probe():
                return
        except (OSError, ValueError):
            pass
        time.sleep(.15)
    raise RuntimeError('bounded readiness deadline exceeded')

def stop(proc):
    if proc and proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()

postgres = service = None
owned_simulator = None
summary = None
with tempfile.TemporaryDirectory(prefix='xiaopi-ui-') as temp:
    tmp = Path(temp)
    password = secrets.token_urlsafe(24)
    pwfile = tmp / 'postgres-password'
    pwfile.write_text(password)
    pwfile.chmod(0o600)
    pgport = port()
    env.update(PGPASSWORD=password, DATABASE_URL=f'postgres://uifixture:{password}@127.0.0.1:{pgport}/postgres?sslmode=disable',
               APP_DATA_KEY=base64.b64encode(secrets.token_bytes(32)).decode(), HTTP_ADDR=f'127.0.0.1:{port()}', TZ='GMT')
    env['TEST_DATABASE_URL'] = env['DATABASE_URL']
    run([pg / 'initdb', '-D', tmp / 'pg', '-U', 'uifixture', '--auth-local=trust', '--auth-host=scram-sha-256',
         '--pwfile', pwfile, '--no-locale', '--encoding=UTF8'], 'postgres-init')
    with (OUTPUT / 'postgres.log').open('w') as pglog:
        postgres = subprocess.Popen([str(pg / 'postgres'), '-D', str(tmp / 'pg'), '-h', '127.0.0.1', '-p', str(pgport), '-k', str(tmp)], env=env, stdout=pglog, stderr=pglog)
        try:
            wait(lambda: subprocess.run([str(pg / 'pg_isready'), '-h', '127.0.0.1', '-p', str(pgport)], env=env,
                                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0)
            binary = tmp / 'personal-agent'
            run(['scripts/go-public', '-C', 'server', 'build', '-o', binary, './cmd/personal-agent'], 'go-build')
            run([binary, 'migrate'], 'migrate')
            if args.read_models:
                path = run(['scripts/go-public', '-C', 'server', 'test', '-race', '-count=1', '-timeout=60s', '-v',
                            './internal/product', '-run', '^TestUI(ReadModels|SuggestionReadIsolationAndPagination)$'], 'read-models')
                print(path.read_text()[-1800:])
            else:
                env.update(UI_FIXTURE_SERVER='1', UI_FIXTURE_READY_FILE=str(tmp / 'ready.json'), UI_APPLE_SUBJECT='ui@example.invalid', DEEPSEEK_API_KEY='synthetic-ui-test-key', MODEL_NAME='deepseek-flash',
                           MODEL_INPUT_MICRO_USD_PER_MTOK='1000', MODEL_OUTPUT_MICRO_USD_PER_MTOK='1000', MODEL_RUN_BUDGET_MICRO_USD='100000')
                testbinary = tmp / 'ui-fixture.test'
                run(['scripts/go-public', '-C', 'server', 'test', '-c', '-o', testbinary, './internal/app'], 'fixture-build')
                with (OUTPUT / 'service.log').open('w') as serverlog:
                    service = subprocess.Popen([str(testbinary), '-test.run=^TestUISimulatorFixture$', '-test.timeout=45m'], env=env, stdout=serverlog, stderr=serverlog)
                    wait(lambda: (tmp / 'ready.json').exists())
                    ready = json.loads((tmp / 'ready.json').read_text())
                    def available():
                        with urllib.request.urlopen(ready['service_url'] + '/readyz', timeout=2) as response:
                            return response.status == 200
                    wait(available)
                    if args.serve:
                        info = dict(ready, subject=env['UI_APPLE_SUBJECT'])
                        path = OUTPUT / 'fixture-private.json'
                        path.write_text(json.dumps(info, indent=2))
                        path.chmod(0o600)
                        print(json.dumps({'fixture':str(path), 'service':'ready', 'model':'deterministic HTTP fixture'}), flush=True)
                        service.wait()
                    else:
                        simulator_profile_name = None
                        if not args.simulator:
                            device_type, runtime, device_name, runtime_name = simulator_profile()
                            simulator_profile_name = f'{device_name} / {runtime_name}'
                            owned_simulator = subprocess.check_output(['xcrun','simctl','create',
                                'Xiaopi UI ' + secrets.token_hex(4), device_type, runtime], text=True).strip()
                            args.simulator = owned_simulator
                            run(['xcrun','simctl','boot',owned_simulator], 'simulator-boot')
                            run(['xcrun','simctl','bootstatus',owned_simulator,'-b'], 'simulator-ready')
                        derived = tmp / 'DerivedData'
                        entitlement = OUTPUT / 'simulator.entitlements'
                        props = plistlib.loads((ROOT / 'ios/PersonalAgent/PersonalAgent.entitlements').read_bytes())
                        props.update({'aps-environment':'development','application-identifier':'XIAOPIUI.app.personalagent.ios.bp5264ss8h',
                                      'com.apple.developer.team-identifier':'XIAOPIUI','keychain-access-groups':['XIAOPIUI.app.personalagent.ios.bp5264ss8h']})
                        entitlement.write_bytes(plistlib.dumps(props))
                        run(['xcodebuild','-project','ios/PersonalAgent.xcodeproj','-scheme','PersonalAgent','-configuration','Debug',
                             '-destination','id='+args.simulator,'-derivedDataPath',derived,'ARCHS=arm64','ONLY_ACTIVE_ARCH=YES',
                             'CODE_SIGN_IDENTITY=-','CODE_SIGN_ENTITLEMENTS=$(UI_SIM_ENTITLEMENTS_$(TARGET_NAME))',
                             'UI_SIM_ENTITLEMENTS_PersonalAgent='+str(entitlement),'SWIFT_ACTIVE_COMPILATION_CONDITIONS=DEBUG UI_TESTING','build-for-testing'], 'ui-build', timeout=300)
                        test_plans = list((derived / 'Build/Products').glob('*.xctestrun'))
                        if len(test_plans) != 1:
                            raise RuntimeError(f'Expected one test plan from build-for-testing, found {len(test_plans)}')
                        xctestrun, = test_plans
                        plan = plistlib.loads(xctestrun.read_bytes())
                        testenv = {'UI_G02_URL':ready['service_url'],'UI_CONTROL_URL':ready['control_url'],
                                   'UI_APPLE_SUBJECT':env['UI_APPLE_SUBJECT']}
                        targets = [t for c in plan.get('TestConfigurations',[]) for t in c.get('TestTargets',[])]
                        if not targets:
                            targets = [v for k,v in plan.items() if isinstance(v,dict) and k!='__xctestrun_metadata__']
                        for target in targets:
                            target.setdefault('EnvironmentVariables',{}).update(testenv)
                        xctestrun.write_bytes(plistlib.dumps(plan))
                        result = OUTPUT / ('ui-results-' + str(int(time.time())) + '.xcresult')
                        run(['xcodebuild','test-without-building','-xctestrun',xctestrun,'-destination','id='+args.simulator,
                             '-resultBundlePath',result,'-parallel-testing-enabled','NO'] +
                            ['-only-testing:PersonalAgentUITests/PersonalAgentUITests/' + test for test in args.only_test], 'ui-tests',
                            timeout=UI_SUITE_TIMEOUT_SECONDS + (0 if args.only_test else DAILY_ASSISTANT_TIMEOUT_SECONDS))
                        passed, skipped, test_seconds = test_results(result, args.only_test)
                        with urllib.request.urlopen(ready['control_url'] + '/status', timeout=5) as response:
                            outcome = json.load(response)
                        container = Path(run(['xcrun','simctl','get_app_container',args.simulator,'app.personalagent.ios.bp5264ss8h','data'],'app-container').read_text().strip())
                        export_files = list((container/'tmp'/'XiaopiMemoryExports').rglob('*.md'))
                        assert not export_files, 'temporary export file survived share/account cleanup'
                        summary = {'apple_provider':'signed_synthetic_upstream', 'simulator_end_to_end':'passed','result_bundle':str(result),
                                   'model':'deterministic HTTP fixture','simulator_profile':simulator_profile_name,
                                   'export_temp_files':len(export_files),'selected_tests':args.only_test,
                                   'passed_tests':passed,'skipped_tests':skipped,'test_seconds':test_seconds,'final_fixture_counts':outcome}
        finally:
            stop(service)
            stop(postgres)
            if owned_simulator:
                subprocess.run(['xcrun','simctl','shutdown',owned_simulator], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                subprocess.run(['xcrun','simctl','delete',owned_simulator], check=True)
if summary is not None:
    outcome_path.write_text(json.dumps(summary, indent=2))
    print(json.dumps(summary))
