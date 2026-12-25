package management

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestWave1Seams_EditionBillingSeedSSRFAndClientProvenance(t *testing.T) {
	// Mock upstream for both DeepSeek-style OpenAI chat and local Ollama chat + MCP connector.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "chatcmpl-wave1-seam",
				"object": "chat.completion",
				"model":  "deepseek-chat",
				"choices": []map[string]any{{
					"index":         0,
					"finish_reason": "stop",
					"message":       map[string]string{"role": "assistant", "content": "seam-ok"},
				}},
				"usage": map[string]int64{
					"prompt_tokens":     120,
					"completion_tokens": 30,
					"total_tokens":      150,
				},
			})
		case "/mcp":
			// Standard MCP Streamable HTTP returns 405 on bare GET.
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	// 1. Community Edition: default SeedDemoSkills=false -> 0 skills; BillingMode=metering_only -> works with 0 credit.
	dir := t.TempDir()
	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{
		PublicURL:  h.URL,
		GatewayURL: h.URL,
		DataDir:    filepath.Join(dir, "community"),
		Mode:       "all",
		Edition:    "community",
	})
	if err != nil {
		t.Fatalf("Open community server: %v", err)
	}
	defer s.Close()

	if s.BillingMode() != "metering_only" {
		t.Fatalf("community BillingMode() = %q, want metering_only", s.BillingMode())
	}
	adminCode := "CommunitySeam2026!"
	if err := s.Bootstrap("Open Seam Org", "Admin", adminCode, 0); err != nil {
		t.Fatalf("Bootstrap community: %v", err)
	}
	var seededCount int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM skills").Scan(&seededCount); err != nil {
		t.Fatal(err)
	}
	if seededCount != 0 {
		t.Fatalf("community edition default seeded skills = %d, want 0", seededCount)
	}

	adminClient, csrf := loginPortal(t, h.URL, adminCode)

	// 2. SSRF protection on model channels, model providers, proxy URLs, and connectors.
	blockedURLs := []string{
		"http://169.254.169.254/latest/meta-data",
		"http://100.100.100.200/latest/meta-data",
		"http://metadata.google.internal/computeMetadata/v1",
		"http://[fd00:ec2::254]/latest",
	}
	for _, badURL := range blockedURLs {
		portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
			"public_name":       "ssrf-test",
			"provider_type":     "openai_compatible",
			"protocol":          "chat_completions",
			"upstream_base_url": badURL,
			"upstream_model":    "gpt-4o",
			"api_key":           "sk-test",
		}, 400, nil)

		portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-providers", map[string]any{
			"name":          "ssrf-provider",
			"provider_type": "openai_compatible",
			"base_url":      badURL,
			"api_key":       "sk-test",
		}, 400, nil)

		portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors", map[string]any{
			"slug":         "ssrf-mcp",
			"name":         "SSRF MCP",
			"transport":    "streamable_http",
			"endpoint_url": badURL,
		}, 400, nil)
	}
	// Proxy URL pointing to cloud metadata must also be blocked.
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-providers", map[string]any{
		"name":          "bad-proxy-provider",
		"provider_type": "openai_compatible",
		"base_url":      "https://api.openai.com/v1",
		"proxy_url":     "http://169.254.169.254:80",
	}, 400, nil)

	// Legitimate local httptest.Server connector works in Community/SelfHosted mode, and testConnector enforces SSRF if DB URL is tampered.
	var localConn connectorView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors", map[string]any{
		"slug":         "local-mcp",
		"name":         "本地测试 MCP",
		"transport":    "streamable_http",
		"endpoint_url": upstream.URL + "/mcp",
	}, 201, &localConn)
	var testConnRes map[string]any
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors/"+localConn.ID+"/test", map[string]any{}, 200, &testConnRes)
	if testConnRes["ok"] != true {
		t.Fatalf("expected local httptest connector test ok=true, got %+v", testConnRes)
	}
	// Even if a stored connector URL was modified directly to IMDS, testConnector must block before dialing.
	if _, err := s.DB.Exec("UPDATE enterprise_connectors SET endpoint_url=$1 WHERE id=$2", "http://169.254.169.254/latest/meta-data", localConn.ID); err != nil {
		t.Fatal(err)
	}
	var blockedConnRes map[string]any
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors/"+localConn.ID+"/test", map[string]any{}, 200, &blockedConnRes)
	if blockedConnRes["ok"] != false || !strings.Contains(blockedConnRes["message"].(string), "安全策略拦截") {
		t.Fatalf("expected tampered metadata connector to be blocked at test time, got %+v", blockedConnRes)
	}
	// Restore legitimate connector URL for bootstrap test.
	if _, err := s.DB.Exec("UPDATE enterprise_connectors SET endpoint_url=$1 WHERE id=$2", upstream.URL+"/mcp", localConn.ID); err != nil {
		t.Fatal(err)
	}

	// 3. Seed two channels with distinct provenance: DeepSeek official & Ollama local.
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "deepseek-chat",
		"display_name":      "DeepSeek V3",
		"provider_type":     "deepseek",
		"source_kind":       "official",
		"protocol":          "chat_completions",
		"upstream_base_url": upstream.URL + "/v1",
		"upstream_model":    "deepseek-chat",
		"api_key":           "sk-deepseek-test",
		"auto_grant":        true,
	}, 201, nil)
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "qwen3-local",
		"display_name":      "Ollama Qwen3",
		"provider_type":     "ollama",
		"protocol":          "chat_completions",
		"upstream_base_url": upstream.URL + "/v1",
		"upstream_model":    "qwen3:32b",
		"auto_grant":        true,
	}, 201, nil)

	// Mint personal API key and verify both metering_only zero-credit gateway inference AND client/bootstrap provenance!
	var keyOut struct {
		Token string `json:"token"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/me/api-keys", map[string]any{
		"name": "seam-test-key",
	}, 201, &keyOut)
	if !strings.HasPrefix(keyOut.Token, "yue_sk_") {
		t.Fatalf("unexpected api key: %q", keyOut.Token)
	}

	// Gateway inference with 0 prepaid credit succeeds under Community Edition default metering_only!
	chatBody := `{"model":"deepseek-chat","messages":[{"role":"user","content":"ping"}]}`
	gwReq, _ := http.NewRequest(http.MethodPost, h.URL+"/gateway/v1/chat/completions", bytes.NewReader([]byte(chatBody)))
	gwReq.Header.Set("Authorization", "Bearer "+keyOut.Token)
	gwReq.Header.Set("Content-Type", "application/json")
	gwResp, err := http.DefaultClient.Do(gwReq)
	if err != nil {
		t.Fatalf("gateway chat request failed: %v", err)
	}
	gwResp.Body.Close()
	if gwResp.StatusCode != 200 {
		t.Fatalf("expected 200 under community metering_only with 0 credit, got %d", gwResp.StatusCode)
	}
	if bad, err := s.Ledger().Reconcile(context.Background()); err != nil || bad != 0 {
		t.Fatalf("Ledger.Reconcile after community metering_only = (%d, %v), want (0, nil)", bad, err)
	}

	// Verify /api/v1/client/bootstrap exposes provider_type, source_kind, source_label cleanly.
	bootReq, _ := http.NewRequest(http.MethodGet, h.URL+"/api/v1/client/bootstrap", nil)
	bootReq.Header.Set("Authorization", "Bearer "+keyOut.Token)
	bootResp, err := http.DefaultClient.Do(bootReq)
	if err != nil || bootResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/client/bootstrap failed: %v %v", bootResp, err)
	}
	var boot struct {
		Models []clientDirectModelView `json:"models"`
	}
	if err := json.NewDecoder(bootResp.Body).Decode(&boot); err != nil {
		bootResp.Body.Close()
		t.Fatal(err)
	}
	bootResp.Body.Close()
	byID := map[string]clientDirectModelView{}
	for _, m := range boot.Models {
		byID[m.ID] = m
	}
	if got := byID["deepseek-chat"]; got.ProviderType != "deepseek" || got.SourceKind != "official" || got.SourceLabel != "DeepSeek · 官方渠道" {
		t.Fatalf("unexpected deepseek-chat bootstrap provenance: %+v", got)
	}
	if got := byID["qwen3-local"]; got.ProviderType != "ollama" || got.SourceKind != "local" || got.SourceLabel != "Ollama · 本地部署" {
		t.Fatalf("unexpected qwen3-local bootstrap provenance: %+v", got)
	}

	// Verify /api/v1/client-setup ALSO exposes models[] with provenance for Web #home!
	var setupOut struct {
		Models []clientDirectModelView `json:"models"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/client-setup", nil, 200, &setupOut)
	setupByID := map[string]clientDirectModelView{}
	for _, m := range setupOut.Models {
		setupByID[m.ID] = m
	}
	if got := setupByID["deepseek-chat"]; got.SourceLabel != "DeepSeek · 官方渠道" {
		t.Fatalf("unexpected deepseek-chat client-setup provenance: %+v", got)
	}

	// 4. Verify Identity.Ops() unifies ops RBAC across ops_http, model_channels, model_providers, connectors.
	opsCode := protocol.Token()
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/preview/invites", map[string]any{
		"name":     "渠道运维",
		"username": "ops_user",
		"password": opsCode,
		"role":     "ops",
	}, 201, nil)
	opsClient, opsCSRF := loginPortalAccount(t, h.URL, "ops_user", opsCode)
	portalJSON(t, opsClient, h.URL, opsCSRF, "GET", "/api/v1/ops/channels/status", nil, 200, nil)
	portalJSON(t, opsClient, h.URL, opsCSRF, "POST", "/api/v1/tenant/connectors/"+localConn.ID+"/test", map[string]any{}, 200, nil)

	// 5. Verify explicit SeedSkills override on Community Edition ("zh" -> 3) and Enterprise Edition default (2).
	sZH, err := Open(Config{
		PublicURL:  h.URL,
		GatewayURL: h.URL,
		DataDir:    filepath.Join(dir, "community-zh"),
		Mode:       "all",
		Edition:    "community",
		SeedSkills: "zh",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sZH.Close()
	if err := sZH.Bootstrap("ZH Org", "Admin", "AdminPass2026!", 0); err != nil {
		t.Fatal(err)
	}
	var zhCount int
	if err := sZH.DB.QueryRow("SELECT COUNT(*) FROM skills").Scan(&zhCount); err != nil {
		t.Fatal(err)
	}
	if zhCount != 3 {
		t.Fatalf("community SeedSkills=zh count = %d, want 3", zhCount)
	}

	sEnt, err := Open(Config{
		PublicURL:  h.URL,
		GatewayURL: h.URL,
		DataDir:    filepath.Join(dir, "enterprise"),
		Mode:       "all",
		Edition:    "enterprise",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sEnt.Close()
	if sEnt.BillingMode() != "prepaid_ledger" {
		t.Fatalf("enterprise BillingMode() = %q, want prepaid_ledger", sEnt.BillingMode())
	}
	if err := sEnt.Bootstrap("Enterprise Org", "Admin", protocol.Token(), 0); err != nil {
		t.Fatal(err)
	}
	var entCount int
	if err := sEnt.DB.QueryRow("SELECT COUNT(*) FROM skills").Scan(&entCount); err != nil {
		t.Fatal(err)
	}
	if entCount != 2 {
		t.Fatalf("enterprise default seeded skills = %d, want 2", entCount)
	}
}
