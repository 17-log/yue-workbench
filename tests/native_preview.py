#!/usr/bin/env python3
"""Windows and macOS native deployment smoke with isolated synthetic data."""
from __future__ import annotations

import argparse
from contextlib import contextmanager
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from datetime import datetime, timedelta, timezone
import hashlib
import http.cookiejar
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sqlite3
from statistics import quantiles
import subprocess
import sys
import tempfile
from threading import Thread
import time
from urllib.error import HTTPError
import urllib.request
import uuid

@contextmanager
def hold_windows_file(path):
    import ctypes
    from ctypes import wintypes

    kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
    open_file = kernel32.CreateFileW
    open_file.argtypes = (wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, wintypes.LPVOID,
                          wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE)
    open_file.restype = wintypes.HANDLE
    close_handle = kernel32.CloseHandle
    close_handle.argtypes = (wintypes.HANDLE,)
    close_handle.restype = wintypes.BOOL
    # GENERIC_READ, share read/write without DELETE, OPEN_EXISTING.
    handle = open_file(str(path), 0x80000000, 0x3, None, 3, 0, None)
    if handle == ctypes.c_void_p(-1).value:
        raise ctypes.WinError(ctypes.get_last_error())
    try:
        yield
    finally:
        if not close_handle(handle):
            raise ctypes.WinError(ctypes.get_last_error())


def windows_fixture_credential(device, kind):
    import ctypes
    from ctypes import wintypes

    api = ctypes.WinDLL("advapi32", use_last_error=True)
    read = api.CredReadW
    read.argtypes = (wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, ctypes.POINTER(ctypes.c_void_p))
    read.restype = wintypes.BOOL
    free = api.CredFree
    free.argtypes = (ctypes.c_void_p,)
    credential = ctypes.c_void_p()
    if read(f"YUE 企业 AI 工作台:{device}:{kind}", 1, 0, ctypes.byref(credential)):
        class Credential(ctypes.Structure):
            _fields_ = [("flags", wintypes.DWORD), ("kind", wintypes.DWORD),
                        ("target", wintypes.LPWSTR), ("comment", wintypes.LPWSTR),
                        ("written", wintypes.FILETIME), ("size", wintypes.DWORD),
                        ("blob", ctypes.c_void_p)]
        try:
            value = ctypes.cast(credential, ctypes.POINTER(Credential)).contents
            return ctypes.string_at(value.blob, value.size).decode("ascii")
        finally:
            free(credential)
    missing = 1168
    error = ctypes.get_last_error()
    if error != missing:
        raise ctypes.WinError(error)
    return None


def windows_credentials_exist(device, kind):
    return windows_fixture_credential(device, kind) is not None


def check_network_preflight(exe, state):
    class ServiceClock(BaseHTTPRequestHandler):
        def do_GET(self):
            requests.append((self.command, self.path, self.headers.get("Authorization")))
            if self.path != "/api/v1/health":
                self.send_error(404)
                return
            now = datetime.now(timezone.utc) + timedelta(seconds=offset)
            stamp = now.isoformat(timespec="microseconds").replace("+00:00", "Z")
            body = json.dumps({"service": "yue-management", "status": "ready", "server_time": stamp}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_POST(self):
            requests.append((self.command, self.path, self.headers.get("Authorization")))
            self.send_error(500)

        def do_CONNECT(self):
            requests.append((self.command, self.path, self.headers.get("Authorization")))
            self.send_response(407)
            self.send_header("Proxy-Authenticate", 'Basic realm="fixture"')
            self.end_headers()

        def log_message(self, *args):
            pass

    requests = []
    offset = 300
    with ThreadingHTTPServer(("127.0.0.1", 0), ServiceClock) as service:
        thread = Thread(target=service.serve_forever)
        thread.start()
        try:
            address = f"http://127.0.0.1:{service.server_port}"
            command = [str(exe), "-state-dir", str(state), "-no-browser", "-portal", address]
            raw = subprocess.check_output(command + ["network"], timeout=15)
            report = json.loads(raw)
            portal = report["Portal"]
            assert portal["Status"] == "ready" and portal["Route"] == "direct" and portal["Code"] == "CLOCK_SKEW", report
            assert portal["Clock"]["Status"] == "skew" and abs(portal["Clock"]["OffsetSeconds"] - 300) <= 1, report
            assert report["Gateway"]["Status"] == "unconfigured" and address.encode() not in raw and not state.exists(), report
            refused = subprocess.run(command + ["bind"], capture_output=True, timeout=15)
            assert refused.returncode and b"CLOCK_SKEW" in refused.stderr and not (state / "device.json").exists(), refused
            offset = 0
            report = json.loads(subprocess.check_output(command + ["network"], timeout=15))
            assert report["Portal"]["Clock"]["Status"] == "aligned" and "Code" not in report["Portal"], report
            proxy_env = {key: value for key, value in os.environ.items() if key.upper() not in {"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}}
            proxy_address = f"http://fixture:proxy-fixture-secret@127.0.0.1:{service.server_port}"
            for variable in ("HTTPS_PROXY", "ALL_PROXY"):
                raw = subprocess.check_output(command[:-1] + ["https://workbench-fixture.invalid", "network"],
                    env={**proxy_env, variable: proxy_address}, timeout=15)
                report = json.loads(raw)
                assert report["Portal"] == {"Status": "unavailable", "Route": "proxy", "Code": "PROXY_AUTH_REQUIRED"}, report
                assert b"proxy-fixture-secret" not in raw and b"workbench-fixture.invalid" not in raw, report
            assert requests == [("GET", "/api/v1/health", None)] * 3 + [("CONNECT", "workbench-fixture.invalid:443", None)] * 2, requests
        finally:
            service.shutdown()
            thread.join(timeout=5)
    print("Native pre-binding network check was read-only and blocked authorization for a five-minute service-clock mismatch", flush=True)
    print("Native pre-binding check used HTTPS_PROXY and ALL_PROXY and reported CONNECT 407 without exposing endpoint or proxy credentials", flush=True)


def measure_idle(command, state, minutes, cores):
    # The optional performance run uses psutil and Windows Job accounting.
    import psutil

    duration = minutes * 60
    windows = os.name == "nt"
    job = None
    if windows:
        import win32api
        import win32con
        import win32job
        import win32process

    with subprocess.Popen(command + ["sync"], stdin=subprocess.DEVNULL,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                          creationflags=win32con.CREATE_SUSPENDED if windows else 0) as process:
        try:
            agent = psutil.Process(process.pid)
            cpus = len(agent.cpu_affinity()) if hasattr(agent, "cpu_affinity") else psutil.cpu_count()
            if cores:
                allowed = agent.cpu_affinity()
                assert len(allowed) >= cores, allowed
                agent.cpu_affinity(allowed[:cores])
                cpus = cores
            last_heartbeat = json.loads((state / "device.json").read_text(encoding="utf-8"))["HeartbeatSequence"]
            if windows:
                job = win32job.CreateJobObject(None, "")
                limits = win32job.QueryInformationJobObject(job, win32job.JobObjectExtendedLimitInformation)
                limits["BasicLimitInformation"]["LimitFlags"] |= win32job.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
                win32job.SetInformationJobObject(job, win32job.JobObjectExtendedLimitInformation, limits)
                with closing(win32api.OpenProcess(win32con.PROCESS_SET_QUOTA | win32con.PROCESS_TERMINATE, False, process.pid)) as handle:
                    win32job.AssignProcessToJobObject(job, handle)
                (thread,) = agent.threads()
                with closing(win32api.OpenThread(win32con.THREAD_SUSPEND_RESUME, False, thread.id)) as handle:
                    assert win32process.ResumeThread(handle) == 1
            start = time.monotonic()
            initial = agent.cpu_times()
            rss_samples = []
            print(f"Native idle measurement started for {minutes} minutes with {cpus} logical CPUs", flush=True)
            while time.monotonic() < start + duration:
                if process.poll() is not None:
                    raise RuntimeError(f"Deployer exited during idle measurement ({process.returncode})")
                working_set = agent.memory_info().rss
                if windows:
                    for child in agent.children(recursive=True):
                        try:
                            working_set += child.memory_info().rss
                        except psutil.NoSuchProcess:
                            pass
                rss_samples.append(working_set)
                time.sleep(min(5, max(0, start + duration - time.monotonic())))
            elapsed = time.monotonic() - start
            if windows:
                usage = win32job.QueryInformationJobObject(job, win32job.JobObjectBasicAccountingInformation)
                cpu_seconds = (usage["TotalUserTime"] + usage["TotalKernelTime"]) / 10_000_000
                processes = usage["TotalProcesses"]
                assert processes > 1, usage
            else:
                final = agent.cpu_times()
                cpu_seconds = (final.user - initial.user) + (final.system - initial.system)
                processes = 1
            beats = json.loads((state / "device.json").read_text(encoding="utf-8"))["HeartbeatSequence"] - last_heartbeat
            assert beats >= max(1, minutes // 2), beats
            return {
                "seconds": elapsed, "cpu_count": cpus, "heartbeats": beats,
                "process_scope": "windows_job" if windows else "deployer_only",
                "processes": processes,
                "cpu_seconds": cpu_seconds,
                "cpu_one_core_percent": 100 * cpu_seconds / elapsed,
                "cpu_percent": 100 * cpu_seconds / elapsed / cpus,
                "rss_p95_bytes": quantiles(rss_samples, n=100, method="inclusive")[94],
                "rss_samples_bytes": rss_samples,
            }
        finally:
            if job is not None:
                job.Close()
            if process.poll() is None:
                process.terminate()
                process.wait(timeout=10)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--server", type=Path, required=True)
    delivery = parser.add_mutually_exclusive_group(required=True)
    delivery.add_argument("--agent", type=Path)
    delivery.add_argument("--setup", type=Path)
    delivery.add_argument("--app-zip", type=Path)
    parser.add_argument("--state-parent", "--windows-temp", dest="state_parent", type=Path, required=True)
    parser.add_argument("--port", type=int, default=8783)
    parser.add_argument("--trace", action="store_true")
    parser.add_argument("--support", action="store_true", help="exercise a scoped support case and diagnostic preview")
    parser.add_argument("--verify-signed", action="store_true", help="check platform signatures on the distribution and installed files")
    parser.add_argument("--release-runtime", type=Path, help="official Codex platform npm archive for the signed rollout smoke")
    parser.add_argument("--runtime-transfer-fixture", action="store_true", help="interrupt and corrupt transfers using the isolated artifact store")
    parser.add_argument("--system-context-fixture", action="store_true", help="compare the installed Windows client and Setup under SYSTEM")
    parser.add_argument("--gateway-independence-fixture", action="store_true", help="stop management and gateway independently using the next port for the gateway")
    parser.add_argument("--network-preflight-fixture", action="store_true", help="check the installed deployer's readiness and clock skew before device binding")
    parser.add_argument("--deployment-funnel-fixture", action="store_true", help="follow the guided installer and count evidence-backed deployment stages")
    parser.add_argument("--desktop-profile-fixture", action="store_true", help="exercise command-backed Codex auth with a disposable config and the native credential store")
    parser.add_argument("--rebind-fixture", action="store_true", help="exercise Windows tenant switching, credential withdrawal and workspace isolation")
    parser.add_argument("--config-recovery-fixture", action="store_true", help="restore malformed TOML from a verified signed configuration snapshot")
    parser.add_argument("--performance-report", type=Path, help="write timings for a fresh signed deployment and stop after its business sample")
    parser.add_argument("--idle-minutes", type=int, default=0, help="sample idle CPU and RSS after deployment (requires psutil and pywin32 on Windows)")
    parser.add_argument("--idle-cores", type=int, default=0, help="restrict the measured Windows deployer's CPU affinity")
    parser.add_argument("--sample-protocol-fixture", action="store_true", help="inject Responses faults through an isolated loopback fixture")
    parser.add_argument("--skill-evidence-fixture", action="store_true", help="check native Codex discovery and version-scoped sample evidence")
    parser.add_argument("--document-sample-fixture", action="store_true", help="verify the built-in document digest and its independent settlement")
    parser.add_argument("--windows-cleanup-proxy", type=Path,
                        help="exercise both NSIS uninstall choices using a native callback for the disposable state")
    parser.add_argument("--skill-activity-fixture", action="store_true", help="check that native skill evidence appears as separate statistics")
    parser.add_argument("--task-replay-proxy", type=Path, help="exercise ten signed task deliveries and lost final receipts through a loopback proxy")
    parser.add_argument("--trust-fixture", type=Path, help="offline test root, two demo seeds and trust bundles for this portal origin")
    parser.add_argument("--upgrade-from", type=Path, help="older Windows installer to use for binding before an in-place upgrade")
    parser.add_argument("--upgrade-server-from", type=Path, help="older server to initialize and populate the database before upgrading")
    parser.add_argument("--root-upgrade-setup", type=Path, help="Windows installer with a replacement offline root")
    args = parser.parse_args()
    if args.config_recovery_fixture and not args.release_runtime:
        parser.error("--config-recovery-fixture requires a signed release runtime fixture")
    if args.rebind_fixture and (os.name != "nt" or not args.setup or not args.release_runtime or not args.desktop_profile_fixture or args.windows_cleanup_proxy):
        parser.error("--rebind-fixture requires a Windows installer, official runtime and desktop-profile fixture")
    base = f"http://127.0.0.1:{args.port}"
    split_gateway = args.gateway_independence_fixture or args.sample_protocol_fixture
    gateway_base = f"http://127.0.0.1:{args.port+1}" if split_gateway else base
    gateway_port = args.port + (2 if args.sample_protocol_fixture else 1)
    is_mac = sys.platform == "darwin"
    packaging = Path(__file__).resolve().parents[1] / "packaging"
    if args.verify_signed and (args.agent or (not is_mac and os.name != "nt")):
        parser.error("--verify-signed requires a native Windows installer or macOS app archive")
    if args.verify_signed and is_mac and not os.environ.get("YUE_MAC_TEAM_ID"):
        parser.error("--verify-signed requires YUE_MAC_TEAM_ID on macOS")
    if args.verify_signed and not args.trust_fixture:
        parser.error("--verify-signed requires --trust-fixture for the root embedded in the installer")
    if args.upgrade_from and (not args.setup or not args.trust_fixture):
        parser.error("--upgrade-from requires --setup and --trust-fixture")
    if args.upgrade_server_from and not args.upgrade_from:
        parser.error("--upgrade-server-from requires --upgrade-from")
    if args.root_upgrade_setup and (not args.setup or not args.trust_fixture):
        parser.error("--root-upgrade-setup requires --setup and --trust-fixture")
    if args.trust_fixture and not args.release_runtime:
        parser.error("--trust-fixture requires --release-runtime")
    if args.runtime_transfer_fixture and not args.release_runtime:
        parser.error("--runtime-transfer-fixture requires --release-runtime")
    if args.skill_evidence_fixture and not args.release_runtime:
        parser.error("--skill-evidence-fixture requires --release-runtime")
    if args.document_sample_fixture and not args.release_runtime:
        parser.error("--document-sample-fixture requires --release-runtime")
    if args.skill_activity_fixture and not args.skill_evidence_fixture:
        parser.error("--skill-activity-fixture requires --skill-evidence-fixture")
    if args.windows_cleanup_proxy and (not args.setup or not args.release_runtime or args.trust_fixture):
        parser.error("--windows-cleanup-proxy requires --setup and --release-runtime with preview trust")
    if args.task_replay_proxy and (not args.release_runtime or args.upgrade_from):
        parser.error("--task-replay-proxy requires --release-runtime and a fresh installation")
    if args.system_context_fixture and (os.name != "nt" or not args.setup or args.upgrade_from):
        parser.error("--system-context-fixture requires a fresh Windows Setup run from an elevated testing account")
    if args.performance_report and (not args.release_runtime or args.upgrade_from or args.task_replay_proxy):
        parser.error("--performance-report requires a fresh signed release without the replay fixture")
    if args.deployment_funnel_fixture and (not args.release_runtime or not (args.setup or args.app_zip) or args.upgrade_from or args.performance_report):
        parser.error("--deployment-funnel-fixture requires a fresh installation package and --release-runtime")
    if args.desktop_profile_fixture and (not args.release_runtime or args.performance_report):
        parser.error("--desktop-profile-fixture requires --release-runtime and a completed smoke")
    if args.idle_minutes < 0 or (args.idle_minutes and not args.performance_report):
        parser.error("--idle-minutes requires a performance report and a positive duration")
    if args.idle_cores < 0 or (args.idle_cores and (not args.idle_minutes or os.name != "nt")):
        parser.error("--idle-cores requires Windows and an idle measurement")

    def verify_authenticode(file):
        subprocess.run(["powershell.exe", "-NoProfile", "-NonInteractive", "-File",
                        str(packaging / "windows-authenticode.ps1"), "-Action", "Verify", "-Path", str(file)],
                       check=True, timeout=90)

    label = "macOS" if is_mac else "Windows"
    environment = {key:value for key,value in os.environ.items() if not key.startswith("YUE_")}
    code = secrets.token_urlsafe(32)
    cookie_jar = http.cookiejar.CookieJar()
    client = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(cookie_jar))

    def send(path, data=None, method=None, *, opener=client, version=None, status=None, contract=False, preview_sha=None):
        headers = {"Origin": base, "Idempotency-Key": str(uuid.uuid4())}
        route = path.partition("?")[0]
        if not contract and (route == "/api/v1/devices" or re.fullmatch(r"/api/v1/devices/[^/]+/tasks",route) or re.fullmatch(r"/api/v1/tasks/[^/]+(?:/cancel)?",route)):
            headers["Accept"] = "application/vnd.yue.device-legacy+json"
        if route == "/api/v1/skills":
            headers["Accept"] = "application/vnd.yue.skill-directory+json"
        if version is not None:
            headers["If-Match"] = f'"{version}"'
        if preview_sha is not None:
            headers["X-YUE-Release-Preview"] = preview_sha
        if data is not None:
            data = json.dumps(data).encode()
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(base + path, data, headers, method=method)
        try:
            with opener.open(req, timeout=12) as result:
                if status is not None:
                    raise AssertionError(f"Expected HTTP {status} from {path}, got {result.status}")
                return json.load(result)
        except HTTPError as error:
            detail = error.read().decode(errors="replace")
            if error.code == status:
                return json.loads(detail)
            raise RuntimeError(f"{method or req.get_method()} {path}: HTTP {error.code}; {detail}") from error

    with tempfile.TemporaryDirectory(prefix="yue-server-") as db, tempfile.TemporaryDirectory(prefix="YUE 技术验收 ", dir=args.state_parent) as native:
        backend_port = args.port + 4 if args.task_replay_proxy else args.port
        common = [str(args.server.resolve()), "-demo", "-public-url", base,
                  "-listen", f"127.0.0.1:{backend_port}", "-data-dir", db]
        if args.deployment_funnel_fixture:
            common += ["-downloads", str((args.setup or args.app_zip).resolve().parent)]
        if split_gateway:
            common += ["-mode", "management", "-gateway-url", gateway_base]
        if args.upgrade_server_from:
            common[0] = str(args.upgrade_server_from.resolve())
        server_environment = {**environment, "YUE_SYNTHETIC_TRACE": "1" if args.trace else "0"}

        def set_signing_epoch(epoch):
            fixture = args.trust_fixture.resolve()
            server_environment.update(
                YUE_TRUST_ROOT=(fixture / ("root-2.pub" if epoch == 5 else "root.pub")).read_text().strip(),
                YUE_SIGNING_TRUST_FILE=str(fixture / f"trust-{epoch}.json"),
                YUE_DEMO_SIGNING_SEED_FILE=str(fixture / ("old.seed" if epoch == 1 else "new.seed")),
            )

        if args.trust_fixture:
            if args.upgrade_from:
                shutil.copyfile(args.trust_fixture / "old.seed", Path(db) / "test-signing-key.ed25519")
            else:
                set_signing_epoch(1)
        if args.verify_signed:
            if is_mac:
                subprocess.run(["/bin/bash", "-e", "-c", 'source "$1"; mac_verify_team "$2" "$3"',
                                "verify", str(packaging / "macos/notarize.sh"), common[0], os.environ["YUE_MAC_TEAM_ID"]],
                               check=True, timeout=90)
            else:
                verify_authenticode(Path(common[0]))
                if args.upgrade_server_from:
                    verify_authenticode(args.server.resolve())
                verify_authenticode(args.setup.resolve())
        subprocess.run(common + ["-init"], env={**server_environment,"YUE_BOOTSTRAP_CODE":code},
                       check=True, stdout=subprocess.DEVNULL)
        workspace = Path(native)
        install_dir = workspace / "程序 安装"
        start_setup = time.perf_counter()
        if args.setup:
            if os.name != "nt":
                raise RuntimeError("--setup requires native Windows Python")
            import winreg
            try:
                with winreg.OpenKey(winreg.HKEY_CURRENT_USER, r"Software\YUE Workbench"):
                    raise RuntimeError("An existing YUE installation is present. Use a clean user for setup smoke.")
            except FileNotFoundError:
                pass
            def install_setup(path):
                setup_path = path.resolve()
                subprocess.run(f'"{setup_path}" /S /D={install_dir}',executable=str(setup_path),check=True,timeout=120)
            install_setup(args.upgrade_from or args.setup)
            exe = install_dir / "YUE-Workbench.exe"
            if args.verify_signed and not args.upgrade_from:
                verify_authenticode(exe)
                verify_authenticode(install_dir / "Uninstall.exe")
            if not (install_dir / "THIRD-PARTY-NOTICES.txt").is_file():
                raise RuntimeError("Missing packaged source notices")
            print("Native NSIS per-user installer passed", flush=True)
        elif args.app_zip:
            if not is_mac:
                raise RuntimeError("--app-zip requires a native macOS environment")
            subprocess.run(["/usr/bin/ditto","-x","-k",str(args.app_zip.resolve()),str(install_dir)],check=True,timeout=120)
            bundle = install_dir / "YUE Workbench.app"
            if args.verify_signed:
                subprocess.run(["/bin/bash", "-e", "-c", 'source "$1"; mac_verify_bundle "$2" "$3"',
                                "verify", str(packaging / "macos/notarize.sh"), str(bundle), os.environ["YUE_MAC_TEAM_ID"]],
                               check=True, timeout=90)
            app = bundle / "Contents"
            exe = app / "MacOS" / "YUE-Workbench"
            launcher = app / "MacOS" / "YUE-Launcher"
            if not os.access(launcher, os.X_OK) or not (app / "Resources" / "THIRD-PARTY-NOTICES.txt").is_file():
                raise RuntimeError("Incomplete macOS application bundle")
            launched_version = subprocess.check_output([str(launcher), "--check"], timeout=15)
            agent_version = subprocess.check_output([str(exe), "-version"], timeout=15)
            assert launched_version == agent_version and launched_version.startswith(b"YUE Workbench "), launched_version
            print("Native macOS application bundle extracted and launcher reached the matching deployer", flush=True)
        else:
            exe = workspace / ("YUE-Workbench" if is_mac else "YUE-Workbench.exe")
            shutil.copy2(args.agent, exe)
        setup_seconds = time.perf_counter() - start_setup
        state = workspace / "部署 状态"
        native_state = str(state) if os.name == "nt" or is_mac else subprocess.check_output(
            ["wslpath","-w",str(state)], text=True).strip()
        cmd = [str(exe), "-state-dir", native_state]
        if (args.setup or args.app_zip) and not args.upgrade_from:
            first_menu = subprocess.check_output(
                [str(exe), "-state-dir", str(workspace / "首次菜单 状态")], input=b"0\n", timeout=15
            ).decode("utf8")
            assert "未绑定设备" in first_menu and "10 首次部署引导" in first_menu and "接续码" in first_menu, first_menu
            assert "同步设备任务" not in first_menu and "应用桌面企业配置" not in first_menu, first_menu
            print(f"{label} unbound menu directs employees to the deployment guide", flush=True)
        def open_server():
            return subprocess.Popen(common, stdout=subprocess.DEVNULL, env=server_environment)

        def open_gateway():
            return subprocess.Popen([str(args.server.resolve()),"-demo","-mode","gateway",
                "-public-url",base,"-gateway-url",gateway_base,"-listen",f"127.0.0.1:{gateway_port}","-data-dir",db],
                stdout=subprocess.DEVNULL,env=server_environment)

        def wait_ready(process=None, origin=base):
            process = process or server
            for _ in range(50):
                if process.poll() is not None:
                    raise RuntimeError(f"Server exited with code {process.returncode}")
                try:
                    with urllib.request.urlopen(origin+"/health",timeout=2) as response:
                        if response.status==200:
                            return
                except OSError:
                    time.sleep(.3)
            raise RuntimeError("Timed out waiting for the Workbench server")

        def rotate_server(epoch):
            nonlocal server
            server.terminate()
            server.wait(timeout=10)
            set_signing_epoch(epoch)
            server = open_server()
            wait_ready()

        server = open_server()
        task_proxy = None
        gateway_server = None
        protocol_fixture = None
        device = ""
        uninstalled = False
        try:
            if args.task_replay_proxy:
                replay_dir = workspace / "task-replay"
                replay_dir.mkdir()
                task_proxy = subprocess.Popen([str(args.task_replay_proxy.resolve()), "-listen", f"127.0.0.1:{args.port}",
                    "-upstream", f"127.0.0.1:{backend_port}", "-dir", str(replay_dir)], env=environment)
            wait_ready()
            if split_gateway:
                gateway_server = open_gateway()
                wait_ready(gateway_server,f"http://127.0.0.1:{gateway_port}")
            if args.sample_protocol_fixture:
                from sample_protocol_fixture import SampleProtocolFixture
                protocol_fixture = SampleProtocolFixture(args.port+1,gateway_port)
            send("/preview/login",{"code":code})
            report = json.loads(subprocess.check_output(cmd+["probe"]).decode())
            print(f"{label} native probe:", report, flush=True)
            assert report["OS"] == ("macos" if is_mac else "windows"), report
            if args.system_context_fixture:
                assert report["Account"]=="user" and report["StateLocation"]=="custom",report
                assert report["Result"]=="candidate" and report["RuntimeState"]=="missing",report
                assert report["NativeArch"]=="amd64" and not state.exists(),report
                system_dir = workspace / "SYSTEM 验收"
                system_dir.mkdir()
                script = Path(__file__).with_name("windows-context.ps1")
                native_system = subprocess.check_output(["powershell.exe","-NoProfile","-NonInteractive","-File",
                    str(script),"-Agent",str(exe),"-Setup",str(args.setup.resolve()),"-FixtureRoot",str(system_dir)],timeout=70)
                system = json.loads(native_system.decode(errors="replace"))
                assert "Error" not in system,system
                assert system["Account"]=="system" and system["Code"]=="OS_USER_UNSUPPORTED",system
                assert system["Result"]=="unsupported" and system["StateLocation"]=="unavailable",system
                assert system["ReportedRuntime"]=="unchecked" and system["ProbeExit"]==0,system
                assert system["Build"]==report["Build"] and system["NativeArch"]==report["NativeArch"],system
                assert system["BindExit"]!=0 and system["BindDenied"] and system["SetupExit"]==5,system
                assert system["NoStateWrites"] and system["NoInstallWrites"] and system["RegistryUnchanged"],system
                print("SYSTEM native probe and write checks:",system,flush=True)
            if args.network_preflight_fixture:
                check_network_preflight(exe, workspace / "network-preflight")
            start_bind = time.perf_counter()
            bind_action = "bind"
            if args.deployment_funnel_fixture:
                target = "windows-x64" if not is_mac else "macos-" + ("x64" if report["Arch"] == "amd64" else "arm64")
                other = "windows-x64" if is_mac else "macos-arm64"
                pending = next(item for item in send("/api/v1/deployment-options")["items"] if item["target"] == target)
                assert pending["installer"] == "preview" and pending["approved_builds"] == [], pending
                start = {"slot": str(uuid.uuid4()), "target": target}
                attempt = send("/api/v1/deployment-attempts", start)
                assert send("/api/v1/deployment-attempts", start) == attempt
                with client.open(base + attempt["download_url"], timeout=60) as download, (args.setup or args.app_zip).open("rb") as package:
                    assert hashlib.sha256(download.read()).hexdigest() == hashlib.file_digest(package, "sha256").hexdigest()
                refused = send("/api/v1/deployment-attempts", {**start, "target": other})
                rejected = subprocess.run(cmd + ["-no-browser", "-portal", base, "onboard"],
                                          input=(refused["code"] + "\n").encode(), capture_output=True, timeout=25)
                assert rejected.returncode and b"unsupported" in rejected.stdout and not state.exists(), rejected
                assert refused["attempt_id"].encode() in rejected.stdout and b"INSTALLER_TARGET_MISMATCH" in rejected.stdout
                assert refused["code"].encode() not in rejected.stdout + rejected.stderr
                handoff = send("/api/v1/deployment-attempts/" + refused["attempt_id"])
                assert handoff["last_precheck_code"] == "INSTALLER_TARGET_MISMATCH" and not handoff.get("device_id"), handoff
                stats = send("/api/v1/tenant/deployment-funnel")["summary"]
                assert stats["started"] == 2 and stats["outcomes"]["unsupported"] == 1 and stats["stages"]["download_started"] == 1, stats
                bind_action = "onboard"

            process = subprocess.Popen(cmd+["-no-browser","-portal",base,bind_action],
                                       stderr=subprocess.STDOUT, stdout=subprocess.PIPE,
                                       stdin=subprocess.PIPE if args.deployment_funnel_fixture else None)
            if args.deployment_funnel_fixture:
                process.stdin.write((attempt["code"] + "\n").encode())
                process.stdin.flush()
            authorization = user_code = None
            bind_lines = []
            for line in process.stdout:
                line = line.decode(errors="replace")
                if "authorize=" not in line and "验证码" not in line:
                    bind_lines.append(line.strip())
                found = re.search(r'\?authorize=([0-9a-f-]{36})',line)
                if found:
                    authorization = found[1]
                found = re.search(r'验证码\s+([A-Z0-9]{8})',line)
                if found:
                    user_code = found[1]
                if authorization and user_code:
                    send("/api/v1/device-authorizations/confirm",
                         {"authorization_id":authorization,"user_code":user_code,"decision":"approve"})
                    break
            remaining = process.communicate(timeout=30)[0].decode(errors="replace")
            if process.returncode:
                raise RuntimeError(f"{label} bind failed ({process.returncode}): {remaining} {bind_lines}")
            bind_seconds = time.perf_counter() - start_bind
            device, = [item["device_id"] for item in send("/api/v1/devices")["items"]]
            print(f"{label} signed in and bound via native credential storage", flush=True)
            if (args.setup or args.app_zip) and not args.upgrade_from:
                bound_menu = subprocess.check_output(cmd, input=b"0\n", timeout=15).decode("utf8")
                assert "已绑定 " + base in bound_menu and "同步设备任务" in bound_menu, bound_menu
                assert "应用桌面企业配置" in bound_menu and "首次部署引导" not in bound_menu, bound_menu
                print(f"{label} bound menu exposes task sync and desktop configuration", flush=True)
            if args.deployment_funnel_fixture:
                resumed = send("/api/v1/deployment-attempts", start)
                assert resumed["attempt_id"] == attempt["attempt_id"] and resumed["bound"] and "code" not in resumed, resumed
            device_path = f"/api/v1/devices/{device}"
            def read_state():
                return json.loads((state / "device.json").read_text(encoding="utf-8"))

            if args.windows_cleanup_proxy:
                import tomllib
                fixture_tenant = read_state()["Tenant"]
                config_before = """model = 'employee-model'
model_provider = 'employee'
check_for_update_on_startup = true
[model_providers.employee]
name = 'Personal provider'
base_url = 'https://example.invalid/v1'
wire_api = 'responses'
[mcp_servers.personal]
command = 'employee-personal-tool'
enabled = false
"""
                config_path = state / "profiles" / fixture_tenant / "config.toml"
                config_path.parent.mkdir(parents=True, exist_ok=True)
                config_path.write_text(config_before, encoding="utf-8")

            def check_epoch(epoch):
                enrolled = read_state()
                assert enrolled["Device"] == device and enrolled["TrustSequence"] == epoch
                assert enrolled["TrustDigest"]
                return enrolled["PublicKey"]

            if args.upgrade_from:
                legacy_task = send(device_path+"/tasks",{"action":"probe","reason":"legacy lease before in-place upgrade","payload":{}})
                subprocess.run(cmd+["-once","sync"],check=True,timeout=25)
                previous = next(t for t in send(device_path+"/tasks")["items"] if t["task_id"]==legacy_task["task_id"])
                assert previous["state"] == "succeeded", previous
                print("Old installer read device policy and completed its legacy lease against the new server",flush=True)
                original = read_state()
                assert original.get("TrustSequence", 0) == 0
                common[0] = str(args.server.resolve())
                rotate_server(1)
                install_setup(args.setup)
                if args.verify_signed:
                    verify_authenticode(exe)
                    verify_authenticode(install_dir / "Uninstall.exe")
                upgraded = json.loads(subprocess.check_output(cmd+["probe"]))
                assert upgraded["Agent"] != report["Agent"], upgraded
                report = upgraded
                subprocess.run(cmd+["-once","sync"],check=True,timeout=25)
                assert check_epoch(1) == original["PublicKey"]
                print(f"Native in-place upgrade preserved device binding and adopted offline trust ({report['Agent']})",flush=True)
                if args.upgrade_server_from:
                    migrated = send("/api/v1/tasks/"+legacy_task["task_id"]+"/events")["items"]
                    assert [event["sequence"] for event in migrated] == [1,2], migrated
                    print("Server upgrade migrated the populated task history without changing event order",flush=True)
            if args.trust_fixture:
                first_key = check_epoch(1)
            skills = send("/api/v1/skills")["items"]
            meeting = next(s for s in skills if s["slug"]=="yue-meeting-notes")
            def meeting_observation():
                return next(row for row in send(device_path+"/installations")["items"] if row["skill_id"]==meeting["skill_id"])
            def run_task(action, task_id, answers=b"y\n", expected="succeeded", replayed=False, display_check=None):
                result = subprocess.run(cmd+["-once","sync"], input=answers, stdout=subprocess.PIPE,
                                        stderr=subprocess.STDOUT, timeout=750)
                status = next(t for t in send(device_path+"/tasks")["items"] if t["task_id"]==task_id)
                display = result.stdout.decode(errors="replace").replace(native_state,"<state>")
                print(action,status["state"],display,flush=True)
                if status["state"]!=expected or result.returncode:
                    raise RuntimeError(f"Task {action} failed with {status.get('error')}")
                if display_check is not None:
                    display_check(display)
                if replayed:
                    assert "补报任务结果" in display and "确认执行" not in display,display
                elif args.system_context_fixture and action=="apply_release" and expected=="succeeded":
                    assert "预检 supported" in display,display
                return status

            support_path = None
            if args.support:
                failure = send(device_path+"/tasks",{"action":"validate_sample","reason":"synthetic missing skill fault","payload":{}})
                run_task("validate_sample",failure["task_id"],expected="failed")
                case = send("/api/v1/support/cases",{"source_task_id":failure["task_id"]})
                private_dir = state / "workspaces" / read_state()["Tenant"] / "employee-private-fixture"
                private_dir.mkdir(parents=True)
                private_file = private_dir / "employee-private-file.txt"
                markers = ("diagnostic-private@example.test", "C:\\private\\synthetic-path", "CANARY_SUPPORT_CREDENTIAL_2026")
                private_data = "\n".join(markers).encode()
                private_file.write_bytes(private_data)
                fixture_log = state / "logs" / "diagnostic-privacy-fixture.log"
                fixture_log.parent.mkdir(exist_ok=True)
                fixture_log.write_bytes(private_data)
                support_path = "/api/v1/support/cases/"+case["case_id"]
                supporter_code = secrets.token_urlsafe(32)
                tenant = send("/api/v1/me")["tenant_id"]
                subprocess.run(common+["-add-support-operator",tenant],env={
                    **server_environment,"YUE_SUPPORT_OPERATOR_NAME":"Synthetic support","YUE_SUPPORT_OPERATOR_CODE":supporter_code,
                },check=True)
                supporter = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
                send("/preview/login",{"code":supporter_code},opener=supporter)
                operator_id = send("/api/v1/me",opener=supporter)["member_id"]
                send(support_path,opener=supporter,status=404)
                send(support_path+"/grant",{"operator_id":operator_id,"expires_in_hours":1,"reason":"synthetic case only"})
                collection = {"profile":"environment","reason":"technical verification"}
                declined = send(support_path+"/collect",collection,opener=supporter)
                run_task("collect_diagnostics",declined["task_id"],answers=b"y\nn\n",expected="canceled")
                assert not send(support_path+"/diagnostics",opener=supporter)["items"]
                accepted = send(support_path+"/collect",collection,opener=supporter)
                previews = []
                def check_preview(display):
                    _, title, fields = display.partition("待上传字段")
                    assert title and all(marker not in display for marker in markers), display
                    previews.append(json.JSONDecoder().raw_decode(fields.lstrip())[0])
                run_task("collect_diagnostics",accepted["task_id"],answers=b"y\ny\n",display_check=check_preview)
                [package] = send(support_path+"/diagnostics",opener=supporter)["items"]
                package_path = support_path+"/diagnostics/"+package["package_id"]
                ticket = send(package_path+"/download-ticket",{"reason":"check approved summary"},opener=supporter)
                diagnostic_path = ticket["archive_url"].removeprefix(base)
                diagnostic = send(diagnostic_path,opener=supporter)
                assert diagnostic["os_build"]==report["Build"] and diagnostic["profile"]=="environment",diagnostic
                assert set(diagnostic)=={"schema_version","profile","os","arch","os_build","deployer_version","client_present","precheck",
                                         "error_code","stage","retryable","user_action","trace_id"}
                assert previews==[diagnostic] and diagnostic["schema_version"]==2, diagnostic
                assert diagnostic["stage"]=="validating" and diagnostic["trace_id"]==failure["task_id"], diagnostic
                assert {key:diagnostic[key] for key in case["failure"]}==case["failure"], diagnostic
                assert all(marker not in "\n".join(map(str, diagnostic.values())) for marker in markers)
                assert private_file.read_bytes()==private_data and fixture_log.read_bytes()==private_data
                send(support_path+"/revoke-grant",{"operator_id":operator_id,"reason":"test grant revocation"})
                send(diagnostic_path,opener=supporter,status=404)
                send(package_path,{"reason":"test early deletion"},method="DELETE")
                send(package_path+"/download-ticket",{"reason":"check deleted summary"},status=410)
                assert send(support_path)["status"]=="open"
                print("Support preview matched the downloaded diagnostic and case failure context. Private markers were omitted; consent, revoked access and early deletion passed.",flush=True)

            rollout = None
            if args.release_runtime:
                release_code = secrets.token_urlsafe(32)
                tenant = send("/api/v1/me")["tenant_id"]
                subprocess.run(common + ["-add-release-operator",tenant], env={
                    **server_environment,"YUE_RELEASE_OPERATOR_NAME":"Synthetic release operator","YUE_RELEASE_OPERATOR_CODE":release_code
                },check=True)
                publisher = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
                def release_api(path, data=None, **options):
                    return send("/api/v1/platform"+path,data,opener=publisher,**options)

                send("/preview/login",{"code":release_code},opener=publisher)
                send("/api/v1/platform/artifacts",status=403)
                assert send("/api/v1/me",opener=publisher)["role"]=="release"
                os_name = "macos" if is_mac else "windows"
                arch = "x64" if report["Arch"]=="amd64" else report["Arch"]
                support = [{"os":os_name,"arch":arch,"approved_builds":[report["Build"]]}]
                codex_version, adapter = "0.172.0", "codex-local-skills"
                model, price = "yue-demo-text", "demo-cny-1"

                def upload(kind, version, source, file):
                    with file.open("rb") as raw:
                        digest = hashlib.file_digest(raw,"sha256").hexdigest()
                    created = release_api("/artifacts",{
                        "kind":kind,"version":version,"display_name":file.name,"source_reference":source,
                        "license_reference":"synthetic verification or accompanying notices","sha256":digest,"size_bytes":file.stat().st_size,
                    })
                    with file.open("rb") as data:
                        req = urllib.request.Request(created["upload"]["upload_url"],data,method="PUT",headers={
                            "Content-Length":str(file.stat().st_size),"Content-Type":"application/octet-stream",
                        })
                        try:
                            with publisher.open(req,timeout=600) as response:
                                assert response.status==204
                        except HTTPError as error:
                            raise RuntimeError(f"Upload {kind} failed: {error.code} {error.read().decode(errors='replace')}") from error
                    return release_api("/artifacts/"+created["artifact"]["id"])

                config = workspace/"managed-release.json"
                config.write_text(json.dumps({"schema_version":1,"adapter_id":adapter,"model":model,
                    "sandbox_mode":"workspace-write","reasoning_effort":"low"}),encoding="utf-8")
                deployer = upload("deployer",report["Agent"],"native package build",args.setup or args.app_zip or args.agent)
                approved_client = upload("client",codex_version,"https://www.npmjs.com/package/@openai/codex",args.release_runtime)
                configuration = upload("configuration","1","synthetic managed policy",config)
                components = [deployer,approved_client,configuration]
                attestation = workspace/"compatibility.json"
                evidence = {"schema_version":1,"synthetic":True,"kind":"compatibility","outcome":"passed",
                    "evidence_reference":"native synthetic fixture exercising approval gates","model":model,"price_version":price}
                attestation.write_text(json.dumps({**evidence,"verified_artifact_sha256":[a["sha256"] for a in components],
                    "os_support":support,"checks":["artifact_signature","business_sample"]}),encoding="utf-8")
                proof = upload("test_report","1","native smoke fixture",attestation)
                for artifact in components:
                    release_api("/artifacts/"+artifact["id"]+"/approve",{
                        "expected_sha256":artifact["sha256"],"test_report_ids":[proof["id"]],"reason":"native synthetic smoke",
                    },version=artifact["record_version"])
                deployer_target = {"os": support[0]["os"], "arch": support[0]["arch"], "deployer_artifact_id": deployer["id"]}
                definition = {"version":"1.0.0","deployer_artifacts":[deployer_target],
                    "adapter_versions":[{"adapter_id":adapter,"version":codex_version}],"client_artifact_ids":[approved_client["id"]],
                    "os_support":support,"configuration_schema_version":1,"configuration_artifact_id":configuration["id"],
                    "locked_skill_version_ids":[meeting["skill_version_id"]],"dependency_artifact_ids":[],"test_report_ids":[proof["id"]],
                    "known_issues":[],"recovery_strategy":"managed_state_rollback","reason":"release smoke"}
                review = release_api("/releases/preview",definition)
                assert review["platforms"][0]["deployer"]["id"] == deployer["id"] and review["platforms"][0]["runtime"]["id"] == approved_client["id"]
                release = release_api("/releases",definition,preview_sha=review["preview_sha256"])
                assert release["release_mode"] == "demonstration" and release["deployer_artifacts"] == [deployer_target], release
                if args.deployment_funnel_fixture:
                    available = next(item for item in send("/api/v1/deployment-options")["items"] if item["target"] == target)
                    assert available["approved_builds"] == [report["Build"]], available
                rollout = release_api("/rollouts",{"release_id":release["id"],"stage":"internal","device_ids":[device],"reason":"native smoke cohort"})
                rollout_path = "/rollouts/"+rollout["id"]
                paused = release_api(rollout_path+"/pause",{"reason":"pause before any lease"},version=rollout["version"])
                install_payload = {"release_id":release["id"],"client_artifact_id":approved_client["id"]}
                def contract_task(action, payload, status=None):
                    return send(device_path+"/tasks",{"action":action,"reason":"standalone approved action","payload":payload},
                                status=status,contract=True)
                blocked_install = contract_task("install_client",install_payload,status=409)
                assert blocked_install["code"]=="ROLLOUT_PAUSED",blocked_install
                subprocess.run(cmd+["-once","sync"],check=True,timeout=25)
                queued, = [item for item in send(device_path+"/tasks")["items"] if item["action"]=="apply_release"]
                assert queued["state"]=="queued",queued
                release_api(rollout_path+"/resume",{"reason":"missing retest"},version=paused["version"],status=422)
                rollout_report = workspace/"rollout-retest.json"
                rollout_report.write_text(json.dumps({**evidence,"kind":"rollout","release_id":release["id"],
                    "rollout_id":rollout["id"],"checks":["business_sample","wallet_reconcile"]}),encoding="utf-8")
                resolution = upload("test_report","1","synthetic pause retest fixture",rollout_report)
                resumed = release_api(rollout_path+"/resume",{"reason":"retest submitted","evidence_report_ids":[resolution["id"]]},version=paused["version"])
                if args.deployment_funnel_fixture:
                    expired = queued["task_id"]
                    with closing(sqlite3.connect(Path(db) / "workbench.db")) as conn, conn:
                        assert conn.execute("UPDATE tasks SET expires=? WHERE id=?", (int(time.time())-1, expired)).rowcount == 1
                    detail = release_api(rollout_path)
                    problem, = detail["devices_needing_attention"]
                    assert problem["task_id"] == expired and problem["status"] == "expired" and problem["retryable"], problem
                    retried = release_api(rollout_path+"/devices/"+device+"/retry",
                        {"reason":"employee has come online after expiration"}, version=resumed["version"])
                    assert retried["target_count"] == 1 and retried["queued_count"] == 1 and retried["blocked_count"] == 0, retried
                    queued, = [item for item in send(device_path+"/tasks")["items"]
                        if item["action"]=="apply_release" and item["state"]=="queued"]
                    assert queued["task_id"] != expired, queued
                if args.trust_fixture:
                    rotate_server(2)
                if args.task_replay_proxy:
                    def replay_status(task):
                        with closing(sqlite3.connect(Path(db) / "workbench.db")) as conn:
                            return conn.execute("""SELECT status,generation,last_event_sequence FROM tasks WHERE id=?""", (task,)).fetchone()

                    def expire_lease(task, generation):
                        # Simulate the lease deadline in this disposable database.
                        with closing(sqlite3.connect(Path(db) / "workbench.db")) as conn, conn:
                            update = conn.execute("""UPDATE tasks SET lease_until=0
                                WHERE id=? AND generation=? AND status IN ('running','leased')""", (task,generation))
                            assert update.rowcount == 1, replay_status(task)

                    def lose_final(task, generation, mode, answer):
                        control = replay_dir / "plan.json"
                        control.write_text(json.dumps({"Task":task,"Mode":mode}),encoding="utf-8")
                        stem = replay_dir / f"{task}-{generation}"
                        ready = stem.with_suffix(".committed" if mode == "after" else ".dropped")
                        log_path = replay_dir / "last-agent.log"
                        try:
                            with log_path.open("wb") as log:
                                proc = subprocess.Popen(cmd+["-once","sync"],stdin=subprocess.PIPE,stdout=log,stderr=subprocess.STDOUT)
                                try:
                                    proc.stdin.write(answer)
                                    proc.stdin.close()
                                    until = time.monotonic()+180
                                    while not ready.is_file() and time.monotonic()<until and proc.poll() is None:
                                        time.sleep(.03)
                                    assert ready.is_file(), log_path.read_text(encoding="utf-8",errors="replace")
                                    if proc.poll() is None:
                                        proc.kill()
                                    proc.wait(timeout=15)
                                finally:
                                    if proc.poll() is None:
                                        proc.kill()
                                        proc.wait(timeout=15)
                        finally:
                            control.unlink(missing_ok=True)
                        event = json.loads(stem.with_suffix(".json").read_text(encoding="utf-8"))
                        journal = json.loads((state / "journal" / (task+".json")).read_text(encoding="utf-8"))
                        assert event == journal["PendingEvent"] and journal["Final"] == "succeeded",journal
                        return event

                    def durable_files(snapshot):
                        return [(hashlib.sha256(path.read_bytes()).hexdigest(), path.stat().st_mtime_ns, path.stat().st_ino)
                                for path in snapshot]

                    def delivery_counts(task):
                        with closing(sqlite3.connect(Path(db) / "workbench.db")) as conn:
                            return (
                                conn.execute("SELECT COUNT(*) FROM artifact_tickets WHERE task=?", (task,)).fetchone()[0],
                                conn.execute("SELECT COUNT(*) FROM skill_download_tickets WHERE task=?", (task,)).fetchone()[0],
                                conn.execute("SELECT COUNT(*) FROM model_credentials WHERE device=?", (device,)).fetchone()[0],
                            )

                    task = queued["task_id"]
                    first = lose_final(task,1,"before",b"y\n")
                    assert "预检 supported" in (replay_dir / "last-agent.log").read_text(encoding="utf-8")
                    config, = state.rglob("config.toml")
                    skill, = state.glob("workspaces/*/.agents/skills/yue-meeting-notes/SKILL.md")
                    metadata = state / "runtime" / codex_version / "codex-package.json"
                    employee = skill.parents[3] / "employee-history.txt"
                    employee.write_bytes(b"employee fixture after first local application")
                    protected = [config,skill,metadata,employee]
                    first_files, first_counts = durable_files(protected), delivery_counts(task)
                    assert first_counts[0] > 0 and first_counts[1] > 0 and first_counts[2] == 1, first_counts
                    event_ids = {first["event_id"]}
                    for generation in range(1,10):
                        assert replay_status(task)[1:] == (generation,first["sequence"]-1)
                        expire_lease(task,generation)
                        if generation < 9:
                            replay = lose_final(task,generation+1,"before",b"")
                            assert replay["occurred_at"] == first["occurred_at"] and replay["sequence"] == first["sequence"]
                            assert replay["event_id"] not in event_ids
                            event_ids.add(replay["event_id"])
                        else:
                            run_task("apply_release",task,answers=b"",replayed=True)
                        assert durable_files(protected) == first_files and delivery_counts(task) == first_counts
                    assert replay_status(task) == ("succeeded",10,first["sequence"])
                    with closing(sqlite3.connect(Path(db) / "workbench.db")) as conn:
                        [terminal] = conn.execute("SELECT generation,occurred_at FROM task_events WHERE task=? AND state='succeeded'", (task,)).fetchall()
                    assert terminal == (10,first["occurred_at"]), terminal
                    print("Ten native signed leases recovered the same release task without rewriting files, downloading again or rotating credentials",flush=True)

                    committed = contract_task("install_client",install_payload)["task_id"]
                    paid = lose_final(committed,1,"after",b"y\n")
                    assert replay_status(committed)==("succeeded",1,paid["sequence"])
                    checked = subprocess.run(cmd+["-once","sync"],input=b"",capture_output=True,timeout=45,check=True)
                    assert "已核对服务端保存的任务回执".encode() in checked.stdout, checked.stdout
                    assert not (state / "journal" / "pending-result.json").exists()
                    recovered = json.loads((state / "journal" / (committed+".json")).read_text(encoding="utf-8"))
                    assert recovered["PendingEvent"] is None and recovered["EventSequence"]==paid["sequence"],recovered
                    assert replay_status(committed)==("succeeded",1,paid["sequence"])
                    print("Restart reconciled the exact committed receipt without a second lease",flush=True)

                    changed = contract_task("install_client",install_payload)["task_id"]
                    lose_final(changed,1,"before",b"y\n")
                    prior = metadata.read_bytes()
                    edited = prior+b"\nlocal runtime modification after the lost receipt\n"
                    metadata.write_bytes(edited)
                    try:
                        expire_lease(changed,1)
                        result = run_task("install_client",changed,answers=b"",expected="failed")
                        assert result["stage"]=="needs_support" and result["error"]["code"]=="TASK_RESULT_CHANGED",result
                        assert metadata.read_bytes()==edited, "recovery overwrote local data"
                    finally:
                        metadata.write_bytes(prior)
                    # The previous heartbeat intentionally observed a damaged tree.
                    subprocess.run(cmd+["-once","sync"],check=True,timeout=60)
                    print("A changed local runtime produced a human-review receipt and remained untouched",flush=True)
                else:
                    start_rollout = time.perf_counter()
                    run_task("apply_release",queued["task_id"])
                    rollout_seconds = time.perf_counter() - start_rollout
                if args.trust_fixture:
                    rotated_key = check_epoch(2)
                    assert rotated_key != first_key
                    print("New signer leased the existing device and the previous signer verified its approved release and skill",flush=True)
                after = release_api(rollout_path)
                assert after["succeeded_count"]==1 and after["failed_count"]==0,after
                if args.deployment_funnel_fixture:
                    assert after["target_count"] == 1 and not after["devices_needing_attention"], after
                    print("Native device applied the signed retry for its original rollout after task expiration", flush=True)
                [installed] = send(device_path+"/installations")["items"]
                assert installed["state"]=="activated" and installed["observed_digest"],installed
                print("Signed release, pinned runtime, scoped download and pause/resume passed",flush=True)

                if args.performance_report:
                    task = send(device_path + "/tasks", {"action": "validate_sample", "reason": "performance sample", "payload": {}})
                    start_sample = time.perf_counter()
                    run_task("validate_sample", task["task_id"])
                    sample_seconds = time.perf_counter() - start_sample
                    output, = state.glob("workspaces/*/validation/*/纪要.md")
                    assert all(word in output.read_text(encoding="utf-8") for word in ("会议结论", "行动项", "陈晨", "11月30日"))
                    usage = send("/api/v1/tenant/usage")["items"]
                    assert len(usage) == 3 and all(row["state"] == "settled" for row in usage), usage
                    durations = {}
                    for action, task_id in (("release", queued["task_id"]), ("sample", task["task_id"])):
                        events = send(f"/api/v1/tasks/{task_id}/events")["items"]
                        durations[action] = {}
                        for event, following in zip(events, events[1:]):
                            stage = event["stage"]
                            started = datetime.fromisoformat(event["occurred_at"])
                            finished = datetime.fromisoformat(following["occurred_at"])
                            elapsed = (finished - started).total_seconds()
                            assert elapsed >= 0, events
                            durations[action][stage] = durations[action].get(stage, 0) + elapsed
                    assert durations["release"]["downloading"] > 0, durations
                    probes = []
                    for _ in range(20):
                        started = time.perf_counter()
                        local = json.loads(subprocess.check_output(cmd + ["probe"], timeout=30))
                        network = json.loads(subprocess.check_output(cmd + ["network"], timeout=10))
                        probes.append(time.perf_counter() - started)
                        assert local["RuntimeState"] == "verified" and local["Client"] == codex_version, local
                        assert all(endpoint["Status"] == "ready" and "Code" not in endpoint for endpoint in network.values()), network
                    metrics = {
                        "version": report["Agent"], "os": report["OS"], "os_build": report["Build"], "arch": report["Arch"],
                        "setup_seconds": setup_seconds, "bind_seconds": bind_seconds,
                        "signed_rollout_seconds": rollout_seconds, "business_sample_seconds": sample_seconds,
                        "total_seconds": setup_seconds + bind_seconds + rollout_seconds + sample_seconds,
                        "official_archive_bytes": args.release_runtime.stat().st_size, "precheck_seconds": probes,
                        "task_stage_seconds": durations,
                    }
                    with exe.open("rb") as executable:
                        metrics["deployer_sha256"] = hashlib.file_digest(executable, "sha256").hexdigest()
                    if args.idle_minutes:
                        metrics["idle"] = measure_idle(cmd, state, args.idle_minutes, args.idle_cores)
                    args.performance_report.write_text(json.dumps(metrics, indent=2) + "\n", encoding="utf-8")
                    print("Native performance report:", json.dumps(metrics), flush=True)
                    return

                approved = send(device_path+"/task-options")
                assert approved["release_id"]==release["id"] and approved["client_artifact_id"]==approved_client["id"]
                contract_task("install_client",{**install_payload,"client_artifact_id":configuration["id"]},status=403)
                profile, = state.rglob("config.toml")
                original_config = profile.read_bytes()
                meeting_file, = state.glob("workspaces/*/.agents/skills/yue-meeting-notes/SKILL.md")
                original_skill = meeting_file.read_bytes()
                if args.skill_evidence_fixture:
                    assert installed["host_discovered"]=="yes" and installed["evidence_type"]=="automatic",installed
                    assert installed["smoke_verified"]=="unknown" and installed["verified_at"],installed
                    mark_disabled = "\n[[skills.config]]\npath = "+json.dumps(str(meeting_file),ensure_ascii=False)+"\nenabled = false\n"
                    try:
                        profile.write_bytes(original_config+mark_disabled.encode())
                        subprocess.run(cmd+["-once","sync"],check=True,timeout=45)
                        disabled = meeting_observation()
                        assert disabled["state"]=="activated" and disabled["host_discovered"]=="no",disabled
                        assert disabled["smoke_verified"]=="unknown" and disabled["evidence_type"]=="automatic",disabled
                        refused_sample = subprocess.run(cmd+["verify"],input=b"y\n",capture_output=True,timeout=30)
                        assert refused_sample.returncode and b"SAMPLE_SKILL_UNDISCOVERED" in refused_sample.stderr,refused_sample
                    finally:
                        profile.write_bytes(original_config)
                    subprocess.run(cmd+["-once","sync"],check=True,timeout=45)
                    restored_host = meeting_observation()
                    assert restored_host["host_discovered"]=="yes" and restored_host["smoke_verified"]=="unknown",restored_host
                    print("Native Codex discovery distinguished the installed, disabled and rediscovered skill before sample validation",flush=True)
                runtime_dir = state / "runtime" / codex_version
                runtime_metadata = runtime_dir / "codex-package.json"
                original_metadata = runtime_metadata.read_bytes()
                altered_metadata = original_metadata + b"\nsynthetic local edit\n"
                runtime_metadata.write_bytes(altered_metadata)
                invalid = json.loads(subprocess.check_output(cmd+["probe"],timeout=60))
                assert invalid["Client"]=="" and "校验未通过" in invalid["Reason"],invalid
                refused = subprocess.run(cmd+["launch"],capture_output=True,timeout=60)
                assert refused.returncode and b"RUNTIME_INTEGRITY_INVALID" in refused.stderr,refused
                if args.runtime_transfer_fixture:
                    [blob] = Path(db, "artifact-data").rglob(approved_client["sha256"])
                    with blob.open("r+b") as stream:
                        first = stream.read(1)
                        stream.seek(0)
                        stream.write(bytes([first[0] ^ 1]))
                    try:
                        corrupt = contract_task("install_client",install_payload)
                        rejected = run_task("install_client",corrupt["task_id"],expected="failed")
                        assert rejected["error"]["code"]=="ARTIFACT_DIGEST_INVALID",rejected
                        assert rejected["stage"]=="verifying" and not rejected["error"]["retryable"],rejected
                        assert runtime_metadata.read_bytes()==altered_metadata
                        assert not list(runtime_dir.parent.glob(".runtime-previous-*"))
                    finally:
                        with blob.open("r+b") as stream:
                            stream.write(first)

                standalone = contract_task("install_client",install_payload)
                assert standalone["version"]==1 and standalone["state"]=="queued"
                if args.runtime_transfer_fixture:
                    event_path = "/api/v1/tasks/"+standalone["task_id"]+"/events"
                    saved = blob.with_suffix(".isolated-transfer-fixture")
                    blob.rename(saved)
                    try:
                        with saved.open("rb") as stream:
                            blob.write_bytes(stream.read(128 * 1024))

                        def restore_after_interruption():
                            deadline = time.monotonic()+45
                            while time.monotonic()<deadline:
                                if any(event["stage"]=="download_retry_wait" for event in send(event_path)["items"]):
                                    saved.replace(blob)
                                    return
                                time.sleep(.07)
                            raise AssertionError("the interrupted transfer never entered retry wait")

                        with ThreadPoolExecutor(max_workers=1) as watcher:
                            restored = watcher.submit(restore_after_interruption)
                            run_task("install_client",standalone["task_id"])
                            restored.result()
                    finally:
                        if saved.exists():
                            saved.replace(blob)
                    events = send(event_path)["items"]
                    assert [event["stage"] for event in events]==[
                        "waiting_user","running","downloading","download_retry_wait",
                        "downloading","verifying","staging","installing","completed"],events
                    assert all(event["state"]=="running" for event in events[2:-1]),events
                    assert events[3]["occurred_at"] < events[4]["occurred_at"] < events[7]["occurred_at"],events
                    with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                        tickets = audit.execute("SELECT COUNT(*) FROM artifact_tickets WHERE task=?",(standalone["task_id"],)).fetchone()[0]
                    assert tickets==2,tickets
                    assert not (runtime_dir.parent / ".runtime-download").exists()
                    print("Corrupt archive refused before staging; interrupted download retried with a fresh scoped ticket and separate phase timestamps",flush=True)
                else:
                    run_task("install_client",standalone["task_id"])
                assert runtime_metadata.read_bytes()==original_metadata
                [backup] = runtime_dir.parent.glob(".runtime-previous-*")
                assert (backup / runtime_metadata.name).read_bytes()==altered_metadata
                repeat = contract_task("install_client",install_payload)
                run_task("install_client",repeat["task_id"])
                assert list(runtime_dir.parent.glob(".runtime-previous-*"))==[backup]
                assert profile.read_bytes()==original_config and meeting_file.read_bytes()==original_skill

                stale = send(device_path+"/task-options")["expected_current_digest"]
                assert stale==hashlib.sha256(original_config).hexdigest()
                edited, matches = re.subn(rb'(?m)^model_reasoning_effort\s*=[^\r\n]+',
                                          b'model_reasoning_effort = "high"', original_config)
                assert matches==1 and edited!=original_config
                profile.write_bytes(edited)
                config_task = {"configuration_version_id":configuration["id"],"expected_current_digest":stale}
                if args.support:
                    contract_task("apply_config",{**config_task,"shell":"echo synthetic"},status=400)
                    contract_task("apply_config",{**config_task,"read_file":str(private_file)},status=400)
                incompatible = contract_task("apply_config",config_task)
                failed_config = run_task("apply_config",incompatible["task_id"],expected="failed")
                assert failed_config["error"]["code"]=="CFG_CONFLICT" and profile.read_bytes()==edited,failed_config
                observed = send(device_path+"/task-options")["expected_current_digest"]
                assert observed==hashlib.sha256(edited).hexdigest()
                repair = contract_task("apply_config",{**config_task,"expected_current_digest":observed})
                run_task("apply_config",repair["task_id"])
                assert profile.read_bytes()==original_config and profile.with_name("config.previous.toml").read_bytes()==edited
                assert meeting_file.read_bytes()==original_skill
                if args.support:
                    assert private_file.read_bytes()==private_data
                strict_page = send(device_path+"/tasks?state=succeeded&limit=1",contract=True)
                assert strict_page["items"][0]["task_id"]==repair["task_id"] and strict_page["has_more"],strict_page
                print("Altered runtime metadata blocked probe and launch, signed repair restored the official tree, and repeat install reused it",flush=True)
                print("Digest-checked configuration repair passed",flush=True)

                if args.config_recovery_fixture:
                    history = profile.with_name("employee-history-fixture.jsonl")
                    history_bytes = b'{"fixture":"original private session"}\n'
                    history.write_bytes(history_bytes)
                    canary = b"repair-private@example.test"
                    damaged = original_config + b'\ninvalid_toml = ["' + canary + b'"\n'
                    damaged_digest = hashlib.sha256(damaged).hexdigest()
                    archive = profile.with_name("config.damaged-"+damaged_digest+".toml")
                    profile.write_bytes(damaged)
                    stale_job = contract_task("apply_config",{**config_task,"expected_current_digest":observed})
                    rejected = run_task("apply_config",stale_job["task_id"],expected="failed")
                    assert rejected["error"]["code"] == "CFG_CONFLICT" and profile.read_bytes()==damaged and not archive.exists()
                    assert send(device_path+"/task-options")["expected_current_digest"]==damaged_digest
                    approved = {**config_task,"expected_current_digest":damaged_digest}

                    def check_repair_preview(display):
                        assert "恢复来源 SHA-256" in display and archive.name in display, display
                        assert canary.decode() not in display

                    declined = contract_task("apply_config",approved)
                    run_task("apply_config",declined["task_id"],answers=b"n\n",expected="canceled",display_check=check_repair_preview)
                    assert profile.read_bytes()==damaged and not archive.exists()
                    fixed = contract_task("apply_config",approved)
                    run_task("apply_config",fixed["task_id"],display_check=check_repair_preview)
                    assert profile.read_bytes()==original_config and archive.read_bytes()==damaged
                    assert profile.with_name("config.previous.toml").read_bytes()==edited
                    assert history.read_bytes()==history_bytes and meeting_file.read_bytes()==original_skill
                    if args.support:
                        assert private_file.read_bytes()==private_data
                    print("Signed configuration repair restored malformed TOML from the verified checkpoint, preserved the damaged bytes, and left history and workspace files untouched.",flush=True)

                newer_file = workspace/"managed-release-v2.json"
                newer_file.write_text(json.dumps({"schema_version":1,"adapter_id":adapter,"model":model,
                    "sandbox_mode":"workspace-write","reasoning_effort":"medium"}),encoding="utf-8")
                newer_config = upload("configuration","2","synthetic managed policy",newer_file)
                newer_attestation = workspace/"compatibility-v2.json"
                newer_attestation.write_text(json.dumps({**evidence,"verified_artifact_sha256":[deployer["sha256"],
                    approved_client["sha256"],newer_config["sha256"]],"os_support":support,
                    "checks":["artifact_signature","business_sample"]}),encoding="utf-8")
                newer_proof = upload("test_report","2","native smoke fixture",newer_attestation)
                release_api("/artifacts/"+newer_config["id"]+"/approve",{
                    "expected_sha256":newer_config["sha256"],"test_report_ids":[newer_proof["id"]],"reason":"native synthetic smoke",
                },version=newer_config["record_version"])
                newer_release = release_api("/releases",{**definition,"version":"1.0.1","configuration_artifact_id":newer_config["id"],
                    "locked_skill_version_ids":[],"test_report_ids":[newer_proof["id"]]})
                release_api("/rollouts",{"release_id":newer_release["id"],"stage":"internal","device_ids":[device],"reason":"native rollback fixture"})
                next_task = next(task for task in send(device_path+"/tasks")["items"]
                                 if task["payload"].get("release_id")==newer_release["id"])
                run_task("apply_release",next_task["task_id"])
                profile, = state.rglob("config.toml")
                assert "medium" in profile.read_text(encoding="utf-8")
                assert not list(state.glob("workspaces/*/.agents/skills/yue-meeting-notes")), "New release left old skill active"
                [missing] = send(device_path+"/installations")["items"]
                assert missing["state"]=="observation_missing",missing
                rollback_path = "/releases/"+release["id"]
                targets = rollback_path+"/targets?device_id="+device+"&rollback_scope="
                [choice] = release_api(targets+"skills")["items"]
                assert choice["selectable"] and choice["rollback_base"]["state"]==newer_release["id"], choice
                new_profile = profile.read_bytes()
                partial = release_api(rollback_path+"/rollback",{"device_id":device,"scope":"skills",
                    "expected_release_state":choice["rollback_base"]["state"],"reason":"restore the approved meeting skill"})
                run_task("rollback_managed_state",partial["task_id"])
                assert profile.read_bytes()==new_profile, "Skill rollback modified the Codex configuration"
                assert list(state.glob("workspaces/*/.agents/skills/yue-meeting-notes/SKILL.md")), "Skill rollback did not restore the archive"
                [choice] = release_api(targets+"configuration_and_skills")["items"]
                assert choice["selectable"] and choice["rollback_base"]=={
                    "state":partial["task_id"],"version":release["version"],"scope":"skills"}, choice
                print("Native skill-only rollback preserved configuration and exposed a recoverable partial state",flush=True)
                rollback = release_api(rollback_path+"/rollback",{"device_id":device,"scope":"configuration_and_skills",
                    "expected_release_state":choice["rollback_base"]["state"],"reason":"restore the previous approved configuration and skill"})
                run_task("rollback_managed_state",rollback["task_id"])
                assert "low" in profile.read_text(encoding="utf-8")
                assert list(state.glob("workspaces/*/.agents/skills/yue-meeting-notes/SKILL.md")), "Rollback did not reinstall the approved skill"
                [restored] = send(device_path+"/installations")["items"]
                assert restored["state"]=="activated" and restored["observed_digest"]==installed["observed_digest"],restored
                print("Approved rollback restored configuration and skills",flush=True)
                manual_tasks = [("validate_sample",{})]
            else:
                manual_tasks = [("install_client",{}),("install_skill",{"skill_version_id":meeting["skill_version_id"]}),("validate_sample",{})]
            for action, payload in manual_tasks:
                if action=="validate_sample" and support_path:
                    task = send(support_path+"/verify",{"reason":"rerun all acceptance layers after repair"})
                    assert send(support_path)["status"]=="verification_pending"
                else:
                    task = send(device_path+"/tasks",{"action":action,"reason":f"{label} technical smoke","payload":payload})
                run_task(action,task["task_id"])
            if support_path:
                recovered = send(support_path)
                assert recovered["status"]=="recovered" and recovered["verified_at"],recovered
                detail = send("/api/v1/tasks/"+task["task_id"])
                events = send("/api/v1/tasks/"+task["task_id"]+"/events")["items"]
                assert detail["state"]=="succeeded" and [e["state"] for e in events]==["waiting_user","running","running","succeeded"],events
                assert events[2]["stage"]=="validating",events
                print("Support case recovered only after actual business validation",flush=True)
            if rollout:
                [state_report] = send("/api/v1/devices")["items"]
                assert state_report["observed_release_id"]==release["id"] and state_report["release_verified_at"],state_report
                if not args.gateway_independence_fixture and not args.sample_protocol_fixture and not args.desktop_profile_fixture:
                    release_api("/releases/"+release["id"]+"/revoke",{"reason":"native smoke cleanup"})
                    assert release_api(rollout_path)["status"]=="paused"
                    print("Observed release, four verification layers and revocation passed",flush=True)
            output, = state.glob("workspaces/*/validation/*/纪要.md")
            content = output.read_bytes()
            assert all(word in content.decode() for word in ("会议结论","行动项","陈晨","11月30日"))
            print("Sample sha256:",hashlib.sha256(content).hexdigest(),flush=True)
            usage = send("/api/v1/tenant/usage")["items"]
            assert len(usage)>=2 and all(u["state"]=="settled" for u in usage),usage
            print(f"Responses SSE and tool turn: {len(usage)} settled requests, "
                  f"{sum(int(u['charge_micro_cny']) for u in usage)} micro-CNY",flush=True)
            if args.deployment_funnel_fixture:
                stats = send("/api/v1/tenant/deployment-funnel")
                summary = stats["summary"]
                stages = summary["stages"]
                assert summary["started"] == 2 and summary["eligible"] == summary["self_service_ready"] == 1, stats
                assert stages["precheck_finished"] == 2 and stages["device_bound"] == stages["install_finished"] == stages["runtime_verified"] == stages["business_verified"] == 1, stats
                assert stages.get("first_real_use", 0) == 0 and summary["outcomes"]["unsupported"] == 1, stats
                if args.support:
                    assert summary["outcomes"]["failed"] == 1, stats
                attempt_row = next(item for item in stats["items"] if item["attempt_id"] == attempt["attempt_id"])
                assert attempt_row["device_id"] == device and attempt_row["stage"] == "business_verified", attempt_row
                assert attempt_row["account"] == "user" and attempt_row["portal_route"] == "direct", attempt_row
                handoff = send("/api/v1/deployment-attempts/" + attempt["attempt_id"])
                assert handoff["device_id"] == device and handoff["business_verified"], handoff
                assert handoff["observed_release_version"] == release["version"], handoff
                print("Native guided download, unsupported target, employee account, direct portal route, binding and settled sample matched the deployment funnel",flush=True)
            if args.skill_evidence_fixture:
                verified_skill = meeting_observation()
                assert verified_skill["skill_version_id"]==meeting["skill_version_id"],verified_skill
                assert verified_skill["host_discovered"]=="yes" and verified_skill["smoke_verified"]=="passed",verified_skill
                assert verified_skill["verified_at"] and verified_skill["evidence_type"]=="automatic",verified_skill
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                    matches = audit.execute("""SELECT DISTINCT sample_skill_version
                        FROM usage_requests WHERE device=? AND sample_run=? AND state='settled'""",
                        (device,read_state()["Sample"]["Run"])).fetchall()
                assert matches==[(meeting["skill_version_id"],)],matches
                if args.skill_activity_fixture:
                    stats = send("/api/v1/tenant/skill-activity", contract=True)
                    evidence_row = next(row for row in stats["items"] if row["skill_id"] == meeting["skill_id"])
                    counts = evidence_row["counts"]
                    assert counts.get("install_verified", 0) >= 1, counts
                    assert counts.get("host_discovered") == 1 and counts.get("smoke_passed") == 1, counts
                    assert not counts.get("example_copied") and not counts.get("feedback_submitted"), counts
                    print("Native skill inventory and settled sample populated separate statistical events",flush=True)
                print("Skill sample and all its settled usage were linked to the exact discovered version",flush=True)
            if args.release_runtime:
                other = next(s for s in skills if s["slug"]=="yue-document-digest")
                skill_install = contract_task("install_skill",{"skill_version_id":other["skill_version_id"],"expected_current_digest":None})
                run_task("install_skill",skill_install["task_id"])
                [skill_doc] = state.glob("workspaces/*/.agents/skills/yue-document-digest/SKILL.md")
                if args.document_sample_fixture:
                    meeting_before = read_state()["Sample"]
                    assert meeting_before["Run"]
                    denied = subprocess.run(cmd+["verify-document"], input=b"n\n", capture_output=True, timeout=20)
                    assert denied.returncode and b"TASK_CANCELED" in denied.stderr, denied.stderr
                    assert not list(state.glob("workspaces/*/validation/*/资料摘要.md"))
                    completed = subprocess.run(cmd+["verify-document"], input=b"y\n", capture_output=True, timeout=120)
                    display = completed.stdout.decode(errors="replace").replace(native_state,"<state>")
                    assert completed.returncode == 0, (display, completed.stderr.decode(errors="replace"))
                    assert "资料摘要样例用量已核对 · 3 笔" in display, display
                    [document] = state.glob("workspaces/*/validation/*/资料摘要.md")
                    document_content = document.read_bytes()
                    assert all(word in document_content.decode() for word in ("关键要点","12月10日","三个候选部门","待核实事项","参与人数待核实")), display
                    sample = read_state()["DocumentSample"]["Proof"]
                    assert sample["SkillVersion"] == other["skill_version_id"] and sample["Run"] != meeting_before["Run"], sample
                    assert sample["Digest"] == hashlib.sha256(document_content).hexdigest()
                    with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                        result = audit.execute("SELECT sample_skill_version,state,COUNT(*) FROM usage_requests WHERE device=? AND sample_run=? GROUP BY 1,2",
                                               (device,sample["Run"])).fetchall()
                    assert result == [(other["skill_version_id"],"settled",3)], result
                    def document_observation():
                        return next(row for row in send(device_path+"/installations")["items"] if row["skill_id"]==other["skill_id"])
                    subprocess.run(cmd+["-once","sync"], input=b"n\n", check=True, timeout=30)
                    observed = document_observation()
                    assert observed["host_discovered"] == "yes" and observed["smoke_verified"] == "passed", observed
                    assert read_state()["Sample"] == meeting_before and meeting_observation()["smoke_verified"] == "passed"
                    document.write_bytes(document_content + b"\nchanged by employee\n")
                    subprocess.run(cmd+["-once","sync"], input=b"n\n", check=True, timeout=30)
                    assert document_observation()["smoke_verified"] == "unknown" and meeting_observation()["smoke_verified"] == "passed"
                    document.write_bytes(document_content)
                    print(display,flush=True)
                    print("Native document digest was discovered, read and written through MCP, settled independently, and invalidated after the output changed",flush=True)
                original_skill = skill_doc.read_bytes()
                user_file = skill_doc.parents[3] / "employee-notes.txt"
                user_file.write_bytes(b"unmanaged workspace data")
                observed_skill = next(row for row in send(device_path+"/installations")["items"] if row["skill_id"]==other["skill_id"])
                skill_remove = contract_task("remove_managed_skill",{"skill_id":other["skill_id"],"expected_current_digest":observed_skill["observed_digest"]})
                if os.name == "nt":
                    with hold_windows_file(skill_doc):
                        waiting = run_task("remove_managed_skill", skill_remove["task_id"], expected="waiting_user")
                        assert waiting["stage"] == "waiting_restart" and waiting["error"]["code"] == "SKILL_WAITING_RESTART", waiting
                        assert skill_doc.read_bytes() == original_skill
                        assert not list(state.glob("profiles/*/skill-switch.json"))
                run_task("remove_managed_skill", skill_remove["task_id"])
                assert not skill_doc.exists()
                assert user_file.read_bytes() == b"unmanaged workspace data"
                if os.name == "nt":
                    with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                        events = audit.execute("""SELECT generation,state,stage FROM task_events
                            WHERE task=? AND (stage='waiting_restart' OR state='succeeded') ORDER BY sequence""",
                            (skill_remove["task_id"],)).fetchall()
                    assert len(events) == 2 and events[0][1:] == ("waiting_user", "waiting_restart"), events
                    assert events[1][0] == events[0][0] + 1 and events[1][1] == "succeeded", events
                    print("Windows held a real sharing lock, preserved the old skill and workspace file, and resumed the same task",flush=True)
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                    by_action = dict(audit.execute("""SELECT action, MAX(leased_policy_revision)
                        FROM tasks WHERE device=? GROUP BY action""",(device,)))
                    sequence,evidence=audit.execute("SELECT heartbeat_sequence,heartbeat_evidence FROM devices WHERE id=?",(device,)).fetchone()
                    native_evidence=json.loads(evidence)
                    assert sequence>1 and native_evidence["business_sample"]["status"]=="passed", (sequence,native_evidence)
                    assert native_evidence["business_sample"]["verified_at"]
                    unsequenced=audit.execute("""SELECT COUNT(*) FROM task_events e JOIN tasks t ON t.id=e.task
                        WHERE t.device=? AND (e.sequence<1 OR (t.id<>? AND e.fingerprint=''))""",
                        (device, legacy_task["task_id"] if args.upgrade_from else "")).fetchone()[0]
                    assert unsequenced==0, unsequenced
                assert all(by_action.get(action,0)>0 for action in
                           ("apply_release","rollback_managed_state","install_skill","remove_managed_skill")), by_action
                assert by_action.get("validate_sample")==0, by_action
                if args.support:
                    assert by_action.get("collect_diagnostics",0)>0, by_action
                print("Release, rollback and standalone skill tasks used signed OpenAPI leases",flush=True)
                print("Heartbeat and task events recorded ordered observations and verification timestamps",flush=True)
            if args.trust_fixture:
                rotate_server(3)
                other = next(s for s in skills if s["slug"]=="yue-document-digest")
                task = send(device_path+"/tasks",{"action":"install_skill","reason":"retired signing key fixture",
                    "payload":{"skill_version_id":other["skill_version_id"]}})
                failed = run_task("install_skill",task["task_id"],expected="failed")
                assert failed["error"]["code"] == "SKILL_SIGNATURE_INVALID" and check_epoch(3) == rotated_key, failed
                assert not list(state.glob("workspaces/*/.agents/skills/yue-document-digest"))
                rollback_env = server_environment.copy()
                rollback_env["YUE_SIGNING_TRUST_FILE"] = str(args.trust_fixture.resolve() / "trust-2.json")
                stale = subprocess.run(common, env=rollback_env, capture_output=True, check=False, timeout=15)
                assert stale.returncode and b"signing trust rollback or sequence reuse" in stale.stderr, stale.stderr
                print("Retired signer rejected for installation and stale server trust refused",flush=True)
            if args.root_upgrade_setup:
                rotate_server(4)
                subprocess.run(cmd+["-once","sync"],check=True,timeout=25)
                check_epoch(4)
                if args.verify_signed:
                    verify_authenticode(args.root_upgrade_setup.resolve())
                install_setup(args.root_upgrade_setup)
                subprocess.run(cmd+["-once","sync"],check=True,timeout=25)
                assert check_epoch(4) == rotated_key
                rotate_server(5)
                subprocess.run(cmd+["-once","sync"],check=True,timeout=25)
                assert check_epoch(5) == rotated_key
                print("Both deployed installer roots accepted the shared transition before the new root took over",flush=True)
            if args.gateway_independence_fixture:
                proxied = {"Portal": bool(args.task_replay_proxy), "Gateway": args.sample_protocol_fixture}
                usage_before_shutdown = len(send("/api/v1/tenant/usage")["items"])

                def network(portal, gateway):
                    report = json.loads(subprocess.check_output(cmd+["network"],timeout=15))
                    for service, status in (("Portal", portal), ("Gateway", gateway)):
                        actual = report[service]
                        assert actual["Status"] == status and actual["Route"] == "direct", report
                        if status == "ready" and args.network_preflight_fixture:
                            assert "Code" not in actual and actual["Clock"]["Status"] == "aligned", report
                        if status == "unavailable" and args.network_preflight_fixture:
                            code = "SERVICE_UNAVAILABLE" if proxied[service] else "NETWORK_UNREACHABLE"
                            assert actual["Code"] == code, report

                def local_sample():
                    result = subprocess.run(cmd+["verify"],input=b"y\n",stdout=subprocess.PIPE,
                                            stderr=subprocess.STDOUT,timeout=330)
                    display = result.stdout.decode(errors="replace").replace(native_state,"<state>")
                    if result.returncode:
                        raise RuntimeError(f"Local verification failed: {display}")
                    print(display,flush=True)

                network("ready","ready")
                server.terminate()
                server.wait(timeout=10)
                try:
                    network("unavailable","ready")
                    declined = subprocess.run(cmd+["verify"],input=b"n\n",capture_output=True,timeout=15)
                    assert declined.returncode!=0 and b"TASK_CANCELED" in declined.stderr,declined
                    local_sample()
                    [local_output] = set(state.glob("workspaces/*/validation/*/纪要.md"))-{output}
                    assert local_output.read_bytes()==content and output.read_bytes()==content
                finally:
                    server = open_server()
                    wait_ready()
                after = send("/api/v1/tenant/usage")["items"]
                assert len(after)==usage_before_shutdown+len(usage) and all(row["state"]=="settled" for row in after),after
                print("With management stopped, local validation used the independent gateway and produced a second settled sample",flush=True)

                gateway_server.terminate()
                gateway_server.wait(timeout=10)
                network("ready","unavailable")
                denied_sample = subprocess.run(cmd+["verify"],input=b"y\n",capture_output=True,timeout=15)
                assert denied_sample.returncode!=0 and b"MODEL_GATEWAY_UNAVAILABLE" in denied_sample.stderr,denied_sample
                current = read_state()["Result"]
                assert current["installed"]=="passed" and current["business_sample"]=="blocked",current
                assert set(state.glob("workspaces/*/validation/*/纪要.md"))=={output,local_output}
                assert len(send("/api/v1/tenant/usage")["items"])==len(after)
                print("With the gateway stopped, the portal remained reachable and local validation reported MODEL_GATEWAY_UNAVAILABLE",flush=True)
                if os.name == "nt":
                    import ctypes
                    gateway_server = open_gateway()
                    wait_ready(gateway_server,f"http://127.0.0.1:{gateway_port}")
                    delete = ctypes.WinDLL("Advapi32",use_last_error=True).CredDeleteW
                    delete.argtypes = [ctypes.c_wchar_p,ctypes.c_uint32,ctypes.c_uint32]
                    delete.restype = ctypes.c_int
                    if not delete(f"YUE 企业 AI 工作台:{device}:model",1,0):
                        raise ctypes.WinError(ctypes.get_last_error())
                    missing = subprocess.run(cmd+["verify"],input=b"y\n",capture_output=True,timeout=15)
                    assert missing.returncode!=0 and b"MODEL_CREDENTIAL_MISSING" in missing.stderr,missing
                    assert len(send("/api/v1/tenant/usage")["items"])==len(after)
                    subprocess.run(cmd+["-once","sync"],check=True,timeout=60)
                    local_sample()
                    assert len(send("/api/v1/tenant/usage")["items"])==len(after)+len(usage)
                    assert local_output.read_bytes()==content and output.read_bytes()==content
                    print("Deleting the disposable Windows model credential blocked model use until a normal Workbench sync restored it",flush=True)
                if rollout and not protocol_fixture and not args.desktop_profile_fixture:
                    release_api("/releases/"+release["id"]+"/revoke",{"reason":"native smoke cleanup"})
                    assert release_api(rollout_path)["status"]=="paused"
            if protocol_fixture:
                if gateway_server.poll() is not None:
                    gateway_server = open_gateway()
                    wait_ready(gateway_server,f"http://127.0.0.1:{gateway_port}")
                prior = set(state.glob("workspaces/*/validation/*/纪要.md"))
                for fault, code in (
                    ("text_only","SAMPLE_TOOL_UNVERIFIED"),
                    ("missing_terminal","SAMPLE_PROTOCOL_INVALID"),
                    ("wrong_call_id","SAMPLE_PROTOCOL_INVALID"),
                    ("continuation","SAMPLE_MODEL_FAILED"),
                ):
                    protocol_fixture.activate(fault)
                    result = subprocess.run(cmd+["verify"],input=b"y\n",capture_output=True,timeout=90)
                    assert protocol_fixture.fired and protocol_fixture.request_id,(fault,protocol_fixture.fired,result.stderr)
                    assert result.returncode and code.encode() in result.stderr,(fault,result.returncode,result.stderr)
                    status = read_state()["Result"]
                    assert status["installed"]=="passed" and status["business_sample"]=="blocked",(fault,status)
                    assert set(state.glob("workspaces/*/validation/*/纪要.md"))==prior,fault
                    print(f"{fault}: {code}; request {protocol_fixture.request_id}",flush=True)
                protocol_fixture.activate(None)
                result = subprocess.run(cmd+["verify"],input=b"y\n",capture_output=True,timeout=90)
                assert result.returncode==0,result.stderr
                [restored] = set(state.glob("workspaces/*/validation/*/纪要.md"))-prior
                assert restored.read_bytes()==content and read_state()["Result"]["business_sample"]=="passed"
                print("Normal route restored both required tool events and an output matching its write digest",flush=True)
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                    before_count = audit.execute("SELECT COUNT(*) FROM usage_requests WHERE device=?",(device,)).fetchone()[0]
                protocol_fixture.hold_usage = True
                pending = subprocess.run(cmd+["verify"],input=b"y\n",capture_output=True,timeout=90)
                assert pending.returncode and b"SAMPLE_USAGE_UNCONFIRMED" in pending.stderr,pending.stderr
                local_state = read_state()
                local_proof = local_state["Sample"]
                assert local_state["Result"]["business_sample"]=="blocked" and local_state["Result"]["tools"]=="passed"
                assert Path(local_state["LastSample"]).read_bytes()==content
                protocol_fixture.hold_usage = False
                paid = subprocess.run(cmd+["verify"],input=b"",capture_output=True,timeout=20)
                assert paid.returncode==0,paid.stderr
                assert read_state()["Sample"]==local_proof and read_state()["Result"]["business_sample"]=="passed"
                subprocess.run(cmd+["-once","sync"],check=True,timeout=60)
                summary = send(device_path+"/sample-usage")
                assert summary=={"sample_run_id":local_proof["Run"],"request_count":3,"settled_count":3,"charge_micro_cny":"450"},summary
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                    count = audit.execute("SELECT COUNT(*) FROM usage_requests WHERE device=?",(device,)).fetchone()[0]
                assert count - before_count==3,(count,before_count)
                print("Receipt recheck reused the existing output and usage without new inference; portal showed the same 3 settled requests",flush=True)
                if rollout and not args.desktop_profile_fixture:
                    release_api("/releases/"+release["id"]+"/revoke",{"reason":"native smoke cleanup"})
                    assert release_api(rollout_path)["status"]=="paused"
            if args.desktop_profile_fixture:
                desktop_user_home = workspace / "桌面配置 验收"
                desktop_home = desktop_user_home / ".codex"
                desktop_home.mkdir(parents=True)
                desktop_config = desktop_home / "config.toml"
                desktop_cmd = cmd + ["-desktop-config", str(desktop_config)]
                probe = lambda: json.loads(subprocess.check_output(desktop_cmd + ["desktop-probe"], timeout=30))
                staged = probe()
                assert staged["profile"] == "stageable" and staged["desktop_evidence"] == "awaiting_verification", staged
                assert staged["installation"] in {"observed", "not_found", "unknown"}, staged
                assert staged["workspace_open"] in {"available", "unavailable", "unknown"}, staged
                print(f"{label} official desktop inventory: {staged['installation']} {staged.get('version', '')} · workspace route {staged['workspace_open']}", flush=True)
                exported = subprocess.check_output(desktop_cmd + ["desktop-profile"], timeout=15)
                assert b"env_key" not in exported and b"experimental_bearer_token" not in exported
                assert b"desktop-credential" in exported and not desktop_config.exists()
                personal = b"model_provider = 'personal'\n"
                desktop_config.write_bytes(personal)
                conflict = subprocess.run(desktop_cmd + ["desktop-profile"], capture_output=True, timeout=15)
                assert conflict.returncode and not conflict.stdout and b"DESKTOP_CONFIG_CONFLICT" in conflict.stderr
                assert desktop_config.read_bytes() == personal
                conflict = subprocess.run(desktop_cmd + ["desktop-configure"], input=b"y\n", capture_output=True, timeout=15)
                assert conflict.returncode and b"DESKTOP_CONFIG_CONFLICT" in conflict.stderr and desktop_config.read_bytes() == personal
                personal = "# 员工个人设置\r\n[features]\r\ncode_mode = false".encode()
                desktop_config.write_bytes(personal)
                if os.name == "nt":
                    ps = ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command"]
                    sid = subprocess.check_output(ps+["[Security.Principal.WindowsIdentity]::GetCurrent().User.Value"], timeout=15).decode().strip()
                    subprocess.run(["icacls.exe", str(desktop_config), "/inheritance:r", "/grant:r", f"*{sid}:(F)"], check=True, capture_output=True, timeout=15)
                    acl_env = {**os.environ, "YUE_ACL_FIXTURE":str(desktop_config)}
                    def desktop_acl():
                        return subprocess.check_output(ps+[
                            "(Get-Acl -LiteralPath $env:YUE_ACL_FIXTURE).GetSecurityDescriptorSddlForm([Security.AccessControl.AccessControlSections]::Access)"
                        ], env=acl_env, timeout=15).strip()
                    protected_acl = desktop_acl()
                assert probe()["profile"] == "stageable"
                declined = subprocess.run(desktop_cmd + ["desktop-configure"], input=b"n\n", capture_output=True, timeout=15)
                assert declined.returncode and b"DESKTOP_CONFIG_CANCELED" in declined.stderr and desktop_config.read_bytes() == personal
                subprocess.run(desktop_cmd + ["desktop-configure"], input=b"y\n", check=True, timeout=15)
                applied = desktop_config.read_bytes()
                assert personal in applied and b"desktop-credential" in applied
                if os.name == "nt":
                    assert desktop_acl() == protected_acl
                subprocess.run(desktop_cmd + ["desktop-configure"], input=b"", check=True, timeout=15)
                assert desktop_config.read_bytes() == applied
                configured = probe()
                assert configured["profile"] == "configured" and configured["desktop_evidence"] == "awaiting_verification", configured
                wrong_gateway = applied.replace(read_state()["ApprovedGateway"].encode(), b"https://other.invalid/gateway/v1")
                assert wrong_gateway != applied
                desktop_config.write_bytes(wrong_gateway)
                refused = subprocess.run(desktop_cmd + ["desktop-credential"], capture_output=True, timeout=15)
                assert refused.returncode and not refused.stdout and b"DESKTOP_CONFIG_CONFLICT" in refused.stderr
                refused = subprocess.run(desktop_cmd + ["desktop-restore"], input=b"y\n", capture_output=True, timeout=15)
                assert refused.returncode and b"DESKTOP_CONFIG_CONFLICT" in refused.stderr and desktop_config.read_bytes() == wrong_gateway
                desktop_config.write_bytes(applied)
                state_file = state / "device.json"
                original_state = state_file.read_bytes()
                try:
                    expired = {**read_state(), "ModelExpiry":"2000-01-01T00:00:00Z"}
                    state_file.write_text(json.dumps(expired), encoding="utf-8")
                    expired_report = probe()
                    assert expired_report["profile"] == "configured" and expired_report["issue"].startswith("DESKTOP_CREDENTIAL_EXPIRED")
                    refused = subprocess.run(desktop_cmd + ["desktop-credential"], capture_output=True, timeout=15)
                    assert refused.returncode and not refused.stdout and b"DESKTOP_CREDENTIAL_EXPIRED" in refused.stderr
                finally:
                    state_file.write_bytes(original_state)
                empty_file = desktop_home / "redirect.txt"
                with empty_file.open("wb") as stream:
                    refused = subprocess.run(desktop_cmd + ["desktop-credential"], stdout=stream, stderr=subprocess.PIPE, timeout=15)
                assert refused.returncode and not empty_file.read_bytes() and b"DESKTOP_CREDENTIAL_PIPE_REQUIRED" in refused.stderr
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                    before = {row[0] for row in audit.execute("SELECT id FROM usage_requests WHERE device=?", (device,))}
                codex = runtime_dir / "bin" / ("codex" if is_mac else "codex.exe")
                child_env = dict(environment, CODEX_HOME=str(desktop_home))
                for key in ("YUE_ENTERPRISE_MODEL_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"):
                    child_env.pop(key,None)
                result = subprocess.run(
                    [str(codex), "exec", "--skip-git-repo-check", "--sandbox", "read-only", "--json", "--ephemeral",
                     "Reply to this synthetic credential handoff test."],
                    env=child_env, cwd=workspace, capture_output=True, timeout=90,
                )
                # Restrict failure output to result metadata because the client is testing a real credential path.
                assert result.returncode == 0, f"command-backed auth: Codex exited with {result.returncode}"
                events = [json.loads(line) for line in result.stdout.splitlines()]
                assert any(event.get("type") == "turn.completed" for event in events)
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit:
                    rows = audit.execute("SELECT id, route, state, sample_run FROM usage_requests WHERE device=?", (device,)).fetchall()
                assert [(route, status, sample_run or "") for row, route, status, sample_run in rows if row not in before] == [
                    (model, "settled", "")
                ]
                subprocess.run(desktop_cmd + ["desktop-sample"], input=b"y\n", check=True, timeout=20)
                sample_record = json.loads((state / "desktop-sample.json").read_text(encoding="utf-8"))
                desktop_run = sample_record["Run"]
                sample_dir, = state.glob("workspaces/*/validation/sample-desktop-" + desktop_run)
                sample_prompt = (sample_dir / "验收提示.txt").read_text(encoding="utf-8")
                project_config = sample_dir / ".codex" / "config.toml"
                sample_config = project_config.read_bytes()
                assert sample_record["ProjectConfig"] == hashlib.sha256(sample_config).hexdigest()
                assert "YUE_DESKTOP_SAMPLE " + desktop_run in sample_prompt
                assert b"model_providers" not in sample_config and b"yue_fixture" in sample_config
                launch_env = {**environment, ("USERPROFILE" if os.name == "nt" else "HOME"): str(desktop_user_home)}
                refused = subprocess.run(desktop_cmd + ["desktop-launch-sample"], env=launch_env, capture_output=True, timeout=15)
                assert refused.returncode and b"DESKTOP_WORKSPACE_PROFILE" in refused.stderr
                project_config.write_bytes(sample_config + b"\n# changed in fixture\n")
                try:
                    refused = subprocess.run(cmd + ["desktop-launch-sample"], env=launch_env, capture_output=True, timeout=15)
                    assert refused.returncode and b"DESKTOP_SAMPLE_UNVERIFIED" in refused.stderr
                finally:
                    project_config.write_bytes(sample_config)
                marker = sample_dir / ".yue-fixture"
                fresh_marker_times = marker.stat()
                os.utime(marker, (0, 0))
                try:
                    refused = subprocess.run(cmd + ["desktop-launch-sample"], env=launch_env, capture_output=True, timeout=15)
                    assert refused.returncode and b"DESKTOP_SAMPLE_EXPIRED" in refused.stderr, refused.stderr
                finally:
                    os.utime(marker, ns=(fresh_marker_times.st_atime_ns, fresh_marker_times.st_mtime_ns))
                print("Native desktop launcher refused an isolated profile, modified project configuration, and expired workspace", flush=True)
                early = subprocess.run(desktop_cmd + ["desktop-check-sample"], capture_output=True, timeout=15)
                assert early.returncode and not early.stdout
                trusted = "projects={" + json.dumps(str(sample_dir), ensure_ascii=False) + '={trust_level="trusted"}}'
                platform_config = ["-c", 'windows.sandbox="unelevated"'] if os.name == "nt" else []
                result = subprocess.run(
                    [str(codex), "exec", "--json", "--sandbox", "workspace-write", "-c", trusted,
                     "-c", 'approval_policy="never"', *platform_config, sample_prompt],
                    env=child_env, cwd=sample_dir, capture_output=True, timeout=100,
                )
                assert result.returncode == 0, f"desktop sample project compatibility: Codex exited with {result.returncode}"
                events = [json.loads(line) for line in result.stdout.splitlines()]
                assert any(event.get("type") == "turn.completed" for event in events)
                evidence = json.loads(subprocess.check_output(desktop_cmd + ["desktop-check-sample"], timeout=15))
                sample_output = sample_dir / "纪要.md"
                sample_bytes = sample_output.read_bytes()
                assert evidence["output_sha256"] == hashlib.sha256(sample_bytes).hexdigest()
                assert evidence["desktop_evidence"] == "awaiting_witness"
                assert evidence["usage"] == {"sample_run_id":desktop_run,"request_count":3,"settled_count":3,"charge_micro_cny":"450"}
                sample_output.write_bytes(sample_bytes + b"\nExternal edit.\n")
                changed = subprocess.run(desktop_cmd + ["desktop-check-sample"], capture_output=True, timeout=15)
                assert changed.returncode and not changed.stdout and b"SAMPLE_OUTPUT" in changed.stderr
                sample_output.write_bytes(sample_bytes)
                report = json.loads(subprocess.check_output(desktop_cmd + ["desktop-check-sample"], timeout=15))
                assert report == evidence
                for _ in range(2):
                    subprocess.run(desktop_cmd + ["desktop-submit-sample"], input=b"y\n", check=True, timeout=25)
                receipt = send(device_path+"/desktop-evidence")
                assert receipt["status"] == "pending" and receipt["sample_run_id"] == desktop_run, receipt
                assert receipt["output_sha256"] == evidence["output_sha256"] and receipt["settled_count"] == 3, receipt
                desktop_reviews = "/api/v1/tenant/desktop-evidence"
                send(desktop_reviews+"/"+receipt["id"]+"/review",
                     {"decision":"approved","witnessed":True,"desktop_version":"26.1120.5083.0",
                      "evidence_reference":"synthetic-native-check","reason":"Self-review must be refused"}, status=403)
                assert [item["id"] for item in send(desktop_reviews)["items"]] == [receipt["id"]]
                full_completion = rollout and args.deployment_funnel_fixture
                if full_completion:
                    # The native fixture has one device. The service integration test
                    # exercises all stage transitions with multiple enrolled devices.
                    witness_code = secrets.token_urlsafe(32)
                    with closing(sqlite3.connect(Path(db) / "workbench.db")) as audit, audit:
                        tenant, = audit.execute("SELECT tenant FROM devices WHERE id=?", (device,)).fetchone()
                        audit.execute("INSERT INTO members(id,tenant,name,role,login) VALUES(?,?,?,'admin',?)",
                            (str(uuid.uuid4()), tenant, "独立演练复核", hashlib.sha256(witness_code.encode()).hexdigest()))
                        audit.execute("UPDATE rollouts SET stage='full',version=version+1 WHERE id=?", (rollout["id"],))
                    pending = release_api(rollout_path)
                    assert pending["status"] == "active" and pending["cli_verified_count"] == pending["target_count"] == 1, pending
                    assert not pending.get("verified_completed_at") and not pending["desktop_environments"][0]["witnessed"], pending
                    witness_portal = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
                    send("/preview/login", {"code": witness_code}, opener=witness_portal)
                    send(desktop_reviews+"/"+receipt["id"]+"/review",
                         {"decision":"approved", "witnessed":True, "desktop_version":"fixture",
                          "evidence_reference":"native-synthetic-full-verification", "reason":"Synthetic review of the CLI-driven fixture"},
                         opener=witness_portal)
                    finished = release_api(rollout_path)
                    assert finished["status"] == "completed" and finished["verified_completed_at"], finished
                    print("The native CLI sample and a synthetic independent review triggered full-rollout completion", flush=True)
                if rollout:
                    release_api("/releases/"+release["id"]+"/revoke",{"reason":"native smoke cleanup"})
                    assert release_api(rollout_path)["status"] == ("completed" if full_completion else "paused")
                    assert send(device_path+"/desktop-evidence")["status"] == "stale"
                print("Desktop receipt submitted idempotently, self-review refused, and revoking the release made its snapshot stale", flush=True)
                print("Desktop sample project loaded approved MCP tools, verified the output digest and settled three tagged requests; native desktop interaction still needs a witness", flush=True)
                modified_personal = personal.replace(b"code_mode = false", b"code_mode = true")
                desktop_config.write_bytes(applied.replace(personal, modified_personal))
                subprocess.run(desktop_cmd + ["desktop-restore"], input=b"y\n", check=True, timeout=15)
                assert desktop_config.read_bytes() == modified_personal and probe()["profile"] == "stageable"
                if os.name == "nt":
                    assert desktop_acl() == protected_acl
                print("Native desktop configuration merged and restored exact personal bytes; pinned Codex used the generated auth command and settled one gateway request; desktop UI remains awaiting verification", flush=True)
            if args.rebind_fixture:
                binding_file = Path(os.environ["LOCALAPPDATA"], "YueWorkbench", "binding.json")
                assert json.loads(binding_file.read_text(encoding="utf-8"))["device"] == device
                original = read_state()
                local_state = state / "device.json"
                saved_state = local_state.with_name("device-fixture-saved.json")
                local_state.rename(saved_state)
                try:
                    subprocess.run(cmd, input=b"0\n", check=True, stdout=subprocess.DEVNULL, timeout=15)
                    recovered = read_state()
                    assert (recovered["Device"],recovered["Tenant"],recovered["Portal"]) == (device,original["Tenant"],base)
                finally:
                    saved_state.replace(local_state)
                old_device_token = windows_fixture_credential(device, "device")
                old_model_token = windows_fixture_credential(device, "model")
                assert len(old_device_token or "") == len(old_model_token or "") == 43
                next_code = secrets.token_urlsafe(32)
                subprocess.run(common + ["-init"], env={**server_environment, "YUE_BOOTSTRAP_CODE":next_code,
                    "YUE_TENANT_NAME":"换绑演练企业 B", "YUE_ADMIN_NAME":"同一员工的 B 企业身份"},
                    stdout=subprocess.DEVNULL, check=True)
                next_portal = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
                send("/preview/login", {"code":next_code}, opener=next_portal)
                next_identity = send("/api/v1/me", opener=next_portal)
                global_user = str(uuid.uuid4())
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as directory, directory:
                    directory.execute("INSERT INTO users(id,email) VALUES(?,?)", (global_user,"rebind-fixture@example.test"))
                    directory.executemany("INSERT INTO membership_identities(tenant,user_id,member) VALUES(?,?,?)",
                        [(original["Tenant"],global_user,original["Member"]),
                         (next_identity["tenant_id"],global_user,next_identity["member_id"])])
                    auth_count = directory.execute("SELECT COUNT(*) FROM authorizations").fetchone()[0]
                for command in (cmd, [str(exe), "-state-dir", str(workspace / "备用企业目录")]):
                    blocked = subprocess.run(command + ["-no-browser", "-portal", base, "bind"], capture_output=True, timeout=15)
                    assert blocked.returncode and b"DEVICE_ALREADY_BOUND" in blocked.stderr, blocked
                with closing(sqlite3.connect(Path(db) / "workbench.db")) as directory:
                    assert directory.execute("SELECT COUNT(*) FROM authorizations").fetchone()[0] == auth_count
                old_config = state / "profiles" / original["Tenant"] / "config.toml"
                old_config_bytes, old_skill_bytes = old_config.read_bytes(), meeting_file.read_bytes()
                subprocess.run(desktop_cmd + ["desktop-configure"], input=b"y\n", check=True, timeout=15)
                assert b"desktop-credential" in desktop_config.read_bytes()
                aborted = subprocess.run(cmd + ["unlink"], input=b"n\n", capture_output=True, timeout=15)
                assert not aborted.returncode and read_state() == original
                assert windows_credentials_exist(device,"device") and windows_credentials_exist(device,"model")
                server.terminate()
                server.wait(timeout=10)
                try:
                    offline = subprocess.run(cmd + ["unlink"], input=b"y\n", capture_output=True, timeout=15)
                    assert offline.returncode and b"DEVICE_UNLINK_UNCONFIRMED" in offline.stderr, offline
                    assert read_state() == original and binding_file.is_file()
                finally:
                    server = open_server()
                    wait_ready()
                queued_a = send(device_path + "/tasks", {"action":"probe","reason":"withdraw pending A work","payload":{}})
                switch = subprocess.run(cmd + ["unlink"], input=b"y\n", capture_output=True, timeout=15)
                assert switch.returncode == 0, switch
                assert desktop_config.read_bytes() == modified_personal and desktop_acl() == protected_acl
                assert not read_state()["Device"] and not binding_file.exists()
                assert not windows_credentials_exist(device,"device") and not windows_credentials_exist(device,"model")
                canceled_a = send("/api/v1/tasks/" + queued_a["task_id"])
                assert canceled_a["state"] == "canceled", canceled_a

                def bearer_status(path, token, method="GET"):
                    request = urllib.request.Request(base + path, method=method, headers={"Authorization":"Bearer " + token})
                    try:
                        with urllib.request.urlopen(request, timeout=7) as reply:
                            return reply.status
                    except HTTPError as error:
                        return error.code

                assert bearer_status(device_path + "/unlink", old_device_token, "POST") == 204
                assert bearer_status(device_path + "/runtime-policy", old_device_token) == 401
                assert bearer_status("/gateway/v1/models", old_model_token) == 401
                assert bearer_status("/api/v1/tasks/" + queued_a["task_id"] + "/renew", old_device_token, "POST") == 401
                assert old_config.read_bytes() == old_config_bytes and meeting_file.read_bytes() == old_skill_bytes and output.read_bytes() == content
                child = subprocess.Popen(cmd + ["-no-browser","-portal",base,"bind"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
                try:
                    authorization = ""
                    for line in child.stdout:
                        decoded=line.decode("utf-8", errors="replace")
                        found=re.search(r"\?authorize=([0-9a-f-]{36})", decoded)
                        if found:
                            authorization=found[1]
                        found=re.search(r"验证码\s+([A-Z0-9]{8})", decoded)
                        if found and authorization:
                            send("/api/v1/device-authorizations/confirm",
                                 {"authorization_id":authorization,"user_code":found[1],"decision":"approve"}, opener=next_portal)
                            break
                    child.communicate(timeout=25)
                    assert child.returncode == 0, "native B binding failed"
                    current = read_state()
                    assert current["Tenant"] == next_identity["tenant_id"] and current["Device"] != device
                    current_path = "/api/v1/devices/" + current["Device"]
                    assert bearer_status(current_path + "/runtime-policy", old_device_token) == 401
                    new_device_token = windows_fixture_credential(current["Device"], "device")
                    assert bearer_status(device_path + "/runtime-policy", new_device_token) == 404
                    assert bearer_status("/api/v1/tasks/" + queued_a["task_id"], new_device_token) == 404
                    assert bearer_status(device_path + "/unlink", new_device_token, "POST") == 401
                    assert bearer_status(current_path + "/unlink", old_device_token, "POST") == 401
                    new_meeting = next(s for s in send("/api/v1/skills", opener=next_portal)["items"] if s["slug"] == "yue-meeting-notes")
                    assert new_meeting["skill_version_id"] != meeting["skill_version_id"]
                    for name, payload in (("install_client",{}),("install_skill",{"skill_version_id":new_meeting["skill_version_id"]})):
                        new_task = send(current_path + "/tasks", {"action":name,"reason":"switch to B owned resources","payload":payload}, opener=next_portal)
                        subprocess.run(cmd + ["-once","sync"], input=b"y\n", check=True, timeout=45)
                        assert send("/api/v1/tasks/" + new_task["task_id"], opener=next_portal)["state"] == "succeeded"
                    assert (state / "profiles" / current["Tenant"] / "config.toml").is_file()
                    assert list((state / "workspaces" / current["Tenant"]).glob(".agents/skills/*/SKILL.md"))
                    assert old_config.read_bytes() == old_config_bytes and meeting_file.read_bytes() == old_skill_bytes and output.read_bytes() == content
                    print("Native employee tenant switch blocked parallel state, retained A on declined and offline unlink, revoked old device/model/task access, restored desktop settings, and installed separate B configuration and skills. A business bytes were preserved.", flush=True)
                finally:
                    if child.poll() is None:
                        child.kill()
                        child.wait(timeout=10)
                    subprocess.run(cmd + ["unlink"], input=b"y\n", check=True, timeout=15)
                    assert not binding_file.exists()
            if args.windows_cleanup_proxy:
                personal = meeting_file.parent.parent / "personal-skill" / "SKILL.md"
                personal.parent.mkdir()
                personal.write_bytes(b"personal skill")
                history = config_path.parent / "history.jsonl"
                history.write_bytes(b"employee conversation history")
                another = contract_task("install_skill", {"skill_version_id": other["skill_version_id"], "expected_current_digest": None})
                run_task("install_skill", another["task_id"])
                local_edit = skill_doc.read_bytes() + b"\nEmployee skill edit.\n"
                skill_doc.write_bytes(local_edit)
                actor_config = config_path.read_bytes().replace(b"web_search = 'disabled'", b"web_search = 'cached'")
                assert tomllib.loads(actor_config.decode())["web_search"] == "cached", actor_config
                config_path.write_bytes(actor_config)
                sample = output.read_bytes()
                meeting_content = meeting_file.read_bytes()
                assert windows_credentials_exist(device, "device") and windows_credentials_exist(device, "model")
                uninstaller = install_dir / "Uninstall.exe"
                def remove_setup(options=""):
                    return subprocess.run(f'"{uninstaller}" /S {options} _?={install_dir}',
                                          executable=str(uninstaller), timeout=90).returncode
                assert remove_setup() == 0 and not exe.exists()
                assert meeting_file.read_bytes() == meeting_content and runtime_metadata.read_bytes() == original_metadata
                assert output.read_bytes() == sample and config_path.read_bytes() == actor_config
                assert windows_credentials_exist(device, "device") and windows_credentials_exist(device, "model")
                print("Silent keep uninstalled the app and preserved config, runtime, skills, files and credentials",flush=True)
                install_setup(args.setup)
                fixture_agent = install_dir / "YUE-Workbench-fixture-agent.exe"
                callback_result = install_dir / "cleanup-fixture-result.txt"
                exe.replace(fixture_agent)
                try:
                    shutil.copyfile(args.windows_cleanup_proxy, exe)
                    (install_dir / "cleanup-fixture-state.txt").write_text(native_state, encoding="utf-8")
                    active = subprocess.Popen([str(fixture_agent), "-state-dir", native_state],
                                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
                    try:
                        for line in iter(active.stdout.readline, b""):
                            if "已绑定".encode() in line:
                                break
                        else:
                            raise RuntimeError("test workbench did not hold its user lock")
                        blocked = remove_setup("/CLEANMANAGED")
                        assert blocked == 6 and exe.is_file(), blocked
                        assert "AGENT_BUSY" in callback_result.read_text(encoding="utf-8")
                        assert config_path.read_bytes() == actor_config and runtime_metadata.read_bytes() == original_metadata
                    finally:
                        active.communicate(input=b"0\n", timeout=25)
                    assert remove_setup("/CLEANMANAGED") == 0
                    cleaned = callback_result.read_text(encoding="utf-8")
                    assert not exe.exists() and "CLEANUP_RETAINED" in cleaned, cleaned
                    assert "本机绑定与凭证已清除" in cleaned, cleaned
                    uninstalled = True
                finally:
                    if not uninstalled:
                        fixture_agent.replace(exe)
                restored = tomllib.loads(config_path.read_text(encoding="utf-8"))
                assert restored == {**tomllib.loads(config_before),
                                    "model_reasoning_effort": "high", "web_search": "cached"}, restored
                assert not runtime_dir.exists() and not meeting_file.exists()
                tenant_workspace = meeting_file.parents[3]
                assert not list(tenant_workspace.glob(".yue-backup-*"))
                assert not list(tenant_workspace.glob(".yue-disabled-*"))
                assert skill_doc.read_bytes() == local_edit and personal.read_bytes() == b"personal skill"
                assert output.read_bytes() == sample and history.read_bytes() == b"employee conversation history"
                assert (backup / runtime_metadata.name).read_bytes() == altered_metadata
                assert not read_state()["Device"] and not windows_credentials_exist(device, "device") and not windows_credentials_exist(device, "model")
                print("NSIS cleanup honored the running-process lock, then cleared owned resources and test credentials while retaining employee changes",flush=True)
        finally:
            try:
                if device:
                    route = f"/api/v1/devices/{device}"
                    version = send(route)["version"]
                    send(route + "/revoke", {"reason": f"{label} technical smoke completed"}, version=version)
                    if exe.is_file():
                        subprocess.run(cmd+["unlink"],input=b"y\n",stdout=subprocess.DEVNULL,check=False)
            finally:
                if protocol_fixture:
                    protocol_fixture.close()
                if task_proxy is not None and task_proxy.poll() is None:
                    task_proxy.terminate()
                    task_proxy.wait(timeout=10)
                if gateway_server is not None and gateway_server.poll() is None:
                    gateway_server.terminate()
                    gateway_server.wait(timeout=10)
                server.terminate()
                server.wait(timeout=10)
            if args.setup and not uninstalled:
                uninstaller = install_dir / "Uninstall.exe"
                subprocess.run(f'"{uninstaller}" /S _?={install_dir}',executable=str(uninstaller),check=True,timeout=60)
                assert not exe.exists(), "Windows uninstaller left its executable"
                print("Native NSIS uninstall preserved sample workspace",flush=True)
                if device and "output" in locals():
                    assert output.is_file(), "Uninstaller removed a sample document"
                if args.document_sample_fixture and "document" in locals():
                    assert document.is_file(), "Uninstaller removed the document digest output"

if __name__ == "__main__":
    main()
