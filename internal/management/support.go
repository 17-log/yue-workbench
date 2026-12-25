package management

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const supportSchema = `
CREATE TABLE support_cases(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),device TEXT NOT NULL REFERENCES devices(id),
	member TEXT NOT NULL REFERENCES members(id),opened_by TEXT NOT NULL REFERENCES members(id),source_task TEXT NOT NULL UNIQUE REFERENCES tasks(id),
	error_code TEXT NOT NULL,environment TEXT NOT NULL,deployer TEXT NOT NULL,client TEXT NOT NULL,state TEXT NOT NULL,
	first_seen INTEGER NOT NULL,updated INTEGER NOT NULL,verify_task TEXT NOT NULL DEFAULT '',verified_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX support_cases_lookup ON support_cases(tenant,device,error_code,environment,first_seen);
CREATE TABLE support_case_grants(
	support_case TEXT NOT NULL REFERENCES support_cases(id),operator TEXT NOT NULL REFERENCES members(id),
	grant_by TEXT NOT NULL REFERENCES members(id),expires INTEGER NOT NULL,PRIMARY KEY(support_case,operator)
);
CREATE TABLE support_diagnostic_packages(
	id TEXT PRIMARY KEY,support_case TEXT NOT NULL REFERENCES support_cases(id),task TEXT NOT NULL UNIQUE REFERENCES tasks(id),
	profile TEXT NOT NULL,sha256 TEXT NOT NULL,size_bytes INTEGER NOT NULL,created INTEGER NOT NULL,expires INTEGER NOT NULL,
	deleted INTEGER NOT NULL DEFAULT 0,purged INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX support_diagnostic_expiry ON support_diagnostic_packages(expires,purged);
CREATE TABLE support_diagnostic_tickets(
	id TEXT PRIMARY KEY,package_id TEXT NOT NULL REFERENCES support_diagnostic_packages(id),member TEXT NOT NULL REFERENCES members(id),
	expires INTEGER NOT NULL
);
CREATE INDEX support_ticket_expiry ON support_diagnostic_tickets(expires);
ALTER TABLE tasks ADD COLUMN support_case TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN diagnostic_profile TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN failure_environment TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN failure_deployer TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN failure_client TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN failure_at INTEGER NOT NULL DEFAULT 0;
`

const diagnosticLifetime = 7 * 24 * time.Hour

var diagnosticGone = fault{410, "DIAGNOSTIC_EXPIRED", "诊断包已删除或超过保留期"}
var diagnosticCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,79}$`)

type supportCase struct {
	ID          string                     `json:"case_id"`
	Device      string                     `json:"device_id"`
	Source      string                     `json:"source_task_id"`
	Error       string                     `json:"error_code"`
	Environment string                     `json:"environment"`
	Deployer    string                     `json:"deployer_version"`
	Client      string                     `json:"client_version"`
	Status      string                     `json:"status"`
	FirstSeen   string                     `json:"first_seen_at"`
	Verified    *string                    `json:"verified_at"`
	Failure     protocol.DiagnosticFailure `json:"failure"`
	member      string
	verifyTask  string
}

func (i Identity) SupportOperator() bool { return i.Role == "support" }

func (s *Server) AddSupportOperator(tenant, name, code, email string) error {
	return s.addOperator(tenant, name, "support", code, email)
}

func supportRead(ctx context.Context, db queryer, i Identity, id string) (supportCase, error) {
	var c supportCase
	var first, verified int64
	var stage string
	err := db.QueryRowContext(ctx, `SELECT c.id,c.device,c.source_task,c.error_code,c.environment,c.deployer,c.client,c.state,c.first_seen,c.verified_at,c.member,c.verify_task,t.stage
		FROM support_cases c JOIN tasks t ON t.id=c.source_task WHERE c.id=$1 AND c.tenant=$2 AND ($3 OR c.member=$4 OR ($5 AND EXISTS(
		SELECT 1 FROM support_case_grants g WHERE g.support_case=c.id AND g.operator=$4 AND g.expires>$6)))`,
		id, i.Tenant, i.Admin(), i.Member, i.SupportOperator(), time.Now().Unix()).Scan(
		&c.ID, &c.Device, &c.Source, &c.Error, &c.Environment, &c.Deployer, &c.Client, &c.Status, &first, &verified, &c.member, &c.verifyTask, &stage)
	c.Failure = protocol.DescribeDiagnosticFailure(c.Error, stage, c.Source)
	c.FirstSeen = at(first)
	if verified != 0 {
		value := at(verified)
		c.Verified = &value
	}
	return c, err
}

func (s *Server) listSupportCases(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.queryList(w, `SELECT c.id AS case_id,c.device AS device_id,d.alias AS device_alias,c.error_code,c.environment,c.deployer AS deployer_version,
		c.client AS client_version,c.state AS status,c.first_seen AS created FROM support_cases c JOIN devices d ON d.id=c.device
		WHERE c.tenant=$1 AND ($2 OR c.member=$3 OR ($4 AND EXISTS(SELECT 1 FROM support_case_grants g
			WHERE g.support_case=c.id AND g.operator=$3 AND g.expires>$5)))
		ORDER BY c.updated DESC,c.id LIMIT 100`, i.Tenant, i.Admin(), i.Member, i.SupportOperator(), time.Now().Unix())
}

func (s *Server) supportFailures(w http.ResponseWriter, r *http.Request, i Identity) error {
	now := time.Now().Unix()
	return s.queryList(w, `WITH failures AS (
		SELECT t.id,t.device,d.alias,t.err,
		COALESCE(NULLIF(t.failure_environment,''),d.os||'/'||d.arch||'/'||d.build) AS environment,
		CASE WHEN t.failure_at<>0 THEN t.failure_deployer ELSE d.agent END AS deployer_version,
		CASE WHEN t.failure_at<>0 THEN t.failure_client ELSE d.client END AS client_version,
		COALESCE(NULLIF(t.failure_at,0),t.created) AS seen
		FROM tasks t JOIN devices d ON d.id=t.device WHERE t.tenant=$1 AND t.status='failed' AND t.err<>''
		AND ($2 OR t.member=$3 OR ($4 AND EXISTS(SELECT 1 FROM support_cases c JOIN support_case_grants g ON g.support_case=c.id
			WHERE c.source_task=t.id AND c.tenant=t.tenant AND g.operator=$3 AND g.expires>$5)))
	), groups AS (
		SELECT failures.*,COUNT(*) OVER (PARTITION BY device,err,environment,deployer_version,client_version) AS total,
		MIN(seen) OVER (PARTITION BY device,err,environment,deployer_version,client_version) AS created,
		ROW_NUMBER() OVER (PARTITION BY device,err,environment,deployer_version,client_version ORDER BY seen DESC,id DESC) AS row_number
		FROM failures
	)
	SELECT device AS device_id,alias AS device_alias,err AS error_code,environment,deployer_version,client_version,total,created,id AS source_task_id
	FROM groups WHERE row_number=1 ORDER BY created DESC,id LIMIT 100`, i.Tenant, i.Admin(), i.Member, i.SupportOperator(), now)
}

func (s *Server) getSupportCase(w http.ResponseWriter, r *http.Request, i Identity) error {
	c, err := supportRead(r.Context(), s.DB, i, r.PathValue("id"))
	if err != nil {
		return err
	}
	respond(w, 200, c)
	return nil
}

func (s *Server) openSupportCase(w http.ResponseWriter, r *http.Request, i Identity) error {
	if i.SupportOperator() || i.ReleaseOperator() || i.Role == "finance" {
		return denied
	}
	var q struct {
		Source string `json:"source_task_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validUUID(q.Source) {
		return invalid
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		var device, member, code, environment, agent, client string
		var first int64
		err := tx.QueryRow(`SELECT t.device,t.member,t.err,COALESCE(NULLIF(t.failure_environment,''),d.os||'/'||d.arch||'/'||d.build),
			CASE WHEN t.failure_at<>0 THEN t.failure_deployer ELSE d.agent END,CASE WHEN t.failure_at<>0 THEN t.failure_client ELSE d.client END,
			COALESCE(NULLIF(t.failure_at,0),(SELECT MIN(e.created) FROM task_events e WHERE e.task=t.id AND e.state='failed'),t.created)
			FROM tasks t JOIN devices d ON d.id=t.device WHERE t.tenant=$1 AND t.id=$2 AND t.status='failed'
			AND (t.member=$3 OR $4)`, i.Tenant, q.Source, i.Member, i.Admin()).Scan(&device, &member, &code, &environment, &agent, &client, &first)
		if err != nil {
			return nil, err
		}
		if !diagnosticCode.MatchString(code) {
			code = "LOCAL_ACTION_FAILED"
		}
		id := uuid.NewString()
		result, err := tx.Exec(`INSERT INTO support_cases(id,tenant,device,member,opened_by,source_task,error_code,environment,deployer,client,state,first_seen,updated)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'open',$11,$12) ON CONFLICT DO NOTHING`, id, i.Tenant, device, member, i.Member, q.Source,
			code, environment, agent, client, first, time.Now().Unix())
		if err != nil {
			return nil, err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			if err = tx.QueryRow("SELECT id FROM support_cases WHERE tenant=$1 AND source_task=$2", i.Tenant, q.Source).Scan(&id); err != nil {
				return nil, err
			}
			return supportRead(r.Context(), tx, i, id)
		}
		if err = auditMutation(tx, w, i, "support.open", "support_case", id, "", auditField("error_code", "", code)); err != nil {
			return nil, err
		}
		return supportRead(r.Context(), tx, i, id)
	})
}

func (s *Server) supportOperators(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	return s.queryList(w, "SELECT id AS operator_id,name AS display_name FROM members WHERE tenant=$1 AND role='support' AND active=1 ORDER BY name,id LIMIT 100", i.Tenant)
}

func (s *Server) supportGrant(revoke bool) AuthHandler {
	return func(w http.ResponseWriter, r *http.Request, i Identity) error {
		if !i.Admin() {
			return denied
		}
		var q struct {
			Operator string `json:"operator_id"`
			Reason   string `json:"reason"`
			Hours    int    `json:"expires_in_hours,omitempty"`
		}
		if err := decode(w, r, &q); err != nil {
			return err
		}
		if !validUUID(q.Operator) || !bounded(q.Reason, 500) || (!revoke && (q.Hours < 1 || q.Hours > 168)) || (revoke && q.Hours != 0) {
			return invalid
		}
		return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
			c, err := supportRead(r.Context(), tx, i, r.PathValue("id"))
			if err != nil {
				return nil, err
			}
			var prior int64
			err = tx.QueryRow("SELECT expires FROM support_case_grants WHERE support_case=$1 AND operator=$2", c.ID, q.Operator).Scan(&prior)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			var previous, priorOperator string
			if prior != 0 {
				previous, priorOperator = at(prior), q.Operator
			}
			if revoke {
				if _, err = tx.Exec("DELETE FROM support_case_grants WHERE support_case=$1 AND operator=$2", c.ID, q.Operator); err != nil {
					return nil, err
				}
				return map[string]bool{"revoked": true}, auditMutation(tx, w, i, "support.revoke", "support_case", c.ID, q.Reason,
					auditField("operator_id", priorOperator, ""), auditField("expires_at", previous, ""))
			}
			var id string
			if err = tx.QueryRow("SELECT id FROM members WHERE id=$1 AND tenant=$2 AND role='support' AND active=1", q.Operator, i.Tenant).Scan(&id); err != nil {
				return nil, err
			}
			exp := time.Now().Add(time.Duration(q.Hours) * time.Hour).Unix()
			if _, err = tx.Exec(`INSERT INTO support_case_grants(support_case,operator,grant_by,expires) VALUES($1,$2,$3,$4)
				ON CONFLICT(support_case,operator) DO UPDATE SET grant_by=excluded.grant_by,expires=excluded.expires`, c.ID, id, i.Member, exp); err != nil {
				return nil, err
			}
			return map[string]string{"operator_id": id, "expires_at": at(exp)}, auditMutation(tx, w, i, "support.grant", "support_case", c.ID, q.Reason,
				auditField("operator_id", priorOperator, q.Operator), auditField("expires_at", previous, at(exp)))
		})
	}
}

func (s *Server) supportTasks(action string) AuthHandler {
	return func(w http.ResponseWriter, r *http.Request, i Identity) error {
		var q struct {
			Profile string `json:"profile,omitempty"`
			Reason  string `json:"reason"`
		}
		if err := decode(w, r, &q); err != nil {
			return err
		}
		if !bounded(q.Reason, 500) || (action == "collect_diagnostics" && !protocol.ValidDiagnosticProfile(q.Profile)) ||
			(action == "validate_sample" && q.Profile != "") {
			return invalid
		}
		return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
			c, err := supportRead(r.Context(), tx, i, r.PathValue("id"))
			if err != nil {
				return nil, err
			}
			if c.Status == "recovered" {
				return nil, conflict
			}
			if action == "validate_sample" && c.Status == "verification_pending" {
				return nil, conflict
			}
			d, err := targetFor(r.Context(), tx, i.Tenant, c.Device)
			if err != nil {
				return nil, err
			}
			if d.agent != protocol.Version || d.member != c.member {
				return nil, fault{409, "DIAGNOSTIC_AGENT_UNSUPPORTED", "此设备需升级部署器后才能处理工单"}
			}
			now, id := time.Now().Unix(), uuid.NewString()
			_, err = tx.Exec(`INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires,support_case,diagnostic_profile)
				VALUES($1,$2,$3,$4,$5,$6,'','queued',$7,$8,$9,$10)`, id, i.Tenant, c.member, c.Device, i.Member, action, now, now+24*3600, c.ID, q.Profile)
			if err != nil {
				return nil, err
			}
			if action == "validate_sample" {
				if _, err = tx.Exec("UPDATE support_cases SET state='verification_pending',verify_task=$1,updated=$2 WHERE id=$3", id, now, c.ID); err != nil {
					return nil, err
				}
			}
			return map[string]string{"task_id": id, "state": "queued", "expires_at": at(now + 24*3600)}, auditMutation(tx, w, i, "support."+action, "support_case", c.ID, q.Reason)
		})
	}
}

func supportActorReady(ctx context.Context, db queryer, i Identity, task, caseID string) error {
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t JOIN support_cases c ON c.id=t.support_case
		JOIN members m ON m.id=t.creator AND m.tenant=t.tenant WHERE t.id=$1 AND c.id=$2 AND c.tenant=$3 AND c.device=$4
		AND m.active=1 AND (m.role='admin' OR m.id=c.member OR (m.role='support' AND EXISTS(
			SELECT 1 FROM support_case_grants g WHERE g.support_case=c.id AND g.operator=m.id AND g.expires>$5))))`,
		task, caseID, i.Tenant, i.Device, time.Now().Unix()).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return denied
	}
	return nil
}

func (s *Server) finishSupportTask(tx *sql.Tx, i Identity, id, caseID, action, state string, validation *protocol.Validation) error {
	switch {
	case action == "collect_diagnostics" && state == "succeeded":
		var saved bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM support_diagnostic_packages WHERE task=$1 AND support_case=$2)", id, caseID).Scan(&saved); err != nil {
			return err
		}
		if !saved {
			return conflict
		}
	case action == "validate_sample" && (state == "failed" || state == "succeeded" || state == "canceled"):
		next, verified := "open", int64(0)
		if state == "succeeded" {
			if validation == nil || !validation.Passed() {
				return invalid
			}
			next, verified = "recovered", time.Now().Unix()
		}
		res, err := tx.Exec(`UPDATE support_cases SET state=$1,verified_at=$2,updated=$3
			WHERE id=$4 AND tenant=$5 AND device=$6 AND verify_task=$7 AND state='verification_pending'`,
			next, verified, time.Now().Unix(), caseID, i.Tenant, i.Device, id)
		if err != nil {
			return err
		}
		if count, _ := res.RowsAffected(); count != 1 {
			return conflict
		}
		return audit(tx, i, "support.verify_result", caseID, next)
	}
	return nil
}

type diagnosticPackage struct {
	ID                       string `json:"package_id"`
	Profile                  string `json:"profile"`
	Digest                   string `json:"sha256"`
	Status                   string `json:"status"`
	Size                     int64  `json:"size_bytes"`
	Created                  string `json:"created_at"`
	Expiry                   string `json:"expires_at"`
	expires, deleted, purged int64
}

func readDiagnostic(ctx context.Context, db queryer, caseID, id string) (diagnosticPackage, error) {
	var rec diagnosticPackage
	var created int64
	err := db.QueryRowContext(ctx, `SELECT id,profile,sha256,size_bytes,created,expires,deleted,purged
		FROM support_diagnostic_packages WHERE support_case=$1 AND id=$2`, caseID, id).Scan(
		&rec.ID, &rec.Profile, &rec.Digest, &rec.Size, &created, &rec.expires, &rec.deleted, &rec.purged)
	rec.Created, rec.Expiry = at(created), at(rec.expires)
	rec.Status = "ready"
	if rec.deleted != 0 {
		rec.Status = "deleted"
	} else if rec.expires <= time.Now().Unix() {
		rec.Status = "expired"
	}
	return rec, err
}

func (s *Server) listDiagnostics(w http.ResponseWriter, r *http.Request, i Identity) error {
	c, err := supportRead(r.Context(), s.DB, i, r.PathValue("id"))
	if err != nil {
		return err
	}
	return s.queryList(w, `SELECT id AS package_id,profile,sha256,size_bytes,created,
		CASE WHEN deleted<>0 THEN 'deleted' WHEN expires<=$2 THEN 'expired' ELSE 'ready' END AS status,
		expires,purged FROM support_diagnostic_packages WHERE support_case=$1 ORDER BY created DESC LIMIT 50`, c.ID, time.Now().Unix())
}

func (s *Server) deleteDiagnostic(w http.ResponseWriter, r *http.Request, i Identity) error {
	if i.SupportOperator() {
		return denied
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !bounded(q.Reason, 500) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		c, err := supportRead(r.Context(), tx, i, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		p, err := readDiagnostic(r.Context(), tx, c.ID, r.PathValue("package"))
		if err != nil {
			return nil, err
		}
		if p.deleted == 0 {
			if _, err = tx.Exec("UPDATE support_diagnostic_packages SET deleted=$1 WHERE id=$2", time.Now().Unix(), p.ID); err != nil {
				return nil, err
			}
			if err = auditMutation(tx, w, i, "support.diagnostic.delete", "diagnostic", p.ID, q.Reason, auditField("status", p.Status, "deleted")); err != nil {
				return nil, err
			}
		}
		return map[string]string{"package_id": p.ID, "status": "deleted"}, nil
	})
}

func (s *Server) supportTicket(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !bounded(q.Reason, 500) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		c, err := supportRead(r.Context(), tx, i, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		p, err := readDiagnostic(r.Context(), tx, c.ID, r.PathValue("package"))
		if err != nil {
			return nil, err
		}
		if p.Status != "ready" {
			return nil, diagnosticGone
		}
		id, expire := uuid.NewString(), min(p.expires, time.Now().Unix()+300)
		if i.SupportOperator() {
			var accessExpiry int64
			if err = tx.QueryRow("SELECT expires FROM support_case_grants WHERE support_case=$1 AND operator=$2", c.ID, i.Member).Scan(&accessExpiry); err != nil {
				return nil, err
			}
			expire = min(expire, accessExpiry)
		}
		if _, err = tx.Exec("INSERT INTO support_diagnostic_tickets(id,package_id,member,expires) VALUES($1,$2,$3,$4)", id, p.ID, i.Member, expire); err != nil {
			return nil, err
		}
		return map[string]string{"ticket_id": id, "archive_url": s.Config.PublicURL + "/support-download/" + id, "sha256": p.Digest, "expires_at": at(expire)},
			auditMutation(tx, w, i, "support.diagnostic.ticket", "diagnostic", p.ID, q.Reason)
	})
}

func (s *Server) supportDownload(w http.ResponseWriter, r *http.Request, i Identity) error {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	var id, caseID string
	err = tx.QueryRow(`SELECT p.id,p.support_case FROM support_diagnostic_tickets t JOIN support_diagnostic_packages p ON p.id=t.package_id
		WHERE t.id=$1 AND t.member=$2 AND t.expires>$3`, r.PathValue("id"), i.Member, time.Now().Unix()).Scan(&id, &caseID)
	if err != nil {
		return err
	}
	if _, err = supportRead(r.Context(), tx, i, caseID); err != nil {
		return err
	}
	p, err := readDiagnostic(r.Context(), tx, caseID, id)
	if err != nil {
		return err
	}
	if p.Status != "ready" {
		return diagnosticGone
	}
	body, err := s.blobs.Open(r.Context(), p.ID, p.Digest)
	if err != nil {
		return err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, p.Size+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != p.Size || protocol.SHA(data) != p.Digest {
		return diagnosticGone
	}
	if err = auditMutation(tx, w, i, "support.diagnostic.download", "diagnostic", id, ""); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.FormatInt(p.Size, 10))
	w.Header().Set("Content-Disposition", `attachment; filename="yue-diagnostic.json"`)
	_, _ = w.Write(data)
	return nil
}

func diagnosticTask(ctx context.Context, tx *sql.Tx, i Identity, task string, generation int) (string, string, protocol.DiagnosticFailure, error) {
	var caseID, profile, code, stage, source string
	now := time.Now().Unix()
	err := tx.QueryRowContext(ctx, `SELECT c.id,t.diagnostic_profile,c.error_code,source.stage,c.source_task FROM tasks t
		JOIN support_cases c ON c.id=t.support_case AND c.tenant=t.tenant AND c.device=t.device
		JOIN tasks source ON source.id=c.source_task
		WHERE t.id=$1 AND t.device=$2 AND t.tenant=$3 AND t.generation=$4
		AND t.action='collect_diagnostics' AND t.cancel=0 AND t.status='running' AND t.lease_until>$5 AND t.expires>$5`,
		task, i.Device, i.Tenant, generation, now).Scan(&caseID, &profile, &code, &stage, &source)
	if errors.Is(err, sql.ErrNoRows) {
		err = conflict
	}
	if err == nil {
		err = supportActorReady(ctx, tx, i, task, caseID)
	}
	return caseID, profile, protocol.DescribeDiagnosticFailure(code, stage, source), err
}
