#!/usr/bin/env bash
# Prepare a clean export for github.com/17-log/yue-workbench.
# Rewrite the module path in go.mod, packaging/build.sh, Dockerfile,
# *.go, docs/*.md (including subdirectories), and root README*.md.
#
# Usage:
#   ./scripts/prepare-oss-rename.sh github.com/17-log/yue-workbench

set -euo pipefail

NEW_MODULE="${1:-}"
OLD_MODULE="yue.local/workbench"

if [[ -z "$NEW_MODULE" ]]; then
  echo "Usage: $0 <new-go-module-path>" >&2
  echo "Example: $0 github.com/17-log/yue-workbench" >&2
  exit 2
fi

if [[ "$NEW_MODULE" == "$OLD_MODULE" ]]; then
  echo "New module path is identical to $OLD_MODULE; nothing to do." >&2
  exit 0
fi

cd "$(dirname "$0")/.."

python3 - "$OLD_MODULE" "$NEW_MODULE" <<'PY'
from pathlib import Path
import sys

old_mod, new_mod = sys.argv[1], sys.argv[2]
root = Path(".")
targets = [Path("go.mod"), Path("packaging/build.sh"), Path("Dockerfile")]
targets.extend(sorted(root.rglob("*.go")))

targets.extend(sorted(root.glob("README*.md")))
docs = root / "docs"
if docs.is_dir() and not docs.is_symlink():
    targets.extend(sorted(docs.rglob("*.md")))

updated = 0
for path in dict.fromkeys(targets):
    if ".git" in path.parts or path.is_symlink() or not path.is_file():
        continue
    raw = path.read_text(encoding="utf-8")
    if old_mod in raw:
        path.write_text(raw.replace(old_mod, new_mod), encoding="utf-8")
        updated += 1

print(f"Rewrote module path {old_mod} -> {new_mod} across {updated} file(s).")
PY

cat <<EOF

Next steps before pushing to a public GitHub repository:
  1. Verify build and tests:
       go mod tidy && go test ./...
  2. Remove host-specific AGENTS.md from the public export clone (keep it in your internal repo if needed).
  3. Create a clean public history without legacy internal commits or binary blobs:
       git checkout --orphan public-main
       git commit -m "Initial open-source release (v1.0.6)"
       git push <public-remote> public-main:main
EOF
