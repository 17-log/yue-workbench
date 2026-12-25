#!/usr/bin/env python3
"""Exercise ledger migration, synchronous billing and recovery on disposable PostgreSQL nodes."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from hashlib import sha256
from http.client import HTTPException
from http.cookiejar import CookieJar
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Event, Thread
from urllib.error import HTTPError
from urllib.request import Request, build_opener, HTTPCookieProcessor
import json
import os
import secrets
import socket
import ssl
import subprocess
import time
import uuid

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--server", required=True, type=Path)
parser.add_argument(
    "--previous-server", required=True, type=Path, help="v0.14.0 yue-server"
)
parser.add_argument(
    "--pg-bin", required=True, type=Path, help="PostgreSQL 16 executable directory"
)
parser.add_argument(
    "--pg-share", required=True, type=Path, help="PostgreSQL 16 shared data directory"
)
parser.add_argument(
    "--state-parent", type=Path, help="optional parent for disposable private data"
)
args = parser.parse_args()
candidate = args.server.resolve(strict=True)
old = args.previous_server.resolve(strict=True)
pg = args.pg_bin.resolve(strict=True)
pg_share = args.pg_share.resolve(strict=True)
test_state = TemporaryDirectory(prefix="yue-postgres-recovery-", dir=args.state_parent)
root = Path(test_state.name)
subprocess.run(
    [
        "openssl",
        "req",
        "-x509",
        "-newkey",
        "rsa:2048",
        "-nodes",
        "-sha256",
        "-days",
        "1",
        "-subj",
        "/CN=localhost",
        "-addext",
        "subjectAltName=IP:127.0.0.1",
        "-keyout",
        root / "key.pem",
        "-out",
        root / "cert.pem",
    ],
    check=True,
    capture_output=True,
)
app_env = {k: v for k, v in os.environ.items() if not k.startswith("YUE_")}


def port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


primary, replica, replacement, management_port, gateway_port, observer_port = [
    port() for _ in range(6)
]
pg_directory = {
    primary: root / "primary",
    replica: root / "replica",
    replacement: root / "replacement",
}


def dsn(which, username="yue_recovery_fixture"):
    return f"postgresql://{username}@127.0.0.1:{which}/postgres?sslmode=disable&connect_timeout=2"


def run(argv, **kwargs):
    return subprocess.run(
        argv, check=True, text=True, capture_output=True, **kwargs
    ).stdout


def query(which, statement):
    return run(
        [
            pg / "psql",
            dsn(which),
            "-X",
            "-qAt",
            "-v",
            "ON_ERROR_STOP=1",
            "-c",
            statement,
        ]
    ).strip()


def ctl(which, *args):
    return run([pg / "pg_ctl", "-D", pg_directory[which], *args])


def start_pg(which):
    ctl(
        which,
        "-l",
        str(root / f"pg-{which}.log"),
        "-o",
        f"-h 127.0.0.1 -p {which} -k {root}",
        "-w",
        "start",
    )


def wait_for(operation, seconds=15):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        if value := operation():
            return value
        time.sleep(0.07)
    raise RuntimeError("condition did not become ready")


def auth():
    return build_opener(HTTPCookieProcessor(CookieJar()))


def http(which, path, expected=200, *, data=None, opener=None, key=None, token=None):
    origin = f"http://127.0.0.1:{which}"
    headers = {"Origin": origin, "Accept": "application/json"}
    if data is not None:
        headers.update(
            {
                "Content-Type": "application/json",
                "Idempotency-Key": key or str(uuid.uuid4()),
            }
        )
    if token:
        headers["Authorization"] = "Bearer " + token
    req = Request(
        origin + path,
        data=None if data is None else json.dumps(data).encode(),
        headers=headers,
    )
    try:
        rep = (opener or build_opener()).open(req, timeout=7)
    except HTTPError as err:
        rep = err
    with rep:
        raw = rep.read()
        assert rep.status in (expected if isinstance(expected, tuple) else (expected,)), (
            path, rep.status, expected, raw
        )
        return json.loads(raw), rep.headers


effective_env = {}
service_procs = []


def start_app(binary, which, role, database, username="yue_recovery_fixture"):
    launch_args = [
        binary,
        "-mode",
        role,
        "-data-dir",
        root / role,
        "-public-url",
        f"http://127.0.0.1:{which}",
        "-listen",
        f"127.0.0.1:{which}",
    ]
    launch_env = dict(app_env, YUE_DATABASE_URL=dsn(database, username))
    if role == "management":
        launch_args += ["-demo", "-gateway-url", f"http://127.0.0.1:{gateway_port}"]
    else:
        launch_env.update(effective_env)
    log = root / f"app-{which}-{len(service_procs)}.log"
    with log.open("wb") as file:
        p = subprocess.Popen(
            launch_args, env=launch_env, stdout=file, stderr=subprocess.STDOUT
        )
    service_procs.append(p)

    def healthy():
        if p.poll() is not None:
            raise RuntimeError(log.read_text())
        try:
            return http(which, "/health")[0].get("status") == "ok"
        except (OSError, ValueError):
            return False

    wait_for(healthy)
    return p


def gateway_readiness(which, expected):
    def check():
        return http(which, "/gateway/v1/health", (200, 503))[0]["status"] == expected

    wait_for(check)


def configure_postgres(which, setting, value):
    query(which, f"ALTER SYSTEM SET {setting} TO '{value}'")
    assert query(which, "SELECT pg_reload_conf()") == "t"
    wait_for(lambda: query(which, f"SHOW {setting}") == value)


def seed_replica(source, target, name):
    run(
        [
            pg / "pg_basebackup",
            "-D",
            pg_directory[target],
            "--dbname",
            dsn(source) + f"&application_name={name}",
            "--write-recovery-conf",
            "--wal-method=stream",
            "--checkpoint=fast",
        ]
    )
    start_pg(target)


secret = secrets.token_urlsafe(32)
provider_calls = []
dispatched = Event()
release_fixture = Event()
count_in_progress = Event()
resume_count = Event()


class Provider(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        assert self.headers["Authorization"] == "Bearer " + secret
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/v1/responses/input_tokens":
            if request["input"] == "replica lost during counting":
                count_in_progress.set()
                assert resume_count.wait(7), "fixture did not resume counting"
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"object":"response.input_tokens","input_tokens":30}')
            return
        assert self.path == "/v1/responses"
        assert request["store"] is False and request["max_output_tokens"] == 15
        ids = (
            self.headers["X-YUE-Request-ID"],
            self.headers["X-YUE-Provider-Attempt-ID"],
        )
        provider_calls.append((request["input"], *ids))
        if request["input"] == "interrupted":
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            self.wfile.write(
                b'event: response.created\ndata: {"type":"response.created","response":{"id":"resp_interrupt","object":"response","model":"yue-demo-text","status":"in_progress"}}\n\n'
            )
            self.wfile.flush()
            dispatched.set()
            release_fixture.wait(15)
            return
        payload = json.dumps(
            {
                "id": "resp_fixture",
                "object": "response",
                "model": "yue-demo-text",
                "status": "completed",
                "output": [],
                "usage": {
                    "input_tokens": 30,
                    "input_tokens_details": {"cached_tokens": 5},
                    "output_tokens": 8,
                    "output_tokens_details": {"reasoning_tokens": 2},
                    "total_tokens": 38,
                },
            }
        ).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)


pool = ThreadPoolExecutor(1)
fixture = ThreadingHTTPServer(("127.0.0.1", 0), Provider)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(root / "cert.pem", root / "key.pem")
fixture.socket = ctx.wrap_socket(fixture.socket, server_side=True)
Thread(target=fixture.serve_forever, daemon=True).start()
effective_env.update(
    YUE_MODEL="yue-demo-text",
    YUE_UPSTREAM_RESPONSES=f"https://127.0.0.1:{fixture.server_port}/v1/responses",
    YUE_UPSTREAM_KEY=secret,
    YUE_UPSTREAM_COUNT_INPUT="true",
    SSL_CERT_FILE=str(root / "cert.pem"),
    YUE_CERTIFIED_INPUT_LIMIT="120",
    YUE_CERTIFIED_OUTPUT_LIMIT="15",
    YUE_PRICE_VERSION="isolated-sync-fixture",
    YUE_INPUT_PRICE="2.50",
    YUE_CACHED_PRICE="0.25",
    YUE_OUTPUT_PRICE="10.00",
)

admin_code, finance_code, model_key = (secrets.token_urlsafe(32) for _ in range(3))
device = str(uuid.uuid4())
try:
    run(
        [
            pg / "initdb",
            "-D",
            pg_directory[primary],
            "-L",
            pg_share,
            "-A",
            "trust",
            "-U",
            "yue_recovery_fixture",
        ]
    )
    start_pg(primary)
    run(
        [old, "-demo", "-data-dir", root / "management", "-init"],
        env=dict(app_env, YUE_DATABASE_URL=dsn(primary), YUE_BOOTSTRAP_CODE=admin_code),
    )
    tenant, member = query(
        primary, "SELECT tenant,id FROM members WHERE role='admin'"
    ).split("|")
    run(
        [old, "-demo", "-data-dir", root / "management", "-add-finance", tenant],
        env=dict(
            app_env,
            YUE_DATABASE_URL=dsn(primary),
            YUE_FINANCE_CODE=finance_code,
            YUE_FINANCE_NAME="Isolated finance",
        ),
    )
    # Include one authentic v0.14 marker to verify old frozen accounts retain a usable incident ID after migration.
    query(
        primary,
        f"INSERT INTO ledger_incidents(tenant,first_seen) VALUES('{tenant}',{int(time.time())})",
    )
    seed_replica(primary, replica, "yue_lab_replica")
    configure_postgres(primary, "synchronous_standby_names", "FIRST 1 (yue_lab_replica)")
    configure_postgres(primary, "synchronous_commit", "remote_apply")
    wait_for(
        lambda: query(
            primary,
            "SELECT sync_state FROM pg_stat_replication WHERE application_name='yue_lab_replica'",
        )
        == "sync"
    )
    assert query(primary, "SHOW synchronous_commit") == "remote_apply"
    assert query(primary, "SHOW fsync") == "on"
    print(
        "Synchronous PostgreSQL 16 replica streaming, remote_apply, fsync on",
        flush=True,
    )

    management = start_app(candidate, management_port, "management", primary)
    admin, finance = auth(), auth()
    http(management_port, "/preview/login", data={"code": admin_code}, opener=admin)
    http(management_port, "/preview/login", data={"code": finance_code}, opener=finance)
    path = "/api/v1/tenant/wallet/reconciliation"
    recovery_proof = {
        "evidence_sha256": sha256(b"isolated validated snapshot").hexdigest(),
        "reason": "Isolated synchronous replica recovery drill",
    }
    legacy = http(management_port, path, opener=finance)[0]
    assert (
        legacy["paused"]
        and legacy["incident_id"] == tenant
        and all(legacy["checks"].values())
    ), legacy
    http(
        management_port,
        path + "/resume",
        data=dict(recovery_proof, incident_id=legacy["incident_id"]),
        opener=finance,
    )

    expires = int(time.time()) + 3600
    query(
        primary,
        f"INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires) VALUES('{device}','{tenant}','{member}','lab device','windows','26100','x64','0.15.0','fixture-only-device-token',{expires})",
    )
    query(
        primary,
        f"INSERT INTO model_credentials(token,device,expires) VALUES('{sha256(model_key.encode()).hexdigest()}','{device}',{expires})",
    )
    topup = http(
        management_port,
        "/api/v1/tenant/topups",
        data={"amount_micro_cny": "1000000", "reference": "isolated bank transfer"},
        opener=admin,
    )[0]["topup_id"]
    http(
        management_port,
        f"/api/v1/platform/topups/{topup}/confirm",
        data={"external_bank_ref": "SIMULATED-YUE-FAILOVER-001"},
        opener=finance,
    )
    skill = query(primary, "SELECT id FROM skill_versions ORDER BY id LIMIT 1")
    task = http(
        management_port,
        f"/api/v1/devices/{device}/tasks",
        202,
        data={
            "action": "install_skill",
            "reason": "isolated upgrade fixture",
            "payload": {"skill_version_id": skill, "expected_current_digest": None},
        },
        opener=admin,
    )[0]["task_id"]

    gateway_app = start_app(candidate, gateway_port, "gateway", primary)
    query(primary, "CREATE ROLE yue_billing_app LOGIN; GRANT USAGE, CREATE ON SCHEMA public TO yue_billing_app; GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO yue_billing_app; GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO yue_billing_app")
    observer = start_app(candidate, observer_port, "gateway", primary, "yue_billing_app")
    gateway_readiness(observer_port, "unavailable")
    query(primary, "GRANT pg_read_all_stats TO yue_billing_app")
    gateway_readiness(observer_port, "ready")
    proof_key, unfinished_key = str(uuid.uuid4()), str(uuid.uuid4())

    def response(which, label, key, expected=200, stream=False):
        return http(
            which,
            "/gateway/v1/responses",
            expected,
            data={
                "model": "yue-demo-text",
                "input": label,
                "max_output_tokens": 15,
                "stream": stream,
            },
            token=model_key,
            key=key,
        )

    gateway_readiness(gateway_port, "ready")
    configure_postgres(primary, "synchronous_commit", "remote_write")
    gateway_readiness(gateway_port, "unavailable")
    assert response(gateway_port, "unsafe commit mode", str(uuid.uuid4()), 503)[0]["error"]["code"] == "BILLING_STORAGE_UNAVAILABLE"
    configure_postgres(primary, "synchronous_commit", "remote_apply")
    configure_postgres(primary, "synchronous_standby_names", "ANY 2 (yue_lab_replica, absent)")
    gateway_readiness(gateway_port, "unavailable")
    assert response(gateway_port, "quorum unavailable", str(uuid.uuid4()), 503)[0]["error"]["code"] == "BILLING_STORAGE_UNAVAILABLE"
    configure_postgres(primary, "synchronous_standby_names", "ANY 1 (yue_lab_replica, absent)")
    gateway_readiness(gateway_port, "ready")
    configure_postgres(primary, "synchronous_standby_names", "FIRST 1 (yue_lab_replica)")
    ctl(replica, "-m", "fast", "-w", "stop")
    gateway_readiness(gateway_port, "unavailable")
    assert response(gateway_port, "replica offline", str(uuid.uuid4()), 503)[0]["error"]["code"] == "BILLING_STORAGE_UNAVAILABLE"
    assert query(primary, "SELECT COUNT(*) FROM usage_requests") == "0" and provider_calls == []
    start_pg(replica)
    gateway_readiness(gateway_port, "ready")
    print("Live gateway stopped paid admission on remote_write, a missing replica and insufficient quorum; no reservations or upstream calls were created.", flush=True)

    count_key = str(uuid.uuid4())
    counted = pool.submit(response, gateway_port, "replica lost during counting", count_key, 503)
    assert count_in_progress.wait(5), "fixture did not receive input count"
    ctl(replica, "-m", "fast", "-w", "stop")
    gateway_readiness(gateway_port, "unavailable")
    resume_count.set()
    rejected = counted.result(timeout=5)[0]["error"]
    assert rejected["code"] == "BILLING_STORAGE_UNAVAILABLE" and rejected["billing_state"] == "pending_usage"
    count_query = f"SELECT state FROM usage_requests WHERE idem='{count_key}'"
    assert query(primary, count_query) == "reserved" and provider_calls == []
    start_pg(replica)
    gateway_readiness(gateway_port, "ready")
    query(primary, f"UPDATE usage_requests SET created=created-2400 WHERE idem='{count_key}'")
    observer.terminate()
    observer.wait(8)
    start_app(candidate, observer_port, "gateway", primary, "yue_billing_app")
    wait_for(lambda: query(primary, count_query) == "released")
    print("Replica loss during token counting blocked dispatch promptly; the undispatched reservation was released by routine maintenance after recovery.", flush=True)

    complete, complete_headers = response(
        gateway_port, "settle before failover", proof_key
    )
    assert complete["status"] == "completed"
    complete_id = complete_headers["X-YUE-Request-ID"]
    inflight = pool.submit(
        response, gateway_port, "interrupted", unfinished_key, 200, True
    )
    assert dispatched.wait(12), "billed upstream dispatch was not observed"
    _, pending_id, attempt = provider_calls[-1]
    pending_query = f"SELECT state,provider_attempt_id,reserved FROM usage_requests WHERE id='{pending_id}'"
    amount_query = f"SELECT state,amount,input_tokens,cached_tokens,output_tokens,reasoning_tokens FROM usage_requests WHERE id='{complete_id}'"
    bank_query = f"SELECT p.reference,p.amount,t.status FROM bank_postings p JOIN topups t ON t.id=p.topup WHERE p.topup='{topup}'"
    task_query = f"SELECT status,device FROM tasks WHERE id='{task}'"
    wallet_query = f"SELECT posted,reserved FROM wallets WHERE tenant='{tenant}'"
    assert query(replica, pending_query) == f"dispatched|{attempt}|450"
    before = [
        query(primary, q) for q in (amount_query, bank_query, task_query, wallet_query)
    ]
    assert (
        before[0] == "settled|144|30|5|8|2"
        and before[1] == "SIMULATED-YUE-FAILOVER-001|1000000|confirmed"
    )
    assert before[3] == "10999856|450"
    assert before == [
        query(replica, q) for q in (amount_query, bank_query, task_query, wallet_query)
    ]

    gateway_app.kill()
    assert gateway_app.wait(12) != 0
    try:
        inflight.result(timeout=8)
    except (OSError, ValueError, HTTPException):
        pass
    else:
        raise AssertionError("interrupted gateway returned a normal completed response")
    recover_started = time.monotonic()
    ctl(primary, "-m", "immediate", "-w", "stop")
    failed = response(observer_port, "request during outage", str(uuid.uuid4()), 503)[0]
    assert failed["error"]["code"] == "AUTH_UNAVAILABLE", failed
    assert len(provider_calls) == 2
    ctl(replica, "-w", "promote")
    assert query(replica, "SELECT pg_is_in_recovery()") == "f"
    assert before == [
        query(replica, q) for q in (amount_query, bank_query, task_query, wallet_query)
    ]
    assert query(replica, pending_query) == f"dispatched|{attempt}|450"
    print(
        "Stopped gateway in paid dispatch and primary with immediate shutdown. Replica preserved confirmed recharge, settled usage, pending task and original held attempt. Gateway returned 503 while database was unavailable.",
        flush=True,
    )

    management.terminate()
    management.wait(8)
    start_app(candidate, management_port, "management", replica)
    ongoing = http(management_port, f"/api/v1/tasks/{task}", opener=admin)[0]
    assert ongoing["task_id"] == task and ongoing["state"] == "queued"
    # Set the original request outside the 30-minute sweep boundary deterministically.
    query(
        replica,
        f"UPDATE usage_requests SET created=created-2400 WHERE id='{pending_id}'",
    )
    query(replica, f"UPDATE wallets SET posted=posted+1 WHERE tenant='{tenant}'")
    start_app(candidate, gateway_port, "gateway", replica)
    wait_for(
        lambda: query(replica, pending_query)
        == f"reconciliation_required|{attempt}|450"
    )
    rejected = response(
        gateway_port, "during accounting freeze", str(uuid.uuid4()), 503
    )[0]
    assert rejected["error"]["code"] == "ACCOUNT_RECONCILIATION_REQUIRED"
    incident = http(management_port, path, opener=finance)[0]
    assert (
        incident["paused"]
        and incident["incident_id"] != tenant
        and not incident["checks"]["wallet_matches"]
    )
    reviewed = dict(recovery_proof, incident_id=incident["incident_id"])
    assert (
        http(management_port, path + "/resume", 409, data=reviewed, opener=finance)[0][
            "code"
        ]
        == "LEDGER_CHECKS_FAILED"
    )
    query(replica, f"UPDATE wallets SET posted=posted-1 WHERE tenant='{tenant}'")
    repaired = http(management_port, path, opener=finance)[0]
    assert all(repaired["checks"].values()) and repaired["paused"]
    assert (
        http(management_port, path + "/resume", data=reviewed, opener=finance)[0][
            "paused"
        ]
        is False
    )
    assert query(replica, pending_query) == f"reconciliation_required|{attempt}|450"
    gateway_readiness(gateway_port, "unavailable")
    assert response(gateway_port, "promoted single node", str(uuid.uuid4()), 503)[0]["error"]["code"] == "BILLING_STORAGE_UNAVAILABLE"
    assert (
        response(gateway_port, "interrupted", unfinished_key, 409, True)[0]["error"][
            "code"
        ]
        == "RESPONSE_NOT_REPLAYABLE"
    )
    assert len(provider_calls) == 2
    seed_replica(replica, replacement, "yue_replacement")
    configure_postgres(replica, "synchronous_standby_names", "FIRST 1 (yue_replacement)")
    gateway_readiness(gateway_port, "ready")
    assert (
        response(gateway_port, "first new request after restore", str(uuid.uuid4()))[0][
            "status"
        ]
        == "completed"
    )
    assert query(replica, wallet_query) == "10999712|450"
    assert query(replacement, wallet_query) == "10999712|450"
    assert (
        query(
            replica, f"SELECT COUNT(*) FROM ledger_recoveries WHERE tenant='{tenant}'"
        )
        == "2"
    )
    assert len(provider_calls) == 3
    print(
        f"Promotion, reconciliation, replacement replica and first verified new charge completed in {time.monotonic()-recover_started:.2f}s in this lab. The promoted standalone primary rejected new billing. Both acknowledged transactions survived and the unknown dispatch stayed held.",
        flush=True,
    )
finally:
    resume_count.set()
    release_fixture.set()
    for p in reversed(service_procs):
        if p.poll() is None:
            p.terminate()
            p.wait(10)
    pool.shutdown(wait=True)
    fixture.shutdown()
    for which in (replacement, replica, primary):
        if (pg_directory[which] / "postmaster.pid").exists():
            try:
                ctl(which, "-m", "fast", "-w", "stop")
            except subprocess.CalledProcessError:
                pass
