package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const skillTicketSchema = `
CREATE TABLE skill_download_tickets(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),skill_version TEXT NOT NULL REFERENCES skill_versions(id),
	member TEXT NOT NULL REFERENCES members(id),purpose TEXT NOT NULL,device TEXT NOT NULL,task TEXT NOT NULL,generation INTEGER NOT NULL,
	expires INTEGER NOT NULL
);
CREATE INDEX skill_download_expiration ON skill_download_tickets(expires);
`

type skillTicket struct {
	id, version, purpose, device, task string
	generation                         int
	expires                            int64
}

func (s *Server) portalOrDevice(portal, device AuthHandler) http.HandlerFunc {
	portalHP, deviceHP := s.portal(portal), s.device(device)
	return func(w http.ResponseWriter, r *http.Request) {
		if bearer(r) != "" {
			deviceHP(w, r)
			return
		}
		portalHP(w, r)
	}
}

func (s *Server) permittedSkillTask(ctx context.Context, db queryer, i Identity, version, task string, generation int) (int, int64, error) {
	now := time.Now().Unix()
	var act, locked, release, scope string
	var current int
	var end int64
	err := db.QueryRowContext(ctx, `SELECT action,skill,release_id,rollback_scope,generation,expires
		FROM tasks WHERE id=$1 AND tenant=$2 AND device=$3 AND member=$4 AND expires>$5 AND lease_until>$5
		AND cancel=0 AND status IN ('leased','running','waiting_user')`, task, i.Tenant, i.Device, i.Member, now).
		Scan(&act, &locked, &release, &scope, &current, &end)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fault{409, "LEASE_LOST", "技能下载租约已失效"}
	}
	if err != nil {
		return 0, 0, err
	}
	if generation > 0 && generation != current {
		return 0, 0, conflict
	}
	switch act {
	case "install_skill", "rollback_managed_state":
		if release == "" {
			if locked != version {
				return 0, 0, notFound
			}
			return current, end, nil
		}
		if act != "rollback_managed_state" || (scope != "skills" && scope != "configuration_and_skills") {
			return 0, 0, notFound
		}
	case "apply_release":
	default:
		return 0, 0, notFound
	}
	r, err := s.leasedRelease(ctx, db, i, task, current)
	if err != nil {
		return 0, 0, err
	}
	if !slices.ContainsFunc(r.manifest.Skills, func(v protocol.ReleaseSkill) bool { return v.ID == version }) {
		return 0, 0, notFound
	}
	return current, end, nil
}

func skillDeliveryMetadata(ctx context.Context, db queryer, i Identity, version, purpose string) (string, error) {
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT v.manifest FROM skill_versions v JOIN skills s ON s.id=v.skill
		WHERE v.id=$1 AND s.tenant=$2 AND v.state='published' AND s.archived=0 AND v.signature IS NOT NULL AND
		(($3='install' AND `+visibleDepartment(4)+`) OR
		 ($3='export' AND (v.author=$5 OR $6)))`, version, i.Tenant, purpose, i.Department, i.Member, i.Admin()).Scan(&raw)
	if err != nil {
		return "", err
	}
	var m struct {
		Digest string `json:"archive_sha256"`
	}
	if err = json.Unmarshal(raw, &m); err != nil || !protocol.IsSHA256(m.Digest) {
		return "", conflict
	}
	return m.Digest, nil
}

func (s *Server) putSkillTicket(ctx context.Context, tx *sql.Tx, i Identity, t skillTicket) (protocol.DownloadTicket, error) {
	t.id = uuid.NewString()
	sum, err := skillDeliveryMetadata(ctx, tx, i, t.version, t.purpose)
	if err != nil {
		return protocol.DownloadTicket{}, err
	}
	if _, err = tx.Exec(`INSERT INTO skill_download_tickets(id,tenant,skill_version,member,purpose,device,task,generation,expires)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, t.id, i.Tenant, t.version, i.Member, t.purpose, t.device, t.task, t.generation, t.expires); err != nil {
		return protocol.DownloadTicket{}, err
	}
	base := s.Config.PublicURL + "/skill-download/" + t.id
	return protocol.DownloadTicket{ID: t.id, Artifact: t.version, Archive: base + "/archive", Manifest: base + "/manifest",
		Signature: base + "/signature", Digest: sum, Expiry: time.Unix(t.expires, 0).UTC()}, nil
}

func (s *Server) skillInstallTicket(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Purpose string `json:"purpose"`
		Device  string `json:"device_id"`
		Task    string `json:"task_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Purpose != "install" || q.Device != i.Device || !validUUID(q.Task) || !validUUID(r.PathValue("id")) {
		return invalid
	}
	gen := 0
	if r.URL.Query().Has("generation") {
		var err error
		gen, err = releaseGeneration(r)
		if err != nil {
			return err
		}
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
	version := r.PathValue("id")
	current, expiry, err := s.permittedSkillTask(ctx, tx, i, version, q.Task, gen)
	if err != nil {
		return err
	}
	ticket, err := s.putSkillTicket(ctx, tx, i, skillTicket{version: version, purpose: q.Purpose, device: i.Device,
		task: q.Task, generation: current, expires: min(time.Now().Unix()+300, expiry)})
	if err != nil {
		return err
	}
	if err = audit(tx, i, "skill.install.ticket", version, q.Task); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, ticket)
	return nil
}

func (s *Server) skillExportTicket(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Purpose string `json:"purpose"`
		Reason  string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Purpose != "export" || !bounded(q.Reason, 2000) || !validUUID(r.PathValue("id")) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		version := r.PathValue("id")
		ticket, err := s.putSkillTicket(r.Context(), tx, i, skillTicket{version: version, purpose: "export", expires: time.Now().Unix() + 300})
		if err != nil {
			return nil, err
		}
		return ticket, audit(tx, i, "skill.export.ticket", version, q.Reason)
	})
}

func (s *Server) skillDownload(purpose string) AuthHandler {
	return func(w http.ResponseWriter, r *http.Request, i Identity) error {
		ctx := r.Context()
		var t skillTicket
		err := s.DB.QueryRowContext(ctx, `SELECT id,skill_version,device,task,generation FROM skill_download_tickets
			WHERE id=$1 AND tenant=$2 AND member=$3 AND purpose=$4 AND expires>$5`,
			r.PathValue("id"), i.Tenant, i.Member, purpose, time.Now().Unix()).Scan(&t.id, &t.version, &t.device, &t.task, &t.generation)
		if err != nil {
			return err
		}
		if purpose == "install" {
			if t.device != i.Device {
				return notFound
			}
			if _, _, err = s.permittedSkillTask(ctx, s.DB, i, t.version, t.task, t.generation); err != nil {
				return err
			}
		}
		part := r.PathValue("part")
		field, format := "", "application/json"
		switch part {
		case "archive":
			field, format = "v.archive", "application/zip"
		case "manifest":
			field = "v.manifest"
		case "signature":
			field = "v.signature"
		default:
			return notFound
		}
		var body []byte
		err = s.DB.QueryRowContext(ctx, `SELECT `+field+` FROM skill_versions v JOIN skills s ON s.id=v.skill
			WHERE v.id=$1 AND s.tenant=$2 AND v.state='published' AND s.archived=0 AND v.signature IS NOT NULL AND
			(($3='install' AND `+visibleDepartment(4)+`) OR ($3='export' AND (v.author=$5 OR $6)))`,
			t.version, i.Tenant, purpose, i.Department, i.Member, i.Admin()).Scan(&body)
		if err != nil {
			return err
		}
		if part == "archive" {
			w.Header().Set("Content-Disposition", `attachment; filename="skill.zip"`)
		}
		w.Header().Set("Content-Type", format)
		_, _ = w.Write(body)
		return nil
	}
}
