package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestReadOnlyWhileAgentBusy(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	appData := filepath.Join(home, "AppData", "Roaming")
	localAppData := filepath.Join(home, "AppData", "Local")
	for _, d := range []string{appData, localAppData} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", appData)
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	dir := filepath.Join(home, "state")
	first, err := OpenReadOnly(dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("read created the state directory")
	}
	writer, err := Open(dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.State.DefaultModel = "saved"
	if err := writer.save(); err != nil {
		t.Fatal(err)
	}
	model := "cached"
	handler := handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if model == "" {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(DirectBootstrapData{DefaultModel: model})
	})}
	writer.Client.Transport = handler
	if _, err := writer.DirectConnectWithKey(ctx, "https://ai.example.com", false, "yue_sk_readonly_test"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(writer.directSessionFile())
	if err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReadOnly(dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if reader.lock != nil || reader.State.DefaultModel != "saved" {
		t.Fatal("read-only state mismatch")
	}
	reader.Client.Transport = handler
	model = "live"
	if got, err := reader.DirectBootstrapReadOnly(ctx); err != nil || got.DefaultModel != "live" {
		t.Fatal(got, err)
	}
	model = ""
	if got, err := reader.DirectBootstrapReadOnly(ctx); err != nil || got.DefaultModel != "cached" {
		t.Fatal(got, err)
	}
	after, err := os.ReadFile(writer.directSessionFile())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("read-only bootstrap wrote to disk")
	}
	if _, err := reader.InspectMultiClient(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ScanLocalSkills(); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Diagnostics(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestYUEURIAndRunningGUI(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	for _, bad := range []string{"https://open", "yue://open?tab=admin", "yue://install-skill", "yue://other", "yue://user@open", "yue://install-skill?slug=../bad", "yue://install-skill?slug=x&targets=../bad"} {
		if _, err := ParseYUEURI(bad); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	for _, tab := range []string{"clients", "diag", "skills"} {
		if link, err := ParseYUEURI("YUE://OPEN?tab=" + tab); err != nil || link.Tab != tab || link.Action != "open" {
			t.Fatal(link, err)
		}
	}
	const install = "yue://install-skill?slug=daily&version_id=v1&targets=cursor%2Ccodex,gemini-cli"
	parsed, err := ParseYUEURI(install)
	if err != nil || parsed.VersionID != "v1" || parsed.Slug != "daily" || parsed.Tab != "skills" || !slices.Equal(parsed.Targets, []string{"cursor", "codex", "gemini_cli"}) {
		t.Fatal(parsed, err)
	}
	s := GUIState{PID: os.Getpid(), Origin: "http://127.0.0.1:18181", Token: protocol.Token(), StartedAt: protocol.Now(), BridgeURL: "http://127.0.0.1:18789"}
	s.URL = s.launchURL("")
	stateFile := filepath.Join(dir, guiStateFilename)
	if err := writeJSON(stateFile, s); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(stateFile); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatalf("state file permissions: %v %v", info, err)
	}
	var pings, installs int
	previous := localGUIClient
	defer func() { localGUIClient = previous }()
	localGUIClient = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-YUE-GUI-Token") != s.Token {
			w.WriteHeader(401)
			return
		}
		if r.URL.Host != "127.0.0.1:18181" {
			t.Fatal("sent GUI token to wrong host")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/state":
			pings++
		case "POST /api/direct/skills/install":
			installs++
			var in struct {
				SkillID string   `json:"skill_id"`
				Targets []string `json:"targets"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.SkillID != "v1" || !slices.Equal(in.Targets, parsed.Targets) || r.Header.Get("Content-Type") != "application/json" {
				t.Fatalf("bad install request: %+v", in)
			}
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})}}
	live, ok := CheckRunningGUI(ctx, dir)
	if !ok || live.URL != s.URL {
		t.Fatal("did not detect matching GUI")
	}
	u, err := url.Parse(live.launchURL(parsed.Tab))
	if err != nil || u.Query().Get("token") != s.Token || u.Query().Get("tab") != "skills" {
		t.Fatal("bad GUI launch URL")
	}
	for _, link := range []string{"yue://open?tab=diag", install} {
		var out bytes.Buffer
		if err := HandleYUEURI(ctx, dir, link, true, false, &out); err != nil || strings.Contains(out.String(), s.Token) {
			t.Fatalf("forward failed: %v", err)
		}
	}
	if pings != 3 || installs != 1 {
		t.Fatalf("requests %d %d", pings, installs)
	}
	removeGUIState(stateFile, "different")
	if _, err := os.Stat(stateFile); err != nil {
		t.Fatal("removed newer state")
	}
	for _, origin := range []string{"https://evil.com", "http://localhost.evil.com:18181", "http://127.0.0.1:18181/redirect", "http://evil@127.0.0.1:18181", "file:///", "http://127.0.0.1:18181"} {
		bad := s
		bad.Origin = origin
		if origin == s.Origin {
			bad.Token = "wrong"
		}
		if err := writeJSON(stateFile, bad); err != nil {
			t.Fatal(err)
		}
		if _, ok := CheckRunningGUI(ctx, dir); ok {
			t.Fatalf("accepted bad state for %s", origin)
		}
	}
}

func TestInstallURIWithoutRunningGUI(t *testing.T) {
	ctx := context.Background()
	a, home := newDirectTestAgent(t)
	archive := makeTestZip(t, []zipTestEntry{{Name: "SKILL.md", Body: []byte("# Meeting notes")}})
	const key = "yue_sk_install_uri_test"
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Fatal("missing API key")
		}
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_, _ = io.WriteString(w, "{}")
		case "/api/v1/client/skills":
			_, _ = io.WriteString(w, `{"skills":[{"id":"v1","slug":"meeting-notes","version":"1.0.0"}]}`)
		case "/api/v1/client/skills/v1/bundle.zip":
			_, _ = w.Write(archive)
		case "/api/v1/client/skills/activity":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatal(r.URL.Path)
		}
	})}
	if _, err := a.DirectConnectWithKey(ctx, "https://ai.example.org", false, key); err != nil {
		t.Fatal(err)
	}
	previous := makeAgentHTTPClient
	makeAgentHTTPClient = func() *http.Client { return a.Client }
	defer func() { makeAgentHTTPClient = previous }()
	var out bytes.Buffer
	err := HandleYUEURI(ctx, a.Dir, "yue://install-skill?slug=meeting-notes&version_id=v1&targets=cursor", true, false, &out)
	if err != nil || strings.Contains(out.String(), key) {
		t.Fatal("URI installation failed or exposed a key", err)
	}
	if data, err := os.ReadFile(filepath.Join(home, ".cursor", "skills", "meeting-notes", "SKILL.md")); err != nil || string(data) != "# Meeting notes" {
		t.Fatal("URI did not install to requested target", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "skills", "meeting-notes")); !os.IsNotExist(err) {
		t.Fatal("URI installed to unrequested target")
	}
}

// Exercise an actual private listener and the writer lock together.
func TestLiveGUISingleInstanceAndShutdown(t *testing.T) {
	t.Setenv(bridgePortEnvVar, "0")
	home := t.TempDir()
	appData := filepath.Join(home, "AppData", "Roaming")
	localAppData := filepath.Join(home, "AppData", "Local")
	for _, d := range []string{appData, localAppData} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", appData)
	t.Setenv("LOCALAPPDATA", localAppData)
	dir := filepath.Join(home, "state")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- HandleYUEURI(ctx, dir, "yue://open?tab=diag", true, false, io.Discard) }()
	var live *GUIState
	for live == nil {
		select {
		case err := <-done:
			t.Fatalf("GUI stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal("GUI did not start")
		case <-time.After(20 * time.Millisecond):
			live, _ = CheckRunningGUI(ctx, dir)
		}
	}
	var onDisk GUIState
	if err := readJSON(filepath.Join(dir, guiStateFilename), &onDisk); err != nil || !strings.Contains(onDisk.URL, "&tab=diag") || onDisk.Token != live.Token {
		t.Fatal("missing live state", err)
	}
	if err := HandleYUEURI(ctx, dir, "YUE://open?tab=skills", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	resp, err := live.request(ctx, "POST", "/api/quit", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, guiStateFilename)); !os.IsNotExist(err) {
		t.Fatal("stale GUI state")
	}
}
