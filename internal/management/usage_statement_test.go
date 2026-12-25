package management

import (
	"encoding/csv"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestUsageStatementsMatchContractAndKeepAdjustments(t *testing.T) {
	check := validateDeviceContract(t)
	cfg := Config{Mode: "all", Demo: true, Model: "current-model", DataDir: t.TempDir(),
		Price: ledger.Price{ID: "initial-price", Input: "2.50", Cached: "0.25", Output: "10.00"}}
	s := openTestServer(t, cfg)
	adminCode, memberCode, financeCode, outsiderCode := protocol.Token(), protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Statements", "Statement admin", adminCode, 1000000); err != nil {
		t.Fatal(err)
	}
	var tenant, adminID string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &adminID); err != nil {
		t.Fatal(err)
	}
	memberID := uuid.NewString()
	if _, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Statement employee','member',$3)",
		memberID, tenant, protocol.SHA([]byte(memberCode))); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFinance(tenant, "Statement finance", financeCode); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Outside company", "Outside admin", outsiderCode, 1000000); err != nil {
		t.Fatal(err)
	}
	var outsiderTenant, outsiderID string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin' AND tenant<>$1", tenant).Scan(&outsiderTenant, &outsiderID); err != nil {
		t.Fatal(err)
	}

	book := s.Ledger()
	record := func(org, member, label, route, state string, admitted time.Time) ledger.Request {
		t.Helper()
		r := ledger.Request{Tenant: org, Member: member, Device: uuid.NewString(), MemberName: label, DepartmentName: "历史部门",
			Route: route, Month: admitted.In(time.FixedZone(budgetZone, 8*3600)).Format("2006-01"), Price: cfg.Price, Reserved: 450}
		r, err := book.Reserve(t.Context(), r, admitted, approveMeterFixture)
		if err != nil {
			t.Fatal(err)
		}
		if err = book.DispatchAuthorized(t.Context(), r, approveMeterFixture); err != nil {
			t.Fatal(err)
		}
		if state == "settled" {
			err = book.Finish(t.Context(), r.ID, &ledger.Usage{Input: 30, Cached: 5, Output: 8, Reasoning: 2}, false)
		} else {
			err = book.Unknown(t.Context(), r.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	midnight := time.Date(2026, 10, 31, 16, 0, 0, 0, time.UTC)
	previous := record(tenant, memberID, "历史姓名", cfg.Model, "settled", midnight.Add(-time.Second))
	paid := record(tenant, memberID, "历史姓名", cfg.Model, "settled", midnight)
	unknown := record(tenant, memberID, "历史姓名", cfg.Model, "reconciliation_required", midnight)
	historicalModel := record(tenant, memberID, "历史姓名", "historic-model", "settled", midnight)
	adminRequest := record(tenant, adminID, "Statement admin", cfg.Model, "settled", midnight)
	external := record(outsiderTenant, outsiderID, "Outside admin", "outside-model", "settled", midnight)

	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	login := func(account, code string) *http.Client {
		t.Helper()
		c := *h.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	admin := login("Statement admin", adminCode)
	member := login("Statement employee", memberCode)
	finance := login("Statement finance", financeCode)
	outside := login("Outside admin", outsiderCode)
	writeAdjustment := func(source, delta, reason string) string {
		t.Helper()
		var receipt struct {
			ID string `json:"adjustment_id"`
		}
		requestPreview(t, finance, h.URL, "POST", "/api/v1/platform/adjustments", "", map[string]string{
			"correction_of": source, "reason": reason, "signed_amount_micro_cny": delta,
		}, 200, &receipt)
		return receipt.ID
	}
	refund := writeAdjustment(paid.ID, "20", "fixture refund")
	reversal := writeAdjustment(refund, "-5", "fixture partial reversal")
	if !validUUID(refund) || !validUUID(reversal) {
		t.Fatal("invalid correction records")
	}

	const path = "/api/v1/tenant/usage"
	get := func(client *http.Client, link string, status int, dst any) string {
		t.Helper()
		return requestPreviewKey(t, client, h.URL, "GET", link, "", uuid.NewString(), nil, status, dst, map[string]string{"Accept": "application/json"})
	}
	type item struct {
		ID       string  `json:"request_id"`
		Adjusted string  `json:"adjustment_micro"`
		Settled  *string `json:"settled_micro"`
		End      *string `json:"settled_at"`
		Period   string  `json:"period_id"`
		Price    string  `json:"price_version_id"`
	}
	type page struct {
		Items  []item  `json:"items"`
		More   bool    `json:"has_more"`
		Cursor *string `json:"next_cursor"`
	}
	base := "?limit=1&member_id=" + memberID + "&model_id=" + makeModelID(cfg.Model) + "&start_at=" + url.QueryEscape(at(midnight.Unix()))
	var first, second page
	check("UsageRecordPage", get(admin, path+base, 200, &first))
	if len(first.Items) != 1 || first.Items[0].ID != unknown.ID || first.Items[0].Settled != nil || first.Items[0].End != nil || !first.More || first.Cursor == nil {
		t.Fatalf("unexpected first page: %+v", first)
	}
	cursor := url.QueryEscape(*first.Cursor)
	check("UsageRecordPage", get(admin, path+base+"&cursor="+cursor, 200, &second))
	if len(second.Items) != 1 || second.Items[0].ID != paid.ID || second.More || second.Cursor != nil {
		t.Fatalf("same-second pagination %+#v", second)
	}
	charged := second.Items[0]
	if charged.Adjusted != "15" || charged.Settled == nil || *charged.Settled != "144" || charged.End == nil ||
		charged.Period != budgetPeriodID(tenant, "member", memberID, "2026-11") || charged.Price != billingPriceID(cfg.Model, cfg.Price.ID) {
		t.Fatalf("unexpected settlement record: %+v", charged)
	}
	get(admin, path+base+"&state=settled&cursor="+cursor, 400, nil)
	get(finance, path+base+"&cursor="+cursor, 400, nil)
	get(admin, path+base+"&cursor="+cursor+"tampered", 400, nil)
	get(admin, path+"?member_id="+outsiderID, 404, nil)
	get(member, path+"?member_id="+adminID, 404, nil)
	get(member, path+"/"+adminRequest.ID, 404, nil)
	get(outside, path+"/"+paid.ID, 404, nil)
	get(admin, path+"/"+external.ID, 404, nil)

	var filtered page
	check("UsageRecordPage", get(member, path+"?state=settled&model_id="+makeModelID("historic-model"), 200, &filtered))
	if len(filtered.Items) != 1 || filtered.Items[0].ID != historicalModel.ID {
		t.Fatalf("historic route not found in its original member scope: %+v", filtered)
	}
	check("UsageRecordPage", get(member, path+"?end_at="+url.QueryEscape(at(midnight.Unix())), 200, &filtered))
	if len(filtered.Items) != 1 || filtered.Items[0].ID != previous.ID {
		t.Fatalf("exclusive end boundary: %+v", filtered)
	}
	check("UsageRecordPage", get(member, path+"?start_at=2026-10-31T16:00:00.000001Z", 200, &filtered))
	if len(filtered.Items) != 0 || filtered.Items == nil {
		t.Fatalf("fractional start boundary: %+v", filtered)
	}
	get(member, path+"?start_at=2026-11-01T00:00:00%2B08:00", 400, nil)

	detail := get(finance, path+"/"+paid.ID, 200, nil)
	for _, expected := range []string{refund, reversal, "fixture refund", "fixture partial reversal",
		`"net_charge_micro":"129"`, `"output_reasoning_tokens_subset":2`, `"member_name":"历史姓名"`} {
		if !strings.Contains(detail, expected) {
			t.Fatalf("detail missing %q: %s", expected, detail)
		}
	}
	if strings.Index(detail, "fixture refund") > strings.Index(detail, "fixture partial reversal") {
		t.Fatalf("reversal predates its original entry: %s", detail)
	}
	memberDetail := get(member, path+"/"+paid.ID, 200, nil)
	if !strings.Contains(memberDetail, refund) || strings.Contains(memberDetail, "fixture refund") {
		t.Fatalf("incorrect member correction view: %s", memberDetail)
	}
	requestPreview(t, admin, h.URL, "GET", path+"/options", "", nil, 200, nil)
	ownChoices := get(member, path+"/options", 200, nil)
	if strings.Contains(ownChoices, adminID) || strings.Contains(ownChoices, "outside-model") {
		t.Fatalf("inaccessible filters leaked: %s", ownChoices)
	}
	legacy := requestPreview(t, admin, h.URL, "GET", path+base+"&state=settled", "", nil, 200, nil)
	if !strings.Contains(legacy, `"charge_micro_cny":"144"`) || !strings.Contains(legacy, `"price_version":"initial-price"`) {
		t.Fatalf("legacy fields missing: %s", legacy)
	}

	tx, err := s.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	raw, err := tableExport(t.Context(), tx, tenant, "usage", midnight.Unix(), midnight.Add(time.Second).Unix())
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(raw), "\uFEFF"))).ReadAll()
	if err != nil || len(rows) != 5 {
		t.Fatalf("invalid CSV %s error %v", raw, err)
	}
	headers := rows[0]
	for _, row := range rows[1:] {
		if row[slices.Index(headers, "request_id")] == paid.ID &&
			(row[slices.Index(headers, "charge_micro_cny")] != "144" || row[slices.Index(headers, "adjustment_micro_cny")] != "15" ||
				row[slices.Index(headers, "net_charge_micro_cny")] != "129") {
			t.Fatalf("CSV mismatches statement for %s: %v", paid.ID, row)
		}
		if row[slices.Index(headers, "request_id")] == unknown.ID && row[slices.Index(headers, "net_charge_micro_cny")] != "" {
			t.Fatalf("pending charge represented as settled: %v", row)
		}
	}
}
