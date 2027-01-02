#!/usr/bin/env python3
"""Native YUE CLI upgrade smoke test. Run on a disposable CI user/keychain.

python tests/cli_upgrade.py --dist dist-community --candidate dist-test [--previous dist-1.0.6]
The candidate is a real build of the new updater with a lower release-candidate version.
All installations, service data, and assistant directories live under a temporary root.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request


# Pinned from the public v1.0.6 release, independent of the download endpoint.
PREVIOUS = {
    "yue-linux-x64": "58d97266bac4c2453b25eb68c93ef8600d953a523960e6bcd482b848d6c7ba49",
    "yue-linux-arm64": "723d572894916de4472a59a6fb7aa50a5a9f519af1b64aff8e59f9241dd00942",
    "yue-windows-x64.exe": "e934880a8acfe10b480b349531e037a758f306dbbe27dcac9186231b48709730",
    "yue-macos-arm64": "19a327d71c6bfe5e46168220ca5142aceb84ce86f10620b4e11f6ec97c408a45",
    "yue-macos-x64": "12a3afbc8ccb3aae4077d4b165d26f6772640fc255d2a7b88608a3383fbb0048",
}
HIDDEN = getattr(subprocess, "CREATE_NO_WINDOW", 0)


def require(condition, label):
    if not condition:
        raise RuntimeError(label)


def native_names():
    arch = {"amd64": "x64", "x86_64": "x64", "arm64": "arm64", "aarch64": "arm64"}[platform.machine().lower()]
    if sys.platform == "win32":
        # Windows on Arm also runs the published x64 binaries under emulation.
        return "yue-windows-x64.exe", "yue-server-windows-x64.exe"
    if sys.platform == "darwin":
        return "yue-macos-" + arch, "yue-server-macos-" + ("amd64" if arch == "x64" else arch)
    require(sys.platform == "linux", "unsupported OS")
    return "yue-linux-" + arch, ("yue-server" if arch == "x64" else "yue-server-linux-arm64")


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def previous_cli(root, name, previous):
    path = root / name
    if previous:
        shutil.copyfile(previous / name, path)
    else:
        url = "https://github.com/17-log/yue-workbench/releases/download/v1.0.6/" + name
        for attempt in range(3):
            try:
                with urllib.request.urlopen(url, timeout=60) as response:
                    require(response.geturl().startswith("https://"), "insecure release redirect")
                    path.write_bytes(response.read(32 << 20))
                break
            except OSError:
                if attempt == 2:
                    raise RuntimeError("previous release download failed") from None
                time.sleep(2 ** attempt)
    require(digest(path) == PREVIOUS[name], "previous CLI digest mismatch")
    return path


def environment(home):
    home.mkdir()
    env = {key: os.environ[key] for key in ("SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "LANG", "LC_ALL") if key in os.environ}
    if sys.platform == "darwin":
        # Preserve the session that owns the unlocked temporary CI keychain.
        for key in ("USER", "LOGNAME", "SECURITYSESSIONID", "TMPDIR"):
            if key in os.environ:
                env[key] = os.environ[key]
    for sub in ("tmp", "Roaming", "Local", ".config", ".local/share"):
        (home / sub).mkdir(parents=True, exist_ok=True)
    env.update(
        HOME=os.environ["HOME"] if sys.platform == "darwin" else str(home),
        USERPROFILE=str(home), YUE_HOME_DIR=str(home), YUE_AGENT_BRIDGE_PORT="0",
        APPDATA=str(home / "Roaming"), LOCALAPPDATA=str(home / "Local"),
        TEMP=str(home / "tmp"), TMP=str(home / "tmp"),
        XDG_CONFIG_HOME=str(home / ".config"), XDG_DATA_HOME=str(home / ".local/share"),
        PATH=os.pathsep.join([str(home), os.defpath]), NO_PROXY="127.0.0.1,localhost",
        DBUS_SESSION_BUS_ADDRESS="",
    )
    env.setdefault("TMPDIR", str(home / "tmp"))
    return env


def install(source, dest):
    shutil.copyfile(source, dest)
    dest.chmod(0o755)


def first_task(yue, home, state):
    """Exercise the installed client, including paths with spaces and UTF-8 data."""
    plan = yue("setup", "--target", "cursor")
    require(plan["status"] == "preview" and not plan["applied"], "setup preview changed files")
    skill = home / ".cursor" / "skills" / "yue-workbench" / "SKILL.md"
    require(not skill.exists(), "setup preview installed a skill")
    configured = yue("setup", "--target", "cursor", "--apply")
    require(configured["status"] == "configured" and skill.is_file(), "assistant setup failed")
    require(not (home / ".cursor" / "mcp.json").exists(), "unexpected MCP changes")
    catalog = yue("find", "客户晨会")
    require(catalog["team_status"] == "ok" and any(r.get("source") == "builtin" for r in catalog["items"]),
            "missing combined search results")
    sample = home / "跟进 sample.csv"
    args = ("run", "ke-hu-chen-hui", "--input", str(sample), "--request-id", "native-brief")
    plan = yue(*args, "--dry-run")
    receipts = state / "draft-receipts.json"
    require(not plan["network"] and not plan["write"] and not receipts.exists(), "task preview had side effects")
    sample.write_text("customer,due_date,next_action\nExample,2026-10-21,SampleNoteOnly\n", encoding="utf-8")
    result = yue(*args, "--draft")
    require(result["status"] == "completed" and result["sources"] == [sample.name], "draft source mismatch")
    require("SampleNoteOnly" not in receipts.read_text(encoding="utf-8"), "receipt contains raw data")
    require(yue("result", "native-brief")["status"] == "completed", "receipt lookup failed")
    require(yue("resume", "native-brief", "--input", str(sample))["replayed"], "replay failed")
    print("PASS assistant setup, combined discovery, local draft, receipt and replay", flush=True)


def exercise(home, source, start, target, expected_sha, portal, password, auto):
    env = environment(home)
    exe = home / ("yue.exe" if os.name == "nt" else "yue")
    state = home / "state"
    install(source, exe)
    before = digest(exe)

    def yue(*args):
        # Never print args, auth output, sessions, or server logs, even on failure.
        try:
            proc = subprocess.run([str(exe), "--state-dir", str(state), "--json", *args],
                                  cwd=home, env=env, stdin=subprocess.DEVNULL,
                                  capture_output=True, timeout=60, creationflags=HIDDEN)
            result = json.loads(proc.stdout)
        except (OSError, ValueError, subprocess.TimeoutExpired):
            raise RuntimeError(f"{args[0]} did not return JSON") from None
        require(proc.returncode == 0 and result.get("ok") is True,
                f"{args[0]} failed (exit {proc.returncode})")
        return result

    def identity():
        data = yue("whoami")
        ids = data["tenant"]["id"], data["user"]["id"], data["token"]["id"]
        require(all(ids) and data["portal_url"] == portal, "incomplete identity")
        return ids

    require(yue("version")["version"] == start, "unexpected starting version")
    try:
        yue("auth", "login", "--account", "admin", "--password", password,
            "--portal", portal, "--allow-http", "--no-browser")
        account = identity()
        check = yue("update", "--check")
        require(check["available"] and check["latest"] == target and digest(exe) == before,
                "expected a non-mutating update check")
        if auto:
            require(not yue("update", "--status")["auto_enabled"], "auto enabled by default")
            require(yue("update", "--auto", "on")["auto_enabled"], "auto enable failed")
            require(identity() == account, "trigger identity changed")
            # Do not launch or lock the executable while the worker replaces it.
            receipt = state / "cli-update.json"
            deadline = time.monotonic() + 105
            while time.monotonic() < deadline:
                if json.loads(receipt.read_bytes()).get("last_code"):
                    break
                time.sleep(0.25)
            else:
                raise RuntimeError("automatic upgrade timed out")
            status = yue("update", "--status")
            require(status["last_code"] == "UPDATED" and status["rollback_available"]
                    and status["backup_version"] == start, "automatic upgrade receipt mismatch")
        else:
            applied = yue("update", "--yes")
            require(applied["code"] == "UPDATED" and applied["applied"], "manual upgrade failed")
        require(digest(exe) == expected_sha and yue("version")["version"] == target,
                "installed release mismatch")
        require(digest(Path(str(exe) + ".bak")) == before, "previous binary was not preserved")
        require(identity() == account, "identity changed on upgrade")
        if not auto:
            first_task(yue, home, state)
        if auto:
            require(not yue("update", "--rollback")["applied"] and digest(exe) == expected_sha,
                    "rollback preview wrote the executable")
            require(yue("update", "--rollback", "--yes")["code"] == "ROLLED_BACK", "rollback failed")
            require(digest(exe) == before and yue("version")["version"] == start, "rollback digest mismatch")
            require(not yue("update", "--status")["auto_enabled"], "rollback did not disable auto")
            require(identity() == account, "identity changed after rollback")
    finally:
        if (state / "direct_session.json").is_file():
            yue("auth", "logout")
    print(f"PASS {start} -> {target}, identity and SHA-256 preserved" +
          (", automatic trigger and verified rollback" if auto else ", legacy upgrade"), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dist", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--previous", type=Path)
    args = parser.parse_args()
    name, server_name = native_names()
    dist = args.dist.resolve()
    manifest = json.loads((dist / "cli-release.json").read_bytes())
    target = manifest["version"]
    asset, = [a for a in manifest["assets"] if a["file"] == name]
    require(digest(dist / name) == asset["sha256"] and (dist / name).stat().st_size == asset["size"],
            "invalid candidate release manifest")
    print(f"Native CLI upgrade test on {name}", flush=True)
    with tempfile.TemporaryDirectory(prefix="yue upgrade ") as tmp:
        root = Path(tmp).resolve()
        previous = previous_cli(root, name, args.previous)
        server = root / server_name
        install(dist / server_name, server)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            address = "127.0.0.1:" + str(sock.getsockname()[1])
        portal = "http://" + address
        password = secrets.token_hex(24)
        env = environment(root / "portal")
        env.update(YUE_BOOTSTRAP_CODE=password, YUE_CLI_RELEASE_DIR=str(dist))
        proc = subprocess.Popen([str(server), "-listen", address, "-public-url", portal, "-auto-init",
                                 "-edition", "community", "-seed-skills", "zh", "-data-dir", str(root / "data")],
                                cwd=root, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL, creationflags=HIDDEN)
        try:
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                require(proc.poll() is None, "test server exited early")
                try:
                    with opener.open(portal + "/readyz", timeout=1) as res:
                        if res.status == 200:
                            break
                except OSError:
                    pass
                time.sleep(0.1)
            else:
                raise RuntimeError("test server did not become ready")
            exercise(root / "旧版 CLI", previous, "1.0.6", target, asset["sha256"], portal, password, False)
            exercise(root / "自动更新 CLI", args.candidate / name, target + "-rc.1", target,
                     asset["sha256"], portal, password, True)
        finally:
            if proc.poll() is None:
                proc.terminate()
            try:
                proc.wait(timeout=12)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()


if __name__ == "__main__":
    main()
