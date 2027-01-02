#!/usr/bin/env bash
set -euo pipefail
root="${1:?release directory}"
context=$(mktemp -d)
python3 packaging/stage-image.py "$root" "$context" community
image="yue-check-${GITHUB_RUN_ID:-local}-$$"
docker build --build-arg EDITION=community -t "$image" -f packaging/Dockerfile.release "$context"
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
cid=$(docker run -d -p "127.0.0.1:$port:8780" -e "YUE_PUBLIC_URL=http://127.0.0.1:$port" "$image")
trap 'docker rm -fv "$cid" >/dev/null' EXIT
base="http://$(docker port "$cid" 8780/tcp | head -1)"
curl --fail --silent --show-error --retry 12 --retry-connrefused --retry-delay 1 "$base/readyz"
python3 scripts/check_yue_release.py --portal "$base" --manifest "$context/cli/cli-release.json"
