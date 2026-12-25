# YUE AI 工作台 — 自部署与分发指南（v1.0.0）

本文说明如何以**开源社区版（`community`）**或**企业版（`enterprise`）**将 YUE 自部署在自有服务器（Docker 或单机二进制），自由接入任意大模型（OpenAI、Anthropic Claude、DeepSeek、通义千问百炼、Gemini、本地 Ollama / vLLM / SGLang、New API / LiteLLM / Sub2API），以及如何通过**网页端个人 API Key (`yue_sk_...`) 六端一键配置**或**统一通用安装包 + 一键分发包**让 Windows、macOS、Linux 成员 30 秒接入。

---

## 一、快速自部署（3 种方式）

### 方式 1：Docker Compose 一键部署（推荐生产环境）

```bash
# 1. 可选：构建全平台通用安装包供网页端下载分发包（不构建也可直接启动网关与六端配置）
./packaging/build.sh

# 2. 一键初始化 .env 并启动（自动生成强随机数据库密码与初始管理员登录码）
./deploy/self-host.sh docker

# 如需自动 HTTPS（通过 Caddy 自动签发 TLS 证书，先在 .env 配置真实 YUE_DOMAIN，脚本会自动开启 YUE_TRUST_PROXY=true）
./deploy/self-host.sh docker --https
```

首次启动会自动初始化工作区与管理员账号。部署脚本生成的登录码保存在 `.env` 的 `YUE_BOOTSTRAP_CODE` 中。若该值留空，请在首次启动日志中查看自动生成的登录码。

```bash
docker compose logs yue-server
```

### 方式 2：单容器 SQLite 极速启动（零外部依赖）

```bash
docker build --build-arg EDITION=community -t yue-workbench:community .
docker run -d --name yue -p 127.0.0.1:8780:8780 --stop-timeout 35 -v yue_data:/data \
  yue-workbench:community
```

### 方式 3：单机原生二进制（零 Docker，SQLite 单文件）

```bash
./deploy/self-host.sh native 8780
```

或手动执行（支持完整双版本与自定义参数）：

```bash
./dist/yue-server \
  -edition community \
  -billing-mode metering_only \
  -brand-name "YUE AI Workbench" \
  -currency CNY \
  -seed-skills en \
  -channels-file ./channels.yaml \
  -auto-init \
  -listen 127.0.0.1:8780 \
  -public-url http://127.0.0.1:8780 \
  -data-dir ./.yue-selfhosted \
  -downloads ./dist
```

兼容旧参数 `-self-hosted`（等价于 `-edition community`）。

---

### 服务配置与运维

Compose 默认只在宿主机发布 `127.0.0.1:8780`。直接运行 `docker compose up -d --build` 时，若未设置 `POSTGRES_PASSWORD`，首次启动会生成随机密码，保存在 `yue_db_auth` 卷中。请连同数据库卷一起保留。之后若改用部署脚本且还没有 `.env`，先将 `deploy/.env.self-hosted.example` 复制为 `.env`，密码留空即可沿用原凭据。

启用 HTTPS 时让域名解析到宿主机，保留 `YUE_BIND_HOST=127.0.0.1`，由 Caddy 通过容器网络访问后端，对外只开放 80 和 443 端口。

显式指定的命令行参数优先于对应的环境变量。

| 环境变量 | 用途 |
| --- | --- |
| `YUE_LISTEN` | 服务监听地址。二进制默认使用 `127.0.0.1:8780`，容器内默认使用 `0.0.0.0:8780`。 |
| `YUE_PUBLIC_URL`、`YUE_GATEWAY_URL` | 工作台地址默认是 `http://127.0.0.1:8780`，网关地址留空时沿用工作台地址。两者均不带路径。 |
| `YUE_DATA_DIR` | 数据目录。二进制默认用 `.yue-data`，原生部署脚本用 `.yue-selfhosted`，容器用 `/data`。 |
| `YUE_DB_DRIVER`、`YUE_DATABASE_URL`、`YUE_DSN` | 指定 `sqlite` 时强制使用本地数据库。指定 `postgres` 或 `postgresql` 时必须提供连接串，优先使用 `YUE_DATABASE_URL`。驱动留空时，设置了数据库 URL 或 DSN 以 `postgres://`、`postgresql://` 开头就使用 PostgreSQL，否则用 SQLite。Compose 已配置 PostgreSQL。 |
| `YUE_EDITION`、`YUE_SEED_SKILLS` | 版本可选 `community`、`enterprise`。初始技能可选 `none`、`en`、`zh`、`bilingual`。 |
| `YUE_SHUTDOWN_TIMEOUT` | 收到 SIGTERM 或 Ctrl+C 后等待请求结束的时间，默认 `30s`，可填正整数秒数或 `1m` 等正时长。容器停止宽限期应更长，Compose 默认设为 35 秒。 |
| `YUE_TRUST_PROXY`、`YUE_TRUSTED_PROXIES` | 仅在可信 HTTPS 代理后开启。用英文逗号分隔代理 IP 或 CIDR。列表留空时信任回环、私网和链路本地单播地址。 |
| `YUE_ALLOW_LAN_HTTP` | 仅限隔离内网自部署。首次启动前设置为 `true`，同时设置 `YUE_BIND_HOST=0.0.0.0`，将工作台和网关地址都改为内网地址，例如 `http://192.168.1.50:8780`。已建立签名信任的实例请使用 HTTPS 对外提供服务。 |
| `YUE_METRICS_TOKEN`、`YUE_LOG_RETENTION_DAYS` | Prometheus 采集令牌和日志保留天数。默认保留 180 天，设为 `0` 可关闭按天清理日志。 |
| `YUE_CHANNEL_SECRET_KEY` | 将 32 字节密钥用 Base64 编码后配置，用于加密渠道凭据。多节点共享同一密钥，单节点可保留自动生成的密钥文件。 |

**健康检查与监控**

- `GET /healthz` 检查进程存活，始终返回 200。
- `GET /readyz` 检查数据库连接池，可用时返回 200，不可用时返回 503。
- Prometheus 采集 `GET /metrics` 时携带 `Authorization: Bearer $YUE_METRICS_TOKEN`。运维或管理员也可通过登录会话查看本企业指标。

**Nginx 流式转发**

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

## 二、自由接入任意大模型（BYOK / 声明式导入 / 自部署推理服务）

### 方式 A：网页端动态配置

登录工作台后，进入 **「管理后台 → 模型渠道」** 点击 **「新增模型渠道」** 或 **「批量发现上游模型」**：

* **OpenAI / 兼容聚合网关**：Base URL 填 `https://api.openai.com/v1`，协议可选 `both`、`responses` 或 `chat_completions`。
* **Anthropic Claude**：Base URL 填 `https://api.anthropic.com/v1`，协议选 `anthropic`。
* **DeepSeek**：Base URL 填 `https://api.deepseek.com/v1`，模型如 `deepseek-chat` / `deepseek-reasoner`。
* **阿里百炼 / 通义千问**：Base URL 填 `https://dashscope.aliyuncs.com/compatible-mode/v1`，模型如 `qwen-plus` / `qwen-max` / `qwen3-coder-plus`。
* **本地 Ollama / vLLM / SGLang**：Base URL 填 `http://127.0.0.1:11434/v1`（Docker 内填 `http://host.docker.internal:11434/v1`），API Key 可留空，单价填 `0.00`（仅统计用量不扣费）。
* **New API / OneAPI / LiteLLM / Sub2API**：支持自动拉取 `/v1/models` 批量接入与同名多线路主备容灾。

点击 **「测连通」** 验证延迟和模型回显，保存后立即生效（无需重启服务），API Key 使用 AES-256-GCM 加密存储。

### 方式 B：声明式配置文件（`-channels-file` / `YUE_CHANNELS_FILE`）

可在启动前准备 JSON 或 YAML 文件，服务启动时自动幂等导入（已存在的相同模型与上游线路会自动跳过）：

```yaml
channels:
  - public_name: demo-work
    display_name: Team Default Model
    provider_type: openai
    protocol: both
    base_url: https://api.openai.com/v1
    model: gpt-4.1
    api_key_env: OPENAI_API_KEY
    input_price: "14.50"
    output_price: "58.00"
```

同时可在 **「管理后台 → 技能与 MCP → MCP 连接器」** 托管团队级 MCP 服务（支持 `streamable_http`、`sse`、`stdio`），按部门控制可见范围。

---

## 三、客户端分发包架构（统一安装包 + `yue-onboard.json`）

针对 Windows、macOS 与 Linux 的分发，YUE 采用 **「统一不可变安装包 + 外置接入配置 (`yue-onboard.json`)」** 方案，不改写原始 `.exe` / `.app` 二进制字节：

1. **完整保留系统数字签名**：通用安装包与 `yue-onboard.json` 并排打包进分发 ZIP，**签名 100% 不受影响**。
2. **不含永久凭证，转发不泄密**：`yue-onboard.json` 和接入码（`yue1:...`）只包含工作台地址、名称与信任根公钥；成员安装后仍需本人登录才签发个人密钥并存入系统钥匙串。

### 离线命令行批量生成分发包

```bash
./deploy/self-host.sh bundle https://ai.example.com "Acme Corp" ./dist/bundles
```

---

## 四、30 秒零摩擦接入六大 AI 客户端

成员登录网页工作台（支持**短账号/工号如 `alice` 或邮箱**双登录）即可签发个人访问密钥（`yue_sk_...`），并在网页端或本地图形助手中一键配置：

* **Claude Code**：原生兼容 Anthropic Messages（`ANTHROPIC_BASE_URL=<工作台地址>/gateway`、`ANTHROPIC_AUTH_TOKEN=yue_sk_...`）与 `~/.claude/settings.json`
* **Codex**：一键生成 `~/.codex/config.toml`（含 `[model_providers.yue]` 与托管 MCP `[mcp_servers.*]`）
* **Qwen Code / OpenCode**：一键生成环境变量、`~/.qwen/settings.json` 与 `opencode.json`
* **Cursor / Cherry Studio**：分步网关配置指引 + 标准 `mcpServers` JSON 一键导入

管理员可在「用量与告警」查看按部门/成员/模型/渠道的 Token 与成本归因，并配置 **Generic / 钉钉 / 企业微信 / 飞书 Webhook** 实现额度预警与渠道容灾通知（Webhook 出站强制拦截云元数据与重定向以防 SSRF）。
