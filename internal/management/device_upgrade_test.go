package management

import (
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

func TestDeviceUpgradeFollowsApprovalAndKeepsTheOriginalBinding(t *testing.T) {
	const build, older = "26100.4349", "0.20.0"
	name := deploymentInstallers["windows-x64"]
	s := openTestServer(t, Config{Mode: "management", Demo: true, DataDir: t.TempDir(), Model: "fixture-text",
		Price: ledger.Price{ID: "fixture", Input: "1", Cached: "1", Output: "1"}, InputLimit: 128, OutputLimit: 32})
	adminKey, memberKey, outsideKey := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Upgrade tenant", "Admin", adminKey, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Outside tenant", "Outside admin", outsideKey, 0); err != nil {
		t.Fatal(err)
	}
	s.downloads = pinnedDownloadFixture(t, name)
	s.Config.Demo = false
	s.Config.Upstream = "https://models.invalid/v1/responses"
	host := httptest.NewServer(s.Handler())
	defer host.Close()
	s.Config.PublicURL = host.URL
	anonymous := host.Client()
	login := func(account, code string) *http.Client {
		t.Helper()
		c := *anonymous
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, host.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	var tenant, admin string
	if err := s.DB.QueryRow(`SELECT t.id,m.id FROM tenants t JOIN members m ON m.tenant=t.id
		WHERE t.name='Upgrade tenant' AND m.role='admin'`).Scan(&tenant, &admin); err != nil {
		t.Fatal(err)
	}
	member, device, token := uuid.NewString(), uuid.NewString(), protocol.Token()
	execFixture(t, s.DB, "INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Employee','member',$3)",
		member, tenant, protocol.SHA([]byte(memberKey)))
	enrollment := protocol.SHA([]byte("prior package"))
	execFixture(t, s.DB, `INSERT INTO devices(id,tenant,member,alias,os,arch,build,agent,token,expires,
		enrollment_installer_sha256,enrollment_installer_version)
		VALUES($1,$2,$3,'Upgrade fixture','windows','x64',$4,$5,$6,$7,$8,$5)`,
		device, tenant, member, build, older, protocol.SHA([]byte(token)), time.Now().Add(time.Hour).Unix(), enrollment)
	owner := login("Employee", memberKey)
	sameTenantAdmin := login("admin", adminKey)
	outside := login("Outside admin", outsideKey)
	root := "/api/v1/devices/" + device + "/deployer-upgrade"
	get := func(want string) deviceUpgradeOffer {
		t.Helper()
		var offer deviceUpgradeOffer
		requestPreview(t, owner, host.URL, "GET", root, "", nil, 200, &offer)
		if offer.Status != want {
			t.Fatalf("upgrade offer %+v, want %s", offer, want)
		}
		return offer
	}
	get(installerApprovalPending)
	for _, client := range []*http.Client{sameTenantAdmin, outside} {
		requestPreview(t, client, host.URL, "GET", root, "", nil, 404, nil)
	}
	execFixture(t, s.DB, "UPDATE devices SET agent='999.0.0' WHERE id=$1", device)
	get("newer")
	execFixture(t, s.DB, "UPDATE devices SET agent=$1 WHERE id=$2", older, device)

	approve := func(payload, approvedBuild string) string {
		t.Helper()
		id, deployer := uuid.NewString(), uuid.NewString()
		m := protocol.ReleaseManifest{ID: id, Tenant: tenant, Mode: protocol.ReleaseModeProduction,
			Model: s.Config.Model, Price: s.Config.Price.ID, Spec: protocol.ReleaseSpec{Deployer: deployer,
				Support: []protocol.OSSupport{{OS: "windows", Arch: "x64", Builds: []string{approvedBuild}}}},
			Components: []protocol.Artifact{{ID: deployer, Version: protocol.Version, Size: int64(len(payload)), SHA256: protocol.SHA([]byte(payload))}}}
		signed, err := protocol.SignRelease(t.Context(), m, s.signer)
		if err != nil {
			t.Fatal(err)
		}
		execFixture(t, s.DB, `INSERT INTO releases(id,tenant,version,state,manifest,signature,digest,created,creator)
			VALUES($1,$2,$1,'approved',$3,$4,$5,$6,$7)`, id, tenant, []byte(signed.Manifest), signed.Signature,
			protocol.SHA(signed.Manifest), time.Now().Unix(), admin)
		return id
	}
	approve(name, "26100.4350")
	get(installerApprovalPending)
	release := approve(name, build)
	offer := get("ready")
	if offer.Current != older || offer.Offered != protocol.Version || offer.Digest != protocol.SHA([]byte(name)) {
		t.Fatalf("upgrade metadata does not match the approved archive: %+v", offer)
	}
	requestPreview(t, anonymous, host.URL, "GET", offer.DownloadURL, "", nil, 401, nil)
	for _, client := range []*http.Client{sameTenantAdmin, outside} {
		requestPreview(t, client, host.URL, "GET", offer.DownloadURL, "", nil, 404, nil)
	}
	count := func(table string, want int) {
		t.Helper()
		var n int
		if err := s.DB.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != want {
			t.Fatalf("%s has %d rows, want %d: %v", table, n, want, err)
		}
	}
	requestPreview(t, owner, host.URL, "HEAD", offer.DownloadURL, "", nil, 200, nil)
	count("device_upgrade_downloads", 0)
	if body := requestPreviewKey(t, owner, host.URL, "GET", offer.DownloadURL, "", uuid.NewString(), nil, 206, nil,
		map[string]string{"Range": "bytes=0-2"}); body != name[:3] {
		t.Fatalf("unexpected upgrade bytes: %q", body)
	}
	count("device_upgrade_downloads", 1)
	d, err := targetFor(t.Context(), s.DB, tenant, device)
	if err != nil || d.installerSHA256 != enrollment || d.installerVersion != older {
		t.Fatalf("download changed the existing device's version evidence: %+v, %v", d, err)
	}
	execFixture(t, s.DB, "UPDATE releases SET state='revoked' WHERE id=$1", release)
	get(installerApprovalPending)
	requestPreview(t, owner, host.URL, "GET", offer.DownloadURL, "", nil, 409, nil)

	host.Close()
	otherBytes := strings.ToLower(name)
	s.downloads = pinnedDownloadFixture(t, otherBytes)
	host = httptest.NewServer(s.Handler())
	defer host.Close()
	s.Config.PublicURL = host.URL
	approve(otherBytes, build)
	get("archive_changed")
	requestPreviewKey(t, owner, host.URL, "GET", offer.DownloadURL, "", uuid.NewString(), nil, 409, nil,
		map[string]string{"Range": "bytes=3-5"})

	beat := protocol.HeartbeatInput{Sequence: 1, Observed: protocol.WireTime(time.Now()), Agent: protocol.Version, Build: build,
		Validation: protocol.ValidationLayers{}.WithStatuses(protocol.Validation{})}
	requestPreview(t, anonymous, host.URL, "POST", "/api/v1/devices/"+device+"/heartbeat", token, beat, 200, nil)
	get("current")
	d, err = targetFor(t.Context(), s.DB, tenant, device)
	if err != nil || d.installerSHA256 != offer.Digest || d.installerVersion != protocol.Version {
		t.Fatalf("the updated device did not select its version-specific download: %+v, %v", d, err)
	}
	count("devices", 1)
	count("deployment_attempts", 0)
}
