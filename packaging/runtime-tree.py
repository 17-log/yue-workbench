#!/usr/bin/env python3
"""Derive the installed-tree digest after checking a pinned Codex archive."""

import argparse
import hashlib
import tarfile
from pathlib import Path, PurePosixPath


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path)
    parser.add_argument("--target", required=True, help="platform directory in package/vendor")
    parser.add_argument("--archive-sha256", required=True)
    parser.add_argument("--windows", action="store_true")
    args = parser.parse_args()

    with args.archive.open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != args.archive_sha256:
            raise SystemExit("archive does not match its pinned SHA-256")

    prefix = f"package/vendor/{args.target}/"
    entries = {}
    with tarfile.open(args.archive, "r:gz") as archive:
        for item in archive:
            if not item.name.startswith(prefix):
                continue
            name = item.name[len(prefix) :].rstrip("/")
            if not name:
                continue
            path = PurePosixPath(name)
            if str(path) != name or path.is_absolute() or ".." in path.parts or any(c in name for c in "\x00\r\n\\"):
                raise SystemExit(f"invalid runtime path: {name!r}")
            for parent in path.parents:
                if parent != PurePosixPath("."):
                    entries.setdefault(str(parent), "d")
            if item.isdir():
                entries.setdefault(name, "d")
                continue
            if not item.isfile() or name in entries:
                raise SystemExit(f"invalid or duplicate runtime entry: {name!r}")
            with archive.extractfile(item) as data:
                digest = hashlib.file_digest(data, "sha256").hexdigest()
            executable = int(not args.windows and bool(item.mode & 0o100))
            entries[name] = f"f\0{item.size}\0{executable}\0{digest}"
    if not entries:
        raise SystemExit("archive contains no matching runtime")

    result = hashlib.sha256(b"YUE/runtime-tree/v1\n")
    for name, record in sorted(entries.items()):
        kind, _, meta = record.partition("\0")
        result.update((f"{kind}\0{name}" + (f"\0{meta}" if meta else "") + "\n").encode("utf-8"))
    print(result.hexdigest())


if __name__ == "__main__":
    main()
