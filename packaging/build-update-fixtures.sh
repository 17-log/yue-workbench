#!/usr/bin/env bash
# Disposable older binaries for native upgrade and rollback tests only.
set -euo pipefail
out=${1:?fixture output directory}
mkdir -p "$out"
version=$(sed -nE 's/.*ProductVersion[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' protocol/*.go)
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
for target in linux/amd64/linux-x64 windows/amd64/windows-x64.exe darwin/arm64/macos-arm64 darwin/amd64/macos-x64; do
  IFS=/ read -r os arch file <<< "$target"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -buildvcs=false \
    -ldflags "-X github.com/17-log/yue-workbench/internal/agent.buildVersion=$version-rc.1" \
    -o "$out/yue-$file" ./cmd/yue
done
