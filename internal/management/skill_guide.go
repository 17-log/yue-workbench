package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

var missingSkillGuide = fault{422, "SKILL_GUIDE_REQUIRED", "请在 SKILL.md 的 metadata 填写使用示例、输入样例、预期产物和常见失败处理"}

func builtInSkillGuide(slug string) *skillpack.Guide {
	switch slug {
	case protocol.MeetingSkillSlug:
		return &skillpack.Guide{
			Example:      "请使用 $yue-meeting-notes 读取会议速记.md，将会议结论和行动项写入纪要.md，写明负责人和截止日期。",
			SampleInput:  "例会决定周五发布试用版。李明周四 17:00 前完成交付检查，王琳核对培训名单，截止日期待确认。",
			Output:       "纪要.md 包含「会议结论」和「行动项」。每条行动项保留原文中的负责人及日期，缺失处写“待确认”。",
			Troubleshoot: "读不到输入时，确认速记位于当前 Codex 工作区并授权读取。负责人或日期缺失时用“待确认”，避免推断。",
		}
	case protocol.DocumentDigestSkillSlug:
		return &skillpack.Guide{
			Example:      "请使用 $yue-document-digest 读取工作区里的项目资料.md，把关键要点和待核实事项写入资料摘要.md。",
			SampleInput:  "项目计划下月启动试用。现有三个候选部门，参与人数待核实；测试数据来自合成样本。",
			Output:       "资料摘要.md 包含「关键要点」和「待核实事项」，区分已给出的事实与缺少证据的说法。",
			Troubleshoot: "输入路径错误时先在工作区确认文件名。遇到缺页、来源不明或冲突数据时，列入待核实事项。",
		}
	}
	return nil
}

type publicSkillActivity struct {
	ID, Slug, Guide, Semver string
	BuiltIn                 bool
}

func visibleSkillVersion(db queryer, i Identity, id string) (publicSkillActivity, error) {
	var skill publicSkillActivity
	err := db.QueryRow(`SELECT s.id,s.slug,v.guide_json,v.version,m.role='system' FROM skill_versions v
		JOIN skills s ON s.id=v.skill JOIN members m ON m.id=v.author
		WHERE v.id=$1 AND s.tenant=$2 AND s.archived=0 AND `+visibleDepartment(3)+` AND v.state='published'`,
		id, i.Tenant, i.Department).Scan(&skill.ID, &skill.Slug, &skill.Guide, &skill.Semver, &skill.BuiltIn)
	return skill, err
}

func (s publicSkillActivity) usageGuide() (*skillpack.Guide, error) {
	if s.Guide != "" {
		var guide skillpack.Guide
		err := json.Unmarshal([]byte(s.Guide), &guide)
		return &guide, err
	}
	// The pre-migration copies of these two system-authored versions remain signed.
	if s.BuiltIn && s.Semver == "1.0.0" {
		return builtInSkillGuide(s.Slug), nil
	}
	return nil, nil
}

func (s *Server) skillGuide(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	if !validUUID(id) {
		return invalid
	}
	skill, err := visibleSkillVersion(s.DB, i, id)
	if err != nil {
		return err
	}
	guide, err := skill.usageGuide()
	if err != nil {
		return err
	}
	result := map[string]any{"skill_version_id": id, "guide": guide}
	if skill.Slug == protocol.DocumentDigestSkillSlug {
		err := approvedSampleSkill(r.Context(), s.DB, i, id, protocol.DocumentDigestSkillSlug)
		if err == nil {
			result["document_sample_available"] = true
		} else if !errors.Is(err, sampleSkillDenied) {
			return err
		}
	}
	respond(w, 200, result)
	return nil
}

func guideForTransition(tx *sql.Tx, id, action string, archive []byte) error {
	if action != "submit" && action != "publish" {
		return nil
	}
	// Legacy archives may carry metadata.yue_* guide fields; read them when
	// present, otherwise never block publication with SKILL_GUIDE_REQUIRED.
	guide, err := skillpack.ReadGuide(archive)
	if err == nil {
		_, err = tx.Exec("UPDATE skill_versions SET guide_json=$1 WHERE id=$2", j(guide), id)
		return err
	}
	if !errors.Is(err, skillpack.ErrGuide) {
		return err
	}
	// Keep existing DB guide_json if already populated, or synthesize a clean
	// default guide from manifest metadata so SKILL.md stays free of yue_* keys.
	var existing string
	var manifestRaw []byte
	if qErr := tx.QueryRow("SELECT guide_json, manifest FROM skill_versions WHERE id=$1", id).Scan(&existing, &manifestRaw); qErr != nil {
		return qErr
	}
	if existing != "" {
		return nil
	}
	var meta struct {
		Slug    string `json:"slug"`
		Name    string `json:"display_name"`
		Summary string `json:"summary"`
	}
	_ = json.Unmarshal(manifestRaw, &meta)
	title := meta.Name
	if title == "" {
		title = meta.Slug
	}
	fallback := skillpack.Guide{
		Example:      "用「" + title + "」这个技能执行当前任务。",
		SampleInput:  "按 SKILL.md 说明提供输入文件或需求描述。",
		Output:       meta.Summary,
		Troubleshoot: "请确认所需文件已放在当前工作区目录中。",
	}
	_, err = tx.Exec("UPDATE skill_versions SET guide_json=$1 WHERE id=$2", j(fallback), id)
	return err
}
