package management

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestSignedReleaseAndRolloutIsolation(t *testing.T) {
	const secondary, secondaryPrice = "certified-secondary", "secondary-price"
	cfgOptions := Config{Mode: "all", Demo: true, DataDir: t.TempDir(), Model: "test-model", Price: ledger.Price{ID: "release-price"},
		ModelRoutes: []ModelRouteConfig{{Name: secondary, Display: "Secondary model", Certification: "fixture", PriceID: secondaryPrice,
			PriceEffective: "2025-01-01T00:00:00Z", InputLimit: 1024, OutputLimit: 128, InputPrice: "2", CachedPrice: "1", OutputPrice: "3"}}}
	if endpoint := os.Getenv("YUE_TEST_S3_ENDPOINT"); endpoint != "" {
		cfgOptions.S3 = &artifactstore.S3Config{Endpoint: endpoint, Bucket: "yue-test-artifacts", Region: "us-east-1",
			AccessKey: "local-test-access", SecretKey: "local-test-secret"}
	}
	s := openTestServer(t, cfgOptions)
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	production := *s
	production.Config.Demo = false
	production.Config.Upstream = "https://preview-upstream.invalid/v1/responses"
	live := httptest.NewServer(production.Handler())
	defer live.Close()
	production.Config.PublicURL, production.Config.GatewayURL = live.URL, live.URL
	anon := h.Client()
	makePortal := func(account, code string) *http.Client {
		c := *anon
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	addTenant := func(name string) (string, *http.Client, *http.Client) {
		code := protocol.Token()
		if err := s.Bootstrap(name, name, code, 10000); err != nil {
			t.Fatal(err)
		}
		var tenant string
		if err := s.DB.QueryRow("SELECT id FROM tenants WHERE name=$1", name).Scan(&tenant); err != nil {
			t.Fatal(err)
		}
		releaseCode := protocol.Token()
		if err := s.AddReleaseOperator(tenant, name+" release", releaseCode, ""); err != nil {
			t.Fatal(err)
		}
		return tenant, makePortal(name, code), makePortal(name+" release", releaseCode)
	}
	tenant, owner, publisher := addTenant("One")
	_, otherOwner, otherPublisher := addTenant("Two")
	call := func(method, path string, body any, status int, result any) {
		t.Helper()
		requestPreview(t, publisher, h.URL, method, "/api/v1/platform"+path, "", body, status, result)
	}
	mutate := func(path string, body any, status int, version int64, result any) string {
		t.Helper()
		return requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform"+path, "", uuid.NewString(), body, status, result,
			map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(version, 10))})
	}
	bindTarget := func(portal *http.Client, name, osName, arch, build string) protocol.DeviceToken {
		t.Helper()
		verifier := protocol.Token()
		var a protocol.DeviceAuthorization
		requestPreview(t, anon, h.URL, "POST", "/api/v1/device-authorizations", "", map[string]string{
			"device_alias": name, "os": osName, "os_build": build, "arch": arch, "agent_version": protocol.Version,
			"code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256",
		}, 201, &a)
		confirm := map[string]string{"authorization_id": a.ID, "user_code": a.UserCode, "decision": "approve"}
		requestPreview(t, publisher, h.URL, "POST", "/api/v1/device-authorizations/confirm", "", confirm, 403, nil)
		requestPreview(t, portal, h.URL, "POST", "/api/v1/device-authorizations/confirm", "", confirm, 200, nil)
		var device protocol.DeviceToken
		requestPreview(t, anon, h.URL, "POST", "/api/v1/device-authorizations/token", "", map[string]string{
			"device_code": a.DeviceCode, "code_verifier": verifier,
		}, 200, &device)
		return device
	}
	bind := func(portal *http.Client, name string) protocol.DeviceToken {
		return bindTarget(portal, name, "windows", "x64", "26100.4349")
	}
	put := func(path string, contents []byte, status int) {
		t.Helper()
		req, err := http.NewRequest("PUT", path, bytes.NewReader(contents))
		if err != nil {
			t.Fatal(err)
		}
		res, err := anon.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("upload HTTP %d, want %d", res.StatusCode, status)
		}
	}
	register := func(kind, version, sum string, length int64) artifactCreation {
		var entry artifactCreation
		call("POST", "/artifacts", artifactInput{Kind: kind, Name: kind, Version: version, Source: "fixture",
			License: "fixture", Digest: sum, Size: length}, 201, &entry)
		return entry
	}
	upload := func(kind, version string, body []byte) protocol.Artifact {
		entry := register(kind, version, protocol.SHA(body), int64(len(body)))
		var status struct {
			State string `json:"status"`
		}
		requestPreview(t, publisher, h.URL, "GET", "/api/v1/uploads/"+entry.Artifact.ID, "", nil, 200, &status)
		if status.State != "verifying" {
			t.Fatalf("unexpected pending upload %s", status.State)
		}
		if kind == "deployer" {
			put(entry.Upload.URL+"invalid", body, 403)
			put(entry.Upload.URL, bytes.Repeat([]byte{'a'}, len(body)), 422)
		}
		put(entry.Upload.URL, body, 204)
		put(entry.Upload.URL, body, 409)
		requestPreview(t, publisher, h.URL, "GET", "/api/v1/uploads/"+entry.Artifact.ID, "", nil, 200, &status)
		if status.State != "verified" {
			t.Fatalf("unexpected completed upload %s", status.State)
		}
		var result protocol.Artifact
		call("GET", "/artifacts/"+entry.Artifact.ID, nil, 200, &result)
		if result.Status != "verified" || result.RecordVersion != 2 {
			t.Fatalf("unexpected verified artifact %+v", result)
		}
		return result
	}
	approve := func(a protocol.Artifact, report string) {
		input := map[string]any{"expected_sha256": a.SHA256, "test_report_ids": []string{report}, "reason": "fixtures reviewed"}
		mutate("/artifacts/"+a.ID+"/approve", input, 409, 1, nil)
		mutate("/artifacts/"+a.ID+"/approve", input, 200, a.RecordVersion, nil)
	}
	memberCode := protocol.Token()
	if _, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,$3,'member',$4)",
		uuid.NewString(), tenant, "Second pilot member", protocol.SHA([]byte(memberCode))); err != nil {
		t.Fatal(err)
	}
	member := makePortal("Second pilot member", memberCode)
	d1, d2, d3, dOther := bind(owner, "A"), bind(owner, "B"), bind(member, "C"), bind(otherOwner, "D")
	configuration := []byte(j(protocol.ManagedConfiguration{Schema: 1, Adapter: protocol.Adapter, Model: s.Config.Model, Sandbox: "workspace-write"}))
	cfg := upload("configuration", "1", configuration)
	deployer := upload("deployer", protocol.Version, []byte("synthetic installer"))
	pin, _ := protocol.RuntimeFor("windows", "x64")
	client := register("client", protocol.Codex, pin.SHA256, pin.Size).Artifact
	// Native smoke supplies the 196 MB official archive. This unit fixture
	// seeds its verified metadata so the remaining gates can run offline.
	if _, err := s.DB.Exec("UPDATE release_artifacts SET integrity=$1,state='verified',record_version=2 WHERE id=$2", pin.Integrity, client.ID); err != nil {
		t.Fatal(err)
	}
	client.RecordVersion = 2
	support := []protocol.OSSupport{{OS: "windows", Arch: "x64", Builds: []string{"26100.4349", "26100.4350", "26100.4351"}}}
	evidence := protocol.CompatibilityEvidence{Schema: 1, Kind: "compatibility", Synthetic: true, Outcome: "passed",
		Reference: "synthetic tests", Model: s.Config.Model, Price: s.Config.Price.ID, ArtifactSHAs: []string{cfg.SHA256, deployer.SHA256, client.SHA256},
		Support: support, Checks: []string{"artifact_signature", "business_sample"}}
	report := upload("test_report", "1", []byte(j(evidence)))
	var skills struct {
		Items []struct {
			Version string `json:"skill_version_id"`
		}
	}
	requestPreviewKey(t, owner, h.URL, "GET", "/api/v1/skills", "", uuid.NewString(), nil, 200, &skills, map[string]string{"Accept": skillDirectoryMedia})
	skillVersion := skills.Items[0].Version
	releaseSpec := protocol.ReleaseSpec{Version: "1.0.0", Deployer: deployer.ID, Clients: []string{client.ID},
		ConfigArtifact: cfg.ID, ConfigSchema: 1, Adapters: []protocol.AdapterVersion{{ID: protocol.Adapter, Version: protocol.Codex}},
		Support: support, Skills: []string{skillVersion}, Reports: []string{report.ID}, Recovery: "managed_state_rollback", Reason: "test release"}
	call("POST", "/releases", releaseSpec, 422, nil)
	approval := map[string]any{"expected_sha256": cfg.SHA256, "test_report_ids": []string{report.ID}, "reason": "production review"}
	body := requestPreviewKey(t, publisher, live.URL, "POST", "/api/v1/platform/artifacts/"+cfg.ID+"/approve", "", uuid.NewString(), approval, 422, nil,
		map[string]string{"If-Match": `"2"`})
	if !strings.Contains(body, "RELEASE_PRODUCTION_EVIDENCE_REQUIRED") {
		t.Fatalf("unexpected production approval response: %s", body)
	}
	for _, artifact := range []protocol.Artifact{cfg, deployer, client} {
		approve(artifact, report.ID)
	}
	requestPreview(t, owner, h.URL, "POST", "/api/v1/platform/releases/preview", "", releaseSpec, 403, nil)
	requestPreview(t, otherPublisher, h.URL, "POST", "/api/v1/platform/releases/preview", "", releaseSpec, 404, nil)
	var preview releasePreview
	call("POST", "/releases/preview", releaseSpec, 200, &preview)
	if !protocol.IsSHA256(preview.SHA256) || preview.Version != releaseSpec.Version || preview.Mode != protocol.ReleaseModeDemo ||
		preview.Configuration.ID != cfg.ID || len(preview.Platforms) != 1 || preview.Platforms[0].Deployer.SHA256 != deployer.SHA256 {
		t.Fatalf("unexpected release review: %+v", preview)
	}
	var created bool
	if err := s.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM releases WHERE tenant=$1 AND version=$2)", tenant, releaseSpec.Version).Scan(&created); err != nil || created {
		t.Fatalf("preview persisted a release: %v, %v", created, err)
	}
	confirmHeaders := map[string]string{"X-YUE-Release-Preview": preview.SHA256}
	revised := releaseSpec
	revised.Reason = "specification changed after review"
	body = requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform/releases", "", uuid.NewString(), revised, 412, nil, confirmHeaders)
	if !strings.Contains(body, "RELEASE_PREVIEW_CHANGED") {
		t.Fatal("edited release could use an old preview digest")
	}
	var release releaseRecord
	body = requestPreview(t, publisher, live.URL, "POST", "/api/v1/platform/releases", "", releaseSpec, 422, nil)
	if !strings.Contains(body, "RELEASE_PRODUCTION_EVIDENCE_REQUIRED") {
		t.Fatalf("unexpected production signing response: %s", body)
	}
	requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform/releases", "", uuid.NewString(), releaseSpec, 201, &release, confirmHeaders)
	call("POST", "/releases/preview", releaseSpec, 409, nil)
	stored, err := readRelease(t.Context(), s.DB, tenant, release.ID)
	if err != nil || stored.Mode != protocol.ReleaseModeDemo || release.Mode != stored.Mode {
		t.Fatalf("demo mode was not recorded: %+v, %v", stored, err)
	}
	alternateConfig := upload("configuration", "2", []byte(j(protocol.ManagedConfiguration{
		Schema: 1, Adapter: protocol.Adapter, Model: secondary, Sandbox: "workspace-write"})))
	alternateEvidence := evidence
	alternateEvidence.Model, alternateEvidence.Price = secondary, secondaryPrice
	alternateEvidence.ArtifactSHAs = []string{alternateConfig.SHA256, deployer.SHA256, client.SHA256}
	alternateReport := upload("test_report", "2", []byte(j(alternateEvidence)))
	approve(alternateConfig, alternateReport.ID)
	alternateSpec := releaseSpec
	alternateSpec.Version, alternateSpec.ConfigArtifact, alternateSpec.Reports = "2.1.0", alternateConfig.ID, []string{alternateReport.ID}
	body = requestPreview(t, publisher, h.URL, "POST", "/api/v1/platform/releases/preview", "", alternateSpec, 422, nil)
	if !strings.Contains(body, releaseModelUnavailable.code) {
		t.Fatal(body)
	}
	allowed := j([]string{makeModelID(cfgOptions.Model), makeModelID(secondary)})
	execFixture(t, s.DB, "INSERT INTO model_grant_sets(tenant,subject,model_ids) VALUES($1,'platform',$2),($1,'tenant',$2)", tenant, allowed)
	wrongPrice := alternateEvidence
	wrongPrice.Price = cfgOptions.Price.ID
	wrongReport := upload("test_report", "3", []byte(j(wrongPrice)))
	alternateSpec.Reports = []string{wrongReport.ID}
	call("POST", "/releases/preview", alternateSpec, 422, nil)
	alternateSpec.Reports = []string{alternateReport.ID}
	var alternatePreview releasePreview
	call("POST", "/releases/preview", alternateSpec, 200, &alternatePreview)
	if alternatePreview.Model != secondary || alternatePreview.Price != secondaryPrice {
		t.Fatal(alternatePreview)
	}
	var alternate releaseRecord
	requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform/releases", "", uuid.NewString(), alternateSpec, 201, &alternate,
		map[string]string{"X-YUE-Release-Preview": alternatePreview.SHA256})
	ready, err := s.releaseReady(t.Context(), s.DB, tenant, alternate.ID)
	if err != nil || ready.manifest.Model != secondary || ready.manifest.Price != secondaryPrice {
		t.Fatalf("wrong signed route or price: %+v %v", ready.manifest, err)
	}
	before := s.modelRoutes[secondary]
	repriced := before
	repriced.Price.ID = "new-secondary-price"
	s.modelRoutes[secondary] = repriced
	if _, err = s.releaseReady(t.Context(), s.DB, tenant, alternate.ID); !errors.Is(err, releaseUnavailable) {
		t.Fatalf("old release remained eligible after a price change: %v", err)
	}
	if _, err = s.releaseReady(t.Context(), s.DB, tenant, release.ID); err != nil {
		t.Fatalf("secondary price change affected primary release: %v", err)
	}
	s.modelRoutes[secondary] = before
	execFixture(t, s.DB, "UPDATE model_grant_sets SET model_ids=$1 WHERE tenant=$2 AND subject='platform'",
		j([]string{makeModelID(cfgOptions.Model)}), tenant)
	if _, err = s.releaseReady(t.Context(), s.DB, tenant, alternate.ID); !errors.Is(err, releaseUnavailable) {
		t.Fatalf("revoked model remained eligible for release: %v", err)
	}
	execFixture(t, s.DB, "UPDATE model_grant_sets SET model_ids=$1 WHERE tenant=$2 AND subject='platform'", allowed, tenant)
	var targetMember string
	if err = s.DB.QueryRow("SELECT member FROM devices WHERE tenant=$1 AND id=$2", tenant, d3.Device).Scan(&targetMember); err != nil {
		t.Fatal(err)
	}
	primaryOnly := j([]string{makeModelID(cfgOptions.Model)})
	execFixture(t, s.DB, "INSERT INTO model_grant_sets(tenant,subject,model_ids) VALUES($1,$2,$3)", tenant, targetMember, primaryOnly)
	targetPath := "/releases/" + alternate.ID + "/targets?device_id=" + d1.Device + "&device_id=" + d3.Device + "&device_id=" + dOther.Device
	var choices struct{ Items []releaseTargetOption }
	call("GET", targetPath, nil, 200, &choices)
	if len(choices.Items) != 3 || !choices.Items[0].Allowed || choices.Items[1].Allowed ||
		choices.Items[1].Code != releaseTargetModelDenied.code || choices.Items[2].Code != notFound.code {
		t.Fatalf("unexpected rollout eligibility %+v", choices)
	}
	execFixture(t, s.DB, "UPDATE devices SET applied_release=$1 WHERE id=$2", release.ID, d3.Device)
	rollbackPath := "/releases/" + alternate.ID + "/rollback"
	rollbackTargets := "/releases/" + alternate.ID + "/targets?device_id=" + d3.Device + "&device_id=" + dOther.Device
	call("GET", rollbackTargets+"&rollback_scope=configuration", nil, 200, &choices)
	if choices.Items[0].Code != releaseTargetModelDenied.code || choices.Items[0].Base == nil ||
		choices.Items[0].Base.State != release.ID || choices.Items[0].Base.Version != release.Version ||
		choices.Items[1].Code != notFound.code || choices.Items[1].Base != nil {
		t.Fatalf("unexpected rollback targets %+v", choices)
	}
	call("GET", rollbackTargets+"&rollback_scope=skills", nil, 200, &choices)
	if !choices.Items[0].Allowed {
		t.Fatalf("a skill rollback incorrectly required the configuration model grant: %+v", choices.Items[0])
	}
	rollback := map[string]string{"device_id": d3.Device, "scope": "configuration", "reason": "restore configuration", "expected_release_state": release.ID}
	call("POST", rollbackPath, rollback, 409, nil)
	requestPreview(t, owner, h.URL, "GET", "/api/v1/platform"+rollbackTargets+"&rollback_scope=skills", "", nil, 403, nil)
	requestPreview(t, otherPublisher, h.URL, "POST", "/api/v1/platform"+rollbackPath, "", rollback, 404, nil)
	requestPreview(t, owner, h.URL, "GET", "/api/v1/platform"+targetPath, "", nil, 403, nil)
	requestPreview(t, otherPublisher, h.URL, "GET", "/api/v1/platform"+targetPath, "", nil, 404, nil)
	alternateRollout := map[string]any{"release_id": alternate.ID, "stage": "internal", "device_ids": []string{d3.Device}, "reason": "check current member model grant"}
	raw := requestPreview(t, publisher, h.URL, "POST", "/api/v1/platform/rollouts", "", alternateRollout, 409, nil)
	if !strings.Contains(raw, releaseTargetModelDenied.code) {
		t.Fatal(raw)
	}
	execFixture(t, s.DB, "UPDATE model_grant_sets SET model_ids=$1 WHERE tenant=$2 AND subject=$3", allowed, tenant, targetMember)
	var queuedAlternate rolloutRecord
	call("POST", "/rollouts", alternateRollout, 201, &queuedAlternate)
	memberTarget := "/releases/" + alternate.ID + "/targets?device_id=" + d3.Device + "&rollout_id=" + queuedAlternate.ID
	call("GET", memberTarget, nil, 200, &choices)
	if len(choices.Items) != 1 || choices.Items[0].Code != releaseTargetAssigned.code {
		t.Fatal(choices)
	}
	execFixture(t, s.DB, "UPDATE model_grant_sets SET model_ids=$1 WHERE tenant=$2 AND subject=$3", primaryOnly, tenant, targetMember)
	requestPreview(t, anon, h.URL, "POST", "/api/v1/devices/"+d3.Device+"/tasks/lease", d3.Token, nil, 204, nil)
	var taskCode, rolloutStatus string
	if err = s.DB.QueryRow("SELECT t.err,r.state FROM tasks t JOIN rollouts r ON r.id=t.rollout_id WHERE r.id=$1 AND t.device=$2",
		queuedAlternate.ID, d3.Device).Scan(&taskCode, &rolloutStatus); err != nil || taskCode != releaseTargetModelDenied.code || rolloutStatus != "active" {
		t.Fatalf("failed task %q rollout %q error %v", taskCode, rolloutStatus, err)
	}
	execFixture(t, s.DB, "UPDATE model_grant_sets SET model_ids=$1 WHERE tenant=$2 AND subject=$3", allowed, tenant, targetMember)
	execFixture(t, s.DB, "UPDATE skills SET department=$1 WHERE id=(SELECT skill FROM skill_versions WHERE id=$2)", uuid.NewString(), skillVersion)
	call("GET", rollbackTargets+"&rollback_scope=skills", nil, 200, &choices)
	if choices.Items[0].Code != releaseTargetSkills.code {
		t.Fatalf("rollback made a department skill visible to an unrelated member: %+v", choices.Items[0])
	}
	call("GET", rollbackTargets+"&rollback_scope=configuration", nil, 200, &choices)
	if !choices.Items[0].Allowed {
		t.Fatalf("configuration rollback was blocked by an out-of-scope skill: %+v", choices.Items[0])
	}
	execFixture(t, s.DB, "UPDATE skills SET department='' WHERE id=(SELECT skill FROM skill_versions WHERE id=$1)", skillVersion)
	rollback["expected_release_state"] = uuid.NewString()
	raw = requestPreview(t, publisher, h.URL, "POST", "/api/v1/platform"+rollbackPath, "", rollback, 409, nil)
	if !strings.Contains(raw, rollbackBaseChanged.code) {
		t.Fatal(raw)
	}
	rollback["expected_release_state"] = release.ID
	var recovery struct {
		ID string `json:"task_id"`
	}
	call("POST", rollbackPath, rollback, 201, &recovery)
	call("GET", rollbackTargets+"&rollback_scope=skills", nil, 200, &choices)
	if choices.Items[0].Code != releaseTargetBusy.code {
		t.Fatalf("rollback was eligible during an active release task: %+v", choices.Items[0])
	}
	execFixture(t, s.DB, "UPDATE model_grant_sets SET model_ids=$1 WHERE tenant=$2 AND subject=$3", primaryOnly, tenant, targetMember)
	requestPreview(t, anon, h.URL, "POST", "/api/v1/devices/"+d3.Device+"/tasks/lease", d3.Token, nil, 204, nil)
	if err = s.DB.QueryRow("SELECT err FROM tasks WHERE id=$1", recovery.ID).Scan(&taskCode); err != nil || taskCode != releaseTargetModelDenied.code {
		t.Fatalf("rollback with revoked authorization got %q, %v", taskCode, err)
	}
	execFixture(t, s.DB, "UPDATE devices SET applied_release='' WHERE id=$1", d3.Device)
	execFixture(t, s.DB, "DELETE FROM model_grant_sets WHERE tenant=$1 AND subject=$2", tenant, targetMember)
	legacy := stored.manifest
	legacy.Mode = ""
	if err = production.checkReleaseMode(t.Context(), s.DB, tenant, legacy); !errors.Is(err, releaseUnavailable) {
		t.Fatalf("legacy demonstration evidence should be unavailable: %v", err)
	}
	tx, err := s.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	eligible, err := production.deploymentEnvironment(t.Context(), tx, deploymentAttempt{Tenant: tenant, Target: "windows-x64"},
		protocol.DeploymentPrecheck{OS: "windows", Arch: "x64", Build: "26100.4349", Agent: protocol.Version})
	tx.Rollback()
	if err != nil || eligible {
		t.Fatalf("demonstration release affected production precheck: %v, %v", eligible, err)
	}
	realEvidence := evidence
	realEvidence.Synthetic, realEvidence.Reference = false, "offline fixture for production report schema"
	realReport := upload("test_report", "1", []byte(j(realEvidence)))
	legacy.Spec.Reports = []string{realReport.ID}
	if err = production.checkReleaseMode(t.Context(), s.DB, tenant, legacy); err != nil {
		t.Fatalf("valid legacy production evidence stopped working: %v", err)
	}
	formalSpec := releaseSpec
	formalSpec.Version, formalSpec.Reports = "1.0.2", legacy.Spec.Reports
	var formal releaseRecord
	requestPreview(t, publisher, live.URL, "POST", "/api/v1/platform/releases", "", formalSpec, 201, &formal)
	if formal.Mode != protocol.ReleaseModeProduction {
		t.Fatalf("production mode missing from %+v", formal)
	}
	formalStored, err := production.releaseReady(t.Context(), s.DB, tenant, formal.ID)
	if err != nil {
		t.Fatalf("production release became unavailable: %v", err)
	}
	formalStored.manifest.Mode = ""
	prior, err := protocol.SignRelease(t.Context(), formalStored.manifest, s.signer)
	if err != nil {
		t.Fatal(err)
	}
	// Store the pre-mode form to exercise lookup through an actual legacy row.
	execFixture(t, s.DB, "UPDATE releases SET manifest=$1,signature=$2,digest=$3 WHERE id=$4",
		[]byte(prior.Manifest), prior.Signature, protocol.SHA(prior.Manifest), formal.ID)
	tx, err = s.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	eligible, err = production.deploymentEnvironment(t.Context(), tx, deploymentAttempt{Tenant: tenant, Target: "windows-x64"},
		protocol.DeploymentPrecheck{OS: "windows", Arch: "x64", Build: "26100.4349", Agent: protocol.Version})
	tx.Rollback()
	if err != nil || !eligible {
		t.Fatalf("historical production release stopped qualifying: %v, %v", eligible, err)
	}
	call("POST", "/releases", releaseSpec, 409, nil)
	requestPreview(t, owner, h.URL, "GET", "/api/v1/platform/releases", "", nil, 403, nil)
	requestPreview(t, otherPublisher, h.URL, "GET", "/api/v1/platform/releases/"+release.ID, "", nil, 404, nil)
	var ro rolloutRecord
	newRollout := map[string]any{"release_id": release.ID, "stage": "internal", "reason": "test cohort", "device_ids": []string{d1.Device, dOther.Device}}
	call("POST", "/rollouts", newRollout, 404, nil)
	newRollout["device_ids"] = []string{d1.Device, d2.Device, d3.Device}
	requestPreview(t, publisher, live.URL, "POST", "/api/v1/platform/rollouts", "", newRollout, 409, nil)
	call("POST", "/rollouts", newRollout, 201, &ro)
	rolloutPath := "/rollouts/" + ro.ID
	var current rolloutRecord
	mutate(rolloutPath+"/pause", map[string]string{"reason": "hold"}, 200, ro.Version, &current)
	lease := func(d protocol.DeviceToken, code int) protocol.Task {
		t.Helper()
		var envelope protocol.Lease
		var dst any
		if code == 200 {
			dst = &envelope
		}
		requestPreview(t, anon, h.URL, "POST", "/api/v1/devices/"+d.Device+"/tasks/lease", d.Token, nil, code, dst)
		if code != 200 {
			return protocol.Task{}
		}
		task, err := envelope.Verify(s.signer.PublicKey(), d.Device)
		if err != nil || task.Release != release.ID || task.Digest != release.Digest {
			t.Fatalf("release lease %+v, error %v", task, err)
		}
		return task
	}
	lease(d1, 204)
	mutate(rolloutPath+"/resume", map[string]string{"reason": "hold"}, 422, current.Version, nil)
	evidence.Kind, evidence.ReleaseID, evidence.RolloutID = "rollout", release.ID, ro.ID
	evidence.Checks = []string{"business_sample", "wallet_reconcile"}
	gate := upload("test_report", "1", []byte(j(evidence)))
	mutate(rolloutPath+"/resume", map[string]any{"reason": "retested", "evidence_report_ids": []string{gate.ID}}, 200, current.Version, &current)
	first := lease(d1, 200)
	var locked, another string
	if err := s.DB.QueryRow(`SELECT v.skill,(SELECT v2.id FROM skill_versions v2 JOIN skills s2 ON s2.id=v2.skill
		WHERE s2.tenant=$2 AND v2.skill<>v.skill LIMIT 1) FROM skill_versions v WHERE v.id=$1`, skillVersion, tenant).Scan(&locked, &another); err != nil {
		t.Fatal(err)
	}
	selected := uuid.NewString()
	execFixture(t, s.DB, `INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,signature,created,published_at)
		SELECT $1,skill,author,'2.0.0','published',manifest,archive,signature,created,published_at FROM skill_versions WHERE id=$2`, selected, skillVersion)
	requestPreviewKey(t, owner, h.URL, "PATCH", "/api/v1/tenant/default-skills", "", uuid.NewString(),
		map[string]any{"skill_version_ids": []string{selected, another}, "reason": "curate device onboarding"}, 200, nil,
		map[string]string{"If-Match": `"1"`})
	var devicePolicy protocol.DevicePolicy
	requestPreviewKey(t, anon, h.URL, "GET", "/api/v1/devices/"+d1.Device+"/policy", d1.Token, uuid.NewString(), nil, 200, &devicePolicy,
		map[string]string{"Accept": "application/json"})
	if devicePolicy.Release == nil || *devicePolicy.Release != release.ID || len(devicePolicy.Skills) != 2 ||
		!slices.Contains(devicePolicy.Skills, skillVersion) || !slices.Contains(devicePolicy.Skills, another) {
		t.Fatalf("signed release must take priority for the same skill %s: %+v", locked, devicePolicy)
	}
	var plan protocol.SignedRelease
	planPath := "/api/v1/tasks/" + first.ID + "/release-plan?generation=" + strconv.Itoa(first.Generation)
	requestPreview(t, anon, live.URL, "GET", planPath, d1.Token, nil, 409, nil)
	requestPreview(t, anon, h.URL, "GET", planPath, dOther.Token, nil, 409, nil)
	requestPreview(t, anon, h.URL, "GET", planPath, d1.Token, nil, 200, &plan)
	if manifest, err := plan.Verify(s.signer.PublicKey(), first.Tenant, first.Release, first.Digest); err != nil || manifest.Mode != protocol.ReleaseModeDemo {
		t.Fatalf("signed demonstration mode: %q, %v", manifest.Mode, err)
	}
	tamperedMode := plan
	tamperedMode.Manifest = bytes.Replace(plan.Manifest, []byte(`"release_mode":"demonstration"`), []byte(`"release_mode":"production"`), 1)
	if _, err := tamperedMode.Verify(s.signer.PublicKey(), first.Tenant, first.Release, protocol.SHA(tamperedMode.Manifest)); err == nil {
		t.Fatal("changing the release mode passed signature verification")
	}
	plan.Manifest = json.RawMessage(strings.Replace(string(plan.Manifest), "test-model", "tampered-model", 1))
	if _, err := plan.Verify(s.signer.PublicKey(), first.Tenant, first.Release, first.Digest); err == nil {
		t.Fatal("tampered release manifest passed")
	}
	var ticket struct {
		URL string `json:"archive_url"`
	}
	ticketQuery := "/download-ticket?generation=" + strconv.Itoa(first.Generation)
	ticketInput := map[string]string{"purpose": "install", "device_id": d1.Device, "task_id": first.ID}
	requestPreview(t, anon, h.URL, "POST", "/api/v1/artifacts/"+deployer.ID+ticketQuery, d1.Token, ticketInput, 403, nil)
	requestPreview(t, anon, h.URL, "POST", "/api/v1/artifacts/"+cfg.ID+ticketQuery, d1.Token, ticketInput, 200, &ticket)
	ticketPath := strings.TrimPrefix(ticket.URL, h.URL)
	requestPreview(t, anon, h.URL, "GET", ticketPath, d2.Token, nil, 404, nil)
	if actual := requestPreview(t, anon, h.URL, "GET", ticketPath, d1.Token, nil, 200, nil); actual != string(configuration) {
		t.Fatal("downloaded configuration differs from the verified artifact")
	}
	// A pause during active work prevents new dispatch while preserving the existing lease.
	mutate(rolloutPath+"/pause", map[string]string{"reason": "hold at safety boundary"}, 200, current.Version, &current)
	lease(d2, 204)
	requestPreview(t, anon, h.URL, "GET", ticketPath, d1.Token, nil, 200, nil)
	mutate(rolloutPath+"/resume", map[string]any{"reason": "existing work safe", "evidence_report_ids": []string{gate.ID}}, 200, current.Version, &current)
	failure := func(d protocol.DeviceToken, task protocol.Task) {
		requestPreview(t, anon, h.URL, "POST", "/api/v1/tasks/"+task.ID+"/events", d.Token, map[string]any{
			"lease_generation": task.Generation, "event_id": uuid.NewString(), "state": "failed", "stage": "failed", "error_code": "RUNTIME_PROBE",
		}, 200, nil)
	}
	failure(d1, first)
	failure(d2, lease(d2, 200))
	call("GET", rolloutPath, nil, 200, &current)
	if current.Status != "paused" || current.Failed != 2 || current.Queued != 1 {
		t.Fatalf("automatic cutoff not applied %+v", current)
	}
	pausedRetry := mutate(rolloutPath+"/devices/"+d1.Device+"/retry", map[string]string{"reason": "cannot bypass the incident"}, 409, current.Version, nil)
	if !strings.Contains(pausedRetry, "ROLLOUT_RETRY_BLOCKED") {
		t.Fatalf("unexpected retry rejection while paused: %s", pausedRetry)
	}
	lease(d3, 204)
	mutate(rolloutPath+"/resume", map[string]any{"reason": "without tied report", "evidence_report_ids": []string{gate.ID}}, 422, current.Version, nil)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE devices SET build='26100.4350' WHERE id=$1", d2.Device)
	witnessCode := protocol.Token()
	exec(`INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Desktop witness','admin',$3)`,
		uuid.NewString(), tenant, protocol.SHA([]byte(witnessCode)))
	witness := makePortal("Desktop witness", witnessCode)
	releaseSpec.Version = "1.0.1"
	var nextRelease releaseRecord
	call("POST", "/releases", releaseSpec, 201, &nextRelease)
	var nextRollout rolloutRecord
	call("POST", "/rollouts", map[string]any{"release_id": nextRelease.ID, "stage": "internal", "device_ids": []string{d1.Device},
		"reason": "fixed cohort expansion"}, 201, &nextRollout)
	nextPath := "/rollouts/" + nextRollout.ID
	evidence.ReleaseID, evidence.RolloutID = nextRelease.ID, nextRollout.ID
	expansionProof := upload("test_report", "1", []byte(j(evidence)))
	leaseNext := func(d protocol.DeviceToken) protocol.Task {
		t.Helper()
		var envelope protocol.Lease
		devicePath := "/api/v1/devices/" + d.Device
		requestPreview(t, anon, h.URL, "POST", devicePath+"/tasks/lease", d.Token, nil, 200, &envelope)
		task, err := envelope.Verify(s.signer.PublicKey(), d.Device)
		if err != nil || task.Release != nextRelease.ID {
			t.Fatalf("unexpected lease %+v, error %v", task, err)
		}
		return task
	}
	reportApplied := func(d protocol.DeviceToken) {
		t.Helper()
		task := leaseNext(d)
		requestPreview(t, anon, h.URL, "POST", "/api/v1/tasks/"+task.ID+"/events", d.Token, map[string]any{
			"lease_generation": task.Generation, "event_id": uuid.NewString(), "state": "succeeded", "stage": "complete",
		}, 200, nil)
	}
	reportValidation := func(d protocol.DeviceToken, build string, sequence int64, run string) {
		t.Helper()
		beat := protocol.HeartbeatInput{Sequence: sequence, Observed: protocol.WireTime(time.Now()),
			Agent: protocol.Version, Client: protocol.OptionalString(protocol.Codex), Build: build,
			Release: protocol.OptionalString(nextRelease.ID), Config: protocol.OptionalString(protocol.SHA([]byte("fixture config"))),
			Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{
				Installed: "passed", Launch: "passed", Tools: "passed", Business: "passed"})}
		headers := map[string]string{}
		if run != "" {
			headers[protocol.SampleRunHeader] = run
		}
		requestPreviewKey(t, anon, h.URL, "POST", "/api/v1/devices/"+d.Device+"/heartbeat", d.Token, uuid.NewString(),
			beat, 200, nil, headers)
	}
	complete := func(d protocol.DeviceToken, build string) {
		t.Helper()
		reportApplied(d)
		run := uuid.NewString()
		settleFixtureSample(t, s, d.Device, run)
		reportValidation(d, build, 1, run)
	}
	advance := func(stage string, devices []string, status int) {
		t.Helper()
		var dest any
		if status == 200 {
			dest = &nextRollout
		}
		body := mutate(nextPath+"/advance", map[string]any{"next_stage": stage, "additional_device_ids": devices,
			"evidence_report_ids": []string{expansionProof.ID}, "reason": "review fixed device group"}, status, nextRollout.Version, dest)
		if status == 409 && !strings.Contains(body, "ROLLOUT_DESKTOP_WITNESS_REQUIRED") {
			t.Fatalf("expected missing desktop witness for %s, got %s", stage, body)
		}
	}
	seedDesktopEvidence := func(d protocol.DeviceToken) string {
		t.Helper()
		id, digest := uuid.NewString(), protocol.SHA([]byte("desktop rollout fixture"))
		// Submission and gateway settlement are exercised by the desktop evidence test.
		exec(`INSERT INTO desktop_sample_evidence
			(id,tenant,device,member,run,input_digest,output_sha,config_sha,skill_version,skill_sha,os,arch,build,agent,release_id,requests,charge,submitted)
			SELECT $1,tenant,id,member,$2,$3,$3,$3,$4,$3,os,arch,build,agent,applied_release,3,450,$5 FROM devices WHERE id=$6`,
			id, uuid.NewString(), digest, skillVersion, time.Now().UnixMicro(), d.Device)
		return id
	}
	approveDesktopEvidence := func(id string) {
		t.Helper()
		requestPreview(t, witness, h.URL, "POST", "/api/v1/tenant/desktop-evidence/"+id+"/review", "",
			map[string]any{"decision": "approved", "witnessed": true, "desktop_version": "26.1120.5083.0",
				"evidence_reference": "fixture-desktop-rollout", "reason": "Synthetic independent approval"}, 200, nil)
	}
	complete(d1, "26100.4349")
	pilotExportPath := nextPath + "/pilot-export"
	if body := requestPreview(t, publisher, h.URL, "POST", "/api/v1/platform"+pilotExportPath, "", struct{}{}, 409, nil); !strings.Contains(body, pilotExportEmpty.code) {
		t.Fatalf("export without a customer pilot: %s", body)
	}
	advance("customer_pilot", []string{d2.Device}, 200)
	var detail struct {
		DesktopGateRequired bool                        `json:"desktop_gate_required"`
		DesktopEnvironments []rolloutDesktopEnvironment `json:"desktop_environments"`
		Pilot               pilotProgress               `json:"pilot_progress"`
		Attention           []rolloutDeviceProblem      `json:"devices_needing_attention"`
	}
	call("GET", nextPath, nil, 200, &detail)
	if !detail.Pilot.Demonstration || detail.Pilot.Totals != (pilotCounts{Targets: 1}) ||
		len(detail.Pilot.Environments) != 1 || detail.Pilot.Environments[0].Account != "unknown" || detail.Pilot.Environments[0].PortalRoute != "unknown" {
		t.Fatalf("queued device counted as observed pilot: %+v", detail.Pilot)
	}
	exec(`INSERT INTO deployment_attempts(id,tenant,member,slot,target,created,started,device,blocked,manual_install,admin_intervention,precheck_account,precheck_portal_route)
		SELECT $1,tenant,member,$1,'windows-x64',$2,$2,id,1,1,1,'user','proxy' FROM devices WHERE id=$3`,
		uuid.NewString(), time.Now().Unix(), d2.Device)
	var expiredTask string
	if err := s.DB.QueryRow("SELECT task FROM rollout_targets WHERE rollout=$1 AND device=$2", nextRollout.ID, d2.Device).Scan(&expiredTask); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE tasks SET expires=$1 WHERE id=$2", time.Now().Unix()-1, expiredTask)
	call("GET", nextPath, nil, 200, &detail)
	if len(detail.Attention) != 1 || detail.Attention[0].Device != d2.Device || detail.Attention[0].Task != expiredTask ||
		detail.Attention[0].Status != "expired" || !detail.Attention[0].Retryable {
		t.Fatalf("expired pilot device could not be found for retry: %+v", detail.Attention)
	}
	retryPath := nextPath + "/devices/" + d2.Device + "/retry"
	retryInput := map[string]string{"reason": "employee connected after the original task expired"}
	retryHeaders := map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(nextRollout.Version, 10))}
	requestPreviewKey(t, owner, h.URL, "POST", "/api/v1/platform"+retryPath, "", uuid.NewString(), retryInput, 403, nil, retryHeaders)
	requestPreviewKey(t, otherPublisher, h.URL, "POST", "/api/v1/platform"+retryPath, "", uuid.NewString(), retryInput, 404, nil, retryHeaders)
	exec("UPDATE devices SET build='26100.4349' WHERE id=$1", d2.Device)
	mutate(retryPath, retryInput, 409, nextRollout.Version, nil)
	exec("UPDATE devices SET build='26100.4350',desired_release=$1 WHERE id=$2", release.ID, d2.Device)
	mutate(retryPath, retryInput, 409, nextRollout.Version, nil)
	exec("UPDATE devices SET desired_release=$1 WHERE id=$2", nextRelease.ID, d2.Device)
	retryKey := uuid.NewString()
	retryResponse := requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform"+retryPath, "", retryKey, retryInput, 200, &nextRollout, retryHeaders)
	replay := requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform"+retryPath, "", retryKey, retryInput, 200, nil, retryHeaders)
	if replay != retryResponse || nextRollout.Target != 2 || nextRollout.Queued != 1 || nextRollout.Blocked != 0 {
		t.Fatalf("retry changed cohort or failed idempotency: %+v", nextRollout)
	}
	mutate(retryPath, retryInput, 409, nextRollout.Version, nil)
	failedTask := leaseNext(d2)
	if failedTask.ID == expiredTask || failedTask.Release != nextRelease.ID {
		t.Fatalf("expired task replayed instead of a new lease: %+v", failedTask)
	}
	failure(d2, failedTask)
	call("GET", nextPath, nil, 200, &detail)
	if len(detail.Attention) != 1 || detail.Attention[0].Task != failedTask.ID ||
		detail.Attention[0].Status != "failed" || detail.Attention[0].Code != "RUNTIME_PROBE" {
		t.Fatalf("incorrect failure details: %+v", detail.Attention)
	}
	mutate(retryPath, map[string]string{"reason": "verified repaired runtime"}, 200, nextRollout.Version, &nextRollout)
	exec("UPDATE deployment_attempts SET blocked=0 WHERE device=$1", d2.Device)
	call("GET", nextPath, nil, 200, &detail)
	if len(detail.Attention) != 0 || detail.Pilot.Totals != (pilotCounts{Targets: 1, Reported: 1, Failed: 1, Blocked: 1, Assisted: 1}) {
		t.Fatalf("retry hid older pilot observations: %+v", detail.Pilot)
	}
	exec("UPDATE deployment_attempts SET blocked=1 WHERE device=$1", d2.Device)
	var retries auditPage
	requestPreview(t, owner, h.URL, "GET", "/api/v1/tenant/audit-events?action=rollout.device_retry", "", nil, 200, &retries)
	if len(retries.Items) != 2 {
		t.Fatalf("retry audit should retain two transitions: %+v", retries)
	}
	complete(d2, "26100.4350")
	advance("twenty_percent", []string{}, 409)
	approveDesktopEvidence(seedDesktopEvidence(d1))
	pilotReceipt := seedDesktopEvidence(d2)
	advance("twenty_percent", []string{}, 409)
	call("GET", nextPath, nil, 200, &detail)
	if !detail.DesktopGateRequired || len(detail.DesktopEnvironments) != 2 ||
		detail.DesktopEnvironments[0] != (rolloutDesktopEnvironment{"windows/x64/26100.4349", true}) ||
		detail.DesktopEnvironments[1] != (rolloutDesktopEnvironment{"windows/x64/26100.4350", false}) {
		t.Fatalf("desktop progress %+v", detail)
	}
	expectedPilot := pilotCounts{Targets: 1, Reported: 1, CLI: 1, Failed: 1, Blocked: 1, Assisted: 1}
	if detail.Pilot.Totals != expectedPilot || len(detail.Pilot.Environments) != 1 ||
		detail.Pilot.Environments[0] != (pilotEnvironment{"windows/x64/26100.4350", "user", "proxy", expectedPilot}) {
		t.Fatalf("unexpected dedicated pilot progress: %+v", detail.Pilot)
	}
	approveDesktopEvidence(pilotReceipt)
	requestPreview(t, owner, h.URL, "POST", "/api/v1/platform"+pilotExportPath, "", struct{}{}, 403, nil)
	requestPreview(t, otherPublisher, h.URL, "POST", "/api/v1/platform"+pilotExportPath, "", struct{}{}, 404, nil)
	type pilotFileReceipt struct {
		ID, Status string
		URL        string `json:"download_url"`
	}
	var pilotFile pilotFileReceipt
	key := uuid.NewString()
	create := requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform"+pilotExportPath, "", key, struct{}{}, 202, &pilotFile, nil)
	replayed := requestPreviewKey(t, publisher, h.URL, "POST", "/api/v1/platform"+pilotExportPath, "", key, struct{}{}, 202, nil, nil)
	if create != replayed || pilotFile.Status != "ready" {
		t.Fatalf("export request replay did not return the same file: %+v", pilotFile)
	}
	downloadURL := strings.TrimPrefix(pilotFile.URL, h.URL)
	requestPreview(t, otherPublisher, h.URL, "GET", downloadURL, "", nil, 403, nil)
	requestPreview(t, owner, h.URL, "GET", downloadURL, "", nil, 403, nil)
	if !strings.HasPrefix(downloadURL, "/tenant-export/") || strings.Contains(downloadURL, d2.Device) {
		t.Fatalf("unexpected pilot export download route %s", downloadURL)
	}
	csvBytes := requestPreview(t, publisher, h.URL, "GET", downloadURL, "", nil, 200, nil)
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(csvBytes, "\uFEFF"))).ReadAll()
	if err != nil || len(rows) != 2 || !strings.HasPrefix(csvBytes, "\uFEFF") {
		t.Fatalf("export should contain exactly one fixed customer pilot device: %q %v", csvBytes, err)
	}
	columns := make(map[string]string, len(rows[0]))
	for n, column := range rows[0] {
		columns[column] = rows[1][n]
	}
	for column, want := range map[string]string{"device_id": d2.Device, "rollout_id": nextRollout.ID, "release_id": nextRelease.ID,
		"evidence_mode": protocol.ReleaseModeDemo, "environment": "windows/x64/26100.4350", "task_status": "succeeded", "reported": "1",
		"desktop_receipt_id": pilotReceipt, "ever_failed": "1", "ever_blocked": "1", "manual_install": "1", "admin_intervention": "1",
		"employee_canceled": "0", "precheck_account": "user", "precheck_portal_route": "proxy"} {
		if got := columns[column]; got != want {
			t.Fatalf("%s is %q, want %q", column, got, want)
		}
	}
	if _, err := time.Parse(time.RFC3339, columns["cli_verified_at"]); err != nil || columns["task_id"] == failedTask.ID || columns["task_id"] == expiredTask {
		t.Fatalf("invalid active task or CLI receipt: %+v, %v", columns, err)
	}
	var pilotDownloads auditPage
	requestPreview(t, owner, h.URL, "GET", "/api/v1/tenant/audit-events?action=rollout.pilot_export", "", nil, 200, &pilotDownloads)
	if len(pilotDownloads.Items) != 1 || pilotDownloads.Items[0].ObjectID != nextRollout.ID {
		t.Fatalf("expected a single export audit for the idempotent request: %+v", pilotDownloads)
	}
	exec("UPDATE desktop_sample_evidence SET release_id=$1 WHERE id=$2", release.ID, pilotReceipt)
	if snapshot := requestPreview(t, publisher, h.URL, "GET", downloadURL, "", nil, 200, nil); snapshot != csvBytes {
		t.Fatal("published export changed when the live desktop witness was invalidated")
	}
	advance("twenty_percent", []string{}, 409)
	exec("UPDATE desktop_sample_evidence SET release_id=$1 WHERE id=$2", nextRelease.ID, pilotReceipt)
	advance("twenty_percent", []string{}, 200)
	var checkpoint auditPage
	requestPreview(t, owner, h.URL, "GET", "/api/v1/tenant/audit-events?action=rollout.pilot_checkpoint", "", nil, 200, &checkpoint)
	if len(checkpoint.Items) != 1 || checkpoint.Items[0].ObjectID != nextRollout.ID || len(checkpoint.Items[0].Changes) != 2 {
		t.Fatalf("missing pilot checkpoint: %+v", checkpoint)
	}
	var snapshot pilotProgress
	change := checkpoint.Items[0].Changes[1]
	expectedPilot.Desktop = 1
	if change.Field != "pilot_progress" || change.After == nil || json.Unmarshal([]byte(*change.After), &snapshot) != nil || snapshot.Totals != expectedPilot {
		t.Fatalf("incorrect pilot audit snapshot: %+v", snapshot)
	}
	newReceipt := seedDesktopEvidence(d2)
	advance("full", []string{}, 409)
	approveDesktopEvidence(newReceipt)
	exec("UPDATE desktop_sample_evidence SET build='26100.4349' WHERE id=$1", newReceipt)
	advance("full", []string{}, 409)
	exec("UPDATE desktop_sample_evidence SET build='26100.4350' WHERE id=$1", newReceipt)
	fullDevice := bindTarget(member, "Full release device", "windows", "x64", "26100.4351")
	advance("full", []string{fullDevice.Device}, 200)
	assertPendingFull := func(deployed, verified int) {
		t.Helper()
		call("GET", nextPath, nil, 200, &nextRollout)
		if nextRollout.Target != 3 || nextRollout.Succeeded != deployed || nextRollout.CLIVerified != verified ||
			nextRollout.Status != "active" || nextRollout.VerifiedCompleted != "" {
			t.Fatalf("full rollout closed before the required proof: %+v", nextRollout)
		}
	}
	assertPendingFull(2, 2)
	reportApplied(fullDevice)
	assertPendingFull(3, 2)
	reportValidation(fullDevice, "26100.4351", 1, "")
	assertPendingFull(3, 2)
	paid := uuid.NewString()
	settleFixtureSample(t, s, fullDevice.Device, paid)
	reportValidation(fullDevice, "26100.4351", 2, paid)
	assertPendingFull(3, 3)
	call("GET", nextPath, nil, 200, &detail)
	if !detail.DesktopGateRequired || len(detail.DesktopEnvironments) != 3 ||
		detail.DesktopEnvironments[2] != (rolloutDesktopEnvironment{"windows/x64/26100.4351", false}) {
		t.Fatalf("new environment missing from full-stage verification: %+v", detail)
	}
	fullReceipt := seedDesktopEvidence(fullDevice)
	approveDesktopEvidence(fullReceipt)
	call("GET", nextPath, nil, 200, &nextRollout)
	if nextRollout.Stage != "full" || nextRollout.Status != "completed" || nextRollout.VerifiedCompleted == "" {
		t.Fatalf("last independent witness did not complete the rollout: %+v", nextRollout)
	}
	completionVersion := nextRollout.Version
	reportValidation(fullDevice, "26100.4351", 3, paid)
	call("GET", nextPath, nil, 200, &nextRollout)
	var completions auditPage
	requestPreview(t, owner, h.URL, "GET", "/api/v1/tenant/audit-events?action=rollout.complete", "", nil, 200, &completions)
	if nextRollout.Version != completionVersion || len(completions.Items) != 1 ||
		completions.Items[0].ObjectID != nextRollout.ID || len(completions.Items[0].Changes) != 4 {
		t.Fatalf("unexpected completion audit or duplicated transition: %+v", completions)
	}
	exec("UPDATE rollouts SET verified_completed=0 WHERE id=$1", nextRollout.ID)
	var historical rolloutRecord
	call("GET", nextPath, nil, 200, &historical)
	if historical.Status != "completed" || historical.VerifiedCompleted != "" {
		t.Fatalf("legacy completed record should retain its state without certifying proof: %+v", historical)
	}
	reportValidation(fullDevice, "26100.4351", 4, paid)
	call("GET", nextPath, nil, 200, &historical)
	if historical.VerifiedCompleted == "" || historical.Version != completionVersion+1 {
		t.Fatalf("valid device proof did not recertify the legacy completion: %+v", historical)
	}
	requestPreview(t, owner, h.URL, "GET", "/api/v1/tenant/audit-events?action=rollout.complete", "", nil, 200, &completions)
	if len(completions.Items) != 2 || !slices.ContainsFunc(completions.Items, func(entry auditEntry) bool {
		return entry.ObjectID == nextRollout.ID && entry.Actor == fullDevice.Device && entry.ActorType == "device"
	}) {
		t.Fatalf("missing legacy completion audit from device proof: %+v", completions)
	}
	t.Run("production pilot readiness", func(t *testing.T) {
		execFixture(t, s.DB, "UPDATE tenants SET billing_timezone='America/New_York' WHERE id=$1", tenant)
		defer execFixture(t, s.DB, "UPDATE tenants SET billing_timezone=$1 WHERE id=$2", budgetZone, tenant)
		// Each fixture stands for a registered employee device in one approved
		// environment. The native smoke covers obtaining actual worker receipts.
		devices := make([]string, 9)
		for n := range devices {
			devices[n] = uuid.NewString()
			execFixture(t, s.DB, `INSERT INTO devices(id,tenant,member,alias,os,arch,build,agent,token,expires)
				SELECT $1,tenant,member,$2,os,arch,build,agent,$3,expires FROM devices WHERE id=$4`,
				devices[n], "Pilot fixture "+strconv.Itoa(n+1), protocol.SHA([]byte(devices[n])), d1.Device)
		}
		execFixture(t, s.DB, "UPDATE devices SET build='26100.4350' WHERE id=$1", devices[7])
		var formalRollout rolloutRecord
		requestPreview(t, publisher, live.URL, "POST", "/api/v1/platform/rollouts", "", map[string]any{
			"release_id": formal.ID, "stage": "internal", "device_ids": devices[:3], "reason": "review formal phase rules",
		}, 201, &formalRollout)
		path := "/api/v1/platform/rollouts/" + formalRollout.ID
		proof := evidence
		proof.Synthetic, proof.Reference = false, "administrative fixture for formal report validation"
		proof.ReleaseID, proof.RolloutID = formal.ID, formalRollout.ID
		formalReport := upload("test_report", "1", []byte(j(proof)))
		recordTask := func(device, state string, at time.Time) {
			t.Helper()
			execFixture(t, s.DB, "UPDATE tasks SET status=$1 WHERE id=(SELECT task FROM rollout_targets WHERE rollout=$2 AND device=$3)", state, formalRollout.ID, device)
			execFixture(t, s.DB, `INSERT INTO task_events(task,generation,event_key,state,stage,created)
				SELECT task,1,$1,$2,'complete',$3 FROM rollout_targets WHERE rollout=$4 AND device=$5`,
				uuid.NewString(), state, at.Unix(), formalRollout.ID, device)
		}
		observe := func(device string, at time.Time) {
			t.Helper()
			recordTask(device, "succeeded", at)
			execFixture(t, s.DB, "UPDATE devices SET applied_release=$1,observed_release=$1,release_verified_at=$2 WHERE id=$3", formal.ID, at.Unix(), device)
		}
		advanceFormal := func(stage string, additions []string, status int) string {
			t.Helper()
			var dst any
			if status == 200 {
				dst = &formalRollout
			}
			return requestPreviewKey(t, publisher, live.URL, "POST", path+"/advance", "", uuid.NewString(), map[string]any{
				"next_stage": stage, "additional_device_ids": additions, "evidence_report_ids": []string{formalReport.ID}, "reason": "validate formal pilot gates",
			}, status, dst, map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(formalRollout.Version, 10))})
		}
		readFormal := func() rolloutAdvanceStatus {
			t.Helper()
			var result struct{ Advancement rolloutAdvanceStatus }
			requestPreview(t, publisher, live.URL, "GET", path, "", nil, 200, &result)
			return result.Advancement
		}
		ago := time.Now().AddDate(0, 0, -10)
		for _, device := range devices[:3] {
			observe(device, ago)
		}
		advanceFormal("customer_pilot", devices[3:], 200)
		for _, device := range devices[3:7] {
			observe(device, ago)
		}
		for _, device := range devices[7:] {
			recordTask(device, "failed", ago)
		}
		approveDesktopEvidence(seedDesktopEvidence(protocol.DeviceToken{Device: devices[3]}))
		readiness := readFormal()
		if readiness.StageVerified != 4 || readiness.PilotMinimum != 5 || readiness.EligibleAt != "" ||
			readiness.Blocker == nil || readiness.Blocker.Code != rolloutPilotMinimum.code {
			t.Fatalf("internal devices leaked into customer pilot or produced an invalid deadline: %+v", readiness)
		}
		if body := advanceFormal("twenty_percent", []string{}, 409); !strings.Contains(body, rolloutPilotMinimum.code) {
			t.Fatalf("unexpected minimum rejection %s", body)
		}
		requestPreviewKey(t, publisher, live.URL, "POST", path+"/devices/"+devices[7]+"/retry", "", uuid.NewString(),
			map[string]string{"reason": "retry after employee deployment repair"}, 200, &formalRollout,
			map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(formalRollout.Version, 10))})
		observe(devices[7], time.Now())
		approveDesktopEvidence(seedDesktopEvidence(protocol.DeviceToken{Device: devices[7]}))
		readiness = readFormal()
		if readiness.Timezone != "America/New_York" || readiness.ObservationFrom == "" || readiness.EligibleAt == "" ||
			readiness.Blocker == nil || readiness.Blocker.Code != "ROLLOUT_PILOT_OBSERVATION_REQUIRED" {
			t.Fatalf("missing formal observation gate: %+v", readiness)
		}
		if body := advanceFormal("twenty_percent", []string{}, 409); !strings.Contains(body, "ROLLOUT_PILOT_OBSERVATION_REQUIRED") {
			t.Fatalf("unexpected observation rejection %s", body)
		}
		execFixture(t, s.DB, "UPDATE devices SET release_verified_at=$1 WHERE id=$2", ago.Unix(), devices[7])
		if ready := readFormal(); ready.Blocker != nil || ready.StageVerified != 5 || ready.EligibleAt == "" {
			t.Fatalf("observed cohort should be eligible: %+v", ready)
		}
		advanceFormal("twenty_percent", []string{}, 200)
		if formalRollout.Stage != "twenty_percent" || formalRollout.Target != 9 || formalRollout.Failed != 1 {
			t.Fatalf("progression lost or replaced pilot failures: %+v", formalRollout)
		}
		var report pilotFileReceipt
		requestPreview(t, publisher, live.URL, "POST", path+"/pilot-export", "", struct{}{}, 202, &report)
		file := requestPreview(t, publisher, live.URL, "GET", strings.TrimPrefix(report.URL, live.URL), "", nil, 200, nil)
		rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(file, "\uFEFF"))).ReadAll()
		if err != nil || len(rows) != 7 || rows[1][3] != protocol.ReleaseModeProduction {
			t.Fatalf("invalid production pilot evidence CSV %q, %v", file, err)
		}
		var history auditPage
		requestPreview(t, owner, live.URL, "GET", "/api/v1/tenant/audit-events?action=rollout.pilot_checkpoint", "", nil, 200, &history)
		for _, event := range history.Items {
			if event.ObjectID != formalRollout.ID {
				continue
			}
			if len(event.Changes) != 2 || event.Changes[1].Field != "pilot_progress" {
				t.Fatalf("incorrect formal checkpoint fields: %+v", event.Changes)
			}
			var snapshot pilotProgress
			payload := event.Changes[1].After
			if payload == nil || json.Unmarshal([]byte(*payload), &snapshot) != nil || snapshot.Advancement == nil ||
				snapshot.Advancement.StageVerified != 5 || snapshot.Advancement.Blocker != nil || snapshot.Totals.Failed != 2 || snapshot.Totals.Reported != 6 {
				t.Fatalf("checkpoint lost cutoff or historical failure evidence: %+v", snapshot)
			}
			return
		}
		t.Fatal("formal pilot checkpoint missing")
	})
	t.Run("per-platform deployers and tickets", func(t *testing.T) {
		multi := releaseSpec
		multi.Version = "1.1.0"
		multi.Support = append(append([]protocol.OSSupport{}, support...),
			protocol.OSSupport{OS: "macos", Arch: "arm64", Builds: []string{"24G90"}},
			protocol.OSSupport{OS: "macos", Arch: "x64", Builds: []string{"24G95"}})
		multi.Clients, multi.Reports = []string{client.ID}, []string{report.ID}
		multi.Deployer = ""
		multi.Deployers = []protocol.ReleaseDeployer{{OS: "windows", Arch: "x64", Artifact: deployer.ID}}
		for _, target := range multi.Support[1:] {
			location := "fixture deployer for " + target.OS + "/" + target.Arch
			macDeployer := upload("deployer", protocol.Version, []byte(location))
			pin, ok := protocol.RuntimeFor(target.OS, target.Arch)
			if !ok {
				t.Fatalf("missing runtime pin for %+v", target)
			}
			macClient := register("client", protocol.Codex, pin.SHA256, pin.Size).Artifact
			exec("UPDATE release_artifacts SET integrity=$1,state='verified',record_version=2 WHERE id=$2", pin.Integrity, macClient.ID)
			macClient.RecordVersion = 2
			macProof := realEvidence
			macProof.Synthetic, macProof.Reference = true, location
			macProof.Support = []protocol.OSSupport{target}
			macProof.ArtifactSHAs = []string{cfg.SHA256, macClient.SHA256, macDeployer.SHA256}
			macReport := upload("test_report", "1", []byte(j(macProof)))
			approve(macDeployer, macReport.ID)
			approve(macClient, macReport.ID)
			multi.Reports = append(multi.Reports, macReport.ID)
			multi.Clients = append(multi.Clients, macClient.ID)
			multi.Deployers = append(multi.Deployers, protocol.ReleaseDeployer{OS: target.OS, Arch: target.Arch, Artifact: macDeployer.ID})
		}
		wrong := multi
		wrong.Deployer, wrong.Deployers = deployer.ID, nil
		call("POST", "/releases", wrong, 400, nil)
		wrong = multi
		wrong.Deployers = append([]protocol.ReleaseDeployer{}, multi.Deployers...)
		wrong.Deployers[1].Artifact, wrong.Deployers[2].Artifact = wrong.Deployers[2].Artifact, wrong.Deployers[1].Artifact
		call("POST", "/releases", wrong, 422, nil)
		wrong = multi
		wrong.Reports = wrong.Reports[:2]
		call("POST", "/releases", wrong, 422, nil)
		var checked releasePreview
		call("POST", "/releases/preview", multi, 200, &checked)
		if len(checked.Platforms) != len(multi.Support) {
			t.Fatalf("preview omitted platforms: %+v", checked)
		}
		for n, platform := range checked.Platforms {
			if platform.Deployer.ID != multi.Deployers[n].Artifact || platform.Runtime.ID != multi.Clients[n] {
				t.Fatalf("preview platform does not match draft: %+v", platform)
			}
		}
		var combined releaseRecord
		call("POST", "/releases", multi, 201, &combined)
		if len(combined.Deployers) != 3 {
			t.Fatalf("deployment assignments missing: %+v", combined)
		}
		macCode := protocol.Token()
		exec(`INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Mac fixture member','member',$3)`,
			uuid.NewString(), tenant, protocol.SHA([]byte(macCode)))
		macMember := makePortal("Mac fixture member", macCode)
		devices := []protocol.DeviceToken{d1,
			bindTarget(macMember, "Apple Silicon fixture", "macos", "arm64", "24G90"),
			bindTarget(macMember, "Intel fixture", "macos", "x64", "24G95"),
		}
		call("POST", "/rollouts", map[string]any{"release_id": combined.ID, "stage": "internal", "reason": "three-platform fixture",
			"device_ids": []string{devices[0].Device, devices[1].Device, devices[2].Device}}, 201, nil)
		for n, device := range devices {
			var lease protocol.Lease
			requestPreview(t, anon, h.URL, "POST", "/api/v1/devices/"+device.Device+"/tasks/lease", device.Token, nil, 200, &lease)
			task, err := lease.Verify(s.signer.PublicKey(), device.Device)
			if err != nil || task.Release != combined.ID {
				t.Fatalf("device %d unexpected release lease: %+v, %v", n, task, err)
			}
			var signed protocol.SignedRelease
			generation := strconv.Itoa(task.Generation)
			requestPreview(t, anon, h.URL, "GET", "/api/v1/tasks/"+task.ID+"/release-plan?generation="+generation, device.Token, nil, 200, &signed)
			manifest, err := signed.Verify(s.signer.PublicKey(), tenant, combined.ID, combined.Digest)
			target := multi.Support[n]
			if err != nil || manifest.DeployerFor(target.OS, target.Arch).ID != multi.Deployers[n].Artifact {
				t.Fatalf("device %d unexpected installer mapping: %+v, %v", n, manifest.Spec.Deployers, err)
			}
			getTicket := func(artifact string, want int) {
				t.Helper()
				requestPreview(t, anon, h.URL, "POST", "/api/v1/artifacts/"+artifact+"/download-ticket?generation="+generation,
					device.Token, map[string]string{"purpose": "install", "task_id": task.ID, "device_id": device.Device}, want, nil)
			}
			getTicket(multi.Clients[n], 200)
			getTicket(multi.Clients[(n+1)%len(devices)], 403)
		}
	})
	requestPreview(t, owner, h.URL, "POST", "/api/v1/skill-versions/"+skillVersion+"/revoke", "", map[string]string{"reason": "test skill withdrawal"}, 200, nil)
	call("GET", "/releases/"+release.ID, nil, 200, &release)
	if release.Status != "revoked" {
		t.Fatal("a published release retained its withdrawn skill dependency")
	}

	var status string
	if err := s.DB.QueryRow("SELECT status FROM tasks WHERE device=$1 AND release_id=$2", d3.Device, release.ID).Scan(&status); err != nil || status != "canceled" {
		t.Fatalf("revocation left queued task status %q, error %v", status, err)
	}
	if _, err := readArtifact(t.Context(), s.DB, first.Tenant, uuid.NewString()); err != sql.ErrNoRows {
		t.Fatalf("unknown artifact yielded %v", err)
	}
}

func TestPilotObservationDeadline(t *testing.T) {
	zone, err := loadBillingLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, date := range []struct{ since, deadline time.Time }{
		{time.Date(2026, 11, 20, 16, 0, 1, 0, zone), time.Date(2026, 11, 24, 16, 0, 1, 0, zone)},
		{time.Date(2026, 3, 6, 2, 30, 0, 0, zone), time.Date(2026, 3, 10, 2, 30, 0, 0, zone)},
	} {
		if got := pilotObservationDeadline(date.since); !got.Equal(date.deadline) {
			t.Fatalf("observation after %s ends at %s, want %s", date.since, got, date.deadline)
		}
	}
}

func TestCohortAlreadyCoversStage(t *testing.T) {
	for _, v := range []struct {
		total, assigned int
		stage           string
		want            int
	}{
		{66, 8, "twenty_percent", 6},
		{12, 8, "twenty_percent", 0},
		{8, 8, "full", 0},
		{12, 8, "full", 4},
		{8, 9, "full", -1},
	} {
		if got := requiredRolloutAdditions(v.total, v.assigned, v.stage); got != v.want {
			t.Fatalf("required additions %+v got %d", v, got)
		}
	}
}
