package management

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
)

type accountRecoveryStatus struct {
	Paused      bool                  `json:"paused"`
	Incident    string                `json:"incident_id,omitempty"`
	Detected    string                `json:"detected_at,omitempty"`
	Checks      *ledger.AccountChecks `json:"checks,omitempty"`
	CheckFailed bool                  `json:"check_unavailable,omitempty"`
}

func (s *Server) walletReconciliation(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return denied
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	incident, err := ledger.ReadAccountIncident(ctx, tx, i.Tenant)
	if err != nil {
		return err
	}
	status := accountRecoveryStatus{}
	if incident.ID != "" {
		status.Paused, status.Incident, status.Detected = true, incident.ID, at(incident.FirstSeen)
		if checks, err := ledger.CheckAccountInTx(ctx, tx, i.Tenant); err == nil {
			status.Checks = &checks
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			status.CheckFailed = true
		}
	}
	respond(w, http.StatusOK, status)
	return nil
}

func (s *Server) resumeWalletCharging(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return denied
	}
	var q struct {
		reviewEvidence
		Incident string `json:"incident_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Reason = strings.TrimSpace(q.Reason)
	if s.Config.SelfHosted {
		if q.Reason == "" {
			q.Reason = "自部署管理员对账恢复"
		}
		if strings.TrimSpace(q.Evidence) == "" {
			q.Evidence = protocol.SHA([]byte("self-hosted-wallet-resume:" + q.Incident + ":" + i.Member))
		}
	}
	if !validUUID(q.Incident) || !q.reviewEvidence.valid() {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		recovery := ledger.AccountRecovery{
			Tenant: i.Tenant, Incident: q.Incident, Actor: i.Member, Evidence: q.Evidence, Reason: q.Reason,
		}
		err := ledger.RestoreAccountInTx(r.Context(), tx, recovery, time.Now())
		switch {
		case errors.Is(err, ledger.ErrConflict):
			return nil, fault{409, "LEDGER_INCIDENT_CHANGED", "当前账本冻结记录已变更，请刷新后核对"}
		case errors.Is(err, ledger.ErrReconciliation):
			return nil, fault{409, "LEDGER_CHECKS_FAILED", "账本仍未通过校验，继续暂停新收费请求"}
		case err != nil:
			return nil, err
		}
		return accountRecoveryStatus{}, audit(tx, i, "wallet.reconcile.resume", q.Incident, q.Reason)
	})
}
