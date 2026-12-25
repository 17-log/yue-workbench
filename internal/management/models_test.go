package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestModelGrantsRouteTwoTLSModelsWithSeparatePrices(t *testing.T) {
	check := validateDeviceContract(t)
	const primaryName, secondaryName = "fixture-primary", "fixture-secondary"
	primaryKey, secondaryKey := protocol.Token(), protocol.Token()
	t.Setenv("YUE_FIXTURE_SECONDARY_KEY", secondaryKey)
	var primaryCalls, secondaryCalls, counts atomic.Int64
	provider := func(name, key string, ceiling int64, calls *atomic.Int64) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				Model, Input string
				Store        *bool
				Max          int64 `json:"max_output_tokens"`
			}
			if r.Header.Get("Authorization") != "Bearer "+key || json.NewDecoder(r.Body).Decode(&input) != nil || input.Model != name {
				t.Error("model request used another route's key or model")
				http.Error(w, "bad fixture", 400)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/responses/input_tokens" && name == secondaryName {
				counts.Add(1)
				fmt.Fprint(w, `{"object":"response.input_tokens","input_tokens":3}`)
				return
			}
			if r.URL.Path != "/v1/responses" || input.Max != ceiling || input.Store == nil || *input.Store {
				t.Error("wrong route output ceiling or transport")
				http.Error(w, "bad fixture", 400)
				return
			}
			calls.Add(1)
			outModel, state := name, "completed"
			if input.Input == "route fixture mismatch" {
				outModel = "invalid-fixture-model"
			}
			if input.Input == "known request waiting for terminal receipt" {
				state = "in_progress"
			}
			fmt.Fprintf(w, `{"object":"response","id":"resp_fixture","model":%q,"status":%q,"output":[],
				"usage":{"input_tokens":3,"input_tokens_details":{"cached_tokens":1},"output_tokens":2,"total_tokens":5}}`, outModel, state)
		}))
	}
	primary := provider(primaryName, primaryKey, 15, &primaryCalls)
	defer primary.Close()
	secondary := provider(secondaryName, secondaryKey, 9, &secondaryCalls)
	defer secondary.Close()
	s := openTestServer(t, Config{Mode: "all", DataDir: t.TempDir(), Model: primaryName, Upstream: primary.URL + "/v1/responses",
		UpstreamKey: primaryKey, InputLimit: 70, OutputLimit: 15, Price: ledger.Price{ID: "fixture-primary-tariff", Input: "2", Cached: "1", Output: "3"},
		MeteringSource: "fixture-usage", MeteringKey: protocol.Token(), ProcessingOperator: "Fixture workbench operator",
		PrimaryProcessing: ModelProcessing{Processor: "First processor", Region: "First region"},
		ModelRoutes: []ModelRouteConfig{{ModelProcessing: ModelProcessing{Processor: "Second processor", Region: "Second region", Retention: "Example approved terms"},
			Name: secondaryName, Display: "Secondary fixture", Responses: secondary.URL + "/v1/responses",
			CredentialEnv: "YUE_FIXTURE_SECONDARY_KEY", Certification: "synthetic TLS fixture", InputLimit: 90, OutputLimit: 9, CountInput: true,
			PriceID: "fixture-secondary-tariff", InputPrice: "8", CachedPrice: "2", OutputPrice: "4", PriceEffective: "2026-01-01T00:00:00Z"}},
	})
	s.upstreamHTTP = secondary.Client()
	tenant, device, token := setUpUpstreamTenant(t, s, 1_000_000)
	var adminID string
	if err := s.DB.QueryRow("SELECT member FROM devices WHERE id=$1", device).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	operatorID, pricingID := uuid.NewString(), uuid.NewString()
	if err := s.Bootstrap("Other model tenant", "Other model admin", protocol.Token(), 0); err != nil {
		t.Fatal(err)
	}
	var otherID, otherTenant string
	if err := s.DB.QueryRow("SELECT id,tenant FROM members WHERE name='Other model admin'").Scan(&otherID, &otherTenant); err != nil {
		t.Fatal(err)
	}
	platformTenant, platformMember := otherTenant, operatorID
	execFixture(t, s.DB, "INSERT INTO members(id,tenant,name,role) VALUES($1,$2,'Platform model operator','platform'),($3,$2,'Pricing operator','pricing')",
		operatorID, platformTenant, pricingID)
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	portal := func(member string) *http.Client {
		t.Helper()
		w := httptest.NewRecorder()
		if err := s.setPortalSession(w, t.Context(), member, "preview"); err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(h.URL)
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		client.Jar.SetCookies(u, w.Result().Cookies())
		return &client
	}
	admin, outside, operator, pricing := portal(adminID), portal(otherID), portal(platformMember), portal(pricingID)
	call := func(c *http.Client, verb, path string, payload any, status int, dst any, headers ...map[string]string) string {
		t.Helper()
		return requestPreviewKey(t, c, h.URL, verb, path, "", uuid.NewString(), payload, status, dst, headers...)
	}
	model1, model2 := makeModelID(primaryName), makeModelID(secondaryName)
	const tenantPath = "/api/v1/tenant/model-grants"
	platformPath := "/api/v1/platform/tenants/" + tenant + "/model-grants"
	memberPath := "/api/v1/tenant/members/" + adminID + "/model-grants"
	set := func(c *http.Client, path string, version int64, ids []string, status int) modelGrantView {
		t.Helper()
		var result modelGrantView
		raw := call(c, "PATCH", path, map[string]any{"allowed_model_ids": ids, "reason": "multi-route fixture"}, status, &result,
			map[string]string{"If-Match": strconv.Quote(amount(version))})
		if status == 200 {
			check("ModelGrants", raw)
		}
		return result
	}
	sendModel := func(name, text string, status int) string {
		t.Helper()
		return requestPreview(t, h.Client(), h.URL, "POST", "/gateway/v1/responses", token,
			map[string]any{"model": name, "input": text, "max_output_tokens": 100}, status, nil)
	}

	const processingPath = "/api/v1/data-processing"
	call(operator, "GET", processingPath, nil, 403, nil)
	call(h.Client(), "GET", processingPath, nil, 401, nil)
	execFixture(t, s.DB, "UPDATE tenants SET service_region='Tenant service region' WHERE id=$1", tenant)
	checkDisclosure := func(client *http.Client, expected string, processing ModelProcessing, region string) {
		t.Helper()
		var notice struct {
			Operator string            `json:"operator"`
			Region   string            `json:"service_region"`
			Models   []processingModel `json:"models"`
		}
		raw := call(client, "GET", processingPath, nil, 200, &notice)
		if notice.Operator != s.Config.ProcessingOperator || notice.Region != region ||
			len(notice.Models) != 1 || notice.Models[0].Name != expected || notice.Models[0].ModelProcessing != processing {
			t.Fatalf("unexpected processing notice: %+v", notice)
		}
		for _, private := range []string{primary.URL, secondary.URL, primaryKey, secondaryKey, "YUE_FIXTURE_SECONDARY_KEY", "synthetic TLS fixture"} {
			if strings.Contains(raw, private) {
				t.Fatal("processing notice contains a private model configuration field")
			}
		}
	}
	checkDisclosure(admin, primaryName, s.Config.PrimaryProcessing, "Tenant service region")
	sendModel(secondaryName, "blocked at platform", 403)
	set(admin, platformPath, 1, []string{model1, model2}, 403)
	set(admin, tenantPath, 1, []string{model1, model2}, 422)
	check("ModelGrants", call(admin, "GET", tenantPath, nil, 200, nil))
	set(operator, platformPath, 1, []string{model1, model2}, 200)
	sendModel(secondaryName, "blocked at enterprise", 403)
	set(admin, tenantPath, 1, []string{model1, model2}, 200)
	set(admin, tenantPath, 1, []string{model1}, 409)
	set(outside, memberPath, 1, []string{model2}, 404)
	if primaryCalls.Load() != 0 || secondaryCalls.Load() != 0 || counts.Load() != 0 {
		t.Fatal("an unapproved model was sent to the upstream providers")
	}
	sendModel(primaryName, "use the primary", 200)
	sendModel(secondaryName, "use the secondary", 200)

	set(admin, memberPath, 1, []string{model2}, 200)
	checkDisclosure(admin, secondaryName, s.Config.ModelRoutes[0].ModelProcessing, "Tenant service region")
	checkDisclosure(outside, primaryName, s.Config.PrimaryProcessing, "")
	sendModel(primaryName, "blocked at member scope", 403)
	var catalog struct {
		Items []catalogModel `json:"items"`
	}
	raw := call(admin, "GET", "/api/v1/models", nil, 200, &catalog)
	check("ModelPage", raw)
	if len(catalog.Items) != 1 || catalog.Items[0].ID != model2 || catalog.Items[0].OutputLimit != 9 ||
		strings.Contains(raw, secondary.URL) || strings.Contains(raw, secondaryKey) {
		t.Fatalf("unexpected public model catalog: %+v", catalog)
	}
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	requestPreview(t, h.Client(), h.URL, "GET", "/gateway/v1/models", token, nil, 200, &listing)
	if len(listing.Data) != 1 || listing.Data[0].ID != secondaryName {
		t.Fatalf("incorrect discovery list: %+v", listing)
	}

	var newPrice priceRecord
	call(pricing, "POST", "/api/v1/platform/prices", priceFields{Model: model2, Currency: "CNY", Input: "10", Cached: "3", Output: "8",
		Adapter: meteringVersion, Effective: time.Now().UTC().Truncate(time.Second).Format(time.RFC3339), Reason: "next fixture rates"}, 201, &newPrice)
	sendModel(secondaryName, "use new secondary price", 200)
	var sum1, sum2, sum3 int64
	if err := s.DB.QueryRow(`SELECT
		SUM(CASE WHEN price_id='fixture-primary-tariff' THEN amount ELSE 0 END),
		SUM(CASE WHEN price_id='fixture-secondary-tariff' THEN amount ELSE 0 END),
		SUM(CASE WHEN price_id=$1 THEN amount ELSE 0 END)
		FROM usage_requests WHERE tenant=$2 AND state='settled'`, newPrice.ID, tenant).
		Scan(&sum1, &sum2, &sum3); err != nil || sum1 != 11 || sum2 != 26 || sum3 != 39 {
		t.Fatalf("route settlement totals %d %d %d: %v", sum1, sum2, sum3, err)
	}
	sendModel(secondaryName, "known request waiting for terminal receipt", 200)
	var request, attempt string
	if err := s.DB.QueryRow(`SELECT id,provider_attempt_id FROM usage_requests WHERE tenant=$1 AND route=$2 AND state='reconciliation_required'`,
		tenant, secondaryName).Scan(&request, &attempt); err != nil {
		t.Fatal(err)
	}
	totalInput, cached, totalOutput := int64(3), int64(1), int64(2)
	event := usageEvent{ID: uuid.NewString(), SourceKey: "late-secondary", Request: request, Attempt: attempt, Route: model1, State: "final",
		Observed: protocol.Now(), Adapter: meteringVersion, Evidence: protocol.SHA([]byte("fixture")), Usage: &certifiedUsage{Input: &totalInput, Cached: &cached, Output: &totalOutput}}
	meter := func(expected int) {
		t.Helper()
		requestPreviewKey(t, h.Client(), h.URL, "POST", "/internal/v1/usage-events", "", uuid.NewString(), event, expected, nil,
			map[string]string{"Authorization": "Bearer " + s.Config.MeteringKey, "X-Event-Timestamp": protocol.Now(), "X-Event-Nonce": uuid.NewString()})
	}
	meter(404)
	event.Route = model2
	meter(200)

	set(admin, memberPath, 2, []string{model1, model2}, 200)
	sendModel(secondaryName, "route fixture mismatch", 502)
	sendModel(secondaryName, "route pause blocks subsequent requests", 503)
	sendModel(primaryName, "other route is still healthy", 200)
	var grant modelGrantView
	call(admin, "GET", memberPath, nil, 200, &grant)
	if !slices.Equal(grant.Effective, []string{model1}) || counts.Load() != 4 || primaryCalls.Load() != 2 || secondaryCalls.Load() != 4 {
		t.Fatalf("pause leaked between routes: %+v, primary=%d secondary=%d counter=%d", grant, primaryCalls.Load(), secondaryCalls.Load(), counts.Load())
	}
	set(operator, platformPath, 2, []string{}, 200)
	var revokedNotice struct {
		Models []processingModel `json:"models"`
	}
	call(admin, "GET", processingPath, nil, 200, &revokedNotice)
	if revokedNotice.Models == nil || len(revokedNotice.Models) != 0 {
		t.Fatalf("revoked models in data processing notice: %+v", revokedNotice)
	}
	sendModel(primaryName, "platform grant withdrawn", 403)
}

func TestModelRoutesReadProviderCredentialOnlyInGatewayMode(t *testing.T) {
	const envName = "YUE_TEST_CERTIFIED_ROUTE_CREDENTIAL"
	t.Setenv(envName, "")
	config := Config{Mode: "management", Model: "primary", Upstream: "https://example.test/v1/responses",
		ModelRoutes: []ModelRouteConfig{{Name: "secondary", Display: "Secondary", Responses: "https://other.example.test/v1/responses",
			CredentialEnv: envName, CountInput: true, InputLimit: 100, OutputLimit: 10, Certification: "integration fixture",
			PriceID: "secondary-1", InputPrice: "2", CachedPrice: "1", OutputPrice: "4", PriceEffective: "2025-01-01T00:00:00Z"}}}
	routes, err := openModelRoutes(config)
	if err != nil || routes["secondary"].Key != "" || routes["secondary"].Counter != "https://other.example.test/v1/responses/input_tokens" {
		t.Fatalf("management could not open the certified route without its credential: %v", err)
	}
	config.Mode = "gateway"
	if _, err = openModelRoutes(config); err == nil {
		t.Fatal("gateway accepted an additional live route with no credential")
	}
	secret := protocol.Token()
	t.Setenv(envName, secret)
	routes, err = openModelRoutes(config)
	if err != nil || routes["secondary"].Key != secret {
		t.Fatalf("gateway did not load the credential: %v", err)
	}
	config.Mode = "management"
	routes, err = openModelRoutes(config)
	if err != nil || routes["secondary"].Key != "" {
		t.Fatalf("management consumed a gateway credential: %v", err)
	}
}
