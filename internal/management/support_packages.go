package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/protocol"
)

func (s *Server) diagnosticContext(w http.ResponseWriter, r *http.Request, i Identity) error {
	generation, err := strconv.Atoi(r.URL.Query().Get("lease_generation"))
	if err != nil || generation < 1 {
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
	_, _, failure, err := diagnosticTask(ctx, tx, i, r.PathValue("id"), generation)
	if err != nil {
		return err
	}
	respond(w, 200, failure)
	return nil
}

func (s *Server) submitDiagnostic(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Generation int                       `json:"lease_generation"`
		Report     protocol.DiagnosticReport `json:"report"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Generation < 1 || !q.Report.Valid() || (q.Report.Release != "" && !validUUID(q.Report.Release)) {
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
	task := r.PathValue("id")
	caseID, profile, failure, err := diagnosticTask(ctx, tx, i, task, q.Generation)
	if err != nil {
		return err
	}
	if q.Report.Profile != profile {
		return invalid
	}
	target, err := targetFor(ctx, tx, i.Tenant, i.Device)
	if err != nil {
		return err
	}
	if q.Report.OS != target.os || q.Report.Arch != target.arch || q.Report.Build != target.build || q.Report.Deployer != target.agent {
		return invalid
	}
	if q.Report.Schema == protocol.DiagnosticSchema {
		if *q.Report.DiagnosticFailure != failure {
			return invalid
		}
	} else if target.agent == protocol.Version {
		return invalid
	}
	if q.Report.Release != "" {
		var applied string
		if err = tx.QueryRow("SELECT applied_release FROM devices WHERE id=$1", i.Device).Scan(&applied); err != nil {
			return err
		}
		if q.Report.Release != applied {
			return conflict
		}
	}
	data := j(q.Report)
	digest := protocol.SHA([]byte(data))
	now := time.Now()
	current, err := readDiagnostic(ctx, tx, caseID, task)
	if err == nil {
		if current.Digest != digest || current.Status != "ready" {
			return conflict
		}
		respond(w, 200, current)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	size := int64(len(data))
	staged, err := artifactstore.Stage(filepath.Join(s.artifactDir, ".incoming-diagnostic"), strings.NewReader(data), size, digest)
	if err != nil {
		return err
	}
	defer staged.Discard()
	if err = s.blobs.Put(ctx, task, digest, staged.File, size); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO support_diagnostic_packages(id,support_case,task,profile,sha256,size_bytes,created,expires)
		VALUES($1,$2,$1,$3,$4,$5,$6,$7)`, task, caseID, profile, digest, size, now.Unix(), now.Add(diagnosticLifetime).Unix()); err != nil {
		return err
	}
	if err = audit(tx, i, "support.diagnostic.upload", task, caseID); err != nil {
		return err
	}
	rec, err := readDiagnostic(ctx, tx, caseID, task)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 201, rec)
	return nil
}

// The catalog denies expired and deleted packages immediately. An idempotent
// sweep removes their separate objects and records the completed deletion.
func (s *Server) pruneSupport(ctx context.Context, now int64) error {
	if _, err := s.DB.ExecContext(ctx, `UPDATE support_cases SET state='open',updated=$1 WHERE state='verification_pending'
		AND EXISTS(SELECT 1 FROM tasks t WHERE t.id=support_cases.verify_task AND ((t.expires<=$1
			AND t.status IN ('queued','leased','running','waiting_user')) OR t.status='canceled'))`, now); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, "DELETE FROM support_diagnostic_tickets WHERE expires<=$1", now); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT p.id,p.sha256,c.tenant FROM support_diagnostic_packages p JOIN support_cases c ON c.id=p.support_case
		WHERE p.purged=0 AND (p.deleted<>0 OR p.expires<=$1) ORDER BY p.expires LIMIT 100`, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	type task struct{ id, digest, tenant string }
	var pending []task
	for rows.Next() {
		var p task
		if err = rows.Scan(&p.id, &p.digest, &p.tenant); err != nil {
			return err
		}
		pending = append(pending, p)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var issues error
	for _, p := range pending {
		if err = s.purgeDiagnostic(ctx, p.id, p.digest, p.tenant, now); err != nil {
			issues = errors.Join(issues, err)
		}
	}
	return issues
}

func (s *Server) purgeDiagnostic(ctx context.Context, id, digest, tenant string, when int64) error {
	if err := s.blobs.Delete(ctx, id, digest); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("UPDATE support_diagnostic_packages SET purged=$1 WHERE id=$2 AND purged=0", when, id)
	if err != nil {
		return err
	}
	if count, _ := res.RowsAffected(); count != 0 {
		if err = audit(tx, Identity{Tenant: tenant, Member: "system"}, "support.diagnostic.purged", id, ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}
