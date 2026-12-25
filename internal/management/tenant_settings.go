package management

import (
	"context"
	"database/sql"
	"net/http"
)

const tenantSettingsSchema = `
ALTER TABLE tenants ADD COLUMN billing_timezone TEXT NOT NULL DEFAULT 'Asia/Shanghai';
ALTER TABLE tenants ADD COLUMN service_region TEXT NOT NULL DEFAULT '';
`

const tenantSettingsColumns = `billing_timezone,service_region,service_plan`

type tenantServiceSettings struct {
	Timezone string `json:"timezone"`
	Region   string `json:"service_region"`
	Plan     string `json:"service_plan_reference"`
}

func (v tenantServiceSettings) valid() bool {
	_, err := loadBillingLocation(v.Timezone)
	return err == nil && (v.Region == "" || bounded(v.Region, 200)) && (v.Plan == "" || bounded(v.Plan, 500))
}

type tenantSettings struct {
	tenantServiceSettings
	Version        int64  `json:"version"`
	Status         string `json:"status"`
	TimezoneLocked bool   `json:"timezone_locked"`
}

func readTenantSettings(ctx context.Context, db queryer, id string) (tenantSettings, error) {
	var v tenantSettings
	err := db.QueryRowContext(ctx, "SELECT "+tenantSettingsColumns+`,record_version,status,
		EXISTS(SELECT 1 FROM usage_requests WHERE tenant=$1)
		OR EXISTS(SELECT 1 FROM wallet_entries WHERE tenant=$1)
		OR EXISTS(SELECT 1 FROM periods WHERE tenant=$1)
		OR EXISTS(SELECT 1 FROM budget_rules WHERE tenant=$1)
		OR EXISTS(SELECT 1 FROM budget_requests WHERE tenant=$1)
		OR EXISTS(SELECT 1 FROM monthly_bill_versions WHERE tenant=$1)
		FROM tenants WHERE id=$1`, id).
		Scan(&v.Timezone, &v.Region, &v.Plan, &v.Version, &v.Status, &v.TimezoneLocked)
	return v, err
}

func (s *Server) tenantServiceSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	settings, err := readTenantSettings(r.Context(), s.DB, id)
	if err == nil {
		respondMutation(w, http.StatusOK, j(settings))
	}
	return err
}

func (s *Server) updateTenantServiceSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var q struct {
		tenantServiceSettings
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !q.valid() || !bounded(q.Reason, 2000) {
		return invalid
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	return s.mutateForTenant(w, r, i, []any{q, version}, http.StatusOK, id, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		before, err := readTenantSettings(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if before.Version != version || before.Status == "closed" {
			return nil, conflict
		}
		if before.Timezone != q.Timezone && before.TimezoneLocked {
			return nil, fault{409, "BILLING_TIMEZONE_LOCKED", "企业已有计费或预算记录，计费时区已锁定"}
		}
		if before.tenantServiceSettings == q.tenantServiceSettings {
			return before, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tenants SET billing_timezone=$1,service_region=$2,service_plan=$3,
			record_version=record_version+1 WHERE id=$4`, q.Timezone, q.Region, q.Plan, id); err != nil {
			return nil, err
		}
		actor := Identity{Tenant: id, Member: i.Member, Role: i.Role}
		if err := auditMutation(tx, w, actor, "platform.tenant.settings", "tenant", id, q.Reason,
			auditField("timezone", before.Timezone, q.Timezone), auditField("service_region", before.Region, q.Region),
			auditField("service_plan_reference", before.Plan, q.Plan)); err != nil {
			return nil, err
		}
		before.tenantServiceSettings = q.tenantServiceSettings
		before.Version++
		return before, nil
	})
}
