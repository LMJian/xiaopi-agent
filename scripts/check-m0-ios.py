#!/usr/bin/env python3
"""Build both iOS targets and run the Swift identity client against disposable G02."""
import base64
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import subprocess
import tempfile
import time
from urllib.request import urlopen

ROOT = Path(__file__).resolve().parents[1]
PG = Path(os.environ.get("PG_BIN", "/opt/homebrew/opt/postgresql@17/bin"))
OUTPUT = ROOT / ".artifacts/current"
OUTPUT.mkdir(parents=True, exist_ok=True)
env = os.environ.copy()
for var in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
    env.pop(var, None)


def command(args, name, *, env=env, user_input=None, timeout=180):
    log = OUTPUT / f"m0-ios-{name}.log"
    with log.open("w") as output:
        result = subprocess.run(args, cwd=ROOT, env=env, input=user_input, text=True,
                                stdout=output, stderr=subprocess.STDOUT, timeout=timeout)
    if result.returncode:
        raise SystemExit(f"{name} failed; see {log}")
    return log.read_text()


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def wait(probe):
    end = time.monotonic() + 12
    while time.monotonic() < end:
        try:
            if probe():
                return
        except OSError:
            pass
        time.sleep(.1)
    raise SystemExit("temporary service did not become ready")


def stop(process, sig):
    if process.poll() is None:
        process.send_signal(sig)
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


with tempfile.TemporaryDirectory(prefix="personal-agent-ios-") as directory:
    tmp = Path(directory)
    command(["scripts/go-public", "-C", "server", "build", "-o", str(tmp / "personal-agent"),
             "./cmd/personal-agent"], "go-build")
    password = secrets.token_urlsafe(24)
    pwfile = tmp / "pg-password"
    pwfile.write_text(password)
    pwfile.chmod(0o600)
    pgport = port()
    httpport = port()
    command([PG / "initdb", "-D", tmp / "pg", "-U", "pgfixture", "--auth-local=trust",
             "--auth-host=scram-sha-256", "--pwfile", pwfile, "--no-locale", "--encoding=UTF8"],
            "pg-init")
    local = dict(env, APP_DATA_KEY=base64.b64encode(secrets.token_bytes(32)).decode(),
                 DATABASE_URL=f"postgres://pgfixture:{password}@127.0.0.1:{pgport}/postgres?sslmode=disable",
                 HTTP_ADDR=f"127.0.0.1:{httpport}", TZ="GMT")
    pglog = (tmp / "postgres.log").open("w")
    pg = subprocess.Popen([PG / "postgres", "-D", tmp / "pg", "-h", "127.0.0.1",
                           "-p", str(pgport), "-k", tmp], env=local, stdout=pglog, stderr=pglog)
    service = None
    try:
        wait(lambda: subprocess.run([PG / "pg_isready", "-h", "127.0.0.1", "-p", str(pgport)],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0)
        command([tmp / "personal-agent", "migrate"], "migrate", env=local)
        ready_file = tmp / "apple-fixture-ready.json"
        local.update(TEST_DATABASE_URL=local["DATABASE_URL"], UI_FIXTURE_SERVER="1",
                     UI_FIXTURE_READY_FILE=str(ready_file), UI_APPLE_SUBJECT="m0-ios@example.invalid",
                     DEEPSEEK_API_KEY="synthetic-test-key", MODEL_NAME="deepseek-flash",
                     MODEL_INPUT_MICRO_USD_PER_MTOK="1000", MODEL_OUTPUT_MICRO_USD_PER_MTOK="1000",
                     MODEL_RUN_BUDGET_MICRO_USD="100000")
        fixture = tmp / "apple-fixture.test"
        command(["scripts/go-public", "-C", "server", "test", "-c", "-o", fixture, "./internal/app"], "fixture-build")
        with (tmp / "server.log").open("w") as output:
            service = subprocess.Popen([fixture, "-test.run=^TestUISimulatorFixture$", "-test.timeout=5m"],
                                       env=local, stdout=output, stderr=output)
        wait(lambda: ready_file.exists())
        ready = json.loads(ready_file.read_text())
        test_env = dict(env, M0_G02_URL=ready["service_url"], M0_APPLE_CONTROL_URL=ready["control_url"],
                        M0_APPLE_SUBJECT="m0-ios@example.invalid")
        result = command(["swift", "test", "--package-path", "ios"], "swift-test", env=test_env)
        if not re.search(r"testRealG02LoginRestoreRenewAndRevoke\]?' passed", result):
            raise SystemExit("Swift G02 integration was not observed to pass")
    finally:
        if service:
            stop(service, signal.SIGTERM)
        stop(pg, signal.SIGINT)
        pglog.close()

command(["swift", "test", "--package-path", "ios", "-c", "release",
         "--filter", "IdentityTests.testEndpointSecurity"], "release-transport")

for name, platform, config in (("simulator", "iOS Simulator", "Debug"), ("device", "iOS", "Release")):
    command(["xcodebuild", "-project", "ios/PersonalAgent.xcodeproj", "-scheme", "PersonalAgent",
             "-configuration", config, "-destination", f"generic/platform={platform}",
             "-derivedDataPath", f"ios/DerivedData/{name}", "CODE_SIGNING_ALLOWED=NO", "build"], name)
for platform, configuration in (("simulator", "Debug-iphonesimulator"), ("device", "Release-iphoneos")):
    executable = ROOT / "ios/DerivedData" / platform / "Build/Products" / configuration / "PersonalAgent.app/PersonalAgent"
    binary = executable.read_bytes()
    if b"UI_APPLE_CONTROL_URL" in binary or b"UI_APPLE_SUBJECT" in binary:
        raise SystemExit("production app contains test Apple authorization injection")

result = {"g02_real_http_postgresql": "passed", "apple_provider": "signed_synthetic_upstream", "signing_challenge_and_token_rotation": "passed",
          "restored_identity_and_pending_logout": "passed_with_test_vault", "ios_simulator_build": "passed",
          "iphoneos_release_build": "passed_unsigned", "physical_permissions_and_background": "pending"}
(OUTPUT / "m0-ios-results.json").write_text(json.dumps(result, indent=2) + "\n")
print(json.dumps(result))
