package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (s *Server) AddFinance(tenant, name, code string) error {
	return s.addOperator(tenant, name, "finance", code, "")
}

func (s *Server) AddFinanceEmail(tenant, name, email string) error {
	return s.addOperator(tenant, name, "finance", "", email)
}

func (s *Server) AddReleaseOperator(tenant, name, code, email string) error {
	return s.addOperator(tenant, name, "release", code, email)
}

func (s *Server) addOperator(tenant, name, role, code, email string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("operator account requires a name")
	}
	if s.oidc == nil {
		if email != "" || len(code) < 18 {
			return errors.New("operator account requires a login code of at least 18 characters")
		}
		_, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role,login,created_at) VALUES($1,$2,$3,$4,$5,$6)",
			uuid.NewString(), tenant, name, role, protocol.SHA([]byte(code)), time.Now().Unix())
		return err
	}
	email, valid := normalizedEmail(email)
	if !valid || code != "" {
		return errors.New("OIDC operator account requires a verified email")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(context.Background(), tx, "tenant", tenant); err != nil {
		return err
	}
	id := uuid.NewString()
	if _, err = tx.Exec("INSERT INTO members(id,tenant,name,role,created_at) VALUES($1,$2,$3,$4,$5)", id, tenant, name, role, time.Now().Unix()); err != nil {
		return err
	}
	if err = attachEmail(tx, tenant, id, email); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) listTopups(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !(i.Admin() || i.Role == "finance") {
		return denied
	}
	return s.queryList(w, "SELECT id AS topup_id,amount AS amount_micro_cny,reference,status,created FROM topups WHERE tenant=$1 ORDER BY created DESC LIMIT 100", i.Tenant)
}
func (s *Server) newTopup(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		Amount    *string `json:"amount_micro_cny"`
		Reference string  `json:"reference"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	data, err := capValue(q.Amount)
	q.Reference = strings.TrimSpace(q.Reference)
	if err != nil || data == nil || data.(int64) == 0 || q.Reference == "" || len(q.Reference) > 240 {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		id := uuid.NewString()
		if _, err = tx.Exec("INSERT INTO topups VALUES($1,$2,$3,$4,$5,'pending',$6)", id, i.Tenant, i.Member, data, q.Reference, time.Now().Unix()); err != nil {
			return nil, err
		}
		return map[string]string{"topup_id": id, "status": "pending"}, audit(tx, i, "wallet.topup_request", id, q.Reference)
	})
}
func (s *Server) confirmTopup(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return s.auditDenied(w, r, i, "wallet.topup_confirm")
	}
	var q struct {
		Bank string `json:"external_bank_ref"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Bank = strings.ToUpper(strings.TrimSpace(q.Bank))
	if q.Bank == "" || len(q.Bank) > 180 {
		return invalid
	}
	id := r.PathValue("id")
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		var status string
		var amount int64
		if err := tx.QueryRow("SELECT status,amount FROM topups WHERE id=$1 AND tenant=$2", id, i.Tenant).Scan(&status, &amount); err != nil {
			return nil, err
		}
		if status == "confirmed" {
			var bank string
			if err := tx.QueryRow("SELECT reference FROM bank_postings WHERE topup=$1 AND tenant=$2", id, i.Tenant).Scan(&bank); err != nil {
				return nil, err
			}
			if bank != q.Bank {
				return nil, conflict
			}
			return map[string]string{"topup_id": id, "status": "confirmed"}, nil
		}
		if status != "pending" {
			return nil, conflict
		}
		if err := s.requireBillingStorage(r.Context(), tx); err != nil {
			return nil, err
		}
		posted, err := tx.Exec("INSERT INTO bank_postings VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING", q.Bank, i.Tenant, id, amount, time.Now().Unix())
		if err != nil {
			return nil, err
		}
		if n, _ := posted.RowsAffected(); n != 1 {
			return nil, fault{409, "BANK_REFERENCE_USED", "此银行流水已入账"}
		}
		if err = ledger.Credit(tx, i.Tenant, id, amount); err != nil {
			return nil, err
		}
		if _, err = tx.Exec("UPDATE topups SET status='confirmed' WHERE id=$1", id); err != nil {
			return nil, err
		}
		return map[string]string{"topup_id": id, "status": "confirmed"}, auditMutation(tx, w, i, "wallet.topup_confirm", "topup", id, "银行流水已复核",
			auditField("status", status, "confirmed"))
	})
}
func (s *Server) walletEntries(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !(i.Admin() || i.Role == "finance") {
		return denied
	}
	return s.queryList(w, "SELECT source AS id,kind,amount AS amount_micro_cny,created FROM wallet_entries WHERE tenant=$1 ORDER BY created DESC,rowid DESC LIMIT 100", i.Tenant)
}
func (s *Server) adjustment(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return s.auditDenied(w, r, i, "wallet.adjustment")
	}
	var q struct {
		Amount     string `json:"signed_amount_micro_cny"`
		Correction string `json:"correction_of"`
		Reason     string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	value, err := strconv.ParseInt(q.Amount, 10, 64)
	if err != nil || value == 0 || strconv.FormatInt(value, 10) != q.Amount || strings.TrimSpace(q.Reason) == "" || len(q.Reason) > 1000 {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		if err := s.requireBillingStorage(r.Context(), tx); err != nil {
			return nil, err
		}
		id := uuid.NewString()
		err := ledger.Adjust(tx, i.Tenant, id, q.Correction, q.Reason, value)
		if errors.Is(err, ledger.ErrWallet) {
			return nil, fault{409, "ADJUSTMENT_EXCEEDS_AVAILABLE", "调整金额超过可用余额，已有预留保持原样"}
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{"adjustment_id": id}, auditMutation(tx, w, i, "wallet.adjustment", "adjustment", id, q.Reason,
			auditField("signed_amount_micro_cny", "", q.Amount))
	})
}

func parseSignedMicroRaw(raw json.RawMessage) (int64, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, invalid
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, invalid
		}
		trimmed = strings.TrimSpace(s)
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, invalid
	}
	return v, nil
}

func (s *Server) selfHostedCredit(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.Config.SelfHosted || !(i.Admin() || i.Role == "finance") {
		return denied
	}
	var q struct {
		AmountMicro json.RawMessage `json:"amount_micro"`
		Note        string          `json:"note"`
		Reason      string          `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	delta, err := parseSignedMicroRaw(q.AmountMicro)
	if err != nil || delta == 0 {
		return invalid
	}
	note := strings.TrimSpace(q.Note)
	if note == "" {
		note = strings.TrimSpace(q.Reason)
	}
	if note == "" {
		if delta < 0 {
			note = "扣减企业内部额度池"
		} else {
			note = "追加企业内部额度池"
		}
	}
	if !bounded(note, 500) {
		return invalid
	}
	return s.mutateOptionalIdem(w, r, i, map[string]any{"amount_micro": delta, "note": note}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		if err := s.requireBillingStorage(r.Context(), tx); err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		refID := uuid.NewString()
		extRef := fmt.Sprintf("SELF-HOSTED-%d-%s", now, refID[:8])
		if delta > 0 {
			if _, err := tx.Exec("INSERT INTO topups VALUES($1,$2,$3,$4,$5,'confirmed',$6)", refID, i.Tenant, i.Member, delta, note, now); err != nil {
				return nil, err
			}
			if _, err := tx.Exec("INSERT INTO bank_postings VALUES($1,$2,$3,$4,$5)", extRef, i.Tenant, refID, delta, now); err != nil {
				return nil, err
			}
			if err := ledger.Credit(tx, i.Tenant, refID, delta); err != nil {
				return nil, err
			}
		} else {
			err := ledger.AdjustBalance(r.Context(), tx, i.Tenant, refID, note, delta)
			if errors.Is(err, ledger.ErrWallet) {
				return nil, fault{409, "ADJUSTMENT_EXCEEDS_AVAILABLE", "调整金额超过可用余额，已有预留保持原样"}
			}
			if err != nil {
				return nil, err
			}
		}
		var posted, reserved int64
		if err := tx.QueryRow("SELECT posted, reserved FROM wallets WHERE tenant=$1", i.Tenant).Scan(&posted, &reserved); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "wallet.self_hosted_credit", "tenant", i.Tenant, note,
			auditField("amount_micro", "", amount(delta))); err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":                       true,
			"reference":                extRef,
			"amount_micro":             delta,
			"balance_micro":            posted,
			"available_micro":          posted - reserved,
			"posted_balance_micro_cny": amount(posted),
			"reserved_micro_cny":       amount(reserved),
			"available_micro_cny":      amount(posted - reserved),
		}, nil
	})
}
