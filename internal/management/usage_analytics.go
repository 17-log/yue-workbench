package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

const saasBenchmarkSeatMicro int64 = 198_000_000 // ¥198.00 / seat / month

type analyticsTotals struct {
	hideWholesale          bool
	RetailMicro            int64   `json:"retail_micro"`
	ActualMicro            int64   `json:"actual_micro"`
	StandardMicro          int64   `json:"standard_micro"`
	WholesaleMicro         int64   `json:"wholesale_micro"`
	MarginMicro            int64   `json:"margin_micro"`
	Requests               int64   `json:"requests"`
	FailedRequests         int64   `json:"failed_requests"`
	ErrorRate              float64 `json:"error_rate"`
	TotalTokens            int64   `json:"total_tokens"`
	UncachedInputTokens    int64   `json:"uncached_input_tokens"`
	InputTokens            int64   `json:"input_tokens"`
	CachedTokens           int64   `json:"cached_tokens"`
	CacheReadTokens        int64   `json:"cache_read_tokens"`
	CacheCreationTokens    int64   `json:"cache_creation_tokens"`
	CacheHitRate           float64 `json:"cache_hit_rate"`
	OutputTokens           int64   `json:"output_tokens"`
	AvgLatencyMS           int64   `json:"avg_latency_ms"`
	AvgTTFTMS              int64   `json:"avg_ttft_ms"`
	ActiveMembers          int     `json:"active_members"`
	TotalMembers           int     `json:"total_members"`
	SaaSBenchmarkSeatMicro int64   `json:"saas_benchmark_seat_micro"`
	EstimatedSaaSMicro     int64   `json:"estimated_saas_micro"`
	EstimatedSavingsMicro  int64   `json:"estimated_savings_micro"`
	PendingBudgetRequests  int     `json:"pending_budget_requests"`
}

type analyticsDailyPoint struct {
	hideWholesale  bool
	Day            string `json:"day"`
	RetailMicro    int64  `json:"retail_micro"`
	WholesaleMicro int64  `json:"wholesale_micro"`
	Requests       int64  `json:"requests"`
}

type analyticsTimeSeriesPoint struct {
	Bucket              string  `json:"bucket"`
	Label               string  `json:"label"`
	InputTokens         int64   `json:"input_tokens"`
	UncachedInputTokens int64   `json:"uncached_input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheHitRate        float64 `json:"cache_hit_rate"`
	Requests            int64   `json:"requests"`
	Errors              int64   `json:"errors"`
	AvgLatencyMS        int64   `json:"avg_latency_ms"`
	ActualMicro         int64   `json:"actual_micro"`
	StandardMicro       int64   `json:"standard_micro"`
}

type analyticsDeptItem struct {
	DepartmentID   string `json:"department_id"`
	DepartmentName string `json:"department_name"`
	Members        int    `json:"members"`
	RetailMicro    int64  `json:"retail_micro"`
	Requests       int64  `json:"requests"`
}

type analyticsGroupItem struct {
	hideWholesale  bool
	GroupID        string `json:"group_id"`
	GroupName      string `json:"group_name"`
	Requests       int64  `json:"requests"`
	Tokens         int64  `json:"tokens"`
	ActualMicro    int64  `json:"actual_micro"`
	StandardMicro  int64  `json:"standard_micro"`
	WholesaleMicro int64  `json:"wholesale_micro"`
}

type analyticsEndpointItem struct {
	Endpoint      string `json:"endpoint"`
	Requests      int64  `json:"requests"`
	Tokens        int64  `json:"tokens"`
	ActualMicro   int64  `json:"actual_micro"`
	StandardMicro int64  `json:"standard_micro"`
}

type analyticsMemberItem struct {
	MonthlySpentMicro int64    `json:"monthly_spent_micro"`
	MonthlyRequests   int64    `json:"monthly_requests"`
	MonthlyTokens     int64    `json:"monthly_tokens"`
	MonthlyUsagePct   float64  `json:"monthly_usage_pct"`
	MemberID          string   `json:"member_id"`
	Name              string   `json:"name"`
	Role              string   `json:"role,omitempty"`
	DepartmentID      string   `json:"department_id,omitempty"`
	DepartmentName    string   `json:"department_name"`
	ModelsUsed        []string `json:"models_used"`
	ChannelSources    []string `json:"channel_sources"`
	RetailMicro       int64    `json:"retail_micro"`
	ActualMicro       int64    `json:"actual_micro"`
	StandardMicro     int64    `json:"standard_micro"`
	LimitMicro        int64    `json:"limit_micro"`
	ReservedMicro     int64    `json:"reserved_micro"`
	RemainingMicro    int64    `json:"remaining_micro"`
	UsagePct          float64  `json:"usage_pct"`
	BudgetVersion     int64    `json:"budget_version"`
	Requests          int64    `json:"requests"`
	Tokens            int64    `json:"tokens"`
}

type analyticsModelItem struct {
	hideWholesale       bool
	Model               string `json:"model"`
	RetailMicro         int64  `json:"retail_micro"`
	ActualMicro         int64  `json:"actual_micro"`
	StandardMicro       int64  `json:"standard_micro"`
	WholesaleMicro      int64  `json:"wholesale_micro"`
	Requests            int64  `json:"requests"`
	Tokens              int64  `json:"tokens"`
	InputTokens         int64  `json:"input_tokens"`
	OutputTokens        int64  `json:"output_tokens"`
	CacheReadTokens     int64  `json:"cache_read_tokens"`
	CacheCreationTokens int64  `json:"cache_creation_tokens"`
	AvgLatencyMS        int64  `json:"avg_latency_ms"`
}

type analyticsChannelItem struct {
	hideWholesale  bool
	ChannelID      string `json:"channel_id"`
	PublicName     string `json:"public_name"`
	DisplayName    string `json:"display_name,omitempty"`
	SourceKind     string `json:"source_kind,omitempty"`
	SourceLabel    string `json:"source_label,omitempty"`
	RetailMicro    int64  `json:"retail_micro"`
	WholesaleMicro int64  `json:"wholesale_micro"`
	Requests       int64  `json:"requests"`
	Failovers      int64  `json:"failovers"`
}

type analyticsPoolSummary struct {
	TenantCapMicro   int64 `json:"tenant_cap_micro"`
	AllocatedMicro   int64 `json:"allocated_micro"`
	UnallocatedMicro int64 `json:"unallocated_micro"`
	ActualSpentMicro int64 `json:"actual_spent_micro"`
	ReservedMicro    int64 `json:"reserved_micro"`
}

// A matching rule may explicitly set an unlimited cap. Only the baseline
// falls back through department and tenant defaults.
const analyticsMemberCap = `CASE WHEN rule.id IS NOT NULL THEN rule.cap
    WHEN c.cap IS NOT NULL THEN c.cap
    WHEN COALESCE(d.default_limit_micro,0)>0 THEN d.default_limit_micro
    ELSE t.default_member_cap END`

var analyticsMemberFrom = ` FROM members m
    JOIN tenants t ON t.id=m.tenant
    LEFT JOIN departments d ON d.tenant=m.tenant AND d.id=m.department
    LEFT JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id
    LEFT JOIN periods p ON p.tenant=m.tenant AND p.subject=m.id AND p.month=$2
    ` + ledger.BudgetRuleJoin("m.tenant", "m.id", "$2") + `
    WHERE m.tenant=$1 AND m.role IN ('admin','dept_admin','reviewer','ops','member')
        AND ($3='' OR m.department=$3 OR ($3='unassigned' AND m.department=''))`

func readTenantPoolSummary(ctx context.Context, db queryer, tenant, month string) (analyticsPoolSummary, error) {
	return readDepartmentPoolSummary(ctx, db, tenant, month, "")
}

func readDepartmentPoolSummary(ctx context.Context, db queryer, tenant, month, dept string) (analyticsPoolSummary, error) {
	var out analyticsPoolSummary
	err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN eff>0 THEN eff ELSE 0 END),0),
        COALESCE(SUM(spent),0),COALESCE(SUM(reserved),0) FROM (
        SELECT `+analyticsMemberCap+` AS eff,p.spent,p.reserved`+analyticsMemberFrom+` AND m.active=1) sub`,
		tenant, month, dept).Scan(&out.AllocatedMicro, &out.ActualSpentMicro, &out.ReservedMicro)
	if err != nil || dept != "" {
		return out, err
	}
	var tenantCap sql.NullInt64
	if err := db.QueryRowContext(ctx,
		"SELECT "+ledger.EffectiveCap("w.cap")+", COALESCE(p.spent,0), COALESCE(p.reserved,0) "+
			"FROM wallets w "+
			"LEFT JOIN periods p ON p.tenant=w.tenant AND p.subject='tenant' AND p.month=$1 "+
			ledger.BudgetRuleJoin("w.tenant", "'tenant'", "$1")+
			"WHERE w.tenant=$2", month, tenant).Scan(&tenantCap, &out.ActualSpentMicro, &out.ReservedMicro); err != nil && err != sql.ErrNoRows {
		return out, err
	}
	if tenantCap.Valid && tenantCap.Int64 > 0 {
		out.TenantCapMicro = tenantCap.Int64
	}
	out.UnallocatedMicro = max(0, out.TenantCapMicro-out.AllocatedMicro)
	return out, nil
}

func countPendingBudgetRequests(ctx context.Context, db queryer, tenant string, now time.Time, zone *time.Location) int {
	count, _ := countDepartmentPendingRequestsErr(ctx, db, tenant, now, zone, "")
	return count
}

func countDepartmentPendingRequestsErr(ctx context.Context, db queryer, tenant string, now time.Time, zone *time.Location, dept string) (int, error) {
	currentMonth := budgetStart(now, currentBudgetPeriod, zone).Format("2006-01")
	nextMonth := budgetStart(now, nextBudgetDefault, zone).Format("2006-01")
	var count int
	err := db.QueryRowContext(ctx, `
        SELECT COUNT(*) FROM budget_requests b JOIN members m ON m.tenant=b.tenant AND m.id=b.member
        WHERE b.tenant=$1 AND b.state='pending'
          AND ((b.applies_to='' AND b.target_month IN ('', $2))
            OR (b.applies_to=$4 AND b.target_month=$2)
            OR (b.applies_to=$5 AND b.target_month=$3))
          AND ($6='' OR m.department=$6 OR ($6='unassigned' AND m.department=''))`,
		tenant, currentMonth, nextMonth, currentBudgetPeriod, nextBudgetDefault, dept).Scan(&count)
	return count, err
}

type analyticsWindow struct {
	start       time.Time
	end         time.Time
	days        int
	rangeLabel  string
	granularity string // "5m" | "hour" | "day"
}

func parseAnalyticsWindow(r *http.Request, now time.Time, zone *time.Location) (analyticsWindow, error) {
	q := r.URL.Query()
	rawRange := strings.ToLower(strings.TrimSpace(q.Get("range")))
	rawDays := strings.TrimSpace(q.Get("days"))
	rawStart := strings.TrimSpace(q.Get("start_at"))
	rawEnd := strings.TrimSpace(q.Get("end_at"))
	rawGran := strings.ToLower(strings.TrimSpace(q.Get("granularity")))

	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
	var win analyticsWindow
	win.end = now.Add(time.Second)

	switch {
	case rawStart != "" || rawEnd != "":
		if rawStart == "" {
			return win, invalid
		}
		st, err := time.Parse(time.RFC3339, rawStart)
		if err != nil {
			return win, invalid
		}
		en := now.Add(time.Second)
		if rawEnd != "" {
			en, err = time.Parse(time.RFC3339, rawEnd)
			if err != nil {
				return win, invalid
			}
		}
		if !en.After(st) || en.Sub(st) > 366*24*time.Hour {
			return win, invalid
		}
		win.start = st.In(zone)
		win.end = en.In(zone)
		win.days = max(int(math.Ceil(en.Sub(st).Hours()/24.0)), 1)
		win.rangeLabel = "custom"
	case rawRange != "":
		win.rangeLabel = rawRange
		switch rawRange {
		case "1h":
			win.start = now.Add(-1 * time.Hour)
			win.days = 1
		case "6h":
			win.start = now.Add(-6 * time.Hour)
			win.days = 1
		case "24h":
			win.start = now.Add(-24 * time.Hour)
			win.days = 1
		case "7d":
			win.start = todayStart.AddDate(0, 0, -6)
			win.days = 7
		case "30d":
			win.start = todayStart.AddDate(0, 0, -29)
			win.days = 30
		default:
			return win, invalid
		}
	case rawDays != "":
		n, err := strconv.Atoi(rawDays)
		if err != nil || n < 1 || n > 366 {
			return win, invalid
		}
		win.days = n
		win.start = todayStart.AddDate(0, 0, -(n - 1))
		win.rangeLabel = fmt.Sprintf("%dd", n)
	default:
		win.days = 30
		win.start = todayStart.AddDate(0, 0, -29)
		win.rangeLabel = "30d"
	}

	if rawGran == "" {
		dur := win.end.Sub(win.start)
		switch {
		case dur <= 6*time.Hour+time.Minute:
			win.granularity = "5m"
		case dur <= 48*time.Hour+time.Minute:
			win.granularity = "hour"
		default:
			win.granularity = "day"
		}
	} else {
		switch rawGran {
		case "5m", "hour", "day":
			win.granularity = rawGran
		default:
			return win, invalid
		}
	}
	return win, nil
}

// myUsageAnalytics implements GET /api/v1/usage/analytics for any authenticated portal user
// (strictly scoped to the caller's own member_id).
func (s *Server) myUsageAnalytics(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.serveUsageAnalytics(w, r, i, true)
}

// usageAnalytics implements GET /api/v1/tenant/usage/analytics for admin/ops/finance.
func (s *Server) usageAnalytics(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !canViewTenantUsage(i) && !i.DeptAdmin() {
		return denied
	}
	return s.serveUsageAnalytics(w, r, i, false)
}

const analyticsUsageDepartment = `COALESCE(NULLIF(department_id,''),
    (SELECT NULLIF(m.department,'') FROM members m WHERE m.tenant=usage_requests.tenant AND m.id=usage_requests.member),'unassigned')`

func (s *Server) serveUsageAnalytics(w http.ResponseWriter, r *http.Request, i Identity, selfOnly bool) error {
	ctx := r.Context()
	db := s.readDB()
	zone := i.billingLocation()
	now := time.Now().In(zone)
	win, err := parseAnalyticsWindow(r, now, zone)
	if err != nil {
		return err
	}

	q := r.URL.Query()
	filterMember := strings.TrimSpace(q.Get("member_id"))
	if selfOnly {
		filterMember = i.Member
	} else if filterMember != "" && !validUUID(filterMember) {
		return invalid
	}
	dept, err := i.departmentScope(q.Get("department_id"))
	if err != nil {
		return err
	}
	if i.DeptAdmin() && filterMember != "" {
		if err := i.requireDepartmentMember(ctx, db, filterMember); err != nil {
			return err
		}
	}
	filterModel := strings.TrimSpace(q.Get("model"))
	filterGroup := strings.TrimSpace(q.Get("group"))
	filterEndpoint := strings.TrimSpace(q.Get("endpoint"))
	filterChannel := strings.TrimSpace(q.Get("channel_id"))
	if filterChannel != "" && !validUUID(filterChannel) {
		return invalid
	}

	startUnix := win.start.Unix()
	endUnix := win.end.Unix()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
	dailyWindowStart := todayStart.AddDate(0, 0, -(win.days - 1))
	startDay := dailyWindowStart.Format("2006-01-02")
	currentMonth := billingMonth(now, zone)

	// Build shared SQL WHERE predicate for usage_requests queries.
	whereSQL := "tenant=$1 AND created>=$2 AND created<$3"
	baseArgs := []any{i.Tenant, startUnix, endUnix}
	nextArg := func(v any) string {
		baseArgs = append(baseArgs, v)
		return fmt.Sprintf("$%d", len(baseArgs))
	}
	if dept != "" {
		whereSQL += " AND " + analyticsUsageDepartment + "=" + nextArg(dept)
	}
	if filterMember != "" {
		whereSQL += " AND member=" + nextArg(filterMember)
	}
	if filterModel != "" {
		whereSQL += " AND route=" + nextArg(filterModel)
	}
	if filterEndpoint != "" {
		p := nextArg(filterEndpoint)
		if filterEndpoint == "/v1/responses" {
			whereSQL += fmt.Sprintf(" AND (endpoint=%s OR endpoint='')", p)
		} else {
			whereSQL += " AND endpoint=" + p
		}
	}
	if filterChannel != "" {
		whereSQL += " AND channel_id=" + nextArg(filterChannel)
	}
	if filterGroup != "" {
		p := nextArg(filterGroup)
		whereSQL += fmt.Sprintf(" AND (channel_group=%s OR department_id=%s OR department_name=%s)", p, p, p)
	}

	// 1. Load departments & active tenant members (including 0-usage hires & budget metadata).
	deptNames := map[string]string{"": "未分配部门"}
	deptMemberCounts := map[string]int{}
	dRows, err := db.QueryContext(ctx, `SELECT id,name FROM departments WHERE tenant=$1 AND ($2='' OR id=$2)`, i.Tenant, dept)
	if err != nil {
		return err
	}
	for dRows.Next() {
		var id, name string
		if err := dRows.Scan(&id, &name); err != nil {
			dRows.Close()
			return err
		}
		deptNames[id] = name
	}
	dRows.Close()
	if err := dRows.Err(); err != nil {
		return err
	}

	type memberMeta struct {
		name, role, deptID              string
		active                          bool
		capMicro, monthSpent, monthResv int64
		budgetVersion                   int64
	}
	membersMap := map[string]memberMeta{}
	totalActiveMembers := 0
	mQuery := `SELECT m.id,m.name,m.role,m.department,m.active,` + analyticsMemberCap + `,
        COALESCE(c.version,1),COALESCE(p.spent,0),COALESCE(p.reserved,0)` + analyticsMemberFrom
	mArgs := []any{i.Tenant, currentMonth, dept}
	if selfOnly {
		mQuery += " AND m.id=$4"
		mArgs = append(mArgs, i.Member)
	}
	mRows, err := db.QueryContext(ctx, mQuery, mArgs...)
	if err != nil {
		return err
	}
	for mRows.Next() {
		var id, name, role, deptID string
		var activeInt int
		var capVal sql.NullInt64
		var bVer, mSpent, mResv int64
		if err := mRows.Scan(&id, &name, &role, &deptID, &activeInt, &capVal, &bVer, &mSpent, &mResv); err != nil {
			mRows.Close()
			return err
		}
		limit := capVal.Int64
		isActive := activeInt != 0
		if isActive {
			totalActiveMembers++
			deptMemberCounts[deptID]++
		}
		membersMap[id] = memberMeta{
			name: name, role: role, deptID: deptID, active: isActive,
			capMicro: limit, monthSpent: mSpent, monthResv: mResv, budgetVersion: bVer,
		}
	}
	mRows.Close()
	if err := mRows.Err(); err != nil {
		return err
	}

	// Load channel metadata for provenance labels ("DeepSeek · 官方渠道").
	type chMeta struct {
		displayName, providerType, sourceKind, publicName string
	}
	channelMetaMap := map[string]chMeta{}
	chRows, err := db.QueryContext(ctx, "SELECT id, public_name, display_name, provider_type, source_kind, upstream_base_url FROM dynamic_model_channels WHERE tenant=$1", i.Tenant)
	if err != nil {
		return err
	}
	for chRows.Next() {
		var cid, pub, disp, prov, sk, base string
		if err := chRows.Scan(&cid, &pub, &disp, &prov, &sk, &base); err != nil {
			chRows.Close()
			return err
		}
		channelMetaMap[cid] = chMeta{
			displayName:  disp,
			providerType: prov,
			sourceKind:   inferSourceKind(prov, base, sk),
			publicName:   pub,
		}
	}
	chRows.Close()
	if err := chRows.Err(); err != nil {
		return err
	}

	// 2. SQL Aggregate: Totals
	var totals analyticsTotals
	var reqWholesaleMicro int64
	var avgLatF, avgTTFTF float64
	var activeMembersCount int
	err = db.QueryRowContext(ctx, `
		SELECT
			COUNT(CASE WHEN state='settled' THEN 1 END),
			COUNT(CASE WHEN state='reconciliation_required' OR (state='released' AND (http_status>=400 OR error_code<>'')) THEN 1 END),
			COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(amount,0) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='settled' THEN CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='settled' THEN wholesale_micro ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(input_tokens,0) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(cached_tokens,0) ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='settled' THEN cache_creation_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(output_tokens,0) ELSE 0 END), 0),
			COALESCE(AVG(CASE WHEN state='settled' AND latency_ms>0 THEN latency_ms END), 0),
			COALESCE(AVG(CASE WHEN state='settled' AND ttft_ms>0 THEN ttft_ms END), 0),
			COUNT(DISTINCT CASE WHEN state='settled' AND member<>'' THEN member END)
		FROM usage_requests WHERE `+whereSQL, baseArgs...).Scan(
		&totals.Requests, &totals.FailedRequests, &totals.RetailMicro, &totals.StandardMicro, &reqWholesaleMicro,
		&totals.InputTokens, &totals.CachedTokens, &totals.CacheCreationTokens, &totals.OutputTokens,
		&avgLatF, &avgTTFTF, &activeMembersCount)
	if err != nil {
		return err
	}
	totals.ActualMicro = totals.RetailMicro
	totals.WholesaleMicro = reqWholesaleMicro
	totals.CacheReadTokens = totals.CachedTokens
	totals.TotalTokens = totals.InputTokens + totals.OutputTokens
	totals.UncachedInputTokens = max(totals.InputTokens-totals.CacheReadTokens-totals.CacheCreationTokens, 0)
	if totals.InputTokens > 0 {
		totals.CacheHitRate = round2(float64(totals.CacheReadTokens) * 100.0 / float64(totals.InputTokens))
	}
	if totalAttempts := totals.Requests + totals.FailedRequests; totalAttempts > 0 {
		totals.ErrorRate = round2(float64(totals.FailedRequests) * 100.0 / float64(totalAttempts))
	}
	totals.AvgLatencyMS = int64(math.Round(avgLatF))
	totals.AvgTTFTMS = int64(math.Round(avgTTFTF))
	totals.ActiveMembers = activeMembersCount

	// 3. SQL GROUP BY: by_model
	modelAgg := map[string]*analyticsModelItem{}
	modRows, err := db.QueryContext(ctx, `
		SELECT route,
		       COUNT(*),
		       COALESCE(SUM(COALESCE(amount,0)),0),
		       COALESCE(SUM(CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END),0),
		       COALESCE(SUM(wholesale_micro),0),
		       COALESCE(SUM(COALESCE(input_tokens,0)),0),
		       COALESCE(SUM(COALESCE(output_tokens,0)),0),
		       COALESCE(SUM(COALESCE(cached_tokens,0)),0),
		       COALESCE(SUM(cache_creation_tokens),0),
		       COALESCE(AVG(CASE WHEN latency_ms>0 THEN latency_ms END),0)
		FROM usage_requests
		WHERE `+whereSQL+` AND state='settled'
		GROUP BY route`, baseArgs...)
	if err != nil {
		return err
	}
	for modRows.Next() {
		var it analyticsModelItem
		var lat float64
		if err := modRows.Scan(&it.Model, &it.Requests, &it.RetailMicro, &it.StandardMicro, &it.WholesaleMicro,
			&it.InputTokens, &it.OutputTokens, &it.CacheReadTokens, &it.CacheCreationTokens, &lat); err != nil {
			modRows.Close()
			return err
		}
		it.ActualMicro = it.RetailMicro
		it.Tokens = it.InputTokens + it.OutputTokens
		it.AvgLatencyMS = int64(math.Round(lat))
		cp := it
		modelAgg[it.Model] = &cp
	}
	modRows.Close()
	if err := modRows.Err(); err != nil {
		return err
	}

	// 4. SQL GROUP BY: by_endpoint
	byEndpoint := make([]analyticsEndpointItem, 0)
	epRows, err := db.QueryContext(ctx, `
		SELECT CASE WHEN endpoint='' THEN '/v1/responses' ELSE endpoint END AS ep,
		       COUNT(*),
		       COALESCE(SUM(COALESCE(input_tokens,0)+COALESCE(output_tokens,0)),0),
		       COALESCE(SUM(COALESCE(amount,0)),0),
		       COALESCE(SUM(CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END),0)
		FROM usage_requests
		WHERE `+whereSQL+` AND state='settled'
		GROUP BY ep`, baseArgs...)
	if err != nil {
		return err
	}
	for epRows.Next() {
		var it analyticsEndpointItem
		if err := epRows.Scan(&it.Endpoint, &it.Requests, &it.Tokens, &it.ActualMicro, &it.StandardMicro); err != nil {
			epRows.Close()
			return err
		}
		byEndpoint = append(byEndpoint, it)
	}
	epRows.Close()
	if err := epRows.Err(); err != nil {
		return err
	}
	slices.SortFunc(byEndpoint, func(a, b analyticsEndpointItem) int {
		if a.Tokens != b.Tokens {
			if a.Tokens > b.Tokens {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Endpoint, b.Endpoint)
	})

	// 5. SQL GROUP BY: by_group (channel_group fallback to department_name)
	byGroup := make([]analyticsGroupItem, 0)
	grpRows, err := db.QueryContext(ctx, `
		SELECT
			CASE WHEN channel_group<>'' THEN channel_group WHEN department_id<>'' THEN department_id ELSE 'default' END AS gid,
			CASE WHEN channel_group<>'' THEN channel_group WHEN department_name<>'' THEN department_name ELSE '默认分组' END AS gname,
			COUNT(*),
			COALESCE(SUM(COALESCE(input_tokens,0)+COALESCE(output_tokens,0)),0),
			COALESCE(SUM(COALESCE(amount,0)),0),
			COALESCE(SUM(CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END),0),
			COALESCE(SUM(wholesale_micro),0)
		FROM usage_requests
		WHERE `+whereSQL+` AND state='settled'
		GROUP BY gid, gname`, baseArgs...)
	if err != nil {
		return err
	}
	for grpRows.Next() {
		var it analyticsGroupItem
		if err := grpRows.Scan(&it.GroupID, &it.GroupName, &it.Requests, &it.Tokens, &it.ActualMicro, &it.StandardMicro, &it.WholesaleMicro); err != nil {
			grpRows.Close()
			return err
		}
		byGroup = append(byGroup, it)
	}
	grpRows.Close()
	if err := grpRows.Err(); err != nil {
		return err
	}
	slices.SortFunc(byGroup, func(a, b analyticsGroupItem) int {
		if a.ActualMicro != b.ActualMicro {
			if a.ActualMicro > b.ActualMicro {
				return -1
			}
			return 1
		}
		if a.Tokens > b.Tokens {
			return -1
		}
		if a.Tokens < b.Tokens {
			return 1
		}
		return strings.Compare(a.GroupName, b.GroupName)
	})

	// 6. SQL GROUP BY: time_series & daily_series
	var bucketSec int64 = 3600
	if win.granularity == "5m" {
		bucketSec = 300
	}
	type tsAgg struct {
		inTok, outTok, cacheCreate, cacheRead, reqs, errs, actual, std int64
		latSum, latCnt                                                 int64
	}
	tsSlots := make([]analyticsTimeSeriesPoint, 0)
	tsSlotIdx := map[string]int{}
	switch win.granularity {
	case "5m":
		alignedStart := (startUnix / 300) * 300
		alignedEnd := ((endUnix - 1) / 300) * 300
		for ts := alignedStart; ts <= alignedEnd; ts += 300 {
			t := time.Unix(ts, 0).In(zone)
			key := strconv.FormatInt(ts, 10)
			tsSlotIdx[key] = len(tsSlots)
			tsSlots = append(tsSlots, analyticsTimeSeriesPoint{
				Bucket: t.UTC().Format(time.RFC3339),
				Label:  t.Format("15:04"),
			})
		}
	case "hour":
		alignedStart := (startUnix / 3600) * 3600
		alignedEnd := ((endUnix - 1) / 3600) * 3600
		for ts := alignedStart; ts <= alignedEnd; ts += 3600 {
			t := time.Unix(ts, 0).In(zone)
			key := strconv.FormatInt(ts, 10)
			tsSlotIdx[key] = len(tsSlots)
			tsSlots = append(tsSlots, analyticsTimeSeriesPoint{
				Bucket: t.UTC().Format(time.RFC3339),
				Label:  t.Format("01-02 15:00"),
			})
		}
	default: // "day"
		for d := time.Date(win.start.Year(), win.start.Month(), win.start.Day(), 0, 0, 0, 0, zone); !d.After(win.end); d = d.AddDate(0, 0, 1) {
			if d.Equal(win.end) {
				break
			}
			dayKey := d.Format("2006-01-02")
			tsSlotIdx[dayKey] = len(tsSlots)
			tsSlots = append(tsSlots, analyticsTimeSeriesPoint{
				Bucket: dayKey,
				Label:  d.Format("01-02"),
			})
		}
	}

	// Build continuous daily_series for backward compatibility.
	dailyIndex := make(map[string]int, win.days)
	dailySeries := make([]analyticsDailyPoint, win.days)
	for idx := 0; idx < win.days; idx++ {
		d := dailyWindowStart.AddDate(0, 0, idx).Format("2006-01-02")
		dailyIndex[d] = idx
		dailySeries[idx] = analyticsDailyPoint{Day: d}
	}

	tsAccum := make([]tsAgg, len(tsSlots))
	tsRows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT (created / %d) * %d AS bts,
		       COUNT(CASE WHEN state='settled' THEN 1 END),
		       COUNT(CASE WHEN state='reconciliation_required' OR (state='released' AND (http_status>=400 OR error_code<>'')) THEN 1 END),
		       COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(input_tokens,0) ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(output_tokens,0) ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state='settled' THEN cache_creation_tokens ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(cached_tokens,0) ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(amount,0) ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state='settled' THEN CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state='settled' AND latency_ms>0 THEN latency_ms ELSE 0 END), 0),
		       COUNT(CASE WHEN state='settled' AND latency_ms>0 THEN 1 END),
            COALESCE(SUM(CASE WHEN state='settled' THEN wholesale_micro ELSE 0 END),0)
        FROM usage_requests
		WHERE `+whereSQL+`
		GROUP BY bts
		ORDER BY bts ASC`, bucketSec, bucketSec), baseArgs...)
	if err != nil {
		return err
	}
	for tsRows.Next() {
		var bts, reqs, errs, inTok, outTok, ccTok, crTok, actMic, stdMic, latSum, latCnt, wholesale int64
		if err := tsRows.Scan(&bts, &reqs, &errs, &inTok, &outTok, &ccTok, &crTok, &actMic, &stdMic, &latSum, &latCnt, &wholesale); err != nil {
			tsRows.Close()
			return err
		}
		dayKey := time.Unix(bts, 0).In(zone).Format("2006-01-02")
		if pos, ok := dailyIndex[dayKey]; ok {
			dailySeries[pos].RetailMicro += actMic
			dailySeries[pos].WholesaleMicro += wholesale
			dailySeries[pos].Requests += reqs
		}
		slotKey := strconv.FormatInt(bts, 10)
		if win.granularity == "day" {
			slotKey = dayKey
		}
		if pos, ok := tsSlotIdx[slotKey]; ok {
			tsAccum[pos].reqs += reqs
			tsAccum[pos].errs += errs
			tsAccum[pos].inTok += inTok
			tsAccum[pos].outTok += outTok
			tsAccum[pos].cacheCreate += ccTok
			tsAccum[pos].cacheRead += crTok
			tsAccum[pos].actual += actMic
			tsAccum[pos].std += stdMic
			tsAccum[pos].latSum += latSum
			tsAccum[pos].latCnt += latCnt
		}
	}
	tsRows.Close()
	if err := tsRows.Err(); err != nil {
		return err
	}
	for idx := range tsSlots {
		a := tsAccum[idx]
		tsSlots[idx].Requests = a.reqs
		tsSlots[idx].Errors = a.errs
		tsSlots[idx].InputTokens = a.inTok
		tsSlots[idx].OutputTokens = a.outTok
		tsSlots[idx].CacheCreationTokens = a.cacheCreate
		tsSlots[idx].CacheReadTokens = a.cacheRead
		tsSlots[idx].UncachedInputTokens = max(a.inTok-a.cacheRead-a.cacheCreate, 0)
		if a.inTok > 0 {
			tsSlots[idx].CacheHitRate = round2(float64(a.cacheRead) * 100.0 / float64(a.inTok))
		}
		if a.latCnt > 0 {
			tsSlots[idx].AvgLatencyMS = a.latSum / a.latCnt
		}
		tsSlots[idx].ActualMicro = a.actual
		tsSlots[idx].StandardMicro = a.std
	}

	// 7. SQL GROUP BY: by_member & by_department + provenance (models_used, channel_sources)
	deptAgg := map[string]*analyticsDeptItem{}
	for id, name := range deptNames {
		if id != "" && (!selfOnly || deptMemberCounts[id] > 0) {
			deptAgg[id] = &analyticsDeptItem{
				DepartmentID:   id,
				DepartmentName: name,
				Members:        deptMemberCounts[id],
			}
		}
	}

	memberAgg := map[string]*analyticsMemberItem{}
	// Seed ALL active members first (so 0-usage new hires appear in quota table!).
	for mid, meta := range membersMap {
		if !meta.active && !selfOnly {
			continue
		}
		if filterMember != "" && mid != filterMember {
			continue
		}
		deptName := deptNames[meta.deptID]
		if deptName == "" {
			deptName = "未分配部门"
		}
		memberAgg[mid] = &analyticsMemberItem{
			MemberID:       mid,
			Name:           meta.name,
			Role:           meta.role,
			DepartmentID:   meta.deptID,
			DepartmentName: deptName,
			ModelsUsed:     []string{},
			ChannelSources: []string{},
			LimitMicro:     meta.capMicro,
			ReservedMicro:  meta.monthResv,
			BudgetVersion:  meta.budgetVersion,
		}
	}

	memRows, err := db.QueryContext(ctx, `
		SELECT member, COALESCE(MAX(member_name),''), COALESCE(MAX(department_id),''), COALESCE(MAX(department_name),''),
		       COUNT(*),
		       COALESCE(SUM(COALESCE(input_tokens,0)+COALESCE(output_tokens,0)),0),
		       COALESCE(SUM(COALESCE(amount,0)),0),
		       COALESCE(SUM(CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END),0)
		FROM usage_requests
		WHERE `+whereSQL+` AND state='settled'
		GROUP BY member`, baseArgs...)
	if err != nil {
		return err
	}
	for memRows.Next() {
		var mid, reqName, reqDeptID, reqDeptName string
		var reqs, toks, retMic, stdMic int64
		if err := memRows.Scan(&mid, &reqName, &reqDeptID, &reqDeptName, &reqs, &toks, &retMic, &stdMic); err != nil {
			memRows.Close()
			return err
		}
		meta, known := membersMap[mid]
		deptID := reqDeptID
		if known {
			deptID = meta.deptID
		}
		deptName := deptNames[deptID]
		if deptName == "" {
			if reqDeptName != "" {
				deptName = reqDeptName
			} else {
				deptName = "未分配部门"
			}
		}
		dItem, ok := deptAgg[deptID]
		if !ok {
			dItem = &analyticsDeptItem{DepartmentID: deptID, DepartmentName: deptName, Members: deptMemberCounts[deptID]}
			deptAgg[deptID] = dItem
		}
		dItem.RetailMicro += retMic
		dItem.Requests += reqs

		mItem, ok := memberAgg[mid]
		if !ok {
			mName := reqName
			var limitMicro, resvMicro, bVer int64
			var role string
			if known {
				mName = meta.name
				limitMicro = meta.capMicro
				resvMicro = meta.monthResv
				bVer = meta.budgetVersion
				role = meta.role
			}
			if mName == "" {
				mName = mid
			}
			mItem = &analyticsMemberItem{
				MemberID:       mid,
				Name:           mName,
				Role:           role,
				DepartmentID:   deptID,
				DepartmentName: deptName,
				ModelsUsed:     []string{},
				ChannelSources: []string{},
				LimitMicro:     limitMicro,
				ReservedMicro:  resvMicro,
				BudgetVersion:  bVer,
			}
			memberAgg[mid] = mItem
		}
		mItem.RetailMicro += retMic
		mItem.ActualMicro += retMic
		mItem.StandardMicro += stdMic
		mItem.Requests += reqs
		mItem.Tokens += toks
	}
	memRows.Close()
	if err := memRows.Err(); err != nil {
		return err
	}

	// Populate per-member models_used & channel_sources provenance.
	memberModels := map[string]map[string]bool{}
	memberSources := map[string]map[string]bool{}
	provRows, err := db.QueryContext(ctx, `
		SELECT DISTINCT member, route, channel_id, source_kind
		FROM usage_requests
		WHERE `+whereSQL+` AND state='settled'`, baseArgs...)
	if err != nil {
		return err
	}
	for provRows.Next() {
		var mid, route, cid, sk string
		if err := provRows.Scan(&mid, &route, &cid, &sk); err != nil {
			provRows.Close()
			return err
		}
		if route != "" {
			if memberModels[mid] == nil {
				memberModels[mid] = map[string]bool{}
			}
			memberModels[mid][route] = true
		}
		srcLabel := ""
		if cm, ok := channelMetaMap[cid]; ok {
			effSK := sk
			if effSK == "" {
				effSK = cm.sourceKind
			}
			srcLabel = sourceKindDisplayLabel(cm.providerType, effSK)
		} else if sk != "" {
			srcLabel = sourceKindDisplayLabel("", sk)
		} else if route != "" {
			if preset, ok := matchCatalogModel(route); ok {
				srcLabel = sourceKindDisplayLabel(preset.Provider, "official")
			}
		}
		if srcLabel != "" {
			if memberSources[mid] == nil {
				memberSources[mid] = map[string]bool{}
			}
			memberSources[mid][srcLabel] = true
		}
	}
	provRows.Close()
	if err := provRows.Err(); err != nil {
		return err
	}
	for mid, item := range memberAgg {
		if mods := memberModels[mid]; len(mods) > 0 {
			list := make([]string, 0, len(mods))
			for m := range mods {
				list = append(list, m)
			}
			slices.Sort(list)
			item.ModelsUsed = list
		}
		if srcs := memberSources[mid]; len(srcs) > 0 {
			list := make([]string, 0, len(srcs))
			for s := range srcs {
				list = append(list, s)
			}
			slices.Sort(list)
			item.ChannelSources = list
		}
	}

	// 8. Reconcile channel_usage_daily (backward-compat wholesale & failover telemetry).
	channelAgg := map[string]*analyticsChannelItem{}
	usageRequestsEmpty := totals.Requests == 0
	useDailyWholesaleFallback := reqWholesaleMicro == 0
	// Daily channel totals have no member, department or intraday dimension.
	// Never mix them into a narrower scope.
	if !selfOnly && dept == "" && filterMember == "" && filterEndpoint == "" && filterGroup == "" && win.start.Equal(dailyWindowStart) && win.rangeLabel != "custom" {
		cRows, err := db.QueryContext(ctx, `
			SELECT channel_id, public_name, day, requests, failovers, input_tokens, cached_tokens, output_tokens, retail_micro, wholesale_micro
			FROM channel_usage_daily
			WHERE tenant=$1 AND day>=$2 AND day<=$3`, i.Tenant, startDay, now.Format(time.DateOnly))
		if err != nil {
			return err
		}
		for cRows.Next() {
			var cid, pubName, day string
			var reqs, fails, inTok, cacheTok, outTok, retMicro, whMicro int64
			if err := cRows.Scan(&cid, &pubName, &day, &reqs, &fails, &inTok, &cacheTok, &outTok, &retMicro, &whMicro); err != nil {
				cRows.Close()
				return err
			}
			if filterModel != "" && pubName != filterModel {
				continue
			}
			if filterChannel != "" && cid != filterChannel {
				continue
			}
			if useDailyWholesaleFallback {
				totals.WholesaleMicro += whMicro
			}
			if pos, ok := dailyIndex[day]; ok {
				if useDailyWholesaleFallback {
					dailySeries[pos].WholesaleMicro += whMicro
				}
				if usageRequestsEmpty {
					dailySeries[pos].RetailMicro += retMicro
					dailySeries[pos].Requests += reqs
				}
			}
			if usageRequestsEmpty {
				totals.RetailMicro += retMicro
				totals.ActualMicro += retMicro
				totals.StandardMicro += retMicro
				totals.Requests += reqs
				totals.InputTokens += inTok
				totals.CachedTokens += cacheTok
				totals.CacheReadTokens += cacheTok
				totals.OutputTokens += outTok
				totals.TotalTokens += inTok + outTok
			}
			modItem, ok := modelAgg[pubName]
			if !ok {
				modItem = &analyticsModelItem{Model: pubName}
				modelAgg[pubName] = modItem
			}
			if useDailyWholesaleFallback {
				modItem.WholesaleMicro += whMicro
			}
			if usageRequestsEmpty {
				modItem.RetailMicro += retMicro
				modItem.ActualMicro += retMicro
				modItem.StandardMicro += retMicro
				modItem.Requests += reqs
				modItem.InputTokens += inTok
				modItem.OutputTokens += outTok
				modItem.Tokens += inTok + outTok
			}

			chKey := cid
			if chKey == "" {
				chKey = pubName
			}
			cItem, ok := channelAgg[chKey]
			if !ok {
				cm := channelMetaMap[cid]
				cItem = &analyticsChannelItem{
					ChannelID:   cid,
					PublicName:  pubName,
					DisplayName: cm.displayName,
					SourceKind:  cm.sourceKind,
					SourceLabel: sourceKindDisplayLabel(cm.providerType, cm.sourceKind),
				}
				channelAgg[chKey] = cItem
			}
			cItem.RetailMicro += retMicro
			cItem.WholesaleMicro += whMicro
			cItem.Requests += reqs
			cItem.Failovers += fails
		}
		cRows.Close()
		if err := cRows.Err(); err != nil {
			return err
		}
	}

	if len(channelAgg) == 0 && totals.Requests > 0 {
		// Filtered views cannot read the tenant-wide per-day rollup. Preserve
		// the real winning channel for each request, including failovers.
		rows, err := db.QueryContext(ctx, `SELECT channel_id,route,COUNT(*),COALESCE(SUM(amount),0),
            SUM(wholesale_micro),SUM(failover_attempts) FROM usage_requests
            WHERE `+whereSQL+` AND state='settled' GROUP BY channel_id,route`, baseArgs...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var item analyticsChannelItem
			if err := rows.Scan(&item.ChannelID, &item.PublicName, &item.Requests, &item.RetailMicro, &item.WholesaleMicro, &item.Failovers); err != nil {
				rows.Close()
				return err
			}
			if cm, ok := channelMetaMap[item.ChannelID]; ok {
				item.DisplayName = cm.displayName
				item.SourceKind = cm.sourceKind
				item.SourceLabel = sourceKindDisplayLabel(cm.providerType, cm.sourceKind)
			}
			if item.ChannelID == "" {
				item.ChannelID = makeModelID(item.PublicName)
			}
			channelAgg[item.ChannelID+"\x00"+item.PublicName] = &item
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	if totals.WholesaleMicro > 0 {
		totals.MarginMicro = totals.RetailMicro - totals.WholesaleMicro
	}
	totals.TotalMembers = totalActiveMembers
	seatCount := totalActiveMembers
	if seatCount < 1 {
		seatCount = 1
	}
	totals.SaaSBenchmarkSeatMicro = saasBenchmarkSeatMicro
	totals.EstimatedSaaSMicro = (int64(seatCount) * saasBenchmarkSeatMicro * int64(win.days)) / 30
	if totals.EstimatedSaaSMicro > totals.RetailMicro {
		totals.EstimatedSavingsMicro = totals.EstimatedSaaSMicro - totals.RetailMicro
	}
	if !selfOnly {
		totals.PendingBudgetRequests, err = countDepartmentPendingRequestsErr(ctx, db, i.Tenant, now, zone, dept)
		if err != nil {
			return err
		}
	}

	byDepartment := make([]analyticsDeptItem, 0, len(deptAgg))
	for _, item := range deptAgg {
		if item.DepartmentID == "" && item.Requests == 0 && item.Members == 0 {
			continue
		}
		byDepartment = append(byDepartment, *item)
	}
	slices.SortFunc(byDepartment, func(a, b analyticsDeptItem) int {
		if a.RetailMicro != b.RetailMicro {
			if a.RetailMicro > b.RetailMicro {
				return -1
			}
			return 1
		}
		return b.Members - a.Members
	})

	// The monthly budget denominator and usage must share a billing period,
	// regardless of the chart's window, model, endpoint or channel filters.
	monthlyRows, err := db.QueryContext(ctx, `SELECT member,COALESCE(SUM(amount),0),COUNT(*),
        COALESCE(SUM(COALESCE(input_tokens,0)+COALESCE(output_tokens,0)),0)
        FROM usage_requests WHERE tenant=$1 AND month=$2 AND state='settled'
          AND ($3='' OR member=$3) AND ($4='' OR `+analyticsUsageDepartment+`=$4)
        GROUP BY member`, i.Tenant, currentMonth, filterMember, dept)
	if err != nil {
		return err
	}
	for monthlyRows.Next() {
		var mid string
		var spent, requests, tokens int64
		if err := monthlyRows.Scan(&mid, &spent, &requests, &tokens); err != nil {
			monthlyRows.Close()
			return err
		}
		if item := memberAgg[mid]; item != nil {
			item.MonthlySpentMicro, item.MonthlyRequests, item.MonthlyTokens = spent, requests, tokens
		}
	}
	monthlyRows.Close()
	if err := monthlyRows.Err(); err != nil {
		return err
	}
	byMember := make([]analyticsMemberItem, 0, len(memberAgg))
	for mid, item := range memberAgg {
		if item.MonthlyRequests == 0 && membersMap[mid].monthSpent > 0 {
			item.MonthlySpentMicro = membersMap[mid].monthSpent
		}
		if item.LimitMicro > 0 {
			item.RemainingMicro = item.LimitMicro - item.MonthlySpentMicro - item.ReservedMicro
			item.MonthlyUsagePct = math.Round(float64(item.MonthlySpentMicro)*100/float64(item.LimitMicro)*10) / 10
			item.UsagePct = item.MonthlyUsagePct
		}
		byMember = append(byMember, *item)
	}
	slices.SortFunc(byMember, func(a, b analyticsMemberItem) int {
		if a.RetailMicro != b.RetailMicro {
			if a.RetailMicro > b.RetailMicro {
				return -1
			}
			return 1
		}
		if a.Requests != b.Requests {
			if a.Requests > b.Requests {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(byMember) > 200 {
		byMember = byMember[:200]
	}

	byModel := make([]analyticsModelItem, 0, len(modelAgg))
	for _, item := range modelAgg {
		byModel = append(byModel, *item)
	}
	slices.SortFunc(byModel, func(a, b analyticsModelItem) int {
		if a.RetailMicro != b.RetailMicro {
			if a.RetailMicro > b.RetailMicro {
				return -1
			}
			return 1
		}
		if a.Tokens != b.Tokens {
			if a.Tokens > b.Tokens {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Model, b.Model)
	})

	byChannel := make([]analyticsChannelItem, 0, len(channelAgg))
	for _, item := range channelAgg {
		byChannel = append(byChannel, *item)
	}
	slices.SortFunc(byChannel, func(a, b analyticsChannelItem) int {
		if a.RetailMicro != b.RetailMicro {
			if a.RetailMicro > b.RetailMicro {
				return -1
			}
			return 1
		}
		if a.Requests > b.Requests {
			return -1
		}
		if a.Requests < b.Requests {
			return 1
		}
		return strings.Compare(a.PublicName, b.PublicName)
	})

	var poolSummary analyticsPoolSummary
	if selfOnly {
		if m := memberAgg[i.Member]; m != nil {
			poolSummary.AllocatedMicro = m.LimitMicro
			poolSummary.ActualSpentMicro = m.MonthlySpentMicro
			poolSummary.ReservedMicro = m.ReservedMicro
		}
	} else if dept == "" {
		poolSummary, err = readTenantPoolSummary(ctx, db, i.Tenant, currentMonth)
	} else {
		poolSummary, err = readDepartmentPoolSummary(ctx, db, i.Tenant, currentMonth, dept)
	}
	if err != nil {
		return err
	}

	if !selfOnly && !i.DeptAdmin() {
		s.ScheduleQuotaThresholdCheck(i.Tenant, "")
	}

	showWholesale := s.canSeeTenantWholesale(i)
	if !showWholesale {
		totals.hideWholesale = true
		totals.WholesaleMicro = 0
		totals.MarginMicro = 0
		for n := range dailySeries {
			dailySeries[n].hideWholesale = true
			dailySeries[n].WholesaleMicro = 0
		}
		for n := range byGroup {
			byGroup[n].hideWholesale = true
			byGroup[n].WholesaleMicro = 0
		}
		for n := range byModel {
			byModel[n].hideWholesale = true
			byModel[n].WholesaleMicro = 0
		}
		for n := range byChannel {
			byChannel[n].hideWholesale = true
			byChannel[n].WholesaleMicro = 0
		}
	}
	respond(w, http.StatusOK, map[string]any{
		"wholesale_visible": showWholesale,
		"range":             win.rangeLabel,
		"fx_cny_per_usd":    fxCNYPerUSD(),
		"granularity":       win.granularity,
		"start_at":          win.start.UTC().Format(time.RFC3339),
		"end_at":            win.end.UTC().Format(time.RFC3339),
		"period_days":       win.days,
		"totals":            totals,
		"time_series":       tsSlots,
		"daily_series":      dailySeries,
		"by_model":          byModel,
		"by_group":          byGroup,
		"by_endpoint":       byEndpoint,
		"by_department":     byDepartment,
		"by_member":         byMember,
		"by_channel":        byChannel,
		"pool_summary":      poolSummary,
	})
	return nil
}

func (v analyticsTotals) MarshalJSON() ([]byte, error) {
	type plain analyticsTotals
	if !v.hideWholesale {
		return json.Marshal(plain(v))
	}
	return json.Marshal(struct {
		plain
		WholesaleMicro *int64 `json:"wholesale_micro,omitempty"`
		MarginMicro    *int64 `json:"margin_micro,omitempty"`
	}{plain: plain(v)})
}

func (v analyticsDailyPoint) MarshalJSON() ([]byte, error) {
	type plain analyticsDailyPoint
	if !v.hideWholesale {
		return json.Marshal(plain(v))
	}
	return json.Marshal(struct {
		plain
		WholesaleMicro *int64 `json:"wholesale_micro,omitempty"`
	}{plain: plain(v)})
}

func (v analyticsGroupItem) MarshalJSON() ([]byte, error) {
	type plain analyticsGroupItem
	if !v.hideWholesale {
		return json.Marshal(plain(v))
	}
	return json.Marshal(struct {
		plain
		WholesaleMicro *int64 `json:"wholesale_micro,omitempty"`
	}{plain: plain(v)})
}

func (v analyticsModelItem) MarshalJSON() ([]byte, error) {
	type plain analyticsModelItem
	if !v.hideWholesale {
		return json.Marshal(plain(v))
	}
	return json.Marshal(struct {
		plain
		WholesaleMicro *int64 `json:"wholesale_micro,omitempty"`
	}{plain: plain(v)})
}

func (v analyticsChannelItem) MarshalJSON() ([]byte, error) {
	type plain analyticsChannelItem
	if !v.hideWholesale {
		return json.Marshal(plain(v))
	}
	return json.Marshal(struct {
		plain
		WholesaleMicro *int64 `json:"wholesale_micro,omitempty"`
	}{plain: plain(v)})
}
