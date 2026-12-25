package management

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const releaseSchema = `
CREATE TABLE release_artifacts(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),kind TEXT NOT NULL,version TEXT NOT NULL,
	display_name TEXT NOT NULL,sha256 TEXT NOT NULL,size_bytes INTEGER NOT NULL,license_ref TEXT NOT NULL,source_ref TEXT NOT NULL,
	state TEXT NOT NULL,record_version INTEGER NOT NULL DEFAULT 1,creator TEXT NOT NULL REFERENCES members(id),
	created INTEGER NOT NULL,upload_expires INTEGER NOT NULL,integrity TEXT NOT NULL DEFAULT '',metadata TEXT NOT NULL DEFAULT '',
	review_reports TEXT NOT NULL DEFAULT '[]',UNIQUE(tenant,kind,version,sha256)
);
CREATE TABLE releases(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),version TEXT NOT NULL,state TEXT NOT NULL,
	manifest BLOB NOT NULL,signature BLOB NOT NULL,digest TEXT NOT NULL,created INTEGER NOT NULL,
	creator TEXT NOT NULL REFERENCES members(id),UNIQUE(tenant,version)
);
CREATE TABLE release_components(
	release_id TEXT NOT NULL REFERENCES releases(id),artifact TEXT NOT NULL REFERENCES release_artifacts(id),
	PRIMARY KEY(release_id,artifact)
);
CREATE INDEX release_components_artifact ON release_components(artifact);
CREATE TABLE rollouts(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),release_id TEXT NOT NULL REFERENCES releases(id),
	creator TEXT NOT NULL REFERENCES members(id),stage TEXT NOT NULL,state TEXT NOT NULL,version INTEGER NOT NULL DEFAULT 1,
	created INTEGER NOT NULL,stage_started INTEGER NOT NULL,pause_reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE rollout_targets(
	rollout TEXT NOT NULL REFERENCES rollouts(id),device TEXT NOT NULL REFERENCES devices(id),stage TEXT NOT NULL,
	environment TEXT NOT NULL,task TEXT NOT NULL UNIQUE REFERENCES tasks(id),PRIMARY KEY(rollout,device)
);
CREATE TABLE rollout_incidents(
	id TEXT PRIMARY KEY,rollout TEXT NOT NULL REFERENCES rollouts(id),kind TEXT NOT NULL,source TEXT NOT NULL,
	reason TEXT NOT NULL,created INTEGER NOT NULL,resolved INTEGER NOT NULL DEFAULT 0,UNIQUE(rollout,source)
);
CREATE TABLE artifact_tickets(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL,artifact TEXT NOT NULL REFERENCES release_artifacts(id),task TEXT NOT NULL REFERENCES tasks(id),
	device TEXT NOT NULL REFERENCES devices(id),generation INTEGER NOT NULL,expires INTEGER NOT NULL
);
CREATE INDEX artifact_ticket_expiry ON artifact_tickets(expires);
ALTER TABLE tasks ADD COLUMN release_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN rollout_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN rollback_scope TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN desired_release TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN applied_release TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN observed_release TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN release_verified_at INTEGER NOT NULL DEFAULT 0;
`

type artifactInput struct {
	Kind    string `json:"kind"`
	Name    string `json:"display_name"`
	Version string `json:"version"`
	Digest  string `json:"sha256"`
	Size    int64  `json:"size_bytes"`
	License string `json:"license_reference"`
	Source  string `json:"source_reference"`
}
type artifactRow struct {
	protocol.Artifact
	Name, Tenant, Creator, Integrity, Metadata string
	UploadExpiry                               int64
}
type uploadInfo struct {
	ID     string `json:"upload_id"`
	URL    string `json:"upload_url"`
	Method string `json:"method"`
	Expiry string `json:"expires_at"`
	Max    int64  `json:"max_size_bytes"`
	Type   string `json:"content_type"`
	Digest string `json:"expected_sha256"`
}
type artifactCreation struct {
	Artifact protocol.Artifact `json:"artifact"`
	Upload   uploadInfo        `json:"upload"`
}

func (i Identity) ReleaseOperator() bool { return i.Role == "release" }

func readArtifact(ctx context.Context, db queryer, tenant, id string) (artifactRow, error) {
	var a artifactRow
	err := db.QueryRowContext(ctx, `SELECT id,kind,version,sha256,size_bytes,state,record_version,display_name,
		tenant,creator,integrity,metadata,upload_expires FROM release_artifacts WHERE tenant=$1 AND id=$2`, tenant, id).
		Scan(&a.ID, &a.Kind, &a.Version, &a.SHA256, &a.Size, &a.Status, &a.RecordVersion,
			&a.Name, &a.Tenant, &a.Creator, &a.Integrity, &a.Metadata, &a.UploadExpiry)
	return a, err
}
func validUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}
func bounded(value string, max int) bool {
	return value == strings.TrimSpace(value) && value != "" && len(value) <= max && !strings.ContainsAny(value, "\x00\r\n")
}
func validateArtifact(a artifactInput) bool {
	if !bounded(a.Name, 360) || !bounded(a.Version, 128) || !bounded(a.License, 500) || !bounded(a.Source, 500) ||
		!protocol.IsSHA256(a.Digest) || a.Size < 1 || a.Size > artifactstore.MaxSize {
		return false
	}
	switch a.Kind {
	case "deployer", "client", "runtime":
		return true
	case "configuration", "test_report":
		return a.Size <= artifactstore.MaxMetadata
	default:
		return false
	}
}

func (s *Server) uploadURL(a artifactRow) string {
	signature := s.signURL([]byte("YUE/artefact-upload/v1\x00" + a.ID + "\x00" + a.Tenant + "\x00" + strconv.FormatInt(a.UploadExpiry, 10)))
	return s.Config.PublicURL + "/artifact-upload/" + a.Tenant + "/" + a.ID + "?signature=" + base64.RawURLEncoding.EncodeToString(signature)
}
func (s *Server) createArtifact(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q artifactInput
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validateArtifact(q) {
		return invalid
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		now := time.Now()
		rec := artifactRow{Artifact: protocol.Artifact{ID: uuid.NewString(), Kind: q.Kind, Version: q.Version, SHA256: q.Digest, Size: q.Size, Status: "quarantined", RecordVersion: 1},
			Tenant: i.Tenant, UploadExpiry: now.Add(15 * time.Minute).Unix()}
		res, err := tx.Exec(`INSERT INTO release_artifacts(id,tenant,kind,version,display_name,sha256,size_bytes,license_ref,source_ref,state,creator,created,upload_expires)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'quarantined',$10,$11,$12) ON CONFLICT DO NOTHING`,
			rec.ID, i.Tenant, q.Kind, q.Version, q.Name, q.Digest, q.Size, q.License, q.Source, i.Member, now.Unix(), rec.UploadExpiry)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil, conflict
		}
		if err = audit(tx, i, "artifact.create", rec.ID, q.Digest); err != nil {
			return nil, err
		}
		return artifactCreation{rec.Artifact, uploadInfo{rec.ID, s.uploadURL(rec), "PUT", at(rec.UploadExpiry), q.Size, "application/octet-stream", q.Digest}}, nil
	})
}

func (s *Server) renewArtifactUpload(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	id := r.PathValue("id")
	return s.mutate(w, r, i, map[string]string{"id": id}, func(tx *sql.Tx) (any, error) {
		a, err := readArtifact(r.Context(), tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		if a.Status != "quarantined" || a.Creator != i.Member {
			return nil, conflict
		}
		a.UploadExpiry = time.Now().Add(15 * time.Minute).Unix()
		if _, err = tx.Exec("UPDATE release_artifacts SET upload_expires=$1 WHERE tenant=$2 AND id=$3", a.UploadExpiry, i.Tenant, id); err != nil {
			return nil, err
		}
		return uploadInfo{a.ID, s.uploadURL(a), "PUT", at(a.UploadExpiry), a.Size, "application/octet-stream", a.SHA256}, nil
	})
}

func (s *Server) uploadArtifact(w http.ResponseWriter, r *http.Request) error {
	tenant, id := r.PathValue("tenant"), r.PathValue("id")
	if !validUUID(tenant) || !validUUID(id) {
		return notFound
	}
	a, err := readArtifact(r.Context(), s.DB, tenant, id)
	if err != nil {
		return err
	}
	signature, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("signature"))
	signed := []byte("YUE/artefact-upload/v1\x00" + a.ID + "\x00" + a.Tenant + "\x00" + strconv.FormatInt(a.UploadExpiry, 10))
	if err != nil || a.UploadExpiry <= time.Now().Unix() || !s.verifyURL(signed, signature) {
		return denied
	}
	if a.Status != "quarantined" {
		return conflict
	}
	if err = activePublisher(r.Context(), s.DB, tenant, a.Creator); err != nil {
		return err
	}
	if r.ContentLength >= 0 && r.ContentLength != a.Size {
		return invalid
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Minute))
	file, err := artifactstore.Stage(filepath.Join(s.artifactDir, ".incoming"), http.MaxBytesReader(w, r.Body, a.Size+1), a.Size, a.SHA256)
	if errors.Is(err, artifactstore.ErrIntegrity) {
		return fault{422, "ARTIFACT_DIGEST_MISMATCH", "上传的内容与登记摘要或长度不符"}
	}
	if err != nil {
		return err
	}
	defer file.Discard()
	meta, err := s.verifyArtifactMetadata(a, file.File)
	if err != nil {
		return err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err = s.blobs.Put(r.Context(), tenant, a.SHA256, file.File, a.Size); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(r.Context(), tx, "tenant", tenant); err != nil {
		return err
	}
	current, err := readArtifact(r.Context(), tx, tenant, id)
	if err != nil {
		return err
	}
	if current.Status != "quarantined" || current.UploadExpiry != a.UploadExpiry || current.UploadExpiry <= time.Now().Unix() {
		return conflict
	}
	if err = activePublisher(r.Context(), tx, tenant, a.Creator); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE release_artifacts SET state='verified',record_version=record_version+1,integrity=$1,metadata=$2
		WHERE tenant=$3 AND id=$4`, file.Integrity, meta, tenant, id); err != nil {
		return err
	}
	if err = audit(tx, Identity{Tenant: tenant, Member: a.Creator}, "artifact.verify", id, a.SHA256); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func activePublisher(ctx context.Context, db queryer, tenant, member string) error {
	var proof int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM members m JOIN tenants t ON t.id=m.tenant WHERE
		m.id=$1 AND m.tenant=$2 AND m.role='release' AND m.active=1 AND t.active=1`, member, tenant).Scan(&proof)
	if errors.Is(err, sql.ErrNoRows) {
		return denied
	}
	return err
}

func strictArtifactJSON(r io.Reader, dest any) error {
	d := json.NewDecoder(io.LimitReader(r, artifactstore.MaxMetadata+1))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("unexpected additional JSON")
	}
	return nil
}
func (s *Server) verifyArtifactMetadata(a artifactRow, r io.Reader) (string, error) {
	switch a.Kind {
	case "configuration":
		var config protocol.ManagedConfiguration
		if strictArtifactJSON(r, &config) != nil || !config.Valid() {
			return "", fault{422, "RELEASE_CONFIGURATION_INVALID", "配置含不受支持的适配器、字段或配置值"}
		}
		return j(config), nil
	case "test_report":
		var report protocol.CompatibilityEvidence
		if strictArtifactJSON(r, &report) != nil || !validEvidence(report, s.Config.Demo) {
			return "", fault{422, "RELEASE_EVIDENCE_INVALID", "验证报告不满足发布证据格式"}
		}
		return j(report), nil
	default:
		return "", nil
	}
}

func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	return s.queryList(w, `SELECT id,kind,version,display_name,sha256,size_bytes,state AS status,record_version
		FROM release_artifacts WHERE tenant=$1 ORDER BY created DESC,id DESC LIMIT 100`, i.Tenant)
}
func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	a, err := readArtifact(r.Context(), s.DB, i.Tenant, r.PathValue("id"))
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(a.Artifact))
	return nil
}
func (s *Server) completeArtifactUpload(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return s.completeSkillUpload(w, r, i)
	}
	var q struct {
		Digest string `json:"actual_sha256"`
		Size   int64  `json:"size_bytes"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	id := r.PathValue("id")
	return s.mutateStatus(w, r, i, q, 202, func(tx *sql.Tx) (any, error) {
		a, err := readArtifact(r.Context(), tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		if a.Creator != i.Member || a.Status != "verified" || a.SHA256 != q.Digest || a.Size != q.Size {
			return nil, conflict
		}
		return map[string]any{"upload_id": id, "status": "verified", "artifact_id": id, "error_code": nil}, nil
	})
}

func (s *Server) approveArtifact(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Digest  string   `json:"expected_sha256"`
		Reports []string `json:"test_report_ids"`
		Reason  string   `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	version, err := matchVersion(r)
	if err != nil || !validIDList(q.Reports, 1, 100) || !bounded(q.Reason, 2000) || !protocol.IsSHA256(q.Digest) {
		return invalid
	}
	return s.mutate(w, r, i, []any{q, version}, func(tx *sql.Tx) (any, error) {
		a, err := readArtifact(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if a.RecordVersion != version || a.Status != "verified" || a.SHA256 != q.Digest || a.Kind == "test_report" {
			return nil, conflict
		}
		reports, err := s.reportsFor(r.Context(), tx, i.Tenant, q.Reports)
		if err != nil {
			return nil, err
		}
		if !coveredArtifact(reports, a.SHA256) {
			return nil, fault{422, "ARTIFACT_NOT_VERIFIED", "测试报告未覆盖该制品摘要"}
		}
		if _, err = tx.Exec("UPDATE release_artifacts SET state='approved',record_version=record_version+1,review_reports=$1 WHERE tenant=$2 AND id=$3", j(q.Reports), i.Tenant, a.ID); err != nil {
			return nil, err
		}
		a.Status, a.RecordVersion = "approved", a.RecordVersion+1
		return a.Artifact, audit(tx, i, "artifact.approve", a.ID, q.Reason)
	})
}
func (s *Server) revokeArtifact(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	version, err := matchVersion(r)
	if err != nil || !bounded(q.Reason, 2000) {
		return invalid
	}
	return s.mutate(w, r, i, []any{q, version}, func(tx *sql.Tx) (any, error) {
		a, err := readArtifact(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if a.RecordVersion != version || a.Status == "revoked" {
			return nil, conflict
		}
		if _, err = tx.Exec("UPDATE release_artifacts SET state='revoked',record_version=record_version+1 WHERE tenant=$1 AND id=$2", i.Tenant, a.ID); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(`UPDATE releases SET state='revoked' WHERE tenant=$1 AND id IN
			(SELECT release_id FROM release_components WHERE artifact=$2)`, i.Tenant, a.ID); err != nil {
			return nil, err
		}
		if err = pauseRevokedReleases(tx, i.Tenant); err != nil {
			return nil, err
		}
		a.Status, a.RecordVersion = "revoked", a.RecordVersion+1
		return a.Artifact, audit(tx, i, "artifact.revoke", a.ID, q.Reason)
	})
}

func constantDigest(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
