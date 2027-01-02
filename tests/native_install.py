#!/usr/bin/env python3
"""Smoke-test packaged YUE on a disposable native runner with a fresh profile."""
import argparse
import hashlib
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import platform
import plistlib
import re
import shutil
import subprocess
import sys
import tempfile
import time


def check_gui(agent, state, env, version):
    # Keep the launch token inside the fixture. HTTPConnection does not use
    # proxies or follow redirects, including on the authenticated requests.
    state_file = state / "gui-state.json"
    command = [agent, "--state-dir", state, "gui", "--no-browser"]
    with subprocess.Popen(command, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL) as process:
        try:
            deadline = time.monotonic() + 25
            while not state_file.is_file():
                if process.poll() is not None:
                    raise RuntimeError(f"GUI exited during startup ({process.returncode})")
                if time.monotonic() >= deadline:
                    raise TimeoutError("Timed out waiting for GUI startup")
                time.sleep(0.1)
            info = json.loads(state_file.read_text(encoding="utf-8"))
            match = re.fullmatch(r"http://127\.0\.0\.1:([0-9]{1,5})", info["origin"])
            assert match and info["pid"] == process.pid and info["token"], "Unexpected GUI owner or origin"

            def request(path, status=200, method="GET", authenticated=False):
                conn = HTTPConnection("127.0.0.1", int(match[1]), timeout=15)
                try:
                    headers = {"Origin": info["origin"]}
                    if authenticated:
                        headers["X-YUE-GUI-Token"] = info["token"]
                    conn.request(method, path, headers=headers)
                    with conn.getresponse() as response:
                        assert response.status == status, f"{method} {path} returned HTTP {response.status}"
                        return response.read()
                finally:
                    conn.close()

            page = request("/").decode("utf-8")
            assert "<title>YUE" in page and 'id="app"' in page
            for asset in ("/gui.js", "/gui.css"):
                assert asset in page and request(asset).strip(), f"Missing GUI asset {asset}"
            request("/api/state", status=401)
            report = json.loads(request("/api/state", authenticated=True))
            assert report["version"] == version and report["logged_in"] is False
            assert json.loads(request("/api/quit", method="POST", authenticated=True))["ok"]
            assert process.wait(timeout=10) == 0 and not state_file.exists(), "GUI did not close cleanly"
        finally:
            if process.poll() is None:
                process.kill()


def check_installed(cli, agent, notices, state, env, version, asset):
    assert notices.stat().st_size > 0, "Missing packaged notices"
    assert cli.stat().st_size == asset["size"]
    assert hashlib.sha256(cli.read_bytes()).hexdigest() == asset["sha256"], "Installed CLI differs from release"
    expected = f"YUE Workbench {version}"
    commands = [[cli, "version"], [agent, "-version"]]
    if sys.platform == "win32":
        commands.append([agent.with_name("yue-agent.exe"), "version"])
    if sys.platform == "darwin":
        commands.append([agent.with_name("YUE-Launcher"), "--check"])
    for command in commands:
        result = subprocess.check_output(command, env=env, timeout=15).decode("utf-8").strip()
        assert result == expected, f"{command[0].name} version differs from release"
    check_gui(agent, state, env, version)


def windows_install(dist, target, check, version):
    import winreg

    app = r"Software\YUE Workbench"
    protocol = r"Software\Classes\yue"
    uninstall = r"Software\Microsoft\Windows\CurrentVersion\Uninstall\YUE Workbench"

    def value(key, name):
        try:
            with winreg.OpenKey(winreg.HKEY_CURRENT_USER, key) as handle:
                return winreg.QueryValueEx(handle, name)[0]
        except FileNotFoundError:
            return None

    def require_clean_profile():
        for key in (app, protocol, uninstall):
            try:
                with winreg.OpenKey(winreg.HKEY_CURRENT_USER, key):
                    raise RuntimeError("Existing YUE registration. Use a disposable Windows runner.")
            except FileNotFoundError:
                pass

    setup = dist / "YUE-Workbench-Windows-x64-Setup.exe"
    if (dist / "yue-onboard.json").exists():
        raise RuntimeError("Use a clean distribution without onboarding data")
    require_clean_profile()
    old_path = value("Environment", "Path") or ""
    agent = target / "YUE-Workbench.exe"
    cli = target / "yue.exe"
    uninstaller = target / "Uninstall.exe"
    marker = target / "personal.txt"
    try:
        for attempt in range(2):
            # NSIS requires /D= to be last, with an unquoted destination.
            subprocess.run(f'"{setup}" /S /D={target}', executable=str(setup), check=True, timeout=120)
            assert value(app, "InstallPath") == str(target)
            assert value(uninstall, "DisplayVersion") == version
            assert value(protocol + r"\shell\open\command", "") == f'"{agent}" "%1"'
            assert value("Environment", "Path") == (old_path + ";" if old_path else "") + str(target)
            assert uninstaller.is_file(), "Missing NSIS uninstaller"
            if attempt == 0:
                marker.write_bytes(b"keep")
            assert marker.read_bytes() == b"keep", "Reinstall modified unrelated data"
            check(cli, agent, target / "THIRD-PARTY-NOTICES.txt")
    finally:
        if uninstaller.is_file():
            subprocess.run(f'"{uninstaller}" /S _?={target}', executable=str(uninstaller), check=True, timeout=90)
    assert not any((target / name).exists() for name in ("yue.exe", "yue-agent.exe", "YUE-Workbench.exe"))
    assert marker.read_bytes() == b"keep", "Uninstall modified unrelated data"
    assert (value("Environment", "Path") or "") == old_path, "Uninstall changed the original PATH"
    require_clean_profile()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dist", type=Path, required=True)
    dist = parser.parse_args().dist.resolve()
    system = {"darwin": "macos", "win32": "windows", "linux": "linux"}[sys.platform]
    arch = {"arm64": "arm64", "aarch64": "arm64", "amd64": "x64", "x86_64": "x64"}[platform.machine().lower()]
    release = json.loads((dist / "cli-release.json").read_text(encoding="utf-8"))
    version = release["version"]
    asset, = [a for a in release["assets"] if (a["os"], a["arch"]) == (system, arch)]
    with tempfile.TemporaryDirectory(prefix="YUE 安装验证 ") as temp:
        root = Path(temp)
        target = root / "安装 目录"
        home = root / "home"
        home.mkdir()
        env = {k: v for k, v in os.environ.items() if not k.upper().startswith(("YUE_", "CODEX_"))}
        env.update(HOME=str(home), USERPROFILE=str(home), APPDATA=str(home / "roaming"),
                   LOCALAPPDATA=str(home / "local"), XDG_CONFIG_HOME=str(home / ".config"),
                   YUE_AGENT_BRIDGE_PORT="0", YUE_AGENT_NO_BROWSER="1")

        def check(cli, agent, notices):
            check_installed(cli, agent, notices, root / "状态", env, version, asset)

        if system == "windows":
            windows_install(dist, target, check, version)
        elif system == "macos":
            suffix = {"arm64": "Apple-Silicon", "x64": "Intel"}[arch]
            package = dist / f"YUE-Workbench-macOS-{suffix}.zip"
            subprocess.run(["/usr/bin/ditto", "-x", "-k", package, target], check=True, timeout=120)
            contents = target / "YUE Workbench.app" / "Contents"
            info = plistlib.loads((contents / "Info.plist").read_bytes())
            assert info["CFBundleExecutable"] == "YUE-Launcher"
            assert info["CFBundleVersion"] == info["CFBundleShortVersionString"] == version
            binaries = contents / "MacOS"
            check(binaries / "yue", binaries / "YUE-Workbench", contents / "Resources" / "THIRD-PARTY-NOTICES.txt")
        else:
            target.mkdir()
            for name, source in (("yue", f"yue-linux-{arch}"), ("YUE-Workbench", f"YUE-Workbench-Linux-{arch}")):
                shutil.copyfile(dist / source, target / name)
                (target / name).chmod(0o755)
            check(target / "yue", target / "YUE-Workbench", dist / "THIRD-PARTY-NOTICES.txt")
    print(f"YUE {version} {system}/{arch}: native installation, CLI integrity and loopback GUI passed")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Run this smoke test with Python assertions enabled")
    main()
