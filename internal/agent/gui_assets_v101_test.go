package agent

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestDesktopHelperV101Assets(t *testing.T) {
	handler := (&LocalGUI{}).Handler()
	asset := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", path, rec.Code)
		}
		return rec.Body.String()
	}

	js, css, html := asset("/gui.js"), asset("/gui.css"), asset("/")
	for _, anchor := range []string{
		"toggle-view-mode", "/api/prefs", "/api/direct/pair/start",
		"/api/skills/resolve-conflict", "/api/skills/fork-local", "/api/office-cli/setup",
		"其他登录方式", "团队同步版", "改一份自己的", "复制分享链接", "怎么办：", "自动检查",
		"https://chatgpt.com/codex", "#skills?install=",
	} {
		if !strings.Contains(js, anchor) {
			t.Errorf("gui.js missing %q", anchor)
		}
	}
	if strings.Contains(js, "0.95.0") {
		t.Error("gui.js contains an obsolete fallback version")
	}
	for _, selector := range []string{`[data-view-mode="simple"] .tech-only`, `[data-view-mode="tech"] .simple-only`} {
		rule := regexp.MustCompile(regexp.QuoteMeta(selector) + `\s*\{\s*display:\s*none\s*!important`)
		if !rule.MatchString(css) {
			t.Errorf("gui.css missing visibility rule for %s", selector)
		}
	}
	inline := regexp.MustCompile(`(?i)\bstyle\s*=\s*["']|\son[a-z]+\s*=`)
	for path, content := range map[string]string{"gui.js": js, "index.html": html} {
		if match := inline.FindString(content); match != "" {
			t.Errorf("%s contains inline attribute %q", path, match)
		}
	}
}
