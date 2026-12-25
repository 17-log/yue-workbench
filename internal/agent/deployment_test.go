package agent

import (
	"context"
	"encoding/json"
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
	"github.com/google/uuid"
)

func TestDeploymentPrecheckReplaysBlockedOutcomeWithoutStoringCode(t *testing.T) {
	if localEnvironment().Result != "candidate" {
		t.Skip("needs a compatible user session")
	}
	code := uuid.NewString() + "." + protocol.Token()
	dir := filepath.Join(t.TempDir(), "state")
	offline := make(chan struct{})
	received := make(chan protocol.DeploymentPrecheck, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-offline:
		default:
			w.WriteHeader(503)
			return
		}
		switch r.URL.Path {
		case protocol.PortalHealthPath:
			_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{Service: protocol.PortalService, Status: "ready", Time: protocol.WireTime(time.Now())})
		case "/api/v1/deployment-precheck":
			if r.Header.Get("Authorization") != "Bearer "+code || r.Method != http.MethodPost {
				t.Error("wrong credential or method for the report")
			}
			var body protocol.DeploymentPrecheck
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			received <- body
			_ = json.NewEncoder(w).Encode(body)
		default:
			t.Error("unexpected endpoint")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	if result, err := ReportDeployment(context.Background(), dir, server.URL, code); err == nil || result.Result != "blocked" || result.Code != "SERVICE_UNAVAILABLE" {
		t.Fatalf("offline report: %+v, %v", result, err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "deployment-*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("pending reports: %d, %v", len(files), err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil || strings.Contains(string(raw), code) || strings.Contains(string(raw), server.URL) {
		t.Fatal("pending report was unreadable or exposed the portal or credential")
	}
	close(offline)
	if result, err := ReportDeployment(context.Background(), dir, server.URL, code); err != nil || result.Result != "candidate" {
		t.Fatalf("recovered report: %+v, %v", result, err)
	}
	if len(received) != 2 {
		t.Fatalf("received %d reports", len(received))
	}
	if first, second := <-received, <-received; first.Result != "blocked" || first.Code != "SERVICE_UNAVAILABLE" || second.Result != "candidate" {
		t.Fatalf("unexpected report order: %+v, %+v", first, second)
	}
	if _, err = os.Stat(files[0]); !os.IsNotExist(err) {
		t.Fatalf("pending report remained after receipt: %v", err)
	}
}

func TestReportDeploymentWithOptionsNonLoopbackHTTP(t *testing.T) {
	if localEnvironment().Result != "candidate" {
		t.Skip("needs a compatible user session")
	}
	const remotePortal = "http://198.51.100.10:8780"
	code := uuid.NewString() + "." + protocol.Token()
	dir := filepath.Join(t.TempDir(), "state")

	var healthCalls, precheckCalls syncatomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case protocol.PortalHealthPath:
			healthCalls.Add(1)
			_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{
				Service: protocol.PortalService,
				Status:  "ready",
				Time:    protocol.WireTime(time.Now()),
			})
		case "/api/v1/deployment-precheck":
			precheckCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+code {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body protocol.DeploymentPrecheck
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if body.Result != "candidate" {
				t.Errorf("expected candidate precheck payload, got %+v", body)
			}
			_ = json.NewEncoder(w).Encode(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	prevFactory := makeAgentHTTPClient
	makeAgentHTTPClient = func() *http.Client {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		return &http.Client{
			Timeout:   10 * time.Second,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	t.Cleanup(func() { makeAgentHTTPClient = prevFactory })

	// Default ReportDeployment (allowHTTP=false) must still reject non-loopback HTTP.
	if _, err := ReportDeployment(context.Background(), dir, remotePortal, code); err == nil || !strings.Contains(err.Error(), "SERVER_TLS_REQUIRED") {
		t.Fatalf("expected SERVER_TLS_REQUIRED for default ReportDeployment, got %v", err)
	}
	if _, err := ReportDeploymentWithOptions(context.Background(), dir, remotePortal, code, false); err == nil || !strings.Contains(err.Error(), "SERVER_TLS_REQUIRED") {
		t.Fatalf("expected SERVER_TLS_REQUIRED for allowHTTP=false, got %v", err)
	}
	if healthCalls.Load() != 0 || precheckCalls.Load() != 0 {
		t.Fatalf("expected zero network calls when allowHTTP=false, got health=%d precheck=%d", healthCalls.Load(), precheckCalls.Load())
	}

	// Opt-in allowHTTP=true must propagate into portalEndpoint and pass precheck cleanly (B1 regression).
	result, err := ReportDeploymentWithOptions(context.Background(), dir, remotePortal, code, true)
	if err != nil || result.Result != "candidate" || result.Code != "" {
		t.Fatalf("expected candidate precheck with allowHTTP=true, got report=%+v err=%v", result, err)
	}
	if healthCalls.Load() != 1 || precheckCalls.Load() != 1 {
		t.Fatalf("expected 1 health + 1 precheck call, got health=%d precheck=%d", healthCalls.Load(), precheckCalls.Load())
	}
}
