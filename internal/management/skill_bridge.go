package management

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/internal/database"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
	"github.com/google/uuid"
)

const uninstallVerified = "uninstall_verified"

var migratedSkillPipelineDBs sync.Map
var skillPipelineMigrationMu sync.Mutex

func (s *Server) ensureSkillPipelineSchema(ctx context.Context) error {
	if s.DB == nil {
		return nil
	}
	if _, ok := migratedSkillPipelineDBs.Load(s.DB); ok {
		return nil
	}
	skillPipelineMigrationMu.Lock()
	defer skillPipelineMigrationMu.Unlock()
	if _, ok := migratedSkillPipelineDBs.Load(s.DB); ok {
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.dialect.Lock(ctx, tx, "schema", "skill_pipeline_meta"); err != nil {
		return err
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS skill_pipeline_meta (
			skill_version TEXT PRIMARY KEY,
			archive_sha256 TEXT NOT NULL DEFAULT '',
			files_json TEXT NOT NULL DEFAULT '[]',
			has_scripts INTEGER NOT NULL DEFAULT 0,
			risk_level TEXT NOT NULL DEFAULT 'low',
			risk_findings_json TEXT NOT NULL DEFAULT '[]',
			forked_from_skill_id TEXT NOT NULL DEFAULT '',
			forked_from_slug TEXT NOT NULL DEFAULT '',
			source_repo_url TEXT NOT NULL DEFAULT '',
			has_openai_yaml INTEGER NOT NULL DEFAULT 0,
			skill_md TEXT NOT NULL DEFAULT '',
			scenario TEXT NOT NULL DEFAULT '',
			steps_json TEXT NOT NULL DEFAULT '[]',
			required_connectors_json TEXT NOT NULL DEFAULT '[]',
			target_clients_json TEXT NOT NULL DEFAULT '[]',
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS tenant_skill_policies (
			tenant TEXT PRIMARY KEY,
			allow_member_direct_publish INTEGER NOT NULL DEFAULT 1,
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS member_skill_installs (
			tenant TEXT NOT NULL,
			member TEXT NOT NULL,
			skill TEXT NOT NULL,
			skill_version TEXT NOT NULL,
			slug TEXT NOT NULL,
			target TEXT NOT NULL DEFAULT '',
			installed INTEGER NOT NULL DEFAULT 1,
			updated_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY(tenant, member, skill)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_member_skill_installs_lookup ON member_skill_installs(tenant, member, installed)`,
		`CREATE INDEX IF NOT EXISTS idx_member_skill_installs_skill ON member_skill_installs(tenant, skill, installed)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if err := migrateSkillRiskColumns(ctx, tx, s.dialect); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	migratedSkillPipelineDBs.Store(s.DB, true)
	return nil
}

func migrateSkillRiskColumns(ctx context.Context, tx *sql.Tx, dialect database.Dialect) error {
	present := map[string]bool{}
	if dialect == database.PostgreSQL {
		var hasRisk bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='skill_pipeline_meta' AND column_name='risk_level')`).Scan(&hasRisk); err != nil {
			return err
		}
		present["risk_level"] = hasRisk
	} else {
		rows, err := tx.QueryContext(ctx, "PRAGMA table_info(skill_pipeline_meta)")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			var cid, typ, required, def, pk any
			if err := rows.Scan(&cid, &name, &typ, &required, &def, &pk); err != nil {
				return err
			}
			present[name] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, column := range []string{
		"risk_level TEXT NOT NULL DEFAULT 'low'",
		"risk_findings_json TEXT NOT NULL DEFAULT '[]'",
		"forked_from_skill_id TEXT NOT NULL DEFAULT ''",
		"forked_from_slug TEXT NOT NULL DEFAULT ''",
		"source_repo_url TEXT NOT NULL DEFAULT ''",
	} {
		name, _, _ := strings.Cut(column, " ")
		stmt := "ALTER TABLE skill_pipeline_meta ADD COLUMN "
		if dialect == database.PostgreSQL {
			stmt += "IF NOT EXISTS "
		} else if present[name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, stmt+column); err != nil {
			return err
		}
	}
	if present["risk_level"] {
		return nil
	}

	// An upgraded cache must not classify every previously published skill as low.
	rows, err := tx.QueryContext(ctx, "SELECT skill_version FROM skill_pipeline_meta")
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		var archive []byte
		err := tx.QueryRowContext(ctx, "SELECT archive FROM skill_versions WHERE id=$1", id).Scan(&archive)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		r := analyzeSkillArchiveRisk(archive)
		if _, err := tx.ExecContext(ctx, `UPDATE skill_pipeline_meta SET has_scripts=CASE WHEN $1 THEN 1 ELSE 0 END,
			risk_level=$2,risk_findings_json=$3 WHERE skill_version=$4`, r.HasScripts, r.RiskLevel, j(r.RiskFindings), id); err != nil {
			return err
		}
	}
	return nil
}

type skillProvenance struct {
	ForkedFromSkillID string `json:"forked_from_skill_id,omitempty"`
	ForkedFromSlug    string `json:"forked_from_slug,omitempty"`
	SourceRepoURL     string `json:"source_repo_url,omitempty"`
}

type skillPipelineMeta struct {
	SkillRiskReport
	skillProvenance
	ArchiveSHA256      string   `json:"archive_sha256"`
	Files              []string `json:"files"`
	HasOpenAIYAML      bool     `json:"has_openai_yaml"`
	SkillMD            string   `json:"skill_md"`
	Scenario           string   `json:"scenario"`
	StepsPreview       []string `json:"steps_preview"`
	RequiredConnectors []string `json:"required_connectors"`
	TargetClients      []string `json:"target_clients"`
}

func extractSkillPipelineMeta(manifestRaw, archive []byte, scenario string, steps, requiredConnectors []string) skillPipelineMeta {
	report := analyzeSkillArchiveRisk(archive)
	meta := skillPipelineMeta{
		SkillRiskReport:    report,
		ArchiveSHA256:      protocol.SHA(archive),
		Files:              []string{},
		Scenario:           strings.TrimSpace(scenario),
		StepsPreview:       compactStringList(steps, 6),
		RequiredConnectors: compactStringList(requiredConnectors, 16),
		TargetClients:      slices.Clone(skillpack.StandardClientTargets),
	}
	if len(manifestRaw) > 0 {
		var m skillpack.Manifest
		if json.Unmarshal(manifestRaw, &m) == nil && len(m.Targets) > 0 {
			meta.TargetClients = skillpack.ClientsFromTargets(m.Targets)
		}
	}
	if len(archive) > 0 {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err == nil {
			files := make([]string, 0, len(zr.File))
			for _, f := range zr.File {
				if f.FileInfo().IsDir() {
					continue
				}
				name := strings.TrimPrefix(path.Clean(strings.ReplaceAll(f.Name, "\\", "/")), "./")
				files = append(files, name)
				switch name {
				case "SKILL.md":
					if rc, oErr := f.Open(); oErr == nil {
						raw, _ := io.ReadAll(io.LimitReader(rc, 128<<10))
						rc.Close()
						meta.SkillMD = string(raw)
					}
				case skillpack.OpenAIYAMLPath:
					meta.HasOpenAIYAML = true
					if len(meta.RequiredConnectors) == 0 {
						if rc, oErr := f.Open(); oErr == nil {
							raw, _ := io.ReadAll(io.LimitReader(rc, 32<<10))
							rc.Close()
							if doc, pErr := skillpack.ParseOpenAIYAML(raw); pErr == nil && doc.Dependencies != nil {
								deps := make([]string, 0, len(doc.Dependencies.Tools))
								for _, t := range doc.Dependencies.Tools {
									if strings.TrimSpace(t.Value) != "" {
										deps = append(deps, strings.TrimSpace(t.Value))
									}
								}
								meta.RequiredConnectors = compactStringList(deps, 16)
							}
						}
					}
				}
			}
			slices.Sort(files)
			meta.Files = files
		}
	}
	if len(meta.StepsPreview) == 0 && meta.SkillMD != "" {
		meta.StepsPreview = extractStepsPreviewFromMarkdown(meta.SkillMD, 5)
	}
	if meta.Scenario == "" && meta.SkillMD != "" {
		if fm, _, hasFM, err := skillpack.ParseSkillMarkdown([]byte(meta.SkillMD)); err == nil && hasFM && fm.Description != "" {
			meta.Scenario = fm.Description
		}
	}
	return meta
}

func extractStepsPreviewFromMarkdown(md string, limit int) []string {
	_, body, _, err := skillpack.ParseSkillMarkdown([]byte(md))
	if err != nil {
		body = md
	}
	var steps []string
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "```") {
			continue
		}
		// Prefer numbered or bulleted steps.
		cleaned := ""
		switch {
		case strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* "):
			cleaned = strings.TrimSpace(line[2:])
		case len(line) >= 3 && line[0] >= '1' && line[0] <= '9' && (line[1] == '.' || line[1] == ')'):
			cleaned = strings.TrimSpace(line[2:])
		case len(line) >= 4 && line[0] >= '1' && line[0] <= '9' && strings.HasPrefix(line[1:], "、"):
			cleaned = strings.TrimSpace(strings.TrimPrefix(line[1:], "、"))
		case len(line) >= 4 && line[0] >= '1' && line[0] <= '9' && line[1] >= '0' && line[1] <= '9' && (line[2] == '.' || line[2] == ')'):
			cleaned = strings.TrimSpace(line[3:])
		}
		if cleaned != "" {
			cleaned = strings.ReplaceAll(cleaned, "**", "")
			cleaned = strings.TrimSpace(cleaned)
			if cleaned != "" {
				steps = append(steps, cleaned)
				if len(steps) >= limit {
					break
				}
			}
		}
	}
	return steps
}

func compactStringList(in []string, max int) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		v := strings.TrimSpace(item)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

func extractEd25519Signature(sigRaw []byte) string {
	if len(sigRaw) == 0 {
		return ""
	}
	var env struct {
		Signature string `json:"signature_base64"`
	}
	if json.Unmarshal(sigRaw, &env) != nil {
		return ""
	}
	return strings.TrimSpace(env.Signature)
}

func extractEd25519KeyID(sigRaw []byte) string {
	var env struct {
		KeyID string `json:"key_id"`
	}
	if json.Unmarshal(sigRaw, &env) != nil {
		return ""
	}
	return strings.TrimSpace(env.KeyID)
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveSkillPipelineMeta(ctx context.Context, exec sqlExecer, versionID string, meta skillPipelineMeta) error {
	now := time.Now().Unix()
	hasScripts := 0
	if meta.HasScripts {
		hasScripts = 1
	}
	hasOpenAI := 0
	if meta.HasOpenAIYAML {
		hasOpenAI = 1
	}
	if meta.RiskFindings == nil {
		meta.RiskFindings = []SkillRiskFinding{}
	}
	_, err := exec.ExecContext(ctx, `
		INSERT INTO skill_pipeline_meta(
			skill_version, archive_sha256, files_json, has_scripts, has_openai_yaml,
			skill_md, scenario, steps_json, required_connectors_json, target_clients_json, updated_at,
			risk_level,risk_findings_json,forked_from_skill_id,forked_from_slug,source_repo_url
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		ON CONFLICT(skill_version) DO UPDATE SET
			archive_sha256=excluded.archive_sha256,
			files_json=excluded.files_json,
			has_scripts=excluded.has_scripts,
			risk_level=excluded.risk_level,
			risk_findings_json=excluded.risk_findings_json,
			forked_from_skill_id=excluded.forked_from_skill_id,
			forked_from_slug=excluded.forked_from_slug,
			source_repo_url=excluded.source_repo_url,
			has_openai_yaml=excluded.has_openai_yaml,
			skill_md=excluded.skill_md,
			scenario=excluded.scenario,
			steps_json=excluded.steps_json,
			required_connectors_json=excluded.required_connectors_json,
			target_clients_json=excluded.target_clients_json,
			updated_at=excluded.updated_at`,
		versionID, meta.ArchiveSHA256, j(nonNilSlice(meta.Files)), hasScripts, hasOpenAI,
		meta.SkillMD, meta.Scenario, j(nonNilSlice(meta.StepsPreview)),
		j(nonNilSlice(meta.RequiredConnectors)), j(nonNilSlice(meta.TargetClients)), now, meta.RiskLevel, j(meta.RiskFindings), meta.ForkedFromSkillID, meta.ForkedFromSlug, meta.SourceRepoURL)
	return err
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func decodeStringSliceJSON(raw string, fallback []string) []string {
	var out []string
	if raw == "" || json.Unmarshal([]byte(raw), &out) != nil || out == nil {
		if fallback != nil {
			return fallback
		}
		return []string{}
	}
	return out
}

// Counters allow tests to verify that conditional reads skip both expensive paths.
var skillEnrichmentCalls, skillArchiveReads atomic.Int64

func (s *Server) hydrateSkillPipelineMeta(ctx context.Context, versionID string) (skillPipelineMeta, error) {
	skillArchiveReads.Add(1)
	var manifestRaw, archive []byte
	var scenario, steps, connectors string
	var provenance skillProvenance
	err := s.DB.QueryRowContext(ctx, `SELECT v.manifest,v.archive,COALESCE(pm.scenario,''),COALESCE(pm.steps_json,''),
		COALESCE(pm.required_connectors_json,''),COALESCE(pm.forked_from_skill_id,''),COALESCE(pm.forked_from_slug,''),COALESCE(pm.source_repo_url,'')
		FROM skill_versions v LEFT JOIN skill_pipeline_meta pm ON pm.skill_version=v.id WHERE v.id=$1`, versionID).
		Scan(&manifestRaw, &archive, &scenario, &steps, &connectors, &provenance.ForkedFromSkillID, &provenance.ForkedFromSlug, &provenance.SourceRepoURL)
	if err != nil {
		return skillPipelineMeta{}, err
	}
	meta := extractSkillPipelineMeta(manifestRaw, archive, scenario, decodeStringSliceJSON(steps, nil), decodeStringSliceJSON(connectors, nil))
	meta.skillProvenance = provenance
	if len(archive) == 0 {
		return meta, nil
	}
	return meta, saveSkillPipelineMeta(ctx, s.DB, versionID, meta)
}

// tenantAllowsMemberDirectPublish returns whether ordinary team members can
// publish skills directly (default true in SelfHosted/community mode).
func (s *Server) tenantAllowsMemberDirectPublish(ctx context.Context, db queryer, tenant string) bool {
	var allow int
	err := db.QueryRowContext(ctx, `SELECT allow_member_direct_publish FROM tenant_skill_policies WHERE tenant=$1`, tenant).Scan(&allow)
	if errors.Is(err, sql.ErrNoRows) {
		return s.Config.SelfHosted
	}
	if err != nil {
		return false
	}
	return allow != 0
}

func (s *Server) getTenantSkillPolicy(w http.ResponseWriter, r *http.Request, i Identity) error {
	if err := s.ensureSkillPipelineSchema(r.Context()); err != nil {
		return err
	}
	allow := s.tenantAllowsMemberDirectPublish(r.Context(), s.DB, i.Tenant)
	respond(w, http.StatusOK, map[string]any{
		"allow_member_direct_publish": allow,
	})
	return nil
}

func (s *Server) updateTenantSkillPolicy(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	if err := s.ensureSkillPipelineSchema(r.Context()); err != nil {
		return err
	}
	var input struct {
		AllowMemberDirectPublish *bool  `json:"allow_member_direct_publish"`
		Reason                   string `json:"reason"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	if input.AllowMemberDirectPublish == nil {
		return invalid
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "管理员调整技能直发策略"
	}
	if !bounded(reason, 500) {
		return invalid
	}
	input.Reason = reason
	allowVal := 0
	if *input.AllowMemberDirectPublish {
		allowVal = 1
	}
	return s.mutateOptionalIdem(w, r, i, input, http.StatusOK, func(tx *sql.Tx) (any, error) {
		prev := s.tenantAllowsMemberDirectPublish(r.Context(), tx, i.Tenant)
		now := time.Now().Unix()
		if _, err := tx.ExecContext(r.Context(), `
			INSERT INTO tenant_skill_policies(tenant, allow_member_direct_publish, updated_at)
			VALUES($1, $2, $3)
			ON CONFLICT(tenant) DO UPDATE SET allow_member_direct_publish=excluded.allow_member_direct_publish, updated_at=excluded.updated_at`,
			i.Tenant, allowVal, now); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "tenant.skill_policy", "tenant", i.Tenant, reason,
			auditField("allow_member_direct_publish", strconv.FormatBool(prev), strconv.FormatBool(*input.AllowMemberDirectPublish))); err != nil {
			return nil, err
		}
		return map[string]any{"allow_member_direct_publish": *input.AllowMemberDirectPublish}, nil
	})
}

// quickPublishPayload is the unified ingestion struct accepted by both
// POST /api/v1/skills/quick-publish and POST /api/v1/client/skills/push.
type quickPublishPayload struct {
	ForkFromSkillID    string            `json:"fork_from_skill_id"`
	DisplayName        string            `json:"display_name"`
	Name               string            `json:"name"`
	Slug               string            `json:"slug"`
	Summary            string            `json:"summary"`
	Scenario           string            `json:"scenario"`
	Steps              []string          `json:"steps"`
	SkillMD            string            `json:"skill_md"`
	SkillMarkdown      string            `json:"skill_markdown"`
	Files              map[string]string `json:"files"`
	RequiredConnectors []string          `json:"required_connectors"`
	TargetClients      []string          `json:"target_clients"`
	Visibility         string            `json:"visibility"`
	DepartmentID       string            `json:"department_id"`
	Version            string            `json:"version"`
	DefaultPrompt      string            `json:"default_prompt"`
	Category           string            `json:"category"`
	Tags               []string          `json:"tags"`
	IsDefault          bool              `json:"is_default"`
	rawFiles           map[string][]byte
	explicitSlug       bool
	sourceRepoURL      string
}

func parseQuickPublishRequest(w http.ResponseWriter, r *http.Request) (quickPublishPayload, error) {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	switch {
	case strings.HasPrefix(ct, "multipart/form-data"):
		return parseQuickPublishMultipart(w, r)
	case strings.HasPrefix(ct, "application/zip"), strings.HasPrefix(ct, "application/octet-stream"):
		return parseQuickPublishRawZip(w, r)
	default:
		var p quickPublishPayload
		reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
		if err := reader.Decode(&p); err != nil {
			return p, invalid
		}
		p.explicitSlug = strings.TrimSpace(p.Slug) != ""
		if len(p.Files) > 0 {
			p.rawFiles = make(map[string][]byte, len(p.Files))
			for k, v := range p.Files {
				p.rawFiles[k] = []byte(v)
			}
		}
		return p, nil
	}
}

func parseQuickPublishRawZip(w http.ResponseWriter, r *http.Request) (quickPublishPayload, error) {
	raw, err := io.ReadAll(io.LimitReader(http.MaxBytesReader(w, r.Body, skillpack.MaxArchive+1), skillpack.MaxArchive+1))
	if err != nil || len(raw) == 0 || len(raw) > skillpack.MaxArchive {
		return quickPublishPayload{}, fault{http.StatusBadRequest, "SKILL_ARCHIVE_INVALID", "上传的 ZIP 文件为空或超过大小限制"}
	}
	q := r.URL.Query()
	p := quickPublishPayload{
		ForkFromSkillID: strings.TrimSpace(q.Get("fork_from_skill_id")),
		Tags:            splitCSVOrJSONList(q.Get("tags")),
		DisplayName:     firstNonEmptyString(q.Get("display_name"), q.Get("name")),
		Slug:            strings.TrimSpace(q.Get("slug")),
		Summary:         strings.TrimSpace(q.Get("summary")),
		Scenario:        strings.TrimSpace(q.Get("scenario")),
		Visibility:      strings.TrimSpace(q.Get("visibility")),
		DepartmentID:    strings.TrimSpace(q.Get("department_id")),
		Version:         strings.TrimSpace(q.Get("version")),
		DefaultPrompt:   strings.TrimSpace(q.Get("default_prompt")),
		Category:        strings.TrimSpace(q.Get("category")),
		IsDefault:       parseBoolString(q.Get("is_default")),
		explicitSlug:    strings.TrimSpace(q.Get("slug")) != "",
	}
	if rawConns := strings.TrimSpace(q.Get("required_connectors")); rawConns != "" {
		p.RequiredConnectors = splitCSVOrJSONList(rawConns)
	}
	if rawTargets := strings.TrimSpace(q.Get("target_clients")); rawTargets != "" {
		p.TargetClients = splitCSVOrJSONList(rawTargets)
	}
	if err := extractZipIntoPayload(raw, &p); err != nil {
		return quickPublishPayload{}, err
	}
	return p, nil
}

func parseQuickPublishMultipart(w http.ResponseWriter, r *http.Request) (quickPublishPayload, error) {
	r.Body = http.MaxBytesReader(w, r.Body, skillpack.MaxArchive+(2<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		return quickPublishPayload{}, fault{http.StatusBadRequest, "INVALID_MULTIPART", "请上传有效的技能表单或 ZIP 压缩包"}
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	p := quickPublishPayload{
		ForkFromSkillID:    strings.TrimSpace(r.FormValue("fork_from_skill_id")),
		DisplayName:        firstNonEmptyString(r.FormValue("display_name"), r.FormValue("name")),
		Slug:               strings.TrimSpace(r.FormValue("slug")),
		Summary:            strings.TrimSpace(r.FormValue("summary")),
		Scenario:           strings.TrimSpace(r.FormValue("scenario")),
		SkillMD:            r.FormValue("skill_md"),
		SkillMarkdown:      r.FormValue("skill_markdown"),
		Visibility:         strings.TrimSpace(r.FormValue("visibility")),
		DepartmentID:       strings.TrimSpace(r.FormValue("department_id")),
		Version:            strings.TrimSpace(r.FormValue("version")),
		DefaultPrompt:      strings.TrimSpace(r.FormValue("default_prompt")),
		Category:           strings.TrimSpace(r.FormValue("category")),
		IsDefault:          parseBoolString(r.FormValue("is_default")),
		Steps:              splitCSVOrJSONList(r.FormValue("steps")),
		RequiredConnectors: splitCSVOrJSONList(r.FormValue("required_connectors")),
		TargetClients:      splitCSVOrJSONList(r.FormValue("target_clients")),
		Tags:               splitCSVOrJSONList(r.FormValue("tags")),
		explicitSlug:       strings.TrimSpace(r.FormValue("slug")) != "",
	}
	// Check uploaded zip file under common field names.
	for _, field := range []string{"file", "bundle", "archive"} {
		fh, _, err := r.FormFile(field)
		if err != nil {
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(fh, skillpack.MaxArchive+1))
		fh.Close()
		if readErr != nil || len(raw) == 0 || len(raw) > skillpack.MaxArchive {
			return quickPublishPayload{}, fault{http.StatusBadRequest, "SKILL_ARCHIVE_INVALID", "上传的 ZIP 文件为空或超过大小限制"}
		}
		if err := extractZipIntoPayload(raw, &p); err != nil {
			return quickPublishPayload{}, err
		}
		break
	}
	return p, nil
}

func extractZipIntoPayload(rawZip []byte, p *quickPublishPayload) error {
	zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		return fault{http.StatusBadRequest, "SKILL_ARCHIVE_INVALID", "无法解析 ZIP 压缩包"}
	}
	type rawEntry struct {
		rel  string
		data []byte
	}
	var entries []rawEntry
	var totalBytes int64
	const maxUnpackedBytes = 50 << 20
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() {
			return fault{http.StatusUnprocessableEntity, "SKILL_ARCHIVE_INVALID", "压缩包包含不支持的符号链接或特殊文件"}
		}
		rel := strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/")
		if rel == "" || strings.Contains(rel, "..") {
			return fault{http.StatusUnprocessableEntity, "SKILL_ARCHIVE_INVALID", "压缩包包含非法路径"}
		}
		if isIgnoredUploadEntry(rel) {
			continue
		}
		rc, openErr := f.Open()
		if openErr != nil {
			return fault{http.StatusBadRequest, "SKILL_ARCHIVE_INVALID", "无法读取压缩包文件"}
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, maxUnpackedBytes-totalBytes+1))
		rc.Close()
		if readErr != nil {
			return fault{http.StatusBadRequest, "SKILL_ARCHIVE_INVALID", "读取压缩包内容失败"}
		}
		totalBytes += int64(len(data))
		if totalBytes > maxUnpackedBytes || len(entries) >= 500 {
			return fault{http.StatusUnprocessableEntity, "SKILL_ARCHIVE_INVALID", "压缩包解压体积或文件数量超过限制"}
		}
		if skillpack.IsBinaryExecutableContent(data) {
			return detailedFault{fault: skillBinaryForbidden, details: map[string]any{"file": rel}}
		}
		entries = append(entries, rawEntry{rel: rel, data: data})
	}
	if len(entries) == 0 {
		return fault{http.StatusBadRequest, "SKILL_ARCHIVE_INVALID", "压缩包为空，至少需要包含 SKILL.md"}
	}

	// Detect a single top-level wrapper folder (e.g. "客户晨会/SKILL.md").
	wrapperDir := detectSingleTopWrapperDir(func() []string {
		paths := make([]string, len(entries))
		for i, e := range entries {
			paths[i] = e.rel
		}
		return paths
	}())
	wrappedSkill := slices.ContainsFunc(entries, func(e rawEntry) bool { return strings.EqualFold(e.rel, wrapperDir+"/SKILL.md") })
	if wrapperDir != "" && (p.ForkFromSkillID == "" || wrappedSkill) {
		prefix := wrapperDir + "/"
		for i := range entries {
			entries[i].rel = strings.TrimPrefix(entries[i].rel, prefix)
		}
		if p.ForkFromSkillID == "" && strings.TrimSpace(p.DisplayName) == "" && strings.TrimSpace(p.Name) == "" {
			p.DisplayName = wrapperDir
		}
	}

	p.rawFiles = make(map[string][]byte, len(entries))
	foundSkillMD := false
	for _, e := range entries {
		clean := strings.TrimPrefix(path.Clean(e.rel), "./")
		if clean == "." || clean == "" || strings.HasPrefix(clean, "../") {
			return fault{http.StatusUnprocessableEntity, "SKILL_ARCHIVE_INVALID", "压缩包包含非法相对路径"}
		}
		if strings.EqualFold(clean, "SKILL.md") {
			p.SkillMD = firstNonEmptyString(p.SkillMD, p.SkillMarkdown, string(e.data))
			foundSkillMD = true
			continue
		}
		if strings.EqualFold(clean, skillpack.OpenAIYAMLPath) {
			if p.ForkFromSkillID == "" {
				p.applyOpenAIYAML(e.data)
			}
			p.rawFiles[skillpack.OpenAIYAMLPath] = e.data
			continue
		}
		p.rawFiles[clean] = e.data
	}
	if !foundSkillMD && p.ForkFromSkillID == "" {
		return fault{http.StatusUnprocessableEntity, "SKILL_MD_MISSING", "压缩包中未找到 SKILL.md 文件"}
	}
	return nil
}

func (p *quickPublishPayload) applyOpenAIYAML(data []byte) {
	if doc, pErr := skillpack.ParseOpenAIYAML(data); pErr == nil {
		if strings.TrimSpace(p.DisplayName) == "" && strings.TrimSpace(p.Name) == "" && doc.Interface.DisplayName != "" {
			p.DisplayName = doc.Interface.DisplayName
		}
		if strings.TrimSpace(p.Summary) == "" && doc.Interface.ShortDescription != "" {
			p.Summary = doc.Interface.ShortDescription
		}
		if strings.TrimSpace(p.DefaultPrompt) == "" && doc.Interface.DefaultPrompt != "" {
			p.DefaultPrompt = doc.Interface.DefaultPrompt
		}
		if len(p.RequiredConnectors) == 0 && doc.Dependencies != nil {
			for _, t := range doc.Dependencies.Tools {
				if strings.TrimSpace(t.Value) != "" {
					p.RequiredConnectors = append(p.RequiredConnectors, strings.TrimSpace(t.Value))
				}
			}
		}
	}
}

func isIgnoredUploadEntry(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		lower := strings.ToLower(part)
		if lower == "__macosx" || lower == ".ds_store" || lower == "thumbs.db" || lower == ".git" ||
			lower == ".yue-skill-meta.json" || lower == ".yue-managed.json" {
			return true
		}
	}
	return false
}

func detectSingleTopWrapperDir(paths []string) string {
	var top string
	for _, p := range paths {
		dir, rest, ok := strings.Cut(p, "/")
		if !ok || dir == "" || rest == "" {
			return ""
		}
		if top == "" {
			top = dir
		} else if top != dir {
			return ""
		}
	}
	return top
}

func parseBoolString(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func splitCSVOrJSONList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "[") {
		var out []string
		if json.Unmarshal([]byte(raw), &out) == nil {
			return compactStringList(out, 32)
		}
	}
	parts := strings.Split(raw, ",")
	return compactStringList(parts, 32)
}

func synthesizeSkillMarkdownBody(displayName, summary, scenario string, steps, connectors []string) string {
	var b strings.Builder
	b.WriteString("# ")
	b.WriteString(displayName)
	b.WriteString("\n\n")
	if summary != "" {
		b.WriteString(summary)
		b.WriteString("\n")
	}
	if scenario != "" && scenario != summary {
		b.WriteString("\n## 适用场景\n\n")
		b.WriteString(scenario)
		b.WriteString("\n")
	}
	if len(steps) > 0 {
		b.WriteString("\n## 执行步骤\n\n")
		for idx, st := range steps {
			b.WriteString(fmt.Sprintf("%d. %s\n", idx+1, st))
		}
	}
	if len(connectors) > 0 {
		b.WriteString("\n## 依赖工具 / 连接器\n\n")
		for _, c := range connectors {
			b.WriteString("- `")
			b.WriteString(c)
			b.WriteString("`\n")
		}
	}
	return b.String()
}

// quickPublishSkill handles POST /api/v1/skills/quick-publish (portal session).
func (s *Server) quickPublishSkill(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	p, err := parseQuickPublishRequest(w, r)
	if err != nil {
		return err
	}
	out, err := s.ingestAndPublishSkill(r.Context(), w, i, p, "skill.quick_publish")
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, out)
	return nil
}

// clientPushSkill handles POST /api/v1/client/skills/push (Bearer yue_sk_...).
func (s *Server) clientPushSkill(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	if !ac.Identity.SkillAuthor() {
		return denied
	}
	p, err := parseQuickPublishRequest(w, r)
	if err != nil {
		return err
	}
	out, err := s.ingestAndPublishSkill(r.Context(), w, ac.Identity, p, "skill.client_push")
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, out)
	return nil
}

// Resolve the visible published version inside the same transaction as the new
// row. Only the resolved IDs are recorded, never the caller's unverified ref.
func inheritSkillFork(ctx context.Context, tx *sql.Tx, i Identity, p *quickPublishPayload) (skillProvenance, error) {
	var source skillProvenance
	var manifest, archive []byte
	var name, summary, category, tags, scenario, connectors, targets string
	err := tx.QueryRowContext(ctx, `SELECT s.id,s.slug,s.name,s.summary,s.category,s.tags,v.manifest,v.archive,
		COALESCE(pm.scenario,''),COALESCE(pm.required_connectors_json,''),COALESCE(pm.target_clients_json,''),COALESCE(pm.source_repo_url,'')
		FROM skills s JOIN skill_versions v ON v.skill=s.id
		LEFT JOIN skill_pipeline_meta pm ON pm.skill_version=v.id
		WHERE s.tenant=$1 AND s.archived=0 AND v.state='published' AND `+visibleDepartment(2)+`
		  AND (s.id=$3 OR v.id=$3 OR s.slug=$3)
		ORDER BY CASE WHEN v.id=$3 THEN 0 WHEN s.id=$3 THEN 1 ELSE 2 END, v.created DESC,v.rowid DESC LIMIT 1`,
		i.Tenant, i.Department, p.ForkFromSkillID).Scan(&source.ForkedFromSkillID, &source.ForkedFromSlug, &name, &summary, &category, &tags, &manifest, &archive, &scenario, &connectors, &targets, &source.SourceRepoURL)
	if errors.Is(err, sql.ErrNoRows) {
		return source, notFound
	}
	if err != nil {
		return source, err
	}

	base := quickPublishPayload{rawFiles: make(map[string][]byte)}
	m, err := skillpack.InspectEntriesWithOptions(manifest, archive, skillpack.InspectOptions{AllowScripts: true}, func(name string, data []byte) error {
		switch name {
		case "SKILL.md":
			base.SkillMD = string(data)
		case skillpack.OpenAIYAMLPath:
			base.applyOpenAIYAML(data)
		default:
			base.rawFiles[name] = data
		}
		return nil
	})
	if err != nil {
		return source, fault{422, "SKILL_ARCHIVE_INVALID", "来源技能归档与清单不符"}
	}
	for file, data := range p.rawFiles {
		rel := path.Clean(strings.ReplaceAll(file, "\\", "/"))
		if strings.EqualFold(rel, "SKILL.md") {
			p.SkillMD = firstNonEmptyString(p.SkillMD, p.SkillMarkdown, string(data))
		} else if !strings.EqualFold(rel, skillpack.OpenAIYAMLPath) {
			base.rawFiles[rel] = data
		}
	}
	p.rawFiles = base.rawFiles
	p.SkillMD = firstNonEmptyString(p.SkillMD, p.SkillMarkdown, base.SkillMD)
	if firstNonEmptyString(p.DisplayName, p.Name) == "" {
		p.DisplayName = name + " (Fork)"
		if skillpack.ContainsCJK(name) {
			p.DisplayName = name + " (改进版)"
		}
	}
	p.Summary = firstNonEmptyString(p.Summary, summary)
	p.Scenario = firstNonEmptyString(p.Scenario, scenario)
	p.Category = firstNonEmptyString(p.Category, category)
	if p.Tags == nil {
		p.Tags = decodeStringSliceJSON(tags, nil)
	}
	if p.RequiredConnectors == nil {
		p.RequiredConnectors = decodeStringSliceJSON(connectors, base.RequiredConnectors)
	}
	if p.TargetClients == nil {
		p.TargetClients = decodeStringSliceJSON(targets, skillpack.ClientsFromTargets(m.Targets))
	}
	if strings.TrimSpace(p.Slug) == "" || skillpack.GenerateSlug(p.Slug) == source.ForkedFromSlug {
		p.Slug = ""
		p.explicitSlug = false
	}
	return source, nil
}

// An empty skill ID requests a new row. Only ordinary pushes can update a
// skill in place, even when the caller owns the original or is an admin.
func resolveSkillSlug(ctx context.Context, tx *sql.Tx, i Identity, p quickPublishPayload, slug, displayName string) (string, string, error) {
	forceNew := p.ForkFromSkillID != "" || p.sourceRepoURL != ""
	if !forceNew || p.explicitSlug {
		var skillID, owner string
		var archived bool
		err := tx.QueryRowContext(ctx, "SELECT id,author,archived FROM skills WHERE tenant=$1 AND slug=$2", i.Tenant, slug).Scan(&skillID, &owner, &archived)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return "", slug, nil
		case err != nil:
			return "", "", err
		case !forceNew && !archived && (owner == i.Member || i.Admin()):
			return skillID, slug, nil
		case p.explicitSlug:
			return "", "", fault{http.StatusConflict, "SKILL_SLUG_CONFLICT", "该英文标识已被其他技能占用，请更换名称或标识"}
		}
	}
	var lookupErr error
	slug = skillpack.GenerateUniqueSlug(displayName, func(candidate string) bool {
		var exists bool
		lookupErr = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM skills WHERE tenant=$1 AND slug=$2)", i.Tenant, candidate).Scan(&exists)
		return lookupErr == nil && exists
	})
	return "", slug, lookupErr
}

func (s *Server) ingestAndPublishSkill(ctx context.Context, w http.ResponseWriter, i Identity, p quickPublishPayload, auditAction string) (map[string]any, error) {
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return nil, err
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(ctx, tx, "tenant", i.Tenant); err != nil {
		return nil, err
	}

	provenance := skillProvenance{SourceRepoURL: p.sourceRepoURL}
	p.ForkFromSkillID = strings.TrimSpace(p.ForkFromSkillID)
	if p.ForkFromSkillID != "" {
		provenance, err = inheritSkillFork(ctx, tx, i, &p)
		if err != nil {
			return nil, err
		}
	}

	displayName := strings.TrimSpace(firstNonEmptyString(p.DisplayName, p.Name))
	summary := strings.TrimSpace(p.Summary)
	scenario := strings.TrimSpace(p.Scenario)
	rawMD := firstNonEmptyString(p.SkillMD, p.SkillMarkdown)
	steps := compactStringList(p.Steps, 20)
	connectors := compactStringList(p.RequiredConnectors, 16)
	targetClients := compactStringList(p.TargetClients, 16)
	if len(targetClients) == 0 {
		targetClients = slices.Clone(skillpack.StandardClientTargets)
	}

	// If no raw SKILL.md supplied, synthesize from structured simple form.
	if strings.TrimSpace(rawMD) == "" {
		if displayName == "" {
			return nil, fault{http.StatusBadRequest, "SKILL_NAME_REQUIRED", "请填写技能名称（支持中文）"}
		}
		if summary == "" {
			summary = scenario
		}
		if summary == "" {
			summary = displayName
		}
		rawMD = synthesizeSkillMarkdownBody(displayName, summary, scenario, steps, connectors)
	}

	// Extract fallback display_name/summary from raw SKILL.md if not provided.
	if fm, body, _, err := skillpack.ParseSkillMarkdown([]byte(rawMD)); err == nil {
		if displayName == "" {
			if fm.Name != "" {
				displayName = fm.Name
			} else {
				for _, line := range strings.Split(body, "\n") {
					t := strings.TrimSpace(line)
					if strings.HasPrefix(t, "#") {
						displayName = strings.TrimSpace(strings.TrimLeft(t, "#"))
						break
					}
				}
			}
		}
		if summary == "" && fm.Description != "" {
			summary = fm.Description
		}
	}
	if displayName == "" {
		displayName = strings.TrimSpace(p.Slug)
	}
	if displayName == "" {
		return nil, fault{http.StatusBadRequest, "SKILL_NAME_REQUIRED", "请填写技能名称或提供包含标题的 SKILL.md"}
	}
	if utf8.RuneCountInString(displayName) > 80 {
		displayName = string([]rune(displayName)[:80])
	}
	if summary == "" {
		summary = displayName
	}
	if utf8.RuneCountInString(summary) > 1024 {
		summary = string([]rune(summary)[:1024])
	}

	slug := strings.TrimSpace(p.Slug)
	if slug == "" || !skillpack.IsValidSlug(slug) {
		slug = skillpack.GenerateSlug(firstNonEmptyString(slug, displayName))
	}

	// Resolve visibility / department scoping.
	deptID := strings.TrimSpace(p.DepartmentID)
	switch strings.ToLower(strings.TrimSpace(p.Visibility)) {
	case "department", "departments":
		if deptID == "" {
			deptID = i.Department
		}
	case "tenant", "team", "all", "":
		// keep explicit deptID if given; otherwise tenant-wide ("")
	default:
		return nil, invalid
	}

	if deptID != "" {
		var foundDept string
		if err = tx.QueryRowContext(ctx, "SELECT id FROM departments WHERE id=$1 AND tenant=$2 AND ($3 OR id=$4)",
			deptID, i.Tenant, i.Admin(), i.Department).Scan(&foundDept); err != nil {
			return nil, err
		}
	}

	skillID, slug, err := resolveSkillSlug(ctx, tx, i, p, slug, displayName)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	isNewSkill := skillID == ""
	if isNewSkill {
		skillID = uuid.NewString()
		category := strings.TrimSpace(p.Category)
		if !validSkillText(category, 80) {
			category = ""
		}
		tags := compactStringList(p.Tags, 20)
		if _, err = tx.ExecContext(ctx, `INSERT INTO skills(id,tenant,author,slug,name,summary,department,category,tags,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			skillID, i.Tenant, i.Member, slug, displayName, summary, deptID, category, j(tags), now); err != nil {
			return nil, err
		}
		if deptID != "" {
			if _, err = tx.ExecContext(ctx, "INSERT INTO skill_department_grants(skill,department) VALUES($1,$2) ON CONFLICT DO NOTHING",
				skillID, deptID); err != nil {
				return nil, err
			}
		}
	}

	// Determine target SemVer (auto-bump patch on update if version omitted).
	versionStr := strings.TrimSpace(p.Version)
	if versionStr == "" {
		if isNewSkill {
			versionStr = "1.0.0"
		} else {
			versionStr = nextSkillPatchVersion(ctx, tx, skillID)
		}
	}
	if _, err := semver.Parse(versionStr); err != nil {
		return nil, fault{http.StatusBadRequest, "SKILL_VERSION_INVALID", "版本号须符合语义化版本格式，例如 1.0.0"}
	}
	var dupVer string
	if e := tx.QueryRowContext(ctx, "SELECT id FROM skill_versions WHERE skill=$1 AND version=$2", skillID, versionStr).Scan(&dupVer); e == nil {
		return nil, fault{http.StatusConflict, "SKILL_VERSION_EXISTS", "该版本号已存在，请递增版本号后重试"}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}

	// Normalize SKILL.md cleanly (ASCII slug name, display_name+summary description, zero metadata.yue_*).
	cleanMD, finalName, finalSummary, err := skillpack.NormalizeSkillMarkdown([]byte(rawMD), slug, displayName, summary)
	if err != nil {
		return nil, fault{http.StatusBadRequest, "SKILL_FRONTMATTER_INVALID", "无法解析 SKILL.md 元信息，请检查格式"}
	}
	if finalName != "" {
		displayName = finalName
	}
	if finalSummary != "" {
		summary = finalSummary
	}

	// Prepare extra files and ALWAYS ensure clean agents/openai.yaml is bundled.
	extraFiles := make(map[string][]byte, len(p.rawFiles)+1)
	for rel, data := range p.rawFiles {
		clean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(rel, "\\", "/")), "./")
		if clean == "" || clean == "." || clean == "SKILL.md" || strings.HasPrefix(clean, "../") {
			continue
		}
		extraFiles[clean] = data
	}
	// Always write/refresh agents/openai.yaml with the authoritative display_name, summary, default_prompt, and tool deps.
	extraFiles[skillpack.OpenAIYAMLPath] = skillpack.BuildOpenAIYAML(displayName, summary, p.DefaultPrompt, connectors)

	manifestBytes, archiveBytes, err := skillpack.BuildPackage(skillpack.BuildParams{
		Tenant:        i.Tenant,
		SkillID:       skillID,
		Slug:          slug,
		Name:          displayName,
		Summary:       summary,
		Version:       versionStr,
		Body:          skillpack.InjectSkillMarker(cleanMD, slug, versionStr),
		ExtraFiles:    extraFiles,
		TargetClients: targetClients,
		Options:       skillpack.InspectOptions{AllowScripts: true},
	})
	if err != nil {
		if err.Error() == "SKILL_EXECUTABLE_UNSUPPORTED" {
			return nil, skillBinaryForbidden
		}
		return nil, fault{http.StatusUnprocessableEntity, "SKILL_INVALID", "技能包校验失败：" + err.Error()}
	}

	// Actionable Gitleaks + binary magic scan across manifest and every file.
	if err = inspectSkillForPublicationWithOptions(ctx, manifestBytes, archiveBytes, skillpack.InspectOptions{AllowScripts: true}); err != nil {
		return nil, err
	}

	meta := extractSkillPipelineMeta(manifestBytes, archiveBytes, scenario, steps, connectors)
	meta.skillProvenance = provenance
	canDirectPublish := i.Admin()
	reviewReason := ""
	if !canDirectPublish {
		allowDirect := s.tenantAllowsMemberDirectPublish(ctx, tx, i.Tenant)
		switch {
		case meta.RiskLevel == "high":
			reviewReason = "检测到高风险内容，需管理员审核后发布"
		case meta.HasScripts:
			reviewReason = "技能包含脚本，需管理员审核后发布"
		case !allowDirect:
			reviewReason = "企业未开启成员直接发布，需管理员审核后发布"
		default:
			canDirectPublish = true
		}
	}
	state := "submitted"
	var signature []byte
	var publishedAt int64
	reviewer := ""
	if canDirectPublish {
		signer, sErr := s.activeSigner(ctx, tx)
		if sErr != nil {
			return nil, sErr
		}
		signature, err = skillpack.Sign(ctx, manifestBytes, signer)
		if err != nil {
			return nil, err
		}
		state = "published"
		publishedAt = now
		reviewer = i.Member
	}

	versionID := uuid.NewString()
	guide := skillpack.Guide{
		Example:      "用「" + displayName + "」这个技能执行当前任务。",
		SampleInput:  firstNonEmptyString(scenario, "按 SKILL.md 说明提供输入文件或业务需求。"),
		Output:       summary,
		Troubleshoot: "请确认工作区目录包含所需参考文件或已启用对应工具连接器。",
	}
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,signature,reviewer,published_at,created,content_scan,guide_json,reason)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		versionID, skillID, i.Member, versionStr, state, manifestBytes, archiveBytes, signature, reviewer, publishedAt, now, skillScanPolicy, j(guide), reviewReason); err != nil {
		return nil, err
	}

	if !isNewSkill && canDirectPublish {
		if _, err = tx.ExecContext(ctx, "UPDATE skills SET name=$1,summary=$2,updated_at=$3,record_version=record_version+1 WHERE id=$4",
			displayName, summary, now, skillID); err != nil {
			return nil, err
		}
	}

	if err = saveSkillPipelineMeta(ctx, tx, versionID, meta); err != nil {
		return nil, err
	}

	isDefault := false
	if p.IsDefault && i.Admin() && state == "published" {
		if err = upsertTenantDefaultSkillTx(ctx, tx, i.Tenant, skillID, versionID); err != nil {
			return nil, err
		}
		isDefault = true
	}

	detail := slug + "@" + versionStr + " (" + state + ")"
	if provenance != (skillProvenance{}) {
		detail = j(struct {
			skillProvenance
			Skill string `json:"skill"`
		}{provenance, detail})
	}
	if err = audit(tx, i, auditAction, versionID, detail); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}

	out := map[string]any{
		"has_scripts":         meta.HasScripts,
		"risk_level":          meta.RiskLevel,
		"risk_findings":       meta.RiskFindings,
		"review_reason":       reviewReason,
		"skill_id":            skillID,
		"version_id":          versionID,
		"skill_version_id":    versionID,
		"slug":                slug,
		"name":                displayName,
		"display_name":        displayName,
		"summary":             summary,
		"scenario":            meta.Scenario,
		"steps_preview":       meta.StepsPreview,
		"required_connectors": meta.RequiredConnectors,
		"target_clients":      meta.TargetClients,
		"has_openai_yaml":     meta.HasOpenAIYAML,
		"files":               meta.Files,
		"version":             versionStr,
		"state":               state,
		"is_default":          isDefault,
		"ed25519_sig":         extractEd25519Signature(signature),
	}
	if meta.ForkedFromSkillID != "" {
		out["fork_from_skill_id"] = meta.ForkedFromSkillID
		out["forked_from_skill_id"] = meta.ForkedFromSkillID
		out["forked_from_slug"] = meta.ForkedFromSlug
	}
	if meta.SourceRepoURL != "" {
		out["source_repo_url"] = meta.SourceRepoURL
	}
	return out, nil
}

func nextSkillPatchVersion(ctx context.Context, tx *sql.Tx, skillID string) string {
	rows, err := tx.QueryContext(ctx, "SELECT version FROM skill_versions WHERE skill=$1", skillID)
	if err != nil {
		return "1.0.1"
	}
	defer rows.Close()
	existing := make(map[string]bool)
	var highest semver.Version
	hasHighest := false
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) == nil {
			existing[raw] = true
			if v, pErr := semver.Parse(raw); pErr == nil {
				if !hasHighest || v.GT(highest) {
					highest = v
					hasHighest = true
				}
			}
		}
	}
	if !hasHighest {
		return "1.0.0"
	}
	next := highest
	next.Pre = nil
	next.Build = nil
	for {
		next.Patch++
		cand := next.String()
		if !existing[cand] {
			return cand
		}
	}
}

func upsertTenantDefaultSkillTx(ctx context.Context, tx *sql.Tx, tenant, skillID, versionID string) error {
	// Replace any existing default entry for the same skill_id cleanly.
	settings, err := readDefaultSkillSettings(ctx, tx, tenant)
	if err != nil {
		return err
	}
	newVersions := make([]string, 0, len(settings.Items)+1)
	replaced := false
	for _, item := range settings.Items {
		if item.ID == skillID {
			if !replaced {
				newVersions = append(newVersions, versionID)
				replaced = true
			}
			continue
		}
		newVersions = append(newVersions, item.VersionID)
	}
	if !replaced {
		if len(newVersions) >= maxDefaultSkills {
			return fault{http.StatusBadRequest, "MAX_DEFAULT_SKILLS", fmt.Sprintf("默认技能最多配置 %d 项", maxDefaultSkills)}
		}
		newVersions = append(newVersions, versionID)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM tenant_default_skills WHERE tenant=$1", tenant); err != nil {
		return err
	}
	for pos, vid := range newVersions {
		if _, err = tx.ExecContext(ctx, "INSERT INTO tenant_default_skills(tenant,skill_version,position) VALUES($1,$2,$3)", tenant, vid, pos); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE tenants SET default_skills_version=default_skills_version+1 WHERE id=$1", tenant)
	return err
}

func removeTenantDefaultSkillTx(ctx context.Context, tx *sql.Tx, tenant, skillID string) error {
	settings, err := readDefaultSkillSettings(ctx, tx, tenant)
	if err != nil {
		return err
	}
	newVersions := make([]string, 0, len(settings.Items))
	removed := false
	for _, item := range settings.Items {
		if item.ID == skillID {
			removed = true
			continue
		}
		newVersions = append(newVersions, item.VersionID)
	}
	if !removed {
		return nil
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM tenant_default_skills WHERE tenant=$1", tenant); err != nil {
		return err
	}
	for pos, vid := range newVersions {
		if _, err = tx.ExecContext(ctx, "INSERT INTO tenant_default_skills(tenant,skill_version,position) VALUES($1,$2,$3)", tenant, vid, pos); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE tenants SET default_skills_version=default_skills_version+1 WHERE id=$1", tenant)
	return err
}

// setTenantDefaultSkillBySlug handles PUT /api/v1/tenant/default-skills/{slug}.
func (s *Server) setTenantDefaultSkillBySlug(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	slugOrID := strings.TrimSpace(r.PathValue("slug"))
	if slugOrID == "" {
		return invalid
	}
	var input struct {
		IsDefault *bool  `json:"is_default"`
		Reason    string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &input); err != nil {
			return err
		}
	}
	enable := true
	if input.IsDefault != nil {
		enable = *input.IsDefault
	}
	return s.toggleDefaultSkillByRef(w, r, i, slugOrID, enable, strings.TrimSpace(input.Reason))
}

// removeTenantDefaultSkillBySlug handles DELETE /api/v1/tenant/default-skills/{slug}.
func (s *Server) removeTenantDefaultSkillBySlug(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	slugOrID := strings.TrimSpace(r.PathValue("slug"))
	if slugOrID == "" {
		return invalid
	}
	return s.toggleDefaultSkillByRef(w, r, i, slugOrID, false, "remove default skill")
}

func (s *Server) toggleDefaultSkillByRef(w http.ResponseWriter, r *http.Request, i Identity, ref string, enable bool, reason string) error {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(ctx, tx, "tenant", i.Tenant); err != nil {
		return err
	}

	var skillID, versionID, slug, name string
	err = tx.QueryRowContext(ctx, `
		SELECT s.id, v.id, s.slug, s.name
		FROM skills s
		JOIN skill_versions v ON v.skill=s.id
		WHERE s.tenant=$1 AND `+signedPublishedSkill+`
		  AND (s.slug=$2 OR s.id=$2 OR v.id=$2)
		ORDER BY v.created DESC, v.rowid DESC LIMIT 1`,
		i.Tenant, ref).Scan(&skillID, &versionID, &slug, &name)
	if err != nil {
		return err
	}

	if enable {
		if err = upsertTenantDefaultSkillTx(ctx, tx, i.Tenant, skillID, versionID); err != nil {
			return err
		}
	} else {
		if err = removeTenantDefaultSkillTx(ctx, tx, i.Tenant, skillID); err != nil {
			return err
		}
	}
	var settingsVersion int64
	_ = tx.QueryRowContext(ctx, "SELECT default_skills_version FROM tenants WHERE id=$1", i.Tenant).Scan(&settingsVersion)
	if err = auditMutation(tx, w, i, "organization.default_skills.toggle", "skill", skillID, reason,
		auditField("slug", slug, slug),
		auditField("is_default", strconv.FormatBool(!enable), strconv.FormatBool(enable))); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{
		"skill_id":               skillID,
		"skill_version_id":       versionID,
		"slug":                   slug,
		"display_name":           name,
		"is_default":             enable,
		"default_skills_version": settingsVersion,
	})
	return nil
}

// clientSkillActivity handles POST /api/v1/client/skills/activity (Bearer yue_sk_...).
func (s *Server) clientSkillActivity(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return err
	}
	var input struct {
		SkillID        string   `json:"skill_id"`
		SkillVersionID string   `json:"skill_version_id"`
		Slug           string   `json:"slug"`
		Action         string   `json:"action"`
		Kind           string   `json:"kind"`
		Target         string   `json:"target"`
		Targets        []string `json:"targets"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	action := strings.ToLower(strings.TrimSpace(firstNonEmptyString(input.Action, input.Kind)))
	var activityKind string
	installedFlag := 1
	switch action {
	case "install", "installed", installVerified:
		activityKind = installVerified
		installedFlag = 1
	case "update", "updated", updateVerified:
		activityKind = updateVerified
		installedFlag = 1
	case "uninstall", "uninstalled", "remove", "removed", uninstallVerified:
		activityKind = uninstallVerified
		installedFlag = 0
	default:
		return invalid
	}

	ref := firstNonEmptyString(strings.TrimSpace(input.SkillVersionID), strings.TrimSpace(input.SkillID), strings.TrimSpace(input.Slug))
	if ref == "" {
		return invalid
	}

	targetStr := strings.TrimSpace(input.Target)
	if targetStr == "" && len(input.Targets) > 0 {
		targetStr = strings.Join(compactStringList(input.Targets, 8), ",")
	}
	if targetStr == "" {
		targetStr = "codex"
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var skillID, versionID, slug string
	err = tx.QueryRowContext(ctx, `
		SELECT s.id, v.id, s.slug
		FROM skills s
		JOIN skill_versions v ON v.skill=s.id
		WHERE s.tenant=$1 AND (v.id=$2 OR s.id=$2 OR s.slug=$2)
		AND s.archived=0 AND v.state='published' AND `+visibleDepartment(3)+`
		ORDER BY v.created DESC, v.rowid DESC LIMIT 1`,
		ac.Tenant, ref, ac.Department).Scan(&skillID, &versionID, &slug)
	if err != nil {
		return err
	}

	now := time.Now()
	eventKey := protocol.SHA([]byte(ac.Member + "\x00" + ac.KeyID + "\x00" + action + "\x00" + targetStr + "\x00" + strconv.FormatInt(now.UnixMicro(), 10)))
	if err = recordSkillActivity(ctx, tx, ac.Tenant, skillID, versionID, activityKind, eventKey, now); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `
		INSERT INTO member_skill_installs(tenant, member, skill, skill_version, slug, target, installed, updated_at)
		VALUES($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT(tenant, member, skill) DO UPDATE SET
			skill_version=excluded.skill_version,
			slug=excluded.slug,
			target=excluded.target,
			installed=excluded.installed,
			updated_at=excluded.updated_at`,
		ac.Tenant, ac.Member, skillID, versionID, slug, targetStr, installedFlag, now.Unix()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{
		"accepted":         true,
		"skill_id":         skillID,
		"skill_version_id": versionID,
		"slug":             slug,
		"action":           action,
		"installed":        installedFlag == 1,
	})
	return nil
}

// myInstalledSkills handles GET /api/v1/me/installed-skills ("我的下载").
func (s *Server) myInstalledSkills(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT mi.skill, mi.skill_version, s.slug, s.name, s.summary,
		       COALESCE(iv.version,''), COALESCE(lv.id,''), COALESCE(lv.version,''),
		       mi.target, mi.updated_at, COALESCE(m.name,''),
		       EXISTS(SELECT 1 FROM tenant_default_skills d WHERE d.tenant=s.tenant AND d.skill_version=lv.id)
		FROM member_skill_installs mi
		JOIN skills s ON s.id=mi.skill AND s.tenant=mi.tenant
		JOIN members m ON m.id=s.author
		LEFT JOIN skill_versions iv ON iv.id=mi.skill_version
		LEFT JOIN skill_versions lv ON lv.id=(
			SELECT newest.id FROM skill_versions newest WHERE newest.skill=s.id AND newest.state='published'
			ORDER BY newest.created DESC, newest.rowid DESC LIMIT 1
		)
		WHERE mi.tenant=$1 AND mi.member=$2 AND mi.installed=1 AND s.archived=0
		AND `+visibleDepartment(3)+` AND lv.id IS NOT NULL
		ORDER BY mi.updated_at DESC`, i.Tenant, i.Member, i.Department)
	if err != nil {
		return err
	}
	defer rows.Close()

	items := make([]map[string]any, 0)
	for rows.Next() {
		var skillID, installedVID, slug, name, summary, installedVer, latestVID, latestVer, target, authorName string
		var updated int64
		var isDefault bool
		if err = rows.Scan(&skillID, &installedVID, &slug, &name, &summary, &installedVer, &latestVID, &latestVer, &target, &updated, &authorName, &isDefault); err != nil {
			return err
		}
		hasUpdate := latestVID != "" && latestVID != installedVID
		items = append(items, map[string]any{
			"skill_id":          skillID,
			"skill_version_id":  installedVID,
			"latest_version_id": latestVID,
			"slug":              slug,
			"display_name":      name,
			"name":              name,
			"summary":           summary,
			"installed_version": installedVer,
			"latest_version":    latestVer,
			"has_update":        hasUpdate,
			"target":            target,
			"author_name":       authorName,
			"is_default":        isDefault,
			"installed_by_me":   true,
			"installed_at":      at(updated),
			"download_url":      "/api/v1/skills/" + firstNonEmptyString(latestVID, installedVID) + "/bundle.zip",
		})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

type skillEnrichment struct {
	skillPipelineMeta
	AuthorName   string
	InstallCount int
	Signature    []byte
	Ed25519Sig   string
	Category     string
	Tags         []string
}

// Fetch a page in a single query. Unzip only legacy rows missing cached metadata,
// after closing rows (SQLite uses a single connection).
func (s *Server) loadSkillEnrichment(ctx context.Context, i Identity, versionIDs []string) (map[string]skillEnrichment, error) {
	skillEnrichmentCalls.Add(1)
	out := make(map[string]skillEnrichment, len(versionIDs))
	if len(versionIDs) == 0 {
		return out, nil
	}
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return nil, err
	}
	args := []any{i.Tenant}
	params := make([]string, len(versionIDs))
	for n, vid := range versionIDs {
		args = append(args, vid)
		params[n] = "$" + strconv.Itoa(len(args))
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT v.id,m.name,v.signature,s.category,s.tags,
		`+skillInstallCount+`,
		COALESCE(pm.archive_sha256,''),COALESCE(pm.files_json,''),COALESCE(pm.has_scripts,0),
		COALESCE(pm.has_openai_yaml,0),COALESCE(pm.skill_md,''),COALESCE(pm.scenario,''),
		COALESCE(pm.steps_json,''),COALESCE(pm.required_connectors_json,''),COALESCE(pm.target_clients_json,''),
		COALESCE(pm.risk_level,''),COALESCE(pm.risk_findings_json,'[]'),
		COALESCE(pm.forked_from_skill_id,''),COALESCE(pm.forked_from_slug,''),COALESCE(pm.source_repo_url,'')
		`+skillTileJoins+` LEFT JOIN skill_pipeline_meta pm ON pm.skill_version=v.id
		WHERE s.tenant=$1 AND v.id IN (`+strings.Join(params, ",")+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var e skillEnrichment
		var vid, tags, files, steps, connectors, targets, findings string
		if err := rows.Scan(&vid, &e.AuthorName, &e.Signature, &e.Category, &tags, &e.InstallCount,
			&e.ArchiveSHA256, &files, &e.HasScripts, &e.HasOpenAIYAML, &e.SkillMD, &e.Scenario, &steps, &connectors, &targets,
			&e.RiskLevel, &findings, &e.ForkedFromSkillID, &e.ForkedFromSlug, &e.SourceRepoURL); err != nil {
			return nil, err
		}
		e.Tags = decodeStringSliceJSON(tags, nil)
		e.Ed25519Sig = extractEd25519Signature(e.Signature)
		if e.RiskLevel == "" {
			missing = append(missing, vid)
		} else {
			e.Files = decodeStringSliceJSON(files, nil)
			e.StepsPreview = decodeStringSliceJSON(steps, nil)
			e.RequiredConnectors = decodeStringSliceJSON(connectors, nil)
			e.TargetClients = decodeStringSliceJSON(targets, slices.Clone(skillpack.StandardClientTargets))
			if err := json.Unmarshal([]byte(findings), &e.RiskFindings); err != nil {
				return nil, err
			}
			if e.RiskFindings == nil {
				e.RiskFindings = []SkillRiskFinding{}
			}
		}
		out[vid] = e
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, vid := range missing {
		e := out[vid]
		e.skillPipelineMeta, err = s.hydrateSkillPipelineMeta(ctx, vid)
		if err != nil {
			return nil, err
		}
		out[vid] = e
	}
	return out, nil
}
