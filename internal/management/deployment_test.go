package management

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDeploymentAttemptTracksTrustedEvidence(t *testing.T) {
	const build = "26100.4349"
	const model = "deployment-fixture"
	price := ledger.Price{ID: "fixture-deployment", Input: "1.00", Cached: "0.10", Output: "1.00"}
	downloads := t.TempDir()
	if err := os.WriteFile(filepath.Join(downloads, deploymentInstallers["windows-x64"]), []byte("disposable installer fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir(), Downloads: downloads,
		Model: model, Price: price, InputLimit: 256, OutputLimit: 32})
	adminCode, outsideCode := protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Deployment tenant", "Admin", adminCode, 1000000); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Outside tenant", "Outside admin", outsideCode, 1000000); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL, s.Config.GatewayURL = server.URL, server.URL
	anonymous := server.Client()
	login := func(account, code string) *http.Client {
		t.Helper()
		client := *anonymous
		client.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &client, server.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &client
	}
	admin, outside := login("admin", adminCode), login("Outside admin", outsideCode)
	var invitation struct {
		URL string `json:"invitation_url"`
	}
	requestPreview(t, admin, server.URL, "POST", "/preview/invites", "", map[string]string{"name": "Test member", "role": "member"}, 201, &invitation)
	_, token, ok := strings.Cut(invitation.URL, "#invite=")
	if !ok {
		t.Fatal("no invitation")
	}
	memberCode := protocol.Token()
	requestPreview(t, anonymous, server.URL, "POST", "/preview/accept-invite", "", map[string]string{"invite": token, "code": memberCode}, 200, nil)
	member := login("Test member", memberCode)
	var tenant, administrator string
	if err := s.DB.QueryRow(`SELECT t.id,m.id FROM tenants t JOIN members m ON m.tenant=t.id
		WHERE t.name='Deployment tenant' AND m.role='admin'`).Scan(&tenant, &administrator); err != nil {
		t.Fatal(err)
	}
	deployer := uuid.NewString()
	manifest, _ := json.Marshal(protocol.ReleaseManifest{Model: model, Price: price.ID, Spec: protocol.ReleaseSpec{Deployer: deployer,
		Support: []protocol.OSSupport{{OS: "windows", Arch: "x64", Builds: []string{build}}}},
		Components: []protocol.Artifact{{ID: deployer, Version: protocol.Version}}})
	releaseID := uuid.NewString()
	execFixture(t, s.DB, `INSERT INTO releases(id,tenant,version,state,manifest,signature,digest,created,creator)
		VALUES($1,$2,'fixture','approved',$3,'fixture','fixture',$4,$5)`, releaseID, tenant, manifest, time.Now().Unix(), administrator)
	getOptions := func(portal *http.Client) []deploymentOption {
		t.Helper()
		var result struct {
			Items []deploymentOption `json:"items"`
		}
		requestPreview(t, portal, server.URL, "GET", "/api/v1/deployment-options", "", nil, 200, &result)
		if len(result.Items) != 3 || result.Items[0].Target != "windows-x64" {
			t.Fatalf("unexpected platform options: %+v", result.Items)
		}
		return result.Items
	}
	options := getOptions(member)
	if !slices.Equal(options[0].Builds, []string{build}) || options[0].Installer != "preview" || options[0].RuntimeBytes <= 0 ||
		options[1].Installer != "external" || len(options[1].Builds) != 0 {
		t.Fatalf("unexpected guided platform options: %+v", options)
	}
	if other := getOptions(outside); len(other[0].Builds) != 0 {
		t.Fatalf("options exposed another enterprise's approved builds: %+v", other)
	}
	execFixture(t, s.DB, "UPDATE releases SET state='revoked' WHERE id=$1", releaseID)
	if revoked := getOptions(member); len(revoked[0].Builds) != 0 || revoked[0].Installer != "preview" {
		t.Fatalf("revoked build stayed approved or removed enrollment installer: %+v", revoked)
	}
	execFixture(t, s.DB, "UPDATE releases SET state='approved' WHERE id=$1", releaseID)

	type start struct {
		ID       string `json:"attempt_id"`
		Code     string `json:"code"`
		Download string `json:"download_url"`
		Bound    bool   `json:"bound"`
	}
	begin := func(slot, target string) start {
		t.Helper()
		var result start
		requestPreview(t, member, server.URL, "POST", "/api/v1/deployment-attempts", "", map[string]string{"slot": slot, "target": target}, 200, &result)
		return result
	}
	const summaryPath = "/api/v1/tenant/deployment-funnel"
	type deploymentReport struct {
		Summary    deploymentSummary
		Cumulative deploymentCumulative    `json:"self_service_cumulative"`
		Invited    int                     `json:"invited_members"`
		Items      []deploymentObservation `json:"items"`
	}
	report := func(client *http.Client) deploymentReport {
		t.Helper()
		var value deploymentReport
		requestPreview(t, client, server.URL, "GET", summaryPath, "", nil, 200, &value)
		return value
	}
	slot := uuid.NewString()
	started := begin(slot, "windows-x64")
	if started.Code == "" || started.Download == "" || begin(slot, "windows-x64") != started {
		t.Fatal("multiple attempts for repeated clicks")
	}
	requestPreview(t, member, server.URL, "HEAD", started.Download, "", nil, 200, nil)
	if r := report(admin); r.Invited != 1 || r.Summary.Started != 0 {
		t.Fatalf("invitation or HEAD count: %+v", r)
	}
	requestPreview(t, outside, server.URL, "GET", started.Download, "", nil, 404, nil)
	for range 2 {
		if body := requestPreview(t, member, server.URL, "GET", started.Download, "", nil, 200, nil); body != "disposable installer fixture" {
			t.Fatal("tracked route changed installer bytes")
		}
	}
	const precheckPath = "/api/v1/deployment-precheck"
	detailPath := "/api/v1/deployment-attempts/" + started.ID
	detail := func(client *http.Client) deploymentAttemptStatus {
		t.Helper()
		var result deploymentAttemptStatus
		if body := requestPreview(t, client, server.URL, "GET", detailPath, "", nil, 200, &result); strings.Contains(body, started.Code) {
			t.Fatal("deployment detail returned the continuation credential")
		}
		return result
	}
	requestPreview(t, anonymous, server.URL, "GET", detailPath, started.Code, nil, 401, nil)
	requestPreview(t, outside, server.URL, "GET", detailPath, "", nil, 404, nil)
	check := protocol.DeploymentPrecheck{OS: "windows", Arch: "x64", Build: build, Agent: protocol.Version, Result: "blocked", Code: "DISK_SPACE_LOW",
		Account: "user", Network: "proxy"}
	expired := s.deploymentCode(started.ID, time.Now().Unix()/86400-2)
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, expired, check, 404, nil)
	invalidRoute := check
	invalidRoute.Network = "https://proxy.internal"
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, started.Code, invalidRoute, 400, nil)
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, started.Code, check, 200, nil)
	check.Code = "PROXY_AUTH_REQUIRED"
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, started.Code, check, 200, nil)
	if d := detail(member); d.Result != "blocked" || d.Code != check.Code || d.FirstCode != "DISK_SPACE_LOW" || d.Advice == "" || d.CheckedAt == "" {
		t.Fatalf("member could not distinguish current and earlier blockers: %+v", d)
	}
	if d := detail(admin); d.ID != started.ID || d.Member != "Test member" || d.Device != "" || d.Code != check.Code {
		t.Fatalf("administrator could not find the member's attempt: %+v", d)
	}
	check.Result, check.Code = "candidate", ""
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, started.Code, check, 200, nil)
	if d := detail(member); d.Result != "candidate" || d.Code != "" || d.Advice != "" || d.FirstCode != "DISK_SPACE_LOW" {
		t.Fatalf("recovering from a blocker left a misleading current diagnostic: %+v", d)
	}
	var originalCode string
	if err := s.DB.QueryRow("SELECT precheck_code FROM deployment_attempts WHERE id=$1", started.ID).Scan(&originalCode); err != nil || originalCode != "DISK_SPACE_LOW" {
		t.Fatalf("recovered attempt lost its original blocker: %q, %v", originalCode, err)
	}
	wrongPlatform := begin(slot, "macos-x64")
	var unsupported protocol.DeploymentPrecheck
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, wrongPlatform.Code, check, 200, &unsupported)
	if unsupported.Result != "unsupported" || unsupported.Code != "INSTALLER_TARGET_MISMATCH" {
		t.Fatal("wrong platform entered supported handling")
	}
	mac := protocol.DeploymentPrecheck{OS: "macos", Arch: "x64", Build: "23H100", Agent: protocol.Version, Result: "candidate"}
	requestPreview(t, anonymous, server.URL, "POST", precheckPath, wrongPlatform.Code, mac, 200, nil)
	var deniedBinding protocol.DeviceAuthorization
	requestPreviewKey(t, anonymous, server.URL, "POST", "/api/v1/device-authorizations", "", uuid.NewString(),
		map[string]string{"device_alias": "Mac fixture", "os": mac.OS, "arch": mac.Arch, "os_build": mac.Build, "agent_version": protocol.Version,
			"code_challenge_method": "S256", "code_challenge": protocol.Challenge(protocol.Token())}, 201, &deniedBinding,
		map[string]string{protocol.DeploymentCodeHeader: wrongPlatform.Code})
	requestPreview(t, member, server.URL, "POST", "/api/v1/device-authorizations/confirm", "",
		map[string]string{"authorization_id": deniedBinding.ID, "user_code": deniedBinding.UserCode, "decision": "deny"}, 200, nil)
	requestPreview(t, outside, server.URL, "POST", summaryPath+"/"+wrongPlatform.ID+"/assistance", "",
		map[string]string{"kind": "manual_install", "reason": "scope test"}, 404, nil)
	requestPreview(t, admin, server.URL, "POST", summaryPath+"/"+wrongPlatform.ID+"/assistance", "",
		map[string]string{"kind": "manual_install", "reason": "isolated IT test"}, 200, nil)
	requestPreview(t, member, server.URL, "GET", summaryPath, "", nil, 403, nil)

	issue := func() protocol.DeviceToken {
		t.Helper()
		verifier := protocol.Token()
		var auth protocol.DeviceAuthorization
		requestPreviewKey(t, anonymous, server.URL, "POST", "/api/v1/device-authorizations", "", uuid.NewString(),
			map[string]string{"device_alias": "Fixture", "os": "windows", "arch": "x64", "os_build": build, "agent_version": protocol.Version,
				"code_challenge_method": "S256", "code_challenge": protocol.Challenge(verifier)}, 201, &auth, map[string]string{protocol.DeploymentCodeHeader: started.Code})
		confirm := map[string]string{"authorization_id": auth.ID, "user_code": auth.UserCode, "decision": "approve"}
		requestPreview(t, outside, server.URL, "POST", "/api/v1/device-authorizations/confirm", "", confirm, 404, nil)
		requestPreview(t, admin, server.URL, "POST", "/api/v1/device-authorizations/confirm", "", confirm, 404, nil)
		requestPreview(t, member, server.URL, "POST", "/api/v1/device-authorizations/confirm", "", confirm, 200, nil)
		var device protocol.DeviceToken
		requestPreview(t, anonymous, server.URL, "POST", "/api/v1/device-authorizations/token", "",
			map[string]string{"device_code": auth.DeviceCode, "code_verifier": verifier}, 200, &device)
		return device
	}
	lost := issue()
	if report(admin).Summary.Stages["device_bound"] != 0 {
		t.Fatal("server token issuance counted as a device observation")
	}
	device := issue()
	requestPreview(t, anonymous, server.URL, "GET", "/api/v1/devices/"+lost.Device+"/runtime-policy", lost.Token, nil, 401, nil)
	base := "/api/v1/devices/" + device.Device
	beat := protocol.HeartbeatInput{Sequence: 1, Agent: protocol.Version, Build: build, Observed: protocol.WireTime(time.Now()),
		Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{})}
	requestPreview(t, anonymous, server.URL, "POST", base+"/heartbeat", device.Token, beat, 200, nil)
	if d := detail(admin); d.Device != device.Device || d.DeviceAlias != "Fixture" {
		t.Fatalf("administrator could not correlate the bound device: %+v", d)
	}
	if result := begin(slot, "windows-x64"); result.ID != started.ID || !result.Bound || result.Code != "" {
		t.Fatal("completed binding left its pairing code available")
	}
	var task struct {
		ID string `json:"task_id"`
	}
	requestPreview(t, member, server.URL, "POST", base+"/tasks", "", map[string]any{"action": "install_client", "reason": "demo install", "payload": map[string]string{}}, 200, &task)
	var lease protocol.Lease
	requestPreview(t, anonymous, server.URL, "POST", base+"/tasks/lease", device.Token, nil, 200, &lease)
	var leased protocol.Task
	if err := json.Unmarshal(lease.Task, &leased); err != nil || leased.ID != task.ID {
		t.Fatalf("no expected lease: %v", err)
	}
	requestPreview(t, anonymous, server.URL, "POST", "/api/v1/tasks/"+task.ID+"/events", device.Token,
		protocol.TaskEventInput{Generation: leased.Generation, Sequence: 1, ID: uuid.NewString(), State: "succeeded", Stage: "completed",
			Occurred: protocol.WireTime(time.Now())}, 200, nil)
	var modelKey protocol.DeviceToken
	requestPreview(t, anonymous, server.URL, "POST", base+"/model-credentials", device.Token, map[string]any{}, 200, &modelKey)
	inference := map[string]any{"model": model, "input": "synthetic deployment acceptance", "stream": false}
	run := uuid.NewString()
	requestPreviewKey(t, anonymous, server.URL, "POST", "/gateway/v1/responses", modelKey.Token, uuid.NewString(), inference, 200, nil,
		map[string]string{protocol.SampleRunHeader: run})
	stamp := protocol.WireTime(time.Now())
	layer := protocol.ValidationLayer{Status: "passed", Evidence: "automatic", VerifiedAt: &stamp}
	beat.Sequence, beat.Observed = 2, stamp
	beat.Client, beat.Config = protocol.OptionalString(protocol.Codex), protocol.OptionalString(protocol.SHA([]byte("fixture config")))
	beat.Validation = protocol.ValidationLayers{Installation: layer, Launch: layer, ToolChain: layer, Business: layer}
	requestPreview(t, anonymous, server.URL, "POST", base+"/heartbeat", device.Token, beat, 200, nil)
	if report(admin).Summary.Stages["business_verified"] != 0 {
		t.Fatal("sample passed without its settled run receipt")
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"object":"response","id":"resp_fixture","model":%q,"status":"completed","output":[],"usage":{"input_tokens":12,"output_tokens":5,"total_tokens":17,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0}}}`, model)
	}))
	defer upstream.Close()
	gateway, err := Open(Config{Mode: "gateway", DataDir: s.Config.DataDir, PostgresURL: s.Config.PostgresURL, Model: model, Price: price,
		Upstream: upstream.URL + "/responses", UpstreamKey: protocol.Token(), InputLimit: 256, OutputLimit: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	gateway.upstreamHTTP = upstream.Client()
	provider := httptest.NewServer(gateway.Handler())
	defer provider.Close()
	requestPreview(t, provider.Client(), provider.URL, "POST", "/gateway/v1/responses", modelKey.Token, inference, 200, nil)
	beat.Sequence++
	requestPreviewKey(t, anonymous, server.URL, "POST", base+"/heartbeat", device.Token, uuid.NewString(), beat, 200, nil,
		map[string]string{protocol.SampleRunHeader: run})
	requestPreview(t, admin, server.URL, "POST", summaryPath+"/"+started.ID+"/assistance", "",
		map[string]string{"kind": "admin_intervention", "reason": "cannot reclassify verified attempts"}, 409, nil)
	requestPreview(t, anonymous, server.URL, "POST", "/gateway/v1/responses", modelKey.Token, inference, 200, nil)
	requestPreviewKey(t, provider.Client(), provider.URL, "POST", "/gateway/v1/responses", modelKey.Token, uuid.NewString(), inference, 200, nil,
		map[string]string{protocol.SampleRunHeader: uuid.NewString()})
	if report(admin).Summary.Stages["first_real_use"] != 0 {
		t.Fatal("synthetic or marked sample request counted as real use")
	}
	requestPreview(t, provider.Client(), provider.URL, "POST", "/gateway/v1/responses", modelKey.Token, inference, 200, nil)
	got := report(admin).Summary
	if got.Started != 2 || got.Eligible != 1 || got.SelfServiceReady != 1 || got.Stages["download_started"] != 1 ||
		got.Stages["precheck_finished"] != 2 || got.Stages["business_verified"] != 1 || got.Stages["first_real_use"] != 1 ||
		got.Outcomes["blocked"] != 1 || got.Outcomes["unsupported"] != 1 || got.Outcomes["manual_install"] != 1 || got.Outcomes["user_canceled"] != 1 {
		t.Fatalf("unexpected counts: %+v", got)
	}
	if got.SelfServiceInterval == nil || math.Abs(got.SelfServiceInterval.Lower-0.2065493144) > 1e-9 {
		t.Fatalf("filtered interval %+v", got.SelfServiceInterval)
	}
	old := time.Now().AddDate(0, 0, -95).Unix()
	for _, flags := range []struct{ eligible, manual int }{{1, 1}, {0, 0}} {
		execFixture(t, s.DB, `INSERT INTO deployment_attempts(id,tenant,member,slot,target,created,started,eligible,manual_install,business_verified)
			VALUES($1,$2,$3,$4,'windows-x64',$5,$5,$6,$7,$5)`, uuid.NewString(), tenant, administrator, uuid.NewString(), old, flags.eligible, flags.manual)
	}
	full := report(admin)
	if full.Summary.Eligible != 1 || full.Cumulative.Eligible != 2 || full.Cumulative.SelfServiceReady != 1 || full.Cumulative.TargetStatus != "demonstration" ||
		full.Cumulative.Interval == nil || math.Abs(full.Cumulative.Interval.Upper-0.9054687943) > 1e-9 {
		t.Fatalf("unexpected cumulative counts or interval: %+v", full.Cumulative)
	}
	if !slices.ContainsFunc(full.Items, func(item deploymentObservation) bool {
		return item.ID == started.ID && item.Account == "user" && item.PortalRoute == "proxy"
	}) {
		t.Fatal("deployment summary did not retain the precheck categories")
	}
	if other := report(outside); other.Summary.Started != 0 || other.Cumulative.Eligible != 0 || other.Cumulative.Interval != nil {
		t.Fatal("cross-tenant count leakage")
	}
}

func TestDeploymentConfidenceIntervalAndTarget(t *testing.T) {
	if wilson95Interval(0, 0) != nil {
		t.Fatal("an empty sample produced an interval")
	}
	for _, c := range []struct {
		success, total int
		lower, upper   float64
		status         string
	}{
		{20, 20, 0.8388748419, 1, "collecting"},
		{0, 20, 0, 0.1611251581, "collecting"},
		{98, 100, 0.9299882093, 0.9944980324, "met"},
		{97, 100, 0.9154806357, 0.9897454760, "below_target"},
	} {
		interval := wilson95Interval(c.success, c.total)
		if math.Abs(interval.Lower-c.lower) > 1e-9 || math.Abs(interval.Upper-c.upper) > 1e-9 {
			t.Errorf("%d/%d produced %+v", c.success, c.total, interval)
		}
		if got := deploymentTargetStatus(c.success, c.total, false); got != c.status {
			t.Errorf("%d/%d produced %s, want %s", c.success, c.total, got, c.status)
		}
	}
	if deploymentTargetStatus(98, 100, true) != "demonstration" {
		t.Fatal("demonstration deployment counted against the operating target")
	}
}
