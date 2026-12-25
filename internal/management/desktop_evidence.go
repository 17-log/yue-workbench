package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const desktopEvidenceSchema = ledger.DesktopSampleEvidenceSchema + `
ALTER TABLE desktop_sample_runs ADD COLUMN sealed INTEGER NOT NULL DEFAULT 0;
CREATE TABLE desktop_sample_evidence (
	id TEXT PRIMARY KEY, tenant TEXT NOT NULL, device TEXT NOT NULL REFERENCES devices(id),
	member TEXT NOT NULL REFERENCES members(id), run TEXT NOT NULL, input_digest TEXT NOT NULL,
	output_sha TEXT NOT NULL, config_sha TEXT NOT NULL, skill_version TEXT NOT NULL, skill_sha TEXT NOT NULL,
	os TEXT NOT NULL, arch TEXT NOT NULL, build TEXT NOT NULL, agent TEXT NOT NULL, release_id TEXT NOT NULL,
	requests INTEGER NOT NULL, charge INTEGER NOT NULL, submitted BIGINT NOT NULL,
	state TEXT NOT NULL DEFAULT 'pending', reviewer TEXT NOT NULL DEFAULT '', reviewed BIGINT NOT NULL DEFAULT 0,
	desktop_version TEXT NOT NULL DEFAULT '', reference TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '',
	UNIQUE(device,run)
);
CREATE INDEX desktop_evidence_device ON desktop_sample_evidence(tenant,device,submitted DESC,id DESC);
`

var desktopEvidenceIncomplete = fault{409, "DESKTOP_EVIDENCE_INCOMPLETE", "请在当前版本重跑桌面样例，并等该样例的请求全部结算"}

func (s *Server) submitDesktopEvidence(w http.ResponseWriter, r *http.Request, i Identity) error {
	run := r.PathValue("run")
	if !validUUID(run) {
		return notFound
	}
	var input protocol.DesktopEvidenceInput
	if err := decode(w, r, &input); err != nil {
		return err
	}
	if !protocol.IsSHA256(input.Output) || !protocol.IsSHA256(input.Config) || !protocol.IsSHA256(input.SkillDigest) ||
		!validUUID(input.SkillVersion) || !bounded(input.Agent, 64) {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	if i.TenantStatus != "active" {
		return tenantUnavailable(i.TenantStatus)
	}
	var result protocol.DesktopEvidenceSubmission
	var previous string
	digest := protocol.SHA([]byte(j(input)))
	err = tx.QueryRowContext(ctx, `SELECT id,state,input_digest FROM desktop_sample_evidence
		WHERE tenant=$1 AND device=$2 AND member=$3 AND run=$4`, i.Tenant, i.Device, i.Member, run).
		Scan(&result.ID, &result.Status, &previous)
	if err == nil {
		if previous != digest {
			return conflict
		}
		respond(w, http.StatusOK, result)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	snapshot, err := readDesktopSnapshot(ctx, tx, i.Tenant, i.Device)
	if err != nil {
		return err
	}
	if snapshot.Agent != input.Agent || (snapshot.OS != "windows" && snapshot.OS != "macos") {
		return desktopEvidenceIncomplete
	}
	if err = approvedSampleSkill(ctx, tx, i, input.SkillVersion, protocol.MeetingSkillSlug); err != nil {
		return err
	}
	var raw []byte
	if err = tx.QueryRowContext(ctx, "SELECT manifest FROM skill_versions WHERE id=$1", input.SkillVersion).Scan(&raw); err != nil {
		return err
	}
	var manifest struct {
		Digest string `json:"archive_sha256"`
	}
	if err = json.Unmarshal(raw, &manifest); err != nil || manifest.Digest != input.SkillDigest {
		return desktopEvidenceIncomplete
	}
	usage, err := filteredSampleUsage(ctx, tx, i.Tenant, i.Device, run, true)
	if err != nil {
		return err
	}
	if usage.Count < 3 || !usage.Ready() {
		return desktopEvidenceIncomplete
	}
	if snapshot.Release != "" {
		release, err := s.releaseReady(ctx, tx, i.Tenant, snapshot.Release)
		if errors.Is(err, releaseUnavailable) || errors.Is(err, sql.ErrNoRows) {
			return desktopEvidenceIncomplete
		}
		if err != nil {
			return err
		}
		if usage.Model != release.manifest.Model || usage.Price != release.manifest.Price {
			return desktopEvidenceIncomplete
		}
	}
	charge, err := strconv.ParseInt(usage.Charge, 10, 64)
	if err != nil {
		return err
	}
	sealed, err := tx.ExecContext(ctx, `UPDATE desktop_sample_runs SET sealed=1
		WHERE device=$1 AND tenant=$2 AND run=$3 AND sealed=0`, i.Device, i.Tenant, run)
	if err != nil {
		return err
	}
	if n, err := sealed.RowsAffected(); err != nil || n != 1 {
		return desktopEvidenceIncomplete
	}
	result = protocol.DesktopEvidenceSubmission{ID: uuid.NewString(), Status: "pending"}
	_, err = tx.ExecContext(ctx, `INSERT INTO desktop_sample_evidence
		(id,tenant,device,member,run,input_digest,output_sha,config_sha,skill_version,skill_sha,os,arch,build,agent,release_id,requests,charge,submitted)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		result.ID, i.Tenant, i.Device, i.Member, run, digest, input.Output, input.Config, input.SkillVersion, input.SkillDigest,
		snapshot.OS, snapshot.Arch, snapshot.Build, snapshot.Agent, snapshot.Release, usage.Settled, charge, time.Now().UnixMicro())
	if err != nil {
		return err
	}
	if err = auditMutation(tx, w, i, "desktop_evidence.submit", "desktop_evidence", result.ID, "提交设备样例回执",
		auditField("sample_run", "", run), auditField("output_sha256", "", input.Output)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, result)
	return nil
}

type desktopSnapshot struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Build   string `json:"os_build"`
	Agent   string `json:"agent_version"`
	Release string `json:"release_id,omitempty"`
}

func readDesktopSnapshot(ctx context.Context, db queryer, tenant, device string) (desktopSnapshot, error) {
	var value desktopSnapshot
	err := db.QueryRowContext(ctx, `SELECT os,arch,build,agent,applied_release FROM devices WHERE tenant=$1 AND id=$2`,
		tenant, device).Scan(&value.OS, &value.Arch, &value.Build, &value.Agent, &value.Release)
	return value, err
}

type desktopEvidenceView struct {
	ID           string `json:"id"`
	Device       string `json:"device_id"`
	Alias        string `json:"device_alias"`
	Member       string `json:"member_id"`
	Name         string `json:"member_name"`
	Run          string `json:"sample_run_id"`
	Output       string `json:"output_sha256"`
	Config       string `json:"config_sha256"`
	SkillVersion string `json:"skill_version_id"`
	SkillDigest  string `json:"skill_archive_sha256"`
	desktopSnapshot
	Status         string `json:"status"`
	DesktopVersion string `json:"desktop_version,omitempty"`
	Reference      string `json:"evidence_reference,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Requests       int    `json:"settled_count"`
	Charge         string `json:"charge_micro_cny"`
	Submitted      string `json:"submitted_at"`
	Reviewed       string `json:"reviewed_at,omitempty"`
}

const latestDesktopEvidence = `e.id=(SELECT latest.id FROM desktop_sample_evidence latest
	WHERE latest.tenant=e.tenant AND latest.device=e.device ORDER BY latest.submitted DESC,latest.id DESC LIMIT 1)`

const desktopEvidenceCurrent = `d.revoked=0 AND d.expires>$2 AND d.os=e.os AND d.arch=e.arch
	AND d.build=e.build AND d.agent=e.agent AND d.applied_release=e.release_id
	AND EXISTS(SELECT 1 FROM skill_versions v JOIN skills sk ON sk.id=v.skill
		WHERE v.id=e.skill_version AND v.state='published' AND sk.tenant=e.tenant AND sk.archived=0)
	AND (e.release_id='' OR EXISTS(SELECT 1 FROM releases r WHERE r.id=e.release_id AND r.tenant=e.tenant AND r.state='approved'))`

const desktopEvidenceQuery = `SELECT e.id,e.device,d.alias,e.member,m.name,e.run,e.output_sha,e.config_sha,e.skill_version,e.skill_sha,
	e.os,e.arch,e.build,e.agent,e.release_id,
	CASE WHEN ` + desktopEvidenceCurrent + ` THEN e.state ELSE 'stale' END,
	e.desktop_version,e.reference,e.reason,e.requests,e.charge,e.submitted,e.reviewed
	FROM desktop_sample_evidence e JOIN devices d ON d.id=e.device AND d.tenant=e.tenant AND d.member=e.member
	JOIN members m ON m.id=e.member WHERE e.tenant=$1`

func readDesktopEvidence(row interface{ Scan(...any) error }) (desktopEvidenceView, error) {
	var v desktopEvidenceView
	var charge, submitted, reviewed int64
	err := row.Scan(&v.ID, &v.Device, &v.Alias, &v.Member, &v.Name, &v.Run, &v.Output, &v.Config, &v.SkillVersion, &v.SkillDigest,
		&v.OS, &v.Arch, &v.Build, &v.Agent, &v.Release, &v.Status, &v.DesktopVersion, &v.Reference, &v.Reason,
		&v.Requests, &charge, &submitted, &reviewed)
	if err != nil {
		return v, err
	}
	v.Charge = amount(charge)
	v.Submitted = time.UnixMicro(submitted).UTC().Format(time.RFC3339Nano)
	if reviewed > 0 {
		v.Reviewed = time.UnixMicro(reviewed).UTC().Format(time.RFC3339Nano)
	}
	return v, nil
}

func (s *Server) deviceDesktopEvidence(w http.ResponseWriter, r *http.Request, i Identity) error {
	v, err := readDesktopEvidence(s.DB.QueryRowContext(r.Context(), desktopEvidenceQuery+
		" AND e.device=$3 AND (e.member=$4 OR $5) AND "+latestDesktopEvidence,
		i.Tenant, time.Now().Unix(), r.PathValue("id"), i.Member, i.Admin()))
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, v)
	return nil
}

func (s *Server) tenantDesktopEvidence(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	params := r.URL.Query()
	cursor := params.Get("cursor")
	limit := 50
	if raw := params.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			return invalid
		}
		limit = n
	}
	var before int64
	if cursor != "" {
		if !validUUID(cursor) {
			return invalid
		}
		if err := s.DB.QueryRowContext(r.Context(), "SELECT submitted FROM desktop_sample_evidence WHERE tenant=$1 AND id=$2",
			i.Tenant, cursor).Scan(&before); err != nil {
			return err
		}
	}
	rows, err := s.DB.QueryContext(r.Context(), desktopEvidenceQuery+" AND "+latestDesktopEvidence+`
		AND ($3='' OR e.submitted<$4 OR (e.submitted=$4 AND e.id<$3))
		ORDER BY e.submitted DESC,e.id DESC LIMIT $5`, i.Tenant, time.Now().Unix(), cursor, before, limit+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]desktopEvidenceView, 0)
	next := ""
	for rows.Next() {
		if len(items) == limit {
			next = items[limit-1].ID
			break
		}
		v, err := readDesktopEvidence(rows)
		if err != nil {
			return err
		}
		items = append(items, v)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
	return nil
}

func (s *Server) reviewDesktopEvidence(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var q struct {
		Decision       string `json:"decision"`
		Witnessed      bool   `json:"witnessed"`
		DesktopVersion string `json:"desktop_version"`
		Reference      string `json:"evidence_reference"`
		Reason         string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Reason = strings.TrimSpace(q.Reason)
	q.Reference = strings.TrimSpace(q.Reference)
	q.DesktopVersion = strings.TrimSpace(q.DesktopVersion)
	if !bounded(q.Reason, 500) {
		return invalid
	}
	switch q.Decision {
	case "approved":
		if !q.Witnessed || !bounded(q.Reference, 200) || !bounded(q.DesktopVersion, 64) {
			return invalid
		}
	case "rejected":
		if q.Witnessed || q.Reference != "" || q.DesktopVersion != "" {
			return invalid
		}
	default:
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		v, err := readDesktopEvidence(tx.QueryRowContext(r.Context(), desktopEvidenceQuery+
			" AND e.id=$3 AND "+latestDesktopEvidence, i.Tenant, time.Now().Unix(), id))
		if err != nil {
			return nil, err
		}
		if v.Member == i.Member {
			return nil, fault{403, "DESKTOP_SELF_REVIEW", "请由本企业其他管理员独立复核"}
		}
		if v.Status != "pending" {
			return nil, conflict
		}
		_, err = tx.ExecContext(r.Context(), `UPDATE desktop_sample_evidence
			SET state=$1,reviewer=$2,reviewed=$3,desktop_version=$4,reference=$5,reason=$6 WHERE tenant=$7 AND id=$8`,
			q.Decision, i.Member, time.Now().UnixMicro(), q.DesktopVersion, q.Reference, q.Reason, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		if err = auditMutation(tx, w, i, "desktop_evidence.review", "desktop_evidence", id, q.Reason,
			auditField("status", "pending", q.Decision), auditField("desktop_version", "", q.DesktopVersion),
			auditField("evidence_reference", "", q.Reference), auditField("output_sha256", "", v.Output)); err != nil {
			return nil, err
		}
		if q.Decision == "approved" {
			if err = s.finalizeRolloutForDevice(r.Context(), tx, w, i, v.Device, v.Release); err != nil {
				return nil, err
			}
		}
		return protocol.DesktopEvidenceSubmission{ID: id, Status: q.Decision}, nil
	})
}
