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
for attempt in {1..45}; do
  if curl --fail --silent --max-time 3 "$base/readyz"; then break; fi
  if [ "$attempt" = 45 ] || [ "$(docker inspect --format '{{.State.Running}}' "$cid")" != true ]; then
    echo "Image did not become ready" >&2
    docker logs --tail 12 "$cid" 2>&1 | grep -vE '管理员登录码|信任根|[Tt]oken|[Pp]assword' >&2 || true
    exit 1
  fi
  sleep 1
done
if ! python3 scripts/check_yue_release.py --portal "$base" --manifest "$context/cli/cli-release.json"; then
  docker exec "$cid" ls -la /opt/yue/cli-release/
  docker logs "$cid" 2>&1 | grep 'CLI 发布清单不可用' | tail -3 >&2 || true
  exit 1
fi
