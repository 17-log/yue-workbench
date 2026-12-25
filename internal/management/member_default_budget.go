package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
)

const memberDefaultBudgetSchema = `
ALTER TABLE tenants ADD COLUMN default_member_cap INTEGER CHECK(default_member_cap>=0);
ALTER TABLE tenants ADD COLUMN default_member_cap_version INTEGER NOT NULL DEFAULT 1;
`

type memberBudgetDefault struct {
	Limit   *string `json:"limit_micro"`
	Version int64   `json:"version"`
}

func loadMemberBudgetDefault(ctx context.Context, db queryer, tenant string) (memberBudgetDefault, error) {
	var out memberBudgetDefault
	var cap sql.NullInt64
	err := db.QueryRowContext(ctx, "SELECT default_member_cap,default_member_cap_version FROM tenants WHERE id=$1", tenant).
		Scan(&cap, &out.Version)
	out.Limit = auditLimit(cap)
	return out, err
}

func (s *Server) memberDefaultBudget(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	out, err := loadMemberBudgetDefault(r.Context(), s.DB, i.Tenant)
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(out))
	return nil
}

func (s *Server) updateMemberDefaultBudget(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var input struct {
		Limit  json.RawMessage `json:"limit_micro"`
		Reason string          `json:"reason"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	limit, value, err := parseBudgetLimit(input.Limit)
	input.Reason = strings.TrimSpace(input.Reason)
	if err != nil || !bounded(input.Reason, 2000) {
		return invalid
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	return s.mutate(w, r, i, []any{limit, input.Reason, version}, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		before, err := loadMemberBudgetDefault(ctx, tx, i.Tenant)
		if err != nil {
			return nil, err
		}
		if before.Version != version {
			return nil, staleBudgetVersion
		}
		if _, err = tx.ExecContext(ctx, "UPDATE tenants SET default_member_cap=$1,default_member_cap_version=default_member_cap_version+1 WHERE id=$2",
			value, i.Tenant); err != nil {
			return nil, err
		}
		return memberBudgetDefault{Limit: limit, Version: version + 1}, auditMutation(tx, w, i, "budget.member_default", "tenant", i.Tenant, input.Reason,
			auditChange{"limit_micro_cny", before.Limit, limit})
	})
}

// Capture the organizational default when an invitation creates a membership.
func initNewMemberBudget(tx *sql.Tx, tenant, member string) error {
	_, err := tx.Exec(`INSERT INTO member_caps(tenant,member,cap) SELECT id,$1,default_member_cap FROM tenants
		WHERE id=$2 AND default_member_cap IS NOT NULL`, member, tenant)
	return err
}
