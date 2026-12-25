#!/usr/bin/env bash

mac_verify_team() {
  local binary="$1" team="$2" identity
  codesign --verify --strict "$binary"
  identity="$(codesign -d --verbose=4 "$binary" 2>&1)"
  if ! grep -Fxq "TeamIdentifier=$team" <<<"$identity" ||
     ! grep -Fq "Authority=Developer ID Application:" <<<"$identity"; then
    echo "Unexpected Developer ID signing identity for $(basename "$binary")" >&2
    return 1
  fi
}

mac_notarize_app() {
  local app="$1" work="$2" submission
  mkdir -p "$work"
  ditto -c -k --sequesterRsrc --keepParent "$app" "$work/submission.zip"
  xcrun notarytool submit "$work/submission.zip" --keychain-profile "$YUE_MAC_NOTARY_PROFILE" --wait --output-format json > "$work/submission.json"
  submission="$("${YUE_PYTHON:-python3}" - "$work/submission.json" <<'PY'
import json
from pathlib import Path
import sys
import uuid

result = json.loads(Path(sys.argv[1]).read_text())
if result.get("status") != "Accepted":
    raise SystemExit(f'Apple notarization status: {result.get("status", "unknown")}')
print(uuid.UUID(result["id"]))
PY
)"
  xcrun stapler staple "$app"
  xcrun stapler validate "$app"
  echo "Apple notarization accepted $submission"
  printf '%s\n' "$submission" > "$work/notary-id"
}

mac_verify_archive() {
  local zip="$1" extract="$2" team="$3"
  ditto -x -k "$zip" "$extract"
  mac_verify_bundle "$extract/YUE Workbench.app" "$team"
}

mac_verify_bundle() {
  local app="$1" team="$2"
  codesign --verify --deep --strict "$app"
  mac_verify_team "$app" "$team"
  mac_verify_team "$app/Contents/MacOS/YUE-Workbench" "$team"
  mac_verify_team "$app/Contents/MacOS/YUE-Launcher" "$team"
  xcrun stapler validate "$app"
  spctl --assess --type execute --verbose=2 "$app"
}
