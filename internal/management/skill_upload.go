package management

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type catalogVersion struct {
	ID          string          `json:"id"`
	Skill       string          `json:"skill_id"`
	SemVer      string          `json:"semver"`
	Status      string          `json:"status"`
	ArchiveSHA  string          `json:"archive_sha256"`
	ManifestSHA string          `json:"manifest_sha256"`
	Manifest    json.RawMessage `json:"manifest"`
	Signature   json.RawMessage `json:"signature"`
	Uploaded    bool            `json:"uploaded"`
	Author      string          `json:"author_member_id"`
	Reviewer    any             `json:"reviewer_member_id"`
	Version     int64           `json:"version"`
	Created     string          `json:"created_at"`
	Published   any             `json:"published_at"`
}

type skillUpload struct {
	id, tenant, member, version, digest string
	size, expires                       int64
	uploaded                            int64
	status                              string
}

func readCatalogVersion(ctx context.Context, db queryer, i Identity, id string) (catalogVersion, error) {
	var v catalogVersion
	var manifest, signature []byte
	var reviewer string
	var archiveSize, created, published int64
	err := db.QueryRowContext(ctx, `SELECT v.id,v.skill,v.version,v.state,v.manifest,v.signature,length(v.archive),v.author,v.reviewer,
		v.record_version,v.created,v.published_at FROM skill_versions v JOIN skills s ON s.id=v.skill WHERE s.tenant=$1 AND v.id=$2
		AND (v.author=$3 OR ($4 AND v.state<>'draft') OR (s.archived=0 AND (
			(`+visibleDepartment(5)+` AND (v.state='published' OR ($6 AND v.state<>'draft')))
			OR ($7 AND v.state<>'draft' AND `+managedDepartmentSkill(5)+`))))`, i.Tenant, id, i.Member, i.Admin(), i.Department, i.Review(), i.DeptAdmin()).
		Scan(&v.ID, &v.Skill, &v.SemVer, &v.Status, &manifest, &signature, &archiveSize, &v.Author, &reviewer, &v.Version, &created, &published)
	if err != nil {
		return v, err
	}
	if v.ManifestSHA, err = skillpack.ManifestDigest(manifest); err != nil {
		return v, err
	}
	var metadata struct {
		Digest string `json:"archive_sha256"`
	}
	if err = json.Unmarshal(manifest, &metadata); err != nil {
		return v, err
	}
	v.Manifest, v.Signature = manifest, signature
	v.Uploaded, v.ArchiveSHA, v.Reviewer, v.Created = archiveSize > 0, metadata.Digest, nullable(reviewer), at(created)
	if published != 0 {
		v.Published = at(published)
	}
	return v, nil
}

func (s *Server) getCatalogVersion(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	v, err := readCatalogVersion(r.Context(), s.DB, i, r.PathValue("id"))
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(v))
	return nil
}

func readSkillUpload(ctx context.Context, db queryer, tenant, id string) (skillUpload, error) {
	var u skillUpload
	err := db.QueryRowContext(ctx, `SELECT u.id,u.tenant,u.member,u.skill_version,u.digest,u.size_bytes,u.expires,length(v.archive),v.state
		FROM skill_version_uploads u JOIN skill_versions v ON v.id=u.skill_version WHERE u.tenant=$1 AND u.id=$2`, tenant, id).
		Scan(&u.id, &u.tenant, &u.member, &u.version, &u.digest, &u.size, &u.expires, &u.uploaded, &u.status)
	return u, err
}

func (s *Server) skillUploadSignature(u skillUpload) []byte {
	return []byte("YUE/skill-upload/v1\x00" + u.tenant + "\x00" + u.id + "\x00" + strconv.FormatInt(u.expires, 10))
}
func (s *Server) skillUploadSession(u skillUpload) uploadInfo {
	signed := s.signURL(s.skillUploadSignature(u))
	return uploadInfo{u.id, s.Config.PublicURL + "/skill-upload/" + u.tenant + "/" + u.id + "?signature=" + base64.RawURLEncoding.EncodeToString(signed),
		"PUT", at(u.expires), u.size, "application/octet-stream", u.digest}
}

func (s *Server) createCatalogVersion(w http.ResponseWriter, r *http.Request, i Identity) error {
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
	manifest, err := skillpack.ParseManifest(q.Manifest)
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
		if skill.Author != i.Member {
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

func (s *Server) renewSkillUpload(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	id := r.PathValue("id")
	return s.mutate(w, r, i, map[string]string{"id": id}, func(tx *sql.Tx) (any, error) {
		u, err := readSkillUpload(r.Context(), tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		if u.member != i.Member {
			return nil, notFound
		}
		if u.status != "draft" || u.uploaded != 0 {
			return nil, conflict
		}
		u.expires = time.Now().Add(15 * time.Minute).Unix()
		if _, err = tx.Exec("UPDATE skill_version_uploads SET expires=$1 WHERE id=$2", u.expires, id); err != nil {
			return nil, err
		}
		return s.skillUploadSession(u), nil
	})
}

func skillUploaderActive(ctx context.Context, db queryer, u skillUpload) error {
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM members m JOIN tenants t ON t.id=m.tenant
		JOIN skill_versions v ON v.id=$3 AND v.author=m.id JOIN skills s ON s.id=v.skill AND s.tenant=t.id
		WHERE m.id=$1 AND t.id=$2 AND m.active=1 AND t.active=1 AND s.archived=0 AND m.role IN ('admin','dept_admin','member','reviewer'))`, u.member, u.tenant, u.version).
		Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return denied
	}
	return nil
}

func (s *Server) putSkillArchive(w http.ResponseWriter, r *http.Request) error {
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
	scanErr := inspectSkillForPublication(ctx, manifest, data)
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

func skillUploadResponse(lease skillUpload) map[string]any {
	var artifact, code any
	status := "verifying"
	switch {
	case lease.status == "rejected" && lease.uploaded == 0:
		status, code = "rejected", skillSecretDetected.code
	case lease.status == "revoked":
		status, code = "rejected", "SKILL_REVOKED"
	case lease.uploaded > 0:
		status, artifact = "verified", lease.version
	case lease.expires <= time.Now().Unix():
		status, code = "rejected", "UPLOAD_EXPIRED"
	}
	return map[string]any{"upload_id": lease.id, "status": status, "artifact_id": artifact, "error_code": code}
}

func (s *Server) completeSkillUpload(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	var q struct {
		Digest string `json:"actual_sha256"`
		Size   int64  `json:"size_bytes"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	return s.mutateStatus(w, r, i, q, 202, func(tx *sql.Tx) (any, error) {
		u, err := readSkillUpload(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if u.member != i.Member {
			return nil, notFound
		}
		if u.digest != q.Digest || u.size != q.Size || (u.uploaded != u.size && u.status != "rejected") {
			return nil, conflict
		}
		return skillUploadResponse(u), nil
	})
}

// Mark prebuilt uploads after upload verification and before review. Keep the
// supplied permissions, targets and other entries intact when updating digests.
func (s *Server) markSubmittedSkill(ctx context.Context, tx *sql.Tx, id string, manifest, archive []byte) ([]byte, error) {
	var md string
	m, err := skillpack.InspectEntriesWithOptions(manifest, archive, skillpack.InspectOptions{AllowScripts: s.Config.SelfHosted}, func(name string, data []byte) error {
		if name == "SKILL.md" {
			md = string(data)
		}
		return nil
	})
	if err != nil {
		return nil, conflict
	}
	marked := skillpack.InjectSkillMarker(md, m.Slug, m.Version)
	if marked == md {
		return archive, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		if f.Name != "SKILL.md" {
			if err := zw.Copy(f); err != nil {
				return nil, err
			}
			continue
		}
		out, err := zw.Create(f.Name)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(out, marked); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	for n := range m.Files {
		if m.Files[n].Path == "SKILL.md" {
			m.Files[n].Size, m.Files[n].Digest = int64(len(marked)), protocol.SHA([]byte(marked))
		}
	}
	m.Unpacked += int64(len(marked) - len(md))
	m.Size, m.Digest = int64(buf.Len()), protocol.SHA(buf.Bytes())
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if err := s.inspectSkillArchive(ctx, raw, buf.Bytes()); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE skill_versions SET manifest=$1,archive=$2 WHERE id=$3", raw, buf.Bytes(), id); err != nil {
		return nil, err
	}
	return buf.Bytes(), saveSkillPipelineMeta(ctx, tx, id, extractSkillPipelineMeta(raw, buf.Bytes(), "", nil, nil))
}
