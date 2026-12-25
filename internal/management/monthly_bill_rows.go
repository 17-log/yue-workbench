package management

import (
	"context"
	"database/sql"
	"encoding/csv"
	"net/http"
	"strconv"
	"time"
)

type billSelection struct {
	Month, Section string
	Version        int64
}

func selectBill(r *http.Request, zone *time.Location) (billSelection, error) {
	info := billSelection{Month: r.PathValue("month"), Section: r.URL.Query().Get("section")}
	if info.Section == "" {
		info.Section = "settled"
	}
	switch info.Section {
	case "settled", "pending", "corrections":
	default:
		return info, invalid
	}
	raw := r.PathValue("version")
	version, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || version < 1 || strconv.FormatInt(version, 10) != raw {
		return info, invalid
	}
	info.Version = version
	_, _, err = statementMonth(info.Month, time.Now(), zone)
	return info, err
}

func (b billSelection) version(ctx context.Context, tx *sql.Tx, tenant string) (monthlyBillVersion, error) {
	return readMonthVersion(tx.QueryRowContext(ctx, `SELECT `+monthVersionColumns+`
		FROM monthly_bill_versions WHERE tenant=$1 AND month=$2 AND version=$3`, tenant, b.Month, b.Version))
}

type monthlyBillRows struct {
	*sql.Rows
	columns []string
	charges bool
}

func queryMonthlyBillRows(ctx context.Context, tx *sql.Tx, billID, section string, p usageTuple, limit int) (monthlyBillRows, error) {
	const cursor = ` AND (CAST($2 AS BIGINT)=0 OR created<$3 OR (created=$3 AND `
	var stmt string
	charges := section != "corrections"
	if charges {
		state := monthlyPending
		if section == "settled" {
			state = "NOT (" + state + ")"
		}
		stmt = `WITH totals AS (
			SELECT request_id,CAST(SUM(amount) AS TEXT) AS total FROM monthly_bill_corrections WHERE bill=$1 GROUP BY request_id
		)
		SELECT u.created,u.admission_order,u.id AS request_id,u.member AS member_id,u.member_name,u.department_name,u.route AS model_name,
			u.price_id AS price_version,u.state,
			u.created AS admitted_at,u.settled_at,
			CAST(u.reserved AS TEXT) AS original_reserved_micro,
			CASE WHEN u.state='settled' THEN CAST(u.amount AS TEXT) END AS original_charge_micro,
			COALESCE(t.total,'0') AS adjustment_micro,
			u.input_tokens AS input_tokens_total,u.cached_tokens AS input_cached_tokens,u.output_tokens AS output_tokens_total,
			u.reasoning_tokens AS output_reasoning_tokens_subset,CAST(u.late_amount AS TEXT) AS late_observed_charge_micro,u.late_at AS late_observed_at
		FROM monthly_bill_lines u LEFT JOIN totals t ON t.request_id=u.id
		WHERE u.bill=$1 AND ` + state + cursor + `admission_order<$2)) ORDER BY u.created DESC,u.admission_order DESC`
	} else {
		stmt = `SELECT created,posting_order,id AS adjustment_id,request_id,correction AS correction_of,
			CAST(amount AS TEXT) AS signed_amount_micro,reason,created AS created_at
		FROM monthly_bill_corrections WHERE bill=$1` + cursor + `posting_order<$2)) ORDER BY created DESC,posting_order DESC`
	}
	args := []any{billID, p.Order, p.Created}
	if limit > 0 {
		stmt += " LIMIT $4"
		args = append(args, limit)
	}
	rows, err := tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return monthlyBillRows{}, err
	}
	cols, err := rows.Columns()
	if err != nil {
		rows.Close()
		return monthlyBillRows{}, err
	}
	cols = cols[2:]
	if charges {
		cols = append(cols, "net_charge_micro")
	}
	return monthlyBillRows{Rows: rows, columns: cols, charges: charges}, nil
}

func (r monthlyBillRows) read() (map[string]any, usageTuple, error) {
	var pos usageTuple
	cols := r.columns
	if r.charges {
		cols = cols[:len(cols)-1]
	}
	values := make([]any, len(cols))
	dests := []any{&pos.Created, &pos.Order}
	for n := range values {
		dests = append(dests, &values[n])
	}
	if err := r.Scan(dests...); err != nil {
		return nil, pos, err
	}
	line := make(map[string]any, len(r.columns))
	for n, name := range cols {
		v := values[n]
		switch name {
		case "admitted_at", "settled_at", "created_at", "late_observed_at":
			if seconds, ok := v.(int64); ok {
				v = at(seconds)
			}
		}
		line[name] = v
	}
	if r.charges {
		line["net_charge_micro"] = nil
		if charge, ok := line["original_charge_micro"].(string); ok {
			net, err := subtractMicro(charge, line["adjustment_micro"].(string))
			if err != nil {
				return nil, pos, err
			}
			line["net_charge_micro"] = net
		}
	}
	return line, pos, nil
}

func (s *Server) monthlyBillVersion(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !tenantUsageAccess(i) {
		return denied
	}
	info, err := selectBill(r, i.billingLocation())
	if err != nil {
		return err
	}
	const pageSize = 50
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	version, err := info.version(ctx, tx, i.Tenant)
	if err != nil {
		return err
	}
	scope := usageFilter{Tenant: i.Tenant, Viewer: i.Member, Role: i.Role, ModelID: version.ID, State: info.Section}
	pos, err := s.usagePosition(scope, r.URL.Query().Get("cursor"))
	if err != nil {
		return err
	}
	totals, err := readMonthlyTotals(ctx, tx, monthlySaved, version.ID)
	if err != nil {
		return err
	}
	rows, err := queryMonthlyBillRows(ctx, tx, version.ID, info.Section, pos, pageSize+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, pageSize)
	var next *string
	for rows.Next() {
		if len(items) == pageSize {
			cursor := s.makeUsageCursor(scope, pos)
			next = &cursor
			break
		}
		line, point, err := rows.read()
		if err != nil {
			return err
		}
		items = append(items, line)
		pos = point
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{
		"bill": version, "totals": totals, "section": info.Section, "items": items, "next_cursor": next,
	})
	return nil
}

func (s *Server) monthlyBillDownload(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !tenantUsageAccess(i) {
		return denied
	}
	info, err := selectBill(r, i.billingLocation())
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	version, err := info.version(ctx, tx, i.Tenant)
	if err != nil {
		return err
	}
	rows, err := queryMonthlyBillRows(ctx, tx, version.ID, info.Section, usageTuple{}, 0)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out exportBuffer
	_, _ = out.WriteString("\uFEFF")
	writer := csv.NewWriter(&out)
	headers := append([]string{"billing_month", "bill_version", "bill_status"}, rows.columns...)
	if err = writer.Write(headers); err != nil {
		return err
	}
	for rows.Next() {
		line, _, err := rows.read()
		if err != nil {
			return err
		}
		record := []string{version.Month, strconv.FormatInt(version.Version, 10), version.Status}
		for _, name := range rows.columns {
			record = append(record, monthlyCSVCell(name, line[name]))
		}
		if err = writer.Write(record); err != nil {
			return err
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	writer.Flush()
	if err = writer.Error(); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="yue-bill-`+version.Month+"-v"+r.PathValue("version")+"-"+info.Section+`.csv"`)
	_, err = w.Write(out.Bytes())
	return err
}

func monthlyCSVCell(column string, v any) string {
	switch column {
	case "adjustment_micro", "net_charge_micro", "signed_amount_micro":
		// From integer ledger entries and exact subtraction. A negative
		// value is money and must remain a numeric CSV cell.
		if text, ok := v.(string); ok {
			return text
		}
	}
	return exportCell(column, v)
}
