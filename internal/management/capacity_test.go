package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type capacityStart struct{}
type capacityTransport func(*http.Request) (*http.Response, error)

func (f capacityTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type latencySamples struct {
	mu     sync.Mutex
	values []float64
}

func (p *latencySamples) observe(elapsed time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.values = append(p.values, float64(elapsed)/float64(time.Millisecond))
}

type latencySummary struct {
	Count                            int
	P95Milliseconds, MaxMilliseconds float64
}

func (p *latencySamples) summary() latencySummary {
	slices.Sort(p.values)
	if len(p.values) == 0 {
		return latencySummary{}
	}
	return latencySummary{Count: len(p.values), P95Milliseconds: p.values[int(math.Ceil(.95*float64(len(p.values))))-1], MaxMilliseconds: p.values[len(p.values)-1]}
}

func TestCapacityWorkload(t *testing.T) {
	setting := os.Getenv("YUE_WORKLOAD_FOR")
	if setting == "" {
		t.Skip("set YUE_WORKLOAD_FOR=15m to run the PostgreSQL capacity exercise")
	}
	if os.Getenv("YUE_TEST_POSTGRES_URL") == "" {
		t.Fatal("capacity exercise needs an isolated PostgreSQL test instance")
	}
	duration, err := time.ParseDuration(setting)
	if err != nil || duration <= 0 {
		t.Fatalf("invalid YUE_WORKLOAD_FOR %q", setting)
	}
	// Count model requests separately from the certified input counter and hold
	// SSE connections open long enough to exercise settlement under concurrency.
	var opened, active, peak atomic.Int64
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/input_tokens") {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"object":"response.input_tokens","input_tokens":16384}`)
			return
		}
		count := active.Add(1)
		opened.Add(1)
		for high := peak.Load(); count > high && !peak.CompareAndSwap(high, count); high = peak.Load() {
		}
		defer active.Add(-1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"object\":\"response\",\"id\":\"resp_fixture\",\"model\":\"load-fixture\",\"status\":\"in_progress\"}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
		}
		fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"object\":\"response\",\"id\":\"resp_fixture\",\"model\":\"load-fixture\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":16384,\"output_tokens\":32,\"total_tokens\":16416,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens_details\":{\"reasoning_tokens\":0}}}}\n\n")
	}))
	defer provider.Close()
	price := ledger.Price{ID: "load-fixture-1", Input: "2.50", Cached: "0.25", Output: "10.00"}
	portal := openTestServer(t, Config{Mode: "management", Demo: true, DataDir: t.TempDir(), Model: "load-fixture", Price: price})
	gate, err := Open(Config{Mode: "gateway", DataDir: t.TempDir(), PostgresURL: portal.Config.PostgresURL, Upstream: provider.URL + "/v1/responses", UpstreamKey: protocol.Token(), CountUpstreamInput: true, Model: "load-fixture", Price: price, InputLimit: 16384, OutputLimit: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	var admission latencySamples
	gate.upstreamHTTP = provider.Client()
	transport := gate.upstreamHTTP.Transport
	gate.upstreamHTTP.Transport = capacityTransport(func(r *http.Request) (*http.Response, error) {
		if now, ok := r.Context().Value(capacityStart{}).(time.Time); ok && r.URL.Path == "/v1/responses" {
			admission.observe(time.Since(now))
		}
		return transport.RoundTrip(r)
	})
	portalHTTP := httptest.NewUnstartedServer(portal.Handler())
	portalHTTP.EnableHTTP2 = true
	portalHTTP.StartTLS()
	defer portalHTTP.Close()
	gateHandler := gate.Handler()
	gateHTTP := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gateHandler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), capacityStart{}, time.Now())))
	}))
	gateHTTP.EnableHTTP2 = true
	gateHTTP.StartTLS()
	defer gateHTTP.Close()
	portal.Config.PublicURL, portal.Config.GatewayURL = portalHTTP.URL, gateHTTP.URL
	devices, portals := seedCapacityTenants(t, portal, portalHTTP, duration)
	body, _ := json.Marshal(map[string]any{"model": "load-fixture", "input": strings.Repeat(" alpha", 16384), "stream": true, "max_output_tokens": 128})
	ctx, cancel := context.WithTimeout(t.Context(), duration+8*time.Second)
	defer cancel()
	start := time.Now()
	deadline := start.Add(duration)
	sleep := func(until time.Time) {
		if pause := time.Until(until); pause > 0 {
			time.Sleep(pause)
		}
	}
	var failures, webTotal, heartTotal, modelTotal, leaseTotal atomic.Int64
	fail := func(kind string, err error) {
		if failures.Add(1) <= 10 {
			t.Logf("%s error: %v", kind, err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Go(func() {
			sleep(start.Add(time.Duration(i) * 100 * time.Millisecond))
			for n := 0; time.Now().Before(deadline); n++ {
				next := time.Now().Add(5 * time.Second)
				d := devices[(i+n*50)%len(devices)]
				raw, err := requestCapacity(ctx, gateHTTP.Client(), "POST", gateHTTP.URL+"/gateway/v1/responses", d.model, body, http.StatusOK)
				if err != nil {
					fail("model", err)
				} else if !bytes.Contains(raw, []byte("event: response.completed")) {
					fail("model", fmt.Errorf("missing terminal response"))
				}
				modelTotal.Add(1)
				if !next.Before(deadline) {
					break
				}
				sleep(next)
			}
		})
	}
	wait := 25
	leaseRequest, _ := json.Marshal(protocol.TaskLeaseInput{Wait: &wait, Versions: []int{protocol.TaskSchema}})
	lastLease := deadline.Add(-time.Duration(wait) * time.Second)
	for i, d := range devices {
		leaseStart := start.Add(time.Duration(i) * 20 * time.Millisecond)
		if leaseStart.Before(lastLease) {
			wg.Go(func() {
				sleep(leaseStart)
				path := portalHTTP.URL + "/api/v1/devices/" + d.id + "/tasks/lease"
				for time.Now().Before(lastLease) {
					if _, err := requestCapacity(ctx, portalHTTP.Client(), "POST", path, d.deployer, leaseRequest, http.StatusNoContent); err != nil {
						fail("task lease", err)
						time.Sleep(time.Second)
					} else {
						leaseTotal.Add(1)
					}
				}
			})
		}
		if !start.Add(time.Duration(i) * 60 * time.Millisecond).Before(deadline) {
			continue
		}
		wg.Go(func() {
			sleep(start.Add(time.Duration(i) * 60 * time.Millisecond))
			for seq := int64(1); time.Now().Before(deadline); seq++ {
				beat := protocol.HeartbeatInput{Sequence: seq, Observed: protocol.WireTime(time.Now()), Agent: protocol.Version, Build: "26100.4349", Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{})}
				raw, _ := json.Marshal(beat)
				if _, err := requestCapacity(ctx, portalHTTP.Client(), "POST", portalHTTP.URL+"/api/v1/devices/"+d.id+"/heartbeat", d.deployer, raw, http.StatusOK); err != nil {
					fail("heartbeat", err)
				}
				heartTotal.Add(1)
				next := start.Add(time.Duration(i)*60*time.Millisecond + time.Duration(seq)*time.Minute)
				if !next.Before(deadline) {
					break
				}
				sleep(next)
			}
		})
	}
	queries := []string{"/api/v1/devices", "/api/v1/skills", "/api/v1/tenant/usage?limit=50", "/api/v1/tenant/members"}
	web := make([]latencySamples, len(queries))
	t.Logf("load started: %v, %d active devices, %d model streams, %d bytes per model request", duration, len(devices), 50, len(body))
	for i := 0; time.Now().Before(deadline); i++ {
		sleep(start.Add(time.Duration(i) * 100 * time.Millisecond))
		if !time.Now().Before(deadline) {
			break
		}
		wg.Go(func() {
			which := i % len(queries)
			sent := time.Now()
			if _, err := requestCapacity(ctx, portals[(i/len(queries))%len(portals)], "GET", portalHTTP.URL+queries[which], "", nil, http.StatusOK); err != nil {
				fail(queries[which], err)
			} else {
				web[which].observe(time.Since(sent))
			}
			webTotal.Add(1)
		})
	}
	wg.Wait()
	for i, p := range queries {
		summary := web[i].summary()
		t.Logf("query %s %+v", p, summary)
		if duration >= 15*time.Minute && (summary.Count == 0 || summary.P95Milliseconds >= 500) {
			t.Errorf("query %s missed the 500 ms P95 objective", p)
		}
	}
	var settled, online int64
	if err := gate.DB.QueryRow("SELECT COUNT(*) FROM usage_requests WHERE state='settled'").Scan(&settled); err != nil {
		t.Fatal(err)
	}
	if err := portal.DB.QueryRow("SELECT COUNT(*) FROM devices WHERE heartbeat>$1", time.Now().Add(-180*time.Second).Unix()).Scan(&online); err != nil {
		t.Fatal(err)
	}
	t.Logf("summary web=%d model=%d successful_dispatch=%d heartbeat=%d online=%d empty_leases=%d peak_sse=%d settled=%d failures=%d admission=%+v", webTotal.Load(), modelTotal.Load(), opened.Load(), heartTotal.Load(), online, leaseTotal.Load(), peak.Load(), settled, failures.Load(), admission.summary())
	if failures.Load() != 0 || settled != modelTotal.Load() {
		t.Error("all model requests must settle and all requests must succeed")
	}
	if duration >= 15*time.Minute {
		summary := admission.summary()
		if summary.Count == 0 || summary.P95Milliseconds >= 100 {
			t.Error("model admission missed the 100 ms P95 objective")
		}
		if online != 1000 || peak.Load() != 50 || leaseTotal.Load() < 1000 {
			t.Error("exercise did not reach its device and model concurrency targets")
		}
	}
}

type capacityDevice struct{ id, deployer, model string }

func seedCapacityTenants(t *testing.T, portal *Server, portalHTTP *httptest.Server, duration time.Duration) ([]capacityDevice, []*http.Client) {
	t.Helper()
	var devices []capacityDevice
	var portals []*http.Client
	for tenantIndex := 0; tenantIndex < 10; tenantIndex++ {
		name, code := fmt.Sprintf("Standalone load tenant %02d", tenantIndex), protocol.Token()
		if err := portal.Bootstrap(name, "Synthetic admin", code, 5000000000); err != nil {
			t.Fatal(err)
		}
		var tenant, admin string
		if err := portal.DB.QueryRow(`SELECT t.id,m.id FROM tenants t JOIN members m ON m.tenant=t.id AND m.role='admin' WHERE t.name=$1`, name).Scan(&tenant, &admin); err != nil {
			t.Fatal(err)
		}
		c := *portalHTTP.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, portalHTTP.URL, "POST", "/preview/login", "", map[string]string{"account": "Synthetic admin", "code": code}, 200, nil)
		portals = append(portals, &c)
		tx, err := portal.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		expires := time.Now().Add(duration + 20*time.Minute).Unix()
		for memberIndex := 0; memberIndex < 200; memberIndex++ {
			member := admin
			if memberIndex != 0 {
				member = uuid.NewString()
				if _, err = tx.Exec(`INSERT INTO members(id,tenant,name,role) VALUES($1,$2,'Synthetic member','member')`, member, tenant); err != nil {
					t.Fatal(err)
				}
			}
			for count := 0; count < 2; count++ {
				d := capacityDevice{uuid.NewString(), protocol.Token(), protocol.Token()}
				if _, err = tx.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires) VALUES($1,$2,$3,'Load fixture','windows','26100.4349','x64',$4,$5,$6)`, d.id, tenant, member, protocol.Version, protocol.SHA([]byte(d.deployer)), expires); err != nil {
					t.Fatal(err)
				}
				if _, err = tx.Exec(`INSERT INTO model_credentials(token,device,expires) VALUES($1,$2,$3)`, protocol.SHA([]byte(d.model)), d.id, expires); err != nil {
					t.Fatal(err)
				}
				if memberIndex < 50 {
					devices = append(devices, d)
				}
			}
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	return devices, portals
}

func requestCapacity(ctx context.Context, c *http.Client, method, url, token string, body []byte, expected int) ([]byte, error) {
	start := time.Now()
	r, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", uuid.NewString())
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if resp.StatusCode != expected {
		return nil, fmt.Errorf("HTTP %d: %.400s (after %v)", resp.StatusCode, raw, time.Since(start))
	}
	return raw, err
}
