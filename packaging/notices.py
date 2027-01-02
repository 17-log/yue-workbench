#!/usr/bin/env python3
"""Collect the source notices for Go modules in the shipped programs."""
import os
from pathlib import Path
import re
import subprocess
import sys

FORMAT = "{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}"
# The release assembly compares notices produced on separate native hosts.
sys.stdout.reconfigure(encoding="utf-8", newline="\n")


def read_version() -> str:
    src = Path("protocol/protocol.go").read_text(encoding="utf-8")
    m = re.search(r'const\s+ProductVersion\s*=\s*"([^"]+)"', src)
    return m.group(1) if m else sys.exit("ProductVersion missing")


modules = set()
for platform, arch in (
    ("windows", "amd64"),
    ("darwin", "amd64"),
    ("darwin", "arm64"),
    ("linux", "amd64"),
    ("linux", "arm64"),
):
    packages = ["./cmd/yue-agent", "./cmd/yue-server"]
    if platform == "darwin":
        packages.append("./cmd/yue-launcher")
    proc = subprocess.run(
        ["go", "list", "-deps", "-f", FORMAT, *packages],
        env={**os.environ, "GOOS": platform, "GOARCH": arch, "CGO_ENABLED": "0"},
        check=True, text=True, capture_output=True,
    )
    modules.update(line for line in proc.stdout.splitlines() if line)
print(f"YUE AI Workbench {read_version()} – Third-party notices\n")
print("The separately downloaded Codex runtime retains its upstream layout and notices.")
print("The Windows setup bootstrap is produced by NSIS.")
print("CC Switch is an implementation reference. Its MIT license follows.\n")
print(Path("docs/CC-Switch-MIT.txt").read_text(encoding="utf-8"))
for line in sorted(modules):
    module, version, directory = line.split("\t")
    print(f"\n{module} {version}")
    terms = [
        p for p in Path(directory).iterdir()
        if p.is_file() and p.name.upper().startswith(("LICENSE", "LICENCE", "COPYING", "NOTICE", "PATENTS"))
    ]
    if not terms:
        raise SystemExit(f"No source license path for {module} {version}")
    for p in sorted(terms):
        print(p.name)
        print(p.read_text(encoding="utf-8", errors="replace"))
