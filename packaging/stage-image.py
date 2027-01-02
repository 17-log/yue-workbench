"""Stage a minimal Docker build context from verified release files only."""
import argparse
import hashlib
import json
from pathlib import Path
import shutil


def copy_verified(src, dest, sha):
    if not src.is_file() or src.is_symlink() or hashlib.sha256(src.read_bytes()).hexdigest() != sha:
        raise ValueError(f"missing or mismatched release file {src}")
    shutil.copyfile(src, dest)
    dest.chmod(0o644)


def sums(path):
    return {name: digest for digest, name in (line.split() for line in path.read_text().splitlines())}


def stage(root, dest, edition):
    community = root / "dist-community"
    cli, server = dest / "cli", dest / "server"
    cli.mkdir(parents=True)
    server.mkdir()
    digests = sums(community / "SHA256SUMS.txt")
    manifest = "cli-release.json"
    copy_verified(community / manifest, cli / manifest, digests[manifest])
    info = json.loads((cli / manifest).read_text())
    required = {"yue-linux-x64", "yue-linux-arm64", "yue-macos-arm64", "yue-macos-x64", "yue-windows-x64.exe"}
    if len(info["assets"]) != len(required) or {asset["file"] for asset in info["assets"]} != required:
        raise ValueError("expected five distinct platform builds")
    for asset in info["assets"]:
        name = asset["file"]
        if digests[name] != asset["sha256"] or (community / name).stat().st_size != asset["size"]:
            raise ValueError(f"invalid manifest for {name}")
        copy_verified(community / name, cli / name, digests[name])
    for arch in ("amd64", "arm64"):
        if edition == "community":
            name = "yue-server" if arch == "amd64" else "yue-server-linux-arm64"
            folder, hashes = community, digests
        else:
            folder = root / "dist-enterprise"
            hashes = sums(folder / "SHA256SUMS-enterprise.txt")
            name = "yue-server-enterprise-linux-" + arch
        copy_verified(folder / name, server / ("yue-server-" + arch), hashes[name])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("root", type=Path)
    parser.add_argument("dest", type=Path)
    parser.add_argument("edition", choices=("community", "enterprise"))
    args = parser.parse_args()
    stage(args.root, args.dest, args.edition)
