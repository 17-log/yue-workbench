package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
	"github.com/google/uuid"
)

type releaseRecord struct {
	ID         string                     `json:"id"`
	Version    string                     `json:"version"`
	Digest     string                     `json:"manifest_sha256"`
	Status     string                     `json:"status"`
	Created    string                     `json:"created_at"`
	Issues     []string                   `json:"known_issues"`
	Recovery   string                     `json:"recovery_strategy"`
	Mode       string                     `json:"release_mode,omitempty"`
	Deployers  []protocol.ReleaseDeployer `json:"deployer_artifacts,omitempty"`
	Components []protocol.Artifact        `json:"components"`
	manifest   protocol.ReleaseManifest
	signed     protocol.SignedRelease
}

var releaseUnavailable = fault{409, "RELEASE_UNAVAILABLE", "发布当前不可部署，请核对发布状态、依赖和验证证据"}
var releaseModelUnavailable = fault{422, "RELEASE_MODEL_UNAVAILABLE", "配置制品的模型当前未获企业授权或服务已暂停"}
var missingEvidence = fault{422, "RELEASE_EVIDENCE_REQUIRED", "发布缺少对应制品、操作系统或运行验证证据"}
var syntheticReleaseEvidence = fault{422, "RELEASE_PRODUCTION_EVIDENCE_REQUIRED", "演练报告仅适用于演练，请提交正式环境的验证报告"}

func validIDList(ids []string, minItems, maxItems int) bool {
	if len(ids) < minItems || len(ids) > maxItems {
		return false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !validUUID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func validSupport(entries []protocol.OSSupport, demo bool) bool {
	if len(entries) < 1 || len(entries) > 20 {
		return false
	}
	targets := map[string]bool{}
	for _, entry := range entries {
		target := entry.OS + "/" + entry.Arch
		switch entry.OS {
		case "windows", "macos":
		case "linux":
			if !demo {
				return false
			}
		default:
			return false
		}
		if entry.Arch != "x64" && entry.Arch != "arm64" {
			return false
		}
		if _, ok := protocol.RuntimeFor(entry.OS, entry.Arch); !ok || targets[target] ||
			len(entry.Builds) == 0 || len(entry.Builds) > 100 {
			return false
		}
		targets[target] = true
		seen := map[string]bool{}
		for _, build := range entry.Builds {
			if seen[build] || !bounded(build, 100) {
				return false
			}
			seen[build] = true
		}
	}
	return true
}
func validEvidence(report protocol.CompatibilityEvidence, demo bool) bool {
	if report.Schema != 1 || report.Outcome != "passed" || !bounded(report.Reference, 1000) ||
		(report.Synthetic && !demo) || !bounded(report.Model, 128) || !bounded(report.Price, 128) ||
		len(report.Checks) > 100 || len(report.ArtifactSHAs) > 300 {
		return false
	}
	for _, digest := range report.ArtifactSHAs {
		if !protocol.IsSHA256(digest) {
			return false
		}
	}
	for _, check := range report.Checks {
		if !bounded(check, 80) {
			return false
		}
	}
	switch report.Kind {
	case "compatibility":
		return len(report.ArtifactSHAs) > 0 && validSupport(report.Support, demo) &&
			slices.Contains(report.Checks, "artifact_signature") && slices.Contains(report.Checks, "business_sample")
	case "rollout":
		return validUUID(report.ReleaseID) && validUUID(report.RolloutID) &&
			slices.Contains(report.Checks, "business_sample") && slices.Contains(report.Checks, "wallet_reconcile")
	case "incident_resolution":
		return validUUID(report.ReleaseID) && validUUID(report.RolloutID) && validUUID(report.Incident) &&
			slices.Contains(report.Checks, "incident_retested")
	default:
		return false
	}
}
func (s *Server) reportsFor(ctx context.Context, db queryer, tenant string, ids []string) ([]protocol.CompatibilityEvidence, error) {
	out := make([]protocol.CompatibilityEvidence, 0, len(ids))
	for _, id := range ids {
		record, err := readArtifact(ctx, db, tenant, id)
		if err != nil {
			return nil, err
		}
		if record.Kind != "test_report" || (record.Status != "verified" && record.Status != "approved") {
			return nil, missingEvidence
		}
		var proof protocol.CompatibilityEvidence
		if err = json.Unmarshal([]byte(record.Metadata), &proof); err != nil {
			return nil, missingEvidence
		}
		if proof.Synthetic && !s.Config.Demo {
			return nil, syntheticReleaseEvidence
		}
		if !validEvidence(proof, s.Config.Demo) {
			return nil, missingEvidence
		}
		out = append(out, proof)
	}
	return out, nil
}
func coveredArtifact(reports []protocol.CompatibilityEvidence, digest string) bool {
	return slices.ContainsFunc(reports, func(report protocol.CompatibilityEvidence) bool {
		return report.Kind == "compatibility" && slices.Contains(report.ArtifactSHAs, digest)
	})
}
func validReleaseSpec(q protocol.ReleaseSpec, demo bool) bool {
	if _, err := semver.Parse(q.Version); err != nil {
		return false
	}
	if len(q.Version) > 128 || !validUUID(q.ConfigArtifact) ||
		!validIDList(q.Clients, 1, 20) || !validIDList(q.Reports, 1, 100) || !validIDList(q.Skills, 0, 200) ||
		!validIDList(q.Dependencies, 0, 200) || !validSupport(q.Support, demo) || !validReleaseDeployers(q) ||
		q.ConfigSchema != 1 || !bounded(q.Reason, 2000) || len(q.Issues) > 100 ||
		len(q.Adapters) != 1 || q.Adapters[0].ID != protocol.Adapter || q.Adapters[0].Version != protocol.Codex {
		return false
	}
	for _, issue := range q.Issues {
		if !bounded(issue, 1000) {
			return false
		}
	}
	switch q.Recovery {
	case "managed_state_rollback", "forward_fix":
		return true
	default:
		// The current adapter only supports the pinned Codex release.
		return false
	}
}

func validReleaseDeployers(q protocol.ReleaseSpec) bool {
	if len(q.Deployers) == 0 {
		return len(q.Support) == 1 && validUUID(q.Deployer)
	}
	if q.Deployer != "" || len(q.Deployers) != len(q.Support) {
		return false
	}
	ids := make([]string, 0, len(q.Support))
	for _, target := range q.Support {
		ids = append(ids, q.DeployerFor(target.OS, target.Arch))
	}
	return validIDList(ids, 1, 20)
}

func (s *Server) readReleaseRequest(w http.ResponseWriter, r *http.Request) (protocol.ReleaseSpec, error) {
	var q protocol.ReleaseSpec
	if err := decode(w, r, &q); err != nil {
		return q, err
	}
	if !validReleaseSpec(q, s.Config.Demo) {
		return q, invalid
	}
	return q, nil
}

func (s *Server) createRelease(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	q, err := s.readReleaseRequest(w, r)
	if err != nil {
		return err
	}
	expected := r.Header.Get("X-YUE-Release-Preview")
	var input any = q
	if expected != "" {
		if !protocol.IsSHA256(expected) {
			return invalid
		}
		input = []any{q, expected}
	}
	return s.mutateStatus(w, r, i, input, 201, func(tx *sql.Tx) (any, error) {
		m, err := s.assembleRelease(r.Context(), tx, i, q)
		if err != nil {
			return nil, err
		}
		if expected != "" && releasePreviewSHA(m) != expected {
			return nil, fault{412, "RELEASE_PREVIEW_CHANGED", "发布内容已变化，请返回修改并重新核对"}
		}
		signer, err := s.activeSigner(r.Context(), tx)
		if err != nil {
			return nil, err
		}
		signed, err := protocol.SignRelease(r.Context(), m, signer)
		if err != nil {
			return nil, err
		}
		digest := protocol.SHA(signed.Manifest)
		res, err := tx.Exec(`INSERT INTO releases(id,tenant,version,state,manifest,signature,digest,created,creator)
			VALUES($1,$2,$3,'approved',$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			m.ID, i.Tenant, q.Version, []byte(signed.Manifest), signed.Signature, digest, time.Now().Unix(), i.Member)
		if err != nil {
			return nil, err
		}
		if count, _ := res.RowsAffected(); count != 1 {
			return nil, conflict
		}
		for _, a := range m.Components {
			if _, err = tx.Exec("INSERT INTO release_components(release_id,artifact) VALUES($1,$2)", m.ID, a.ID); err != nil {
				return nil, err
			}
		}
		return releaseRecord{ID: m.ID, Version: m.Spec.Version, Digest: digest, Status: "approved", Created: m.Created,
				Issues: m.Spec.Issues, Recovery: m.Spec.Recovery, Components: m.Components, Mode: m.Mode, Deployers: m.Spec.Deployers},
			audit(tx, i, "release.create", m.ID, q.Reason)
	})
}

type releasePreviewTarget struct {
	protocol.OSSupport
	Deployer protocol.Artifact `json:"deployer"`
	Runtime  protocol.Artifact `json:"runtime"`
}

type releasePreview struct {
	Version       string                 `json:"version"`
	Mode          string                 `json:"release_mode"`
	Model         string                 `json:"model"`
	Price         string                 `json:"price_version"`
	Configuration protocol.Artifact      `json:"configuration"`
	Reports       []string               `json:"test_report_ids"`
	Platforms     []releasePreviewTarget `json:"platforms"`
	SHA256        string                 `json:"preview_sha256"`
}

func releasePreviewSHA(m protocol.ReleaseManifest) string {
	// Only the new release identity and signing time differ by design.
	m.ID, m.Created = "", ""
	return protocol.SHA([]byte(j(m)))
}

func (s *Server) previewRelease(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	q, err := s.readReleaseRequest(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM releases WHERE tenant=$1 AND version=$2)", i.Tenant, q.Version).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return conflict
	}
	m, err := s.assembleRelease(ctx, tx, i, q)
	if err != nil {
		return err
	}
	view := releasePreview{Version: m.Spec.Version, Mode: m.Mode, Model: m.Model, Price: m.Price, Reports: m.Spec.Reports, SHA256: releasePreviewSHA(m)}
	for _, artifact := range m.Components {
		if artifact.ID == m.Spec.ConfigArtifact {
			view.Configuration = artifact
			break
		}
	}
	for n, support := range m.Spec.Support {
		view.Platforms = append(view.Platforms, releasePreviewTarget{OSSupport: support,
			Deployer: m.DeployerFor(support.OS, support.Arch), Runtime: m.Runtimes[n].Artifact})
	}
	respond(w, 200, view)
	return nil
}
func (s *Server) assembleRelease(ctx context.Context, tx *sql.Tx, i Identity, q protocol.ReleaseSpec) (protocol.ReleaseManifest, error) {
	if q.Issues == nil {
		q.Issues = []string{}
	}
	if q.Skills == nil {
		q.Skills = []string{}
	}
	if q.Dependencies == nil {
		q.Dependencies = []string{}
	}
	cfg, err := readArtifact(ctx, tx, i.Tenant, q.ConfigArtifact)
	if err != nil {
		return protocol.ReleaseManifest{}, err
	}
	if cfg.Kind != "configuration" || cfg.Status != "approved" {
		return protocol.ReleaseManifest{}, missingEvidence
	}
	var settings protocol.ManagedConfiguration
	if err = json.Unmarshal([]byte(cfg.Metadata), &settings); err != nil || !settings.Valid() {
		return protocol.ReleaseManifest{}, fault{422, "RELEASE_CONFIGURATION_INVALID", "配置制品与适配器不匹配"}
	}
	price, err := s.releaseModelPrice(ctx, tx, i.Tenant, settings.Model)
	if err != nil {
		return protocol.ReleaseManifest{}, err
	}
	mode := protocol.ReleaseModeProduction
	if s.Config.Demo {
		mode = protocol.ReleaseModeDemo
	}
	m := protocol.ReleaseManifest{Schema: protocol.ReleaseSchema, ID: uuid.NewString(), Tenant: i.Tenant, Created: protocol.Now(), Spec: q,
		Model: settings.Model, Price: price.ID, Mode: mode, Skills: []protocol.ReleaseSkill{}}
	reports, err := s.reportsFor(ctx, tx, i.Tenant, q.Reports)
	if err != nil {
		return m, err
	}
	var qualifying []protocol.CompatibilityEvidence
	for _, report := range reports {
		if report.Kind == "compatibility" && report.Model == m.Model && report.Price == m.Price {
			qualifying = append(qualifying, report)
		}
	}
	if !coveredArtifact(qualifying, cfg.SHA256) {
		return m, missingEvidence
	}
	m.Components = []protocol.Artifact{cfg.Artifact}
	components := map[string]bool{cfg.ID: true}
	get := func(id, kind string) (artifactRow, error) {
		a, err := readArtifact(ctx, tx, i.Tenant, id)
		if err != nil {
			return a, err
		}
		approved := a.Status == "approved"
		if kind == "test_report" {
			approved = a.Status == "verified" || approved
		}
		if components[id] || a.Kind != kind || !approved {
			return a, missingEvidence
		}
		if kind != "test_report" && !coveredArtifact(qualifying, a.SHA256) {
			return a, missingEvidence
		}
		components[id] = true
		m.Components = append(m.Components, a.Artifact)
		return a, nil
	}
	var clients []artifactRow
	for _, id := range q.Clients {
		a, err := get(id, "client")
		if err != nil {
			return m, err
		}
		clients = append(clients, a)
	}
	linkCount := 0
	for _, support := range q.Support {
		deployer, err := get(q.DeployerFor(support.OS, support.Arch), "deployer")
		if err != nil {
			return m, err
		}
		if deployer.Version != protocol.Version {
			return m, fault{422, "RELEASE_DEPLOYER_VERSION_UNSUPPORTED", "发布组合需要使用当前部署器版本"}
		}
		if !s.Config.Demo && s.downloads.Format() == "signed" &&
			!s.downloads.MatchesInstaller(support.OS, support.Arch, deployer.SHA256, deployer.Size) {
			return m, fault{422, "RELEASE_DEPLOYER_PACKAGE_MISMATCH", "部署器制品与正式下载目录中同系统和架构的安装包不一致"}
		}
		pin, _ := protocol.RuntimeFor(support.OS, support.Arch)
		position := slices.IndexFunc(clients, func(a artifactRow) bool {
			return a.Version == protocol.Codex && a.Size == pin.Size && a.Integrity == pin.Integrity && a.SHA256 == pin.SHA256
		})
		if position < 0 {
			return m, fault{422, "CLIENT_ARTIFACT_UNSUPPORTED", "客户端制品与适配器固定的官方平台包不匹配"}
		}
		client := clients[position]
		linkCount++
		for _, build := range support.Builds {
			if !slices.ContainsFunc(qualifying, func(report protocol.CompatibilityEvidence) bool {
				return slices.Contains(report.ArtifactSHAs, deployer.SHA256) &&
					slices.Contains(report.ArtifactSHAs, client.SHA256) && slices.Contains(report.ArtifactSHAs, cfg.SHA256) &&
					slices.ContainsFunc(report.Support, func(checked protocol.OSSupport) bool { return checked.Matches(support.OS, support.Arch, build) })
			}) {
				return m, fault{422, "RELEASE_PLATFORM_EVIDENCE_REQUIRED",
					"验收报告未覆盖 " + support.OS + "/" + support.Arch + " 构建 " + build + " 对应的部署器、运行包和配置"}
			}
		}
		m.Runtimes = append(m.Runtimes, protocol.ReleaseRuntime{OS: support.OS, Arch: support.Arch, Artifact: client.Artifact})
	}
	if linkCount != len(clients) {
		return m, missingEvidence
	}
	for _, id := range q.Dependencies {
		if _, err = get(id, "runtime"); err != nil {
			return m, err
		}
	}
	for _, id := range q.Reports {
		if _, err = get(id, "test_report"); err != nil {
			return m, err
		}
	}
	for _, id := range q.Skills {
		var raw []byte
		if err = tx.QueryRowContext(ctx, `SELECT v.manifest FROM skill_versions v JOIN skills s ON s.id=v.skill
			WHERE v.id=$1 AND s.tenant=$2 AND v.state='published'`, id, i.Tenant).Scan(&raw); err != nil {
			return m, err
		}
		var skill protocol.ReleaseSkill
		if err = json.Unmarshal(raw, &skill); err != nil || !protocol.IsSHA256(skill.Digest) {
			return m, missingEvidence
		}
		skill.ID = id
		m.Skills = append(m.Skills, skill)
	}
	return m, nil
}

func readRelease(ctx context.Context, db queryer, tenant, id string) (releaseRecord, error) {
	var release releaseRecord
	var manifest []byte
	var created int64
	err := db.QueryRowContext(ctx, `SELECT id,version,state,manifest,signature,digest,created FROM releases
		WHERE tenant=$1 AND id=$2`, tenant, id).Scan(&release.ID, &release.Version, &release.Status, &manifest, &release.signed.Signature, &release.Digest, &created)
	if err != nil {
		return release, err
	}
	release.signed.Manifest = manifest
	if err = json.Unmarshal(manifest, &release.manifest); err != nil {
		return release, err
	}
	release.Created = at(created)
	release.Mode = release.manifest.Mode
	release.Deployers = release.manifest.Spec.Deployers
	release.Components = release.manifest.Components
	release.Recovery = release.manifest.Spec.Recovery
	release.Issues = release.manifest.Spec.Issues
	return release, nil
}

func (s *Server) checkReleaseMode(ctx context.Context, db queryer, tenant string, m protocol.ReleaseManifest) error {
	switch m.Mode {
	case protocol.ReleaseModeProduction:
		return nil
	case protocol.ReleaseModeDemo:
		if s.Config.Demo {
			return nil
		}
		return releaseUnavailable
	case "":
		if s.Config.Demo {
			return nil
		}
	default:
		return releaseUnavailable
	}
	// Earlier signed manifests have no mode. Recheck the evidence they name
	// under today's production rules without changing their signed bytes.
	if !validSupport(m.Spec.Support, false) || !validIDList(m.Spec.Reports, 1, 100) {
		return releaseUnavailable
	}
	reports, err := s.reportsFor(ctx, db, tenant, m.Spec.Reports)
	if errors.Is(err, syntheticReleaseEvidence) || errors.Is(err, missingEvidence) || errors.Is(err, sql.ErrNoRows) {
		return releaseUnavailable
	}
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(reports, func(r protocol.CompatibilityEvidence) bool {
		return r.Kind == "compatibility" && r.Model == m.Model && r.Price == m.Price
	}) {
		return releaseUnavailable
	}
	return nil
}

func (s *Server) releaseModelPrice(ctx context.Context, db queryer, tenant, model string) (ledger.Price, error) {
	route, ok := s.modelRoute(model)
	if !ok {
		return ledger.Price{}, releaseModelUnavailable
	}
	access, err := s.modelAccess(ctx, db, tenant, "")
	if err != nil {
		return ledger.Price{}, err
	}
	if !access.permits(makeModelID(model), tenantModelSubject) {
		return ledger.Price{}, releaseModelUnavailable
	}
	paused, err := modelPaused(ctx, db, tenant, model)
	if err != nil {
		return ledger.Price{}, err
	}
	if paused {
		return ledger.Price{}, releaseModelUnavailable
	}
	price, err := s.priceForRoute(ctx, db, route, time.Now())
	if err == nil && price.ID == "" {
		return price, releaseModelUnavailable
	}
	return price, err
}

func (s *Server) releaseReady(ctx context.Context, db queryer, tenant, id string) (releaseRecord, error) {
	r, err := readRelease(ctx, db, tenant, id)
	if err != nil {
		return r, err
	}
	if r.Status != "approved" {
		return r, releaseUnavailable
	}
	price, err := s.releaseModelPrice(ctx, db, tenant, r.manifest.Model)
	if errors.Is(err, releaseModelUnavailable) {
		return r, releaseUnavailable
	}
	if err != nil {
		return r, err
	}
	if r.manifest.Price != price.ID {
		return r, releaseUnavailable
	}
	if err = s.checkReleaseMode(ctx, db, tenant, r.manifest); err != nil {
		return r, err
	}
	var revoked bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM release_components c JOIN release_artifacts a ON a.id=c.artifact
		WHERE c.release_id=$1 AND (a.tenant<>$2 OR a.state NOT IN ('approved','verified')))`, id, tenant).Scan(&revoked)
	if err != nil {
		return r, err
	}
	if revoked {
		return r, releaseUnavailable
	}
	for _, skill := range r.manifest.Skills {
		var found string
		err = db.QueryRowContext(ctx, `SELECT v.id FROM skill_versions v JOIN skills s ON s.id=v.skill WHERE v.id=$1
			AND s.tenant=$2 AND v.state='published'`, skill.ID, tenant).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return r, releaseUnavailable
		}
		if err != nil {
			return r, err
		}
	}
	return r, nil
}

func (s *Server) listReleases(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	rows, err := s.DB.Query(`SELECT id FROM releases WHERE tenant=$1 ORDER BY created DESC,id DESC LIMIT 25`, i.Tenant)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	items := make([]releaseRecord, 0, len(ids))
	for _, id := range ids {
		item, err := readRelease(r.Context(), s.DB, i.Tenant, id)
		if err != nil {
			return err
		}
		items = append(items, item)
	}
	if r.URL.Query().Get("view") == "portal" {
		type portalRelease struct {
			releaseRecord
			Model string `json:"model"`
			Price string `json:"price_version"`
		}
		details := make([]portalRelease, 0, len(items))
		for _, item := range items {
			details = append(details, portalRelease{item, item.manifest.Model, item.manifest.Price})
		}
		respond(w, 200, map[string]any{"items": details, "next_cursor": nil})
		return nil
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": nil})
	return nil
}
func (s *Server) getRelease(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	release, err := readRelease(r.Context(), s.DB, i.Tenant, r.PathValue("id"))
	if err != nil {
		return err
	}
	respond(w, 200, release)
	return nil
}
func (s *Server) revokeRelease(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !bounded(q.Reason, 2000) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		release, err := readRelease(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if release.Status != "approved" {
			return nil, conflict
		}
		if _, err = tx.Exec("UPDATE releases SET state='revoked' WHERE tenant=$1 AND id=$2", i.Tenant, release.ID); err != nil {
			return nil, err
		}
		if err = pauseRevokedReleases(tx, i.Tenant); err != nil {
			return nil, err
		}
		release.Status = "revoked"
		return release, audit(tx, i, "release.revoke", release.ID, q.Reason)
	})
}

func pauseRevokedReleases(tx *sql.Tx, tenant string) error {
	if _, err := tx.Exec(`UPDATE rollouts SET state='paused',version=version+1,pause_reason='RELEASE_REVOKED'
		WHERE tenant=$1 AND state='active' AND release_id IN (SELECT id FROM releases WHERE tenant=$1 AND state='revoked')`, tenant); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE tasks SET resource_version=resource_version+1,cancel=1,status=CASE WHEN status='queued' THEN 'canceled' ELSE status END
		WHERE tenant=$1 AND release_id IN (SELECT id FROM releases WHERE tenant=$1 AND state='revoked')
		AND status IN ('queued','leased','running','waiting_user')`, tenant)
	return err
}

func approvedEnvironment(m protocol.ReleaseManifest, os, arch, build, agent string) bool {
	return agent != "" && m.DeployerFor(os, arch).Version == agent &&
		slices.ContainsFunc(m.Spec.Support, func(s protocol.OSSupport) bool { return s.Matches(os, arch, build) })
}

func normalizedScope(scope string) bool {
	return scope == "configuration" || scope == "skills" || scope == "configuration_and_skills"
}
