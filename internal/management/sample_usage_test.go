package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestSampleUsageFollowsDeviceAndSettlement(t *testing.T) {
	price := ledger.Price{ID: "test-sample", Input: "2.50", Cached: "0.25", Output: "10.00"}
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "test-model", Price: price,
		InputLimit: 8192, OutputLimit: 1024, DataDir: t.TempDir()})
	tenant, deviceID, modelToken := setUpUpstreamTenant(t, s, 100000)
	deviceToken, otherToken := protocol.Token(), protocol.Token()
	var member string
	if err := s.DB.QueryRow("SELECT member FROM devices WHERE id=$1", deviceID).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("UPDATE devices SET token=$1 WHERE id=$2", protocol.SHA([]byte(deviceToken)), deviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'other device','windows','26100','x64',$4,$5,$6)`,
		uuid.NewString(), tenant, member, protocol.Version, protocol.SHA([]byte(otherToken)), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL, s.Config.GatewayURL = server.URL, server.URL
	c := server.Client()
	run := uuid.NewString()
	header := map[string]string{protocol.SampleRunHeader: run}
	inference := map[string]any{"model": "test-model", "input": "synthetic example", "stream": false}
	key := uuid.NewString()
	requestPreviewKey(t, c, server.URL, "POST", "/gateway/v1/responses", modelToken, key, inference, 200, nil, header)
	requestPreviewKey(t, c, server.URL, "POST", "/gateway/v1/responses", modelToken, key, inference, 409, nil,
		map[string]string{protocol.SampleRunHeader: uuid.NewString()})
	requestPreview(t, c, server.URL, "POST", "/gateway/v1/responses", modelToken, inference, 200, nil)

	ctx := context.Background()
	now := time.Now()
	book := s.Ledger()
	pending, err := book.Reserve(ctx, ledger.Request{
		Tenant: tenant, Member: member, Device: deviceID, Route: s.Config.Model, Month: now.Format("2006-01"),
		Reserved: 450, Price: price, InputLimit: 8192, OutputLimit: 1024, SampleRun: run,
	}, now, func(*sql.Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = book.Dispatch(ctx, pending.ID); err != nil {
		t.Fatal(err)
	}
	usagePath := "/gateway/v1/sample-runs/" + run + "/usage"
	var summary protocol.SampleUsage
	requestPreview(t, c, server.URL, "GET", usagePath, deviceToken, nil, 200, &summary)
	if summary.Count != 2 || summary.Settled != 1 || summary.Charge != "150" || summary.Ready() {
		t.Fatalf("unexpected run summary: %+v", summary)
	}
	requestPreview(t, c, server.URL, "GET", usagePath, otherToken, nil, 404, nil)
	requestPreview(t, c, server.URL, "GET", usagePath, modelToken, nil, 401, nil)

	beat := protocol.HeartbeatInput{Sequence: 1, Observed: protocol.WireTime(now), Agent: protocol.Version,
		Client: protocol.OptionalString(protocol.Codex), Build: "26100.4349",
		Config: protocol.OptionalString(protocol.SHA([]byte("fixture configuration"))),
		Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{
			Installed: "passed", Launch: "passed", Tools: "passed", Business: "passed"})}
	path := "/api/v1/devices/" + deviceID + "/heartbeat"
	report := func(headers map[string]string, status int) {
		t.Helper()
		requestPreviewKey(t, c, server.URL, "POST", path, deviceToken, uuid.NewString(), beat, status, nil, headers)
	}
	check := func(wanted, wantedRun string) {
		t.Helper()
		var raw, observed string
		if err := s.DB.QueryRow("SELECT heartbeat_evidence,observed_sample_run FROM devices WHERE id=$1", deviceID).Scan(&raw, &observed); err != nil {
			t.Fatal(err)
		}
		var recorded protocol.ValidationLayers
		if err := json.Unmarshal([]byte(raw), &recorded); err != nil {
			t.Fatal(err)
		}
		if recorded.Installation.Status != "passed" || recorded.Business.Status != wanted || observed != wantedRun {
			t.Fatalf("run %q evidence %+v", observed, recorded)
		}
	}
	report(nil, http.StatusOK)
	check("blocked", "")
	report(header, http.StatusConflict)
	beat.Sequence++
	report(header, http.StatusOK)
	check("blocked", run)

	if err = book.Finish(ctx, pending.ID, &ledger.Usage{Input: 20, Output: 10}, false); err != nil {
		t.Fatal(err)
	}
	requestPreview(t, c, server.URL, "GET", usagePath, deviceToken, nil, 200, &summary)
	if summary.Count != 2 || summary.Settled != 2 || summary.Charge != "300" || !summary.Ready() {
		t.Fatalf("unexpected settled summary: %+v", summary)
	}
	beat.Sequence++
	report(header, http.StatusOK)
	check("passed", run)
}

func settleFixtureSample(t *testing.T, s *Server, device, run string) {
	t.Helper()
	var tenant, member string
	if err := s.DB.QueryRow("SELECT tenant,member FROM devices WHERE id=$1", device).Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	book, ctx, now := s.Ledger(), t.Context(), time.Now()
	request, err := book.Reserve(ctx, ledger.Request{
		Tenant: tenant, Member: member, Device: device, Route: s.Config.Model, Month: now.Format("2006-01"),
		Price:      ledger.Price{ID: s.Config.Price.ID, Input: "0", Cached: "0", Output: "0"},
		InputLimit: 8192, OutputLimit: 1024, SampleRun: run,
	}, now, func(*sql.Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = book.Dispatch(ctx, request.ID); err != nil {
		t.Fatal(err)
	}
	if err = book.Finish(ctx, request.ID, &ledger.Usage{Input: 20, Output: 10}, false); err != nil {
		t.Fatal(err)
	}
}
