package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const (
	opsOrigin    = "http://127.0.0.1:8780"
	opsAnalytics = "/api/v1/tenant/usage/analytics"
	opsStatus    = "/api/v1/ops/channels/status"
)

func opsCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func opsExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func opsCount(t *testing.T, db *sql.DB, want int, query string, args ...any) {
	t.Helper()
	var got int
	opsCheck(t, db.QueryRow(query, args...).Scan(&got))
	if got != want {
		t.Fatalf("%s: got %d, want %d", query, got, want)
	}
}

func opsServer(t *testing.T, mode string) *Server {
	t.Helper()
	s, err := Open(Config{
		Mode: mode, DataDir: t.TempDir(), PublicURL: opsOrigin, GatewayURL: opsOrigin,
		Edition: "community", SelfHosted: true, TrustProxy: true, SeedSkills: "none",
	})
	opsCheck(t, err)
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func opsTenant(t *testing.T, s *Server, name string) ledger.Request {
	t.Helper()
	opsCheck(t, s.Bootstrap(name, "admin", "ops-admin-password-"+name, 1_000_000))
	r := ledger.Request{
		Device: "device", Route: "shared-model", Month: billingMonth(time.Now(), Identity{}.billingLocation()),
		Price:    ledger.Price{ID: "v1", Input: "1", Cached: "1", Output: "1"},
		Reserved: 20, InputLimit: 10, OutputLimit: 10,
	}
	opsCheck(t, s.DB.QueryRow(`SELECT tenant,m.id FROM members m JOIN tenants t ON t.id=m.tenant
		WHERE t.name=$1 AND m.role='admin'`, name).Scan(&r.Tenant, &r.Member))
	return r
}

func opsSession(t *testing.T, s *Server, member string) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	opsCheck(t, s.session(w, t.Context(), member))
	return w.Result().Cookies()[0]
}

func opsGet(t *testing.T, h http.Handler, path string, cookie *http.Cookie, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Errorf("GET %s: got %d, want %d: %s", path, w.Code, want, w.Body.String())
	}
}

func TestSQLiteReadPoolConcurrentReadsAndQueryOnly(t *testing.T) {
	s := opsServer(t, "all")
	if s.ReadDB == nil || s.ReadDB == s.DB {
		t.Fatal("SQLite requires a separate read pool")
	}
	admin := opsTenant(t, s, "Alpha")
	cookie := opsSession(t, s, admin.Member)
	opsCount(t, s.ReadDB, 1, "PRAGMA query_only")
	if _, err := s.ReadDB.Exec("UPDATE tenants SET active=0"); err == nil {
		t.Fatal("read pool accepted a write")
	}

	// Occupy the only application writer and check the snapshot independently.
	write, err := s.DB.Begin()
	opsCheck(t, err)
	defer write.Rollback()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	read, err := s.usageReadTx(ctx)
	opsCheck(t, err)
	defer read.Rollback()
	var queryOnly int
	opsCheck(t, read.QueryRow("PRAGMA query_only").Scan(&queryOnly))
	if queryOnly != 1 {
		t.Fatal("usage transaction bypassed the query-only pool")
	}
	opsCheck(t, read.Commit())
	opsCheck(t, write.Rollback())

	// Portal authentication needs s.DB. Hold a WAL write lock on another
	// connection so all three authenticated handlers can run concurrently.
	writer, err := sql.Open("sqlite", filepath.Join(s.Config.DataDir, "workbench.db"))
	opsCheck(t, err)
	defer writer.Close()
	tx, err := writer.Begin()
	opsCheck(t, err)
	defer tx.Rollback()
	_, err = tx.Exec("UPDATE tenants SET active=0")
	opsCheck(t, err)
	h := s.Handler()
	var wg sync.WaitGroup
	for _, path := range []string{"/api/v1/tenant/usage", opsAnalytics, opsStatus} {
		wg.Go(func() { opsGet(t, h, path, cookie, 200) })
	}
	wg.Wait()
	opsCheck(t, tx.Rollback())
	opsCheck(t, s.Close())
	if s.DB.Ping() == nil || s.ReadDB.Ping() == nil {
		t.Fatal("Close left a database pool open")
	}
}

func opsAllow(*sql.Tx) error { return nil }

func opsReserve(t *testing.T, l ledger.Ledger, r ledger.Request) ledger.Request {
	t.Helper()
	reserved, err := l.Reserve(t.Context(), r, time.Now(), opsAllow)
	opsCheck(t, err)
	return reserved
}

func TestReconcileTransientSQLErrorDoesNotFreezeHealthyTenant(t *testing.T) {
	s := opsServer(t, "all")
	admin := opsTenant(t, s, "Alpha")
	l := s.Ledger()
	// Fail inside CheckAccountInTx, after the list of tenants has loaded.
	opsExec(t, s.DB, "ALTER TABLE wallet_entries RENAME TO unavailable_entries")
	if _, err := l.Reconcile(t.Context()); err == nil {
		t.Fatal("reconcile swallowed a SQL failure")
	}
	opsCount(t, s.DB, 0, "SELECT COUNT(*) FROM ledger_incidents")
	opsExec(t, s.DB, "ALTER TABLE unavailable_entries RENAME TO wallet_entries")
	if n, err := l.Reconcile(t.Context()); err != nil || n != 0 {
		t.Fatalf("reconcile after recovery: paused=%d err=%v", n, err)
	}
	r := opsReserve(t, l, admin)
	opsCheck(t, l.DispatchAuthorized(t.Context(), r, opsAllow))
	opsCheck(t, l.Finish(t.Context(), r.ID, &ledger.Usage{Input: 2, Output: 1}, false))
}

func TestTenantScopedRoutePausesAndMigrations(t *testing.T) {
	s := opsServer(t, "all")
	db, ctx := s.DB, t.Context()
	opsCount(t, db, 2, "SELECT COUNT(*) FROM pragma_table_info('route_pauses') WHERE pk>0")
	opsCount(t, db, 2, `SELECT COUNT(*) FROM pragma_table_info('route_pauses')
		WHERE (name='tenant' AND pk=1) OR (name='route' AND pk=2)`)
	opsCount(t, db, 4, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN
		('usage_tenant_month_state_member','usage_inflight_created','sessions_expires','authorizations_expires')`)
	opsCount(t, db, 0, "SELECT COUNT(*) FROM sqlite_master WHERE name='usage_member_order'")
	opsCount(t, db, 0, "SELECT MAX(version)-COUNT(*) FROM yue_schema_migrations")

	a := opsTenant(t, s, "Alpha")
	b := opsTenant(t, s, "Beta")
	// Replay the cleanup with both a password account and a login-only account.
	opsExec(t, db, "UPDATE members SET login='legacy-a' WHERE id=$1", a.Member)
	opsExec(t, db, "UPDATE members SET username='',login='legacy-b' WHERE id=$1", b.Member)
	opsExec(t, db, authLoginCleanupSchema)
	opsCount(t, db, 1, "SELECT COUNT(*) FROM members WHERE id=$1 AND login IS NULL AND password_hash LIKE 'argon2id$%'", a.Member)
	opsCount(t, db, 1, "SELECT COUNT(*) FROM members WHERE id=$1 AND login='legacy-b'", b.Member)

	l := s.Ledger()
	trigger := opsReserve(t, l, a)
	pending := opsReserve(t, l, a)
	opsCheck(t, l.DispatchAuthorized(ctx, trigger, opsAllow))
	opsCheck(t, l.PauseUnknown(ctx, trigger))
	assertPaused := func(r ledger.Request) {
		t.Helper()
		if _, err := l.Reserve(ctx, r, time.Now(), opsAllow); !errors.Is(err, ledger.ErrPaused) {
			t.Fatalf("tenant %s reserve: %v, want paused", r.Tenant, err)
		}
		if err := l.DispatchAuthorized(ctx, r, opsAllow); !errors.Is(err, ledger.ErrPaused) {
			t.Fatalf("tenant %s dispatch: %v, want paused", r.Tenant, err)
		}
	}
	assertPaused(pending)
	opsCheck(t, l.DispatchAuthorized(ctx, opsReserve(t, l, b), opsAllow))
	opsCheck(t, ledger.ClearTenantRoutePause(ctx, db, b.Tenant, b.Route))
	assertPaused(pending)
	opsCheck(t, ledger.ClearTenantRoutePause(ctx, db, a.Tenant, a.Route))
	opsCheck(t, l.DispatchAuthorized(ctx, pending, opsAllow))
	pendingA, pendingB := opsReserve(t, l, a), opsReserve(t, l, b)
	opsExec(t, db, "INSERT INTO route_pauses(tenant,route,request) VALUES('',$1,$2)", a.Route, trigger.ID)
	assertPaused(pendingA)
	assertPaused(pendingB)
}

func TestCrossTenantRoutePauseIsolation(t *testing.T) {
	e := newA2Env(t)
	s, db, ctx := e.s, e.s.DB, t.Context()
	a := Identity{Tenant: e.tenant, Member: e.admin}
	beta := opsTenant(t, s, "Beta")
	b := Identity{Tenant: beta.Tenant, Member: beta.Member}
	e.session(b.Member)
	route := beta.Route
	pause := func(tenant, name string) {
		t.Helper()
		e.exec("INSERT INTO route_pauses(tenant,route,request) VALUES($1,$2,'stale')", tenant, name)
	}
	pause(b.Tenant, route)
	pause("", "other-model")
	pause("", route)
	checkClear := func(action func()) {
		t.Helper()
		pause(a.Tenant, route)
		action()
		const count = "SELECT COUNT(*) FROM route_pauses WHERE tenant=$1 AND route=$2"
		opsCount(t, db, 0, count, a.Tenant, route)
		opsCount(t, db, 1, count, b.Tenant, route)
		opsCount(t, db, 1, count, "", route)
		opsCount(t, db, 1, count, "", "other-model")
	}
	var ch modelChannelView
	checkClear(func() { ch = e.channel(route, "共享模型", "official", 1) })
	path := "/api/v1/tenant/model-channels/" + ch.ID
	checkClear(func() {
		e.call(a.Member, "PATCH", path, map[string]any{"display_name": "更新模型"}, 200, nil)
	})
	checkClear(func() {
		e.call(a.Member, "POST", "/api/v1/ops/channels/"+ch.ID+"/reset-cooldown", map[string]any{}, 200, nil)
	})
	checkClear(func() { e.call(a.Member, "DELETE", path, nil, 200, nil) })

	// After removing the dynamic channel, make the same route available to both tenants.
	s.Config.Model, s.Config.Upstream, s.Config.Price = route, "https://example.com/v1/responses", beta.Price
	opsCheck(t, ledger.ClearTenantRoutePause(ctx, db, "", route))
	checkPlatform := func(wantPaused bool) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, "GET", "/api/v1/platform/model-catalog", nil)
		opsCheck(t, s.platformModelCatalog(w, r, Identity{Tenant: b.Tenant, Role: "platform"}))
		var catalog struct{ Items []catalogModel }
		opsCheck(t, json.Unmarshal(w.Body.Bytes(), &catalog))
		if len(catalog.Items) != 1 || catalog.Items[0].Name != route || catalog.Items[0].Enabled == wantPaused {
			t.Fatalf("platform catalog=%+v, want paused=%t", catalog.Items, wantPaused)
		}
	}
	checkModel := func(i Identity, wantPaused bool) {
		t.Helper()
		paused, err := modelPaused(ctx, db, i.Tenant, route)
		opsCheck(t, err)
		if paused != wantPaused {
			t.Fatalf("tenant %s paused=%t, want %t", i.Tenant, paused, wantPaused)
		}
		var catalog struct{ Items []catalogModel }
		e.call(i.Member, "GET", "/api/v1/models", nil, 200, &catalog)
		if len(catalog.Items) != 1 || catalog.Items[0].Name != route ||
			(catalog.Items[0].Certification == "paused") != wantPaused || catalog.Items[0].Enabled == wantPaused {
			t.Fatalf("tenant %s catalog=%+v, want paused=%t", i.Tenant, catalog.Items, wantPaused)
		}
		grant, err := s.readModelGrant(ctx, db, i.Tenant, tenantModelSubject)
		opsCheck(t, err)
		id := makeModelID(route)
		if !slices.Contains(grant.Allowed, id) || slices.Contains(grant.Effective, id) == wantPaused {
			t.Fatalf("tenant %s grant=%+v, want paused=%t", i.Tenant, grant, wantPaused)
		}
		_, err = s.releaseModelPrice(ctx, db, i.Tenant, route)
		if (wantPaused && !errors.Is(err, releaseModelUnavailable)) || (!wantPaused && err != nil) {
			t.Fatalf("tenant %s release price error=%v, want paused=%t", i.Tenant, err, wantPaused)
		}
	}
	checkPlatform(false)
	checkModel(a, false)
	checkModel(b, true)

	// Supply matching evidence so only the duplicate charge pause can block resolution.
	for _, i := range []Identity{a, b} {
		release := releaseRecord{ID: uuid.NewString(), manifest: protocol.ReleaseManifest{Model: route, Price: beta.Price.ID}}
		ro := rolloutRecord{ID: uuid.NewString(), Release: release.ID}
		incident, report := uuid.NewString(), uuid.NewString()
		proof := protocol.CompatibilityEvidence{Schema: 1, Kind: "incident_resolution", Outcome: "passed",
			Reference: "retest", Checks: []string{"incident_retested"}, Model: route, Price: beta.Price.ID,
			ReleaseID: release.ID, RolloutID: ro.ID, Incident: incident}
		e.exec(`INSERT INTO releases(id,tenant,version,state,manifest,signature,digest,created,creator)
			VALUES($1,$2,'1.0.0','approved',$3,X'00','digest',1,$4)`, release.ID, i.Tenant, []byte(j(release.manifest)), i.Member)
		e.exec(`INSERT INTO rollouts(id,tenant,release_id,creator,stage,state,created,stage_started)
			VALUES($1,$2,$3,$4,'pilot','paused',1,1)`, ro.ID, i.Tenant, release.ID, i.Member)
		e.exec(`INSERT INTO rollout_incidents(id,rollout,kind,source,reason,created)
			VALUES($1,$2,'duplicate_charge','billing','duplicate',1)`, incident, ro.ID)
		e.exec(`INSERT INTO release_artifacts(id,tenant,kind,version,display_name,sha256,size_bytes,license_ref,source_ref,
			state,creator,created,upload_expires,metadata)
			VALUES($1,$2,'test_report','1.0.0','retest','digest',1,'test','test','verified',$3,1,1,$4)`, report, i.Tenant, i.Member, j(proof))
		tx, err := db.BeginTx(ctx, nil)
		opsCheck(t, err)
		err = s.resolveRollout(ctx, tx, i, ro, release, []string{report})
		opsCheck(t, tx.Commit())
		if i.Tenant == a.Tenant {
			opsCheck(t, err)
			opsCount(t, db, 1, "SELECT COUNT(*) FROM rollout_incidents WHERE id=$1 AND resolved>0", incident)
		} else {
			if !errors.Is(err, rolloutGate) {
				t.Fatalf("tenant B resolution error=%v, want rollout gate", err)
			}
			opsCount(t, db, 1, "SELECT COUNT(*) FROM rollout_incidents WHERE id=$1 AND resolved=0", incident)
		}
	}

	opsCheck(t, ledger.ClearTenantRoutePause(ctx, db, b.Tenant, route))
	pause("", route)
	checkPlatform(true)
	checkModel(a, true)
	checkModel(b, true)
}

func TestTrustedProxyXFFRightmostUntrustedAndPerAccountLoginThrottle(t *testing.T) {
	for _, tc := range []struct {
		trust                      bool
		proxies, remote, xff, want string
	}{
		{false, "", "127.0.0.1:1234", "1.2.3.4", "127.0.0.1"},
		{true, "", "198.51.100.9:1234", "1.2.3.4", "198.51.100.9"},
		{true, "", "127.0.0.1:1234", "1.2.3.4, 203.0.113.5", "203.0.113.5"},
		{true, "127.0.0.1/32,10.0.0.0/8", "127.0.0.1:1234", "1.2.3.4, 198.51.100.7, 10.1.2.3", "198.51.100.7"},
		{true, "", "127.0.0.1:1234", "10.20.30.1, 172.16.0.1", "10.20.30.1"},
	} {
		t.Setenv("YUE_TRUSTED_PROXIES", tc.proxies)
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		r.Header.Set("X-Forwarded-For", tc.xff)
		r.Header.Set("X-Real-IP", "192.0.2.2")
		if got := extractClientHost(r, tc.trust); got != tc.want {
			t.Errorf("remote %s XFF %q: got %s, want %s", tc.remote, tc.xff, got, tc.want)
		}
	}

	t.Setenv("YUE_TRUSTED_PROXIES", "127.0.0.1/32")
	s := opsServer(t, "all")
	admin := opsTenant(t, s, "Alpha")
	// Avoid spending the test's time budget on 15 Argon2 invocations.
	opsExec(t, s.DB, "UPDATE members SET password_hash=$1 WHERE id=$2", legacyMemberPasswordHash(admin.Member, "correct-password"), admin.Member)
	h := s.Handler()
	for i := 1; i <= 16; i++ {
		r := httptest.NewRequest("POST", "/api/v1/session", strings.NewReader(`{"account":"admin","password":"wrong-password"}`))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", opsOrigin)
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if i < 16 && w.Code != 401 || i == 16 && (w.Code != 429 || !strings.Contains(w.Body.String(), "RATE_LIMIT")) {
			t.Fatalf("login attempt %d: %d %s", i, w.Code, w.Body.String())
		}
	}
}

func TestHealthzReadyzAndSanitizedErrorLogs(t *testing.T) {
	for _, mode := range []string{"all", "management", "gateway"} {
		t.Run(mode, func(t *testing.T) {
			s := opsServer(t, mode)
			h := s.Handler()
			opsGet(t, h, "/healthz", nil, 200)
			opsGet(t, h, "/readyz", nil, 200)
			opsCheck(t, s.ReadDB.Close())
			opsGet(t, h, "/readyz", nil, 503)
			opsCheck(t, s.Close())
			opsGet(t, h, "/healthz", nil, 200)
			opsGet(t, h, "/readyz", nil, 503)
		})
	}
	err := errors.New("dial failed\nBearer authVal yue_sk_localVal sk-providerVal AIzaGoogleVal postgresql://user:dbVal@host/db password=pwVal token=tokenVal")
	got := sanitizeErrorForLog(err)
	if !strings.Contains(got, "dial failed") || !strings.Contains(got, "@host/db") {
		t.Fatalf("missing error context: %q", got)
	}
	for _, secret := range []string{"authVal", "localVal", "providerVal", "GoogleVal", "user:", "dbVal", "pwVal", "tokenVal", "\n"} {
		if strings.Contains(got, secret) {
			t.Errorf("unredacted %q in %q", secret, got)
		}
	}
}

func TestAsyncQuotaWebhooksNonBlockingAndRetryOnFailure(t *testing.T) {
	setup := func(t *testing.T, url string) (*Server, ledger.Request) {
		t.Helper()
		s := opsServer(t, "all")
		admin := opsTenant(t, s, "Alpha")
		opsExec(t, s.DB, "UPDATE wallets SET cap=100 WHERE tenant=$1", admin.Tenant)
		opsExec(t, s.DB, "INSERT INTO periods(tenant,subject,month,spent) VALUES($1,'tenant',$2,85)", admin.Tenant, admin.Month)
		opsExec(t, s.DB, "INSERT INTO tenant_notification_settings(tenant,webhook_provider,webhook_url) VALUES($1,'generic',$2)", admin.Tenant, url)
		return s, admin
	}
	t.Run("nonblocking", func(t *testing.T) {
		started := make(chan struct{})
		signalStarted := sync.OnceFunc(func() { close(started) })
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			signalStarted()
			select {
			case <-release:
			case <-time.After(3 * time.Second):
			}
			w.WriteHeader(200)
		}))
		defer hook.Close()
		defer unblock()
		s, admin := setup(t, hook.URL)
		h, cookie := s.Handler(), opsSession(t, s, admin.Member)
		start := time.Now()
		opsGet(t, h, opsAnalytics, cookie, 200)
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("analytics waited %s for a webhook", elapsed)
		}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("analytics did not schedule the webhook")
		}
		unblock()
		s.notifyWG.Wait()
		opsCount(t, s.DB, 1, "SELECT COUNT(*) FROM notification_dispatches")
	})
	t.Run("retry", func(t *testing.T) {
		var calls atomic.Int32
		hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(200)
		}))
		defer hook.Close()
		s, admin := setup(t, hook.URL)
		for i, want := range []int32{1, 2, 2} {
			s.CheckAndNotifyQuotaThresholds(t.Context(), admin.Tenant, "")
			if got := calls.Load(); got != want {
				t.Fatalf("check %d: sent %d times, want %d", i+1, got, want)
			}
			opsCount(t, s.DB, min(i, 1), "SELECT COUNT(*) FROM notification_dispatches")
		}
	})
}

func TestAnalyticsAndOpsReturn5xxOnDBFailure(t *testing.T) {
	s := opsServer(t, "all")
	admin := opsTenant(t, s, "Alpha")
	cookie, h := opsSession(t, s, admin.Member), s.Handler()
	opsGet(t, h, opsAnalytics, cookie, 200)
	opsGet(t, h, opsStatus, cookie, 200)
	opsExec(t, s.DB, "DROP TABLE channel_usage_daily")
	opsGet(t, h, opsAnalytics, cookie, 503)
	opsExec(t, s.DB, "DROP TABLE channel_events")
	opsGet(t, h, opsStatus, cookie, 503)
	opsGet(t, h, "/api/v1/me", cookie, 200)
}

func TestAnthropicSSEPipeNoGoroutineLeakOnEarlyDisconnect(t *testing.T) {
	// synctest also fails if any converter goroutine is left blocked on exit.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body, upstream := io.Pipe()
		defer upstream.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			streamAnthropicSSEAsResponses(ctx, httptest.NewRecorder(), body, "model", []byte("{}"))
		}()
		_, err := io.WriteString(upstream, "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
		opsCheck(t, err)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("stream finished before disconnect")
		default:
		}
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stream failed to stop after cancellation")
		}
		if _, err := upstream.Write([]byte("more")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("upstream body still open: %v", err)
		}
	})
}

func TestPrometheusMetricsCacheAndRetentionPruning(t *testing.T) {
	t.Setenv("YUE_METRICS_TOKEN", "test-metrics-token")
	s := opsServer(t, "all")
	admin := opsTenant(t, s, "Alpha")
	db, h := s.DB, s.Handler()
	insertUsage := func(id string) {
		t.Helper()
		opsExec(t, db, `INSERT INTO usage_requests(id,tenant,member,device,route,month,price_id,
			input_price,cached_price,output_price,reserved,state,created)
			VALUES($1,$2,$3,'device','shared-model',$4,'v1','1','1','1',1,'settled',$5)`,
			id, admin.Tenant, admin.Member, admin.Month, time.Now().Unix())
	}
	scrape := func(want int) {
		t.Helper()
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("Authorization", "Bearer test-metrics-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		line := fmt.Sprintf("yue_gateway_requests_total{tenant=%q,model=\"shared-model\",channel=\"\",status=\"settled\"} %d\n", admin.Tenant, want)
		if w.Code != 200 || (want > 0 && !strings.Contains(body, line)) || (want == 0 && strings.Contains(body, admin.Tenant)) {
			t.Fatalf("scrape: status=%d, want count=%d, got %s", w.Code, want, body)
		}
	}
	opsGet(t, h, "/metrics", nil, 401)
	insertUsage("one")
	// Lightweight Server values have a database but no shared runtime state.
	uncached := &Server{DB: db, ReadDB: s.ReadDB}
	entry, err := uncached.usageMetrics(t.Context(), admin.Tenant)
	opsCheck(t, err)
	if entry.requests[admin.Tenant] == "" {
		t.Fatal("missing usage metrics without a cache")
	}
	uncached.dispatchTenantEventOnce(t.Context(), admin.Tenant, "test", "test", "", "", func(notificationRecord) bool { return false })
	scrape(1)
	insertUsage("two")
	scrape(1)
	s.metricsMu.Lock()
	entry = s.metricsCache[""]
	entry.updated = time.Now().Add(-s.metricsCacheTTL - time.Second)
	s.metricsCache[""] = entry
	s.metricsMu.Unlock()
	scrape(2)
	opsExec(t, db, "UPDATE tenants SET active=0 WHERE id=$1", admin.Tenant)
	scrape(0)
	opsExec(t, db, "UPDATE tenants SET active=1 WHERE id=$1", admin.Tenant)

	now := time.Now().Unix()
	old := now - 8*86400
	opsExec(t, db, `INSERT INTO skills(id,tenant,author,slug,name,summary) VALUES('sk',$1,$2,'skill','Skill','')`, admin.Tenant, admin.Member)
	opsExec(t, db, `INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,created) VALUES('sv','sk',$1,'1','published',X'00',X'00',$2)`, admin.Member, old)
	opsExec(t, db, `INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES('dev',$1,$2,'device','linux','1','amd64','1','token',$3)`, admin.Tenant, admin.Member, now+3600)
	for _, state := range []string{"succeeded", "running", "queued", "leased", "waiting_user"} {
		opsExec(t, db, `INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires)
			VALUES($1,$2,$3,'dev',$3,'install','sk',$1,$4,$5)`, state, admin.Tenant, admin.Member, old, now+3600)
	}
	for key, at := range map[string]int64{"old": old, "recent": now} {
		opsExec(t, db, `INSERT INTO audit(id,tenant,actor,action,target,detail,created) VALUES($1,$2,'admin','edit','','',$3)`, key, admin.Tenant, at)
		opsExec(t, db, `INSERT INTO channel_events(id,tenant,event_type,created) VALUES($1,$2,'failover',$3)`, key, admin.Tenant, at)
		opsExec(t, db, `INSERT INTO skill_activity(tenant,skill,skill_version,kind,event_key,occurred) VALUES($1,'sk','sv','skill_view',$2,$3)`, admin.Tenant, key, at)
		opsExec(t, db, `INSERT INTO notification_dispatches(tenant,event_key,sent_at) VALUES($1,$2,$3)`, admin.Tenant, key, at)
		opsExec(t, db, `INSERT INTO task_events(task,generation,event_key,state,stage,created,sequence) SELECT id,0,$1,status,'',$2,$2 FROM tasks`, key, at)
		for _, state := range []string{"settled", "released", "reconciliation_required"} {
			id := key + "-" + state
			insertUsage(id)
			opsExec(t, db, `INSERT INTO usage_settlement_outbox(request_id,tenant,state,created) VALUES($1,$2,$3,$4)`, id, admin.Tenant, state, at)
		}
	}
	checkRetention := func(days string, wantOld int) {
		t.Helper()
		t.Setenv("YUE_LOG_RETENTION_DAYS", days)
		opsCheck(t, s.pruneManagement(t.Context(), now))
		for table, field := range map[string]string{"audit": "created", "channel_events": "created", "skill_activity": "occurred", "notification_dispatches": "sent_at"} {
			q := "SELECT COUNT(*) FROM " + table + " WHERE " + field + "=$1"
			opsCount(t, db, wantOld, q, old)
			opsCount(t, db, 1, q, now)
		}
		opsCount(t, db, 2*wantOld, "SELECT COUNT(*) FROM usage_settlement_outbox WHERE created=$1 AND state IN ('settled','released')", old)
		opsCount(t, db, 1, "SELECT COUNT(*) FROM usage_settlement_outbox WHERE created=$1 AND state='reconciliation_required'", old)
		opsCount(t, db, 3, "SELECT COUNT(*) FROM usage_settlement_outbox WHERE created=$1", now)
		opsCount(t, db, wantOld, "SELECT COUNT(*) FROM task_events WHERE task='succeeded' AND created=$1", old)
		opsCount(t, db, 4, "SELECT COUNT(*) FROM task_events WHERE task<>'succeeded' AND created=$1", old)
		opsCount(t, db, 5, "SELECT COUNT(*) FROM task_events WHERE created=$1", now)
	}
	checkRetention("0", 1)
	checkRetention("7", 0)
}
