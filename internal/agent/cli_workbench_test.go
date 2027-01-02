package agent

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupResumeOnlyWritesAfterApproval(t *testing.T) {
	t.Setenv("YUE_AGENT_NO_BROWSER", "1")
	t.Setenv("YUE_NO_META_SKILL", "")
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	polls, requests := 0, 0
	f := newCLIHandlerFixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/api/v1/client/device-login":
			fmt.Fprintf(w, `{"authorization_id":"abc-1","device_code":"device","user_code":"ABCD1234","verification_url":%q,"interval":1,"expires_in":600}`, waveOrigin+"/?authorize=abc-1")
		case "/api/v1/client/device-login/token":
			polls++
			if polls == 1 {
				fmt.Fprint(w, `{"status":"pending","retry_after":3}`)
				return
			}
			fmt.Fprintf(w, `{"status":"approved","api_key":%q}`, cliKey)
		case "/api/v1/client/bootstrap":
			fmt.Fprint(w, `{"user":{"username":"member"},"tenant":{"name":"team"}}`)
		case "/api/v1/client/skills/search":
			fmt.Fprint(w, `{"ok":true,"total":1,"items":[{"slug":"weekly","display_name":"周报"}]}`)
		default:
			t.Fatal(r.URL)
		}
	})
	file := filepath.Join(f.home, ".cursor", "skills", metaSkillSlug, "SKILL.md")
	before := f.json(t, 0, "setup", "--target", "cursor", "--portal", waveOrigin, "--dry-run", "--json")
	if requests != 0 || before["status"] != "preview" || before["applied"] != false || !fileMissing(file) {
		t.Fatal(before)
	}
	if got := f.json(t, 0, "find", "周报", "--local", "--json"); got["total"] != float64(1) || requests != 0 {
		t.Fatal(got)
	}
	got := f.json(t, 0, "setup", "--portal", waveOrigin, "--target", "cursor", "--apply", "--json")
	if got["status"] != "pending" || got["applied"] != false || got["device_code"] != nil || !fileMissing(file) {
		t.Fatal(got)
	}
	cmd := strings.Fields(fieldText(got, "next_command"))[1:]
	if got = f.json(t, 0, append(cmd, "--once")...); got["status"] != "pending" || !fileMissing(file) {
		t.Fatal(got)
	}
	if got = f.json(t, 0, cmd...); got["status"] != "configured" || got["applied"] != true || fileMissing(file) {
		t.Fatal(got)
	}
	if !fileMissing(filepath.Join(f.home, ".cursor", "mcp.json")) {
		t.Fatal("setup wrote MCP settings")
	}
	if got = f.json(t, 0, "setup", "--target", "cursor", "--apply", "--compact"); got["targets"].([]any)[0].(cliObject)["changed"] != false {
		t.Fatal(got)
	}
	if got = f.json(t, 3, "setup", "--target", "codex", "--portal", "https://other.invalid", "--apply", "--json"); got["code"] != "PORTAL_CONFLICT" {
		t.Fatal(got)
	}
	if got = f.json(t, 0, "find", "周报", "--compact"); got["total"] != float64(2) || got["team_status"] != "ok" {
		t.Fatal(got)
	}
}

func TestSyncOfflinePreviewAndStrictSkillFailure(t *testing.T) {
	f := newCLIFixture(t)
	path := filepath.Join(f.home, ".codex", "config.toml")
	if got := f.json(t, 0, "sync", "--clients", "codex", "--dry-run", "--json"); got["applied"] != false || got["network"] != false || !fileMissing(path) {
		t.Fatal(got)
	}
	f.broken = true
	got := f.json(t, 3, "sync", "--clients", "codex", "--strict", "--compact")
	if got["partial"] != true || got["clients"].([]any)[0].(cliObject)["skill_sync_status"] != "partial" {
		t.Fatal(got)
	}
}

func TestDryRunCannotBeSwallowedByMissingValue(t *testing.T) {
	f := newCLIFixture(t)
	for _, args := range [][]string{
		{"sync", "--clients", "codex", "--model", "--dry-run"},
		{"run", "weekly-report", "--input", "--dry-run"},
		{"--portal", "-dry-run", "setup", "--apply", "--target", "cursor"},
	} {
		got := f.json(t, 1, append(args, "--json")...)
		if !strings.Contains(fieldText(got, "error"), "未能解析 --dry-run") {
			t.Fatal(got)
		}
	}
}
