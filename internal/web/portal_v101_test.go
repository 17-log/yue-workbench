package web

import (
	"strings"
	"testing"
)

func TestPortalViewAndHelperContracts(t *testing.T) {
	for file, anchors := range map[string][]string{
		"i18n.js": {"yue.viewMode", "isTech", "getViewMode", "setViewMode", "humanServerText(err.message)", "打开本地助手后自动同步",
			"SKILL_LOCAL_CONFLICT", "PAIR_INVALID", "PAIR_CONNECT_FAILED", "BRIDGE_ORIGIN_FORBIDDEN"},
		"app.js":        {"toggle-view-mode", "dismiss-toast", "pair-helper", "/bridge/pair", "copy-member-reminder"},
		"style.css":     {"tech-only", "simple-only", "has-toast"},
		"usage.js":      {"/api/v1/tenant/skills/roi?days=30", "技能真实使用排行"},
		"portal-biz.js": {"复制分享链接", "复制提醒", "今天还差", "local_connectors", "installed_skills", "sync_errors", "stripSkillMarker", "/bridge/install-nonce"},
		"ops.js":        {"查看原始返回"},
		"playground.js": {"isTech()"},
		"index.html":    {"notice"},
		"charts.js":     nil,
	} {
		raw, err := content.ReadFile("assets/" + file)
		if err != nil {
			t.Fatal(err)
		}
		for _, anchor := range anchors {
			if !strings.Contains(string(raw), anchor) {
				t.Errorf("%s missing %q", file, anchor)
			}
		}
		for _, old := range []string{"0.95.0", "待验证", "Unverified", `type="month"`, `"Available models", " skills"`} {
			if strings.Contains(string(raw), old) {
				t.Errorf("%s contains obsolete text %q", file, old)
			}
		}
	}
}
