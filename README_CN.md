# YUE AI Workbench

**开源企业 AI 底座与中台：统一多协议模型网关、全员 AI 客户端接入与团队技能中心**

[![License Apache-2.0](https://img.shields.io/badge/License-Apache--2.0-176B63)](LICENSE)
![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-007D9C)
![Deploy Single Binary / Docker](https://img.shields.io/badge/Deploy-Single%20Binary%20%2F%20Docker-334155)
![Release v1.3.0](https://img.shields.io/badge/Release-v1.3.0-176B63)

[English](README.md) | [简体中文](README_CN.md)

**自部署 YUE v1.3.0，六款客户端共用模型、预算与团队技能。** 成员用个人密钥接入 Claude Code、Codex、Cursor、Qwen Code、OpenCode 或 Cherry Studio，上游凭据留在服务端。

- **自带密钥（BYOK）** 接入 DeepSeek、OpenAI、Anthropic、Qwen/Bailian（通义千问与百炼）、Gemini、OpenRouter，也可连接 Ollama、vLLM/SGLang、NewAPI、LiteLLM 和 Sub2API。
- **从工作台直接安装。** Docker 镜像在 `/opt/yue/cli-release` 内置 Windows x64、macOS 双架构、Linux x64 和 arm64 版 `yue`，通过 `/cli-install.md` 提供指南，通过 `/downloads/cli/*` 分发文件。

![YUE AI Workbench 实机演示](docs/assets/yue-workbench-demo.gif)

> 1440×900 高清完整演示（[`yue-workbench-demo-hd.mp4`](https://github.com/17-log/yue-workbench/releases/tag/v1.0.6)）与 Linux / macOS / Windows 预构建安装包：[GitHub Releases](https://github.com/17-log/yue-workbench/releases/latest)。

## 架构

```mermaid
flowchart LR
    A["Codex / Claude Code / Cursor / Cherry Studio / Qwen Code / OpenCode"] <--> B["yue CLI & Desktop Helper"]
    B <--> C["YUE Gateway & Skill Hub"]
    C <--> D["DeepSeek / OpenAI / Anthropic / Ollama / Shared MCP"]
```

## 五分钟快速开始

### 1. 用 Docker Compose 启动社区版（零编译直拉 GHCR 预构建镜像）

默认直接拉取多架构预构建镜像 `ghcr.io/17-log/yue-workbench:latest`（支持 `linux/amd64` 与 `linux/arm64`）并联动 PostgreSQL 16，无需本机安装 Go 或等待源码编译：

```bash
git clone https://github.com/17-log/yue-workbench.git
cd yue-workbench
docker compose up -d
```

- **改为本地源码构建：** `docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build`
- **免 Docker 预构建单二进制：** 前往 [GitHub Releases](https://github.com/17-log/yue-workbench/releases/latest) 下载 `yue-server` / `yue-server-linux-arm64` / macOS / Windows 制品及 `SHA256SUMS.txt` 校验运行。

### 2. 登录并接入模型

```bash
docker compose logs yue-server
```

用首次启动日志中的管理员登录码打开[工作台](http://127.0.0.1:8780)。若已设置 `YUE_BOOTSTRAP_CODE`，请用该值登录。在「管理后台 → 模型渠道」添加供应商并测试连接，也可按下文挂载 `channels.yaml`。

### 3. 将一条提示词粘贴到 Codex 或 Claude Code

从工作台的「智能体安装」（Agent Install）卡片复制提示词，粘贴到助手中。提示词指向本机的[安装指南](http://127.0.0.1:8780/cli-install.md)。检查拟写入的内容，再亲自在浏览器中核对设备码并授权。

### 4. 开始首个任务

试着让助手「查找团队的会议纪要技能，概括操作步骤」。通过 `/gateway/mcp/{slug}` 接入共享 MCP 工具，使用按预算计量的模型。运行 `yue budget --compact` 查看剩余额度，用 `yue usage --days 7` 核对近期用量。

### 其他部署方式

#### 单容器 SQLite

```bash
docker run -d --name yue \
  -p 127.0.0.1:8780:8780 --stop-timeout 35 \
  -v yue_data:/data \
  ghcr.io/17-log/yue-workbench:latest

# 查看首次启动自动生成的初始管理员登录码
docker logs yue
```

如需本地源码构建单容器镜像，可执行 `docker build --build-arg EDITION=community -t yue-workbench:community .` 后替换为 `yue-workbench:community`。

#### 部署脚本与可选的 Caddy HTTPS

首次部署时，脚本会显示初始登录码并保存到 `.env`。若已直接启动 Compose 且没有 `.env`，请先将 `deploy/.env.self-hosted.example` 复制为 `.env`，保留空的 `POSTGRES_PASSWORD` 以沿用原密码。

```bash
# 自动生成强随机 POSTGRES_PASSWORD 与 YUE_BOOTSTRAP_CODE 并写入 .env（默认直拉 GHCR 镜像）
./deploy/self-host.sh docker

# 启用 Caddy 自动 HTTPS（先在 .env 中设置真实 YUE_DOMAIN，脚本会自动开启 YUE_TRUST_PROXY=true）
./deploy/self-host.sh docker --https

# 可选：改为结合 docker-compose.build.yml 从本地源码构建
./deploy/self-host.sh docker --build
```

#### 单个原生二进制与 SQLite

```bash
./deploy/self-host.sh native 8780
```

#### 声明式渠道配置

原生服务启动时传入 `-channels-file channels.yaml`，即可幂等导入 JSON 或 YAML。使用 Compose 时，把下面的配置保存为 `channels.yaml`，在终端环境中设置 `DEEPSEEK_API_KEY`。

```yaml
channels:
  - public_name: deepseek-chat
    display_name: DeepSeek V3
    provider_type: deepseek
    protocol: chat_completions
    base_url: https://api.deepseek.com/v1
    model: deepseek-chat
    api_key_env: DEEPSEEK_API_KEY
  - public_name: local-qwen
    display_name: 本地 Ollama Qwen3 32B
    provider_type: ollama
    protocol: chat_completions
    base_url: http://127.0.0.1:11434/v1
    model: qwen3:32b
```

将以下内容加入 `docker-compose.override.yml`，再次运行 `docker compose up -d`。

```yaml
services:
  yue-server:
    volumes:
      - ./channels.yaml:/data/channels.yaml:ro
    environment:
      YUE_CHANNELS_FILE: /data/channels.yaml
      DEEPSEEK_API_KEY: "${DEEPSEEK_API_KEY:?Set DEEPSEEK_API_KEY}"
```

## 开箱即用：5 套中文高频业务技能模板（3 分钟上手）

Docker Compose 首次启动默认内置 5 套中文企业高频技能（`YUE_SEED_SKILLS=zh`），部署完成即可运行 `yue skills list --compact` 与 `yue skills install <slug>` 立即体验。完整目录与使用说明见 [`examples/starter-skills/README.md`](examples/starter-skills/README.md)。

| 技能名称 | 标识与模板目录 | 典型场景 | 可直接复制的首条提示词 |
| --- | --- | --- | --- |
| **会议纪要助手** | [`meeting-notes`](examples/starter-skills/meeting-notes/) | 将原始会议记录/逐字稿整理为结论、决策、负责人与截止时间行动项表及待跟进事项 | `用会议纪要助手把这段会议记录整理成结论、决策、负责人/截止时间行动项表和待跟进风险。` |
| **周报汇总助手** | [`weekly-report`](examples/starter-skills/weekly-report/) | 汇总本周笔记、Git 日志或已授权办公文档，按向上汇报版/团队同步版输出核心产出、数据、下周计划与协同风险 | `用周报汇总助手根据本周笔记和 git 提交生成向上汇报版周报（核心产出、关键数据、下周计划、需协同事项）。` |
| **合同风险初审** | [`contract-review`](examples/starter-skills/contract-review/) | 围绕付款开票、交付验收与 SLA、知识产权、违约责任与自动续约做结构化初筛（仅作 AI 辅助初审，不构成正式法律意见） | `用合同风险初审审查这份合同，按高风险红线、建议修订条款和缺失条款输出初审清单。` |
| **表格对账分析** | [`sheet-reconcile`](examples/starter-skills/sheet-reconcile/) | 交叉核对多张 CSV/Excel/Markdown 表的缺失项、重复项、金额/数量差异与异常值，生成可审计差异表且绝不编造数字 | `用表格对账分析核对这两张表的订单号与金额差异，输出缺失项、重复项、差额明细和复核清单。` |
| **客户晨会** | [`ke-hu-chen-hui`](examples/starter-skills/customer-morning-brief/) | 读取本地跟进表或已授权飞书（`lark-cli`）/钉钉（`dws`）表格与消息，梳理当日跟进优先级与风险，外发前严格人工确认 | `用客户晨会整理今天重点跟进客户、逾期风险与待确认事项，先输出草稿给我确认再执行外部发送。` |

## 产品预览

| 暖纸白 + 深青色工作台 · 1 条提示词接入 Agent 与首个任务引导 | 官方 Codex CLI 终端 · 自主安装 `yue` 并调用团队技能 |
| --- | --- |
| ![暖纸白与深青色工作台：1 条提示词安装与首个任务引导](docs/assets/01-portal-agent-install.png) | ![官方 Codex CLI 终端自主安装 yue 并调用团队技能](docs/assets/02-codex-real-tui-demo.png) |
| **曜石黑运维遥测 · Sub2API 四联图表分析** | **团队技能中心 · Gitleaks / Ed25519 安全防护与 FinOps ROI** |
| ![曜石黑运维遥测与 Sub2API 四联图表分析](docs/assets/03-ops-telemetry-dark.png) | ![团队技能中心、Gitleaks 与 Ed25519 安全防护及 FinOps ROI](docs/assets/04-skill-center-admin.png) |

## 面向智能体的命令行

用 `--json` 获取结构化输出，用 `--compact` 获取简短结果。权限、重试和退出码见[命令行指南](docs/cli-guide.md)。

### 先试一个任务

从工作台的 `/cli-install.md` 选择系统，校验 SHA-256 并安装。Windows 和 WSL 分别安装。先试本地任务，无需登录或提供模型密钥。用 UTF-8 保存下面两行为 `followups.csv`。

```csv
客户,跟进日期,下一步
示例客户,2026-10-21,确认时间
```

```sh
yue find "客户晨会" --local
yue run ke-hu-chen-hui --input followups.csv --dry-run
yue run ke-hu-chen-hui --input followups.csv --date 2026-10-21 --draft
yue result --json
```

草稿附来源行号，不会自动外发。接入团队时，把示例网址换成自己的工作台。

```sh
yue setup --portal https://work.example.com --target cursor
yue setup --portal https://work.example.com --target cursor --apply --json
```

如需登录，请本人完成浏览器授权，再执行返回的 `next_command`。接入后用 `yue find` 同时搜索内置工具和团队技能。需要限权时可以先按下节授权。

- [本地任务、钉钉表格和恢复](docs/cli-tasks.md)涵盖晨会、周报和对账。
- [办公连接器](docs/cli-office.md)说明如何用 `yue verify-connectors` 分别检查钉钉、飞书和企微个人授权。
- [升级与回退](docs/cli-updates.md)介绍分批发布和暂停。管理员先升级服务端。旧版独立 CLI 登录后先运行 `yue update --check` 和 `yue update --yes`。1.3 起可自行选择 `yue update --auto on`，默认关闭。

### 设备授权

直接运行 `yue auth login`，也可分两步登录。打开返回的 `verification_url`，核对 `user_code` 后授权。将第二条命令的 `FLOW_ID` 换成返回的 `flow_id`。密钥存入系统钥匙串，Linux 可回退到权限为 `0600` 的文件。

```bash
yue auth login --start --no-browser --portal http://127.0.0.1:8780 --scopes skills:read,budget:read --json
yue auth login --resume FLOW_ID --json
yue whoami --compact
```

示例仅允许读取个人资料、技能和预算。发布技能需申请 `skills:write`，查询用量需 `usage:read`，调用模型和 MCP 需 `gateway:invoke`。省略 `--scopes` 时申请角色允许的全部权限。

### 配置助手与发现能力

默认先预览，加 `--apply` 安装工作台元技能。`codex` 和 `claude_code` 还会添加只读命令白名单规则，`cursor` 仅安装技能。原有模型和 MCP 配置保持不变。

```bash
yue agent setup --target codex --json
yue agent setup --target codex --apply --json
yue discover --json
yue discover --local --json
yue schema skills search --json
yue skills search "SOP" --compact
```

`yue discover` 列出本机命令和服务端能力。离线时加 `--local`，用 `yue schema <cmd>` 查看指定命令的参数与输出字段。

| 操作 | 命令 | 说明 |
| --- | --- | --- |
| 阅读 | `yue skills show <slug> --raw` | 执行脚本前先查看技能原文。 |
| 安装 | `yue skills install <slug>` | 将选中的团队技能安装到本机。 |
| 发布 | `yue skills push <目录>` | 上传时由 Gitleaks 扫描敏感凭据。 |
| 更新 | 先执行 `yue update --check`，再执行 `yue update --yes` | 校验大小和 SHA-256，已固定信任根时强制验证 Ed25519 签名，自检通过后替换。 |

## 核心特性

- **多协议 AI 网关**：原生支持 `/gateway/v1/responses`、`/gateway/v1/chat/completions` 与 `/gateway/v1/messages`（Anthropic），支持主备优先级/权重容灾、上游 `/models` 批量发现与个人 API Key（`yue_sk_...`）。
- **开源自由配置模型源（BYOK）**：支持在网页端自由新增与测速上游模型，也支持通过 `-channels-file channels.yaml` 声明式幂等导入；上游 API Key 使用 AES-256-GCM 加密落库。
- **六大客户端一键配置**：一键生成个人密钥并同步或复制 **Claude Code、Codex、Cursor、Qwen Code、OpenCode、Cherry Studio** 配置，原配置文件自动备份为 `.yue.bak` 可随时回滚。
- **团队技能与 MCP 托管**：支持多文件技能（含脚本与 Codex `agents/openai.yaml`）、内置 Gitleaks 密钥扫描防泄漏，以及企业/团队 MCP 连接器集中分发。
- **用量看板与运维监控**：透明统计请求数、输入/输出/缓存 Token、延迟、渠道健康状态、容灾切换与成员消费。
- **默认安全加固**：Argon2id 密码哈希（兼容旧版哈希登录自动无感升级）、出站 SSRF 云元数据与重定向拦截、默认关闭 `-trust-proxy` 防伪造限流绕过、严格 CSP 零外链 CDN、客户端凭据存入系统钥匙串。

## 服务配置与运维

Compose 默认只在宿主机发布 `127.0.0.1:8780`，直接拉取预构建镜像 `ghcr.io/17-log/yue-workbench:latest`，无需本地编译。直接运行 `docker compose up -d` 时，若未设置 `POSTGRES_PASSWORD`，首次启动会生成随机密码，保存在 `yue_db_auth` 卷中。请连同数据库卷一起保留。

启用 HTTPS 时让域名解析到宿主机，保留 `YUE_BIND_HOST=127.0.0.1`，由 Caddy 通过容器网络访问后端，对外只开放 80 和 443 端口。

显式指定的命令行参数优先于对应的环境变量。

| 环境变量 | 用途 |
| --- | --- |
| `YUE_IMAGE` | Docker Compose 使用的服务端镜像，默认 `ghcr.io/17-log/yue-workbench:latest`（可固定为 `ghcr.io/17-log/yue-workbench:v1.3.0` 等版本标签）。 |
| `YUE_LISTEN` | 服务监听地址。二进制默认使用 `127.0.0.1:8780`，容器内默认使用 `0.0.0.0:8780`。 |
| `YUE_PUBLIC_URL`、`YUE_GATEWAY_URL` | 工作台地址默认是 `http://127.0.0.1:8780`，网关地址留空时沿用工作台地址。两者均不带路径。 |
| `YUE_DATA_DIR` | 数据目录。二进制默认用 `.yue-data`，原生部署脚本用 `.yue-selfhosted`，容器用 `/data`。 |
| `YUE_DB_DRIVER`、`YUE_DATABASE_URL`、`YUE_DSN` | 指定 `sqlite` 时强制使用本地数据库。指定 `postgres` 或 `postgresql` 时必须提供连接串，优先使用 `YUE_DATABASE_URL`。驱动留空时，设置了数据库 URL 或 DSN 以 `postgres://`、`postgresql://` 开头就使用 PostgreSQL，否则用 SQLite。Compose 已配置 PostgreSQL。 |
| `YUE_BOOTSTRAP_CODE` | 自动初始化时使用的管理员登录码。请限制首次启动日志的访问权限。 |
| `YUE_CHANNELS_FILE` | 服务进程可读取的 JSON 或 YAML 渠道文件路径。 |
| `YUE_BILLING_MODE` | Compose 默认使用 `metering_only` 记录用量与费用。预付余额与复式记账使用 `prepaid_ledger`。 |
| `YUE_EDITION` | 选择 `community` 或 `enterprise`。 |
| `YUE_SEED_SKILLS` | 初始技能可选 `none`、`en`、`zh`、`bilingual`。Compose 默认 `zh`。 |
| `YUE_FX_CNY_PER_USD` | 每美元折合人民币金额，Compose 默认 `7.25`。 |
| `YUE_HIDE_WHOLESALE_COST` | 设为 `true` 时在 API、网页报表与 CSV 导出中对租户管理员/财务隐藏上游成本与毛利（社区版 Compose 默认 `false`，企业版默认对租户侧隐藏）。 |
| `YUE_CLI_RELEASE_DIR` | CLI 清单和二进制目录，Docker 默认 `/opt/yue/cli-release`。 |
| `YUE_SHUTDOWN_TIMEOUT` | 收到 SIGTERM 或 Ctrl+C 后等待请求结束的时间，默认 `30s`，可填正整数秒数或 `1m` 等正时长。容器停止宽限期应更长，Compose 默认设为 35 秒。 |
| `YUE_TRUST_PROXY`、`YUE_TRUSTED_PROXIES` | 仅在可信 HTTPS 代理后开启。用英文逗号分隔代理 IP 或 CIDR。列表留空时信任回环、私网和链路本地单播地址。 |
| `YUE_ALLOW_LAN_HTTP` | 仅限隔离内网自部署。首次启动前设置为 `true`，同时设置 `YUE_BIND_HOST=0.0.0.0`，将工作台和网关地址都改为内网地址，例如 `http://192.168.1.50:8780`。已建立签名信任的实例请使用 HTTPS 对外提供服务。 |
| `YUE_METRICS_TOKEN`、`YUE_LOG_RETENTION_DAYS` | Prometheus 采集令牌和日志保留天数。默认保留 180 天，设为 `0` 可关闭按天清理日志。 |
| `YUE_CHANNEL_SECRET_KEY` | 将 32 字节密钥用 Base64 编码后配置，用于加密渠道凭据。多节点共享同一密钥，单节点可保留自动生成的密钥文件。 |

### 健康检查与监控

- `GET /healthz` 检查进程存活，始终返回 200。
- `GET /readyz` 检查数据库连接池，可用时返回 200，不可用时返回 503。
- Prometheus 采集 `GET /metrics` 时携带 `Authorization: Bearer $YUE_METRICS_TOKEN`。运维或管理员也可通过登录会话查看本企业指标。

### Nginx 流式转发

若在宿主机使用 Nginx，请配置工作台的 HTTPS 地址，设置 `YUE_TRUST_PROXY=true`，将可信代理范围限制为后端实际看到的代理地址。在 TLS 站点的 `server` 中加入以下配置，让 SSE 消息及时抵达客户端。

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

### 备份与恢复

1. 暂停写入。SQLite 可用 `sqlite3 /data/workbench.db ".backup '/backup/workbench.db'"` 安全备份，也可停服后复制数据库及现存的 WAL 文件。PostgreSQL 在已配置连接凭据的环境执行 `pg_dump -Fc -f /backup/yue.dump "$YUE_DATABASE_URL"`。
2. 同步加密备份配置、制品及实际存在的密钥文件，包括 `/data/model-channels.key`（或原始 `YUE_CHANNEL_SECRET_KEY`）、`/data/selfhosted-*.ed25519`、`/data/selfhosted-trust-bundle.json`、`/data/invitation-delivery.key` 和 `/data/temporary-url.key`。原生部署将 `/data` 换成实际数据目录。
3. 恢复时先停止所有工作台和网关实例，恢复原配置、密钥及制品，核对属主与权限。接着把 SQLite 备份还原到没有旧数据库和 WAL 文件的数据目录，或对空的 PostgreSQL 数据库执行 `pg_restore --exit-on-error --no-owner -d "$YUE_DATABASE_URL" /backup/yue.dump`。
4. 先启动一个实例，确认 `/readyz` 返回 200，登录并测试模型渠道。验证成功后再启动其他实例并恢复流量。

---

## 双版本架构（开源社区版 vs 企业版）

单一代码库通过轻量能力配置（`internal/edition`）区分双版本，支持编译期 tag（`-tags enterprise`）与运行期参数（`-edition=community|enterprise` / `YUE_EDITION`，完全兼容旧参数 `-self-hosted`）：

| 维度 | 开源社区版（`community`，默认） | 企业版（`enterprise`，`-tags enterprise`） |
| --- | --- | --- |
| **适用场景** | 个人开发者、团队自建、中小企业自部署 | 多租户平台、集团 IT 强合规管控 |
| **模型来源** | 100% 用户自由配置（网页向导 + `-channels-file`） | 动态 BYOK 渠道 + 静态认证路由（`YUE_MODEL_ROUTES_FILE`）与数据去向公示 |
| **数据库** | 零配置 SQLite 或 PostgreSQL 16 | 强要求同步持久化 PostgreSQL 16 |
| **计费默认值** | `metering_only` | `prepaid_ledger`，Compose 部署需显式设置 `YUE_BILLING_MODE=prepaid_ledger` |
| **平台多租户接口** | 关闭 `/api/v1/platform/*`（返回 404） | 开放多租户开通、灰度发布、制品审批与签名交付 |
| **签名与信任根** | 自动生成本地 Ed25519 信任密钥 | 离线根公钥（`yue-trust`）+ OpenBao Transit KMS + Win/macOS 签名公证校验 |
| **角色** | `admin`、`dept_admin`、`ops`、`member` | 在租户角色基础上分设 `platform`、`finance`、`pricing`、`release`、`support`、`reviewer` |
| **办公 CLI 连接器** | `lark-cli`、`dws`、`wecom-cli` | 同社区版 |
| **成本可见性** | 社区版自部署管理员/财务默认可见；设 `YUE_HIDE_WHOLESALE_COST=true` 可同步隐藏 API/网页/CSV 上游成本与毛利 | 默认对所有租户角色隐藏上游成本与毛利，仅 `platform` 平台运营可见 |

构建企业版：

```bash
go build -tags enterprise -o dist/yue-server ./cmd/yue-server
# 或使用 Docker：
docker build --build-arg EDITION=enterprise -t yue-workbench:enterprise .
```

---

## 定制与二次开发

按[二次开发指南](docs/customization.md)用 `YUE_BRAND_NAME` 修改工作台名称，用 `YUE_HIDE_WHOLESALE_COST` 隐藏转售成本与毛利，用 `YUE_SEED_SKILLS` 选择初始技能。将行业流程写入 `SKILL.md` 并附上脚本与模板。企业 MCP 凭据由服务端管理，办公 CLI 连接器由成员在本机登录。

分发多平台签名 CLI 时，先组装同版本制品，离线签署清单，再重新生成校验值，将发布目录只读挂载到 `YUE_CLI_RELEASE_DIR` 指定的位置。

## 发布验证

[发布流水线](.github/workflows/release.yml)在 Windows x64、macOS Apple Silicon 与 Intel、Linux x64 上验证安装包或应用、图形界面、旧版升级、自动升级与回退。在 Docker 中实际下载五个平台的 CLI 对照清单。Linux arm64 提供交叉构建和摘要核对。详细结果见 [GitHub Actions](https://github.com/17-log/yue-workbench/actions/workflows/release.yml)。

公开社区构建未附 Windows Authenticode 或 Apple Developer ID 签名及公证。首次启动可能遇到系统拦截。请核实来源、校验清单并遵循设备管理策略。组织可用自己的证书、签名根及分发渠道构建发布。

## 本地构建与验证

依赖 Go 1.26.2+、Python 3.9+（构建 Windows 安装包可选 NSIS 3.x）：

```bash
gofmt -e -l .
go vet ./...
go test ./...
go test -tags enterprise ./internal/edition/...
./packaging/build.sh
(cd dist && sha256sum -c SHA256SUMS.txt)
```

---

## 更多文档

- [自部署与分发指南](docs/self-hosting.md)
- [二次开发与商业定制指南](docs/customization.md)
- [`yue` 命令行指南](docs/cli-guide.md)
- [企业版部署、签名与运维说明](docs/deployment.md)
- [开源复用组件与协议](docs/open-source.md)
- [贡献指南](CONTRIBUTING.md) · [安全策略](SECURITY.md)

## 许可证

[Apache-2.0 许可证](LICENSE)
