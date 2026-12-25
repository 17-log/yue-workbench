package management

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type skillVersion struct {
	Manifest, Archive, Signature []byte
}

func findPublished(db interface{ QueryRow(string, ...any) *sql.Row }, i Identity, id string) (skillVersion, error) {
	var v skillVersion
	err := db.QueryRow(`SELECT v.manifest,v.archive,v.signature FROM skill_versions v JOIN skills s ON v.skill=s.id WHERE v.id=$1 AND s.tenant=$2 AND s.archived=0 AND `+visibleDepartment(3)+` AND v.state='published'`, id, i.Tenant, i.Department).Scan(&v.Manifest, &v.Archive, &v.Signature)
	return v, err
}
func (s *Server) drafts(w http.ResponseWriter, r *http.Request, i Identity) error {
	rows, err := s.DB.Query(`SELECT s.name,s.slug,v.id,v.version,v.state,v.author,v.reason,COALESCE(u.id,''),length(v.archive)
FROM skill_versions v JOIN skills s ON v.skill=s.id LEFT JOIN skill_version_uploads u ON u.skill_version=v.id WHERE s.tenant=$1 AND (v.author=$2 OR ($3 AND v.state!='draft' AND ($4 OR `+visibleDepartment(5)+`)) OR ($6 AND v.state!='draft' AND `+managedDepartmentSkill(5)+`))
ORDER BY v.created DESC,v.rowid DESC LIMIT 100`, i.Tenant, i.Member, i.Review(), i.Admin(), i.Department, i.DeptAdmin())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []map[string]any
	var ids []string
	for rows.Next() {
		var name, slug, id, version, state, author, reason, upload string
		var archiveLength int64
		if err = rows.Scan(&name, &slug, &id, &version, &state, &author, &reason, &upload, &archiveLength); err != nil {
			return err
		}
		ids = append(ids, id)
		items = append(items, map[string]any{"display_name": name, "slug": slug, "skill_version_id": id, "version": version, "state": state, "mine": author == i.Member, "reason": reason, "uploaded": archiveLength > 0, "upload_id": nullable(upload)})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	meta, err := s.loadSkillEnrichment(r.Context(), i, ids)
	if err != nil {
		return err
	}
	for idx, id := range ids {
		e := meta[id]
		items[idx]["has_scripts"] = e.HasScripts
		items[idx]["risk_level"] = e.RiskLevel
		items[idx]["risk_findings"] = e.RiskFindings
	}
	list(w, items)
	return nil
}

func (s *Server) newDraft(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	var q struct {
		Name               string            `json:"display_name"`
		Slug               string            `json:"slug"`
		Summary            string            `json:"summary"`
		Version            string            `json:"version"`
		Body               string            `json:"skill_markdown"`
		Department         string            `json:"department_id"`
		Files              map[string]string `json:"files,omitempty"`
		PublishImmediately bool              `json:"publish_immediately,omitempty"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Name = strings.TrimSpace(q.Name)
	q.Summary = strings.TrimSpace(q.Summary)
	if q.Name == "" || q.Summary == "" || q.Slug == "" || q.Version == "" {
		return invalid
	}
	publish := q.PublishImmediately && s.Config.SelfHosted && i.Admin()
	if publish {
		if err := s.ensureSkillPipelineSchema(r.Context()); err != nil {
			return err
		}
	}
	return s.mutateOptionalIdem(w, r, i, q, http.StatusOK, func(tx *sql.Tx) (any, error) {
		if q.Department != "" {
			var found string
			if err := tx.QueryRow("SELECT id FROM departments WHERE id=$1 AND tenant=$2 AND ($3 OR id=$4)", q.Department, i.Tenant, i.Admin(), i.Department).Scan(&found); err != nil {
				return nil, err
			}
		}
		var skill, owner, department string
		var archived bool
		err := tx.QueryRow("SELECT id,author,department,archived FROM skills WHERE tenant=$1 AND slug=$2", i.Tenant, q.Slug).Scan(&skill, &owner, &department, &archived)
		if errors.Is(err, sql.ErrNoRows) {
			skill = uuid.NewString()
			if _, err = tx.Exec("INSERT INTO skills(id,tenant,author,slug,name,summary,department,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)", skill, i.Tenant, i.Member, q.Slug, q.Name, q.Summary, q.Department, time.Now().Unix()); err != nil {
				return nil, err
			}
			if q.Department != "" {
				if _, err = tx.Exec("INSERT INTO skill_department_grants(skill,department) VALUES($1,$2)", skill, q.Department); err != nil {
					return nil, err
				}
			}
		} else if err != nil {
			return nil, err
		} else if (owner != i.Member && !(s.Config.SelfHosted && i.Admin())) || department != q.Department || archived {
			return nil, notFound
		}
		var found string
		if e := tx.QueryRow("SELECT id FROM skill_versions WHERE skill=$1 AND version=$2", skill, q.Version).Scan(&found); e == nil {
			return nil, conflict
		} else if !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		q.Body = skillpack.InjectSkillMarker(q.Body, q.Slug, q.Version)
		var manifest, zipBytes []byte
		if len(q.Files) > 0 {
			if !s.Config.SelfHosted {
				return nil, fault{http.StatusUnprocessableEntity, "SKILL_ARCHIVE_INVALID", "归档与清单不匹配，或包含未批准的文件或权限"}
			}
			extra := make(map[string][]byte, len(q.Files))
			for k, v := range q.Files {
				extra[k] = []byte(v)
			}
			manifest, zipBytes, err = skillpack.BuildWithExtraFiles(i.Tenant, skill, q.Slug, q.Name, q.Summary, q.Version, q.Body, extra, skillpack.InspectOptions{AllowScripts: true})
		} else {
			manifest, zipBytes, err = skillpack.Build(i.Tenant, skill, q.Slug, q.Name, q.Summary, q.Version, q.Body)
		}
		if err != nil {
			return nil, fault{400, "SKILL_INVALID", "请检查技能名称、版本和 SKILL.md 元信息，name 须与英文标识一致"}
		}
		if err = s.inspectSkillArchive(r.Context(), manifest, zipBytes); err != nil {
			return nil, err
		}
		id := uuid.NewString()
		now := time.Now().Unix()
		if publish {
			signer, err := s.activeSigner(r.Context(), tx)
			if err != nil {
				return nil, err
			}
			signature, err := skillpack.Sign(r.Context(), manifest, signer)
			if err != nil {
				return nil, err
			}
			guide := skillpack.Guide{
				Example:      "请在 AI 客户端中调用 $" + q.Slug + " 执行任务。",
				SampleInput:  "按 SKILL.md 说明输入目标文件或业务指令。",
				Output:       q.Summary,
				Troubleshoot: "请确认当前工作区具备所需文件读取权限。",
			}
			if _, err = tx.Exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,signature,reviewer,published_at,created,content_scan,guide_json)
				VALUES($1,$2,$3,$4,'published',$5,$6,$7,$8,$9,$9,$10,$11)`,
				id, skill, i.Member, q.Version, manifest, zipBytes, signature, i.Member, now, skillScanPolicy, j(guide)); err != nil {
				return nil, err
			}
			if _, err = tx.Exec("UPDATE skills SET name=$1,summary=$2,updated_at=$3,record_version=record_version+1 WHERE id=$4", q.Name, q.Summary, now, skill); err != nil {
				return nil, err
			}
			if err := saveSkillPipelineMeta(r.Context(), tx, id, extractSkillPipelineMeta(manifest, zipBytes, "", nil, nil)); err != nil {
				return nil, err
			}
			return map[string]string{"skill_id": skill, "skill_version_id": id, "state": "published", "slug": q.Slug, "version": q.Version}, audit(tx, i, "skill.publish", id, q.Version)
		}
		if _, err = tx.Exec("INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,created,content_scan) VALUES($1,$2,$3,$4,'draft',$5,$6,$7,$8)", id, skill, i.Member, q.Version, manifest, zipBytes, now, skillScanPolicy); err != nil {
			return nil, err
		}
		return map[string]string{"skill_id": skill, "skill_version_id": id, "state": "draft"}, audit(tx, i, "skill.draft", id, q.Version)
	})
}
func (s *Server) skillTransition(action string) AuthHandler {
	return func(w http.ResponseWriter, r *http.Request, i Identity) error {
		if !i.SkillAuthor() || (action != "submit" && !i.Review() && !i.DeptAdmin()) {
			return denied
		}
		var q struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}
		if err := decode(w, r, &q); err != nil {
			return err
		}
		var expected int64
		if r.Header.Get("If-Match") != "" {
			var err error
			expected, err = matchVersion(r)
			if err != nil {
				return err
			}
		}
		if action == "submit" || action == "publish" {
			if err := s.ensureSkillPipelineSchema(r.Context()); err != nil {
				return err
			}
		}
		id := r.PathValue("id")
		return s.mutate(w, r, i, []any{q, expected}, func(tx *sql.Tx) (any, error) {
			var state, author, skillID, contentScan, changeNotes string
			var visible, deptManaged, archived bool
			var version int64
			var manifest, archive, signature []byte
			err := tx.QueryRow(`SELECT v.state,v.author,s.id,v.manifest,v.archive,v.signature,
				v.record_version,`+visibleDepartment(3)+`,`+managedDepartmentSkill(3)+`,s.archived,v.content_scan,v.change_notes FROM skill_versions v JOIN skills s ON s.id=v.skill
				WHERE v.id=$1 AND s.tenant=$2`, id, i.Tenant, i.Department).
				Scan(&state, &author, &skillID, &manifest, &archive, &signature, &version, &visible, &deptManaged, &archived, &contentScan, &changeNotes)
			if err != nil {
				return nil, err
			}
			if action == "submit" && author != i.Member {
				return nil, notFound
			}
			if action != "submit" && !i.Admin() {
				if i.DeptAdmin() {
					if !deptManaged {
						return nil, notFound
					}
				} else if !visible {
					return nil, notFound
				}
			}
			if (expected != 0 && version != expected) || archived || len(archive) == 0 {
				return nil, conflict
			}
			next := ""
			switch action {
			case "submit":
				if state == "draft" {
					next = "submitted"
				}
			case "review":
				if author == i.Member && !(s.Config.SelfHosted && i.Admin()) {
					return nil, denied
				}
				if state == "submitted" && (q.Decision == "approved" || q.Decision == "rejected") {
					next = q.Decision
				}
			case "publish":
				if author == i.Member && !(s.Config.SelfHosted && i.Admin()) {
					return nil, denied
				}
				if state == "approved" {
					next = "published"
				}
			case "revoke":
				if state == "published" {
					next = "revoked"
				}
			}
			if next == "" {
				return nil, conflict
			}
			if contentScan != skillScanPolicy && (next == "submitted" || next == "approved" || next == "published") {
				if err = scanSkillContent(r.Context(), "", []byte(changeNotes)); err != nil {
					return nil, err
				}
				if err = s.inspectSkillArchive(r.Context(), manifest, archive); err != nil {
					return nil, err
				}
				contentScan = skillScanPolicy
			}
			if next == "submitted" {
				archive, err = s.markSubmittedSkill(r.Context(), tx, id, manifest, archive)
				if err != nil {
					return nil, err
				}
			}
			if next == "approved" && !i.Admin() {
				risk := analyzeSkillArchiveRisk(archive)
				if risk.HasScripts || risk.RiskLevel == "high" {
					return nil, denied
				}
			}
			var published skillpack.Manifest
			if next == "published" {
				published, err = skillpack.InspectEntriesWithOptions(manifest, archive, skillpack.InspectOptions{AllowScripts: s.Config.SelfHosted || i.Admin()}, nil)
				if err != nil {
					return nil, conflict
				}
				signer, err := s.activeSigner(r.Context(), tx)
				if err != nil {
					return nil, err
				}
				signature, err = skillpack.Sign(r.Context(), manifest, signer)
				if err != nil {
					return nil, err
				}
			}
			if err = guideForTransition(tx, id, action, archive); err != nil {
				if s.Config.SelfHosted && errors.Is(err, missingSkillGuide) {
					var meta struct {
						Slug    string `json:"slug"`
						Summary string `json:"summary"`
					}
					_ = json.Unmarshal(manifest, &meta)
					fallback := skillpack.Guide{
						Example:      "请在 AI 客户端中调用 $" + meta.Slug + " 执行任务。",
						SampleInput:  "按 SKILL.md 说明输入目标文件或业务指令。",
						Output:       meta.Summary,
						Troubleshoot: "请确认当前工作区具备所需文件读取权限。",
					}
					if _, gErr := tx.Exec("UPDATE skill_versions SET guide_json=$1 WHERE id=$2", j(fallback), id); gErr != nil {
						return nil, gErr
					}
				} else {
					return nil, err
				}
			}
			now := time.Now().Unix()
			if _, err = tx.Exec(`UPDATE skill_versions SET state=$1,reason=$2,signature=$3,record_version=record_version+1,
				reviewer=CASE WHEN $4 THEN $5 ELSE reviewer END,published_at=CASE WHEN $6 THEN $7 ELSE published_at END,content_scan=$9 WHERE id=$8`,
				next, q.Reason, signature, action == "review", i.Member, next == "published", now, id, contentScan); err != nil {
				return nil, err
			}
			// Keep proposed metadata private until the reviewed version is signed.
			if next == "published" {
				var cached bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM skill_pipeline_meta WHERE skill_version=$1)", id).Scan(&cached); err != nil {
					return nil, err
				}
				if !cached {
					if err := saveSkillPipelineMeta(r.Context(), tx, id, extractSkillPipelineMeta(manifest, archive, "", nil, nil)); err != nil {
						return nil, err
					}
				}
				_, err = tx.Exec(`UPDATE skills SET name=$1,summary=$2,updated_at=$3,record_version=record_version+1 WHERE id=$4`,
					published.Name, published.Summary, now, skillID)
			} else {
				_, err = tx.Exec("UPDATE skills SET updated_at=$1,record_version=record_version+1 WHERE id=$2", now, skillID)
			}
			if err != nil {
				return nil, err
			}
			if next == "revoked" {
				if err = revokeDependentReleases(r.Context(), tx, i.Tenant, id); err != nil {
					return nil, err
				}
				rows, err := tx.Query(`SELECT member,id FROM devices WHERE tenant=$1 AND revoked=0 AND id IN (
					SELECT device FROM tasks WHERE tenant=$1 AND skill=$2 AND action IN ('install_skill','rollback_managed_state')
					AND status IN ('succeeded','running','leased','waiting_user')
					UNION SELECT o.device FROM device_inventory_skills o JOIN devices d ON d.id=o.device
					WHERE d.tenant=$1 AND o.observed_version=$2 AND o.present=1) ORDER BY id`, i.Tenant, id)
				if err != nil {
					return nil, err
				}
				var devices [][2]string
				for rows.Next() {
					var device [2]string
					if err = rows.Scan(&device[0], &device[1]); err != nil {
						rows.Close()
						return nil, err
					}
					devices = append(devices, device)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return nil, err
				}
				for _, device := range devices {
					if _, err = tx.Exec(`INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires)
						VALUES($1,$2,$3,$4,$5,'remove_managed_skill',$6,'queued',$7,$8)`,
						uuid.NewString(), i.Tenant, device[0], device[1], i.Member, id, now, now+86400); err != nil {
						return nil, err
					}
				}
			}
			return map[string]any{"state": next, "version": version + 1}, auditMutation(tx, w, i, "skill."+action, "skill_version", id, q.Reason, auditField("status", state, next))
		})
	}
}
func revokeDependentReleases(ctx context.Context, tx *sql.Tx, tenant, version string) error {
	rows, err := tx.QueryContext(ctx, "SELECT id,manifest FROM releases WHERE tenant=$1 AND state='approved'", tenant)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			return err
		}
		var manifest protocol.ReleaseManifest
		if err = json.Unmarshal(raw, &manifest); err != nil {
			return err
		}
		if slices.ContainsFunc(manifest.Skills, func(v protocol.ReleaseSkill) bool { return v.ID == version }) {
			ids = append(ids, id)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err = tx.Exec("UPDATE releases SET state='revoked' WHERE id=$1", id); err != nil {
			return err
		}
	}
	if len(ids) > 0 {
		return pauseRevokedReleases(tx, tenant)
	}
	return nil
}

func (s *Server) downloadSkill(w http.ResponseWriter, r *http.Request, i Identity) error {
	v, err := findPublished(s.DB, i, r.PathValue("id"))
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{"manifest": json.RawMessage(v.Manifest), "signature": json.RawMessage(v.Signature), "archive_base64": v.Archive})
	return nil
}
func (s *Server) activationCheck(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Version    string `json:"skill_version_id"`
		Digest     string `json:"archive_sha256"`
		Task       string `json:"task_id,omitempty"`
		Generation int    `json:"lease_generation,omitempty"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if (!s.Config.Demo && !s.Config.SelfHosted) || q.Task != "" {
		if !validUUID(q.Task) || q.Generation < 1 {
			return invalid
		}
		if _, _, err := s.permittedSkillTask(r.Context(), s.DB, i, q.Version, q.Task, q.Generation); err != nil {
			return err
		}
	}
	v, err := findPublished(s.DB, i, q.Version)
	if err != nil {
		return err
	}
	if protocol.SHA(v.Archive) != q.Digest {
		return conflict
	}
	respond(w, 200, map[string]bool{"allowed": true})
	return nil
}

func (s *Server) reviewContent(w http.ResponseWriter, r *http.Request, i Identity) error {
	var raw, archive []byte
	id := r.PathValue("id")
	err := s.DB.QueryRow(`SELECT v.manifest,v.archive FROM skill_versions v JOIN skills s ON s.id=v.skill
        WHERE v.id=$1 AND s.tenant=$2 AND (v.author=$3 OR ($4 AND v.state!='draft' AND ($5 OR `+visibleDepartment(6)+`)) OR ($7 AND v.state!='draft' AND `+managedDepartmentSkill(6)+`))`, id, i.Tenant, i.Member, i.Review(), i.Admin(), i.Department, i.DeptAdmin()).Scan(&raw, &archive)
	if err != nil {
		return err
	}
	meta := extractSkillPipelineMeta(raw, archive, "", nil, nil)
	if !slices.Contains(meta.Files, "SKILL.md") {
		return notFound
	}
	respond(w, 200, map[string]any{"manifest": json.RawMessage(raw), "skill_markdown": skillpack.StripSkillMarker(meta.SkillMD), "files": meta.Files,
		"has_scripts": meta.HasScripts, "risk_level": meta.RiskLevel, "risk_findings": meta.RiskFindings})
	return nil
}

func (s *Server) skillVersions(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	var exists string
	if err := s.DB.QueryRow("SELECT s.id FROM skills s WHERE s.id=$1 AND s.tenant=$2 AND s.archived=0 AND "+visibleDepartment(3), id, i.Tenant, i.Department).Scan(&exists); err != nil {
		return err
	}
	return s.queryList(w, `SELECT id AS skill_version_id,version,created FROM skill_versions WHERE skill=$1 AND state='published' ORDER BY created DESC,rowid DESC LIMIT 20`, id)
}

func (s *Server) deviceInstallations(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	var observed string
	if err := s.DB.QueryRow("SELECT id FROM devices WHERE id=$1 AND tenant=$2 AND (member=$3 OR $4)", id, i.Tenant, i.Member, i.Admin()).Scan(&observed); err != nil {
		return err
	}
	var hasInventory bool
	if err := s.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM device_inventory_state WHERE device=$1)", id).Scan(&hasInventory); err != nil {
		return err
	}
	if hasInventory {
		return s.queryList(w, `SELECT o.skill AS skill_id,o.observed_version AS skill_version_id,v.version,o.digest AS observed_digest,
			CASE WHEN o.present=0 THEN 'observation_missing' WHEN v.state='revoked' THEN 'revocation_pending' ELSE 'activated' END AS state,
			CASE WHEN e.confirmed_at IS NOT NULL THEN 'yes' WHEN o.present=1 AND v.state='published' THEN o.host_discovered ELSE 'unknown' END AS host_discovered,
			CASE WHEN o.present=1 AND v.state='published' THEN o.smoke_verified ELSE 'unknown' END AS smoke_verified,
			CASE WHEN e.confirmed_at IS NOT NULL THEN 'manual_evidence' WHEN o.present=1 AND v.state='published' THEN o.evidence_type ELSE 'none' END AS evidence_type,
			CASE WHEN e.confirmed_at IS NOT NULL THEN e.confirmed_at WHEN o.present=1 AND v.state='published' THEN NULLIF(o.verified_at,'') END AS verified_at,
			e.member AS evidence_member_id,CASE WHEN e.member IS NOT NULL THEN m.name END AS evidence_member_name,
			CASE WHEN d.member=$3 AND e.confirmed_at IS NULL AND `+discoveryCanConfirm+` AND `+visibleToDepartment("m.department")+` THEN 1 ELSE 0 END AS can_confirm_discovery,
			o.observed_at AS created`+discoveryInventory+`
			LEFT JOIN manual_skill_discovery e ON `+discoveryBasisMatches+` AND `+discoveryCanConfirm+` AND `+visibleToDepartment("m.department")+`
			WHERE o.device=$1 AND d.tenant=$2 ORDER BY o.present DESC,o.observed_at DESC,o.skill LIMIT 100`, id, i.Tenant, i.Member, time.Now().Unix())
	}
	return s.queryList(w, `
WITH confirmed AS (
 SELECT v.skill AS skill_id,v.id AS skill_version_id,v.version,t.action,v.state AS release_state,
       e.created, ROW_NUMBER() OVER(PARTITION BY v.skill ORDER BY e.created DESC,e.rowid DESC) AS newest
 FROM tasks t JOIN task_events e ON e.task=t.id AND e.generation=t.generation
 JOIN skill_versions v ON v.id=t.skill
 WHERE t.device=$1 AND t.tenant=$2 AND t.status='succeeded' AND e.state='succeeded'
    AND t.action IN ('install_skill','rollback_managed_state','remove_managed_skill')
 AND (t.action!='remove_managed_skill' OR v.id=(
    SELECT prev.skill FROM tasks prev JOIN task_events pe ON pe.task=prev.id AND pe.generation=prev.generation
    JOIN skill_versions pv ON pv.id=prev.skill
    WHERE prev.device=t.device AND prev.tenant=t.tenant AND pv.skill=v.skill AND pe.state='succeeded'
    AND prev.status='succeeded' AND prev.action IN ('install_skill','rollback_managed_state')
    AND (pe.created<e.created OR pe.created=e.created AND pe.rowid<e.rowid)
    ORDER BY pe.created DESC,pe.rowid DESC LIMIT 1))
)
SELECT skill_id,skill_version_id,version,
 CASE WHEN action='remove_managed_skill' THEN 'disabled' WHEN release_state='revoked' THEN 'revocation_pending' ELSE 'activated' END AS state,
 created FROM confirmed WHERE newest=1 ORDER BY created DESC LIMIT 100`, id, i.Tenant)
}

func (s *Server) inspectSkillArchive(ctx context.Context, manifest, archive []byte) error {
	if !s.Config.SelfHosted {
		return inspectSkillForPublication(ctx, manifest, archive)
	}
	return inspectSkillForPublicationWithOptions(ctx, manifest, archive, skillpack.InspectOptions{AllowScripts: true})
}

func (s *Server) downloadSkillBundleZip(w http.ResponseWriter, r *http.Request, i Identity) error {
	rec, err := s.findSkillArchiveForMember(r.Context(), i, r.PathValue("id"), false)
	if err != nil {
		return err
	}
	return writeSkillBundleZipResponse(w, rec.Slug, rec.Version, rec.Archive, rec.Signature)
}

func (s *Server) skillReadme(w http.ResponseWriter, r *http.Request, i Identity) error {
	rec, err := s.findSkillArchiveForMember(r.Context(), i, r.PathValue("id"), false)
	if err != nil {
		return err
	}
	meta, err := s.loadSkillEnrichment(r.Context(), i, []string{rec.VersionID})
	if err != nil {
		return err
	}
	e := meta[rec.VersionID]
	e.SkillMD = skillpack.StripSkillMarker(e.SkillMD)
	respond(w, http.StatusOK, map[string]any{
		"risk_level": e.RiskLevel, "risk_findings": e.RiskFindings, "category": e.Category, "tags": e.Tags,
		"forked_from_skill_id": e.ForkedFromSkillID, "forked_from_slug": e.ForkedFromSlug, "source_repo_url": e.SourceRepoURL,
		"id":             rec.VersionID,
		"skill_id":       rec.SkillID,
		"slug":           rec.Slug,
		"name":           rec.Name,
		"summary":        rec.Summary,
		"version":        rec.Version,
		"sha256":         protocol.SHA(rec.Archive),
		"files":          e.Files,
		"has_scripts":    e.HasScripts,
		"skill_md":       e.SkillMD,
		"skill_markdown": e.SkillMD,
		"download_url":   "/api/v1/skills/" + rec.VersionID + "/bundle.zip",
		"updated_at":     at(rec.UpdatedAt),
	})
	return nil
}

func (s *Server) createCatalogVersionEntry(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.Config.SelfHosted {
		return s.createCatalogVersion(w, r, i)
	}
	if !i.SkillAuthor() {
		return denied
	}
	var q struct {
		Manifest json.RawMessage `json:"manifest"`
		Notes    string          `json:"change_notes"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	skillID := r.PathValue("id")
	manifest, err := skillpack.ParseManifestWithOptions(q.Manifest, skillpack.InspectOptions{AllowScripts: true})
	if err != nil || !bounded(q.Notes, 4000) || manifest.Tenant != i.Tenant || manifest.Skill != skillID {
		return fault{422, "SKILL_MANIFEST_INVALID", "请上传与企业、技能和适配器匹配的合规清单"}
	}
	if err = scanSkillContent(r.Context(), "", q.Manifest); err != nil {
		return err
	}
	if err = scanSkillContent(r.Context(), "", []byte(q.Notes)); err != nil {
		return err
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		skill, err := readCatalogSkill(r.Context(), tx, i, skillID)
		if err != nil {
			return nil, err
		}
		if skill.Author != i.Member && !i.Admin() {
			return nil, notFound
		}
		if skill.Archived || manifest.Slug != skill.Slug || manifest.Name != skill.Name || manifest.Summary != skill.Summary {
			return nil, conflict
		}
		now := time.Now()
		id := uuid.NewString()
		res, err := tx.Exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,created,change_notes)
			VALUES($1,$2,$3,$4,'draft',$5,$6,$7,$8) ON CONFLICT DO NOTHING`, id, skill.ID, i.Member, manifest.Version, []byte(q.Manifest), []byte{}, now.Unix(), q.Notes)
		if err != nil {
			return nil, err
		}
		if count, _ := res.RowsAffected(); count != 1 {
			return nil, conflict
		}
		upload := skillUpload{id: uuid.NewString(), tenant: i.Tenant, member: i.Member, version: id, digest: manifest.Digest,
			size: manifest.Size, expires: now.Add(15 * time.Minute).Unix()}
		if _, err = tx.Exec(`INSERT INTO skill_version_uploads(id,tenant,member,skill_version,digest,size_bytes,expires)
			VALUES($1,$2,$3,$4,$5,$6,$7)`, upload.id, upload.tenant, upload.member, upload.version, upload.digest, upload.size, upload.expires); err != nil {
			return nil, err
		}
		v, err := readCatalogVersion(r.Context(), tx, i, id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"skill_version": v, "upload": s.skillUploadSession(upload)}, audit(tx, i, "skill.archive.prepare", id, manifest.Digest)
	})
}

func (s *Server) putSkillArchiveEntry(w http.ResponseWriter, r *http.Request) error {
	if !s.Config.SelfHosted {
		return s.putSkillArchive(w, r)
	}
	ctx := r.Context()
	tenant, id := r.PathValue("tenant"), r.PathValue("id")
	if !validUUID(tenant) || !validUUID(id) {
		return notFound
	}
	u, err := readSkillUpload(ctx, s.DB, tenant, id)
	if err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("signature"))
	if err != nil || u.expires <= time.Now().Unix() || !s.verifyURL(s.skillUploadSignature(u), signature) {
		return denied
	}
	if u.status != "draft" || u.uploaded != 0 {
		return conflict
	}
	if err = skillUploaderActive(ctx, s.DB, u); err != nil {
		return err
	}
	if r.ContentLength >= 0 && r.ContentLength != u.size {
		return invalid
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Minute))
	file, err := artifactstore.Stage(filepath.Join(s.artifactDir, ".incoming-skills"), http.MaxBytesReader(w, r.Body, u.size+1), u.size, u.digest)
	if errors.Is(err, artifactstore.ErrIntegrity) {
		return fault{422, "SKILL_ARCHIVE_DIGEST", "上传内容与清单的摘要或大小不符"}
	}
	if err != nil {
		return err
	}
	defer file.Discard()
	data, err := io.ReadAll(io.LimitReader(file, skillpack.MaxArchive+1))
	if err != nil {
		return err
	}
	var manifest []byte
	if err = s.DB.QueryRowContext(ctx, "SELECT manifest FROM skill_versions WHERE id=$1", u.version).Scan(&manifest); err != nil {
		return err
	}
	scanErr := s.inspectSkillArchive(ctx, manifest, data)
	if scanErr != nil && !errors.Is(scanErr, skillSecretDetected) {
		return scanErr
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(ctx, tx, "tenant", tenant); err != nil {
		return err
	}
	current, err := readSkillUpload(ctx, tx, tenant, id)
	if err != nil {
		return err
	}
	if current.expires != u.expires || current.expires <= time.Now().Unix() || current.status != "draft" || current.uploaded != 0 {
		return conflict
	}
	if err = skillUploaderActive(ctx, tx, current); err != nil {
		return err
	}
	if errors.Is(scanErr, skillSecretDetected) {
		if _, err = tx.Exec(`UPDATE skill_versions SET state='rejected',reason=$1,record_version=record_version+1 WHERE id=$2`, skillSecretDetected.message, u.version); err != nil {
			return err
		}
		if err = auditMutation(tx, w, Identity{Tenant: tenant, Member: u.member}, "skill.archive.rejected", "skill_version", u.version, skillSecretDetected.code,
			auditField("status", "draft", "rejected")); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return scanErr
	}
	if _, err = tx.Exec("UPDATE skill_versions SET archive=$1,content_scan=$2,record_version=record_version+1 WHERE id=$3", data, skillScanPolicy, u.version); err != nil {
		return err
	}
	if err = audit(tx, Identity{Tenant: tenant, Member: u.member}, "skill.archive.verify", u.version, u.digest); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
