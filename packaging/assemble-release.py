"""Combine native release outputs from one revision for the portal downloads directory."""
import argparse
from datetime import datetime
import hashlib
import json
from pathlib import Path
import re
import runpy
import shutil
import tempfile
from uuid import UUID


# Share the native builder's policy, including canonical asset order.
policy = runpy.run_path(str(Path(__file__).with_name("release-evidence.py")))
CLI = policy["CLI"]
MANIFEST = policy["MANIFEST"]
NOTICES = policy["NOTICES"]
MACOS_APPS = {name for name in policy["REQUIRED"]["macos"] if name.endswith(".zip")}


def load_receipt(folder, target):
    path = folder / "release-evidence.json"
    if path.is_symlink() or not path.is_file():
        raise ValueError(f"Missing regular receipt for {target}")
    receipt = json.loads(path.read_text(encoding="utf8"))
    if receipt["schema_version"] != 1 or receipt["target"] != target:
        raise ValueError(f"Unexpected release receipt for {target}")
    revision = receipt["source_revision"]
    if not re.fullmatch(r"(?:[0-9a-f]{40}|[0-9a-f]{64})", revision):
        raise ValueError(f"Invalid source revision for {target}")
    if not re.fullmatch(r"[0-9a-f]{64}", receipt["trust_root_sha256"]):
        raise ValueError(f"Invalid embedded trust root for {target}")
    verified_at = receipt["verified_at"]
    if not re.fullmatch(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z", verified_at):
        raise ValueError(f"Invalid verification time for {target}")
    datetime.strptime(verified_at, "%Y-%m-%dT%H:%M:%SZ")
    policy["validate_files"](target, receipt["files"])
    allowed = receipt["files"].keys() | {"release-evidence.json", "SHA256SUMS.txt"}
    for item in folder.iterdir():
        if item.name not in allowed or item.is_symlink() or not item.is_file():
            raise ValueError(f"Unexpected package entry: {item.name}")
    signing = receipt["signing"]
    if target == "windows":
        core = {"setup", "agent_payload", "uninstaller_payload", "server"}
        checks = signing["verified"]
        if (not isinstance(checks, list) or len(checks) != len(set(checks))
                or not core <= set(checks) <= core | {"cli_payload"}
                or not re.fullmatch(r"[0-9A-F]{40}", signing["certificate_thumbprint"])):
            raise ValueError("Windows signing checks are incomplete")
    else:
        submissions = signing["notarized_application_archives"]
        if set(submissions) != MACOS_APPS or not re.fullmatch(r"[A-Z0-9]{10}", signing["team_id"]):
            raise ValueError("macOS notarization checks are incomplete")
        for submission in submissions.values():
            receipt_id = UUID(submission)
            if receipt_id.int == 0 or str(receipt_id) != submission:
                raise ValueError("Invalid macOS notarization receipt ID")
    return receipt


def verified_copy(source, destination, expected):
    if not source.is_file() or source.is_symlink():
        raise ValueError(f"Missing packaged file {source.name}")
    digest = hashlib.sha256()
    size = 0
    with source.open("rb") as original, destination.open("xb") as copied:
        for block in iter(lambda: original.read(1 << 20), b""):
            digest.update(block)
            copied.write(block)
            size += len(block)
    if expected["sha256"] != digest.hexdigest() or expected["size_bytes"] != size:
        raise ValueError(f"Package digest or size mismatch for {source.name}")
    shutil.copymode(source, destination)


def linux_files(folder, notices):
    files = policy["scan"](folder)
    binaries = {name for name, (system, _) in CLI.items() if system == "linux"}
    # build.sh --target linux also produces the server and desktop packages.
    desktop = {"yue-server", "YUE-Workbench-Linux-x64", "YUE-Workbench-Linux-arm64"}
    if not binaries <= files.keys() <= binaries | desktop | {NOTICES, MANIFEST}:
        raise ValueError("Unexpected Linux file set")
    if any(files[name]["size_bytes"] < 1 for name in binaries):
        raise ValueError("Empty Linux CLI binary")
    if NOTICES in files and files[NOTICES] != notices:
        raise ValueError("Linux source notices differ")
    sums = folder / "SHA256SUMS.txt"
    if sums.exists() or sums.is_symlink():
        if sums.is_symlink() or not sums.is_file():
            raise ValueError("Invalid Linux checksum manifest")
        pins = {}
        for row in sums.read_text().splitlines():
            digest, name = row.split("  ", 1)
            if name in pins or name not in files or digest != files[name]["sha256"]:
                raise ValueError(f"Invalid Linux checksum: {name}")
            pins[name] = digest
        if not files.keys() <= pins.keys():
            raise ValueError("Incomplete Linux checksums")
    return {name: files[name] for name in files.keys() - desktop}


def merge_manifests(stage, manifests, files):
    if not manifests:
        return
    versions = {m["version"] for m in manifests}
    if len(versions) != 1:
        raise ValueError("CLI versions differ")
    assets = {a["file"]: a for m in manifests for a in m["assets"]}
    for name in files.keys() & CLI.keys():
        system, arch = CLI[name]
        entry = files[name]
        assets.setdefault(name, dict(os=system, arch=arch, file=name,
                                     sha256=entry["sha256"], size=entry["size_bytes"]))
    notes = next((m.get("notes", "") for m in manifests if isinstance(m.get("notes"), str) and m.get("notes")), "")
    merged = dict(version=versions.pop(), notes=notes,
                  published_at=max(m.get("published_at", "") for m in manifests),
                  assets=[assets[name] for name in CLI if name in assets])
    (stage / MANIFEST).write_bytes((json.dumps(merged, indent=2, sort_keys=True) + "\n").encode())


def assemble(windows, macos, output, linux=None):
    win_receipt = load_receipt(windows, "windows")
    mac_receipt = load_receipt(macos, "macos")
    if win_receipt["source_revision"] != mac_receipt["source_revision"]:
        raise ValueError("Builds must use the same source revision")
    if win_receipt["trust_root_sha256"] != mac_receipt["trust_root_sha256"]:
        raise ValueError("Builds must use the same offline trust root")
    if win_receipt["files"][NOTICES] != mac_receipt["files"][NOTICES]:
        raise ValueError("The two builds have different source notices")
    if output.exists() or output.is_symlink():
        raise ValueError("Choose a new directory for the combined release")

    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".yue-assemble-", dir=output.parent) as work:
        stage = Path(work, "release")
        stage.mkdir()
        manifests = []
        combined = {}
        inputs = [(windows, win_receipt), (macos, mac_receipt)]
        if linux is not None:
            inputs.append((linux, {"target": "linux", "files": linux_files(linux, win_receipt["files"][NOTICES])}))
        for folder, receipt in inputs:
            target = receipt["target"]
            files = receipt["files"]
            for name, checksum in files.items():
                dest = stage / name
                if name == MANIFEST or name in combined:
                    dest = Path(work, f"{target}-{name}")
                verified_copy(folder / name, dest, checksum)
            if MANIFEST in files:
                manifests.append(policy["validate_manifest"](Path(work, f"{target}-{MANIFEST}"), files))
            combined.update(files)
            if target == "linux":
                continue
            (stage / f"release-evidence-{receipt['target']}.json").write_text(
                json.dumps(receipt, indent=2, sort_keys=True) + "\n", encoding="utf8"
            )
        merge_manifests(stage, manifests, combined)
        checksums = []
        for path in sorted(stage.iterdir()):
            digest = hashlib.sha256()
            with path.open("rb") as stream:
                for block in iter(lambda: stream.read(1 << 20), b""):
                    digest.update(block)
            checksums.append(f"{digest.hexdigest()}  {path.name}\n")
        with (stage / "SHA256SUMS.txt").open("w", encoding="ascii", newline="\n") as manifest:
            manifest.write("".join(checksums))
        if output.exists() or output.is_symlink():
            raise ValueError("Combined release destination already exists")
        stage.rename(output)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--windows", type=Path, required=True)
    parser.add_argument("--macos", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--linux", type=Path)
    args = parser.parse_args()
    try:
        assemble(args.windows, args.macos, args.output, args.linux)
    except (KeyError, TypeError, OSError, ValueError) as error:
        parser.exit(1, f"Release assembly failed: {error}\n")


if __name__ == "__main__":
    main()
