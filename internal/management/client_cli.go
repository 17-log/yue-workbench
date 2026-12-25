package management

import (
	"cmp"
	"context"
	"database/sql"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/google/uuid"
)

func clientBoundedInt(q url.Values, key string, fallback, upper int) (int, error) {
	if !q.Has(key) {
		return fallback, nil
	}
	n, err := strconv.Atoi(q.Get(key))
	if err != nil {
		return 0, invalid
	}
	return min(max(n, 1), upper), nil
}

type clientCLISkill struct {
	SkillID            string   `json:"skill_id"`
	VersionID          string   `json:"version_id"`
	Slug               string   `json:"slug"`
	DisplayName        string   `json:"display_name"`
	Summary            string   `json:"summary"`
	Scenario           string   `json:"scenario"`
	Version            string   `json:"version"`
	Category           string   `json:"category"`
	Tags               []string `json:"tags"`
	IsDefault          bool     `json:"is_default"`
	InstalledByMe      bool     `json:"installed_by_me"`
	HasScripts         bool     `json:"has_scripts"`
	RiskLevel          string   `json:"risk_level"`
	RequiredConnectors []string `json:"required_connectors"`
	AuthorName         string   `json:"author_name"`
}

type clientSkillHit struct {
	clientCLISkill
	InstallCount int `json:"install_count"`
	published    int64
	rank         int
}

func clientSkillColumns(memberParam int) string {
	return `s.id,v.id,s.slug,s.name,s.summary,v.version,` + skillDefaultRank + `,
		EXISTS(SELECT 1 FROM member_skill_installs mi WHERE mi.tenant=s.tenant AND mi.skill=s.id
			AND mi.installed=1 AND mi.member=$` + strconv.Itoa(memberParam) + `)`
}

var clientSkillVisible = ` WHERE s.tenant=$1 AND s.archived=0 AND v.state='published' AND ` + visibleDepartment(2)

func (h *clientSkillHit) match(q string, terms []string, category string, tags []string) bool {
	if category != "" && strings.ToLower(h.Category) != category {
		return false
	}
	for _, tag := range tags {
		if !slices.ContainsFunc(h.Tags, func(v string) bool { return strings.ToLower(v) == tag }) {
			return false
		}
	}
	if q == "" {
		return true
	}
	fields := make([]string, 0, 6+len(h.Tags))
	fields = append(fields, h.Slug, h.DisplayName, h.Summary, h.Scenario, h.Category, h.AuthorName)
	fields = append(fields, h.Tags...)
	for i, v := range fields {
		fields[i] = strings.ToLower(v)
	}
	if fields[0] == q || fields[1] == q {
		return true
	}
	// A prefix anywhere beats even a name substring. Within each tier
	// the first two fields (slug and display name) take precedence.
	h.rank = 5
	for i, field := range fields {
		priority := 1
		if i >= 2 {
			priority = 2
		}
		switch strings.Index(field, q) {
		case -1:
		case 0:
			h.rank = min(h.rank, priority)
		default:
			h.rank = min(h.rank, priority+2)
		}
	}
	if h.rank < 5 {
		return true
	}
	if len(terms) < 2 {
		return false
	}
	matched := 0
	for _, term := range terms {
		if slices.ContainsFunc(fields, func(field string) bool { return strings.Contains(field, term) }) {
			matched++
		}
	}
	if matched < len(terms) {
		h.rank = 10 + (len(terms) - matched)
	}
	return matched > 0
}

func compareClientSkillHits(a, b clientSkillHit) int {
	if a.rank != b.rank {
		return cmp.Compare(a.rank, b.rank)
	}
	if a.IsDefault != b.IsDefault {
		if a.IsDefault {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(b.InstallCount, a.InstallCount), cmp.Compare(b.published, a.published), cmp.Compare(a.Slug, b.Slug))
}

func (s *Server) clientSkillsSearch(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return err
	}
	params := r.URL.Query()
	limit, err := clientBoundedInt(params, "limit", 20, 50)
	if err != nil {
		return err
	}
	query := strings.TrimSpace(params.Get("q"))
	category := strings.TrimSpace(params.Get("category"))
	if query != "" && !validSkillText(query, 200) || category != "" && !validSkillText(category, 80) {
		return invalid
	}
	var tags []string
	for _, key := range []string{"tags", "tag"} {
		for _, raw := range params[key] {
			for tag := range strings.SplitSeq(raw, ",") {
				tag = strings.TrimSpace(tag)
				if tag == "" {
					continue
				}
				if !validSkillText(tag, 40) || len(tags) >= 10 {
					return invalid
				}
				tags = append(tags, strings.ToLower(tag))
			}
		}
	}

	// Search must stay metadata-only even when legacy versions have no cache.
	rows, err := s.readDB().QueryContext(ctx, `SELECT `+clientSkillColumns(3)+`,
		s.category,s.tags,m.name,`+skillInstallCount+`,`+skillPublishedAt+`,
		COALESCE(pm.scenario,''),COALESCE(pm.has_scripts,0),COALESCE(NULLIF(pm.risk_level,''),'low'),
		COALESCE(pm.required_connectors_json,'[]')`+skillTileJoins+`
		LEFT JOIN skill_pipeline_meta pm ON pm.skill_version=v.id`+clientSkillVisible+`
		AND v.id=(SELECT newest.id FROM skill_versions newest WHERE newest.skill=s.id
			AND newest.state='published' ORDER BY newest.created DESC,newest.rowid DESC LIMIT 1)`,
		ac.Tenant, ac.Department, ac.Member)
	if err != nil {
		return err
	}
	defer rows.Close()
	q, category := strings.ToLower(query), strings.ToLower(category)
	terms := strings.Fields(q)
	items := make([]clientSkillHit, 0, limit+1)
	var anyItems []clientSkillHit
	total, anyTotal := 0, 0
	// Keep only the best page in each pass while counting all matches.
	keep := func(page []clientSkillHit, h clientSkillHit, connectors string) []clientSkillHit {
		pos, _ := slices.BinarySearchFunc(page, h, compareClientSkillHits)
		if pos < limit {
			h.RequiredConnectors = decodeStringSliceJSON(connectors, nil)
			page = slices.Insert(page, pos, h)
		}
		return page[:min(len(page), limit)]
	}
	for rows.Next() {
		var h clientSkillHit
		var rawTags, connectors string
		if err := rows.Scan(&h.SkillID, &h.VersionID, &h.Slug, &h.DisplayName, &h.Summary, &h.Version, &h.IsDefault, &h.InstalledByMe,
			&h.Category, &rawTags, &h.AuthorName, &h.InstallCount, &h.published, &h.Scenario, &h.HasScripts, &h.RiskLevel, &connectors); err != nil {
			return err
		}
		h.Tags = decodeStringSliceJSON(rawTags, nil)
		if !h.match(q, terms, category, tags) {
			continue
		}
		if h.rank < 10 {
			total++
			items = keep(items, h, connectors)
		} else if total == 0 {
			anyTotal++
			anyItems = keep(anyItems, h, connectors)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	match := "all"
	if total == 0 && anyTotal > 0 {
		match, total, items = "any", anyTotal, anyItems
	}
	respond(w, 200, map[string]any{"ok": true, "query": query, "match": match, "total": total, "items": items})
	return nil
}

func (s *Server) clientSkillShow(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return err
	}
	ref := strings.TrimSpace(r.PathValue("slug"))
	var out struct {
		clientCLISkill
		OK             bool               `json:"ok"`
		RiskFindings   []SkillRiskFinding `json:"risk_findings"`
		Files          []string           `json:"files"`
		StepsPreview   []string           `json:"steps_preview"`
		SkillMD        string             `json:"skill_md"`
		SkillMDClean   string             `json:"skill_md_clean"`
		InstallCommand string             `json:"install_command"`
	}
	err := s.readDB().QueryRowContext(ctx, `SELECT `+clientSkillColumns(4)+skillTileJoins+
		clientSkillVisible+` AND (s.slug=$3 OR s.id=$3 OR v.id=$3)
		ORDER BY CASE WHEN v.id=$3 THEN 0 ELSE 1 END,v.created DESC,v.rowid DESC LIMIT 1`,
		ac.Tenant, ac.Department, ref, ac.Member).Scan(&out.SkillID, &out.VersionID, &out.Slug, &out.DisplayName,
		&out.Summary, &out.Version, &out.IsDefault, &out.InstalledByMe)
	if err != nil {
		return err
	}
	enriched, err := s.loadSkillEnrichment(ctx, ac.Identity, []string{out.VersionID})
	if err != nil {
		return err
	}
	e, ok := enriched[out.VersionID]
	if !ok {
		return notFound
	}
	if e.SkillMD == "" && (e.ArchiveSHA256 == "" || slices.Contains(e.Files, "SKILL.md")) {
		e.skillPipelineMeta, err = s.hydrateSkillPipelineMeta(ctx, out.VersionID)
		if err != nil {
			return err
		}
	}
	out.OK = true
	out.AuthorName, out.Category, out.Tags = e.AuthorName, e.Category, nonNilSlice(e.Tags)
	out.Scenario, out.HasScripts, out.RiskLevel = e.Scenario, e.HasScripts, firstNonEmptyString(e.RiskLevel, "low")
	out.RiskFindings = e.RiskFindings
	if out.RiskFindings == nil {
		out.RiskFindings = []SkillRiskFinding{}
	}
	out.RequiredConnectors, out.Files, out.StepsPreview = nonNilSlice(e.RequiredConnectors), nonNilSlice(e.Files), nonNilSlice(e.StepsPreview)
	out.SkillMD = e.SkillMD
	if out.SkillMD != "" && skillpack.StripSkillMarker(out.SkillMD) == out.SkillMD {
		out.SkillMD = skillpack.InjectSkillMarker(out.SkillMD, out.Slug, out.Version)
	}
	out.SkillMDClean = skillpack.StripSkillMarker(out.SkillMD)
	out.InstallCommand = "yue skills install " + out.Slug
	// Synchronous and best-effort so the event is visible when the response arrives.
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO skill_activity(tenant,skill,skill_version,kind,event_key,occurred)
		VALUES($1,$2,$3,'skill.cli_show',$4,$5) ON CONFLICT(tenant,skill_version,kind,event_key) DO NOTHING`,
		ac.Tenant, out.SkillID, out.VersionID, uuid.NewString(), time.Now().Unix())
	respond(w, 200, out)
	return nil
}

func (s *Server) clientConnectors(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	views, err := s.connectorViews(r, ac.Identity, false, gatewayToken(r))
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{"ok": true, "cli_tools": views.CLI, "mcp_connectors": clientDirectMCPViews(views)})
	return nil
}

func (s *Server) clientBudget(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	month := billingMonth(time.Now(), ac.billingLocation())
	var cap sql.NullInt64
	var spent, reserved int64
	// A settled zero-cost request still overrides periods.spent. Only an
	// empty billing month falls back to the ledger snapshot.
	err := s.readDB().QueryRowContext(ctx, `SELECT `+analyticsMemberCap+`,
		COALESCE((SELECT CASE WHEN COUNT(*)>0 THEN COALESCE(SUM(u.amount),0) END
			FROM usage_requests u WHERE u.tenant=m.tenant AND u.member=m.id AND u.month=$2
			AND u.state='settled' AND u.sample_run=''),p.spent,0),
		COALESCE(p.reserved,0)`+analyticsMemberFrom+` AND m.id=$4`, ac.Tenant, month, "", ac.Member).
		Scan(&cap, &spent, &reserved)
	if err != nil {
		return err
	}
	var remaining int64
	var pct float64
	if cap.Valid {
		remaining = max(0, cap.Int64-spent-reserved)
		if cap.Int64 > 0 {
			pct = math.Round(float64(spent)*100/float64(cap.Int64)*10) / 10
		} else if spent > 0 {
			pct = 100
		}
	}
	guard, err := s.readTenantGuardrails(ctx, s.readDB(), ac.Tenant)
	if err != nil {
		return err
	}
	daily, err := guardDailySpend(ctx, s.readDB(), ac.Identity)
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{
		"ok": true, "month": month, "currency": s.Currency(), "fx_cny_per_usd": fxCNYPerUSD(), "billing_mode": s.BillingMode(),
		"member_id": ac.Member, "member_name": ac.Name, "department_name": ac.DepartmentName,
		"limit_micro": cap.Int64, "spent_micro": spent, "reserved_micro": reserved, "remaining_micro": remaining,
		"usage_pct": pct, "unlimited": !cap.Valid,
		"guardrails": map[string]any{
			"rpm_limit": guard.RPMLimit, "tpm_limit": guard.TPMLimit, "daily_spend_micro": guard.DailySpendMicro,
			"daily_spent_micro": daily, "max_single_request_micro": guard.MaxSingleRequestMicro,
			"max_concurrency": guard.MaxConcurrency, "allow_proxy_failover": guard.AllowProxyFailover,
		},
		"can_request_budget": deploymentParticipant(ac.Identity) && !(ac.DeptAdmin() && ac.Department == ""),
		"portal_budget_url":  "/#keys?action=request-budget",
	})
	return nil
}

type clientUsageTotals struct {
	Requests            int64   `json:"requests"`
	FailedRequests      int64   `json:"failed_requests"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CacheHitRate        float64 `json:"cache_hit_rate"`
	ActualMicro         int64   `json:"actual_micro"`
	StandardMicro       int64   `json:"standard_micro"`
	AvgLatencyMS        int64   `json:"avg_latency_ms"`
}

type clientUsageModel struct {
	Model       string `json:"model"`
	Requests    int64  `json:"requests"`
	Tokens      int64  `json:"tokens"`
	ActualMicro int64  `json:"actual_micro"`
}

type clientUsageSkill struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	Invocations int64  `json:"invocations"`
	Requests    int64  `json:"requests"`
	TotalTokens int64  `json:"total_tokens"`
	ActualMicro int64  `json:"actual_micro"`
	LastUsedAt  string `json:"last_used_at"`
}

type clientUsageRequest struct {
	ID           string `json:"id"`
	CreatedAt    string `json:"created_at"`
	Model        string `json:"model"`
	Endpoint     string `json:"endpoint"`
	ChannelName  string `json:"channel_name"`
	HTTPStatus   int64  `json:"http_status"`
	LatencyMS    int64  `json:"latency_ms"`
	TotalTokens  int64  `json:"total_tokens"`
	ActualMicro  int64  `json:"actual_micro"`
	SkillSlug    string `json:"skill_slug"`
	SkillVersion string `json:"skill_version"`
}

const clientUsageScope = ` WHERE u.tenant=$1 AND u.member=$2 AND u.created>=$3 AND u.created<$4 AND u.sample_run='' `
const clientUsageTokens = `COALESCE(u.input_tokens,0)+COALESCE(u.output_tokens,0)`
const clientUsageAmount = `CASE WHEN u.state='settled' THEN COALESCE(u.amount,0) ELSE 0 END`

func clientUsageRows[T any](ctx context.Context, db *sql.DB, query string, args []any, scan func(*sql.Rows, *T) error) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []T{}
	for rows.Next() {
		var item T
		if err := scan(rows, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) clientUsage(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	q := r.URL.Query()
	days, err := clientBoundedInt(q, "days", 7, 90)
	if err != nil {
		return err
	}
	limit, err := clientBoundedInt(q, "limit", 20, 100)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	args := []any{ac.Tenant, ac.Member, now.AddDate(0, 0, -days).Unix(), now.Add(time.Second).Unix()}
	var totals clientUsageTotals
	var avg float64
	err = s.readDB().QueryRowContext(ctx, `SELECT
		COUNT(CASE WHEN state='settled' THEN 1 END),
		COUNT(CASE WHEN state='reconciliation_required' OR (state='released' AND (http_status>=400 OR error_code<>'')) THEN 1 END),
		COALESCE(SUM(CASE WHEN state='settled' THEN input_tokens END),0),
		COALESCE(SUM(CASE WHEN state='settled' THEN output_tokens END),0),
		COALESCE(SUM(CASE WHEN state='settled' THEN cached_tokens END),0),
		COALESCE(SUM(CASE WHEN state='settled' THEN cache_creation_tokens END),0),
		COALESCE(SUM(`+clientUsageAmount+`),0),
		COALESCE(SUM(CASE WHEN state='settled' THEN CASE WHEN standard_micro>0 THEN standard_micro ELSE COALESCE(amount,0) END END),0),
		COALESCE(AVG(CASE WHEN state='settled' AND latency_ms>0 THEN latency_ms END),0)
		FROM usage_requests u`+clientUsageScope, args...).Scan(&totals.Requests, &totals.FailedRequests, &totals.InputTokens,
		&totals.OutputTokens, &totals.CacheReadTokens, &totals.CacheCreationTokens, &totals.ActualMicro, &totals.StandardMicro, &avg)
	if err != nil {
		return err
	}
	totals.TotalTokens = totals.InputTokens + totals.OutputTokens
	if totals.InputTokens > 0 {
		totals.CacheHitRate = round2(float64(totals.CacheReadTokens) * 100 / float64(totals.InputTokens))
	}
	totals.AvgLatencyMS = int64(math.Round(avg))

	models, err := clientUsageRows(ctx, s.readDB(), `SELECT route AS model,COUNT(*),SUM(`+clientUsageTokens+`) AS tokens,
		COALESCE(SUM(amount),0) AS actual_micro FROM usage_requests u`+clientUsageScope+`
		AND state='settled' GROUP BY route ORDER BY actual_micro DESC,tokens DESC,model ASC`, args,
		func(rows *sql.Rows, m *clientUsageModel) error {
			return rows.Scan(&m.Model, &m.Requests, &m.Tokens, &m.ActualMicro)
		})
	if err != nil {
		return err
	}

	// As in skill ROI, attempts count towards invocations even when no cost settled.
	skills, err := clientUsageRows(ctx, s.readDB(), `WITH ranked AS (
		SELECT skill_slug,COUNT(DISTINCT CASE WHEN skill_invocation_key<>'' THEN skill_invocation_key ELSE id END) AS invocations,
			COUNT(*) AS requests,SUM(`+clientUsageTokens+`) AS tokens,SUM(`+clientUsageAmount+`) AS actual_micro,MAX(created) AS last_used
		FROM usage_requests u`+clientUsageScope+` AND skill_slug<>'' GROUP BY skill_slug)
		SELECT r.skill_slug,COALESCE(NULLIF(s.name,''),r.skill_slug),r.invocations,r.requests,r.tokens,r.actual_micro,r.last_used
		FROM ranked r LEFT JOIN skills s ON s.tenant=$1 AND s.slug=r.skill_slug
		ORDER BY r.invocations DESC,r.actual_micro DESC,r.skill_slug ASC LIMIT 50`, args,
		func(rows *sql.Rows, skill *clientUsageSkill) error {
			var last int64
			err := rows.Scan(&skill.Slug, &skill.DisplayName, &skill.Invocations, &skill.Requests, &skill.TotalTokens, &skill.ActualMicro, &last)
			skill.LastUsedAt = at(last)
			return err
		})
	if err != nil {
		return err
	}

	recent, err := clientUsageRows(ctx, s.readDB(), `SELECT u.id,u.created,u.route,u.endpoint,COALESCE(NULLIF(ch.display_name,''),ch.public_name,''),
		u.http_status,u.latency_ms,`+clientUsageTokens+`,`+clientUsageAmount+`,u.skill_slug,u.skill_version
		FROM usage_requests u LEFT JOIN dynamic_model_channels ch ON ch.tenant=u.tenant AND ch.id=u.channel_id`+clientUsageScope+`
		ORDER BY u.created DESC,u.rowid DESC LIMIT $5`, append(args, limit),
		func(rows *sql.Rows, req *clientUsageRequest) error {
			var created int64
			err := rows.Scan(&req.ID, &created, &req.Model, &req.Endpoint, &req.ChannelName, &req.HTTPStatus, &req.LatencyMS,
				&req.TotalTokens, &req.ActualMicro, &req.SkillSlug, &req.SkillVersion)
			req.CreatedAt = at(created)
			req.Endpoint = firstNonEmptyString(req.Endpoint, "/v1/responses")
			return err
		})
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{"ok": true, "days": days, "currency": s.Currency(), "fx_cny_per_usd": fxCNYPerUSD(),
		"totals": totals, "by_model": models, "by_skill": skills, "recent": recent})
	return nil
}
