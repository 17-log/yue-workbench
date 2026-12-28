# 开箱即用：5 套中文高频业务技能模板（3 分钟上手）

# Out-of-the-Box Chinese Starter Skills (3-Minute Quickstart)

这 5 套通用中文业务技能已内置在 **YUE AI Workbench** 的默认初始化种子（`YUE_SEED_SKILLS=zh`，即 `docker-compose.yml` 默认值）中。首次启动服务并连接客户端后，团队成员无需编写任何提示词工程，3 分钟内即可在 **Codex CLI**、**Claude Code**、**Cursor** 等客户端直接体验标准化业务产出。

These 5 ready-to-use Chinese business skill templates ship with **YUE AI Workbench** by default (`YUE_SEED_SKILLS=zh` in `docker-compose.yml`). Every template includes a standard `SKILL.md` and Codex-compatible `agents/openai.yaml`, passes Gitleaks secret scanning with zero findings, and enforces strict anti-fabrication rules.

---

## 技能总览 / Starter Skill Index

| # | 目录 / Directory | Slug | 中文名称 / Display Name | 适用场景 / Use Case | 内置安全与质量红线 / Guardrails |
| --- | --- | --- | --- | --- | --- |
| 1 | [`meeting-notes/`](./meeting-notes/SKILL.md) | `meeting-notes` | 会议纪要助手 | 会后速记 / 转写稿整理为结论、行动项台账与待跟进问题 | 缺失负责人或日期一律标「待确认」，绝不臆造 |
| 2 | [`weekly-report/`](./weekly-report/SKILL.md) | `weekly-report` | 周报汇总助手 | 汇总本地笔记 / Git 记录 / 已授权办公文档，支持「向上汇报版」与「团队同步版」 | 严禁编造指标或夸大进度，外发前需人工确认 |
| 3 | [`contract-review/`](./contract-review/SKILL.md) | `contract-review` | 合同风险初审 | 按付款开票、交付验收与 SLA、知识产权、违约责任上限、续约退出五大维度初审 | 条条附原文定位；强提示 AI 初筛、不构成正式法律意见 |
| 4 | [`sheet-reconcile/`](./sheet-reconcile/SKILL.md) | `sheet-reconcile` | 表格对账分析 | 交叉核对 CSV / Excel / Markdown 表格的漏单、重复、差额与异常波动 | 严禁心算编数，不覆写原始账表，输出可审计差异明细 |
| 5 | [`customer-morning-brief/`](./customer-morning-brief/SKILL.md) | `ke-hu-chen-hui` | 客户晨会 | 读取本地跟进表或已授权的飞书（`lark-cli`）/ 钉钉（`dws`）表格与群聊整理晨会简报 | 写文档或发群前强制展示草稿并经员工确认 |

> 每个技能目录均包含：
> - `SKILL.md`：标准 Agent Skills 规范正文（仅含简洁 `name` / `description` YAML Frontmatter，无私有字段污染）。
> - `agents/openai.yaml`：Codex 原生中文卡片配置（`display_name`、`short_description`、`default_prompt`、`allow_implicit_invocation: true`）。

---

## 如何获取与安装 / How to Install

### 方式一：通过 YUE 团队技能中心一键同步（推荐 / Recommended）

使用默认 `docker compose up -d`（`YUE_SEED_SKILLS=zh`）启动后，5 套技能会自动以 **Ed25519 签名** 发布在工作台技能中心。员工接入客户端后即可直接检索并安装：

```bash
# 查看团队已上架技能
yue skills search

# 按需安装单个技能（支持 codex / claude_code / cursor / qwen_code / opencode / gemini_cli）
yue skills install meeting-notes
yue skills install weekly-report
yue skills install contract-review
yue skills install sheet-reconcile
yue skills install ke-hu-chen-hui
```

如需英文或中英双语初始技能，可在启动前设置环境变量：

- `YUE_SEED_SKILLS=zh`：5 套中文高频业务技能（Compose 默认）
- `YUE_SEED_SKILLS=bilingual`：5 套中英双语业务技能
- `YUE_SEED_SKILLS=en`：5 套英文通用业务技能（客户晨会 slug 为 `customer-morning-brief`）
- `YUE_SEED_SKILLS=none`：不预置示例技能，由管理员完全自定义上传

### 方式二：直接复制到本地客户端目录（离线试用 / Standalone）

将任意技能目录复制到对应客户端的技能目录即可立即生效：

- **Codex CLI**：复制到 `~/.codex/skills/<slug>/`（例如 `examples/starter-skills/customer-morning-brief` 复制为 `~/.codex/skills/ke-hu-chen-hui/`）
- **Claude Code**：复制到 `~/.claude/skills/<slug>/`（仅需 `SKILL.md`）
- **Cursor**：复制到 `~/.cursor/skills/<slug>/`（或项目内 `.cursor/skills/<slug>/`）

---

## 3 分钟可直接复制的体验提示词 / 3-Minute Copy-Paste Prompts

以下提示词可直接粘贴到 **Codex CLI**、**Claude Code** 或 **Cursor** 中运行（建议先在当前工作区放入一份脱敏示例文件，或直接把文字附在提示词后）。

### 1. 会议纪要助手（`meeting-notes`）

- **Codex CLI / Claude Code / Cursor 通用提示词**：
  ```text
  请使用「会议纪要助手」整理当前工作区里的 会议速记.md：先给 30 秒群发速览，再输出核心结论、行动项台账表和待跟进问题；原文没写负责人或日期的地方标为「待确认」，不要自行猜测。
  ```
- **零文件直接粘贴试用**：
  ```text
  请使用「会议纪要助手」整理下面这段会议速记：
  “本周例会确定下周三发布 v2.1 试用版。张敏负责周一 18:00 前完成回归清单，李明整理培训资料但截止时间还没定；关于是否同步开放移动端入口，产品和研发还有分歧，下周二上午再拍板。”
  ```

### 2. 周报汇总助手（`weekly-report`）

- **向上汇报版（Codex CLI / Claude Code）**：
  ```text
  请使用「周报汇总助手」读取我本周的工作笔记（以及当前仓库近 7 天的 git log），按「向上汇报版」汇总本周核心产出、关键数据、下周计划和风险协同；缺少的数据标注为「待补充」，先出草稿给我确认，不要外发。
  ```
- **团队同步版（Cursor / 项目群同步）**：
  ```text
  请使用「周报汇总助手」把 workspace/本周进展.md 整理成「团队同步版」周报，按已完成、进行中、下周跨团队协同和阻塞项输出，方便我核对后同步到项目群。
  ```

### 3. 合同风险初审（`contract-review`）

- **Codex CLI / Claude Code / Cursor 通用提示词**：
  ```text
  请使用「合同风险初审」以甲方（采购方）视角初审当前工作区里的 供应商服务合同.md，重点排查付款开票、交付验收与 SLA、知识产权归属、违约责任上限和自动续约退出条款，按高风险红线 / 建议修订条款 / 缺失条款分级输出，每条标明原文定位并保留非正式法律意见免责声明。
  ```

### 4. 表格对账分析（`sheet-reconcile`）

- **Codex CLI / Claude Code / Cursor 通用提示词**：
  ```text
  请使用「表格对账分析」核对工作区里的 订单明细.csv 和 财务回款表.csv，以「订单号」为主键比对金额与数量，找出漏单、重复记录、金额差异和异常波动，输出可逐笔复核的差异台账和下一步排查清单，不要修改原始 CSV 文件。
  ```

### 5. 客户晨会（`ke-hu-chen-hui`）

- **本地表格模式（零外部依赖，Codex / Claude Code / Cursor 通用）**：
  ```text
  请使用「客户晨会」读取工作区里的 客户跟进表.csv，按优先级整理今日重点联系客户、风险提醒和建议话术，先输出晨会简报草稿待我确认，不要写入任何外部文档或发群。
  ```
- **飞书 / 钉钉办公连接器模式（需本机已完成 `lark-cli auth login` 或 `dws auth login`）**：
  ```text
  请使用「客户晨会」结合工作区 客户跟进表.csv 和我已授权的飞书/钉钉客户跟进表与近 24 小时群聊进展，按客户合并并标明来源，先生成今日晨会简报草稿待我确认后再决定是否外发。
  ```

---

## 按企业 SOP 二次定制与发布 / Customize & Publish

1. 复制对应模板目录，将公司的真实字段口径、审批红线或输出格式写入 `SKILL.md`（切勿写入真实密钥、内部服务器密码或客户隐私数据）。
2. 在 YUE 工作台「团队技能中心 → 上传我的技能」直接上传文件夹 `.zip` 或粘贴 `SKILL.md`：网关会自动执行 **Gitleaks 密钥扫描**、生成 `agents/openai.yaml` 并完成 **Ed25519 签名发布**。
3. 成员下次运行 `yue skills sync` 或在客户端安装该技能，即可获得最新团队标准版本。
