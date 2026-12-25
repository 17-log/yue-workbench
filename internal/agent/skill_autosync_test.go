package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const waveKey = "yue_sk_local_test_never_expose"
const waveOrigin = "https://work.example.org"

type waveCatalog struct {
	version                   syncatomic.Int32
	bundles, lists, unchanged syncatomic.Int32
	broken, failCatalog       syncatomic.Bool
	archives                  map[int32][]byte
}

func newWaveCatalog(t *testing.T) (*Agent, *waveCatalog) {
	t.Helper()
	t.Setenv("YUE_AGENT_NO_BROWSER", "1")
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	a, _ := newDirectTestAgent(t)
	c := &waveCatalog{archives: map[int32][]byte{}}
	for v := int32(1); v <= 3; v++ {
		md := fmt.Sprintf("---\nname: weekly\ndescription: 整理周报\n---\n<!-- yue:skill=weekly@%d -->\n# 内容 %d\n   <!--yue:skill=weekly@1-->\n", v, v)
		c.archives[v] = makeTestZip(t, []zipTestEntry{{Name: "SKILL.md", Body: []byte(md)}, {Name: "docs/example.txt", Body: []byte("sample")}})
	}
	c.version.Store(1)
	a.Client.Transport = handlerTransport{c}
	return a, c
}

func (c *waveCatalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v := c.version.Load()
	if r.Header.Get("Authorization") != "Bearer "+waveKey {
		http.Error(w, r.Header.Get("Authorization"), 401)
		return
	}
	switch r.URL.Path {
	case "/api/v1/client/bootstrap":
		fmt.Fprint(w, `{"user":{"display_name":"小李"},"tenant":{"name":"华东"},"default_model":"demo","models":[{"id":"demo","healthy":true}]}`)
	case "/api/v1/client/skills":
		c.lists.Add(1)
		if c.failCatalog.Load() {
			http.Error(w, "failed", 500)
			return
		}
		tag := fmt.Sprintf(`W/"ys1-%d"`, v)
		w.Header().Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			c.unchanged.Add(1)
			w.WriteHeader(304)
			return
		}
		skills := []DirectRemoteSkill{}
		if v > 0 {
			skills = append(skills, DirectRemoteSkill{ID: "weekly", Slug: "weekly", Name: "周报", Version: fmt.Sprint(v), IsDefault: true, SHA256: protocol.SHA(c.archives[v])})
		}
		if c.broken.Load() {
			skills = append(skills, DirectRemoteSkill{ID: "broken", Slug: "broken", Name: "坏包", Version: "1", IsDefault: true, SHA256: "bad"})
		}
		_ = json.NewEncoder(w).Encode(skillCatalog{Skills: skills})
	case "/api/v1/client/skills/weekly/bundle.zip", "/api/v1/client/skills/broken/bundle.zip":
		c.bundles.Add(1)
		_, _ = w.Write(c.archives[v])
	case "/api/v1/client/skills/activity":
		w.WriteHeader(204)
	default:
		w.WriteHeader(404)
	}
}

func waveLogin(t *testing.T, a *Agent, portal string) {
	t.Helper()
	if _, err := a.DirectConnectWithKey(t.Context(), portal, false, waveKey); err != nil {
		t.Fatal(err)
	}
}
func waveSync(t *testing.T, a *Agent) DirectSkillSyncSummary {
	t.Helper()
	s, err := a.DirectSyncAllSkills(t.Context(), []string{"codex"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func waveDir(a *Agent) string { return filepath.Join(codexSkillsDir(a.HomeDir), "weekly") }
func waveRead(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func waveGUI(t *testing.T, a *Agent, method, path, body string, status int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-YUE-GUI-Token", "private")
	rec := httptest.NewRecorder()
	(&LocalGUI{agent: a, token: "private"}).Handler().ServeHTTP(rec, req)
	var result map[string]any
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
		t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	return result
}

func TestSkillSyncOnlyStagesNewCompanyContent(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	if s := waveSync(t, a); s.Installed != 1 {
		t.Fatal(s)
	}
	file := filepath.Join(waveDir(a), "docs", "example.txt")
	writeTestFile(t, file, []byte("我的修改"))
	staged := a.stagedSkill("codex", "weekly")
	before := c.bundles.Load()
	if s := waveSync(t, a); s.Failed != 0 || len(s.Conflicts) != 0 || c.bundles.Load() != before || waveRead(t, file) != "我的修改" {
		t.Fatal(s, c.bundles.Load())
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("unexpected stage for unchanged version: %v", err)
	}
	if local := a.DirectListLocalInstalledSkills(); len(local) != 1 || !local[0].LocalModified || local[0].UpdateConflict {
		t.Fatal(local)
	}
	ping := waveBridge(t, NewLocalBridge(a, nil), "GET", "/bridge/ping", waveOrigin, "", "", 200)
	if skills := ping["installed_skills"].([]any); len(skills) != 1 || skills[0].(map[string]any)["local_modified"] != true {
		t.Fatal(skills)
	}

	c.version.Store(2)
	first := waveSync(t, a)
	if len(first.Conflicts) != 1 || first.Conflicts[0].StagedVersion != "2" || first.Conflicts[0].StagedAt == "" ||
		c.bundles.Load() != before+1 || !strings.Contains(waveRead(t, filepath.Join(staged, "SKILL.md")), "内容 2") {
		t.Fatal(first, c.bundles.Load())
	}
	again := waveSync(t, a)
	live, _ := readLocalSkillMeta(waveDir(a))
	if len(again.Conflicts) != 1 || again.Conflicts[0] != first.Conflicts[0] || a.autoSync.result != "partial" ||
		live == nil || live.StagedAt != first.Conflicts[0].StagedAt || c.bundles.Load() != before+1 || waveRead(t, file) != "我的修改" {
		t.Fatal(again, live, c.bundles.Load())
	}

	// A republished bundle with the same version but a different digest must replace the stage.
	c.archives[2] = c.archives[3]
	if s := waveSync(t, a); len(s.Conflicts) != 1 || c.bundles.Load() != before+2 || !strings.Contains(waveRead(t, filepath.Join(staged, "SKILL.md")), "内容 3") {
		t.Fatal(s, c.bundles.Load())
	}
}

func TestSkillSyncProtectsLocalChanges(t *testing.T) {
	for _, kind := range []string{"changed", "added", "deleted", "install"} {
		t.Run(kind, func(t *testing.T) {
			a, c := newWaveCatalog(t)
			waveLogin(t, a, waveOrigin)
			if s := waveSync(t, a); s.Installed != 1 {
				t.Fatal(s)
			}
			dir := waveDir(a)
			meta, _ := readLocalSkillMeta(dir)
			if meta == nil || len(meta.FileHashes) != 3 || meta.FileHashes["docs/example.txt"] != protocol.SHA([]byte("sample")) {
				t.Fatal(meta)
			}
			for _, file := range []string{".DS_Store", "docs/Thumbs.db"} {
				writeTestFile(t, filepath.Join(dir, file), []byte("ignored"))
			}
			if skillDirModified(dir, *meta) {
				t.Fatal("excluded file treated as an edit")
			}
			file := filepath.Join(dir, "docs", "example.txt")
			switch kind {
			case "added":
				file = filepath.Join(dir, "extra.md")
				writeTestFile(t, file, []byte("我的修改"))
			case "deleted":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			default:
				writeTestFile(t, file, []byte("我的修改"))
			}
			c.version.Store(2)
			if kind == "install" {
				res, err := a.DirectInstallSkill(t.Context(), "weekly", []string{"codex"})
				if err != nil || len(res.Conflicts) != 1 || len(res.Targets) != 0 {
					t.Fatal(res, err)
				}
			} else if s := waveSync(t, a); len(s.Conflicts) != 1 || s.Conflicts[0].Reason != "local_modified" || s.Updated != 0 {
				t.Fatal(s)
			}
			if kind == "deleted" {
				if _, err := os.Stat(file); !os.IsNotExist(err) {
					t.Fatal("deleted file recreated")
				}
			} else if waveRead(t, file) != "我的修改" {
				t.Fatal("edit lost")
			}
			list, err := a.DirectListSkills(t.Context())
			if err != nil || len(list) != 1 || list[0].Status != "conflict" || !list[0].TargetStates["codex"].LocalModified {
				t.Fatal(list, err)
			}
			staged, _ := readLocalSkillMeta(a.stagedSkill("codex", "weekly"))
			if staged == nil || staged.Version != "2" || skillDirModified(a.stagedSkill("codex", "weekly"), *staged) {
				t.Fatal(staged)
			}
			c.version.Store(3)
			if s := waveSync(t, a); len(s.Conflicts) != 1 || s.Conflicts[0].StagedVersion != "3" {
				t.Fatal(s)
			}
		})
	}
}

func TestSkillConflictChoices(t *testing.T) {
	for _, action := range []string{"keep_local", "use_company", "fork_local"} {
		for _, revoked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/revoked=%v", action, revoked), func(t *testing.T) {
				a, c := newWaveCatalog(t)
				waveLogin(t, a, waveOrigin)
				waveSync(t, a)
				dir := waveDir(a)
				file := filepath.Join(dir, "SKILL.md")
				original := waveRead(t, file) + "我的备注\n"
				writeTestFile(t, file, []byte(original))
				c.version.Store(2)
				if revoked {
					c.version.Store(0)
				}
				s := waveSync(t, a)
				if len(s.Conflicts) != 1 || (s.Conflicts[0].Reason == "revoked_local_modified") != revoked || s.Pruned != 0 || waveRead(t, file) != original {
					t.Fatal(s)
				}
				path := "/api/skills/resolve-conflict"
				body := fmt.Sprintf(`{"slug":"weekly","action":%q}`, action)
				waveGUI(t, a, "POST", path, `{"slug":"weekly","action":"bad"}`, 400)
				result := waveGUI(t, a, "POST", path, body, 200)
				waveGUI(t, a, "POST", path, body, 404)
				if _, err := os.Stat(a.stagedSkill("codex", "weekly")); !os.IsNotExist(err) {
					t.Fatal("stage survived")
				}
				live, _ := readLocalSkillMeta(dir)
				if action == "keep_local" {
					if waveRead(t, file) != original || revoked && live != nil || !revoked && (live == nil || live.UpdateConflict || live.IgnoredVersion != "2") {
						t.Fatal(live)
					}
					if s := waveSync(t, a); len(s.Conflicts) > 0 || s.Pruned > 0 || waveRead(t, file) != original {
						t.Fatal(s)
					}
					return
				}
				if waveRead(t, filepath.Join(result["backup_path"].(string), "SKILL.md")) != original {
					t.Fatal("backup changed")
				}
				if revoked {
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Fatal("revoked directory survived")
					}
				} else if live == nil || live.Version != "2" || live.UpdateConflict || live.LocalModified || skillDirModified(dir, *live) || !strings.Contains(waveRead(t, file), "内容 2") {
					t.Fatal(live)
				}
				if action == "fork_local" {
					fork := result["fork_path"].(string)
					md := waveRead(t, filepath.Join(fork, "SKILL.md"))
					if result["fork_slug"] != "weekly-mine" || !strings.Contains(md, "name: weekly-mine\n") || strings.Contains(md, "yue:skill") || !strings.Contains(md, "我的备注") || isManagedSkillMarkerDir(fork) {
						t.Fatal(md)
					}
				}
			})
		}
	}
}

func TestSkillForkAndLegacyBackup(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	waveSync(t, a)
	dir := waveDir(a)
	meta, _ := readLocalSkillMeta(dir)
	meta.FileHashes = nil
	if err := writeJSON(filepath.Join(dir, directSkillMetaFile), meta); err != nil {
		t.Fatal(err)
	}
	c.version.Store(2)
	if s := waveSync(t, a); s.Updated != 1 {
		t.Fatal(s)
	}
	backups, _ := filepath.Glob(filepath.Join(a.Dir, "skill-backups", "codex", "weekly-*"))
	if len(backups) != 1 || !strings.Contains(waveRead(t, filepath.Join(backups[0], "SKILL.md")), "内容 1") {
		t.Fatal(backups)
	}
	for _, slug := range []string{"weekly-mine", "weekly-mine-2"} {
		result := waveGUI(t, a, "POST", "/api/skills/fork-local", `{"slug":"weekly","target":"codex"}`, 200)
		fork := result["path"].(string)
		item, ok := inspectLocalSkillDir("codex", fork)
		if !ok || result["slug"] != slug || result["opened"] != false || item.Managed || item.DisplayName != "周报（我的版本）" {
			t.Fatal(result, item)
		}
	}
	path := filepath.Join(filepath.Dir(dir), "weekly-mine", "SKILL.md")
	content := waveRead(t, path)
	c.version.Store(3)
	waveSync(t, a)
	c.version.Store(0)
	if s := waveSync(t, a); s.Pruned != 1 || content != waveRead(t, path) {
		t.Fatal(s)
	}
}

func TestSkillSyncFaultIsolationAndCLIError(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	c.broken.Store(true)
	s := waveSync(t, a)
	if s.Failed != 1 || len(s.Errors) != 1 || s.Errors[0].Slug != "broken" || !guiChinese.MatchString(s.Errors[0].Message) || s.Installed != 1 || s.CLIError() == nil || !isManagedSkillMarkerDir(waveDir(a)) {
		t.Fatal(s)
	}
	c.broken.Store(false)
	if waveSync(t, a).CLIError() != nil {
		t.Fatal("successful sync returned an error")
	}
}

func TestDirectSyncClientsReportsSkillFailures(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	c.broken.Store(true)
	for _, result := range []string{"partial", "error"} {
		c.failCatalog.Store(result == "error")
		statuses, err := a.DirectSyncClients(t.Context(), []string{"codex"}, "demo", false)
		data := map[string]any{}
		a.addSyncState(data, nil)
		if err != nil || len(statuses) != 1 || !strings.Contains(statuses[0].Subtitle, "同步失败") || data["last_sync_result"] != result || len(data["sync_errors"].([]DirectSkillSyncError)) != 1 {
			t.Fatal(err, statuses, data)
		}
	}
}

// Serve real HTTP over net.Pipe, including conditional response handling,
// without opening a host port or depending on external network permissions.
type waveListener struct {
	connections chan net.Conn
	closed      chan struct{}
}

func (l *waveListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18991} }
func (l *waveListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}
func (l *waveListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case c := <-l.connections:
		return c, nil
	}
}
func (l *waveListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-ctx.Done():
		client.Close()
		server.Close()
		return nil, ctx.Err()
	}
}

func TestSkillAutoSyncETagAndState(t *testing.T) {
	a, c := newWaveCatalog(t)
	listener := &waveListener{make(chan net.Conn), make(chan struct{})}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: c}}
	server.Start()
	defer server.Close()
	a.Client = &http.Client{Transport: &http.Transport{DialContext: listener.dial}}
	defer a.Client.CloseIdleConnections()
	waveLogin(t, a, server.URL)
	ctx, cancel := context.WithCancel(t.Context())
	done := a.startSkillAutoSync(ctx, 50*time.Millisecond, 0)
	defer func() { cancel(); <-done }()
	if a.startSkillAutoSync(ctx, 50*time.Millisecond, 0) != done {
		t.Fatal("duplicate scheduler")
	}
	waitWave(t, func() bool { return c.unchanged.Load() >= 1 })
	if c.bundles.Load() != 1 {
		t.Fatal(c.bundles.Load())
	}
	var cache skillCatalogCache
	if err := readJSON(a.catalogFile(), &cache); err != nil || cache.ETag == "" || cache.FetchedAt == "" || len(cache.Skills) != 1 {
		t.Fatal(err, cache)
	}
	if err := os.RemoveAll(waveDir(a)); err != nil {
		t.Fatal(err)
	}
	waitWave(t, func() bool { return c.unchanged.Load() >= 3 })
	if _, err := os.Stat(waveDir(a)); !os.IsNotExist(err) || c.bundles.Load() != 1 {
		t.Fatal("304 performed installation")
	}
	cancel()
	<-done
	state := waveGUI(t, a, "GET", "/api/state", "", 200)
	ping := waveBridge(t, NewLocalBridge(a, nil), "GET", "/bridge/ping", server.URL, "", "", 200)
	for _, data := range []map[string]any{state, ping} {
		at, err := time.Parse(time.RFC3339, data["last_sync_at"].(string))
		if err != nil || data["last_sync_at"] != at.UTC().Format(time.RFC3339) {
			t.Fatalf("expected UTC timestamp at second precision, got %v", data["last_sync_at"])
		}
		if data["last_sync_result"] != "unchanged" || data["last_sync_summary"] != "已是最新" || data["skill_sync_interval_sec"] == nil || len(data["conflicts"].([]any)) != 0 || len(data["sync_errors"].([]any)) != 0 {
			t.Fatal(data)
		}
	}
	if s := waveSync(t, a); s.Installed != 1 || c.bundles.Load() != 2 {
		t.Fatal(s)
	}
}
func waitWave(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSkillForkRejectsLinksAndTamperedStage(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	waveSync(t, a)
	dir := waveDir(a)
	md := filepath.Join(dir, "SKILL.md")
	outside := filepath.Join(a.HomeDir, "external.md")
	if err := os.Rename(md, outside); err != nil {
		t.Fatal(err)
	}
	before := waveRead(t, outside)
	if err := os.Symlink(outside, md); err != nil {
		t.Skip("symbolic links unavailable")
	}
	waveGUI(t, a, "POST", "/api/skills/fork-local", `{"slug":"weekly"}`, 500)
	c.version.Store(2)
	if s := waveSync(t, a); len(s.Conflicts) != 1 {
		t.Fatal(s)
	}
	writeTestFile(t, filepath.Join(a.stagedSkill("codex", "weekly"), "SKILL.md"), []byte("changed"))
	waveGUI(t, a, "POST", "/api/skills/resolve-conflict", `{"slug":"weekly","action":"use_company"}`, 500)
	if waveRead(t, outside) != before || waveRead(t, md) != before {
		t.Fatal("original data changed")
	}
}

func TestSkillConflictMultipleTargetsAndNewVersion(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	syncAll := func() DirectSkillSyncSummary {
		s, err := a.DirectSyncAllSkills(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	syncAll()
	for _, root := range []string{".codex", ".claude"} {
		file := filepath.Join(a.HomeDir, root, "skills", "weekly", "SKILL.md")
		writeTestFile(t, file, []byte("---\nname: weekly\nallowed-tools: Read\n---\n# "+root+"\n"))
	}
	c.version.Store(2)
	if s := syncAll(); len(s.Conflicts) != 2 {
		t.Fatal(s)
	}
	waveGUI(t, a, "POST", "/api/skills/resolve-conflict", `{"slug":"weekly","action":"keep_local"}`, 200)
	if s := syncAll(); len(s.Conflicts) != 0 || len(a.localConflicts()) != 0 {
		t.Fatal(s)
	}
	c.version.Store(3)
	if s := syncAll(); len(s.Conflicts) != 2 {
		t.Fatal(s)
	}
	waveGUI(t, a, "POST", "/api/skills/resolve-conflict", `{"slug":"weekly","action":"fork_local","target":"claude_code"}`, 200)
	dir := filepath.Join(a.HomeDir, ".claude", "skills", "weekly-mine")
	item, ok := inspectLocalSkillDir("claude_code", dir)
	if !ok || item.DisplayName != "周报（我的版本）" || !strings.Contains(waveRead(t, filepath.Join(dir, "SKILL.md")), "allowed-tools: Read") || len(a.localConflicts()) != 1 {
		t.Fatal(item)
	}
}

func TestSkillSyncSerializesAndSupportsOlderPortals(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	started, release := make(chan struct{}), make(chan struct{})
	var active, requests syncatomic.Int32
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/client/skills" {
			c.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("If-None-Match") != "" {
			t.Error("unexpected ETag on older server")
		}
		if active.Add(1) != 1 {
			t.Error("overlapping reconciliations")
		}
		defer active.Add(-1)
		if requests.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(skillCatalog{Skills: []DirectRemoteSkill{{ID: "weekly", Slug: "weekly", Version: "1", IsDefault: true}}})
	})}
	done := make(chan struct{})
	go func() { defer close(done); a.autoSyncTick(t.Context()) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no background fetch")
	}
	manual := make(chan error, 1)
	go func() { _, err := a.DirectSyncAllSkills(t.Context(), nil); manual <- err }()
	close(release)
	<-done
	if err := <-manual; err != nil {
		t.Fatal(err)
	}
	a.autoSyncTick(t.Context())
	if _, err := os.Stat(a.catalogFile()); !os.IsNotExist(err) || requests.Load() != 3 || c.bundles.Load() != 1 {
		t.Fatal(err, requests.Load(), c.bundles.Load())
	}
}

func TestSkillAutoSyncRetriesFailedInstall(t *testing.T) {
	a, c := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	c.broken.Store(true)
	a.autoSyncTick(t.Context())
	if a.autoSync.result != "partial" {
		t.Fatal(a.autoSync.result)
	}
	c.broken.Store(false)
	a.autoSyncTick(t.Context())
	if c.lists.Load() != 2 || c.unchanged.Load() != 0 || len(a.autoSync.errors) != 0 {
		t.Fatal("failed sync suppressed a retry")
	}
}
