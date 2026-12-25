package management

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const expectedPortalCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' http://127.0.0.1:18789 http://localhost:18789; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func TestWave2PortalStaticAssetsAndStrictBridgeCSP(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir()})
	handler := s.Handler()

	directAssets := []struct {
		path        string
		contentType string
	}{
		{"/", "text/html"},
		{"/style.css", "text/css"},
		{"/mark.svg", "image/svg+xml"},
		{"/i18n.js", "javascript"},
		{"/charts.js", "javascript"},
		{"/ops.js", "javascript"},
		{"/usage.js", "javascript"},
		{"/portal-biz.js", "javascript"},
		{"/playground.js", "javascript"},
		{"/app.js", "javascript"},
	}

	var indexHTML string
	for _, tc := range directAssets {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d, want 200", tc.path, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("GET %s returned empty body", tc.path)
		}
		if ct := strings.ToLower(rec.Header().Get("Content-Type")); !strings.Contains(ct, tc.contentType) {
			t.Fatalf("GET %s Content-Type = %q, want substring %q", tc.path, ct, tc.contentType)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp != expectedPortalCSP {
			t.Fatalf("GET %s Content-Security-Policy = %q, want %q", tc.path, csp, expectedPortalCSP)
		}
		if strings.Contains(rec.Header().Get("Content-Security-Policy"), "unsafe-") {
			t.Fatalf("GET %s CSP must remain strict without unsafe directives: %q", tc.path, rec.Header().Get("Content-Security-Policy"))
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing nosniff header", tc.path)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("GET %s missing X-Frame-Options: DENY", tc.path)
		}
		if tc.path == "/" {
			indexHTML = rec.Body.String()
		}
	}

	for _, ref := range []string{
		`href="/mark.svg"`,
		`href="/style.css"`,
		`src="/i18n.js"`,
		`src="/charts.js"`,
		`src="/ops.js"`,
		`src="/usage.js"`,
		`src="/portal-biz.js"`,
		`src="/playground.js"`,
		`src="/app.js"`,
	} {
		if !strings.Contains(indexHTML, ref) {
			t.Fatalf("GET / HTML missing asset reference %s", ref)
		}
	}

	// Verify /index.html over real HTTP server resolves to 200 OK with strict CSP.
	ts := httptest.NewServer(handler)
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/index.html")
	if err != nil {
		t.Fatalf("GET /index.html: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /index.html body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("GET /index.html status=%d len=%d, want 200 non-empty", resp.StatusCode, len(body))
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != expectedPortalCSP {
		t.Fatalf("GET /index.html Content-Security-Policy = %q, want %q", csp, expectedPortalCSP)
	}

	// Unknown static routes must return 404 while preserving strict CSP.
	rec404 := httptest.NewRecorder()
	handler.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/nonexistent-wave2.js", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("GET /nonexistent-wave2.js returned %d, want 404", rec404.Code)
	}
	if csp := rec404.Header().Get("Content-Security-Policy"); csp != expectedPortalCSP {
		t.Fatalf("GET /nonexistent-wave2.js Content-Security-Policy = %q, want %q", csp, expectedPortalCSP)
	}
}
