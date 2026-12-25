"""Record source, signing identities and checksums from a verified release build."""
import base64
import hashlib
import json
import os
import re
from pathlib import Path
import sys
from datetime import datetime, timezone


NOTICES = "THIRD-PARTY-NOTICES.txt"
MANIFEST = "cli-release.json"
CLI = {
    "yue-linux-x64": ("linux", "x64"),
    "yue-linux-arm64": ("linux", "arm64"),
    "yue-macos-arm64": ("macos", "arm64"),
    "yue-macos-x64": ("macos", "x64"),
    "yue-windows-x64.exe": ("windows", "x64"),
}
ARM = {"YUE-Workbench-macOS-Apple-Silicon.zip", "yue-server-macos-arm64"}
INTEL = {"YUE-Workbench-macOS-Intel.zip", "yue-server-macos-amd64"}
REQUIRED = {
    "windows": {"YUE-Workbench-Windows-x64-Setup.exe", "yue-server-windows-x64.exe"},
    "macos": ARM | INTEL,
    "macos-arm64": ARM,
    "macos-amd64": INTEL,
}


def scan(stage):
    files = {}
    for file in sorted(stage.iterdir()):
        if file.is_symlink() or not file.is_file():
            raise ValueError(f"Expected a regular file: {file.name}")
        if file.name in {"release-evidence.json", "SHA256SUMS.txt"}:
            continue
        digest = hashlib.sha256()
        with file.open("rb") as stream:
            for block in iter(lambda: stream.read(1 << 20), b""):
                digest.update(block)
        files[file.name] = {"sha256": digest.hexdigest(), "size_bytes": file.stat().st_size}
    return files


def validate_files(target, files):
    if target not in REQUIRED:
        raise ValueError(f"Unsupported release target: {target}")
    required = REQUIRED[target] | {NOTICES}
    system, _, arch = target.replace("amd64", "x64").partition("-")
    optional = {name for name, (os_name, cpu) in CLI.items()
                if system == os_name and (not arch or cpu == arch)}
    if not isinstance(files, dict) or not required <= files.keys() <= required | optional | {MANIFEST}:
        raise ValueError(f"Unexpected file set for {target}")
    for name, entry in files.items():
        if (not isinstance(entry, dict) or not isinstance(entry.get("sha256"), str)
                or not re.fullmatch("[0-9a-f]{64}", entry["sha256"])
                or type(entry.get("size_bytes")) is not int or entry["size_bytes"] < 1):
            raise ValueError(f"Invalid file evidence: {name}")


def validate_manifest(path, files):
    if path.stat().st_size > 64 << 10:
        raise ValueError("CLI manifest exceeds 64 KiB")
    manifest = json.loads(path.read_bytes())
    number = r"(?:0|[1-9][0-9]*)"
    pre = rf"(?:{number}|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
    version = rf"{number}\.{number}\.{number}(?:-{pre}(?:\.{pre})*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?"
    if (not isinstance(manifest, dict) or not isinstance(manifest.get("version"), str)
            or not re.fullmatch(version, manifest["version"]) or not isinstance(manifest.get("assets"), list)
            or not isinstance(manifest.get("published_at", ""), str)):
        raise ValueError("Invalid CLI manifest version or assets")
    remaining = files.keys() & CLI.keys()
    for asset in manifest["assets"]:
        name = asset.get("file") if isinstance(asset, dict) else None
        if (not isinstance(name, str) or name not in remaining
                or CLI[name] != (asset.get("os"), asset.get("arch"))
                or asset.get("sha256") != files[name]["sha256"]
                or type(asset.get("size")) is not int or asset["size"] < 1
                or asset["size"] != files[name]["size_bytes"]):
            raise ValueError(f"Invalid CLI asset: {name}")
        signature = asset.get("signature_b64", "")
        if not isinstance(signature, str) or (signature and len(base64.b64decode(signature, validate=True)) != 64):
            raise ValueError(f"Invalid CLI signature: {name}")
        remaining.remove(name)
    if remaining:
        raise ValueError(f"Missing CLI assets: {sorted(remaining)}")
    return manifest


def main():
    stage, build_dir = map(Path, sys.argv[1:3])
    target, revision = sys.argv[3:]
    files = scan(stage)
    validate_files(target, files)
    if MANIFEST in files:
        validate_manifest(stage / MANIFEST, files)

    if target == "windows":
        signing = {
            "certificate_thumbprint": os.environ["YUE_WINDOWS_CERT_THUMBPRINT"].upper(),
            "verified": ["setup", "agent_payload", "uninstaller_payload", "server"],
        }
        if "yue-windows-x64.exe" in files:
            signing["verified"].append("cli_payload")
    else:
        signing = {
            "team_id": os.environ["YUE_MAC_TEAM_ID"],
            "notarized_application_archives": {
                f"YUE-Workbench-macOS-{receipt.stem.removeprefix('notary-')}.zip": receipt.read_text().strip()
                for receipt in sorted(build_dir.glob("notary-*.id"))
            },
        }

    evidence = {
        "schema_version": 1,
        "target": target,
        "source_revision": revision,
        "trust_root_sha256": hashlib.sha256(base64.b64decode(os.environ["YUE_TRUST_ROOT"], validate=True)).hexdigest(),
        "verified_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "signing": signing,
        "files": files,
    }
    (stage / "release-evidence.json").write_text(json.dumps(evidence, indent=2, sort_keys=True) + "\n", encoding="utf8")


if __name__ == "__main__":
    main()
