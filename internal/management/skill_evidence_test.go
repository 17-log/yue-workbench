package management

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestInventorySmokeRequiresSameSkillVersionAndSettledUsage(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 8192, OutputLimit: 1024, DataDir: t.TempDir(),
		Price: ledger.Price{ID: "test", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	tenant, device, modelToken := setUpUpstreamTenant(t, s, 100000)
	deviceToken := protocol.Token()
	if _, err := s.DB.Exec("UPDATE devices SET token=$1 WHERE id=$2", protocol.SHA([]byte(deviceToken)), device); err != nil {
		t.Fatal(err)
	}
	var skill, version, author string
	var raw []byte
	if err := s.DB.QueryRow(`SELECT s.id,v.id,v.author,v.manifest FROM skills s JOIN skill_versions v ON v.skill=s.id
		WHERE s.tenant=$1 AND s.slug=$2`, tenant, protocol.MeetingSkillSlug).Scan(&skill, &version, &author, &raw); err != nil {
		t.Fatal(err)
	}
	var manifest skillpack.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil || !protocol.MeetingSmoke(manifest.Slug, manifest.Smoke) {
		t.Fatalf("missing approved sample: %+v %v", manifest, err)
	}
	nextVersion := uuid.NewString()
	body := "---\nname: yue-meeting-notes\ndescription: Synthetic next version\n---\n\n# Tools\n"
	nextRaw, zip, err := skillpack.BuildWithSmoke(tenant, skill, manifest.Slug, manifest.Name, manifest.Summary, "1.1.0", body, manifest.Smoke)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := skillpack.Sign(t.Context(), nextRaw, s.signer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,signature,created,published_at)
		VALUES($1,$2,$3,'1.1.0','published',$4,$5,$6,$7,$7)`, nextVersion, skill, author, nextRaw, zip, sig, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL, s.Config.GatewayURL = server.URL, server.URL
	c := server.Client()
	run := uuid.NewString()
	requestPreviewKey(t, c, server.URL, "POST", "/gateway/v1/responses", modelToken, uuid.NewString(),
		map[string]any{"model": s.Config.Model, "input": "synthetic verified tool use"}, 200, nil,
		map[string]string{protocol.SampleRunHeader: run, protocol.SampleSkillHeader: version})
	path := "/api/v1/devices/" + device
	beat := protocol.HeartbeatInput{Sequence: 1, Observed: protocol.WireTime(time.Now()), Agent: protocol.Version,
		Client: protocol.OptionalString(protocol.Codex), Build: "26100.4349", Config: protocol.OptionalString(protocol.SHA([]byte("fixture"))),
		Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{
			Installed: "passed", Launch: "passed", Tools: "passed", Business: "passed"})}
	requestPreviewKey(t, c, server.URL, "POST", path+"/heartbeat", deviceToken, uuid.NewString(), beat, 200, nil,
		map[string]string{protocol.SampleRunHeader: run})

	stamp := time.Now()
	for _, tc := range []struct{ version, digest, want string }{
		{version, manifest.Digest, "passed"},
		{nextVersion, protocol.SHA(zip), "unknown"},
		{version, manifest.Digest, "passed"},
	} {
		stamp = stamp.Add(time.Millisecond)
		observed := protocol.WireTime(stamp)
		inventory := protocol.InventoryInput{ObservedAt: observed, Skills: []protocol.InstallationObservation{
			{Device: device, Skill: skill, Observed: &tc.version, Digest: &tc.digest, Discovered: "yes",
				Smoke: "passed", Evidence: "automatic", Verified: &observed},
		}}
		requestPreview(t, c, server.URL, "POST", path+"/inventory", deviceToken, inventory, 200, nil)
		requestPreview(t, c, server.URL, "POST", path+"/inventory", deviceToken, inventory, 200, nil)
		var stored, smoke, discovery string
		if err := s.DB.QueryRow(`SELECT observed_version,smoke_verified,host_discovered FROM device_inventory_skills
			WHERE device=$1 AND skill=$2`, device, skill).Scan(&stored, &smoke, &discovery); err != nil {
			t.Fatal(err)
		}
		if stored != tc.version || smoke != tc.want || discovery != "yes" {
			t.Fatalf("version %s: discovery %s, smoke %s", stored, discovery, smoke)
		}
		if tc.version == version {
			tx, err := s.DB.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			req := protocol.SHA([]byte("idempotent update fixture"))
			for range 2 {
				if err = enqueueSkillActivity(t.Context(), tx, tenant, device, nextVersion, req, stamp); err != nil {
					tx.Rollback()
					t.Fatal(err)
				}
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := map[string]int{installVerified: 1, updateVerified: 1, updateRequested: 1, rollbackVerified: 1, hostDiscovered: 2, samplePassed: 1}
	for kind, total := range want {
		var got int
		err := s.DB.QueryRow("SELECT COUNT(*) FROM skill_activity WHERE tenant=$1 AND skill=$2 AND kind=$3", tenant, skill, kind).Scan(&got)
		if err != nil || got != total {
			t.Fatalf("%s count=%d, expected %d: %v", kind, got, total, err)
		}
	}

}

func TestDocumentDigestEvidenceUsesAnIndependentSettledRun(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 8192, OutputLimit: 1024, DataDir: t.TempDir(),
		Price: ledger.Price{ID: "test", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	tenant, device, modelToken := setUpUpstreamTenant(t, s, 100000)
	deviceToken := protocol.Token()
	execFixture(t, s.DB, "UPDATE devices SET token=$1 WHERE id=$2", protocol.SHA([]byte(deviceToken)), device)
	var skill, version string
	var raw []byte
	if err := s.DB.QueryRow(`SELECT s.id,v.id,v.manifest FROM skills s JOIN skill_versions v ON v.skill=s.id
		WHERE s.tenant=$1 AND s.slug=$2`, tenant, protocol.DocumentDigestSkillSlug).Scan(&skill, &version, &raw); err != nil {
		t.Fatal(err)
	}
	var manifest skillpack.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil || !protocol.DocumentDigestSmoke(manifest.Slug, manifest.Smoke) {
		t.Fatalf("seeded document sample is missing: %v", err)
	}
	if !documentSmokeApproved(manifest.Slug, "1.0.0", nil, true) || documentSmokeApproved(manifest.Slug, "1.0.0", nil, false) ||
		documentSmokeApproved(manifest.Slug, "1.0.1", nil, true) {
		t.Fatal("legacy approval must apply only to the original system-authored digest skill")
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	c := server.Client()
	run := uuid.NewString()
	path := "/api/v1/devices/" + device
	stamp := time.Now()
	report := func(runID, expected string) {
		t.Helper()
		stamp = stamp.Add(time.Millisecond)
		observed := protocol.WireTime(stamp)
		inventory := protocol.InventoryInput{ObservedAt: observed, Skills: []protocol.InstallationObservation{
			{Device: device, Skill: skill, Observed: &version, Digest: &manifest.Digest, Discovered: "yes",
				Smoke: "passed", Evidence: "automatic", Verified: &observed, SampleRun: &runID},
		}}
		requestPreview(t, c, server.URL, "POST", path+"/inventory", deviceToken, inventory, 200, nil)
		var got string
		if err := s.DB.QueryRow("SELECT smoke_verified FROM device_inventory_skills WHERE device=$1 AND skill=$2", device, skill).Scan(&got); err != nil || got != expected {
			t.Fatalf("digest sample: got %q, expected %q, %v", got, expected, err)
		}
	}
	for range 2 {
		requestPreviewKey(t, c, server.URL, "POST", "/gateway/v1/responses", modelToken, uuid.NewString(),
			map[string]any{"model": s.Config.Model, "input": "synthetic document tool turn"}, 200, nil,
			map[string]string{protocol.SampleRunHeader: run, protocol.SampleSkillHeader: version})
	}
	report(run, "unknown")
	requestPreviewKey(t, c, server.URL, "POST", "/gateway/v1/responses", modelToken, uuid.NewString(),
		map[string]any{"model": s.Config.Model, "input": "synthetic document tool completion"}, 200, nil,
		map[string]string{protocol.SampleRunHeader: run, protocol.SampleSkillHeader: version})
	report(uuid.NewString(), "unknown")
	report(run, "passed")
	var primary string
	if err := s.DB.QueryRow("SELECT observed_sample_run FROM devices WHERE id=$1", device).Scan(&primary); err != nil || primary != "" {
		t.Fatalf("skill sample replaced the independent deployment acceptance %q: %v", primary, err)
	}
}
