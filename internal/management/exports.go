package management

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const exportSchema = `
CREATE TABLE tenant_exports(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),member TEXT NOT NULL REFERENCES members(id),
	kind TEXT NOT NULL,format TEXT NOT NULL,payload BLOB,created INTEGER NOT NULL,expires INTEGER NOT NULL
);
CREATE INDEX tenant_export_expiration ON tenant_exports(expires);
`
const maxExportBytes = 64 << 20

var errExportTooLarge = fault{413, "EXPORT_TOO_LARGE", "导出文件超过 64 MiB，请缩小时间范围"}

type exportBuffer struct{ bytes.Buffer }

func (b *exportBuffer) Write(p []byte) (int, error) {
	if len(p) > maxExportBytes-b.Len() {
		return 0, errExportTooLarge
	}
	return b.Buffer.Write(p)
}
func (b *exportBuffer) WriteString(s string) (int, error) {
	if len(s) > maxExportBytes-b.Len() {
		return 0, errExportTooLarge
	}
	return b.Buffer.WriteString(s)
}

type exportRecord struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Expiry any    `json:"expires_at"`
	URL    any    `json:"download_url"`
}

func mayExport(i Identity, kind string) bool {
	if kind == pilotExportKind {
		return i.ReleaseOperator()
	}
	return i.Admin() || i.Role == "finance" && kind == "usage"
}
func exportKind(kind string) bool {
	switch kind {
	case "usage", "members", "installations", "skills", "audit":
		return true
	}
	return false
}

func exportSignature(i Identity, id string, expires string) []byte {
	return []byte("YUE/tenant-export/v1\x00" + i.Tenant + "\x00" + i.Member + "\x00" + id + "\x00" + expires)
}

func (s *Server) exportReceipt(i Identity, id string, jobExpires int64) exportRecord {
	now := time.Now().Unix()
	if jobExpires <= now {
		return exportRecord{ID: id, Status: "expired"}
	}
	exp := min(jobExpires, now+300)
	encoded := strconv.FormatInt(exp, 10)
	signature := base64.RawURLEncoding.EncodeToString(s.signURL(exportSignature(i, id, encoded)))
	return exportRecord{ID: id, Status: "ready", Expiry: at(exp), URL: s.Config.PublicURL + "/tenant-export/" + id + "?expires=" + encoded + "&signature=" + signature}
}

func (s *Server) createExport(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Kind  string  `json:"kind"`
		Start *string `json:"start_at"`
		End   *string `json:"end_at"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !exportKind(q.Kind) {
		return invalid
	}
	if !mayExport(i, q.Kind) {
		return denied
	}
	endDefault := time.Now().UTC().Add(time.Second)
	startDefault := endDefault.AddDate(-1, 0, 0)
	start, err := queryTime(pointerText(q.Start), startDefault)
	if err != nil {
		return err
	}
	end, err := queryTime(pointerText(q.End), endDefault)
	if err != nil || !end.After(start) || end.Sub(start) > 366*24*time.Hour || end.After(time.Now().Add(time.Minute)) {
		return invalid
	}
	return s.mutateStatus(w, r, i, q, 202, func(tx *sql.Tx) (any, error) {
		now := time.Now()
		var contents []byte
		format := "csv"
		var includeStart, excludeEnd = int64(0), int64(0)
		if q.Start != nil {
			includeStart = start.Unix()
			if start.Nanosecond() != 0 {
				includeStart++
			}
		}
		if q.End != nil {
			excludeEnd = end.Unix()
			if end.Nanosecond() != 0 {
				excludeEnd++
			}
		}
		if q.Kind == "skills" {
			format = "zip"
			contents, err = packageSkillExport(r.Context(), tx, i.Tenant, includeStart, excludeEnd)
		} else {
			contents, err = tableExport(r.Context(), tx, i.Tenant, q.Kind, includeStart, excludeEnd)
		}
		if err != nil {
			return nil, err
		}
		record, err := s.saveExport(r.Context(), tx, i, q.Kind, format, contents, now)
		if err != nil {
			return nil, err
		}
		return record, audit(tx, i, "tenant.export.create", record.ID, q.Kind)
	})
}

func (s *Server) saveExport(ctx context.Context, tx *sql.Tx, i Identity, kind, format string, contents []byte, now time.Time) (exportRecord, error) {
	id, expires := uuid.NewString(), now.Add(24*time.Hour).Unix()
	if _, err := tx.ExecContext(ctx, `INSERT INTO tenant_exports(id,tenant,member,kind,format,payload,created,expires)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, id, i.Tenant, i.Member, kind, format, contents, now.Unix(), expires); err != nil {
		return exportRecord{}, err
	}
	return s.exportReceipt(i, id, expires), nil
}

func pointerText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *Server) listExports(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && i.Role != "finance" {
		return denied
	}
	return s.queryList(w, `SELECT id,kind,created,CASE WHEN expires<=$3 THEN 'expired' ELSE 'ready' END AS status
		FROM tenant_exports WHERE tenant=$1 AND member=$2 AND ($4 OR kind='usage') AND kind<>$5 ORDER BY created DESC,id LIMIT 50`,
		i.Tenant, i.Member, time.Now().Unix(), i.Admin(), pilotExportKind)
}

func (s *Server) getExport(w http.ResponseWriter, r *http.Request, i Identity) error {
	var kind string
	var expires int64
	id := r.PathValue("id")
	err := s.DB.QueryRowContext(r.Context(), "SELECT kind,expires FROM tenant_exports WHERE tenant=$1 AND member=$2 AND id=$3", i.Tenant, i.Member, id).Scan(&kind, &expires)
	if err != nil {
		return err
	}
	if !mayExport(i, kind) {
		return denied
	}
	respond(w, 200, s.exportReceipt(i, id, expires))
	return nil
}

func (s *Server) downloadExport(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	q := r.URL.Query()
	id, issued := r.PathValue("id"), q.Get("expires")
	exp, err := strconv.ParseInt(issued, 10, 64)
	signature, sigErr := base64.RawURLEncoding.DecodeString(q.Get("signature"))
	if err != nil || sigErr != nil || exp <= time.Now().Unix() || !s.verifyURL(exportSignature(i, id, issued), signature) {
		return denied
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	var kind, format string
	var data []byte
	err = tx.QueryRow(`SELECT kind,format,payload FROM tenant_exports
		WHERE tenant=$1 AND member=$2 AND id=$3 AND expires>$4`, i.Tenant, i.Member, id, time.Now().Unix()).Scan(&kind, &format, &data)
	if err != nil {
		return err
	}
	if !mayExport(i, kind) || len(data) == 0 {
		return denied
	}
	if err = audit(tx, i, "tenant.export.download", id, kind); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	contentType := "text/csv; charset=utf-8"
	if format == "zip" {
		contentType = "application/zip"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="yue-%s.%s"`, kind, format))
	_, _ = w.Write(data)
	return nil
}

func packageSkillExport(ctx context.Context, tx *sql.Tx, tenant string, since, until int64) ([]byte, error) {
	rows, err := tx.QueryContext(ctx, `SELECT v.id,v.manifest,v.archive,v.signature FROM skill_versions v JOIN skills s ON s.id=v.skill
		WHERE s.tenant=$1 AND length(v.archive)>0 AND ($2=0 OR v.created>=$2) AND ($3=0 OR v.created<$3) ORDER BY v.id`, tenant, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var buffer exportBuffer
	z := zip.NewWriter(&buffer)
	for rows.Next() {
		var version string
		var manifest, archive, signature []byte
		if err = rows.Scan(&version, &manifest, &archive, &signature); err != nil {
			return nil, err
		}
		for _, e := range []struct {
			name string
			data []byte
		}{
			{"manifest.json", manifest}, {"archive.zip", archive}, {"signature.json", signature},
		} {
			if len(e.data) == 0 {
				continue
			}
			part, createErr := z.CreateHeader(&zip.FileHeader{Name: version + "/" + e.name, Method: zip.Store})
			if createErr != nil {
				return nil, createErr
			}
			if _, err = part.Write(e.data); err != nil {
				return nil, err
			}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = z.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func tableExport(ctx context.Context, tx *sql.Tx, tenant, kind string, since, until int64) ([]byte, error) {
	var stmt string
	switch kind {
	case "members":
		stmt = `SELECT m.id AS member_id,m.name AS display_name,COALESCE(u.email,'') AS email,m.department AS department_id,m.role,m.active,m.created_at
			FROM members m LEFT JOIN membership_identities i ON i.member=m.id AND i.tenant=m.tenant LEFT JOIN users u ON u.id=i.user_id
			WHERE m.tenant=$1 AND m.role IN ('admin','dept_admin','member','reviewer','ops') AND ($2=0 OR m.created_at>=$2) AND ($3=0 OR m.created_at<$3) ORDER BY m.id`
	case "usage":
		stmt = `WITH RECURSIVE selected AS (
				SELECT * FROM usage_requests WHERE tenant=$1 AND ($2=0 OR created>=$2) AND ($3=0 OR created<$3)
			), ` + correctionLinks + `, totals AS (
				SELECT l.root,SUM(a.amount) AS amount FROM links l JOIN adjustments a
				ON a.tenant=$1 AND a.id=l.id WHERE l.root<>l.id GROUP BY l.root
			)
			SELECT u.id AS request_id,u.member AS member_id,u.member_name,u.department_name,u.route,u.price_id,u.state,u.amount AS charge_micro_cny,
			CASE WHEN u.state IN ('reserved','dispatched','reconciliation_required') THEN u.reserved ELSE 0 END AS reserved_micro_cny,u.month,u.created,
			u.input_tokens AS input_tokens_total,u.cached_tokens AS input_cached_tokens,u.output_tokens AS output_tokens_total,u.reasoning_tokens AS output_reasoning_tokens_subset,
			COALESCE(CAST(t.amount AS TEXT),'0') AS adjustment_micro_cny FROM selected u LEFT JOIN totals t ON t.root=u.id ORDER BY u.created,u.id`
	case "installations":
		stmt = `SELECT d.id AS device_id,d.alias,d.os,d.arch,d.build,d.agent AS deployer_version,d.client AS client_version,
			d.desired_release,d.applied_release,d.observed_release,o.skill AS skill_id,o.observed_version AS skill_version_id,o.present,o.observed_at
			FROM devices d LEFT JOIN device_inventory_skills o ON o.device=d.id WHERE d.tenant=$1 AND ($2=0 OR o.observed_at>=$2)
			AND ($3=0 OR o.observed_at<$3) ORDER BY d.id,o.skill`
	case "audit":
		return exportAudit(ctx, tx, tenant, since, until)
	default:
		return nil, invalid
	}
	rows, err := tx.QueryContext(ctx, stmt, tenant, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	contents, _, err := csvExportRows(rows, kind == "usage")
	return contents, err
}

func csvExportRows(rows *sql.Rows, includeNetCharge bool) ([]byte, int, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, 0, err
	}
	var buffer exportBuffer
	_, _ = buffer.WriteString("\uFEFF")
	writer := csv.NewWriter(&buffer)
	headers := cols
	charge, adjustment, state := slices.Index(cols, "charge_micro_cny"), slices.Index(cols, "adjustment_micro_cny"), slices.Index(cols, "state")
	if includeNetCharge {
		headers = append(headers, "net_charge_micro_cny")
	}
	if err = writer.Write(headers); err != nil {
		return nil, 0, err
	}
	count := 0
	for rows.Next() {
		values, dests := make([]any, len(cols)), make([]any, len(cols))
		for k := range dests {
			dests[k] = &values[k]
		}
		if err = rows.Scan(dests...); err != nil {
			return nil, 0, err
		}
		record := make([]string, len(headers))
		for n, value := range values {
			record[n] = exportCell(cols[n], value)
		}
		if includeNetCharge && record[state] == "settled" && record[charge] != "" {
			net, err := subtractMicro(record[charge], record[adjustment])
			if err != nil {
				return nil, 0, err
			}
			record[len(cols)] = net
		}
		if err = writer.Write(record); err != nil {
			return nil, 0, err
		}
		count++
	}
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	writer.Flush()
	return buffer.Bytes(), count, writer.Error()
}

func exportCell(column string, value any) string {
	if value == nil {
		return ""
	}
	switch column {
	case "created", "created_at", "observed_at", "cli_verified_at":
		if n, ok := value.(int64); ok && n != 0 {
			return at(n)
		}
	}
	text := fmt.Sprint(value)
	if raw, ok := value.([]byte); ok {
		text = string(raw)
	}
	trimmed := strings.TrimLeftFunc(text, func(ch rune) bool { return unicode.IsSpace(ch) || unicode.IsControl(ch) || ch == '\ufeff' })
	if len(trimmed) > 0 && strings.ContainsRune("=+-@", rune(trimmed[0])) &&
		column != "charge_micro_cny" && column != "reserved_micro_cny" && column != "adjustment_micro_cny" {
		return "'" + text
	}
	return text
}

// chargebackWindow resolves a civil billing month or one explicit analytics range.
func chargebackWindow(r *http.Request, zone *time.Location) (time.Time, time.Time, string, error) {
	now := time.Now()
	q := r.URL.Query()
	month := q.Get("month")
	if q.Has("range") || q.Has("days") || q.Has("start_at") || q.Has("end_at") {
		if month != "" {
			return time.Time{}, time.Time{}, "", invalid
		}
		win, err := parseAnalyticsWindow(r, now, zone)
		period := win.rangeLabel
		if period == "custom" {
			period = win.start.Format(time.DateOnly) + "_" + win.end.Format(time.DateOnly)
		}
		return win.start, win.end, period, err
	}
	if month == "" {
		month = billingMonth(now, zone)
	}
	first, err := time.ParseInLocation("2006-01", month, zone)
	if err != nil || first.Year() < 1 || first.Format("2006-01") != month {
		return time.Time{}, time.Time{}, "", invalid
	}
	start, end := billingPeriod(first, zone)
	return start, end, month, nil
}

type chargebackTotals struct {
	requests, input, cached, creation, output int64
	actual, standard, wholesale               int64
}

func (v *chargebackTotals) add(row chargebackTotals) {
	v.requests += row.requests
	v.input += row.input
	v.cached += row.cached
	v.creation += row.creation
	v.output += row.output
	v.actual += row.actual
	v.standard += row.standard
	v.wholesale += row.wholesale
}

func (v chargebackTotals) cells(fx float64, showWholesale bool) []string {
	decimal := func(micro int64) string {
		value := float64(micro) / 1e6 / fx
		if value != 0 && value > -0.01 && value < 0.01 {
			return fmt.Sprintf("%.4f", value)
		}
		return fmt.Sprintf("%.2f", value)
	}
	cells := []string{strconv.FormatInt(v.input, 10), strconv.FormatInt(v.cached, 10), strconv.FormatInt(v.creation, 10), strconv.FormatInt(v.output, 10),
		decimal(v.actual), decimal(v.standard)}
	if showWholesale {
		cells = append(cells, decimal(v.wholesale))
	}
	return cells
}

func (s *Server) exportUsageChargebackCSV(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && i.Role != "finance" && !i.DeptAdmin() && !i.TenantOperator() {
		return denied
	}
	showWholesale := s.canSeeTenantWholesale(i)
	dept, err := i.departmentScope(r.URL.Query().Get("department_id"))
	if err != nil {
		return err
	}
	zone := i.billingLocation()
	start, end, period, err := chargebackWindow(r, zone)
	if err != nil {
		return err
	}
	currency := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("currency")))
	if currency == "" {
		currency = s.Currency()
	}
	fx := 1.0
	switch currency {
	case "USD":
		fx = fxCNYPerUSD()
	case "CNY":
	default:
		return invalid
	}
	// Both sections derive from the same settled rows, before currency rounding.
	rows, err := s.DB.QueryContext(r.Context(), `SELECT u.created,COALESCE(NULLIF(u.member_name,''),m.name,u.member),
        COALESCE(NULLIF(u.department_id,''),m.department,''),COALESCE(NULLIF(u.department_name,''),d.name,'未分配部门'),
        u.route,COALESCE(NULLIF(ch.display_name,''),ch.public_name,u.channel_id),COALESCE(NULLIF(u.endpoint,''),'/v1/responses'),
        u.http_status,u.latency_ms,COALESCE(u.input_tokens,0),COALESCE(u.cached_tokens,0),u.cache_creation_tokens,COALESCE(u.output_tokens,0),
        COALESCE(u.amount,0),CASE WHEN u.standard_micro>0 THEN u.standard_micro ELSE COALESCE(u.amount,0) END,u.wholesale_micro
        FROM usage_requests u
        LEFT JOIN members m ON m.tenant=u.tenant AND m.id=u.member
        LEFT JOIN departments d ON d.tenant=u.tenant AND d.id=COALESCE(NULLIF(u.department_id,''),m.department)
        LEFT JOIN dynamic_model_channels ch ON ch.tenant=u.tenant AND ch.id=u.channel_id
        WHERE u.tenant=$1 AND u.state='settled' AND u.created>=$2 AND u.created<$3
          AND ($4='' OR COALESCE(NULLIF(u.department_id,''),NULLIF(m.department,''),'unassigned')=$4)
        ORDER BY u.created DESC,u.id DESC`, i.Tenant, start.Unix(), end.Unix(), dept)
	if err != nil {
		return err
	}
	defer rows.Close()
	var details exportBuffer
	cw := csv.NewWriter(&details)
	columns := []string{"输入Token", "缓存读取", "缓存创建", "输出Token", "实际费用", "标准费用"}
	if showWholesale {
		columns = append(columns, "上游成本")
	}
	if err := cw.Write(append([]string{"时间", "成员", "部门", "模型", "渠道", "端点", "状态码", "耗时ms"}, columns...)); err != nil {
		return err
	}
	type departmentTotal struct {
		name string
		chargebackTotals
	}
	var total chargebackTotals
	groups := map[string]*departmentTotal{}
	var ids []string
	for rows.Next() {
		var created, status, latency int64
		var member, deptID, deptName, model, channel, endpoint string
		v := chargebackTotals{requests: 1}
		if err := rows.Scan(&created, &member, &deptID, &deptName, &model, &channel, &endpoint, &status, &latency,
			&v.input, &v.cached, &v.creation, &v.output, &v.actual, &v.standard, &v.wholesale); err != nil {
			return err
		}
		if groups[deptID] == nil {
			groups[deptID] = &departmentTotal{name: deptName}
			ids = append(ids, deptID)
		}
		groups[deptID].add(v)
		total.add(v)
		row := []string{time.Unix(created, 0).In(zone).Format(time.DateTime), exportCell("member", member), exportCell("department", deptName),
			exportCell("model", model), exportCell("channel", channel), exportCell("endpoint", endpoint), strconv.FormatInt(status, 10), strconv.FormatInt(latency, 10)}
		if err := cw.Write(append(row, v.cells(fx, showWholesale)...)); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return err
	}
	slices.SortFunc(ids, func(a, b string) int {
		if groups[a].actual > groups[b].actual {
			return -1
		}
		if groups[a].actual < groups[b].actual {
			return 1
		}
		return strings.Compare(groups[a].name, groups[b].name)
	})
	var summary exportBuffer
	summary.WriteString("\uFEFF")
	cw = csv.NewWriter(&summary)
	if err := cw.Write(append([]string{"部门汇总", "请求次数"}, columns...)); err != nil {
		return err
	}
	writeGroup := func(name string, v chargebackTotals) error {
		return cw.Write(append([]string{exportCell("department", name), strconv.FormatInt(v.requests, 10)}, v.cells(fx, showWholesale)...))
	}
	for _, id := range ids {
		if err := writeGroup(groups[id].name, groups[id].chargebackTotals); err != nil {
			return err
		}
	}
	if err := writeGroup("合计", total); err != nil {
		return err
	}
	if err := cw.Write(nil); err != nil {
		return err
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return err
	}
	if summary.Len()+details.Len() > maxExportBytes {
		return errExportTooLarge
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="yue-usage-chargeback-`+period+`.csv"`)
	if _, err := w.Write(summary.Bytes()); err == nil {
		_, _ = w.Write(details.Bytes())
	}
	return nil
}
