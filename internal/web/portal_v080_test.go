package web

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedPortalAssetsAndStrictCSPCompliance(t *testing.T) {
	handler := Handler(Downloads{})
	routes := []string{
		"/",
		"/style.css",
		"/mark.svg",
		"/i18n.js",
		"/charts.js",
		"/ops.js",
		"/usage.js",
		"/portal-biz.js",
		"/playground.js",
		"/app.js",
	}
	for _, route := range routes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, route, nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d, want 200", route, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("GET %s returned empty body", route)
		}
	}

	inlineHandlerRe := regexp.MustCompile(`(?i)\bon(click|change|submit|input|keydown|keyup|load|error|focus|blur)\s*=`)
	inlineStyleRe := regexp.MustCompile(`(?i)\bstyle\s*=\s*["']`)
	stylePropertyRe := regexp.MustCompile(`\bstyle\s*\.\s*[a-zA-Z]`)

	sub, err := fs.Sub(content, "assets")
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.WalkDir(sub, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".js") {
			return err
		}
		raw, err := fs.ReadFile(sub, path)
		if err != nil {
			return err
		}
		if match := stylePropertyRe.Find(raw); match != nil {
			t.Errorf("%s contains CSP-forbidden DOM style access: %q", path, match)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var combinedJS strings.Builder
	var allText strings.Builder
	assetFiles := []string{
		"index.html",
		"style.css",
		"i18n.js",
		"charts.js",
		"ops.js",
		"usage.js",
		"portal-biz.js",
		"playground.js",
		"app.js",
	}
	for _, name := range assetFiles {
		raw, err := fs.ReadFile(sub, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(raw)
		allText.WriteString(text)
		allText.WriteByte('\n')
		if name != "style.css" {
			if loc := inlineHandlerRe.FindString(text); loc != "" {
				t.Fatalf("%s contains CSP-forbidden inline event attribute: %q", name, loc)
			}
			if loc := inlineStyleRe.FindString(text); loc != "" {
				t.Fatalf("%s contains CSP-forbidden inline style attribute: %q", name, loc)
			}
		}
		if strings.HasSuffix(name, ".js") {
			combinedJS.WriteString(text)
			combinedJS.WriteByte('\n')
		}
		if name == "index.html" && (strings.Contains(text, "http://") || strings.Contains(text, "https://")) {
			t.Fatalf("index.html must not depend on external CDN URLs: %s", text)
		}
	}

	allJS := combinedJS.String()
	combinedAll := allText.String()
	requiredAnchors := []string{
		// Role-aware 4+5 navigation & i18n
		"EMPLOYEE_PAGES",
		"ADMIN_PAGES",
		"快速接入",
		"技能中心",
		"在线对话",
		"密钥与用量",
		"运维监控",
		"用量分析",
		"模型渠道",
		"成员与额度",
		"data-theme",
		// 6-client setup + 5 local assistant bundle targets
		"Codex",
		"Claude Code",
		"Cursor",
		"Qwen Code",
		"OpenCode",
		"Cherry Studio",
		"/api/v1/deployment-bundles/",
		"windows-x64",
		"macos-arm64",
		"macos-x64",
		"linux-x64",
		"linux-arm64",
		// CSP-safe HiDPI Canvas charts
		"renderDonutChart",
		"renderDualAxisTrendChart",
		"renderUptimeStrip",
		// Wave 1 & Wave 2 backend API contracts
		"/api/v1/me/api-keys",
		"/api/v1/me/client-setup",
		"/api/v1/me/mcp-config",
		"/api/v1/me/budget",
		"/api/v1/me/onboarding-status",
		"/api/v1/me/installed-skills",
		"/api/v1/skills/",
		"/api/v1/skills/quick-publish",
		"/api/v1/tenant/skill-policy",
		"/api/v1/tenant/default-skills/",
		"/readme",
		"bundle.zip",
		"/gateway/v1/chat/completions",
		"/api/v1/usage/analytics",
		"/api/v1/tenant/usage/analytics",
		"/api/v1/ops/channels/status",
		"/api/v1/ops/events",
		"/reset-cooldown",
		"/drain",
		"/api/v1/tenant/model-providers",
		"/sync-models",
		"/api/v1/tenant/wallet/self-hosted-credit",
		"/api/v1/tenant/budget/reallocate",
		"/api/v1/tenant/billing-reviews/release-all",
		"/api/v1/tenant/model-channels/catalog",
		"/api/v1/tenant/model-channels/probe",
		"/api/v1/tenant/model-channels/discover",
		"/api/v1/tenant/model-channels/batch",
		"/api/v1/tenant/members/import-template.csv",
		"/api/v1/tenant/members/invitations-export.csv",
		"/api/v1/tenant/notifications",
		"/api/v1/tenant/notifications/test",
		"/api/v1/client/connector-status",
		"127.0.0.1:18789",
		"/bridge/install-skill",
		"env_keys",
		"playground",
		// Wave B billing, delegated administration and skill installation.
		"/api/v1/tenant/usage/export.csv",
		"/api/v1/tenant/guardrails",
		"/api/v1/tenant/onboarding-status",
		"/api/v1/skills/import-git",
		"/api/v1/ops/metrics",
		"X-YUE-Bridge-Nonce",
		"bridge_nonce",
		"BRIDGE_NONCE_INVALID",
		"SKILL_SIGNATURE_INVALID",
		"yue://install-skill",
		"yue-skill-install-targets",
		"dept_admin",
		"fork_from_skill_id",
		"fx_cny_per_usd",
		"monthly_spent_micro",
		"monthly_usage_pct",
		"monthly_requests",
		"monthly_tokens",
		"member-quota-pool-strip",
		"failover_to_name",
		"failover_attempts",
		"allow_proxy_failover",
		"cli_tools",
		"mcp_connectors",
		"risk_findings",
		"request-budget",
		"can_request_budget",
	}
	for _, anchor := range requiredAnchors {
		if !strings.Contains(allJS, anchor) && !strings.Contains(combinedAll, anchor) {
			t.Fatalf("web portal assets are missing required contract integration %q", anchor)
		}
	}

	// Ensure ZERO legacy MDM concepts remain anywhere in embedded web assets
	forbiddenLegacyMDM := []string{
		"我的发布",
		"我的设备",
		"诊断与任务",
		"部署漏斗",
		"发布审批",
		"灰度发布",
		"支持工单",
		"已绑定办公设备",
		"设备离线",
		"设备在线",
		"部署 Codex",
		"启动 Codex",
		"提交任务",
		"会议样例",
		"资料摘要样例",
		"桌面见证",
		"设备授权码",
		"高级终端灰度管控",
	}
	for _, term := range forbiddenLegacyMDM {
		if strings.Contains(combinedAll, term) {
			t.Fatalf("web portal assets still contain forbidden legacy MDM term %q", term)
		}
	}
}

func TestPreviewDownloadsSupportOptionalLinuxBundles(t *testing.T) {
	dir := t.TempDir()
	linuxArchive := "YUE-Workbench-Linux-x64.tar.gz"
	payload := "linux-agent-binary-archive"
	if err := os.WriteFile(filepath.Join(dir, linuxArchive), []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDownloads(dir, true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !d.HasInstaller(linuxArchive) {
		t.Fatalf("expected preview Downloads to recognize %s", linuxArchive)
	}
	gotBytes, err := d.ReadInstaller(linuxArchive)
	if err != nil || string(gotBytes) != payload {
		t.Fatalf("ReadInstaller(%s) = %q, %v", linuxArchive, string(gotBytes), err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/downloads/"+linuxArchive, nil)
	Handler(d).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != payload {
		t.Fatalf("GET /downloads/%s = %d %q", linuxArchive, rec.Code, rec.Body.String())
	}
}
