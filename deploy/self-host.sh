#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
repo="$(pwd -P)"

usage() {
  cat <<'EOF'
YUE AI Workbench — Self-Hosting Helper Script

Usage:
  ./deploy/self-host.sh docker   [--https] [--build]
                                             Start via Docker Compose (pulls GHCR by default; --build compiles from source)
  ./deploy/self-host.sh native   [PORT]      Run single-binary Community Edition locally (SQLite, zero Docker)
  ./deploy/self-host.sh bundle   <PORTAL_URL> <TENANT_NAME> [OUT_DIR]
                                             Generate offline signature-preserving distribution ZIPs

Environment overrides:
  YUE_EDITION        community (default) | enterprise
  YUE_BILLING_MODE   metering_only (default in community) | prepaid_ledger
  YUE_BRAND_NAME     Custom workspace brand name (default: YUE AI Workbench)
  YUE_CURRENCY       CNY | USD
  YUE_CHANNELS_FILE  Optional JSON/YAML file of model channels to seed on startup
EOF
}

set_env_kv() {
  local file="$1" key="$2" value="$3"
  python3 - "$file" "$key" "$value" <<'PY'
from pathlib import Path
import sys

path = Path(sys.argv[1])
key, value = sys.argv[2], sys.argv[3]
lines = path.read_text(encoding="utf-8").splitlines()
prefix = key + "="
replaced = False
for i, line in enumerate(lines):
    if line.startswith(prefix):
        lines[i] = f"{prefix}{value}"
        replaced = True
        break
if not replaced:
    lines.append(f"{prefix}{value}")
path.write_text("\n".join(lines) + "\n", encoding="utf-8")
PY
}

read_env_val() {
  local file="$1" key="$2"
  python3 - "$file" "$key" <<'PY'
from pathlib import Path
import sys

path, key = Path(sys.argv[1]), sys.argv[2]
prefix = key + "="
if path.is_file():
    for line in path.read_text(encoding="utf-8").splitlines():
        if line.startswith(prefix):
            val = line[len(prefix):].strip().strip('"').strip("'")
            print(val)
            break
PY
}

mode="${1:-}"
shift || true

case "$mode" in
  docker)
    use_https=false
    use_build=false
    for arg in "$@"; do
      case "$arg" in
        --https)
          if "$use_https"; then usage >&2; exit 2; fi
          use_https=true
          ;;
        --build)
          if "$use_build"; then usage >&2; exit 2; fi
          use_build=true
          ;;
        *)
          usage >&2; exit 2
          ;;
      esac
    done
    if [[ ! -f "$repo/.env" ]]; then
      cp "$repo/deploy/.env.self-hosted.example" "$repo/.env"
      chmod 600 "$repo/.env"
      pw="$(python3 -c 'import secrets; print(secrets.token_urlsafe(24))')"
      code="$(python3 -c 'import secrets; print(secrets.token_urlsafe(24))')"
      set_env_kv "$repo/.env" "POSTGRES_PASSWORD" "$pw"
      set_env_kv "$repo/.env" "YUE_BOOTSTRAP_CODE" "$code"
      echo "Generated $repo/.env with random PostgreSQL password and initial admin login code."
      echo "Initial admin login code: $code"
      echo "Review YUE_PUBLIC_URL / YUE_DOMAIN in .env before exposing externally."
    fi
    if [[ -d "$repo/dist" && -f "$repo/dist/SHA256SUMS.txt" ]]; then
      cur_vol="$(read_env_val "$repo/.env" "YUE_DOWNLOADS_VOLUME")"
      if [[ -z "$cur_vol" ]]; then
        set_env_kv "$repo/.env" "YUE_DOWNLOADS_VOLUME" "./dist"
      fi
    fi
    compose_files=()
    up_args=(-d)
    if "$use_build"; then
      compose_files=(-f docker-compose.yml -f docker-compose.build.yml)
      up_args=(-d --build)
    fi
    if "$use_https"; then
      set_env_kv "$repo/.env" "YUE_BIND_HOST" "127.0.0.1"
      set_env_kv "$repo/.env" "YUE_TRUST_PROXY" "true"
      domain="$(read_env_val "$repo/.env" "YUE_DOMAIN")"
      if [[ -z "$domain" || "$domain" == "ai.your-company.com" || "$domain" == "ai.example.com" ]]; then
        echo "Warning: YUE_DOMAIN in .env is still a placeholder ($domain). Set a real DNS domain before using --https." >&2
      else
        cur_pub="$(read_env_val "$repo/.env" "YUE_PUBLIC_URL")"
        if [[ -z "$cur_pub" || "$cur_pub" == http://127.0.0.1* || "$cur_pub" == http://localhost* ]]; then
          set_env_kv "$repo/.env" "YUE_PUBLIC_URL" "https://$domain"
          set_env_kv "$repo/.env" "YUE_GATEWAY_URL" "https://$domain"
          echo "Updated YUE_PUBLIC_URL and YUE_GATEWAY_URL in .env to https://$domain"
        fi
      fi
      YUE_BIND_HOST=127.0.0.1 docker compose ${compose_files[@]+"${compose_files[@]}"} --profile https up "${up_args[@]}"
    else
      docker compose ${compose_files[@]+"${compose_files[@]}"} up "${up_args[@]}"
    fi
    echo "Service started. Follow logs with: docker compose logs -f yue-server"
    ;;
  native)
    port="${1:-8780}"
    edition="${YUE_EDITION:-community}"
    data_dir="${YUE_DATA_DIR:-$repo/.yue-selfhosted}"
    public_url="${YUE_PUBLIC_URL:-http://127.0.0.1:$port}"
    listen_addr="${YUE_LISTEN:-127.0.0.1:$port}"
    stamp="$repo/dist/.yue-server.edition"
    if [[ ! -x "$repo/dist/yue-server" || ! -f "$stamp" || "$(<"$stamp")" != "$edition" ]]; then
      echo "Building dist/yue-server ($edition)..."
      mkdir -p "$repo/dist"
      build_tags=()
      if [[ "$edition" == "enterprise" ]]; then
        build_tags=(-tags enterprise)
      fi
      go build -trimpath -buildvcs=false "${build_tags[@]}" -o "$repo/dist/yue-server" ./cmd/yue-server
      printf '%s\n' "$edition" > "$stamp"
    fi
    exec "$repo/dist/yue-server" \
      -edition "$edition" \
      -auto-init \
      -listen "$listen_addr" \
      -public-url "$public_url" \
      -data-dir "$data_dir" \
      -downloads "$repo/dist"
    ;;
  bundle)
    portal_url="${1:?Please provide portal URL, e.g. https://ai.example.com}"
    tenant_name="${2:-YUE AI Workbench}"
    out_dir="${3:-$repo/dist/bundles}"
    trust_root="${YUE_TRUST_ROOT:-}"
    allow_http="${YUE_ALLOW_LAN_HTTP:-false}"
    mkdir -p "$out_dir"
    python3 "$repo/packaging/make-bundle.py" \
      --dist "$repo/dist" \
      --out "$out_dir" \
      --portal "$portal_url" \
      --tenant "$tenant_name" \
      ${trust_root:+--trust-root "$trust_root"} \
      $([[ "$allow_http" == "true" ]] && echo "--allow-http")
    ;;
  *)
    usage
    exit 2
    ;;
esac
