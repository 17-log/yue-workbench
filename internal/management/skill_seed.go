package management

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type seedSkillSpec struct {
	slug          string
	name          string
	summary       string
	defaultPrompt string
	scenario      string
	steps         []string
	body          string
	guide         *skillpack.Guide
	smoke         *string
}

// resolveSeedSkillsMode resolves the configured seed skills mode from
// Server.Config.SeedSkills or YUE_SEED_SKILLS env var.
// Supported values:
//   - "none" / "off" / "false" / "0": do not seed any built-in skills
//   - "en": 5 clean English business starter skills
//   - "zh": 5 clean Chinese business starter skills (with agents/openai.yaml)
//   - "bilingual": 5 clean bilingual (Chinese + English) business starter skills
//   - "" (default): preserves the two built-in smoke-capable starter skills
func (s *Server) resolveSeedSkillsMode() string {
	mode := strings.ToLower(strings.TrimSpace(s.Config.SeedSkills))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv("YUE_SEED_SKILLS")))
	}
	switch mode {
	case "none", "off", "false", "0":
		return "none"
	case "en", "english":
		return "en"
	case "zh", "cn", "chinese":
		return "zh"
	case "bilingual", "both", "zh-en":
		return "bilingual"
	default:
		return "default"
	}
}

func seedFence(body string) string {
	return strings.ReplaceAll(body, "~~~", "```")
}

const morningSourcesZH = "读取员工指定的本地工作区跟进表或笔记（.csv、.xlsx、.md）。也可在员工个人授权范围内使用 lark-cli 读取飞书或使用 dws 读取钉钉的表格、文档和群聊记录。按客户合并并标明来源，冲突信息标为待核实。写入办公文档或发送群消息前必须先展示草稿并经员工确认。禁止静默覆盖文档或未经确认发送群消息。"
const morningSourcesEN = "Read selected local workspace sheets or notes (.csv, .xlsx, .md). With the employee's personal authorization, read tables, documents or chats in Feishu via lark-cli or DingTalk via dws. Group by customer, cite sources and flag conflicts. Show the draft and obtain employee confirmation before writing office documents or sending group messages. Never silently overwrite documents or send unconfirmed messages."

const meetingNotesBodyZH = `# 会议纪要助手

将零散的会议速记、口述转写稿或群聊讨论记录整理为可直接同步、可逐项追踪的规范中文会议纪要。

## 处理步骤

1. **通读原始记录并去噪**：剔除口头禅与寒暄，保留关键事实、数字、日期与决议。
2. **区分“已拍板”与“讨论中”**：仅把明确达成一致的事项写入「核心结论与决议」；未定项单列到「分歧与待跟进问题」。
3. **抽取结构化行动项台账**：逐条列出行动项、负责人、截止日期、交付/验收标准与当前状态。
4. **输出双视图**：先给 30 秒可读的「群发速览」，再给完整的「正式会议纪要」。

## 严格防编造与安全红线

- **绝不臆造**：原文未明确提及的负责人、截止日期、金额或指标一律标注「待确认」，禁止自行推断。
- **保留原始口径**：冲突观点并列呈现并标为「待拍板」，不擅自替参会人做决定。
- **外部动作需确认**：如需写入办公文档或发送群聊，必须先展示草稿并获得员工明确确认。

## 输出模板

~~~markdown
# 会议纪要：<会议主题>
- **会议时间**：<原文时间 / 待确认>｜**参会人员**：<原文名单 / 待确认>

## 一、30 秒群发速览
- **核心结论**：<1~3 句概括本次拍板结果>
- **最紧迫行动项**：<最近截止的 1~3 项及负责人>

## 二、核心结论与决议
1. **<主题>**：<明确结论与依据>

## 三、行动项台账（Action Items）
| 序号 | 行动项 | 负责人 | 截止日期 | 交付物 / 验收标准 | 状态 |
| --- | --- | --- | --- | --- | --- |
| 1 | <具体动作> | <姓名 / 待确认> | <YYYY-MM-DD / 待确认> | <验收标准 / 待确认> | 待启动 |

## 四、分歧与待跟进问题
- [ ] **<待决问题>**：<分歧点与待拍板人 / 时间>

## 五、信息缺失与待核实项
- <原文缺失、听写不清或口径不一致之处>
~~~`

const weeklyReportBodyZH = `# 周报汇总助手

基于员工指定的本地工作笔记（.md、.txt、.csv、.xlsx）、可选的只读 Git 提交记录，或员工个人授权范围内的飞书（lark-cli）/ 钉钉（dws）办公文档汇总周报。

## 输出版本选择

- **向上汇报版（默认）**：结论先行、结果导向、突出业务产出与需主管决策/协调的事项。
- **团队同步版**：执行导向、列出模块完成项、进行中事项、跨团队依赖与具体节点。

## 处理步骤

1. **汇集与去重**：按项目合并流水账，把过程动作提炼为可验证的阶段结果。
2. **核对状态与指标**：明确区分「已完成」「进行中」「延期」，量化数据须附来源。
3. **梳理下周计划与协同请求**：按 P0/P1 排序，写明需要谁在何时配合何事。

## 严格防编造与安全红线

- **绝不编造数据与进度**：缺失指标一律标注「待补充」，未发布/未验收事项不得写成「已完成」。
- **外发前人工确认**：写入在线文档或发送工作群前必须先展示草稿并经员工确认。

## 输出模板

~~~markdown
# 周报（<周期>）— <向上汇报版 / 团队同步版>

## 一、本周核心产出
1. **<项目/事项>**（状态：已完成 / 进行中 / 延期）：<交付结果与依据来源>

## 二、关键数据与里程碑
| 指标 / 里程碑 | 本周实际 | 目标 / 上周基线 | 变化说明 | 数据来源 |
| --- | --- | --- | --- | --- |
| <指标> | <数值 / 待补充> | <基线 / 待补充> | <客观说明> | <文件或记录> |

## 三、下周重点计划
1. **P0**：<核心目标与预期交付物>（预计节点：<日期 / 待确认>）

## 四、风险与需协同事项
- **<风险/卡点>**：影响 <范围>，需 <协同方> 在 <时间 / 待确认> 前协助 <具体动作>。

## 五、待补充 / 待核实信息
- <缺失数据或待确认表述；无则写“无”>
~~~`

const contractReviewBodyZH = `# 合同风险初审

对商业合同、采购协议、服务协议或 SaaS 订购合同进行结构化初步风险筛查。

> **免责声明**：本输出仅为 AI 基于合同文本生成的**初步风险筛查清单**，**不构成正式法律意见或律师执业建议**。正式签约前请务必由专业法务或执业律师复核确认。

## 五大核心审查维度

1. **付款与开票**：总价税率、付款节点与账期、先票后款/先款后票顺序、发票类型与逾期利息。
2. **交付验收与 SLA**：交付物清单、验收期与逾期默认验收机制、可用性 SLA 与故障响应/恢复时限。
3. **知识产权归属**：背景 IP 保护、定制开发成果归属、商用授权范围、第三方侵权兜底赔偿责任。
4. **违约与责任上限**：违约金比例、赔偿总额上限、间接损失免责、单方解约权是否对等。
5. **自动续约与退出条款**：自动续约与提前通知期、续约涨价限制、提前终止退款及终止后数据返还/销毁义务。

## 严格防编造与溯源规则

- **条条有出处**：每项风险必须注明原文条款号、章节标题或原文摘录；未编号时写明段落位置。
- **绝不杜撰条款或法条**：原文未约定的内容列入「缺失条款」，引用但未附带的附件列入「缺失附件」。
- **必须保留免责声明**：开头与结尾均需明确提示本报告为 AI 初步筛查，不构成正式法律意见。

## 输出模板

~~~markdown
# 合同风险初审报告：<合同名称>

> **免责声明**：本报告为 AI 辅助初步风险筛查清单，**不构成正式法律意见**，正式签约前请交由专业法务或执业律师审定。

## 一、合同概览与审查立场
- **审查立场**：<甲方（采购方）/ 乙方（供应方）/ 待用户确认>
- **金额与期限**：<原文信息 / 原文未明确>
- **结论速览**：高风险红线 <N> 项｜建议修订 <N> 项｜缺失条款 <N> 项

## 二、高风险红线
| 序号 | 所属维度 | 原文条款定位与摘录 | 风险说明 | 建议修订方向 |
| --- | --- | --- | --- | --- |

## 三、建议修订条款
| 序号 | 所属维度 | 原文条款定位与摘录 | 隐患说明 | 建议优化措辞 |
| --- | --- | --- | --- | --- |

## 四、缺失条款
1. **<缺失项>**（维度：<维度>）：<补充原因与建议要点>

## 五、缺失附件与待业务核实事项
- <正文提及但未提供的附件及需商务确认项>

---
*提示：以上内容属于 AI 初步筛查，不构成正式法律意见，请提交专业法务人员复核。*
~~~`

const sheetReconcileBodyZH = `# 表格对账分析

交叉核对两份或多份 ` + "`.csv`" + `、` + "`.xlsx`" + ` 或 Markdown 表格，定位缺失键、重复记录、金额/数量差异与异常波动，输出可逐笔审计的差异台账与排查清单。

## 标准对账步骤

1. **先明口径，再做比对**：列出各表文件名、Sheet 名、原始总行数、主键列、数值列、币种/单位及含税/时间截点口径。
2. **四类核心核查**：
   - **缺失键（漏单）**：仅在表 A 出现或仅在表 B 出现的记录。
   - **重复记录**：单表内同一主键重复出现，区分疑似重复录入与合理拆单汇总。
   - **金额 / 数量差异**：逐笔列出表 A 值、表 B 值、绝对差额（A - B）与差异率，注明容差阈值（默认 0.01）。
   - **异常波动与离群值**：负值、零值、空主键、日期倒挂或极端单价/数量。
3. **输出排查清单**：按绝对差额降序排列差异项，明确下一步需查验的原始单据。

## 严格防编造与计算纪律

- **严禁心算编数**：合计值与差额必须基于实际读取到的精确数据计算；大表优先使用本地脚本精确汇总，未全量读取时必须如实标注「待复核」。
- **不覆写原始账表**：禁止修改原始文件；导出报告或差异 CSV 须写入独立新文件并先确认路径。

## 输出模板

~~~markdown
# 表格对账分析报告

## 一、对账范围与口径确认
- **表 A / 表 B**：<文件名、原始行数、币种与时间口径>
- **核对主键**：<字段名>｜**数值列**：<字段名>｜**容差阈值**：<0.01 / 用户指定>

## 二、对账总览
| 核对指标 | 表 A | 表 B | 差额（A - B） | 说明 |
| --- | --- | --- | --- | --- |
| 有效记录数 | <N> | <N> | <Δ> | <重复/空键说明> |
| 合计金额 / 数量 | <精确值> | <精确值> | <精确差额> | <单位与币种> |

## 三、差异明细台账（按差额绝对值降序）
| 主键 | 差异类型 | 来源定位（表 / 行号） | 表 A 值 | 表 B 值 | 差额（A - B） | 初步原因线索 |
| --- | --- | --- | --- | --- | --- | --- |

## 四、异常波动与数据质量提示
- <空键、负值、重复键或极端离群值；无则写“未发现”>

## 五、下一步排查清单
1. [ ] **高优先**：核对 <主键列表> 对应的原始订单/发票/签收单。
~~~`

const customerMorningBodyZH = `# 客户晨会

每日早会前快速梳理重点客户最新进展、今日到期与逾期跟进事项、卡点风险及建议联系话术，输出结构化中文晨会简报草稿。

## 数据来源与人工确认门禁

` + morningSourcesZH + `

## 处理步骤

1. **按客户归集进展**：合并本地表格与已授权办公工具中的客户更新，每条标明来源，冲突信息标为「待核实」。
2. **优先级排序**：按「今日到期 > 逾期未跟进 > 临近签约/续约 > 常规推进」排序。
3. **识别卡点与协同需求**：标出等待报价审批、方案支持或试用临期的客户风险。
4. **先展示草稿再确认外发**：写入办公文档或发送群消息前必须先展示草稿并经员工确认。

## 严格防编造规则

- 严禁编造客户联系方式、报价金额、预计签约额或跟进日期；缺失字段一律标注「待补充」。

## 输出模板

~~~markdown
# 客户晨会简报草稿（<YYYY-MM-DD>）

> **发送前确认**：本内容为晨会简报草稿。如需写入飞书/钉钉文档或发送至团队群，请核对后明确回复确认。

## 一、今日优先联系客户（按优先级排序）
| 优先级 | 客户名称 | 当前阶段 | 今日跟进原因 / 截止日 | 负责人 | 建议跟进动作与话术要点 | 信息来源 |
| --- | --- | --- | --- | --- | --- | --- |

## 二、风险与卡点提醒
- **<客户名>**：<风险现象与需协同动作>（来源：<来源>）

## 三、今日行动清单（按负责人汇总）
- **<负责人>**：<今日具体动作与预期反馈>

## 四、口径冲突与待核实项
- <不同来源不一致之处；无则写“无”>
~~~`

func seedSkillSpecsForMode(mode string) []seedSkillSpec {
	switch mode {
	case "none":
		return nil
	case "en":
		return []seedSkillSpec{
			{
				slug:          "meeting-notes",
				name:          "Meeting Notes",
				summary:       "Extract decisions, an action items table (owner/deadline/status), and open follow-ups from raw meeting notes or transcripts.",
				defaultPrompt: "Use Meeting Notes on the workspace meeting notes to extract key decisions, an action items table, and open follow-ups, marking missing owners or dates as TBD.",
				scenario:      "Turn raw meeting notes or transcripts into shareable, trackable minutes right after a call.",
				steps:         []string{"Read raw meeting notes or transcripts from the workspace", "Separate confirmed decisions from open questions", "Output an action items table with explicit owner, deadline, and status (mark missing fields TBD)"},
				body: seedFence(`# Meeting Notes

Read raw meeting notes, chat logs, or transcripts provided by the user and produce clean, auditable Markdown minutes:

1. **30-Second Quick Share** — 1–3 sentences summarizing decisions and the most urgent next actions.
2. **Confirmed Decisions** — concrete conclusions explicitly agreed upon in the meeting.
3. **Action Items Table** — columns: ` + "`# | Action Item | Owner | Due Date | Deliverable / Acceptance | Status`" + `.
4. **Open Questions & Disagreements** — unresolved items needing follow-up or escalation.
5. **Missing / Unclear Information** — ambiguities or conflicting statements from the source notes.

## Anti-Fabrication & Safety Rules

- Never guess missing owners, deadlines, numbers, or decisions; mark them explicitly as ` + "`TBD`" + `.
- Show the draft and obtain employee confirmation before writing office documents or sending group messages.`),
				guide: &skillpack.Guide{
					Example:      "Use Meeting Notes on raw-notes.md and output decisions, an action items table, and open follow-ups.",
					SampleInput:  "Team agreed to ship beta next Wednesday. Alex finishes regression checklist by Mon 18:00; Sam prepares training deck, deadline TBD.",
					Output:       "Structured minutes with 30-second summary, decisions, action items table, and open follow-ups.",
					Troubleshoot: "Confirm the source notes file is in the current workspace. Keep missing owners or dates marked TBD.",
				},
			},
			{
				slug:          "weekly-report",
				name:          "Weekly Report",
				summary:       "Aggregate weekly progress from local notes, read-only git logs, or authorized office docs into executive or team-sync formats.",
				defaultPrompt: "Use Weekly Report on my local work notes (and optional read-only git log) to draft an executive-ready weekly summary with outcomes, key metrics, next-week plans, and risks.",
				scenario:      "Compile weekly updates into either an Executive Upward Report or a Team Sync view without fabricating metrics.",
				steps:         []string{"Read user-selected local notes, optional read-only git log, or authorized lark-cli / dws docs", "Organize into Key Outcomes, Key Metrics, Next Week Plan, and Risks & Dependencies", "Present the draft for employee confirmation before posting to docs or group chats"},
				body: seedFence(`# Weekly Report

Aggregate weekly progress from user-selected local notes (` + "`.md`, `.txt`, `.csv`, `.xlsx`" + `), optional read-only ` + "`git log`" + `, or personally authorized Feishu (` + "`lark-cli`" + `) / DingTalk (` + "`dws`" + `) documents.

## Output Modes

- **Executive Summary (Default)**: outcome-focused, concise, highlighting business impact and decisions/support needed.
- **Team Sync**: execution-focused, listing completed deliverables, in-progress items, dependencies, and target dates.

## Required Sections

1. **Key Outcomes** — clearly tagged Done / In Progress / Delayed with source references.
2. **Key Metrics & Milestones** — metric, actual, target/baseline, variance note, and source.
3. **Next Week Plan** — prioritized (P0/P1) deliverables with target dates.
4. **Risks & Cross-Team Dependencies** — blockers, impact, and concrete asks.
5. **Items to Complete / Verify** — missing numbers or details flagged as ` + "`TBD`" + `.

## Anti-Fabrication & Safety Rules

- Never fabricate KPIs, completion percentages, or launch statuses; mark missing figures ` + "`TBD`" + `.
- Show the draft and obtain employee confirmation before writing to office documents or sending group messages.`),
				guide: &skillpack.Guide{
					Example:      "Use Weekly Report on notes/week.md to generate an Executive Summary draft.",
					SampleInput:  "Shipped billing export; API latency check still in QA; waiting on design sign-off for mobile header.",
					Output:       "Structured weekly report with Key Outcomes, Key Metrics, Next Week Plan, and Risks.",
					Troubleshoot: "Specify whether you want Executive Summary or Team Sync mode and confirm source files exist in the workspace.",
				},
			},
			{
				slug:          "contract-review",
				name:          "Contract Risk Review",
				summary:       "Structured preliminary commercial contract review across payment, SLA, IP, liability caps, and renewal/exit terms (AI screening, not legal advice).",
				defaultPrompt: "Use Contract Risk Review from the buyer's perspective on the workspace contract, categorizing High-Risk Redlines, Suggested Revisions, and Missing Clauses with a non-legal-advice disclaimer.",
				scenario:      "Perform a structured first-pass commercial risk screen before escalating to legal counsel.",
				steps:         []string{"Confirm party perspective (Buyer/Client vs Vendor) and check for referenced missing annexes", "Screen across Payment & Invoicing, Delivery & SLA, IP Ownership, Breach & Liability Caps, and Auto-Renewal & Exit", "Classify findings into High-Risk Redlines, Suggested Revisions, and Missing Clauses with exact clause citations and disclaimer"},
				body: seedFence(`# Contract Risk Review

> **Disclaimer**: This output is an **AI-generated preliminary risk screening checklist** for internal preparation only and **does not constitute formal legal advice**. Always have qualified legal counsel review before signing.

## Five Core Commercial Review Dimensions

1. **Payment & Invoicing** — pricing, tax, billing milestones, payment terms, invoice-first vs payment-first order, late-payment interest.
2. **Delivery, Acceptance & SLA** — deliverables, acceptance window, deemed acceptance, availability/response SLAs, service credits.
3. **Intellectual Property Ownership** — background IP protection, custom deliverable ownership, license scope, third-party IP indemnity.
4. **Breach & Liability Caps** — liquidated damages, aggregate liability cap, exclusion of indirect/consequential damages, symmetric termination rights.
5. **Auto-Renewal & Exit Terms** — auto-renewal notice windows, price-increase caps, early-termination refunds, post-termination data return/deletion.

## Required Three-Tier Output

1. **High-Risk Redlines** — must negotiate or escalate before signing (with exact clause citation/quote and suggested wording).
2. **Suggested Revisions** — ambiguous, one-sided, or operationally risky clauses.
3. **Missing Clauses & Missing Annexes** — essential protections absent from the draft or referenced annexes not attached.

## Anti-Fabrication Rules

- Cite the exact clause number, section title, or verbatim excerpt for every finding.
- Never invent clauses, figures, or statutory citations; keep the non-legal-advice disclaimer at both the top and bottom of every report.`),
				guide: &skillpack.Guide{
					Example:      "Use Contract Risk Review as the Buyer on vendor-agreement.md to produce a tiered risk checklist.",
					SampleInput:  "Section 6: Agreement auto-renews for 24 months unless cancelled 90 days prior; Vendor liability capped at 1 month of fees.",
					Output:       "Tiered screening report (High-Risk Redlines / Suggested Revisions / Missing Clauses) with disclaimer.",
					Troubleshoot: "Provide full text or specify which side (Buyer vs Vendor) you represent.",
				},
			},
			{
				slug:          "sheet-reconcile",
				name:          "Sheet Reconcile",
				summary:       "Cross-check two or more CSV, Excel, or Markdown tables for missing keys, duplicates, amount/quantity variances, and outliers.",
				defaultPrompt: "Use Sheet Reconcile to cross-check the two workspace tables by primary key for missing records, duplicates, numeric variances, and anomalies without modifying original files.",
				scenario:      "Audit order ledgers, invoices, inventory sheets, or billing exports with traceable discrepancy tables.",
				steps:         []string{"Confirm file names, row counts, primary key, numeric columns, currency/units, and tolerance", "Detect missing keys, duplicate records, amount/quantity variances, and outliers", "Output an auditable discrepancy table sorted by impact and a next-step checklist without fabricating numbers"},
				body: seedFence(`# Sheet Reconcile

Cross-check two or more ` + "`.csv`, `.xlsx`, `.tsv`" + `, or Markdown tables to produce an auditable reconciliation report and discrepancy checklist.

## Reconciliation Checks

1. **Scope & Definitions** — list each file/sheet, raw row count, join key(s), numeric columns, currency/units, tax basis, and tolerance (default ` + "`0.01`" + `).
2. **Missing Keys** — records present only in Table A or only in Table B.
3. **Duplicate Records** — repeated keys within a single table (distinguish likely duplicates from valid split lines).
4. **Amount / Quantity Variances** — exact Table A value, Table B value, difference (` + "`A - B`" + `), and variance rate.
5. **Outliers & Data Quality** — negative/zero anomalies, blank keys, inverted dates, or extreme unit prices.

## Anti-Fabrication & Audit Discipline

- Never estimate totals or fabricate reconciliation numbers; use local scripting/calculation tools for exact aggregation on larger sheets, and explicitly flag any unread/unverified portion.
- Never overwrite original source sheets; write reports or diff tables to a new file after confirming the path.`),
				guide: &skillpack.Guide{
					Example:      "Use Sheet Reconcile to compare orders.csv and payments.csv by order_id.",
					SampleInput:  "orders.csv (ORD-101: 1200.00, ORD-102: 850.00) vs payments.csv (ORD-101: 1180.00, ORD-103: 500.00).",
					Output:       "Reconciliation summary, sorted discrepancy table, anomaly notes, and prioritized next-step checklist.",
					Troubleshoot: "Confirm both files exist in the workspace and clarify the join key and currency/tax basis.",
				},
			},
			{
				slug:          "customer-morning-brief",
				name:          "Customer Morning Brief",
				summary:       "Review customer follow-ups from local files or authorized Feishu/DingTalk CLIs and draft a confirmed morning brief.",
				defaultPrompt: "Use Customer Morning Brief on followups.csv (or authorized Feishu/DingTalk tables and chats) to draft today's prioritized outreach brief for confirmation.",
				scenario:      "Prepare a focused daily sales or account-management morning standup brief with a strict confirmation gate.",
				steps:         []string{"Read customer follow-ups from local files or authorized lark-cli / dws tables and chats", "Rank accounts by urgency, deal stage, and follow-up deadline", "Show the draft brief and obtain employee confirmation before writing docs or sending group messages"},
				body:          "# Customer Morning Brief\n\nRead the team's customer follow-up records and produce a structured morning standup brief draft:\n\n1. **Top Priority Outreach Today** — accounts with overdue or today's follow-ups, stage, owner, suggested talking points, and source.\n2. **Risk & Blockers** — stalled accounts, pending approvals, or expiring trials.\n3. **Recommended Next Actions** — concrete actions grouped by owner.\n4. **Conflicts & Items to Verify** — discrepancies across sheets or chats marked `TBD`.\n\n## Data Sources & Confirmation Gate\n\n" + morningSourcesEN + "\n\n## Anti-Fabrication Rules\n\n- Never invent phone numbers, quote amounts, deal stages, or follow-up dates; mark missing fields `TBD`.",
				guide: &skillpack.Guide{
					Example:      "Use Customer Morning Brief on followups.csv (or authorized Feishu/DingTalk tables via lark-cli / dws) to draft today's standup brief for confirmation.",
					SampleInput:  "Acme Corp (renewal due Friday, waiting on quote); Northwind (demo follow-up today).",
					Output:       "Structured morning brief draft with priority accounts, blockers, and next actions awaiting confirmation.",
					Troubleshoot: "Confirm the local file exists in the workspace, or verify lark-cli / dws is installed and signed in.",
				},
			},
		}
	case "zh":
		return []seedSkillSpec{
			{
				slug:          "meeting-notes",
				name:          "会议纪要助手",
				summary:       "从会议速记或转写稿提取核心结论、行动项台账（负责人/截止日期/状态）与待跟进问题。",
				defaultPrompt: "用「会议纪要助手」读取工作区里的会议速记，提炼核心结论、行动项台账与待跟进问题，缺失的负责人或日期标注为待确认。",
				scenario:      "会后将零散速记或转写稿整理为含 30 秒群发速览、核心结论、行动项台账与待跟进问题的规范纪要。",
				steps:         []string{"读取工作区内的会议速记或转写稿", "区分已拍板结论与分歧待决项", "输出行动项台账表（负责人/截止日期/状态），缺失项统一标注待确认"},
				body:          seedFence(meetingNotesBodyZH),
				guide: &skillpack.Guide{
					Example:      "用「会议纪要助手」整理工作区里的 会议速记.md，先给 30 秒群发速览，再输出核心结论、行动项台账表和待跟进问题。",
					SampleInput:  "例会确定下周三发布试用版。张敏周一 18:00 前完成回归清单，李明整理培训资料但截止时间未定；移动端开放节奏待下周二拍板。",
					Output:       "包含 30 秒速览、核心结论、行动项台账表与待跟进问题的结构化纪要，缺失字段标注「待确认」。",
					Troubleshoot: "若找不到文件请确认速记在当前工作区；原文未明确的负责人或日期保持「待确认」，不要自行推断。",
				},
			},
			{
				slug:          "weekly-report",
				name:          "周报汇总助手",
				summary:       "汇总本地笔记、Git 记录或已授权办公文档为结构化周报，支持向上汇报版与团队同步版。",
				defaultPrompt: "用「周报汇总助手」整理我本周的工作记录，按向上汇报版输出本周核心产出、关键数据、下周计划与风险协同，缺失数据标为待补充。",
				scenario:      "一键整合本周零散记录为「向上汇报版」或「团队同步版」周报，数据可溯源且不夸大进度。",
				steps:         []string{"读取指定本地工作笔记、可选只读 git log 或已授权的飞书/钉钉文档", "按本周核心产出、关键数据、下周计划、风险与需协同四段结构化整理", "展示周报草稿并经员工确认后再写入文档或发群"},
				body:          seedFence(weeklyReportBodyZH),
				guide: &skillpack.Guide{
					Example:      "用「周报汇总助手」结合本周工作笔记与近 7 天 git log，生成向上汇报版周报草稿待我确认。",
					SampleInput:  "完成账单导出上线；接口压测进行中待验收；下周需设计同事周三前确认首页改版稿。",
					Output:       "含本周核心产出、关键数据表、下周重点计划与风险协同事项的周报草稿（支持切换团队同步版）。",
					Troubleshoot: "请说明偏好「向上汇报版」还是「团队同步版」，并确认笔记文件位于当前工作区。",
				},
			},
			{
				slug:          "contract-review",
				name:          "合同风险初审",
				summary:       "按付款开票、交付验收与 SLA、知识产权、违约责任上限、续约退出五大维度输出分级风险初审清单。",
				defaultPrompt: "用「合同风险初审」以甲方（采购方）视角初审工作区中的合同文本，按高风险红线、建议修订条款、缺失条款分级列出并保留非正式法律意见免责声明。",
				scenario:      "在正式提交法务前对采购/服务/SaaS 合同进行 5 维度快速筛查，输出分级修订建议与免责声明。",
				steps:         []string{"明确己方审查立场（甲方/乙方）并核对缺失附件", "围绕付款开票、交付验收与 SLA、知识产权、违约与责任上限、自动续约与退出五维排查", "按高风险红线 / 建议修订条款 / 缺失条款分级输出，标明原文定位并附 AI 初筛免责声明"},
				body:          seedFence(contractReviewBodyZH),
				guide: &skillpack.Guide{
					Example:      "用「合同风险初审」以甲方视角初审 供应商服务合同.md，按高风险红线、建议修订条款、缺失条款分级输出。",
					SampleInput:  "第 8 条约定合同到期前 90 天未书面通知即自动续约 2 年；第 11 条约定乙方违约赔偿上限为 1 个月服务费。",
					Output:       "带原文条款定位的分级风险初审清单，首尾明确标注 AI 辅助初筛、不构成正式法律意见。",
					Troubleshoot: "请提供完整合同正文并说明己方身份（甲方或乙方）；正文引用但未提供的附件会单列为缺失附件。",
				},
			},
			{
				slug:          "sheet-reconcile",
				name:          "表格对账分析",
				summary:       "交叉核对多份 CSV/Excel/Markdown 表格，定位缺失键、重复记录、金额/数量差异与异常值，输出可审计差异台账。",
				defaultPrompt: "用「表格对账分析」核对工作区中的两份业务表格，按主键排查漏单、重复记录、金额或数量差异及异常值，输出可复核的差异明细表和排查清单。",
				scenario:      "对订单表、回款表、出入库单与供应商账单进行跨表对账，生成可逐笔复核的差异明细与排查清单。",
				steps:         []string{"确认各表文件名、行数、主键列、数值列与币种/含税口径", "排查缺失键、重复记录、金额/数量差异与异常离群值", "按差额影响排序输出可审计差异台账与下一步排查清单（绝不心算编数）"},
				body:          seedFence(sheetReconcileBodyZH),
				guide: &skillpack.Guide{
					Example:      "用「表格对账分析」按订单号核对 订单明细.csv 和 财务回款表.csv，输出差异明细与下一步排查清单。",
					SampleInput:  "订单明细.csv 含 ORD-101（1200.00）、ORD-102（850.00）；财务回款表.csv 含 ORD-101（1180.00）、ORD-103（500.00）。",
					Output:       "含对账总览、按差额降序排列的差异明细台账、异常质量提示与下一步排查清单（不修改原表）。",
					Troubleshoot: "确认参与对账的 CSV/Excel 文件在当前工作区，并说明对账主键列与允许的小数容差。",
				},
			},
			{
				slug:          "ke-hu-chen-hui",
				name:          "客户晨会",
				summary:       "读取本地跟进表或已授权的飞书/钉钉表格与群聊记录，梳理今日优先联系客户并输出待确认晨会简报。",
				defaultPrompt: "用「客户晨会」读取工作区客户跟进表（或已授权的飞书/钉钉客户表与群聊进展），先整理今日优先联系客户与风险简报草稿待我确认。",
				scenario:      "每日早会前 5 分钟梳理重点客户进度、风险与今日跟进优先级，经员工确认后再写入文档或发群。",
				steps:         []string{"读取工作区本地跟进表，或按个人授权通过 lark-cli / dws 拉取飞书/钉钉客户表格与群聊进展", "按跟进截止日、阶段与商机优先级排序，单列今日到期与逾期风险客户", "先展示晨会简报草稿，写入办公文档或发送群消息前必须经员工明确确认"},
				body:          seedFence(customerMorningBodyZH),
				guide: &skillpack.Guide{
					Example:      "用「客户晨会」读取工作区 客户跟进表.csv（或已授权的 lark-cli / dws 飞书/钉钉客户表），先生成晨会简报草稿待我确认。",
					SampleInput:  "华东机电（报价已发，今日需二次确认）；星河物流（试用本周五到期，待回访）。",
					Output:       "包含今日优先联系名单、风险提醒和建议跟进话术的晨会简报草稿（确认后再写文档或发群）。",
					Troubleshoot: "若读取本地文件失败请确认表格在当前工作区；若连接飞书/钉钉，请先完成 lark-cli auth login 或 dws auth login。",
				},
			},
		}
	case "bilingual":
		return []seedSkillSpec{
			{
				slug:          "meeting-notes",
				name:          "会议纪要助手 / Meeting Notes",
				summary:       "从会议速记提取结论、行动项台账与待跟进问题 / Extract decisions, action items table, and open follow-ups.",
				defaultPrompt: "用「会议纪要助手」整理会议速记并提取行动项台账 / Use Meeting Notes to extract decisions, action items table, and open follow-ups.",
				scenario:      "中英文会议速记整理与行动项追踪 / Bilingual meeting minutes and action tracking.",
				steps:         []string{"读取会议速记或转写稿 / Read raw meeting notes or transcripts", "提炼已拍板结论与待决问题 / Separate decisions from open follow-ups", "输出行动项台账表，缺失标注待确认 / Output action items table marking missing fields TBD"},
				body:          seedFence(meetingNotesBodyZH) + "\n\n---\n\n# Meeting Notes (EN)\n\nOutput structured minutes matching the input language: 30-Second Quick Share, Confirmed Decisions, Action Items table (Owner / Due Date / Status), and Open Follow-ups. Mark missing owners or dates as `TBD` instead of guessing.",
				guide: &skillpack.Guide{
					Example:      "用「会议纪要助手」整理 会议速记.md / Use Meeting Notes on raw-notes.md.",
					SampleInput:  "确定周五发布试用版；Alex 周四前完成检查 / Ship beta Friday; Alex finishes checklist by Thu.",
					Output:       "含结论、行动项台账与待跟进问题的纪要 / Structured minutes with decisions and action items table.",
					Troubleshoot: "确认速记在当前工作区，缺失字段保持待确认 / Verify workspace file path; keep missing fields TBD.",
				},
			},
			{
				slug:          "weekly-report",
				name:          "周报汇总助手 / Weekly Report",
				summary:       "汇总本地笔记、Git 记录或办公文档为周报（向上汇报版/团队同步版）/ Aggregate weekly progress into executive or team-sync reports.",
				defaultPrompt: "用「周报汇总助手」汇总本周进展草稿 / Use Weekly Report to draft this week's executive or team-sync summary.",
				scenario:      "中英文双模式周报汇总 / Bilingual weekly progress summary (Executive vs Team Sync).",
				steps:         []string{"读取本地笔记、只读 git log 或已授权办公文档 / Read local notes, read-only git log, or authorized docs", "按本周产出、关键数据、下周计划、风险协同整理 / Organize outcomes, metrics, next week plan, and risks", "展示草稿并经确认后再外发 / Confirm draft before posting"},
				body:          seedFence(weeklyReportBodyZH) + "\n\n---\n\n# Weekly Report (EN)\n\nAggregate weekly progress into Key Outcomes, Key Metrics, Next Week Plan, and Risks & Dependencies in either Executive Summary or Team Sync format. Never fabricate figures; mark missing metrics `TBD` and confirm before posting.",
				guide: &skillpack.Guide{
					Example:      "用「周报汇总助手」生成向上汇报版周报 / Use Weekly Report for an executive summary draft.",
					SampleInput:  "完成导出功能；压测待验收 / Shipped export; load test in QA.",
					Output:       "四段式周报草稿 / Structured 4-section weekly report draft.",
					Troubleshoot: "指定向上汇报版或团队同步版 / Specify Executive Summary or Team Sync mode.",
				},
			},
			{
				slug:          "contract-review",
				name:          "合同风险初审 / Contract Risk Review",
				summary:       "围绕五大商业维度输出分级合同风险初审清单（非正式法律意见）/ Preliminary 5-dimension commercial contract review (not legal advice).",
				defaultPrompt: "用「合同风险初审」输出分级合同审查清单与免责声明 / Use Contract Risk Review to screen key commercial risks with a non-legal-advice disclaimer.",
				scenario:      "中英文商业合同风险初筛 / Bilingual preliminary commercial contract risk screening.",
				steps:         []string{"确认己方立场与附件完整性 / Confirm party perspective and missing annexes", "排查付款开票、交付 SLA、知识产权、违约上限、续约退出 / Screen payment, SLA, IP, liability caps, and renewal/exit", "按高风险红线/建议修订/缺失条款输出并附免责声明 / Output tiered findings with disclaimer"},
				body:          seedFence(contractReviewBodyZH) + "\n\n---\n\n# Contract Risk Review (EN)\n\n> **Disclaimer**: AI preliminary risk screening only — not formal legal advice. Consult qualified legal counsel before signing.\n\nScreen Payment & Invoicing, Delivery/SLA, IP Ownership, Breach & Liability Caps, and Auto-Renewal & Exit into High-Risk Redlines, Suggested Revisions, and Missing Clauses with exact clause citations.",
				guide: &skillpack.Guide{
					Example:      "用「合同风险初审」以甲方视角初审合同 / Use Contract Risk Review as Buyer on contract.md.",
					SampleInput:  "自动续约 24 个月且需提前 90 天通知 / Auto-renews 24 months with 90-day notice.",
					Output:       "分级风险初审清单与免责声明 / Tiered risk checklist with non-legal-advice disclaimer.",
					Troubleshoot: "请提供完整合同正文并标明己方立场 / Provide full contract text and party role.",
				},
			},
			{
				slug:          "sheet-reconcile",
				name:          "表格对账分析 / Sheet Reconcile",
				summary:       "交叉核对多份表格的漏单、重复、金额/数量差异与异常值 / Cross-check tables for missing keys, duplicates, variances, and outliers.",
				defaultPrompt: "用「表格对账分析」核对工作区两份表格并输出差异台账 / Use Sheet Reconcile to cross-check workspace tables into an auditable discrepancy report.",
				scenario:      "中英文跨表对账与差异审计 / Bilingual multi-table reconciliation and variance audit.",
				steps:         []string{"确认主键、数值列与口径 / Confirm join keys, numeric columns, and units", "核查缺失键、重复记录、数值差异与异常值 / Check missing keys, duplicates, variances, and outliers", "输出可复核差异台账与排查清单 / Output auditable discrepancy table without fabricating numbers"},
				body:          seedFence(sheetReconcileBodyZH) + "\n\n---\n\n# Sheet Reconcile (EN)\n\nCross-check CSV, Excel, or Markdown tables for missing keys, duplicates, amount/quantity variances, and outliers. Produce an auditable discrepancy table and next-step checklist without fabricating totals or modifying original files.",
				guide: &skillpack.Guide{
					Example:      "用「表格对账分析」核对 orders.csv 和 payments.csv / Use Sheet Reconcile on orders.csv and payments.csv.",
					SampleInput:  "两表按订单号核对金额与数量 / Reconcile amount and quantity by order_id.",
					Output:       "对账总览、差异明细台账与排查清单 / Reconciliation overview, discrepancy table, and next-step checklist.",
					Troubleshoot: "确认文件在工作区并指明主键列 / Confirm workspace file paths and join key column.",
				},
			},
			{
				slug:          "ke-hu-chen-hui",
				name:          "客户晨会 / Customer Morning Brief",
				summary:       "读取本地或飞书/钉钉客户跟进表并输出待确认晨会简报 / Read local or Feishu/DingTalk follow-ups and draft a confirmed morning brief.",
				defaultPrompt: "用「客户晨会」整理今日优先联系客户与风险简报草稿 / Use Customer Morning Brief to draft today's prioritized outreach brief for confirmation.",
				scenario:      "每日客户跟进晨会简报（含人工确认门禁）/ Daily customer standup brief with human confirmation gate.",
				steps:         []string{"读取本地跟进表或授权的 lark-cli / dws 表格与群聊 / Read local files or authorized lark-cli / dws tables & chats", "按优先级排序并标出风险 / Rank urgent outreach and flag risks", "展示草稿并经员工确认后再写文档或发群 / Show draft and confirm before writing docs or sending group messages"},
				body:          seedFence(customerMorningBodyZH) + "\n\n---\n\n# Customer Morning Brief (EN)\n\n" + morningSourcesEN,
				guide: &skillpack.Guide{
					Example:      "用「客户晨会」读取 客户跟进表.csv 或 lark-cli / dws 表格生成待确认草稿 / Use Customer Morning Brief on followups.csv or authorized lark-cli / dws tables.",
					SampleInput:  "Acme Corp — quote follow-up today; 华东机电 — 合同待确认。",
					Output:       "待确认的优先联系清单与晨会简报草稿 / Prioritized morning standup brief draft awaiting confirmation.",
					Troubleshoot: "确认本地文件在工作区，或已登录 lark-cli / dws / Verify local file path or lark-cli / dws login.",
				},
			},
		}
	default:
		// Default mode keeps the exact 2 built-in smoke-capable skills expected by
		// existing tests, upgraded to clean SKILL.md (zero metadata.yue_*) + agents/openai.yaml.
		return []seedSkillSpec{
			{
				slug:     protocol.DocumentDigestSkillSlug,
				name:     "资料摘要助手",
				summary:  "根据本地材料整理要点、事实与待核实事项。",
				scenario: "快速提炼本地文档的关键要点与待核实事项。",
				steps:    []string{"读取用户指定的本地资料", "整理已确认的关键要点", "标注缺少来源或待核实事项"},
				body:     "# 资料摘要助手\n\n读取用户指定的资料，输出 Markdown。包含「关键要点」和「待核实事项」。不要编造数据。",
				guide:    builtInSkillGuide(protocol.DocumentDigestSkillSlug),
				smoke:    protocol.OptionalString(protocol.DocumentDigestSmokeID),
			},
			{
				slug:     protocol.MeetingSkillSlug,
				name:     "会议纪要助手",
				summary:  "从会议速记提取结论、行动项、负责人和日期。",
				scenario: "将会议速记整理为含结论、行动项、负责人与日期的规范纪要。",
				steps:    []string{"读取会议速记", "提炼会议结论", "逐条列出行动项、负责人和截止日期"},
				body:     "# 会议纪要助手\n\n读取用户指定的会议速记，输出 Markdown。包含「会议结论」和「行动项」，逐条记录负责人和截止日期。不明确的内容标注待确认。",
				guide:    builtInSkillGuide(protocol.MeetingSkillSlug),
				smoke:    protocol.OptionalString(protocol.MeetingSmokeID),
			},
		}
	}
}

func (s *Server) seedTenantSkills(tx *sql.Tx, tenant, seed string) error {
	mode := s.resolveSeedSkillsMode()
	specs := seedSkillSpecsForMode(mode)
	if len(specs) == 0 {
		return nil
	}
	ctx := context.Background()
	signer, err := s.activeSigner(ctx, tx)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, d := range specs {
		skill, version := uuid.NewString(), uuid.NewString()
		body, err := skillpack.BuildSkillMarkdown(d.slug, d.name, d.summary, d.body)
		if err != nil {
			return err
		}
		openaiYAML := skillpack.BuildOpenAIYAML(d.name, d.summary, d.defaultPrompt, nil)
		m, z, err := skillpack.BuildPackage(skillpack.BuildParams{
			Tenant:     tenant,
			SkillID:    skill,
			Slug:       d.slug,
			Name:       d.name,
			Summary:    d.summary,
			Version:    "1.0.0",
			Body:       skillpack.InjectSkillMarker(body, d.slug, "1.0.0"),
			ExtraFiles: map[string][]byte{skillpack.OpenAIYAMLPath: openaiYAML},
			Smoke:      d.smoke,
		})
		if err != nil {
			return err
		}
		sign, err := skillpack.Sign(ctx, m, signer)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO skills(id,tenant,author,slug,name,summary,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7)",
			skill, tenant, seed, d.slug, d.name, d.summary, now); err != nil {
			return err
		}
		guideJSON := ""
		if d.guide != nil {
			guideJSON = j(d.guide)
		}
		if _, err := tx.Exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,signature,created,published_at,guide_json) VALUES($1,$2,$3,'1.0.0','published',$4,$5,$6,$7,$7,$8)`,
			version, skill, seed, m, z, sign, now, guideJSON); err != nil {
			return err
		}
		if err := saveSkillPipelineMeta(ctx, tx, version, extractSkillPipelineMeta(m, z, d.scenario, d.steps, nil)); err != nil {
			return err
		}
	}
	return nil
}
