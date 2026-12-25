package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/edition"
	"github.com/17-log/yue-workbench/protocol"
)

func TestArgon2idPasswordHashAndTransparentLegacyUpgrade(t *testing.T) {
	s, h := openSelfHostedGovTestServer(t, false)
	adminCode := "AdminPass2026!"
	if err := s.Bootstrap("Acme Corp", "Admin", adminCode, 10_000_000); err != nil {
		t.Fatal(err)
	}

	// Verify newly bootstrapped admin password uses Argon2id, never legacy SHA-256.
	var adminID, storedHash string
	if err := s.DB.QueryRow("SELECT id, password_hash FROM members WHERE role='admin' LIMIT 1").Scan(&adminID, &storedHash); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(storedHash, "argon2id$v=19$") {
		t.Fatalf("expected argon2id password_hash on bootstrap, got %q", storedHash)
	}
	if ok, upgrade := verifyMemberPasswordHash(adminID, storedHash, adminCode); !ok || upgrade {
		t.Fatalf("expected argon2id verify ok=true upgrade=false, got ok=%v upgrade=%v", ok, upgrade)
	}
	if ok, _ := verifyMemberPasswordHash(adminID, storedHash, "WrongPassword!"); ok {
		t.Fatal("wrong password should not verify")
	}

	// Downgrade stored password_hash in DB to a legacy SHA-256 digest and clear legacy login column
	// to test transparent upgrade-on-login.
	legacyDigest := legacyMemberPasswordHash(adminID, adminCode)
	if _, err := s.DB.Exec("UPDATE members SET login=NULL, password_hash=$1 WHERE id=$2", legacyDigest, adminID); err != nil {
		t.Fatal(err)
	}
	if ok, upgrade := verifyMemberPasswordHash(adminID, legacyDigest, adminCode); !ok || !upgrade {
		t.Fatalf("expected legacy digest verify ok=true upgrade=true, got ok=%v upgrade=%v", ok, upgrade)
	}

	// Logging in with username + password should succeed AND transparently upgrade hash to Argon2id.
	matchedID, err := s.resolveLoginMember(context.Background(), "admin", adminCode)
	if err != nil || matchedID != adminID {
		t.Fatalf("legacy SHA-256 login failed: id=%q err=%v", matchedID, err)
	}
	var upgradedHash string
	if err := s.DB.QueryRow("SELECT password_hash FROM members WHERE id=$1", adminID).Scan(&upgradedHash); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(upgradedHash, "argon2id$v=19$") {
		t.Fatalf("expected transparent upgrade to argon2id after login, got %q", upgradedHash)
	}

	// Subsequent login with upgraded Argon2id hash must still succeed.
	if id2, err := s.resolveLoginMember(context.Background(), "admin", adminCode); err != nil || id2 != adminID {
		t.Fatalf("post-upgrade argon2id login failed: id=%q err=%v", id2, err)
	}
	_ = h
}

func TestIdentityOpsRoleCheck(t *testing.T) {
	if !(Identity{Role: "admin"}).Ops() {
		t.Fatal("admin must satisfy Ops()")
	}
	if !(Identity{Role: "ops"}).Ops() {
		t.Fatal("ops must satisfy Ops()")
	}
	for _, r := range []string{"member", "reviewer", "finance", "support", ""} {
		if (Identity{Role: r}).Ops() {
			t.Fatalf("role %q must not satisfy Ops()", r)
		}
	}
}

func TestSSRFMetadataAndRedirectProtection(t *testing.T) {
	blockedAlways := []string{
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"http://169.254.170.2/v2/credentials",
		"http://169.254.10.20/hook",
		"http://[fe80::1]/hook",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"http://0.0.0.0:8080/hook",
	}
	for _, raw := range blockedAlways {
		if err := ValidateOutboundURL(raw, false); err == nil {
			t.Fatalf("expected %q blocked with allowLAN=false", raw)
		}
		if err := ValidateOutboundURL(raw, true); err == nil {
			t.Fatalf("expected %q blocked EVEN with allowLAN=true", raw)
		}
	}

	// LAN / loopback allowed only when allowLAN=true.
	lanURLs := []string{
		"http://127.0.0.1:11434/v1",
		"http://192.168.1.50:8080/webhook",
		"http://10.0.0.5:3000/v1",
		"http://localhost:8080/hook",
	}
	for _, raw := range lanURLs {
		if err := ValidateOutboundURL(raw, false); err == nil {
			t.Fatalf("expected %q blocked when allowLAN=false", raw)
		}
		if err := ValidateOutboundURL(raw, true); err != nil {
			t.Fatalf("expected %q allowed when allowLAN=true, got %v", raw, err)
		}
	}

	// Public HTTPS allowed in both modes.
	if err := ValidateOutboundURL("https://hooks.example.com/notify", false); err != nil {
		t.Fatalf("expected public HTTPS allowed, got %v", err)
	}

	// SafeHTTPClient must refuse redirects (never follow 302 to another host/endpoint).
	redirectHits := 0
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits++
		w.WriteHeader(200)
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	client := SafeHTTPClient(5*time.Second, true)
	resp, err := client.Get(redirSrv.URL)
	if err != nil {
		t.Fatalf("SafeHTTPClient GET redirect server failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || redirectHits != 0 {
		t.Fatalf("expected SafeHTTPClient not to follow redirect, got status=%d targetHits=%d", resp.StatusCode, redirectHits)
	}

	// SafeHTTPClient DialContext must block dialing cloud metadata IP even when allowLAN=true.
	if _, err := client.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		t.Fatal("expected SafeHTTPClient to block dialing 169.254.169.254")
	}

	// Notification API rejects metadata URLs cleanly with 400.
	s, h := openSelfHostedGovTestServer(t, false)
	adminCode := protocol.Token()
	if err := s.Bootstrap("Acme Corp", "Admin", adminCode, 10_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, adminCSRF := loginPortal(t, h.URL, adminCode)
	portalJSON(t, adminClient, h.URL, adminCSRF, "PATCH", "/api/v1/tenant/notifications", map[string]any{
		"webhook_provider": "generic",
		"webhook_url":      "http://169.254.169.254/latest/meta-data/",
	}, 400, nil)
}

func TestEditionCapabilitiesAuthMeAndPlatformGate(t *testing.T) {
	dir := t.TempDir()
	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{
		PublicURL:   h.URL,
		GatewayURL:  h.URL,
		DataDir:     filepath.Join(dir, "data"),
		Mode:        "all",
		Edition:     "community",
		BrandName:   "Open AI Hub",
		BillingMode: "metering_only",
		Currency:    "USD",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	adminCode := "CommunityAdmin2026!"
	if err := s.Bootstrap("Open AI Hub", "Admin", adminCode, 0); err != nil {
		t.Fatal(err)
	}

	// Verify /api/v1/auth-options & /auth/config expose edition metadata and capabilities.
	for _, ep := range []string{"/auth/config", "/api/v1/auth-options"} {
		resp, err := http.Get(h.URL + ep)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s failed: %v %v", ep, resp, err)
		}
		var payload struct {
			Edition      string               `json:"edition"`
			BrandName    string               `json:"brand_name"`
			BillingMode  string               `json:"billing_mode"`
			Currency     string               `json:"currency"`
			SelfHosted   bool                 `json:"self_hosted"`
			Capabilities edition.Capabilities `json:"capabilities"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			resp.Body.Close()
			t.Fatal(err)
		}
		resp.Body.Close()
		if payload.Edition != "community" || payload.BrandName != "Open AI Hub" ||
			payload.BillingMode != "metering_only" || payload.Currency != "USD" ||
			!payload.SelfHosted || payload.Capabilities.EnablePlatformAPI || !payload.Capabilities.SingleTenant {
			t.Fatalf("unexpected %s payload: %+v", ep, payload)
		}
	}

	// Verify /api/v1/me exposes edition, brand_name, billing_mode, currency, capabilities.
	adminClient, adminCSRF := loginPortal(t, h.URL, adminCode)
	var me struct {
		Edition      string               `json:"edition"`
		BrandName    string               `json:"brand_name"`
		BillingMode  string               `json:"billing_mode"`
		Currency     string               `json:"currency"`
		Capabilities edition.Capabilities `json:"capabilities"`
	}
	portalJSON(t, adminClient, h.URL, adminCSRF, "GET", "/api/v1/me", nil, 200, &me)
	if me.Edition != "community" || me.BrandName != "Open AI Hub" || me.BillingMode != "metering_only" || me.Currency != "USD" || me.Capabilities.EnablePlatformAPI {
		t.Fatalf("unexpected /api/v1/me edition fields: %+v", me)
	}

	// Community edition must gate /api/v1/platform/* routes (404, not mounted).
	for _, path := range []string{"/api/v1/platform/tenants", "/api/v1/platform/releases", "/api/v1/platform/prices"} {
		resp, err := adminClient.Get(h.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected community edition to gate %s with 404, got %d", path, resp.StatusCode)
		}
	}
}

func TestDeclarativeBootstrapChannelsYAMLAndIdempotency(t *testing.T) {
	s, _ := openSelfHostedGovTestServer(t, false)
	if err := s.Bootstrap("Acme Corp", "Admin", "AdminPass2026!", 10_000_000); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TEST_BOOTSTRAP_API_KEY", "sk-test-env-key-123456")
	yamlPath := filepath.Join(t.TempDir(), "channels.yaml")
	yamlContent := `channels:
  - public_name: gpt-4.1
    display_name: OpenAI GPT-4.1
    provider_type: openai
    protocol: both
    base_url: https://api.openai.com/v1
    model: gpt-4.1
    api_key_env: TEST_BOOTSTRAP_API_KEY
    input_price: "14.50"
    output_price: "58.00"
  - public_name: local-qwen
    display_name: Local Ollama Qwen
    provider_type: ollama
    protocol: chat_completions
    base_url: http://127.0.0.1:11434/v1
    model: qwen3:32b
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0600); err != nil {
		t.Fatal(err)
	}

	parsed, err := ReadBootstrapChannels(yamlPath)
	if err != nil {
		t.Fatalf("ReadBootstrapChannels failed: %v", err)
	}
	if len(parsed) != 2 || parsed[0].APIKey != "sk-test-env-key-123456" {
		t.Fatalf("unexpected parsed channels: %+v", parsed)
	}

	added1, err := s.SyncBootstrapChannels(context.Background(), parsed)
	if err != nil || added1 != 2 {
		t.Fatalf("first SyncBootstrapChannels = (%d, %v), want (2, nil)", added1, err)
	}
	// Running a second time must be idempotent (0 newly inserted).
	added2, err := s.SyncBootstrapChannels(context.Background(), parsed)
	if err != nil || added2 != 0 {
		t.Fatalf("second SyncBootstrapChannels = (%d, %v), want (0, nil)", added2, err)
	}
}
