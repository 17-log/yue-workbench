# YUE AI Workbench

**Open-Source Enterprise AI Gateway, Multi-Client Provisioner & Team Skill Hub**

[![License Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-176B63)](LICENSE)
![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-007D9C)
![Deploy Single Binary / Docker](https://img.shields.io/badge/Deploy-Single%20Binary%20%2F%20Docker-334155)
![Release v1.3.0](https://img.shields.io/badge/Release-v1.3.0-176B63)

[English](README.md) | [简体中文](README_CN.md)

**Self-host YUE v1.3.0 once and share models, budgets and team skills across six clients.** Give each member a personal key for Claude Code, Codex, Cursor, Qwen Code, OpenCode or Cherry Studio. Provider credentials stay on the server.

- **Bring your own keys (BYOK)** for DeepSeek, OpenAI, Anthropic, Qwen/Bailian, Gemini and OpenRouter, or connect Ollama, vLLM/SGLang, NewAPI, LiteLLM and Sub2API.
- **Install from your own portal.** Docker bundles the `yue` CLI for Windows x64, both Mac architectures and Linux x64/arm64 in `/opt/yue/cli-release` and serves the guide at `/cli-install.md` and binaries at `/downloads/cli/*`.

![YUE AI Workbench live demo](docs/assets/yue-workbench-demo.gif)

> Full 1440×900 HD showcase ([`yue-workbench-demo-hd.mp4`](https://github.com/17-log/yue-workbench/releases/tag/v1.0.6)) & prebuilt Linux / macOS / Windows binaries on [GitHub Releases](https://github.com/17-log/yue-workbench/releases/latest).

## Architecture

```mermaid
flowchart LR
    A["Codex / Claude Code / Cursor / Cherry Studio / Qwen Code / OpenCode"] <--> B["yue CLI & Desktop Helper"]
    B <--> C["YUE Gateway & Skill Hub"]
    C <--> D["DeepSeek / OpenAI / Anthropic / Ollama / Shared MCP"]
```

## Five-minute quickstart

### 1. Start Community with Docker Compose (Zero-Build Prebuilt GHCR Image)

Pulls the prebuilt multi-arch (`linux/amd64` & `linux/arm64`) image `ghcr.io/17-log/yue-workbench:latest` alongside PostgreSQL 16 — no local Go toolchain or compile wait required:

```bash
git clone https://github.com/17-log/yue-workbench.git
cd yue-workbench
docker compose up -d
```

- **Build from source instead:** `docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build`
- **Prebuilt single binary (no Docker):** Download `yue-server` / `yue-server-linux-arm64` / macOS / Windows packages & `SHA256SUMS.txt` from [GitHub Releases](https://github.com/17-log/yue-workbench/releases/latest).

### 2. Sign in and connect a model

```bash
docker compose logs yue-server
```

Open the [portal](http://127.0.0.1:8780) using the initial admin code printed on first boot. If you supplied `YUE_BOOTSTRAP_CODE`, use that value. Under **Admin → Model Channels**, add a provider and test the connection, or mount `channels.yaml` as shown below.

### 3. Paste one prompt into Codex or Claude Code

Copy the prompt from the portal’s **Agent Install** card. It points to the [installation guide](http://127.0.0.1:8780/cli-install.md) on your server. Paste it into your agent, review the proposed changes and approve the device code yourself in the browser.

### 4. Run a first task

Ask the agent to “Find a team skill for meeting notes and summarize its instructions.” Connect a shared MCP tool at `/gateway/mcp/{slug}` and use a metered model. Check remaining budget with `yue budget --compact` and recent usage with `yue usage --days 7`.

### Other deployment options

#### Single container with SQLite

```bash
docker run -d --name yue \
  -p 127.0.0.1:8780:8780 --stop-timeout 35 \
  -v yue_data:/data \
  ghcr.io/17-log/yue-workbench:latest

# View the auto-generated initial admin login code
docker logs yue
```

To build the image locally instead, run `docker build --build-arg EDITION=community -t yue-workbench:community .` and swap in `yue-workbench:community`.

#### Compose helper and optional Caddy HTTPS

On a fresh host the helper prints the initial code and saves it in `.env`. If you already started Compose without `.env`, copy `deploy/.env.self-hosted.example` to `.env` first and leave `POSTGRES_PASSWORD` empty to reuse the stored password.

```bash
# Generates a secure .env with random POSTGRES_PASSWORD and YUE_BOOTSTRAP_CODE (pulls GHCR by default)
./deploy/self-host.sh docker

# Production HTTPS with Caddy (set YUE_DOMAIN in .env first; automatically enables YUE_TRUST_PROXY=true)
./deploy/self-host.sh docker --https

# Optional: compile locally from source via docker-compose.build.yml
./deploy/self-host.sh docker --build
```

#### Single native binary with SQLite

```bash
./deploy/self-host.sh native 8780
```

#### Declarative channels

Pass `-channels-file channels.yaml` to the native server for an idempotent JSON or YAML import at startup. For Compose, save this as `channels.yaml` and supply `OPENAI_API_KEY` in the shell environment.

```yaml
channels:
  - public_name: gpt-4.1
    display_name: OpenAI GPT-4.1
    provider_type: openai
    protocol: both
    base_url: https://api.openai.com/v1
    model: gpt-4.1
    api_key_env: OPENAI_API_KEY
  - public_name: local-qwen
    display_name: Local Ollama Qwen3 32B
    provider_type: ollama
    protocol: chat_completions
    base_url: http://127.0.0.1:11434/v1
    model: qwen3:32b
```

Add this to `docker-compose.override.yml`, then run `docker compose up -d` again.

```yaml
services:
  yue-server:
    volumes:
      - ./channels.yaml:/data/channels.yaml:ro
    environment:
      YUE_CHANNELS_FILE: /data/channels.yaml
      OPENAI_API_KEY: "${OPENAI_API_KEY:?Set OPENAI_API_KEY}"
```

## 3-Minute Out-of-the-Box Chinese Starter Skills

Compose seeds 5 practical Chinese enterprise skill templates on first boot (`YUE_SEED_SKILLS=zh` by default), so your team can run real workflows immediately via `yue skills list --compact` and `yue skills install <slug>`. Browse all templates and usage notes in [`examples/starter-skills/README.md`](examples/starter-skills/README.md).

| Skill | Slug & Template | Scenario | Copy-Paste Starter Prompt |
| --- | --- | --- | --- |
| **会议纪要助手** | [`meeting-notes`](examples/starter-skills/meeting-notes/) | Turn raw meeting notes or transcripts into conclusions, decisions, owner/deadline action items, and open follow-ups | `用会议纪要助手把这段会议记录整理成结论、决策、负责人/截止时间行动项表和待跟进风险。` |
| **周报汇总助手** | [`weekly-report`](examples/starter-skills/weekly-report/) | Aggregate local notes, git logs, or authorized office docs into core outputs, metrics, next-week plan, and blockers (executive vs. team view) | `用周报汇总助手根据本周笔记和 git 提交生成向上汇报版周报（核心产出、关键数据、下周计划、需协同事项）。` |
| **合同风险初审** | [`contract-review`](examples/starter-skills/contract-review/) | Screen commercial contracts for payment, SLA/acceptance, IP, liability caps, and auto-renewal risks (AI screening only, not legal advice) | `用合同风险初审审查这份合同，按高风险红线、建议修订条款和缺失条款输出初审清单。` |
| **表格对账分析** | [`sheet-reconcile`](examples/starter-skills/sheet-reconcile/) | Cross-check CSV/Excel/Markdown tables for missing keys, duplicates, amount/quantity variances, and outliers without fabricating figures | `用表格对账分析核对这两张表的订单号与金额差异，输出缺失项、重复项、差额明细和复核清单。` |
| **客户晨会** | [`ke-hu-chen-hui`](examples/starter-skills/customer-morning-brief/) | Summarize follow-up sheets or authorized Feishu (`lark-cli`) / DingTalk (`dws`) updates into today’s outreach & risk brief (human confirmation before sending) | `用客户晨会整理今天重点跟进客户、逾期风险与待确认事项，先输出草稿给我确认再执行外部发送。` |

## Visual showcase

| Warm Paper + Deep Teal Portal — 1-Prompt Agent Install & First-Task Guide | Official Codex CLI TUI — Autonomous `yue` Install & Team Skill Invocation |
| --- | --- |
| ![Warm Paper + Deep Teal Portal — 1-Prompt Agent Install and First-Task Guide](docs/assets/01-portal-agent-install.png) | ![Official Codex CLI TUI autonomously installing yue and calling team skills](docs/assets/02-codex-real-tui-demo.png) |
| **Dark Obsidian Ops Telemetry — Sub2API 4-Chart Analytics** | **Team Skill Center — Gitleaks / Ed25519 Security & FinOps ROI** |
| ![Dark Obsidian Ops Telemetry and Sub2API 4-Chart Analytics](docs/assets/03-ops-telemetry-dark.png) | ![Team Skill Center, Gitleaks and Ed25519 Security, and FinOps ROI](docs/assets/04-skill-center-admin.png) |

## Agent-first CLI

Use `--json` for structured output and `--compact` for short answers. The [CLI guide](docs/cli-guide.md) covers scopes, retries and exit codes.

### Try a task

Choose your system at the portal’s `/cli-install.md`, verify SHA-256 and install the CLI. Install separately in Windows and WSL. Save this UTF-8 sample as `followups.csv` to try a local draft without signing in.

```csv
customer,due_date,next_action
Example,2026-10-21,Confirm a time
```

```sh
yue find --local
yue run ke-hu-chen-hui --input followups.csv --dry-run
yue run ke-hu-chen-hui --input followups.csv --date 2026-10-21 --draft
yue result --json
```

Drafts include row references and stay local. To connect a team portal, substitute its address in both commands.

```sh
yue setup --portal https://work.example.com --target cursor
yue setup --portal https://work.example.com --target cursor --apply --json
```

Complete any browser authorization yourself and run the returned `next_command`. Use `yue find` to search local tools and team skills. For limited access, authorize with explicit scopes first.

- [Drafts and recovery](docs/cli-tasks.md) covers follow-ups, weekly reports, reconciliation and optional read-only DingTalk sheet input.
- [Office connectors](docs/cli-office.md) explains explicit personal sign-in checks with `yue verify-connectors`.
- [Updates and rollback](docs/cli-updates.md) covers staged rollout and pause. Upgrade the server first. Signed-in standalone clients can run `yue update --check` then `yue update --yes`. Automatic updates are opt-in starting in 1.3 with `yue update --auto on`.

### Authorize a device

Run `yue auth login` interactively or split the flow below. Open `verification_url`, check `user_code` and approve. Replace `FLOW_ID` with the returned `flow_id`. The CLI stores the key in the OS keyring, with a mode `0600` file fallback on Linux.

```bash
yue auth login --start --no-browser --portal http://127.0.0.1:8780 --scopes skills:read,budget:read --json
yue auth login --resume FLOW_ID --json
yue whoami --compact
```

This example limits access to profile, skills and budget reads. Request `skills:write` to publish, `usage:read` for usage or `gateway:invoke` for models and MCP. Omitting `--scopes` requests all permissions your role allows.

### Configure and explore

Preview first. Add `--apply` to install the workspace meta-skill. Targets `codex` and `claude_code` also receive read-only command allowlist rules. The `cursor` target receives only the skill. Existing model and MCP settings stay intact.

```bash
yue agent setup --target codex --json
yue agent setup --target codex --apply --json
yue discover --json
yue discover --local --json
yue schema skills search --json
yue skills search "SOP" --compact
```

`yue discover` reports CLI and server capabilities. Use `--local` offline or `yue schema <cmd>` to inspect a command’s flags and output fields.

| Task | Command | What to expect |
| --- | --- | --- |
| Inspect | `yue skills show <slug> --raw` | Read the original instructions before running scripts. |
| Install | `yue skills install <slug>` | Install the selected team skill locally. |
| Publish | `yue skills push <directory>` | Gitleaks scans the upload for secrets. |
| Update | `yue update --check` then `yue update --yes` | Verify size and SHA-256, require Ed25519 when a root is pinned, then self-test before replacement. |

## Key Capabilities

- **Multi-Protocol AI Gateway**: Native `/gateway/v1/responses`, `/gateway/v1/chat/completions`, and `/gateway/v1/messages` (Anthropic) with priority/weighted HA failover, upstream `/models` auto-discovery, and per-user API keys (`yue_sk_...`).
- **Bring Your Own Model Sources (BYOK)**: Configure providers via Web UI or declaratively via `-channels-file channels.yaml` with AES-256-GCM encrypted API keys at rest.
- **One-Click 6-Client Configuration**: Generate personal keys and copy or sync configs (with `.yue.bak` rollback) for **Claude Code, Codex, Cursor, Qwen Code, OpenCode, and Cherry Studio**.
- **Team Skills & MCP Connectors**: Publish multi-file Agent Skills (including scripts and Codex `agents/openai.yaml`), automatically scan for leaked secrets with embedded Gitleaks, and distribute enterprise MCP servers.
- **Usage Analytics & Ops Monitoring**: Track requests, input/output/cache tokens, latency, channel health, failover events, and team spend.
- **Hardened by Default**: Argon2id password hashing, SSRF cloud-metadata/redirect protection, strict CSP without external CDNs, and OS keyring storage in `yue-agent`.

## Running the server

Compose publishes `127.0.0.1:8780` by default and pulls `ghcr.io/17-log/yue-workbench:latest` without compiling locally. If you run `docker compose up -d` with an empty `POSTGRES_PASSWORD`, Compose generates a password on first boot. Keep the `yue_db_auth` volume with the database.

For HTTPS, point DNS at the host and let Caddy serve ports 80 and 443. Keep `YUE_BIND_HOST=127.0.0.1` so only Caddy accepts external traffic.

Explicit flags override their corresponding environment variables.

| Variable | Meaning |
| --- | --- |
| `YUE_IMAGE` | Docker Compose server image. Defaults to `ghcr.io/17-log/yue-workbench:latest` (pin e.g. `ghcr.io/17-log/yue-workbench:v1.3.0` for reproducible rollouts). |
| `YUE_LISTEN` | Server bind address. Defaults to `127.0.0.1:8780` natively and `0.0.0.0:8780` inside Docker. |
| `YUE_PUBLIC_URL`, `YUE_GATEWAY_URL` | Portal origin (default `http://127.0.0.1:8780`) and gateway origin (defaults to the portal). Use origins without paths. |
| `YUE_DATA_DIR` | State directory. Defaults to `.yue-data` for the binary, `.yue-selfhosted` for the native helper and `/data` in Docker. |
| `YUE_DB_DRIVER`, `YUE_DATABASE_URL`, `YUE_DSN` | `sqlite` forces local storage. `postgres` or `postgresql` requires a URL or DSN, with the URL taking precedence. Auto mode uses PostgreSQL for a database URL or a DSN starting with `postgres://` or `postgresql://`, otherwise SQLite. Compose supplies the PostgreSQL URL. |
| `YUE_BOOTSTRAP_CODE` | Initial admin code for automatic initialization. Keep first-boot logs private. |
| `YUE_CHANNELS_FILE` | Path to the JSON or YAML channel configuration inside the server environment. |
| `YUE_BILLING_MODE` | Compose defaults to `metering_only` for usage accounting. Set `prepaid_ledger` for prepaid balances and double-entry accounting. |
| `YUE_EDITION` | Select `community` or `enterprise`. |
| `YUE_SEED_SKILLS` | Starter skills (`none`, `en`, `zh`, `bilingual`). Compose defaults to `zh`. |
| `YUE_FX_CNY_PER_USD` | CNY per USD. Compose defaults to `7.25`. |
| `YUE_HIDE_WHOLESALE_COST` | Hide upstream wholesale cost and margin from tenant admin/finance across APIs, UI, and CSV (`false` by default in Community Compose; always hidden from tenant roles in Enterprise). |
| `YUE_CLI_RELEASE_DIR` | CLI manifest and binary directory. Docker defaults to `/opt/yue/cli-release`. |
| `YUE_SHUTDOWN_TIMEOUT` | Time to finish HTTP requests on SIGTERM or Ctrl+C. Defaults to `30s`. Accepts positive durations or integer seconds. Keep the container stop grace period longer (Compose uses 35s). |
| `YUE_TRUST_PROXY`, `YUE_TRUSTED_PROXIES` | Enable forwarded headers only behind a trusted HTTPS proxy. List proxy IPs or CIDRs separated by commas. An empty list trusts loopback, private and link-local unicast addresses. |
| `YUE_ALLOW_LAN_HTTP` | For a new installation on an isolated LAN, enable this setting and set `YUE_BIND_HOST=0.0.0.0` before first boot. Set both origins to the LAN URL, e.g. `http://192.168.1.50:8780`. Existing signed deployments require HTTPS for external access. |
| `YUE_METRICS_TOKEN`, `YUE_LOG_RETENTION_DAYS` | Prometheus bearer secret and log retention in days (default 180, 0 disables age-based log pruning). |
| `YUE_CHANNEL_SECRET_KEY` | Base64-encoded 32-byte key for channel secrets. Share it across nodes or preserve the generated key file on a single node. |

### Monitoring

`GET /healthz` always returns 200 for a live process. `GET /readyz` checks database pools and returns 200 or 503. Scrape `GET /metrics` with `Authorization: Bearer $YUE_METRICS_TOKEN` or an ops/admin session scoped to one tenant.

### Nginx and SSE

For Nginx on the host, set the public HTTPS origin and `YUE_TRUST_PROXY=true`, restrict trusted proxies to the actual peers and place this block inside the TLS server.

```nginx
location / {
    proxy_pass http://127.0.0.1:8780;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header Connection "";
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 300s;
}
```

### Backup and restore

1. Pause writes. For SQLite, run `sqlite3 /data/workbench.db ".backup '/backup/workbench.db'"` or stop the server before copying the database and any WAL files. For PostgreSQL, run `pg_dump -Fc -f /backup/yue.dump "$YUE_DATABASE_URL"` with database credentials available.
2. Encrypt and save the matching configuration, artifacts, `/data/model-channels.key` (or the exact `YUE_CHANNEL_SECRET_KEY`), `/data/selfhosted-*.ed25519`, `/data/selfhosted-trust-bundle.json`, `/data/invitation-delivery.key` and `/data/temporary-url.key` where present. Substitute the native state directory for `/data` as needed.
3. To restore, stop all YUE instances, restore configuration, keys and artifacts with their original ownership and permissions, then restore SQLite into a clean directory or run `pg_restore --exit-on-error --no-owner -d "$YUE_DATABASE_URL" /backup/yue.dump` against an empty database. Start one instance, check `/readyz`, sign in and test a channel before starting other instances and reopening traffic.

---

## Dual-Edition Architecture

YUE ships from a **single repository** with two clean capability profiles (`internal/edition`), selectable at build time (`-tags enterprise`) or runtime (`-edition=community|enterprise` / `YUE_EDITION`):

| Feature | Community Edition (`community`, default) | Enterprise Edition (`enterprise`, `-tags enterprise`) |
| --- | --- | --- |
| **Target** | Developers, startups, self-hosted teams | Multi-tenant & regulated enterprise IT |
| **Model Sources** | 100% user self-configured (UI wizard + `-channels-file`) | Dynamic BYOK channels + certified static routes (`YUE_MODEL_ROUTES_FILE`) & data-processing disclosures |
| **Database** | Zero-config SQLite or PostgreSQL 16 | Synchronous PostgreSQL 16 required |
| **Billing default** | `metering_only` | `prepaid_ledger`. Set `YUE_BILLING_MODE=prepaid_ledger` explicitly in Compose. |
| **Platform APIs** | `/api/v1/platform/*` disabled (404) | Multi-tenant provisioning, canary rollouts, artifact & release approval |
| **Signing & Trust** | Automatic local Ed25519 trust keys | Offline Ed25519 root (`yue-trust`) + OpenBao Transit KMS + signed Win/macOS evidence |
| **Roles** | `admin`, `dept_admin`, `ops`, `member` | Tenant roles plus separate `platform`, `finance`, `pricing`, `release`, `support`, `reviewer` roles |
| **Office CLI connectors** | `lark-cli`, `dws`, `wecom-cli` | Same as Community |
| **Wholesale cost** | Visible to self-hosted `admin`/`finance` by default; set `YUE_HIDE_WHOLESALE_COST=true` to hide across APIs, UI, and CSV | Hidden from all tenant roles by default; visible to `platform` operators only |

Build Enterprise Edition explicitly:

```bash
go build -tags enterprise -o dist/yue-server ./cmd/yue-server
# or via Docker:
docker build --build-arg EDITION=enterprise -t yue-workbench:enterprise .
```

---

## Customization and secondary development

Follow the [customization guide](docs/customization.md) to brand the portal with `YUE_BRAND_NAME`, hide resale margins with `YUE_HIDE_WHOLESALE_COST` and select starter skills with `YUE_SEED_SKILLS`. Package industry workflows as `SKILL.md` with scripts and templates. Configure enterprise MCP credentials centrally and let members sign in locally to office CLI connectors.

For signed multi-platform CLI releases, assemble matching builds, sign the manifest offline, regenerate checksums and mount the release directory read-only at `YUE_CLI_RELEASE_DIR`.

## Release verification

The [release workflow](.github/workflows/release.yml) checks installation, GUI startup, legacy upgrades, automatic upgrades and rollback on Windows x64, both Mac architectures and Linux x64. A live Docker portal serves all five CLI files for digest checks. The Linux arm64 CLI is cross-built and checksum verified. See [workflow results](https://github.com/17-log/yue-workbench/actions/workflows/release.yml).

Public community packages do not include Windows Authenticode or Apple Developer ID signatures or notarization. The OS may block the first launch. Verify provenance and checksums, and follow your device policy. Organizations can build with their own certificates, signing roots and distribution channels.

## Building & Testing

Requires Go 1.26.2+, Python 3.9+, and optionally NSIS 3.x for Windows installers.

```bash
gofmt -e -l .
go vet ./...
go test ./...
go test -tags enterprise ./internal/edition/...
./packaging/build.sh
(cd dist && sha256sum -c SHA256SUMS.txt)
```

---

## Documentation

- [中文说明 (README_CN.md)](README_CN.md)
- [Self-Hosting & Distribution Guide](docs/self-hosting.md)
- [Customization & Secondary Development Guide (ZH)](docs/customization.md)
- [`yue` CLI Guide](docs/cli-guide.md)
- [Enterprise Deployment & Operations](docs/deployment.md)
- [Open-Source Components & Licenses](docs/open-source.md)
- [Contributing](CONTRIBUTING.md) · [Security Policy](SECURITY.md)

## License

[Apache-2.0 License](LICENSE)
