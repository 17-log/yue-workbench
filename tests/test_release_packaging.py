import base64
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]


def executable(path, source):
    path.write_text(source, encoding="utf8")
    path.chmod(0o700)


class ReleasePackaging(unittest.TestCase):
    def test_signed_build_rejects_cross_platform_signing(self):
        if sys.platform != "linux":
            self.skipTest("cross-platform gate is exercised on the Linux build host")
        with tempfile.TemporaryDirectory() as workspace:
            for target in ("windows", "macos"):
                with self.subTest(target=target):
                    output = Path(workspace, target)
                    result = subprocess.run(
                        ["bash", ROOT / "packaging/build.sh", "--release", "--target", target, "--output-dir", output],
                        text=True, capture_output=True, cwd=ROOT, timeout=15,
                    )
                    self.assertEqual(result.returncode, 2, result.stderr)
                    self.assertIn("requires", result.stderr)
                    self.assertFalse(output.exists())

    def test_notarization_status_must_be_accepted_before_stapling(self):
        with tempfile.TemporaryDirectory() as workspace:
            folder = Path(workspace)
            bin_dir = folder / "bin"
            bin_dir.mkdir()
            receipt = folder / "calls"
            executable(bin_dir / "ditto", "#!/bin/sh\nexit 0\n")
            executable(bin_dir / "xcrun", """#!/bin/sh
case "$1" in
  notarytool) printf '%s\n' "$NOTARY_RESULT" ;;
  stapler) printf '%s\n' "$2" >> "$NOTARY_CALLS" ;;
esac
""")
            env = dict(os.environ, PATH=f"{bin_dir}{os.pathsep}{os.environ['PATH']}",
                       YUE_MAC_NOTARY_PROFILE="fixture", NOTARY_CALLS=str(receipt))
            submission = "00000000-0000-0000-0000-000000000001"
            for status in ("Invalid", "Accepted"):
                with self.subTest(status=status):
                    env["NOTARY_RESULT"] = json.dumps({"status": status, "id": submission})
                    result = subprocess.run(
                        ["bash", "-e", "-c", 'source "$1"; mac_notarize_app "$2" "$3"',
                         "notarize", ROOT / "packaging/macos/notarize.sh", folder / "Test.app", folder / "request"],
                        text=True, capture_output=True, env=env, timeout=15,
                    )
                    if status == "Invalid":
                        self.assertNotEqual(result.returncode, 0)
                        self.assertIn("Apple notarization status: Invalid", result.stderr)
                        self.assertFalse(receipt.exists())
                    else:
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertEqual(receipt.read_text().splitlines(), ["staple", "validate"])
                        self.assertEqual((folder / "request/notary-id").read_text().strip(), submission)

    @unittest.skipUnless(sys.platform == "linux" and shutil.which("makensis"),
                         "Linux makensis is required to exercise the compile-time hook")
    def test_nsis_checks_generated_uninstaller_and_rejects_hook_failure(self):
        with tempfile.TemporaryDirectory(prefix="yue signing fixture ") as workspace:
            folder = Path(workspace)
            executable(folder / "powershell.exe", """#!/bin/sh
set -eu
test "$#" -eq 8
test "$5" = "-Action"
test "$6" = "Sign"
test "$7" = "-Path"
test "$(head -c 2 "$8")" = "MZ"
printf '%s\n' "$6" >> "$HOOK_RESULTS"
exit "$HOOK_RESULT"
""")
            fixture_agent = folder / "YUE-Workbench.exe"
            fixture_agent.touch()
            notices = folder / "THIRD-PARTY-NOTICES.txt"
            notices.touch()
            callback_log = folder / "calls.log"
            for hook_exit in (0, 1):
                with self.subTest(hook_exit=hook_exit):
                    env = dict(os.environ, PATH=f"{folder}{os.pathsep}{os.environ['PATH']}",
                               HOOK_RESULT=str(hook_exit), HOOK_RESULTS=str(callback_log))
                    result = subprocess.run(
                        ["makensis", "-V2", f"-DYUE_EXE={fixture_agent}", f"-DYUE_OUT={folder / ('setup-' + str(hook_exit) + '.exe')}",
                         f"-DYUE_NOTICE={notices}", f"-DYUE_WINDOWS_AUTHENTICODE_PS={folder / 'signing script.ps1'}",
                         ROOT / "packaging/windows.nsi"],
                        text=True, capture_output=True, cwd=ROOT, env=env, timeout=30,
                    )
                    self.assertEqual(result.returncode == 0, hook_exit == 0, result.stdout + result.stderr)
            self.assertEqual(callback_log.read_text().splitlines(), ["Sign", "Sign"])


    def test_release_assembly_checks_revision_and_copied_bytes(self):
        with tempfile.TemporaryDirectory() as work:
            base = Path(work)
            windows, macos, output = (base / name for name in ("windows", "macos", "downloads"))
            app_names = ("YUE-Workbench-macOS-Apple-Silicon.zip", "YUE-Workbench-macOS-Intel.zip")
            fixture = {
                "windows": (windows, ["YUE-Workbench-Windows-x64-Setup.exe", "yue-server-windows-x64.exe"], {
                    "certificate_thumbprint": "B" * 40, "verified": ["setup", "agent_payload", "uninstaller_payload", "server"],
                }),
                "macos": (macos, [*app_names, "yue-server-macos-arm64", "yue-server-macos-amd64"], {
                    "team_id": "ABCD123456", "notarized_application_archives": {
                        name: "00000000-0000-0000-0000-000000000001" for name in app_names
                    },
                }),
            }
            for target, (folder, names, signing) in fixture.items():
                folder.mkdir()
                files = {}
                for name in [*names, "THIRD-PARTY-NOTICES.txt"]:
                    body = name.encode()
                    (folder / name).write_bytes(body)
                    files[name] = {"size_bytes": len(body), "sha256": hashlib.sha256(body).hexdigest()}
                (folder / "release-evidence.json").write_text(json.dumps({
                    "schema_version": 1, "target": target, "source_revision": "a" * 40,
                    "trust_root_sha256": "b" * 64,
                    "verified_at": "2026-11-27T02:00:00Z",
                    "signing": signing, "files": files,
                }))
            command = [sys.executable, ROOT / "packaging/assemble-release.py", "--windows", windows, "--macos", macos, "--output", output]
            receipt = macos / "release-evidence.json"
            original = receipt.read_text()
            wrong = json.loads(original)
            wrong["source_revision"] = "c" * 40
            receipt.write_text(json.dumps(wrong))
            result = subprocess.run(command, capture_output=True, text=True, timeout=15)
            self.assertIn("same source revision", result.stderr)
            self.assertFalse(output.exists())
            wrong = json.loads(original)
            wrong["trust_root_sha256"] = "c" * 64
            receipt.write_text(json.dumps(wrong))
            result = subprocess.run(command, capture_output=True, text=True, timeout=15)
            self.assertIn("same offline trust root", result.stderr)
            self.assertFalse(output.exists())
            receipt.write_text(original)
            artifact = macos / app_names[0]
            content = artifact.read_bytes()
            artifact.write_bytes(content + b"!")
            result = subprocess.run(command, capture_output=True, text=True, timeout=15)
            self.assertIn("digest or size mismatch", result.stderr)
            self.assertFalse(output.exists())
            artifact.write_bytes(content)
            subprocess.run(command, check=True, timeout=15)
            manifest = (output / "SHA256SUMS.txt").read_bytes()
            self.assertFalse((output / "cli-release.json").exists())
            self.assertNotIn(b"\r", manifest)
            for row in manifest.decode("ascii").splitlines():
                digest, name = row.split("  ", 1)
                self.assertEqual(hashlib.sha256((output / name).read_bytes()).hexdigest(), digest)


    def test_native_evidence_rejects_invalid_stage(self):
        with tempfile.TemporaryDirectory() as work:
            folder = Path(work)
            for name in ("YUE-Workbench-macOS-Intel.zip", "yue-server-macos-amd64",
                         "THIRD-PARTY-NOTICES.txt", "yue-macos-x64"):
                (folder / name).write_text(name)
            command = [sys.executable, ROOT / "packaging/release-evidence.py", folder, folder, "macos-amd64", "b" * 40]
            env = dict(os.environ, YUE_TRUST_ROOT=base64.b64encode(bytes(32)).decode(), YUE_MAC_TEAM_ID="ABCDE12345")
            subprocess.run(command, env=env, check=True, timeout=15)
            for name in ("yue-macos-arm64", "cli-release.json", "directory", "link"):
                with self.subTest(name=name):
                    item = folder / name
                    if name == "directory":
                        item.mkdir()
                    elif name == "link":
                        item.symlink_to("yue-macos-x64")
                    else:
                        item.write_text(json.dumps(dict(version="1.0.6", assets=[])))
                    result = subprocess.run(command, env=env, capture_output=True, text=True, timeout=15)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("ValueError", result.stderr)
                    if item.is_dir():
                        item.rmdir()
                    else:
                        item.unlink()

    def test_native_cli_evidence_and_assembly(self):
        with tempfile.TemporaryDirectory() as work:
            base = Path(work)
            windows, macos, linux = [base / name for name in ("windows", "macos", "linux")]
            for suffix in ("Apple-Silicon", "Intel"):
                (base / f"notary-{suffix}.id").write_text("00000000-0000-0000-0000-000000000001")
            signature = base64.b64encode(bytes(64)).decode()
            order = ["yue-linux-x64", "yue-linux-arm64", "yue-macos-arm64", "yue-macos-x64", "yue-windows-x64.exe"]
            env = dict(os.environ, YUE_TRUST_ROOT=base64.b64encode(bytes(32)).decode(),
                       YUE_MAC_TEAM_ID="ABCDE12345", YUE_WINDOWS_CERT_THUMBPRINT="A" * 40)

            def evidence(folder):
                subprocess.run([sys.executable, ROOT / "packaging/release-evidence.py", folder, base,
                                folder.name, "b" * 40], env=env, check=True, timeout=15)

            def sums(folder):
                return "".join(f"{hashlib.sha256(f.read_bytes()).hexdigest()}  {f.name}\n"
                               for f in sorted(folder.iterdir()) if f.name != "SHA256SUMS.txt")

            for folder, required in (
                (windows, ["YUE-Workbench-Windows-x64-Setup.exe", "yue-server-windows-x64.exe"]),
                (macos, ["YUE-Workbench-macOS-Apple-Silicon.zip", "YUE-Workbench-macOS-Intel.zip",
                         "yue-server-macos-arm64", "yue-server-macos-amd64"]),
                (linux, []),
            ):
                folder.mkdir()
                for name in required + ["THIRD-PARTY-NOTICES.txt"]:
                    (folder / name).write_text(name)
                assets = []
                for name in reversed(order):
                    _, system, arch = Path(name).stem.split("-")
                    if system == folder.name:
                        (folder / name).write_bytes(name.encode())
                        assets.append(dict(os=system, arch=arch, file=name, size=len(name),
                                           sha256=hashlib.sha256(name.encode()).hexdigest(), signature_b64=signature))
                (folder / "cli-release.json").write_text(json.dumps(dict(version="1.0.6", assets=assets,
                                                                         published_at="2026-01-01T00:00:00Z")))
                if folder != linux:
                    evidence(folder)
                (folder / "SHA256SUMS.txt").write_text(sums(folder))

            receipt = windows / "release-evidence.json"
            proof = json.loads(receipt.read_text())
            self.assertIn("cli_payload", proof["signing"]["verified"])
            command = [sys.executable, ROOT / "packaging/assemble-release.py", "--windows", windows, "--macos", macos]
            for with_linux in (False, True):
                output = base / str(with_linux)
                if with_linux:
                    command.extend(["--linux", linux])
                subprocess.run(command + ["--output", output], check=True, timeout=15)
                manifest = json.loads((output / "cli-release.json").read_text())
                self.assertEqual([a["file"] for a in manifest["assets"]], order if with_linux else order[2:])
                for asset in manifest["assets"]:
                    body = (output / asset["file"]).read_bytes()
                    self.assertEqual(asset["sha256"], hashlib.sha256(body).hexdigest())
                    self.assertEqual(asset["size"], len(body))
                    self.assertEqual(asset["signature_b64"], signature)
                self.assertEqual((output / "SHA256SUMS.txt").read_text(), sums(output))

            def rejected(reason):
                output = base / "rejected"
                result = subprocess.run(command + ["--output", output], capture_output=True, text=True, timeout=15)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(reason, result.stderr)
                self.assertFalse(output.exists())

            for path in (windows / "cli-release.json", macos / "yue-macos-arm64", linux / "yue-linux-x64"):
                original = path.read_bytes()
                path.write_bytes(original + b" ")
                rejected("Linux checksum" if path.parent == linux else "digest or size mismatch")
                path.write_bytes(original)
            proof["files"]["unknown"] = proof["files"]["cli-release.json"]
            receipt.write_text(json.dumps(proof))
            rejected("Unexpected file set")
            manifest = windows / "cli-release.json"
            manifest.write_text(manifest.read_text().replace("1.0.6", "1.0.7"))
            evidence(windows)
            rejected("CLI versions differ")


if __name__ == "__main__":
    unittest.main()
