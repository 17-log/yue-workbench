package management

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

func openSelfHostedGovTestServer(t *testing.T, trustProxy bool) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	var h *httptest.Server
	var s *Server
	var handler http.Handler
	h = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)

	var err error
	s, err = Open(Config{
		PublicURL:    h.URL,
		GatewayURL:   h.URL,
		DataDir:      dir,
		Mode:         "all",
		SelfHosted:   true,
		AllowLANHTTP: true,
		TrustProxy:   trustProxy,
	})
	if err != nil {
		t.Fatalf("Open SelfHosted server failed: %v", err)
	}
	handler = s.Handler()
	t.Cleanup(func() { _ = s.Close() })
	return s, h
}

func loginSessionWithBody(t *testing.T, baseURL string, body map[string]any, headers map[string]string, wantStatus int) (*http.Client, string) {
	t.Helper()
	jar := &simpleCookieJar{}
	client := &http.Client{Jar: jar}
	rawBody, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", baseURL+"/api/v1/session", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/session error: %v", err)
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("POST /api/v1/session status=%d want=%d body=%s", resp.StatusCode, wantStatus, string(respBytes))
	}
	if wantStatus != http.StatusOK {
		return client, ""
	}
	meResp, err := client.Get(baseURL + "/api/v1/me")
	if err != nil || meResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/me failed: %v %v", meResp, err)
	}
	var me struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.NewDecoder(meResp.Body).Decode(&me)
	meResp.Body.Close()
	return client, me.CSRF
}

func TestMemberScopedAPIKeysGatewayAuthDeactivationAndGraceExpiry(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-pat-1", "object": "chat.completion", "model": req.Model,
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 500, "completion_tokens": 100, "total_tokens": 600},
		})
	}))
	defer upstream.Close()

	s, h := openSelfHostedGovTestServer(t, false)
	// 8-char bootstrap code works in SelfHosted mode.
	adminPass := "admin888"
	if err := s.Bootstrap("示例科技", "管理员", adminPass, 500_000_000); err != nil {
		t.Fatalf("Bootstrap with 8-char code failed: %v", err)
	}
	adminClient, adminCSRF := loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "password": adminPass}, nil, 200)

	// Configure two dynamic channels: deepseek-chat and qwen-plus.
	for _, mName := range []string{"deepseek-chat", "qwen-plus"} {
		portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
			"public_name":                  mName,
			"display_name":                 mName,
			"provider_type":                "openai_compatible",
			"protocol":                     "chat_completions",
			"upstream_base_url":            upstream.URL + "/v1",
			"upstream_model":               mName,
			"api_key":                      "sk-upstream-test-key-123456",
			"input_limit":                  64000,
			"output_limit":                 4096,
			"input_cny_per_million":        "2.00",
			"cached_input_cny_per_million": "0.50",
			"output_cny_per_million":       "8.00",
		}, 201, nil)
	}

	// 1. Mint a scoped personal API key restricted to deepseek-chat.
	var createdKey struct {
		ID            string   `json:"id"`
		Name          string   `json:"name"`
		Token         string   `json:"token"`
		TokenHint     string   `json:"token_hint"`
		AllowedModels []string `json:"allowed_models"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/me/api-keys", map[string]any{
		"name":            "Claude Code 办公",
		"expires_in_days": 30,
		"allowed_models":  []string{"deepseek-chat"},
	}, 201, &createdKey)
	if !strings.HasPrefix(createdKey.Token, "yue_sk_") || len(createdKey.Token) < 40 {
		t.Fatalf("unexpected token format: %+v", createdKey)
	}
	if createdKey.TokenHint == createdKey.Token || !strings.HasPrefix(createdKey.TokenHint, "yue_sk_...") {
		t.Fatalf("unexpected token hint: %+v", createdKey)
	}

	// List keys and ensure raw token is never returned again.
	var listedKeys struct {
		Items []map[string]any `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/me/api-keys", nil, 200, &listedKeys)
	if len(listedKeys.Items) != 1 || listedKeys.Items[0]["token"] != nil {
		t.Fatalf("expected 1 masked key item without raw token, got %+v", listedKeys.Items)
	}

	// 2. /gateway/v1/models with scoped yue_sk_... returns ONLY deepseek-chat (not qwen-plus).
	modelsReq, _ := http.NewRequest("GET", h.URL+"/gateway/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+createdKey.Token)
	modelsResp, err := http.DefaultClient.Do(modelsReq)
	if err != nil || modelsResp.StatusCode != 200 {
		t.Fatalf("GET /gateway/v1/models with yue_sk_ failed: %v %v", modelsResp, err)
	}
	var modelsOut struct {
		Data []struct{ ID string } `json:"data"`
	}
	_ = json.NewDecoder(modelsResp.Body).Decode(&modelsOut)
	modelsResp.Body.Close()
	if len(modelsOut.Data) != 1 || modelsOut.Data[0].ID != "deepseek-chat" {
		t.Fatalf("expected scoped key to expose only deepseek-chat, got %+v", modelsOut.Data)
	}

	// Calling unpermitted qwen-plus with scoped key fails with 403.
	disallowedBody, _ := json.Marshal(map[string]any{
		"model":    "qwen-plus",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	disallowedReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/chat/completions", bytes.NewReader(disallowedBody))
	disallowedReq.Header.Set("Authorization", "Bearer "+createdKey.Token)
	disallowedReq.Header.Set("Content-Type", "application/json")
	disallowedResp, err := http.DefaultClient.Do(disallowedReq)
	if err != nil {
		t.Fatal(err)
	}
	disallowedResp.Body.Close()
	if disallowedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed model on scoped key, got %d", disallowedResp.StatusCode)
	}

	// Calling allowed deepseek-chat succeeds (200) and settles usage + updates last_used_at.
	allowedBody, _ := json.Marshal(map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]string{{"role": "user", "content": "hello"}},
	})
	allowedReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/chat/completions", bytes.NewReader(allowedBody))
	allowedReq.Header.Set("Authorization", "Bearer "+createdKey.Token)
	allowedReq.Header.Set("Content-Type", "application/json")
	allowedResp, err := http.DefaultClient.Do(allowedReq)
	if err != nil || allowedResp.StatusCode != 200 {
		b, _ := io.ReadAll(allowedResp.Body)
		t.Fatalf("expected 200 for allowed model on yue_sk_, got status=%v body=%s err=%v", allowedResp, string(b), err)
	}
	allowedResp.Body.Close()

	var lastUsed int64
	if err := s.DB.QueryRow("SELECT last_used_at FROM member_api_keys WHERE id=$1", createdKey.ID).Scan(&lastUsed); err != nil || lastUsed == 0 {
		t.Fatalf("expected last_used_at to be updated, got %d err=%v", lastUsed, err)
	}

	// 3. Invite a member, mint a personal key, then deactivate the member -> key revoked transactionally.
	var inv struct {
		ID         string `json:"id"`
		InviteCode string `json:"invite_code"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/preview/invites", map[string]any{
		"name":     "马少楠",
		"username": "msn",
		"code":     "msn12345",
		"role":     "member",
	}, 201, &inv)

	msnClient, msnCSRF := loginSessionWithBody(t, h.URL, map[string]any{"account": "msn", "password": "msn12345"}, nil, 200)
	var msnKey struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	portalJSON(t, msnClient, h.URL, msnCSRF, "POST", "/api/v1/me/api-keys", map[string]any{"name": "Cursor Key"}, 201, &msnKey)

	var msnMemberID string
	if err := s.DB.QueryRow("SELECT id FROM members WHERE username='msn'").Scan(&msnMemberID); err != nil {
		t.Fatal(err)
	}
	// Deactivate member msn.
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/members/"+msnMemberID, map[string]any{
		"active": false,
		"reason": "离职回收权限",
	}, 200, nil)

	var msnKeyRevoked int
	if err := s.DB.QueryRow("SELECT revoked FROM member_api_keys WHERE id=$1", msnKey.ID).Scan(&msnKeyRevoked); err != nil || msnKeyRevoked != 1 {
		t.Fatalf("expected member_api_keys.revoked=1 on member deactivation, got %d err=%v", msnKeyRevoked, err)
	}
	checkRevokedReq, _ := http.NewRequest("GET", h.URL+"/gateway/v1/models", nil)
	checkRevokedReq.Header.Set("Authorization", "Bearer "+msnKey.Token)
	checkRevokedResp, err := http.DefaultClient.Do(checkRevokedReq)
	if err != nil {
		t.Fatal(err)
	}
	checkRevokedResp.Body.Close()
	if checkRevokedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected deactivated member key to fail with 401, got %d", checkRevokedResp.StatusCode)
	}

	// 4. Verify device model credential rotation retains 24h grace period (not 10m).
	deviceToken, firstModelToken := enrollTestDevice(t, s, h.URL, adminClient, adminCSRF)
	var deviceID string
	if err := s.DB.QueryRow("SELECT id FROM devices WHERE token=$1", protocol.SHA([]byte(deviceToken))).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	rotReq, _ := http.NewRequest("POST", h.URL+"/api/v1/devices/"+deviceID+"/model-credentials", nil)
	rotReq.Header.Set("Authorization", "Bearer "+deviceToken)
	rotResp, err := http.DefaultClient.Do(rotReq)
	if err != nil || rotResp.StatusCode != 200 {
		t.Fatalf("second issueModel failed: %v %v", rotResp, err)
	}
	rotResp.Body.Close()

	var oldExpires int64
	if err := s.DB.QueryRow("SELECT expires FROM model_credentials WHERE token=$1", protocol.SHA([]byte(firstModelToken))).Scan(&oldExpires); err != nil {
		t.Fatal(err)
	}
	remaining := time.Until(time.Unix(oldExpires, 0))
	if remaining < 23*time.Hour || remaining > 25*time.Hour {
		t.Fatalf("expected rotated device model credential grace ~24h, got %v", remaining)
	}

	// 5. Revoke admin key via DELETE /api/v1/me/api-keys/{id}.
	var revokeOut map[string]bool
	portalJSON(t, adminClient, h.URL, adminCSRF, "DELETE", "/api/v1/me/api-keys/"+createdKey.ID, nil, 200, &revokeOut)
	if !revokeOut["revoked"] {
		t.Fatalf("expected revoked=true, got %+v", revokeOut)
	}
}

func TestClientSetupSnippetsLinuxBundlesAndSelfHostedZero409Onboarding(t *testing.T) {
	s, h := openSelfHostedGovTestServer(t, false)
	if err := s.Bootstrap("企业 AI 工作台", "管理员", "setup8888", 200_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, adminCSRF := loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "code": "setup8888"}, nil, 200)

	// 1. Check /api/v1/auth-options and /api/v1/me expose self_hosted & username_login.
	authResp, err := http.Get(h.URL + "/api/v1/auth-options")
	if err != nil || authResp.StatusCode != 200 {
		t.Fatalf("/api/v1/auth-options failed: %v %v", authResp, err)
	}
	var authCfg map[string]any
	_ = json.NewDecoder(authResp.Body).Decode(&authCfg)
	authResp.Body.Close()
	if authCfg["self_hosted"] != true || authCfg["username_login"] != true || int(authCfg["min_code_length"].(float64)) != 8 {
		t.Fatalf("unexpected auth-options payload: %+v", authCfg)
	}

	// 2. Create dynamic channel + stdio MCP connector with env_keys, then PATCH omitting env_keys -> preserved!
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "deepseek-chat",
		"display_name":                 "DeepSeek V3",
		"provider_type":                "deepseek",
		"protocol":                     "chat_completions",
		"upstream_base_url":            "https://api.deepseek.com/v1",
		"upstream_model":               "deepseek-chat",
		"api_key":                      "sk-deepseek-dummy-123456",
		"input_limit":                  64000,
		"output_limit":                 4096,
		"input_cny_per_million":        "2.00",
		"cached_input_cny_per_million": "0.50",
		"output_cny_per_million":       "8.00",
	}, 201, nil)

	var stdioConn struct {
		ID      string   `json:"id"`
		EnvKeys []string `json:"env_keys"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/connectors", map[string]any{
		"slug":         "tavily-search",
		"display_name": "Tavily 搜索",
		"transport":    "stdio",
		"command":      "npx",
		"args":         []string{"-y", "tavily-mcp"},
		"env_keys":     []string{"TAVILY_API_KEY"},
		"enabled":      true,
	}, 201, &stdioConn)
	if len(stdioConn.EnvKeys) != 1 || stdioConn.EnvKeys[0] != "TAVILY_API_KEY" {
		t.Fatalf("expected env_keys on created connector, got %+v", stdioConn)
	}

	// PATCH omitting env_keys must preserve TAVILY_API_KEY.
	var patchedConn struct {
		Name    string   `json:"name"`
		EnvKeys []string `json:"env_keys"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/connectors/"+stdioConn.ID, map[string]any{
		"slug":         "tavily-search",
		"display_name": "Tavily 企业搜索",
		"transport":    "stdio",
		"command":      "npx",
		"args":         []string{"-y", "tavily-mcp"},
		"enabled":      true,
	}, 200, &patchedConn)
	if len(patchedConn.EnvKeys) != 1 || patchedConn.EnvKeys[0] != "TAVILY_API_KEY" {
		t.Fatalf("PATCHconnector dropped env_keys! got %+v", patchedConn)
	}

	// 3. Verify GET /api/v1/me/client-setup returns all 6 clients + MCP JSON.
	var setup struct {
		GatewayBaseURL   string                    `json:"gateway_base_url"`
		AnthropicBaseURL string                    `json:"anthropic_base_url"`
		RecommendedModel string                    `json:"recommended_model"`
		AvailableModels  []string                  `json:"available_models"`
		Clients          map[string]map[string]any `json:"clients"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/me/client-setup?model=deepseek-chat&token=yue_sk_testtoken", nil, 200, &setup)
	if setup.GatewayBaseURL != h.URL+"/gateway/v1" || setup.AnthropicBaseURL != h.URL+"/gateway" || setup.RecommendedModel != "deepseek-chat" {
		t.Fatalf("unexpected client-setup URLs/model: %+v", setup)
	}
	for _, clientKey := range []string{"claude_code", "codex", "qwen_code", "opencode", "cursor", "cherry_studio"} {
		if setup.Clients[clientKey] == nil || setup.Clients[clientKey]["title"] == "" {
			t.Fatalf("missing client snippet for %s: %+v", clientKey, setup.Clients)
		}
	}
	if !strings.Contains(setup.Clients["codex"]["config_toml"].(string), "tavily-search") {
		t.Fatalf("expected codex config_toml to include MCP server tavily-search, got %s", setup.Clients["codex"]["config_toml"])
	}

	// 4. Verify GET /api/v1/deployment-options includes linux-x64 and linux-arm64 in SelfHosted mode, and bundle ZIPs work.
	var depOpts struct {
		Items []struct {
			Target       string `json:"target"`
			RuntimeBytes int64  `json:"runtime_size_bytes"`
		} `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/deployment-options", nil, 200, &depOpts)
	if len(depOpts.Items) != 5 {
		t.Fatalf("expected 5 deployment platforms (including linux-x64 and linux-arm64) in SelfHosted mode, got %+v", depOpts.Items)
	}
	for _, item := range depOpts.Items {
		if item.RuntimeBytes <= 0 {
			t.Fatalf("expected positive runtime_size_bytes for %s, got %+v", item.Target, item)
		}
	}

	armBundleResp, err := adminClient.Get(h.URL + "/api/v1/deployment-bundles/linux-arm64")
	if err != nil || armBundleResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/deployment-bundles/linux-arm64 failed: %v %v", armBundleResp, err)
	}
	armBundleBytes, _ := io.ReadAll(armBundleResp.Body)
	armBundleResp.Body.Close()
	if _, err := zip.NewReader(bytes.NewReader(armBundleBytes), int64(len(armBundleBytes))); err != nil {
		t.Fatalf("invalid linux-arm64 zip: %v", err)
	}

	bundleResp, err := adminClient.Get(h.URL + "/api/v1/deployment-bundles/linux-x64")
	if err != nil || bundleResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/deployment-bundles/linux-x64 failed: %v %v", bundleResp, err)
	}
	bundleZipBytes, _ := io.ReadAll(bundleResp.Body)
	bundleResp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(bundleZipBytes), int64(len(bundleZipBytes)))
	if err != nil {
		t.Fatalf("invalid linux-x64 zip: %v", err)
	}
	var onboardCfg struct {
		DeploymentCode string `json:"deployment_code"`
		AllowHTTP      bool   `json:"allow_http"`
	}
	foundScript := false
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "yue-linux-quickstart.sh") || strings.HasSuffix(f.Name, ".tar.gz") {
			foundScript = true
		}
		if strings.HasSuffix(f.Name, "yue-onboard.json") {
			rc, _ := f.Open()
			_ = json.NewDecoder(rc).Decode(&onboardCfg)
			rc.Close()
		}
	}
	if !foundScript || onboardCfg.DeploymentCode == "" || !onboardCfg.AllowHTTP {
		t.Fatalf("unexpected linux-x64 bundle contents: foundScript=%v onboard=%+v", foundScript, onboardCfg)
	}

	// 5. Bind device using deployment_code WITHOUT calling /api/v1/deployment-precheck -> ZERO 409 STATE_CONFLICT!
	verifier := protocol.Token()
	beginBody, _ := json.Marshal(map[string]string{
		"device_alias":          "ubuntu-devbox",
		"os":                    "linux",
		"os_build":              "6.8.0",
		"arch":                  "x64",
		"agent_version":         protocol.Version,
		"deployment_code":       onboardCfg.DeploymentCode,
		"code_challenge":        protocol.Challenge(verifier),
		"code_challenge_method": "S256",
	})
	beginResp, err := http.Post(h.URL+"/api/v1/device-authorizations", "application/json", bytes.NewReader(beginBody))
	if err != nil || beginResp.StatusCode != 201 {
		b, _ := io.ReadAll(beginResp.Body)
		t.Fatalf("expected 201 on skipped-precheck deployment_code in SelfHosted, got status=%d body=%s err=%v", beginResp.StatusCode, string(b), err)
	}
	var dAuth protocol.DeviceAuthorization
	_ = json.NewDecoder(beginResp.Body).Decode(&dAuth)
	beginResp.Body.Close()

	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/device-authorizations/confirm", map[string]string{
		"authorization_id": dAuth.ID, "user_code": dAuth.UserCode, "decision": "approve",
	}, 200, nil)

	pollBody, _ := json.Marshal(map[string]string{"device_code": dAuth.DeviceCode, "code_verifier": verifier})
	pollResp, err := http.Post(h.URL+"/api/v1/device-authorizations/token", "application/json", bytes.NewReader(pollBody))
	if err != nil || pollResp.StatusCode != 200 {
		b, _ := io.ReadAll(pollResp.Body)
		t.Fatalf("pollDevice failed after skipped precheck: status=%d body=%s err=%v", pollResp.StatusCode, string(b), err)
	}
	var dt protocol.DeviceToken
	_ = json.NewDecoder(pollResp.Body).Decode(&dt)
	pollResp.Body.Close()

	// Verify install_client task works in SelfHosted mode without Demo=true or manual reason!
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/devices/"+dt.Device+"/tasks", map[string]any{
		"action": "install_client",
	}, 200, nil)
}

func TestSelfHostedFinOpsUnblockingAndTrustProxyRateGate(t *testing.T) {
	s, h := openSelfHostedGovTestServer(t, true)
	if err := s.Bootstrap("财务畅通企业", "老板兼管理员", "boss8888", 100_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, adminCSRF := loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "password": "boss8888"}, nil, 200)

	var tenantID, adminID string
	if err := s.DB.QueryRow("SELECT tenant, id FROM members WHERE username='admin'").Scan(&tenantID, &adminID); err != nil {
		t.Fatal(err)
	}

	// 1. 1-Step Self-Hosted Credit: POST /api/v1/tenant/wallet/self-hosted-credit.
	var creditRes map[string]any
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/wallet/self-hosted-credit", map[string]any{
		"amount_micro": 10_000_000_000,
		"note":         "追加年度 AI 研发预算池",
	}, 200, &creditRes)
	if creditRes["balance_micro"] == nil {
		t.Fatalf("expected balance_micro in self-hosted-credit response, got %+v", creditRes)
	}

	// 2. Dynamic channel + reconciliation_required hold -> solo admin views billing-reviews & releases all with 1 click!
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "deepseek-reasoner",
		"display_name":                 "DeepSeek R1",
		"provider_type":                "deepseek",
		"protocol":                     "chat_completions",
		"upstream_base_url":            "https://api.deepseek.com/v1",
		"upstream_model":               "deepseek-reasoner",
		"api_key":                      "sk-r1-test-123456",
		"input_limit":                  64000,
		"output_limit":                 4096,
		"input_cny_per_million":        "4.00",
		"cached_input_cny_per_million": "1.00",
		"output_cny_per_million":       "16.00",
	}, 201, nil)

	// Create a reserved usage request and move it to reconciliation_required + route_pauses via PauseUnknown.
	now := time.Now()
	reservedReq, err := s.Ledger().Reserve(context.Background(), ledger.Request{
		Tenant: tenantID, Member: adminID, Device: "pat:test",
		MemberName: "老板兼管理员", Route: "deepseek-reasoner",
		Price:    ledger.Price{ID: "dyn:test", Input: "4.00", Cached: "1.00", Output: "16.00"},
		Month:    billingMonth(now, time.UTC),
		Reserved: 50_000, InputLimit: 32768, OutputLimit: 4096,
	}, now, func(*sql.Tx) error { return nil })
	if err != nil {
		t.Fatalf("Ledger.Reserve failed: %v", err)
	}
	if err := s.Ledger().Dispatch(context.Background(), reservedReq.ID); err != nil {
		t.Fatalf("Ledger.Dispatch failed: %v", err)
	}
	if err := s.Ledger().PauseUnknown(context.Background(), reservedReq); err != nil {
		t.Fatalf("Ledger.PauseUnknown failed: %v", err)
	}

	// Solo admin can GET /api/v1/tenant/billing-reviews (no 403!).
	var queue struct {
		Items []map[string]any `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/tenant/billing-reviews", nil, 200, &queue)
	if len(queue.Items) != 1 {
		t.Fatalf("expected 1 item in billing-reviews queue, got %+v", queue.Items)
	}

	// Solo admin calls POST /api/v1/tenant/billing-reviews/release-all.
	var releaseOut struct {
		ReleasedCount int `json:"released_count"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/billing-reviews/release-all", map[string]any{}, 200, &releaseOut)
	if releaseOut.ReleasedCount != 1 {
		t.Fatalf("expected released_count=1, got %+v", releaseOut)
	}

	// 3. Solo admin can unpause route_pauses and access wallet/reconciliation & monthly-bills/{month}/versions.
	if _, err := s.DB.Exec("INSERT INTO route_pauses(route,request) VALUES($1,$2) ON CONFLICT DO NOTHING", "deepseek-reasoner", reservedReq.ID); err != nil {
		t.Fatal(err)
	}
	var unpauseOut map[string]any
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/route-pauses/deepseek-reasoner/release", map[string]any{}, 200, &unpauseOut)
	if unpauseOut["released"] != true {
		t.Fatalf("expected released=true, got %+v", unpauseOut)
	}

	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/tenant/wallet/reconciliation", nil, 200, nil)
	monthStr := billingMonth(now, time.UTC)
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/monthly-bills/"+monthStr+"/versions", map[string]any{
		"action": "draft",
	}, 201, nil)

	// 4. Verify TrustProxy X-Forwarded-For isolation in rateGate:
	// Exhaust login rate limit (12/min) for 10.20.30.1, then verify 10.20.30.2 still logs in cleanly!
	for attempt := 0; attempt < 13; attempt++ {
		want := http.StatusUnauthorized
		if attempt >= 12 {
			want = http.StatusTooManyRequests
		}
		loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "password": "wrong-password"}, map[string]string{
			"X-Forwarded-For": "10.20.30.1, 172.16.0.1",
		}, want)
	}
	// Another employee behind the same reverse proxy (different X-Forwarded-For) is NOT blocked!
	loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "password": "boss8888"}, map[string]string{
		"X-Forwarded-For": "10.20.30.2, 172.16.0.1",
	}, http.StatusOK)
}

func TestDualShortUsernameLoginDeptGovernanceBudgetReallocateAndChineseHRCSV(t *testing.T) {
	s, h := openSelfHostedGovTestServer(t, false)
	if err := s.Bootstrap("组织治理企业", "管理员", "orgadmin8", 50_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, adminCSRF := loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "password": "orgadmin8"}, nil, 200)

	var tenantID string
	if err := s.DB.QueryRow("SELECT id FROM tenants LIMIT 1").Scan(&tenantID); err != nil {
		t.Fatal(err)
	}

	// Configure 3 models on tenant so model grant whitelists validate against catalog/channels.
	for _, mName := range []string{"deepseek-chat", "claude-sonnet-4", "gpt-5"} {
		portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
			"public_name":                  mName,
			"display_name":                 mName,
			"provider_type":                "openai_compatible",
			"protocol":                     "chat_completions",
			"upstream_base_url":            "https://api.openai.com/v1",
			"upstream_model":               mName,
			"api_key":                      "sk-model-test-123456",
			"input_limit":                  64000,
			"output_limit":                 4096,
			"input_cny_per_million":        "2.00",
			"cached_input_cny_per_million": "0.50",
			"output_cny_per_million":       "8.00",
		}, 201, nil)
	}

	// 1. Create department 研发部 with default_limit_micro=80_000_000, then PATCH to 120_000_000.
	var rdDept struct {
		ID                string `json:"id"`
		Name              string `json:"name"`
		DefaultLimitMicro int64  `json:"default_limit_micro"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/departments", map[string]any{
		"name":                "研发部",
		"default_limit_micro": 80_000_000,
	}, 201, &rdDept)
	if rdDept.DefaultLimitMicro != 80_000_000 {
		t.Fatalf("expected default_limit_micro=80_000_000, got %+v", rdDept)
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/departments/"+rdDept.ID, map[string]any{
		"default_limit_micro": 120_000_000,
	}, 200, &rdDept)
	if rdDept.DefaultLimitMicro != 120_000_000 || rdDept.Name != "研发部" {
		t.Fatalf("expected updated default_limit_micro=120_000_000 keeping name 研发部, got %+v", rdDept)
	}

	// 2. Configure tenant model grant = [deepseek-chat], 研发部 model grant = [deepseek-chat, claude-sonnet-4].
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/model-grants", map[string]any{
		"models": []string{"deepseek-chat"},
		"reason": "全员默认开放 DeepSeek",
	}, 200, nil)
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/departments/"+rdDept.ID+"/model-grants", map[string]any{
		"models": []string{"deepseek-chat", "claude-sonnet-4"},
		"reason": "研发部开放 Claude Sonnet",
	}, 200, nil)

	var deptGrantOut struct {
		Models []string `json:"models"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/tenant/departments/"+rdDept.ID+"/model-grants", nil, 200, &deptGrantOut)
	if len(deptGrantOut.Models) != 2 {
		t.Fatalf("expected 2 models on 研发部 grant, got %+v", deptGrantOut)
	}

	// 3. Download HR CSV template and import Chinese CSV with existing 研发部 + auto-created 市场部!
	tplResp, err := adminClient.Get(h.URL + "/api/v1/tenant/members/import-template.csv")
	if err != nil || tplResp.StatusCode != 200 {
		t.Fatalf("import-template.csv failed: %v %v", tplResp, err)
	}
	tplBytes, _ := io.ReadAll(tplResp.Body)
	tplResp.Body.Close()
	if !bytes.HasPrefix(tplBytes, []byte{0xEF, 0xBB, 0xBF}) || !strings.Contains(string(tplBytes), "monthly_limit_cny") {
		t.Fatalf("unexpected import-template.csv content: %q", string(tplBytes))
	}

	csvContent := "邮箱,账号,姓名,部门,角色,月限额\n" +
		"zhangsan@corp.local,msn,张三,研发部,member,\n" +
		"lisi@corp.local,lisi01,李四,市场部,member,200.00\n"

	var previewOut struct {
		ID    string `json:"id"`
		Valid int    `json:"valid_count"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/members/import-previews", map[string]any{
		"file_name":   "hr.csv",
		"csv_content": csvContent,
	}, 200, &previewOut)
	if previewOut.Valid != 2 {
		t.Fatalf("expected 2 valid CSV rows, got %+v", previewOut)
	}

	var commitOut struct {
		Created int `json:"created"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/members/imports", map[string]any{
		"preview_id": previewOut.ID,
	}, 200, &commitOut)
	if commitOut.Created != 2 {
		t.Fatalf("expected 2 created members, got %+v", commitOut)
	}

	// Verify 市场部 was auto-created, 张三 inherited 研发部's 120_000_000 cap, and 李四 got 200_000_000 cap!
	var zhangsanID, lisiID, mktDeptID string
	if err := s.DB.QueryRow("SELECT id FROM departments WHERE tenant=$1 AND name='市场部'", tenantID).Scan(&mktDeptID); err != nil || mktDeptID == "" {
		t.Fatalf("expected 市场部 to be auto-created: %v", err)
	}
	var zhangsanCap, lisiCap int64
	if err := s.DB.QueryRow("SELECT m.id, c.cap FROM members m JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id WHERE m.username='msn'").Scan(&zhangsanID, &zhangsanCap); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow("SELECT m.id, c.cap FROM members m JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id WHERE m.username='lisi01'").Scan(&lisiID, &lisiCap); err != nil {
		t.Fatal(err)
	}
	if zhangsanCap != 120_000_000 || lisiCap != 200_000_000 {
		t.Fatalf("unexpected member caps: zhangsan=%d (want 120000000), lisi=%d (want 200000000)", zhangsanCap, lisiCap)
	}

	// Verify model inheritance: explicit member > department > tenant!
	// 张三 (研发部, no explicit member grant) gets claude-sonnet-4 via department; 李四 (市场部, no dept grant) only gets deepseek-chat via tenant.
	if err := s.modelGranted(context.Background(), s.DB, Identity{Tenant: tenantID, Member: zhangsanID, Department: rdDept.ID, Role: "member"}, "claude-sonnet-4"); err != nil {
		t.Fatalf("expected 研发部 member 张三 to inherit claude-sonnet-4: err=%v", err)
	}
	if err := s.modelGranted(context.Background(), s.DB, Identity{Tenant: tenantID, Member: lisiID, Department: mktDeptID, Role: "member"}, "claude-sonnet-4"); err == nil {
		t.Fatalf("expected 市场部 member 李四 NOT to have claude-sonnet-4")
	}
	// Explicit member grant overrides department grant.
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/members/"+zhangsanID+"/model-grants", map[string]any{
		"models": []string{"gpt-5"},
		"reason": "架构师专属模型",
	}, 200, nil)
	zsGPT5Err := s.modelGranted(context.Background(), s.DB, Identity{Tenant: tenantID, Member: zhangsanID, Department: rdDept.ID, Role: "member"}, "gpt-5")
	zsClaudeErr := s.modelGranted(context.Background(), s.DB, Identity{Tenant: tenantID, Member: zhangsanID, Department: rdDept.ID, Role: "member"}, "claude-sonnet-4")
	if zsGPT5Err != nil || zsClaudeErr == nil {
		t.Fatalf("expected explicit member grant [gpt-5] to override department grant: gpt5Err=%v claudeErr=%v", zsGPT5Err, zsClaudeErr)
	}

	// 4. Export pending invitations CSV -> extract 张三's invite token and accept with 8-char password!
	expResp, err := adminClient.Get(h.URL + "/api/v1/tenant/members/invitations-export.csv")
	if err != nil || expResp.StatusCode != 200 {
		t.Fatalf("invitations-export.csv failed: %v %v", expResp, err)
	}
	expBytes, _ := io.ReadAll(expResp.Body)
	expResp.Body.Close()
	expBytes = bytes.TrimPrefix(expBytes, []byte{0xEF, 0xBB, 0xBF})
	records, err := csv.NewReader(bytes.NewReader(expBytes)).ReadAll()
	if err != nil || len(records) != 3 { // header + 2 pending members
		t.Fatalf("unexpected invitations-export.csv records: %v %+v", err, records)
	}
	var zhangsanInviteToken string
	for _, row := range records[1:] {
		if len(row) >= 6 && row[2] == "zhangsan@corp.local" {
			u, _ := url.Parse(row[5])
			// #invite=<token>
			frag := u.Fragment
			zhangsanInviteToken = strings.TrimPrefix(frag, "invite=")
		}
	}
	if zhangsanInviteToken == "" {
		t.Fatalf("failed to parse invite token for zhangsan from export CSV: %+v", records)
	}

	acceptBody, _ := json.Marshal(map[string]string{
		"token": zhangsanInviteToken,
		"code":  "pass8888",
	})
	acceptReq, _ := http.NewRequest("POST", h.URL+"/api/v1/accept-invite", bytes.NewReader(acceptBody))
	acceptReq.Header.Set("Content-Type", "application/json")
	acceptReq.Header.Set("Origin", h.URL)
	acceptResp, err := http.DefaultClient.Do(acceptReq)
	if err != nil || acceptResp.StatusCode != 200 {
		b, _ := io.ReadAll(acceptResp.Body)
		t.Fatalf("accept-invite with 8-char code failed: status=%d body=%s err=%v", acceptResp.StatusCode, string(b), err)
	}
	acceptResp.Body.Close()

	// Verify dual login works with: (a) short username `msn`, (b) full email `zhangsan@corp.local`, (c) unique email prefix `zhangsan`!
	loginSessionWithBody(t, h.URL, map[string]any{"account": "msn", "password": "pass8888"}, nil, 200)
	loginSessionWithBody(t, h.URL, map[string]any{"account": "zhangsan@corp.local", "password": "pass8888"}, nil, 200)
	loginSessionWithBody(t, h.URL, map[string]any{"account": "zhangsan", "password": "pass8888"}, nil, 200)

	// 5. Idle Quota Reallocation: shift 50_000_000 micro-CNY from 李四 (200M -> 150M) to 张三 (120M -> 170M).
	var reallocOut struct {
		FromNewLimitMicro int64 `json:"from_new_limit_micro"`
		ToNewLimitMicro   int64 `json:"to_new_limit_micro"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/budget/reallocate", map[string]any{
		"from_member_id": lisiID,
		"to_member_id":   zhangsanID,
		"amount_micro":   50_000_000,
		"reason":         "月底冲刺闲置额度调配",
	}, 200, &reallocOut)
	if reallocOut.FromNewLimitMicro != 150_000_000 || reallocOut.ToNewLimitMicro != 170_000_000 {
		t.Fatalf("unexpected reallocate result: %+v", reallocOut)
	}
}

func TestUsageAnalyticsROIWebhooksAndSelfHostedScriptSkills(t *testing.T) {
	var webhookMu sync.Mutex
	var webhookPayloads []string
	var webhookQueries []string
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		webhookMu.Lock()
		webhookPayloads = append(webhookPayloads, string(b))
		webhookQueries = append(webhookQueries, r.URL.RawQuery)
		webhookMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer webhookSrv.Close()

	s, h := openSelfHostedGovTestServer(t, false)
	if err := s.Bootstrap("ROI与技能企业", "管理员", "roiadmin8", 100_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, adminCSRF := loginSessionWithBody(t, h.URL, map[string]any{"account": "admin", "password": "roiadmin8"}, nil, 200)

	var tenantID, adminID string
	if err := s.DB.QueryRow("SELECT tenant, id FROM members WHERE username='admin'").Scan(&tenantID, &adminID); err != nil {
		t.Fatal(err)
	}

	// Credit wallet, add department & member, settle usage, and record channel_usage_daily wholesale telemetry.
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/wallet/self-hosted-credit", map[string]any{
		"amount_micro": 5_000_000_000,
		"note":         "初始资金池",
	}, 200, nil)

	var dept struct{ ID string }
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/departments", map[string]any{
		"name": "AI平台组", "default_limit_micro": 100_000_000,
	}, 201, &dept)
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/members/"+adminID, map[string]any{
		"department_id": dept.ID, "reason": "归属AI平台组",
	}, 200, nil)

	var ch struct{ ID string }
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "deepseek-chat",
		"display_name":                 "DeepSeek 主渠道",
		"provider_type":                "deepseek",
		"protocol":                     "chat_completions",
		"upstream_base_url":            "https://api.deepseek.com/v1",
		"upstream_model":               "deepseek-chat",
		"api_key":                      "sk-roi-test-123456",
		"input_limit":                  64000,
		"output_limit":                 4096,
		"input_cny_per_million":        "2.00",
		"cached_input_cny_per_million": "0.50",
		"output_cny_per_million":       "8.00",
	}, 201, &ch)

	now := time.Now().UTC()
	// Input: (45_000_000 - 10_000_000)*2.00 + 10_000_000*0.50 + 1_250_000*8.00 = 70_000_000 + 5_000_000 + 10_000_000 = 85_000_000 micro-CNY!
	roiReq, err := s.Ledger().Reserve(context.Background(), ledger.Request{
		Tenant: tenantID, Member: adminID, Device: "pat:roi",
		MemberName: "管理员", DepartmentID: dept.ID, DepartmentName: "AI平台组",
		Route: "deepseek-chat",
		Price: ledger.Price{ID: "dyn:" + ch.ID, Input: "2.00", Cached: "0.50", Output: "8.00"},
		Month: billingMonth(now, time.UTC), Reserved: 90_000_000, InputLimit: 60_000_000, OutputLimit: 5_000_000,
	}, now, func(*sql.Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Ledger().Dispatch(context.Background(), roiReq.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Ledger().Finish(context.Background(), roiReq.ID, &ledger.Usage{
		Input: 45_000_000, Cached: 10_000_000, Output: 1_250_000,
	}, false); err != nil {
		t.Fatal(err)
	}

	todayDay := now.Format("2006-01-02")
	if _, err := s.DB.Exec(`INSERT INTO channel_usage_daily(tenant,channel_id,public_name,day,requests,failovers,input_tokens,cached_tokens,output_tokens,retail_micro,wholesale_micro)
		VALUES($1,$2,'deepseek-chat',$3,1,2,5000000,1000000,2000000,85000000,30000000)`, tenantID, ch.ID, todayDay); err != nil {
		t.Fatal(err)
	}

	// 1. Configure DingTalk webhook notifications & verify test + budget-request + quota + failover alerts!
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/notifications", map[string]any{
		"webhook_provider":        "dingtalk",
		"webhook_url":             webhookSrv.URL + "/robot/send?access_token=dummy",
		"webhook_secret":          "SECwebhooksecret999",
		"notify_quota_80":         true,
		"notify_quota_100":        true,
		"notify_budget_request":   true,
		"notify_channel_failover": true,
	}, 200, nil)

	var notifCfg map[string]any
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/tenant/notifications", nil, 200, &notifCfg)
	if notifCfg["has_secret"] != true || notifCfg["has_webhook_secret"] != true || notifCfg["webhook_secret"] != "" {
		t.Fatalf("expected masked webhook secret in GET /api/v1/tenant/notifications, got %+v", notifCfg)
	}

	var testWebhookOut struct {
		OK bool `json:"ok"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/notifications/test", map[string]any{}, 200, &testWebhookOut)
	if !testWebhookOut.OK {
		t.Fatalf("expected webhook test ok=true")
	}

	// Submit a budget request -> increments pending_budget_requests and fires webhook.
	var bReq struct {
		RequestID string `json:"request_id"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/budget-requests", map[string]any{
		"requested_micro_cny": "300000000",
		"reason":              "模型评测扩容",
	}, 200, &bReq)

	// Trigger 80% quota alert (85M / 100M = 85%) and channel failover alert synchronously in test.
	s.CheckAndNotifyQuotaThresholds(context.Background(), tenantID, adminID)
	s.NotifyChannelFailover(context.Background(), tenantID, "deepseek-chat", "主渠道", "备用渠道", "HTTP 502")

	// Wait briefly for async budget-request goroutine webhook to arrive.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		webhookMu.Lock()
		n := len(webhookPayloads)
		webhookMu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	webhookMu.Lock()
	gotCount := len(webhookPayloads)
	firstQuery := ""
	if len(webhookQueries) > 0 {
		firstQuery = webhookQueries[0]
	}
	webhookMu.Unlock()
	if gotCount < 3 || !strings.Contains(firstQuery, "sign=") || !strings.Contains(firstQuery, "timestamp=") {
		t.Fatalf("expected >=3 signed DingTalk webhook calls, got count=%d query=%q", gotCount, firstQuery)
	}

	// 2. Verify GET /api/v1/tenant/usage/analytics?days=30 returns retail, wholesale, margin, ¥198/seat savings & breakdowns!
	var analytics struct {
		PeriodDays  int                    `json:"period_days"`
		Totals      analyticsTotals        `json:"totals"`
		DailySeries []analyticsDailyPoint  `json:"daily_series"`
		ByDept      []analyticsDeptItem    `json:"by_department"`
		ByMember    []analyticsMemberItem  `json:"by_member"`
		ByModel     []analyticsModelItem   `json:"by_model"`
		ByChannel   []analyticsChannelItem `json:"by_channel"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/tenant/usage/analytics?days=30", nil, 200, &analytics)
	if analytics.PeriodDays != 30 || len(analytics.DailySeries) != 30 {
		t.Fatalf("expected 30-day analytics series, got period=%d len=%d", analytics.PeriodDays, len(analytics.DailySeries))
	}
	if analytics.Totals.RetailMicro != 85_000_000 || analytics.Totals.WholesaleMicro != 30_000_000 || analytics.Totals.MarginMicro != 55_000_000 {
		t.Fatalf("unexpected retail/wholesale/margin totals: %+v", analytics.Totals)
	}
	if analytics.Totals.SaaSBenchmarkSeatMicro != 198_000_000 || analytics.Totals.EstimatedSavingsMicro <= 0 || analytics.Totals.PendingBudgetRequests != 1 {
		t.Fatalf("unexpected ROI/pending totals: %+v", analytics.Totals)
	}
	if len(analytics.ByDept) == 0 || len(analytics.ByMember) == 0 || len(analytics.ByModel) == 0 || len(analytics.ByChannel) == 0 || analytics.ByChannel[0].Failovers != 2 {
		t.Fatalf("unexpected breakdowns: dept=%+v member=%+v model=%+v channel=%+v", analytics.ByDept, analytics.ByMember, analytics.ByModel, analytics.ByChannel)
	}

	// 3. Self-Hosted Solo-Admin Skill Lifecycle + Script-Containing Bundle + Gitleaks Secret Rejection!
	var draft struct {
		SkillVersionID string `json:"skill_version_id"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/preview/drafts", map[string]any{
		"display_name":   "内部数据巡检技能",
		"slug":           "ops-data-check",
		"summary":        "支持附带 Python 脚本的企业内部技能",
		"version":        "1.0.0",
		"skill_markdown": "---\nname: ops-data-check\ndescription: run internal check\n---\n\n# Ops Data Check\nRun `python3 scripts/check.py`.\n",
		"files": map[string]string{
			"scripts/check.py": "#!/usr/bin/env python3\nprint('health check ok')\n",
		},
	}, 200, &draft)

	// Solo admin submits, reviews (approves), and publishes their OWN skill in SelfHosted mode!
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/skill-versions/"+draft.SkillVersionID+"/submit", map[string]any{
		"reason": "提交内部脚本技能",
	}, 200, nil)
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/skill-versions/"+draft.SkillVersionID+"/review", map[string]any{
		"decision": "approved",
		"reason":   "单管理员自审通过",
	}, 200, nil)
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/skill-versions/"+draft.SkillVersionID+"/publish", map[string]any{
		"reason": "正式发布",
	}, 200, nil)

	// Verify signed skill archive passes skillpack.VerifyWithKeys even with scripts/check.py!
	var rawManifest, rawSig, rawArchive []byte
	if err := s.DB.QueryRow("SELECT manifest, signature, archive FROM skill_versions WHERE id=$1", draft.SkillVersionID).Scan(&rawManifest, &rawSig, &rawArchive); err != nil {
		t.Fatal(err)
	}
	txCheck, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := s.activeSigner(context.Background(), txCheck)
	_ = txCheck.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := skillpack.Verify(rawManifest, rawSig, rawArchive, signer.PublicKey(), tenantID); err != nil {
		t.Fatalf("skillpack.Verify failed on published script skill: %v", err)
	}

	// Download direct bundle.zip via GET /api/v1/skill-versions/{id}/bundle.zip!
	zipResp, err := adminClient.Get(h.URL + "/api/v1/skill-versions/" + draft.SkillVersionID + "/bundle.zip")
	if err != nil || zipResp.StatusCode != 200 || zipResp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("GET bundle.zip failed: %v %v", zipResp, err)
	}
	zipData, _ := io.ReadAll(zipResp.Body)
	zipResp.Body.Close()
	bundleReader, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		t.Fatal(err)
	}
	seenEntries := map[string]bool{}
	for _, f := range bundleReader.File {
		seenEntries[f.Name] = true
	}
	if !seenEntries["SKILL.md"] || !seenEntries["scripts/check.py"] {
		t.Fatalf("expected bundle.zip to contain SKILL.md and scripts/check.py, got %+v", seenEntries)
	}

	// Verify Gitleaks STILL rejects leaked secrets inside scripts in SelfHosted mode!
	fakeGitHubPAT := "ghp_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/preview/drafts", map[string]any{
		"display_name":   "含密钥风险技能",
		"slug":           "leaky-script-skill",
		"summary":        "应当被 Gitleaks 拦截",
		"version":        "1.0.0",
		"skill_markdown": "---\nname: leaky-script-skill\ndescription: test secret scan\n---\n\n# Leaky\n",
		"files": map[string]string{
			"scripts/leak.py": "TOKEN = \"" + fakeGitHubPAT + "\"\n",
		},
	}, 422, nil)
}
