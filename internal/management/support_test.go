package management

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDiagnosticFailureUsesSafeCaseMetadata(t *testing.T) {
	trace := uuid.NewString()
	unsafe := protocol.DescribeDiagnosticFailure("PRIVATE_CREDENTIAL_MARKER", `C:\Documents\fixture@example.test`, trace)
	if !unsafe.Valid() || unsafe.Code != "LOCAL_ACTION_FAILED" || unsafe.Stage != "failed" || unsafe.Trace != trace {
		t.Fatalf("unsafe values reached the diagnostic: %+v", unsafe)
	}
	transient := protocol.DescribeDiagnosticFailure("NETWORK_TIMEOUT", "downloading", trace)
	if !transient.Valid() || !transient.Retryable || transient.Code != "NETWORK_TIMEOUT" || transient.Stage != "downloading" {
		t.Fatalf("transient failure lost its context: %+v", transient)
	}
	transient.Action = "fixture@example.test"
	if transient.Valid() {
		t.Fatal("unapproved user action passed validation")
	}
}

func TestSupportScopePurgingAndRecovery(t *testing.T) {
	cfg := Config{Mode: "all", Demo: true, DataDir: t.TempDir(), Model: "synthetic"}
	if endpoint := os.Getenv("YUE_TEST_S3_ENDPOINT"); endpoint != "" {
		cfg.S3 = &artifactstore.S3Config{Endpoint: endpoint, Bucket: "yue-test-artifacts", Region: "us-east-1",
			AccessKey: "local-test-access", SecretKey: "local-test-secret"}
	}
	s := openTestServer(t, cfg)
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	anon := h.Client()
	login := func(account, code string) *http.Client {
		c := *anon
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	makeDevice := func(name string) (string, *http.Client, protocol.DeviceToken) {
		t.Helper()
		pass := protocol.Token()
		if err := s.Bootstrap(name, name, pass, 10000); err != nil {
			t.Fatal(err)
		}
		var tenant, member string
		if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE name=$1 AND role='admin'", name).Scan(&tenant, &member); err != nil {
			t.Fatal(err)
		}
		device := protocol.DeviceToken{Device: uuid.NewString(), Token: protocol.Token()}
		if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
			VALUES($1,$2,$3,$4,'windows','26100.4349','x64',$5,$6,$7)`,
			device.Device, tenant, member, name, protocol.Version, protocol.SHA([]byte(device.Token)), time.Now().Unix()+3600); err != nil {
			t.Fatal(err)
		}
		return tenant, login(name, pass), device
	}
	tenant, owner, device := makeDevice("Support A")
	_, otherOwner, otherDevice := makeDevice("Support B")
	operatorCode := protocol.Token()
	if err := s.AddSupportOperator(tenant, "Case operator", operatorCode, ""); err != nil {
		t.Fatal(err)
	}
	operator := login("Case operator", operatorCode)
	var identity struct {
		Member string `json:"member_id"`
	}
	requestPreview(t, operator, h.URL, "GET", "/api/v1/me", "", nil, 200, &identity)
	method := func(c *http.Client, verb, path string, data any, status int, dst any) string {
		t.Helper()
		return requestPreview(t, c, h.URL, verb, path, "", data, status, dst)
	}
	lease := func(d protocol.DeviceToken) protocol.Task {
		t.Helper()
		var envelope protocol.Lease
		requestPreview(t, anon, h.URL, "POST", "/api/v1/devices/"+d.Device+"/tasks/lease", d.Token, nil, 200, &envelope)
		tk, err := envelope.Verify(s.signer.PublicKey(), d.Device)
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	event := func(d protocol.DeviceToken, tk protocol.Task, state string, checks *protocol.Validation, status int) {
		t.Helper()
		body := map[string]any{"lease_generation": tk.Generation, "event_id": uuid.NewString(), "state": state, "stage": state}
		if state == "failed" {
			body["error_code"] = "SAMPLE_SKILL_MISSING"
		}
		if checks != nil {
			body["validation"] = checks
		}
		requestPreview(t, anon, h.URL, "POST", "/api/v1/tasks/"+tk.ID+"/events", d.Token, body, status, nil)
	}
	root := "/api/v1/support/cases"
	newCase := func(c *http.Client, d protocol.DeviceToken) supportCase {
		t.Helper()
		method(c, "POST", "/api/v1/devices/"+d.Device+"/tasks", map[string]any{"action": "probe", "reason": "synthetic fixture", "payload": map[string]string{}}, 200, nil)
		tk := lease(d)
		event(d, tk, "failed", nil, 200)
		var out supportCase
		method(c, "POST", root, map[string]string{"source_task_id": tk.ID}, 201, &out)
		if out.Status != "open" || out.Error != "SAMPLE_SKILL_MISSING" {
			t.Fatalf("unexpected case %+v", out)
		}
		return out
	}
	assigned, unassigned, other := newCase(owner, device), newCase(owner, device), newCase(otherOwner, otherDevice)
	assignedPath, unassignedPath, otherPath := root+"/"+assigned.ID, root+"/"+unassigned.ID, root+"/"+other.ID
	method(owner, "GET", otherPath, nil, 404, nil)
	method(operator, "GET", assignedPath, nil, 404, nil)
	method(operator, "GET", assignedPath+"/audit-events", nil, 404, nil)
	method(operator, "GET", otherPath+"/diagnostics", nil, 404, nil)
	method(otherOwner, "POST", otherPath+"/grant", map[string]any{"operator_id": identity.Member, "reason": "invalid tenant", "expires_in_hours": 1}, 404, nil)
	grant := map[string]any{"operator_id": identity.Member, "reason": "approved for first case", "expires_in_hours": 1}
	method(owner, "POST", assignedPath+"/grant", grant, 200, nil)
	method(operator, "GET", assignedPath, nil, 200, nil)
	method(operator, "GET", unassignedPath, nil, 404, nil)
	method(operator, "GET", unassignedPath+"/diagnostics", nil, 404, nil)
	method(operator, "POST", unassignedPath+"/collect", map[string]string{"profile": "environment", "reason": "wrong scope"}, 404, nil)
	var caseAudit auditPage
	method(operator, "GET", assignedPath+"/audit-events", nil, 200, &caseAudit)
	if len(caseAudit.Items) != 2 || caseAudit.Items[0].ObjectID != assigned.ID ||
		caseAudit.Items[0].Reason == nil || *caseAudit.Items[0].Reason != "approved for first case" {
		t.Fatalf("assigned case audit: %+v", caseAudit)
	}
	method(operator, "GET", otherPath+"/audit-events", nil, 404, nil)
	method(operator, "GET", unassignedPath+"/audit-events", nil, 404, nil)
	method(operator, "GET", "/api/v1/tenant/audit-events", nil, 403, nil)
	method(operator, "POST", "/api/v1/tenant/exports", map[string]any{"kind": "audit", "start_at": nil, "end_at": nil}, 403, nil)
	method(owner, "GET", "/api/v1/tenant/audit-events?action=support.audit.read", nil, 200, &caseAudit)
	if len(caseAudit.Items) != 1 || caseAudit.Items[0].Actor != identity.Member || caseAudit.Items[0].ObjectID != assigned.ID {
		t.Fatalf("case read did not leave its audit record: %+v", caseAudit)
	}
	var summary struct {
		Items []struct {
			Total int `json:"total"`
		}
	}
	method(owner, "GET", "/api/v1/support/failures", nil, 200, &summary)
	if len(summary.Items) != 1 || summary.Items[0].Total != 2 {
		t.Fatalf("failure group %+v", summary)
	}
	method(operator, "GET", "/api/v1/support/failures", nil, 200, &summary)
	if len(summary.Items) != 1 || summary.Items[0].Total != 1 {
		t.Fatalf("operator aggregate exposed other cases %+v", summary)
	}
	collect := func(c *http.Client, casePath string, d protocol.DeviceToken) diagnosticPackage {
		t.Helper()
		method(c, "POST", casePath+"/collect", map[string]string{"profile": "environment", "reason": "synthetic fixture"}, 201, nil)
		tk := lease(d)
		if tk.Action != "collect_diagnostics" || tk.Profile != "environment" || !strings.HasSuffix(casePath, tk.SupportCase) {
			t.Fatalf("invalid signed task %+v", tk)
		}
		event(d, tk, "running", nil, 200)
		path := "/api/v1/tasks/" + tk.ID + "/diagnostics"
		contextPath := path + "?lease_generation=" + strconv.Itoa(tk.Generation)
		var failure protocol.DiagnosticFailure
		requestPreview(t, anon, h.URL, "GET", contextPath, otherDevice.Token, nil, 409, nil)
		requestPreview(t, anon, h.URL, "GET", path+"?lease_generation="+strconv.Itoa(tk.Generation+1), d.Token, nil, 409, nil)
		requestPreview(t, anon, h.URL, "GET", contextPath, d.Token, nil, 200, &failure)
		if failure != assigned.Failure || failure.Code != "SAMPLE_SKILL_MISSING" || failure.Trace != assigned.Source {
			t.Fatalf("diagnostic not scoped to the original failure: %+v", failure)
		}
		requestPreview(t, anon, h.URL, "POST", path, d.Token, map[string]any{"lease_generation": tk.Generation, "report": map[string]string{"path": "arbitrary.local"}}, 400, nil)
		report := protocol.DiagnosticReport{Schema: 1, Profile: "environment", OS: "windows", Arch: "x64", Build: "26100.4349", Deployer: protocol.Version, Precheck: "candidate"}
		requestPreview(t, anon, h.URL, "POST", path, d.Token, map[string]any{"lease_generation": tk.Generation, "report": report}, 400, nil)
		report.Schema, report.DiagnosticFailure = protocol.DiagnosticSchema, &failure
		input := map[string]any{"lease_generation": tk.Generation, "report": report}
		var created diagnosticPackage
		requestPreview(t, anon, h.URL, "POST", path, otherDevice.Token, input, 409, nil)
		wrong := report
		otherFailure := protocol.DescribeDiagnosticFailure(failure.Code, failure.Stage, uuid.NewString())
		wrong.DiagnosticFailure = &otherFailure
		requestPreview(t, anon, h.URL, "POST", path, d.Token, map[string]any{"lease_generation": tk.Generation, "report": wrong}, 400, nil)
		requestPreview(t, anon, h.URL, "POST", path, d.Token, input, 201, &created)
		requestPreview(t, anon, h.URL, "POST", path, d.Token, input, 200, nil)
		event(d, tk, "succeeded", nil, 200)
		return created
	}
	pkg := collect(operator, assignedPath, device)
	pkgPath := assignedPath + "/diagnostics/" + pkg.ID
	ticket := struct {
		URL string `json:"archive_url"`
	}{}
	reason := map[string]string{"reason": "review case diagnostics"}
	method(operator, "POST", pkgPath+"/download-ticket", reason, 200, &ticket)
	download := strings.TrimPrefix(ticket.URL, h.URL)
	method(owner, "GET", download, nil, 404, nil)
	content := method(operator, "GET", download, nil, 200, nil)
	if protocol.SHA([]byte(content)) != pkg.Digest || strings.Contains(content, "path") || !strings.Contains(content, assigned.Failure.Action) ||
		!strings.Contains(content, `"retryable":false`) || !strings.Contains(content, assigned.Source) {
		t.Fatalf("unexpected package contents %q", content)
	}
	method(owner, "POST", assignedPath+"/revoke-grant", map[string]string{"operator_id": identity.Member, "reason": "revoke scope"}, 200, nil)
	method(operator, "GET", download, nil, 404, nil)
	method(owner, "POST", pkgPath+"/download-ticket", reason, 200, &ticket)
	download = strings.TrimPrefix(ticket.URL, h.URL)
	method(owner, "DELETE", pkgPath, map[string]string{"reason": "delete early"}, 200, nil)
	method(owner, "GET", download, nil, 410, nil)
	method(owner, "POST", pkgPath+"/download-ticket", reason, 410, nil)
	expired := collect(owner, assignedPath, device)
	if _, err := s.DB.Exec("UPDATE support_diagnostic_packages SET expires=$1 WHERE id=$2", time.Now().Unix()-1, expired.ID); err != nil {
		t.Fatal(err)
	}
	method(owner, "POST", assignedPath+"/diagnostics/"+expired.ID+"/download-ticket", reason, 410, nil)
	if err := s.pruneSupport(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	for _, rec := range []diagnosticPackage{pkg, expired} {
		if file, err := s.blobs.Open(t.Context(), rec.ID, rec.Digest); err == nil {
			file.Close()
			t.Fatal("purged diagnostic retained in storage")
		}
		var count int
		if err := s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE tenant=$1 AND target=$2 AND action='support.diagnostic.purged'",
			tenant, rec.ID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("purge audit count %d error %v", count, err)
		}
	}
	var status supportCase
	method(owner, "GET", assignedPath, nil, 200, &status)
	if status.Status != "open" || status.Verified != nil {
		t.Fatalf("mere diagnostics marked recovered: %+v", status)
	}
	method(owner, "POST", assignedPath+"/verify", map[string]string{"reason": "retest"}, 201, nil)
	check := lease(device)
	event(device, check, "running", nil, 200)
	event(device, check, "succeeded", &protocol.Validation{Installed: "passed", Launch: "passed"}, 400)
	method(owner, "GET", assignedPath, nil, 200, &status)
	if status.Status != "verification_pending" || status.Verified != nil {
		t.Fatalf("partial verification accepted: %+v", status)
	}
	all := &protocol.Validation{Installed: "passed", Launch: "passed", Tools: "passed", Business: "passed"}
	event(device, check, "succeeded", all, 409)
	settleFixtureSample(t, s, device.Device, check.ID)
	event(device, check, "succeeded", all, 200)
	method(owner, "GET", assignedPath, nil, 200, &status)
	if status.Status != "recovered" || status.Verified == nil {
		t.Fatalf("verified recovery missing %+v", status)
	}
	if _, err := s.DB.Exec("UPDATE support_case_grants SET expires=1 WHERE support_case=$1 AND operator=$2", assigned.ID, identity.Member); err != nil {
		t.Fatal(err)
	}
	method(operator, "GET", assignedPath+"/audit-events", nil, 404, nil)

}
