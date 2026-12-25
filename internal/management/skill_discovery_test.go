package management

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestManualSkillDiscoveryRequiresCurrentOwnerAndObservation(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "test-model", DataDir: t.TempDir(), Price: ledger.Price{ID: "test"}})
	ownerCode, peerCode, outsiderCode := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Pilot company", "Device owner", ownerCode, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Different company", "Outside administrator", outsiderCode, 0); err != nil {
		t.Fatal(err)
	}
	var tenant, member, skill, version string
	var manifest struct {
		Digest string `json:"archive_sha256"`
	}
	var raw []byte
	if err := s.DB.QueryRow(`SELECT m.tenant,m.id,s.id,v.id,v.manifest FROM tenants t
		JOIN members m ON m.tenant=t.id JOIN skills s ON s.tenant=t.id JOIN skill_versions v ON v.skill=s.id
		WHERE t.name=$1 AND m.name=$2 AND m.role='admin' AND s.slug=$3`, "Pilot company", "Device owner", protocol.DocumentDigestSkillSlug).
		Scan(&tenant, &member, &skill, &version, &raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	execFixture(t, s.DB, "INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Peer administrator','admin',$3)",
		uuid.NewString(), tenant, protocol.SHA([]byte(peerCode)))
	device, token := uuid.NewString(), protocol.Token()
	execFixture(t, s.DB, `INSERT INTO devices(id,tenant,member,alias,os,arch,build,agent,token,expires)
		VALUES($1,$2,$3,'Employee Windows','windows','x64','26100.4349',$4,$5,$6)`, device, tenant, member, protocol.Version,
		protocol.SHA([]byte(token)), time.Now().Add(time.Hour).Unix())
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL, s.Config.GatewayURL = server.URL, server.URL
	login := func(account, code string) *http.Client {
		t.Helper()
		jar, _ := cookiejar.New(nil)
		portal := &http.Client{Jar: jar}
		requestPreview(t, portal, server.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return portal
	}
	owner := login("Device owner", ownerCode)
	peer := login("Peer administrator", peerCode)
	outsider := login("Outside administrator", outsiderCode)
	worker := server.Client()
	root := "/api/v1/devices/" + device
	path := root + "/installations/" + skill + "/manual-discovery"
	input := map[string]any{"skill_version_id": version, "observed_digest": manifest.Digest, "witnessed": true}
	stamp := time.Now()
	report := func(discovered string) {
		t.Helper()
		stamp = stamp.Add(time.Millisecond)
		observed := protocol.WireTime(stamp)
		items := []protocol.InstallationObservation{}
		if discovered != "missing" {
			entry := protocol.InstallationObservation{Device: device, Skill: skill, Observed: &version, Digest: &manifest.Digest,
				Discovered: discovered, Smoke: "unknown", Evidence: "none"}
			if discovered != "unknown" {
				entry.Evidence, entry.Verified = "automatic", &observed
			}
			items = append(items, entry)
		}
		requestPreview(t, worker, server.URL, "POST", root+"/inventory", token, protocol.InventoryInput{ObservedAt: observed, Skills: items}, 200, nil)
	}
	assertEvidence := func(actor *http.Client, discovery, evidence string, eligible int, witness string) {
		t.Helper()
		var list struct {
			Items []struct {
				Discovery string `json:"host_discovered"`
				Evidence  string `json:"evidence_type"`
				Eligible  int    `json:"can_confirm_discovery"`
				Witness   string `json:"evidence_member_id"`
				Sample    string `json:"smoke_verified"`
				Time      string `json:"verified_at"`
			}
		}
		requestPreview(t, actor, server.URL, "GET", root+"/installations", "", nil, 200, &list)
		if len(list.Items) != 1 {
			t.Fatal(list.Items)
		}
		item := list.Items[0]
		if item.Discovery != discovery || item.Evidence != evidence || item.Eligible != eligible || item.Witness != witness || item.Sample != "unknown" ||
			(witness != "" && item.Time == "") {
			t.Fatalf("unexpected installation evidence %+v", item)
		}
	}
	config := protocol.SHA([]byte("original config"))
	var sequence int64
	beat := func(digest string) {
		t.Helper()
		sequence++
		requestPreview(t, worker, server.URL, "POST", root+"/heartbeat", token, protocol.HeartbeatInput{
			Sequence: sequence, Observed: protocol.WireTime(time.Now()), Agent: protocol.Version, Client: protocol.OptionalString(protocol.Codex),
			Build: "26100.4349", Config: &digest, Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{Installed: "passed"}),
		}, 200, nil)
	}
	beat(config)
	report("unknown")
	assertEvidence(owner, "unknown", "none", 1, "")
	assertEvidence(peer, "unknown", "none", 0, "")
	requestPreview(t, outsider, server.URL, "POST", path, "", input, 404, nil)
	requestPreview(t, peer, server.URL, "POST", path, "", input, 404, nil)
	requestPreview(t, worker, server.URL, "POST", path, token, input, 401, nil)
	input["witnessed"] = false
	requestPreview(t, owner, server.URL, "POST", path, "", input, 400, nil)
	input["witnessed"] = true
	input["observed_digest"] = protocol.SHA([]byte("stale"))
	requestPreview(t, owner, server.URL, "POST", path, "", input, 409, nil)
	input["observed_digest"] = manifest.Digest
	first := requestPreview(t, owner, server.URL, "POST", path, "", input, 200, nil)
	if repeated := requestPreview(t, owner, server.URL, "POST", path, "", input, 200, nil); first != repeated {
		t.Fatal("reconfirmation replaced the existing observation")
	}
	report("unknown")
	assertEvidence(owner, "yes", "manual_evidence", 0, member)
	assertEvidence(peer, "yes", "manual_evidence", 0, member)
	var records auditPage
	requestPreview(t, owner, server.URL, "GET", "/api/v1/tenant/audit-events?action=skill.discovery.confirm", "", nil, 200, &records)
	if len(records.Items) != 1 || records.Items[0].Actor != member || records.Items[0].ObjectID != device || records.Items[0].Occurred == "" {
		t.Fatalf("missing manual discovery audit %+v", records.Items)
	}
	var automatic int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM skill_activity WHERE tenant=$1 AND kind=$2", tenant, hostDiscovered).Scan(&automatic); err != nil || automatic != 0 {
		t.Fatalf("manual evidence was counted as automated discovery %d: %v", automatic, err)
	}
	beat(protocol.SHA([]byte("different config")))
	beat(config)
	assertEvidence(owner, "unknown", "none", 1, "")
	requestPreview(t, owner, server.URL, "POST", path, "", input, 200, nil)
	report("no")
	assertEvidence(owner, "no", "automatic", 0, "")
	if denied := requestPreview(t, owner, server.URL, "POST", path, "", input, 409, nil); !strings.Contains(denied, manualDiscoveryUnavailable.code) {
		t.Fatal(denied)
	}
	report("unknown")
	assertEvidence(owner, "unknown", "none", 1, "")
	requestPreview(t, owner, server.URL, "POST", path, "", input, 200, nil)
	report("missing")
	report("unknown")
	assertEvidence(owner, "unknown", "none", 1, "")
}
