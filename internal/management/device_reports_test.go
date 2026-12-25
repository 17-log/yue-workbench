package management

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestHeartbeatKeepsReleaseVerificationWithinApprovedEnvironment(t *testing.T) {
	const build = "26100.4349"
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir(),
		Model: "upgrade-fixture", Price: ledger.Price{ID: "fixture", Input: "1", Cached: "1", Output: "1"}, InputLimit: 256, OutputLimit: 32})
	if err := s.Bootstrap("Upgrade fixture", "Employee", protocol.Token(), 100_000); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	var tenant, member string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	device, token := uuid.NewString(), protocol.Token()
	execFixture(t, s.DB, `INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'Upgrade fixture','windows',$4,'x64','0.54.0',$5,$6)`,
		device, tenant, member, build, protocol.SHA([]byte(token)), time.Now().Add(time.Hour).Unix())
	makeRelease := func(agent string) string {
		t.Helper()
		id, deployer := uuid.NewString(), uuid.NewString()
		m := protocol.ReleaseManifest{ID: id, Tenant: tenant, Model: s.Config.Model, Price: s.Config.Price.ID,
			Mode: protocol.ReleaseModeDemo, Spec: protocol.ReleaseSpec{Deployer: deployer,
				Support: []protocol.OSSupport{{OS: "windows", Arch: "x64", Builds: []string{build}}}},
			Components: []protocol.Artifact{{ID: deployer, Version: agent}}}
		raw, err := protocol.SignRelease(t.Context(), m, s.signer)
		if err != nil {
			t.Fatal(err)
		}
		execFixture(t, s.DB, `INSERT INTO releases(id,tenant,version,state,manifest,signature,digest,created,creator)
			VALUES($1,$2,$1,'approved',$3,$4,$5,$6,$7)`,
			id, tenant, []byte(raw.Manifest), raw.Signature, protocol.SHA(raw.Manifest), time.Now().Unix(), member)
		return id
	}
	oldRelease, currentRelease := makeRelease("0.54.0"), makeRelease(protocol.Version)
	execFixture(t, s.DB, "UPDATE devices SET applied_release=$1,observed_release=$1,release_verified_at=1 WHERE id=$2", oldRelease, device)
	path := "/api/v1/devices/" + device
	var credential protocol.DeviceToken
	requestPreview(t, h.Client(), h.URL, "POST", path+"/model-credentials", token, nil, 200, &credential)
	run := uuid.NewString()
	requestPreviewKey(t, h.Client(), h.URL, "POST", "/gateway/v1/responses", credential.Token, uuid.NewString(),
		map[string]any{"model": s.Config.Model, "input": "isolated fixture"}, 200, nil, map[string]string{protocol.SampleRunHeader: run})
	stamp := protocol.WireTime(time.Now())
	passed := protocol.ValidationLayer{Status: "passed", Evidence: "automatic", VerifiedAt: &stamp}
	beat := protocol.HeartbeatInput{Observed: stamp, Agent: protocol.Version, Build: build,
		Client: protocol.OptionalString(protocol.Codex), Config: protocol.OptionalString(protocol.SHA([]byte("configuration"))),
		Release: &oldRelease, Validation: protocol.ValidationLayers{Installation: passed, Launch: passed, ToolChain: passed, Business: passed}}
	send := func() {
		t.Helper()
		beat.Sequence++
		beat.Observed = protocol.WireTime(time.Now())
		requestPreviewKey(t, h.Client(), h.URL, "POST", path+"/heartbeat", token, uuid.NewString(), beat, 200, nil,
			map[string]string{protocol.SampleRunHeader: run})
	}
	check := func(wantApplied, wantObserved string, wantVerified bool) {
		t.Helper()
		var applied, observed string
		var verified int64
		err := s.DB.QueryRow("SELECT applied_release,observed_release,release_verified_at FROM devices WHERE id=$1",
			device).Scan(&applied, &observed, &verified)
		if err != nil || applied != wantApplied || observed != wantObserved || (verified != 0) != wantVerified {
			t.Fatalf("applied=%s observed=%s verified=%d error=%v", applied, observed, verified, err)
		}
	}
	send()
	check(oldRelease, "", false)
	execFixture(t, s.DB, "UPDATE devices SET applied_release=$1 WHERE id=$2", currentRelease, device)
	beat.Release = &currentRelease
	send()
	check(currentRelease, currentRelease, true)
	defaultRun := run
	testReceipt := func(model, priceID string) {
		t.Helper()
		run = uuid.NewString()
		now := time.Now()
		price := s.Config.Price
		price.ID = priceID
		sample, err := s.Ledger().Reserve(t.Context(), ledger.Request{Tenant: tenant, Member: member, Device: device,
			Route: model, Month: billingMonth(now, Identity{}.billingLocation()), Price: price,
			Reserved: 20, SampleRun: run}, now, approveMeterFixture)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Ledger().DispatchAuthorized(t.Context(), sample, approveMeterFixture); err != nil {
			t.Fatal(err)
		}
		if err = s.Ledger().Finish(t.Context(), sample.ID, &ledger.Usage{Input: 3, Output: 1}, false); err != nil {
			t.Fatal(err)
		}
		var usage protocol.SampleUsage
		requestPreview(t, h.Client(), h.URL, "GET", "/gateway/v1/sample-runs/"+run+"/usage", token, nil, 200, &usage)
		if !usage.Ready() || usage.Model != model {
			t.Fatal(usage)
		}
		send()
		check(currentRelease, currentRelease, false)
	}
	testReceipt("certified-alternative", s.Config.Price.ID)
	testReceipt(s.Config.Model, "old-price")

	var layersJSON string
	if err := s.DB.QueryRow("SELECT heartbeat_evidence FROM devices WHERE id=$1", device).Scan(&layersJSON); err != nil {
		t.Fatal(err)
	}
	var layers protocol.ValidationLayers
	if err := json.Unmarshal([]byte(layersJSON), &layers); err != nil || layers.Business.Status != "passed" {
		t.Fatalf("alternate model should pass the device sample: %s, %v", layersJSON, err)
	}
	run = defaultRun
	send()
	check(currentRelease, currentRelease, true)
	beat.Build = "26100.4350"
	send()
	send()
	check(currentRelease, "", false)
}

func TestSequencedDeviceReportsMatchProvidedContract(t *testing.T) {
	check := validateDeviceContract(t)
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir(), Model: "wire-fixture", Price: ledger.Price{ID: "test", Input: "1", Cached: "1", Output: "1"}})
	login := protocol.Token()
	if err := s.Bootstrap("Report fixture", "Employee", login, 0); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	portal := *h.Client()
	portal.Jar, _ = cookiejar.New(nil)
	requestPreview(t, &portal, h.URL, "POST", "/preview/login", "", map[string]string{"account": "employee", "code": login}, 200, nil)
	var tenant, member string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	device, token, otherToken := uuid.NewString(), protocol.Token(), protocol.Token()
	for id, credential := range map[string]string{device: token, uuid.NewString(): otherToken} {
		if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
			VALUES($1,$2,$3,'Test','windows','26100','x64',$4,$5,$6)`, id, tenant, member, protocol.Version, protocol.SHA([]byte(credential)), time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/v1/devices/" + device
	deviceCall := func(method, suffix, credential string, body any, status int, result any) string {
		t.Helper()
		return requestPreviewKey(t, h.Client(), h.URL, method, suffix, credential, uuid.NewString(), body, status, result, map[string]string{"Accept": "application/json"})
	}
	var skill string
	if err := s.DB.QueryRow("SELECT id FROM skill_versions ORDER BY id LIMIT 1").Scan(&skill); err != nil {
		t.Fatal(err)
	}
	var task struct {
		ID string `json:"task_id"`
	}
	requestPreview(t, &portal, h.URL, "POST", path+"/tasks", "", map[string]any{"action": "install_skill", "reason": "report fixture", "payload": map[string]string{"skill_version_id": skill}}, 200, &task)

	now := time.Now().Add(-time.Minute)
	checks := protocol.ValidationLayers{}.WithStatuses(protocol.Validation{Installed: "passed"})
	checks.Installation.Evidence = "automatic"
	checks.Installation.VerifiedAt = protocol.OptionalString(protocol.WireTime(now.Add(-10 * time.Second)))
	beat := protocol.HeartbeatInput{Sequence: 1, Observed: protocol.WireTime(now), Agent: protocol.Version,
		Client: protocol.OptionalString(protocol.Codex), Build: "26100", Validation: checks, Config: protocol.OptionalString(protocol.SHA([]byte("local configuration")))}
	var receipt protocol.HeartbeatResult
	check("HeartbeatInput", j(beat))
	check("HeartbeatResult", deviceCall("POST", path+"/heartbeat", token, beat, 200, &receipt))
	if receipt.Pending != 1 || receipt.Policy < 1 || receipt.AfterSeconds != 60 {
		t.Fatalf("unexpected heartbeat acknowledgement: %+v", receipt)
	}
	var view struct {
		Validation protocol.ValidationLayers `json:"validation"`
	}
	raw := requestPreview(t, &portal, h.URL, "GET", path, "", nil, 200, &view)
	check("Device", raw)
	if view.Validation.Installation.VerifiedAt == nil || *view.Validation.Installation.VerifiedAt != *checks.Installation.VerifiedAt {
		t.Fatalf("device read changed measured verification time: %+v", view.Validation.Installation)
	}
	sentinel := time.Now().Add(-2 * time.Hour).Unix()
	if _, err := s.DB.Exec("UPDATE devices SET heartbeat=$1 WHERE id=$2", sentinel, device); err != nil {
		t.Fatal(err)
	}
	deviceCall("POST", path+"/heartbeat", token, beat, 200, nil)
	var observed int64
	if err := s.DB.QueryRow("SELECT heartbeat FROM devices WHERE id=$1", device).Scan(&observed); err != nil || observed != sentinel {
		t.Fatal("replayed heartbeat advanced liveness", observed, err)
	}
	changed := beat
	changed.Build = "26101"
	deviceCall("POST", path+"/heartbeat", token, changed, 409, nil)
	changed.Sequence++
	changed.Observed = protocol.WireTime(now.Add(-time.Second))
	deviceCall("POST", path+"/heartbeat", token, changed, 409, nil)
	var fields map[string]any
	if err := json.Unmarshal([]byte(j(beat)), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "config_digest")
	deviceCall("POST", path+"/heartbeat", token, fields, 400, nil)
	deviceCall("POST", path+"/heartbeat", otherToken, beat, 404, nil)
	legacyBeat := map[string]any{"agent_version": "0.10.0", "client_version": "", "validation": protocol.Validation{}}
	deviceCall("POST", path+"/heartbeat", token, legacyBeat, 409, nil)
	beat.Sequence = 3
	beat.Observed = protocol.WireTime(time.Now())
	deviceCall("POST", path+"/heartbeat", token, beat, 200, nil)

	zero := 0
	leaseRequest := protocol.TaskLeaseInput{Wait: &zero, Versions: []int{1}}
	readLease := func(wantSequence int64) protocol.TaskLease {
		t.Helper()
		req, err := http.NewRequest("POST", h.URL+path+"/tasks/lease", strings.NewReader(j(leaseRequest)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := h.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get(protocol.TaskEventSequenceHeader) != strconv.FormatInt(wantSequence, 10) {
			t.Fatalf("lease did not report the last accepted sequence: %d %v", resp.StatusCode, resp.Header)
		}
		var result protocol.TaskLease
		if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	lease := readLease(0)
	events := "/api/v1/tasks/" + task.ID + "/events"
	post := func(q protocol.TaskEventInput, status int) protocol.TaskEventReceipt {
		t.Helper()
		var receipt protocol.TaskEventReceipt
		body := deviceCall("POST", events, token, q, status, &receipt)
		if status == 200 {
			check("TaskEventReceipt", body)
		}
		return receipt
	}
	first := protocol.TaskEventInput{ID: uuid.NewString(), Sequence: 1, Generation: lease.Generation, State: "waiting_user", Stage: "confirmation", Occurred: protocol.WireTime(now)}
	check("TaskEventInput", j(first))
	if receipt := post(first, 200); receipt.Duplicate || !receipt.Accepted || receipt.Sequence != 1 {
		t.Fatalf("first event: %+v", receipt)
	}
	if receipt := post(first, 200); !receipt.Duplicate || receipt.Sequence != 1 {
		t.Fatalf("replayed event: %+v", receipt)
	}
	wrong := first
	wrong.Stage = "mutated"
	post(wrong, 409)
	wrong.ID = uuid.NewString()
	post(wrong, 409)
	wrong.Sequence = 3
	post(wrong, 409)
	second := first
	second.ID, second.Sequence, second.State, second.Stage = uuid.NewString(), 2, "running", "running"
	post(second, 200)
	wrong = first
	wrong.ID, wrong.Sequence = uuid.NewString(), 3
	post(wrong, 409)
	waiting := wrong
	waiting.Stage = protocol.SkillWaitingRestartStage
	post(waiting, 409)
	waiting.Error = protocol.EventError(protocol.SkillWaitingRestart, task.ID)
	check("TaskEventInput", j(waiting))
	if receipt := post(waiting, 200); !receipt.Accepted || receipt.State != "waiting_user" || receipt.Sequence != 3 {
		t.Fatalf("waiting restart receipt: %+v", receipt)
	}
	if receipt := post(waiting, 200); !receipt.Duplicate || receipt.Sequence != 3 {
		t.Fatalf("replayed waiting restart receipt: %+v", receipt)
	}
	renew := "/api/v1/tasks/" + task.ID + "/renew"
	deviceCall("POST", renew, token, map[string]int{"lease_generation": lease.Generation}, 409, nil)
	next := readLease(3)
	if next.Generation != lease.Generation+1 {
		t.Fatal("lost lease generation across reconnect")
	}
	post(second, 409)
	final := second
	final.ID, final.Sequence, final.State, final.Stage = uuid.NewString(), 4, "succeeded", "completed"
	post(final, 409)
	final.Generation = next.Generation
	final.Result = &protocol.TaskEventResult{Applied: &skill, Observed: &skill, Validation: checks}
	if receipt := post(final, 200); receipt.State != "succeeded" || receipt.Sequence != 4 || receipt.Duplicate {
		t.Fatalf("final event: %+v", receipt)
	}
	if receipt := post(final, 200); !receipt.Duplicate || receipt.Sequence != 4 {
		t.Fatalf("replayed final event: %+v", receipt)
	}
	check("TaskEventPage", deviceCall("GET", events, token, nil, 200, nil))
	deviceCall("GET", events, otherToken, nil, 404, nil)
	var page struct {
		Items []struct {
			Sequence int64
			Occurred string `json:"occurred_at"`
		}
		Next string `json:"next_cursor"`
		More bool   `json:"has_more"`
	}
	check("TaskEventPage", requestPreview(t, &portal, h.URL, "GET", events+"?limit=1", "", nil, 200, &page))
	if len(page.Items) != 1 || page.Items[0].Sequence != 1 || page.Items[0].Occurred != first.Occurred || page.Next == "" || !page.More {
		t.Fatalf("first history page: %+v", page)
	}
	nextPage := events + "?cursor=" + page.Next
	check("TaskEventPage", requestPreview(t, &portal, h.URL, "GET", nextPage, "", nil, 200, &page))
	if len(page.Items) != 3 || page.Items[0].Sequence != 2 || page.Items[1].Sequence != 3 || page.Items[2].Sequence != 4 || page.More {
		t.Fatalf("following history page: %+v", page)
	}
}
