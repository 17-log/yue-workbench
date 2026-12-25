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
	slug     string
	name     string
	summary  string
	scenario string
	steps    []string
	body     string
	guide    *skillpack.Guide
	smoke    *string
}

// resolveSeedSkillsMode resolves the configured seed skills mode from
// Server.Config.SeedSkills or YUE_SEED_SKILLS env var.
// Supported values:
//   - "none" / "off" / "false" / "0": do not seed any built-in skills
//   - "en": clean English starter skills
//   - "zh": clean Chinese starter skills (with agents/openai.yaml)
//   - "bilingual": clean bilingual (Chinese + English) starter skills
//   - "" (default): preserves the two built-in starter skills (clean SKILL.md + agents/openai.yaml)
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

const morningSourcesZH = "\n\n读取员工指定的本地工作区跟进表或笔记（.csv、.xlsx、.md）。也可在员工个人授权范围内使用 lark-cli 读取飞书或使用 dws 读取钉钉的表格、文档和群聊记录。按客户合并并标明来源，冲突信息标为待核实。写入办公文档或发送群消息前必须先展示草稿并经员工确认。禁止静默覆盖文档或未经确认发送群消息。"
const morningSourcesEN = "\n\nRead selected local workspace sheets or notes (.csv, .xlsx, .md). With the employee's personal authorization, read tables, documents or chats in Feishu via lark-cli or DingTalk via dws. Group by customer, cite sources and flag conflicts. Show the draft and obtain employee confirmation before writing office documents or sending group messages. Never silently overwrite documents or send unconfirmed messages."

func seedSkillSpecsForMode(mode string) []seedSkillSpec {
	switch mode {
	case "none":
		return nil
	case "en":
		return []seedSkillSpec{
			{
				slug:     protocol.DocumentDigestSkillSlug,
				name:     "Document Digest",
				summary:  "Extract key points, verified facts, and open questions from local documents.",
				scenario: "Summarize project briefs, contracts, or reports before a review.",
				steps:    []string{"Read the selected workspace documents", "Separate confirmed facts from items needing verification", "Output structured Markdown with Key Points and Items to Verify"},
				body:     "# Document Digest\n\nRead the documents selected by the user and output concise Markdown containing:\n\n1. **Key Points** — confirmed facts and decisions directly supported by the source.\n2. **Items to Verify** — missing numbers, unclear owners, or conflicting statements.\n\nNever fabricate data that does not appear in the source files.",
				guide: &skillpack.Guide{
					Example:      "Use Document Digest on project-brief.md and write the summary to digest.md.",
					SampleInput:  "Pilot launches next month across 3 candidate teams; exact headcount is TBD.",
					Output:       "digest.md with Key Points and Items to Verify clearly separated.",
					Troubleshoot: "Ensure the target document exists in the current workspace and is readable.",
				},
				smoke: protocol.OptionalString(protocol.DocumentDigestSmokeID),
			},
			{
				slug:     protocol.MeetingSkillSlug,
				name:     "Meeting Notes",
				summary:  "Extract decisions, action items, owners, and due dates from raw meeting notes.",
				scenario: "Turn raw meeting shorthand into clean shareable minutes right after a call.",
				steps:    []string{"Read raw meeting notes from the workspace", "List agreed decisions concisely", "Extract action items with explicit owner and due date (or TBD)"},
				body:     "# Meeting Notes\n\nRead the meeting notes provided by the user and output structured Markdown containing:\n\n1. **Decisions** — concrete conclusions agreed in the meeting.\n2. **Action Items** — each item with owner and due date. Mark missing owners or dates as `TBD` instead of guessing.",
				guide: &skillpack.Guide{
					Example:      "Use Meeting Notes on raw-notes.md and write minutes.md with owners and due dates.",
					SampleInput:  "Team agreed to ship beta on Friday. Alex finishes checklist by Thu 17:00; Sam verifies training list, date TBD.",
					Output:       "minutes.md with Decisions and Action Items preserving explicit owners and dates.",
					Troubleshoot: "Check that raw-notes.md is inside the workspace. Keep missing owners/dates marked TBD.",
				},
				smoke: protocol.OptionalString(protocol.MeetingSmokeID),
			},
			{
				slug:     "customer-morning-brief",
				name:     "Customer Morning Brief",
				summary:  "Review customer follow-ups from local files or Feishu/DingTalk CLIs and draft a confirmed morning brief.",
				scenario: "Prepare a focused daily sales or account-management morning standup brief.",
				steps:    []string{"Read customer follow-ups from local files or authorized lark-cli / dws tables and chats", "Rank accounts by urgency, deal stage, and follow-up deadline", "Show the draft brief and obtain employee confirmation before writing docs or sending group messages"},
				body:     "# Customer Morning Brief\n\nRead the team's customer follow-up table and produce a morning standup brief:\n\n1. **Top Priority Outreach Today** — customers with overdue or today's follow-ups.\n2. **Risk & Blockers** — stalled accounts or pending approvals.\n3. **Recommended Next Actions** — concrete talking points and owners." + morningSourcesEN,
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
				slug:     protocol.DocumentDigestSkillSlug,
				name:     "资料摘要助手",
				summary:  "根据本地材料整理要点、事实与待核实事项。",
				scenario: "快速提炼项目资料、方案文档或调研记录的核心结论与待核实项。",
				steps:    []string{"读取用户指定的本地资料", "区分已确认事实与缺少证据的说法", "输出包含「关键要点」和「待核实事项」的 Markdown 摘要"},
				body:     "# 资料摘要助手\n\n读取用户指定的资料，输出结构化 Markdown：\n\n1. **关键要点**：只保留原文明确给出的事实、结论与数据。\n2. **待核实事项**：列出缺页、口径冲突或缺少来源支撑的信息。\n\n严禁编造原文中不存在的数据。",
				guide:    builtInSkillGuide(protocol.DocumentDigestSkillSlug),
				smoke:    protocol.OptionalString(protocol.DocumentDigestSmokeID),
			},
			{
				slug:     protocol.MeetingSkillSlug,
				name:     "会议纪要助手",
				summary:  "从会议速记提取结论、行动项、负责人和日期。",
				scenario: "会后将零散速记整理为可直接群发的会议纪要与行动清单。",
				steps:    []string{"读取工作区内的会议速记", "提炼「会议结论」要点", "逐条列出「行动项」、负责人和截止日期（缺失标注待确认）"},
				body:     "# 会议纪要助手\n\n读取用户指定的会议速记，输出结构化 Markdown：\n\n1. **会议结论**：按主题列出已达成一致的决定。\n2. **行动项**：逐条写明具体事项、负责人和截止日期；原文未明确的内容标注「待确认」，不要自行推断。",
				guide:    builtInSkillGuide(protocol.MeetingSkillSlug),
				smoke:    protocol.OptionalString(protocol.MeetingSmokeID),
			},
			{
				slug:     "ke-hu-chen-hui",
				name:     "客户晨会",
				summary:  "读取本地跟进表或飞书/钉钉办公表格与群消息，整理今日优先联系客户并输出待确认的晨会简报。",
				scenario: "每日早会前 5 分钟梳理重点客户进度、风险与今日跟进优先级，经员工确认后再写入文档或发群。",
				steps:    []string{"读取工作区本地跟进表，或按个人授权通过 lark-cli / dws 拉取飞书/钉钉客户表格与群聊进展", "按跟进截止日、阶段与商机优先级排序，单列今日到期与逾期风险客户", "先展示晨会简报草稿，写入办公文档或发送群消息前必须经员工明确确认"},
				body:     "# 客户晨会\n\n读取工作区中的客户跟进表或沟通记录，输出结构化中文晨会简报：\n\n1. **今日优先联系客户**：列出今日到期或高意向客户、当前阶段与建议话术。\n2. **风险与卡点提醒**：标出超期未跟进或等待内部配合的客户。\n3. **今日行动清单**：按负责人汇总可执行跟进动作。" + morningSourcesZH,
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
				slug:     protocol.DocumentDigestSkillSlug,
				name:     "资料摘要助手 / Document Digest",
				summary:  "整理本地材料的关键要点与待核实事项 / Extract key points and open questions from local documents.",
				scenario: "中英文项目资料速读与待核实项提取 / Fast bilingual document review.",
				steps:    []string{"读取指定本地文档 / Read selected workspace files", "整理关键要点 / Summarize confirmed facts", "列出待核实事项 / Flag items requiring verification"},
				body:     "# 资料摘要助手 / Document Digest\n\n读取用户指定的资料，按与输入一致的语言输出 Markdown：\n\n- **关键要点 / Key Points**：原文已确认的核心事实与结论。\n- **待核实事项 / Items to Verify**：缺失数据、冲突口径或未确认信息。\n\n不要编造原文未提及的数据 / Never fabricate facts.",
				guide:    builtInSkillGuide(protocol.DocumentDigestSkillSlug),
				smoke:    protocol.OptionalString(protocol.DocumentDigestSmokeID),
			},
			{
				slug:     protocol.MeetingSkillSlug,
				name:     "会议纪要助手 / Meeting Notes",
				summary:  "从会议速记提取结论、行动项、负责人与日期 / Extract decisions, action items, owners, and due dates.",
				scenario: "中英文会议速记整理 / Bilingual meeting minutes extraction.",
				steps:    []string{"读取会议速记 / Read meeting notes", "提取会议结论 / Extract decisions", "列出行动项与负责人 / List action items with owners and due dates"},
				body:     "# 会议纪要助手 / Meeting Notes\n\n读取用户指定的会议速记，按与输入一致的语言输出 Markdown：\n\n- **会议结论 / Decisions**\n- **行动项 / Action Items**：逐条记录负责人和截止日期，缺失处标「待确认 / TBD」。",
				guide:    builtInSkillGuide(protocol.MeetingSkillSlug),
				smoke:    protocol.OptionalString(protocol.MeetingSmokeID),
			},
			{
				slug:     "ke-hu-chen-hui",
				name:     "客户晨会 / Customer Morning Brief",
				summary:  "读取本地或飞书/钉钉客户跟进表并输出待确认晨会简报 / Read local or Feishu/DingTalk follow-ups and draft a confirmed morning brief.",
				scenario: "每日客户跟进晨会简报（含人工确认门禁） / Daily customer standup brief with human confirmation gate.",
				steps:    []string{"读取本地跟进表或授权的 lark-cli / dws 表格与群聊 / Read local files or authorized lark-cli / dws tables & chats", "按优先级排序并标出风险 / Rank urgent outreach and flag risks", "展示草稿并经员工确认后再写文档或发群 / Show draft and confirm before writing docs or sending group messages"},
				body:     "# 客户晨会 / Customer Morning Brief\n\n读取客户跟进表，输出今日优先联系客户、风险提醒与跟进建议（按输入语言输出中文或英文）。" + morningSourcesZH + morningSourcesEN,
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
		openaiYAML := skillpack.BuildOpenAIYAML(d.name, d.summary, "", nil)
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
