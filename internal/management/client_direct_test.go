package management

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestClientDirectLoginBootstrapSkillsAndOneClickSetup(t *testing.T) {
	dir := t.TempDir()
	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{
		PublicURL:    h.URL,
		GatewayURL:   h.URL,
		DataDir:      filepath.Join(dir, "data"),
		Mode:         "all",
		SelfHosted:   true,
		AllowLANHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	adminCode := protocol.Token()
	if err := s.Bootstrap("直连测试企业", "管理员", adminCode, 50_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, adminCSRF := loginPortal(t, h.URL, adminCode)

	// Seed department + employee (short username + password + ¥200 budget).
	var dept struct {
		ID string `json:"id"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/departments", map[string]any{
		"name":                "研发部",
		"default_limit_micro": 200_000_000,
	}, 201, &dept)

	var inv struct {
		ID string `json:"id"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/members/invitations", map[string]any{
		"display_name":  "Alice Chen",
		"email":         "alice@example.com",
		"username":      "alice",
		"roles":         []string{"member"},
		"department_id": dept.ID,
	}, 201, &inv)

	var linkResp struct {
		URL string `json:"invitation_url"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/tenant/members/invitations/"+inv.ID+"/link", nil, 200, &linkResp)
	_, inviteTok, ok := strings.Cut(linkResp.URL, "#invite=")
	if !ok || inviteTok == "" {
		t.Fatalf("unexpected invitation_url: %q", linkResp.URL)
	}

	acceptReq, _ := http.NewRequest(http.MethodPost, h.URL+"/api/v1/accept-invite", bytes.NewReader([]byte(j(map[string]string{
		"token":    inviteTok,
		"code":     "DemoPass2026!",
		"username": "alice",
	}))))
	acceptReq.Header.Set("Content-Type", "application/json")
	acceptReq.Header.Set("Origin", h.URL)
	acceptResp, err := http.DefaultClient.Do(acceptReq)
	if err != nil || acceptResp.StatusCode != 200 {
		t.Fatalf("accept-invite failed: %v %v", acceptResp, err)
	}
	acceptResp.Body.Close()

	// Seed two dual-protocol Sub2API channels (one healthy, one cooling down) + one HTTP MCP connector.
	var chFast, chWork struct {
		ID string `json:"id"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "demo-fast",
		"display_name":                 "Demo Fast",
		"provider_type":                "openai_compatible",
		"protocol":                     "both",
		"upstream_base_url":            "https://gateway.example.test/v1",
		"upstream_model":               "demo-fast",
		"api_key":                      "sk-demo-fast-secret",
		"input_cny_per_million":        "0.80",
		"cached_input_cny_per_million": "0.20",
		"output_cny_per_million":       "3.20",
		"auto_grant":                   true,
	}, 201, &chFast)
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "demo-work",
		"display_name":                 "Demo Work",
		"provider_type":                "openai_compatible",
		"protocol":                     "both",
		"upstream_base_url":            "https://gateway.example.test/v1",
		"upstream_model":               "demo-work",
		"api_key":                      "sk-demo-work-secret",
		"input_cny_per_million":        "2.00",
		"cached_input_cny_per_million": "0.50",
		"output_cny_per_million":       "8.00",
		"auto_grant":                   true,
	}, 201, &chWork)

	// Mark demo-fast as temporarily cooling down so healthy=false and default_model picks demo-work.
	if _, err := s.DB.Exec("UPDATE dynamic_model_channels SET cooldown_until=$1 WHERE id=$2", time.Now().Unix()+300, chFast.ID); err != nil {
		t.Fatal(err)
	}

	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/tenant/connectors", map[string]any{
		"slug":         "erp-mcp",
		"name":         "Demo ERP MCP",
		"summary":      "查询库存与订单",
		"transport":    "streamable_http",
		"endpoint_url": "https://mcp.example.com/erp",
		"headers":      map[string]string{"Authorization": "Bearer erp-secret-token"},
	}, 201, nil)

	// 1. Admin publishes a multi-file script skill in ONE step (publish_immediately=true, no Idempotency-Key).
	skillBody := "---\nname: margin-helper\ndescription: 跨境毛利核算助手\n---\n\n# 跨境毛利核算助手\n\n运行 `python3 scripts/calc.py` 计算毛利。\n"
	draftPayload := map[string]any{
		"display_name":        "跨境毛利核算助手",
		"slug":                "margin-helper",
		"summary":             "一键计算 SKU 净毛利与毛利率",
		"version":             "1.0.0",
		"skill_markdown":      skillBody,
		"files":               map[string]string{"scripts/calc.py": "print('margin=50%')\n"},
		"publish_immediately": true,
	}
	pubReq, _ := http.NewRequest(http.MethodPost, h.URL+"/preview/drafts", bytes.NewReader([]byte(j(draftPayload))))
	pubReq.Header.Set("Content-Type", "application/json")
	pubReq.Header.Set("Origin", h.URL)
	if adminCSRF != "" {
		pubReq.Header.Set("X-CSRF-Token", adminCSRF)
	}
	pubResp, err := adminClient.Do(pubReq)
	if err != nil || pubResp.StatusCode != 200 {
		raw, _ := io.ReadAll(pubResp.Body)
		t.Fatalf("1-step publish_immediately failed: status=%v body=%s err=%v", pubResp.StatusCode, string(raw), err)
	}
	var pubOut struct {
		SkillID        string `json:"skill_id"`
		SkillVersionID string `json:"skill_version_id"`
		State          string `json:"state"`
	}
	_ = json.NewDecoder(pubResp.Body).Decode(&pubOut)
	pubResp.Body.Close()
	if pubOut.State != "published" || pubOut.SkillID == "" || pubOut.SkillVersionID == "" {
		t.Fatalf("expected published 1-step skill, got %+v", pubOut)
	}

	// Verify Gitleaks secret scanning still blocks secrets even with publish_immediately=true.
	syntheticLeak := "ghp_" + protocol.SHA([]byte("YUE direct skill scanner non-credential fixture"))[:36]
	secretSkill := map[string]any{
		"display_name":        "含密技能",
		"slug":                "bad-secret-skill",
		"summary":             "测试拦截密钥",
		"version":             "1.0.0",
		"skill_markdown":      "---\nname: bad-secret-skill\ndescription: test\n---\n\n" + syntheticLeak + "\n",
		"publish_immediately": true,
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/preview/drafts", secretSkill, 422, nil)

	// 2. Native direct login (NO Origin header required!): rejects bad password, accepts alice + DemoPass2026!.
	doDirectLogin := func(payload map[string]any) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.URL+"/api/v1/client/login", bytes.NewReader([]byte(j(payload))))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, raw
	}
	if resp, _ := doDirectLogin(map[string]any{"account": "alice", "password": "wrong-password"}); resp.StatusCode != 401 {
		t.Fatalf("expected 401 on wrong password, got %d", resp.StatusCode)
	}

	loginResp, loginRaw := doDirectLogin(map[string]any{
		"account":     "alice",
		"password":    "DemoPass2026!",
		"client_name": "YUE 助手 (devbox)",
	})
	if loginResp.StatusCode != 200 {
		t.Fatalf("client/login failed: %d %s", loginResp.StatusCode, string(loginRaw))
	}
	var login1 struct {
		APIKey     string                 `json:"api_key"`
		KeyID      string                 `json:"key_id"`
		KeyPrefix  string                 `json:"key_prefix"`
		User       clientDirectUserView   `json:"user"`
		Tenant     clientDirectTenantView `json:"tenant"`
		PortalURL  string                 `json:"portal_url"`
		GatewayURL string                 `json:"gateway_url"`
	}
	if err := json.Unmarshal(loginRaw, &login1); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(login1.APIKey, "yue_sk_") || len(login1.APIKey) != 43 ||
		login1.User.Username != "alice" || login1.User.Email != "alice@example.com" ||
		login1.User.DepartmentName != "研发部" || login1.Tenant.Name != "直连测试企业" ||
		login1.PortalURL != h.URL || login1.GatewayURL != h.URL+"/gateway/v1" {
		t.Fatalf("unexpected login1 response: %+v", login1)
	}

	// Re-login with same client_name rotates previous key cleanly (old key revoked -> 401).
	loginResp2, loginRaw2 := doDirectLogin(map[string]any{
		"email":       "alice@example.com",
		"password":    "DemoPass2026!",
		"client_name": "YUE 助手 (devbox)",
	})
	if loginResp2.StatusCode != 200 {
		t.Fatalf("second client/login failed: %d %s", loginResp2.StatusCode, string(loginRaw2))
	}
	var login2 struct {
		APIKey string `json:"api_key"`
		KeyID  string `json:"key_id"`
	}
	_ = json.Unmarshal(loginRaw2, &login2)
	if login2.APIKey == login1.APIKey || login2.KeyID == login1.KeyID {
		t.Fatalf("expected rotated API key on repeat login")
	}

	// Old key must fail bootstrap with 401.
	oldBootReq, _ := http.NewRequest(http.MethodGet, h.URL+"/api/v1/client/bootstrap", nil)
	oldBootReq.Header.Set("Authorization", "Bearer "+login1.APIKey)
	oldBootResp, _ := http.DefaultClient.Do(oldBootReq)
	oldBootResp.Body.Close()
	if oldBootResp.StatusCode != 401 {
		t.Fatalf("expected rotated old key to return 401, got %d", oldBootResp.StatusCode)
	}

	if resp, _ := doDirectLogin(map[string]any{"code": adminCode}); resp.StatusCode != 401 {
		t.Fatalf("expected 401 without admin account, got %d", resp.StatusCode)
	}
	if adminLoginResp, _ := doDirectLogin(map[string]any{"account": "admin", "code": adminCode, "client_name": "Admin CLI"}); adminLoginResp.StatusCode != 200 {
		t.Fatalf("expected admin bootstrap code login to succeed, got %d", adminLoginResp.StatusCode)
	}

	// 3. GET /api/v1/client/bootstrap with active personal API key.
	bootReq, _ := http.NewRequest(http.MethodGet, h.URL+"/api/v1/client/bootstrap", nil)
	bootReq.Header.Set("Authorization", "Bearer "+login2.APIKey)
	bootResp, err := http.DefaultClient.Do(bootReq)
	if err != nil || bootResp.StatusCode != 200 {
		t.Fatalf("client/bootstrap failed: %v %v", bootResp, err)
	}
	var boot struct {
		ServerVersion string                      `json:"server_version"`
		Tenant        clientDirectTenantView      `json:"tenant"`
		User          clientDirectUserView        `json:"user"`
		Key           clientDirectKeyView         `json:"key"`
		PortalURL     string                      `json:"portal_url"`
		GatewayURL    string                      `json:"gateway_url"`
		Quota         clientDirectQuotaView       `json:"quota"`
		DefaultModel  string                      `json:"default_model"`
		Models        []clientDirectModelView     `json:"models"`
		MCPConnectors []clientDirectConnectorView `json:"mcp_connectors"`
		SkillsCount   int                         `json:"skills_count"`
	}
	_ = json.NewDecoder(bootResp.Body).Decode(&boot)
	bootResp.Body.Close()

	if boot.ServerVersion != protocol.ProductVersion || boot.Tenant.Name != "直连测试企业" || boot.User.Username != "alice" || boot.Key.ID != login2.KeyID ||
		boot.Quota.Unlimited || boot.Quota.BudgetMicroCNY != 200_000_000 || boot.Quota.RemainingMicroCNY != 200_000_000 ||
		boot.DefaultModel != "demo-work" || len(boot.Models) != 2 || boot.SkillsCount < 1 {
		t.Fatalf("unexpected bootstrap payload: %+v", boot)
	}
	byModel := map[string]clientDirectModelView{}
	for _, m := range boot.Models {
		byModel[m.ID] = m
	}
	if byModel["demo-fast"].Healthy || !byModel["demo-work"].Healthy ||
		byModel["demo-work"].InputPriceMicroCNY != 2_000_000 || byModel["demo-work"].OutputPriceMicroCNY != 8_000_000 ||
		byModel["demo-work"].Protocol != "both" {
		t.Fatalf("unexpected bootstrap model health/pricing: %+v", byModel)
	}
	if len(boot.MCPConnectors) != 1 || boot.MCPConnectors[0].Slug != "erp-mcp" ||
		!boot.MCPConnectors[0].Proxied || boot.MCPConnectors[0].Endpoint != h.URL+"/gateway/mcp/erp-mcp" ||
		boot.MCPConnectors[0].EndpointURL != boot.MCPConnectors[0].Endpoint || strings.Contains(j(boot), "erp-secret-token") ||
		boot.MCPConnectors[0].Headers["Authorization"] != "Bearer "+login2.APIKey {
		t.Fatalf("unexpected bootstrap MCP connectors: %+v", boot.MCPConnectors)
	}

	// Verify key allowed_models scoping filters /api/v1/client/bootstrap models[].
	var scopedKey memberAPIKeyView
	portalJSON(t, adminClient, h.URL, adminCSRF, "POST", "/api/v1/me/api-keys", map[string]any{
		"name":           "Scoped Key",
		"allowed_models": []string{"demo-fast"},
	}, 201, &scopedKey)
	scopedReq, _ := http.NewRequest(http.MethodGet, h.URL+"/api/v1/client/bootstrap", nil)
	scopedReq.Header.Set("Authorization", "Bearer "+scopedKey.Token)
	scopedResp, _ := http.DefaultClient.Do(scopedReq)
	var scopedBoot struct {
		Key    clientDirectKeyView     `json:"key"`
		Models []clientDirectModelView `json:"models"`
	}
	_ = json.NewDecoder(scopedResp.Body).Decode(&scopedBoot)
	scopedResp.Body.Close()
	if len(scopedBoot.Models) != 1 || scopedBoot.Models[0].ID != "demo-fast" || len(scopedBoot.Key.AllowedModels) != 1 {
		t.Fatalf("expected scoped bootstrap models=[demo-fast], got %+v", scopedBoot)
	}

	// 4. GET /api/v1/client/skills & GET /api/v1/client/skills/{id}/bundle.zip.
	skillsReq, _ := http.NewRequest(http.MethodGet, h.URL+"/api/v1/client/skills", nil)
	skillsReq.Header.Set("Authorization", "Bearer "+login2.APIKey)
	skillsResp, err := http.DefaultClient.Do(skillsReq)
	if err != nil || skillsResp.StatusCode != 200 {
		t.Fatalf("client/skills failed: %v %v", skillsResp, err)
	}
	var skillsOut struct {
		Skills []clientDirectSkillView `json:"skills"`
	}
	_ = json.NewDecoder(skillsResp.Body).Decode(&skillsOut)
	skillsResp.Body.Close()
	if len(skillsOut.Skills) != boot.SkillsCount {
		t.Fatalf("expected skills count %d == bootstrap skills_count %d", len(skillsOut.Skills), boot.SkillsCount)
	}
	var sk clientDirectSkillView
	foundMargin := false
	for _, item := range skillsOut.Skills {
		if item.Slug == "margin-helper" {
			sk = item
			foundMargin = true
			break
		}
	}
	if !foundMargin {
		t.Fatalf("margin-helper not found in client/skills: %+v", skillsOut.Skills)
	}
	if sk.ID != pubOut.SkillVersionID || sk.Slug != "margin-helper" || !sk.HasScripts ||
		!strings.Contains(sk.SkillMD, "跨境毛利核算助手") || len(sk.Files) != 2 ||
		sk.DownloadURL != "/api/v1/client/skills/"+pubOut.SkillVersionID+"/bundle.zip" {
		t.Fatalf("unexpected client skill metadata: %+v", sk)
	}

	// Download by both skill_version_id and skill_id.
	for _, dlID := range []string{pubOut.SkillVersionID, pubOut.SkillID} {
		dlReq, _ := http.NewRequest(http.MethodGet, h.URL+"/api/v1/client/skills/"+dlID+"/bundle.zip", nil)
		dlReq.Header.Set("Authorization", "Bearer "+login2.APIKey)
		dlResp, err := http.DefaultClient.Do(dlReq)
		if err != nil || dlResp.StatusCode != 200 {
			t.Fatalf("bundle.zip download (%s) failed: %v %v", dlID, dlResp, err)
		}
		rawZip, _ := io.ReadAll(dlResp.Body)
		dlResp.Body.Close()
		if dlResp.Header.Get("X-YUE-Skill-SHA256") != sk.SHA256 || protocol.SHA(rawZip) != sk.SHA256 {
			t.Fatalf("bundle.zip SHA256 header mismatch: header=%s actual=%s want=%s",
				dlResp.Header.Get("X-YUE-Skill-SHA256"), protocol.SHA(rawZip), sk.SHA256)
		}
		zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
		if err != nil || len(zr.File) < 2 {
			t.Fatalf("invalid skill zip: err=%v files=%d", err, len(zr.File))
		}
	}

	// 5. Web Skill Store convenience routes: GET /api/v1/skills/{id}/readme & /api/v1/skills/{id}/bundle.zip.
	var readmeOut struct {
		Slug       string   `json:"slug"`
		HasScripts bool     `json:"has_scripts"`
		SkillMD    string   `json:"skill_md"`
		Files      []string `json:"files"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/skills/"+pubOut.SkillID+"/readme", nil, 200, &readmeOut)
	if readmeOut.Slug != "margin-helper" || !readmeOut.HasScripts || !strings.Contains(readmeOut.SkillMD, "scripts/calc.py") || len(readmeOut.Files) != 2 {
		t.Fatalf("unexpected skill readme response: %+v", readmeOut)
	}
	webZipResp, err := adminClient.Get(h.URL + "/api/v1/skills/" + pubOut.SkillID + "/bundle.zip")
	if err != nil || webZipResp.StatusCode != 200 || webZipResp.Header.Get("X-YUE-Skill-SHA256") != sk.SHA256 {
		t.Fatalf("web /api/v1/skills/{id}/bundle.zip failed: %v %v", webZipResp, err)
	}
	webZipResp.Body.Close()

	// 6. Only the portal POST may supply a token for scripts and Codex TOML.
	const example = "yue_sk_example1234567890"
	for _, tc := range []struct {
		method, endpoint, want string
		input                  any
	}{
		{"GET", "/api/v1/client-setup?model=demo-work&token=" + example, "<YOUR_YUE_API_KEY>", nil},
		{"GET", "/api/v1/me/client-setup?model=demo-work&token=" + example, "<YOUR_YUE_API_KEY>", nil},
		{"POST", "/api/v1/me/client-setup", example, map[string]string{"model": "demo-work", "token": example}},
	} {
		var setup struct {
			Clients map[string]map[string]any `json:"clients"`
			MCP     []connectorView           `json:"mcp_connectors"`
		}
		portalJSON(t, adminClient, h.URL, adminCSRF, tc.method, tc.endpoint, tc.input, 200, &setup)
		if tc.method == "GET" && strings.Contains(j(setup), example) {
			t.Fatal("GET reflected a query token")
		}
		codex := setup.Clients["codex"]
		tomlStr, _ := codex["config_toml"].(string)
		if !strings.Contains(tomlStr, "requires_openai_auth = false") ||
			!strings.Contains(tomlStr, "supports_websockets = false") ||
			len(setup.MCP) != 1 || !setup.MCP[0].Proxied || setup.MCP[0].EndpointURL != h.URL+"/gateway/mcp/erp-mcp" ||
			strings.Contains(j(setup), "erp-secret-token") || !strings.Contains(tomlStr, h.URL+"/gateway/mcp/erp-mcp") ||
			!strings.Contains(tomlStr, `http_headers = { "Authorization" = "Bearer `+tc.want+`" }`) {
			t.Fatalf("codex config_toml missing required flags or MCP headers:\n%s", tomlStr)
		}
		codexBash, _ := codex["setup_bash"].(string)
		codexPS, _ := codex["setup_powershell"].(string)
		if !strings.Contains(codexBash, "config.toml.yue.bak") || !strings.Contains(codexBash, "Bearer "+tc.want) ||
			!strings.Contains(codexPS, "UTF8Encoding($false)") || !strings.Contains(codexPS, "requires_openai_auth = false") {
			t.Fatalf("codex 1-click scripts malformed:\nbash=%s\nps=%s", codexBash, codexPS)
		}
		claude := setup.Clients["claude_code"]
		claudeBash, _ := claude["setup_bash"].(string)
		claudePS, _ := claude["setup_powershell"].(string)
		if !strings.Contains(claudeBash, "settings.json.yue.bak") || !strings.Contains(claudeBash, "ANTHROPIC_AUTH_TOKEN") ||
			!strings.Contains(claudePS, "UTF8Encoding($false)") || !strings.Contains(claudePS, "ANTHROPIC_BASE_URL") {
			t.Fatalf("claude_code 1-click scripts malformed:\nbash=%s\nps=%s", claudeBash, claudePS)
		}
	}
}
