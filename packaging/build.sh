#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
repo="$(pwd -P)"
target=all
output="$repo/dist"
release=false
edition="${YUE_EDITION:-community}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target)
      target="${2:?missing build target}"
      shift 2
      ;;
    --output-dir)
      output="${2:?missing output directory}"
      shift 2
      ;;
    --edition)
      edition="${2:?missing edition (community or enterprise)}"
      shift 2
      ;;
    --release)
      release=true
      shift
      ;;
    *)
      echo "Usage: packaging/build.sh [--target all|linux|windows|macos|macos-arm64|macos-amd64] [--edition community|enterprise] [--output-dir PATH] [--release]" >&2
      exit 2
      ;;
  esac
done

case "$target" in
  all|linux|windows|macos|macos-arm64|macos-amd64) ;;
  *) echo "Unsupported build target: $target" >&2; exit 2 ;;
esac

host="$(uname -s)"
windows_native=false
case "$host" in MINGW*|MSYS*|CYGWIN*) windows_native=true ;; esac

if "$release"; then
  case "$target" in
    windows)
      if ! "$windows_native"; then
        echo "The Windows release build requires native Windows with a Bash shell and Windows SDK SignTool." >&2
        exit 2
      fi
      : "${YUE_WINDOWS_CERT_THUMBPRINT:?Windows signing certificate thumbprint is required}"
      : "${YUE_WINDOWS_TIMESTAMP_URL:?Windows RFC 3161 timestamp service is required}"
      ;;
    macos|macos-arm64|macos-amd64)
      if [[ "$host" != Darwin ]]; then
        echo "The macOS release build requires macOS with Xcode command-line tools." >&2
        exit 2
      fi
      : "${YUE_MAC_SIGN_IDENTITY:?macOS Developer ID Application identity is required}"
      : "${YUE_MAC_TEAM_ID:?macOS Apple Developer Team ID is required}"
      : "${YUE_MAC_NOTARY_PROFILE:?macOS notarytool Keychain profile is required}"
      if [[ ! "$YUE_MAC_TEAM_ID" =~ ^[A-Z0-9]{10}$ ]]; then
        echo "Invalid Apple Developer Team ID." >&2
        exit 2
      fi
      ;;
    *) echo "Select a native Windows or macOS target for a signed release." >&2; exit 2 ;;
  esac
  : "${YUE_TRUST_ROOT:?The installer requires the offline signing root public key}"
  if [[ -e "$output" || -L "$output" ]]; then
    echo "Choose a new output directory for the signed release." >&2
    exit 2
  fi
  if [[ -n "$(git status --porcelain)" ]]; then
    echo "The signed release must be built from a clean source revision." >&2
    exit 2
  fi
  revision="$(git rev-parse HEAD)"
fi

if [[ "$target" != all && "$output" == "$repo/dist" ]]; then
  echo "Select a separate output directory for a platform-specific build." >&2
  exit 2
fi

output_parent="$(dirname "$output")"
mkdir -p "$output_parent"
output_parent="$(cd "$output_parent" && pwd -P)"
output="$output_parent/$(basename "$output")"
build_dir="$(mktemp -d "$output_parent/.yue-build.XXXXXXXX")"
trap 'rm -rf "$build_dir"' EXIT
stage="$build_dir/output"
mkdir -p "$stage"

export CGO_ENABLED=0
python_bin="${YUE_PYTHON:-python3}"
yue_version="$("$python_bin" -c 'import re, pathlib, sys; m=re.search(r"const\s+ProductVersion\s*=\s*\"([^\"]+)\"", pathlib.Path("protocol/protocol.go").read_text(encoding="utf-8")); print(m.group(1) if m else sys.exit("ProductVersion missing"))')"
if [[ -n "${YUE_CLI_VERSION:-}" && "$YUE_CLI_VERSION" != "$yue_version" ]]; then
  echo "YUE_CLI_VERSION must match ProductVersion ($yue_version)" >&2
  exit 2
fi
server_tags=()
if [[ "$edition" == "enterprise" ]]; then
  server_tags=(-tags enterprise)
fi
agent_flags=()
agent_ldflags=""
if [[ -n "${YUE_TRUST_ROOT:-}" ]]; then
  "$python_bin" - <<'PY'
import base64
import os
value = os.environ["YUE_TRUST_ROOT"]
try:
    key = base64.b64decode(value, validate=True)
    if len(key) != 32 or base64.b64encode(key).decode("ascii") != value:
        raise ValueError()
except ValueError:
    raise SystemExit("YUE_TRUST_ROOT must be a canonical base64 Ed25519 public key.")
PY
  agent_ldflags="-X github.com/17-log/yue-workbench/protocol.EmbeddedTrustRoot=$YUE_TRUST_ROOT"
fi
if [[ -n "${YUE_CLI_VERSION:-}" ]]; then
  agent_ldflags="${agent_ldflags:+$agent_ldflags }-X github.com/17-log/yue-workbench/internal/agent.buildVersion=$YUE_CLI_VERSION"
fi
if [[ -n "$agent_ldflags" ]]; then
  agent_flags=(-ldflags "$agent_ldflags")
fi
"$python_bin" packaging/notices.py > "$stage/THIRD-PARTY-NOTICES.txt"

win_path() {
  if "$windows_native"; then
    cygpath -am "$1"
  else
    printf '%s' "$1"
  fi
}

authenticode() {
  MSYS2_ARG_CONV_EXCL='*' powershell.exe -NoProfile -NonInteractive -File \
    "$(win_path "$repo/packaging/windows-authenticode.ps1")" -Action "$1" -Path "$(win_path "$2")"
}

build_windows() {
  local bin="$build_dir/windows/YUE-Workbench.exe"
  local cli_bin="$build_dir/windows/yue-agent.exe"
  local yue_bin="$build_dir/windows/yue.exe"
  local server="$stage/yue-server-windows-x64.exe"
  local setup="$stage/YUE-Workbench-Windows-x64-Setup.exe"
  local makensis="${YUE_MAKENSIS:-makensis}"
  local options=(-V2)
  mkdir -p "$build_dir/windows"
  GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-H windowsgui${agent_ldflags:+ $agent_ldflags}" -o "$bin" ./cmd/yue-agent
  GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$cli_bin" ./cmd/yue-agent
  GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$yue_bin" ./cmd/yue
  GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false "${server_tags[@]}" -o "$server" ./cmd/yue-server
  if "$release"; then
    authenticode Sign "$bin"
    authenticode Sign "$cli_bin"
    authenticode Sign "$yue_bin"
    authenticode Sign "$server"
    options+=("-DYUE_WINDOWS_AUTHENTICODE_PS=$(win_path "$repo/packaging/windows-authenticode.ps1")")
  elif [[ -n "${YUE_WINDOWS_SIGN_SCRIPT:-}" ]]; then
    "$YUE_WINDOWS_SIGN_SCRIPT" "$bin"
    "$YUE_WINDOWS_SIGN_SCRIPT" "$cli_bin"
    "$YUE_WINDOWS_SIGN_SCRIPT" "$yue_bin"
    "$YUE_WINDOWS_SIGN_SCRIPT" "$server"
  fi
  cp "$yue_bin" "$stage/yue-windows-x64.exe"

  MSYS2_ARG_CONV_EXCL='*' "$makensis" "${options[@]}" \
    "-DYUE_VERSION=$yue_version" \
    "-DYUE_EXE=$(win_path "$bin")" \
    "-DYUE_CLI_EXE=$(win_path "$cli_bin")" \
    "-DYUE_BIN_EXE=$(win_path "$yue_bin")" \
    "-DYUE_OUT=$(win_path "$setup")" \
    "-DYUE_NOTICE=$(win_path "$stage/THIRD-PARTY-NOTICES.txt")" \
    "$(win_path "$repo/packaging/windows.nsi")"

  if "$release"; then
    authenticode Sign "$setup"
  elif [[ -n "${YUE_WINDOWS_SIGN_SCRIPT:-}" ]]; then
    "$YUE_WINDOWS_SIGN_SCRIPT" "$setup"
  fi
}

build_mac() {
  local arch="$1" suffix="$2" archive base app server cli_arch
  base="$build_dir/$arch"
  app="$base/YUE Workbench.app"
  server="$stage/yue-server-macos-$arch"
  archive="$stage/YUE-Workbench-macOS-$suffix.zip"
  mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
  cp "$stage/THIRD-PARTY-NOTICES.txt" "$app/Contents/Resources/"
  cp packaging/macos/Info.plist "$app/Contents/Info.plist"
  "$python_bin" - "$app/Contents/Info.plist" "$yue_version" <<'PYPLIST'
import pathlib, plistlib, sys
path = pathlib.Path(sys.argv[1])
info = plistlib.loads(path.read_bytes())
info["CFBundleVersion"] = info["CFBundleShortVersionString"] = sys.argv[2]
path.write_bytes(plistlib.dumps(info, sort_keys=False))
PYPLIST
  GOOS=darwin GOARCH="$arch" go build -trimpath -buildvcs=false "${server_tags[@]}" -o "$server" ./cmd/yue-server
  GOOS=darwin GOARCH="$arch" go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$app/Contents/MacOS/YUE-Workbench" ./cmd/yue-agent
  GOOS=darwin GOARCH="$arch" go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$app/Contents/MacOS/yue" ./cmd/yue
  GOOS=darwin GOARCH="$arch" go build -trimpath -buildvcs=false -o "$app/Contents/MacOS/YUE-Launcher" ./cmd/yue-launcher

  if [[ -n "${YUE_MAC_SIGN_IDENTITY:-}" ]]; then
    codesign --force --options runtime --timestamp --sign "$YUE_MAC_SIGN_IDENTITY" "$app/Contents/MacOS/YUE-Workbench"
    codesign --force --options runtime --timestamp --sign "$YUE_MAC_SIGN_IDENTITY" "$app/Contents/MacOS/yue"
    codesign --force --options runtime --timestamp --sign "$YUE_MAC_SIGN_IDENTITY" \
      --entitlements packaging/macos/Launcher.entitlements "$app"
    codesign --verify --deep --strict "$app"
    if "$release"; then
      codesign --force --options runtime --timestamp --sign "$YUE_MAC_SIGN_IDENTITY" "$server"
      mac_verify_team "$server" "$YUE_MAC_TEAM_ID"
    fi
    if [[ -n "${YUE_MAC_NOTARY_PROFILE:-}" ]]; then
      mac_notarize_app "$app" "$base/notary"
    fi
  fi
  cli_arch="${arch/amd64/x64}"
  cp "$app/Contents/MacOS/yue" "$stage/yue-macos-$cli_arch"
  if "$release"; then
    mac_verify_team "$stage/yue-macos-$cli_arch" "$YUE_MAC_TEAM_ID"
  fi

  if command -v ditto >/dev/null; then
    ditto -c -k --sequesterRsrc --keepParent "$app" "$archive"
  else
    "$python_bin" - "$app" "$archive" <<'PY'
from pathlib import Path
import sys, zipfile
app, output = map(Path, sys.argv[1:])
with zipfile.ZipFile(output, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=7) as archive:
    for item in sorted(app.rglob("*")):
        if item.is_file():
            archive.write(item, item.relative_to(app.parent))
PY
  fi
  if "$release"; then
    mac_verify_archive "$archive" "$base/verifying" "$YUE_MAC_TEAM_ID"
    cp "$base/notary/notary-id" "$build_dir/notary-$suffix.id"
  fi
}

case "$target" in
  all|linux)
    GOOS=linux go build -trimpath -buildvcs=false "${server_tags[@]}" -o "$stage/yue-server" ./cmd/yue-server
    GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$stage/YUE-Workbench-Linux-x64" ./cmd/yue-agent
    GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$stage/yue-linux-x64" ./cmd/yue
    GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$stage/YUE-Workbench-Linux-arm64" ./cmd/yue-agent
    GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false "${agent_flags[@]}" -o "$stage/yue-linux-arm64" ./cmd/yue
    ;;
esac
case "$target" in all|windows) build_windows ;; esac
case "$target" in
  all|macos|macos-arm64|macos-amd64)
    # shellcheck source=packaging/macos/notarize.sh
    source packaging/macos/notarize.sh
    case "$target" in all|macos|macos-arm64) build_mac arm64 Apple-Silicon ;; esac
    case "$target" in all|macos|macos-amd64) build_mac amd64 Intel ;; esac
    ;;
esac

"$python_bin" - "$stage" "${YUE_CLI_VERSION:-$yue_version}" <<'PY'
import datetime, hashlib, json, pathlib, sys

stage = pathlib.Path(sys.argv[1])
assets = []
for name in ("yue-linux-x64", "yue-linux-arm64", "yue-macos-arm64", "yue-macos-x64", "yue-windows-x64.exe"):
    path = stage / name
    if path.is_file():
        _, system, arch = path.stem.split("-")
        assets.append(dict(os=system, arch=arch, file=name, sha256=hashlib.sha256(path.read_bytes()).hexdigest(),
                           size=path.stat().st_size))
published = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
manifest = dict(version=sys.argv[2], published_at=published, notes="", assets=assets)
(stage / "cli-release.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
PY

if "$release"; then
  if [[ "$(git rev-parse HEAD)" != "$revision" ]] || ! git diff --quiet || ! git diff --cached --quiet; then
    echo "Source revision changed during the signed build." >&2
    exit 2
  fi
  "$python_bin" packaging/release-evidence.py "$stage" "$build_dir" "$target" "$revision"
fi

(
  cd "$stage"
  if command -v sha256sum >/dev/null; then
    sha256sum -- * > SHA256SUMS.tmp
  else
    shasum -a 256 -- * > SHA256SUMS.tmp
  fi
  mv SHA256SUMS.tmp SHA256SUMS.txt
)

if "$release"; then
  "$python_bin" - "$stage" "$output" <<'PY'
import sys
from pathlib import Path
source, target = map(Path, sys.argv[1:])
if target.exists() or target.is_symlink():
    raise SystemExit("Signed release destination already exists")
source.rename(target)
PY
else
  mkdir -p "$output"
  # Move the checksums after the packaged contents.
  for artifact in "$stage"/*; do
    [[ "$(basename "$artifact")" == SHA256SUMS.txt ]] || mv -f "$artifact" "$output/"
  done
  mv -f "$stage/SHA256SUMS.txt" "$output/"
fi
