package management

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDesktopEvidenceRequiresSettledRunAndIndependentWitness(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 8192, OutputLimit: 1024,
		DataDir: t.TempDir(), Price: ledger.Price{ID: "desktop-review", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	tenant, device, model := setUpUpstreamTenant(t, s, 100000)
	deviceToken, ownerCode, witnessCode, otherCode := protocol.Token(), protocol.Token(), protocol.Token(), protocol.Token()
	var owner string
	if err := s.DB.QueryRow("SELECT member FROM devices WHERE id=$1", device).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE devices SET token=$1 WHERE id=$2", []any{protocol.SHA([]byte(deviceToken)), device}},
		{"UPDATE members SET password_hash=$1 WHERE id=$2", []any{memberPasswordHash(owner, ownerCode), owner}},
		{"INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Independent witness','admin',$3)",
			[]any{uuid.NewString(), tenant, protocol.SHA([]byte(witnessCode))}},
	} {
		if _, err := s.DB.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Bootstrap("Other acceptance tenant", "Outside admin", otherCode, 0); err != nil {
		t.Fatal(err)
	}
	var skill string
	var raw []byte
	if err := s.DB.QueryRow(`SELECT v.id,v.manifest FROM skill_versions v JOIN skills sk ON sk.id=v.skill
		WHERE sk.tenant=$1 AND sk.slug=$2 AND v.state='published'`, tenant, protocol.MeetingSkillSlug).Scan(&skill, &raw); err != nil {
		t.Fatal(err)
	}
	var manifest skillpack.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	login := func(account, code string) *http.Client {
		t.Helper()
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &client, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &client
	}
	employee := login("Upstream admin", ownerCode)
	reviewer := login("Independent witness", witnessCode)
	outside := login("Outside admin", otherCode)
	run := uuid.NewString()
	path := "/api/v1/devices/" + device + "/desktop-evidence"
	input := protocol.DesktopEvidenceInput{Output: protocol.SHA([]byte("meeting note")), Config: protocol.SHA([]byte("desktop config")),
		SkillVersion: skill, SkillDigest: manifest.Digest, Agent: protocol.Version}
	submit := func(token string, input protocol.DesktopEvidenceInput, status int, out any) {
		t.Helper()
		requestPreview(t, h.Client(), h.URL, "PUT", path+"/"+run, token, input, status, out)
	}
	inference := func(text string, headers map[string]string, status int) {
		t.Helper()
		body := map[string]any{"model": "test-model", "input": []map[string]string{{"role": "user", "content": text}}}
		requestPreviewKey(t, h.Client(), h.URL, "POST", "/gateway/v1/responses", model, uuid.NewString(), body, status, nil, headers)
	}
	requestPreview(t, h.Client(), h.URL, "PUT", "/gateway/v1/desktop-samples/"+run, deviceToken, nil, 204, nil)
	for range 3 {
		inference("CLI-only example", map[string]string{protocol.SampleRunHeader: run}, 200)
	}
	requestPreview(t, h.Client(), h.URL, "GET", "/gateway/v1/desktop-samples/"+run+"/usage", deviceToken, nil, 404, nil)
	submit(deviceToken, input, 409, nil)
	for range 3 {
		inference(protocol.DesktopSamplePrefix+run, nil, 200)
	}
	var result, retry protocol.DesktopEvidenceSubmission
	submit(model, input, 401, nil)
	submit(deviceToken, input, 200, &result)
	submit(deviceToken, input, 200, &retry)
	if result != retry || result.Status != "pending" {
		t.Fatalf("submission %#v, retry %#v", result, retry)
	}
	input.Output = protocol.SHA([]byte("edited sample"))
	submit(deviceToken, input, 409, nil)
	inference(protocol.DesktopSamplePrefix+run, nil, 403)
	requestPreview(t, h.Client(), h.URL, "PUT", "/gateway/v1/desktop-samples/"+uuid.NewString(), deviceToken, nil, 204, nil)
	requestPreview(t, h.Client(), h.URL, "PUT", "/gateway/v1/desktop-samples/"+run, deviceToken, nil, 409, nil)
	inference(protocol.DesktopSamplePrefix+run, nil, 403)
	var view desktopEvidenceView
	requestPreview(t, employee, h.URL, "GET", path, "", nil, 200, &view)
	if view.Requests != 3 || view.Charge != "450" || view.Status != "pending" {
		t.Fatalf("unreviewed evidence %+v", view)
	}
	requestPreview(t, outside, h.URL, "GET", path, "", nil, 404, nil)
	review := "/api/v1/tenant/desktop-evidence/" + result.ID + "/review"
	decision := map[string]any{"decision": "approved", "witnessed": true, "desktop_version": "26.1120.5083.0",
		"evidence_reference": "fixture-private-acceptance-003", "reason": "Independent acceptance fixture"}
	requestPreview(t, employee, h.URL, "POST", review, "", decision, 403, nil)
	requestPreview(t, outside, h.URL, "POST", review, "", decision, 404, nil)
	decision["witnessed"] = false
	requestPreview(t, reviewer, h.URL, "POST", review, "", decision, 400, nil)
	decision["witnessed"] = true
	requestPreview(t, reviewer, h.URL, "POST", review, "", decision, 200, nil)
	requestPreview(t, reviewer, h.URL, "POST", review, "", decision, 409, nil)
	requestPreview(t, employee, h.URL, "GET", path, "", nil, 200, &view)
	if view.Status != "approved" || view.Reference != decision["evidence_reference"] || view.Reviewed == "" {
		t.Fatalf("completed evidence %+v", view)
	}
	var page auditPage
	requestPreview(t, reviewer, h.URL, "GET", "/api/v1/tenant/audit-events?action=desktop_evidence.review", "", nil, 200, &page)
	if len(page.Items) != 1 || page.Items[0].ObjectID != result.ID {
		t.Fatalf("review audit %+v", page)
	}
	if _, err := s.DB.Exec("UPDATE devices SET build=$1 WHERE id=$2", "26101.4349", device); err != nil {
		t.Fatal(err)
	}
	requestPreview(t, employee, h.URL, "GET", path, "", nil, 200, &view)
	if view.Status != "stale" {
		t.Fatalf("changed-device result %+v", view)
	}
	otherDevice, newer := uuid.NewString(), uuid.NewString()
	if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		SELECT $1,tenant,member,'new fixture',os,'26100.4349',arch,agent,$2,expires FROM devices WHERE id=$3`,
		otherDevice, protocol.Token(), device); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO desktop_sample_evidence
		(id,tenant,device,member,run,input_digest,output_sha,config_sha,skill_version,skill_sha,os,arch,build,agent,release_id,requests,charge,submitted)
		SELECT $1,tenant,$2,member,$3,input_digest,output_sha,config_sha,skill_version,skill_sha,os,arch,build,agent,release_id,requests,charge,submitted+1
		FROM desktop_sample_evidence WHERE id=$4`, newer, otherDevice, uuid.NewString(), result.ID); err != nil {
		t.Fatal(err)
	}
	var queue struct {
		Items []desktopEvidenceView `json:"items"`
		Next  string                `json:"next_cursor"`
	}
	listPath := "/api/v1/tenant/desktop-evidence?limit=1"
	requestPreview(t, reviewer, h.URL, "GET", listPath, "", nil, 200, &queue)
	if len(queue.Items) != 1 || queue.Items[0].ID != newer || queue.Next != newer {
		t.Fatalf("first evidence page %+v", queue)
	}
	requestPreview(t, outside, h.URL, "GET", listPath+"&cursor="+newer, "", nil, 404, nil)
	requestPreview(t, reviewer, h.URL, "GET", listPath+"&cursor="+newer, "", nil, 200, &queue)
	if len(queue.Items) != 1 || queue.Items[0].ID != result.ID || queue.Next != "" {
		t.Fatalf("second evidence page %+v", queue)
	}
	requestPreview(t, reviewer, h.URL, "POST", "/api/v1/tenant/desktop-evidence/"+newer+"/review", "",
		map[string]string{"decision": "rejected", "reason": "Retest fixture"}, 200, nil)
}
