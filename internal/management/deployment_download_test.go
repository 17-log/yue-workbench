package management

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/web"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestProductionInstallerDownloadTracksMatchingTenantApproval(t *testing.T) {
	const target, build = "windows-x64", "26100.4349"
	name := deploymentInstallers[target]
	s := openTestServer(t, Config{Mode: "management", Demo: true, DataDir: t.TempDir(), Model: "fixture-text",
		Price: ledger.Price{ID: "fixture", Input: "1.00", Cached: "0.10", Output: "1.00"}, InputLimit: 128, OutputLimit: 32})
	ownerKey, outsiderKey := protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Download tenant", "Owner", ownerKey, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Other tenant", "Other owner", outsiderKey, 0); err != nil {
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
		c := *anonymous
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, host.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	owner, outsider := login("owner", ownerKey), login("Other owner", outsiderKey)
	requestPreview(t, anonymous, host.URL, "GET", "/downloads/"+name, "", nil, 404, nil)
	requestPreview(t, owner, host.URL, "GET", "/downloads/SHA256SUMS.txt", "", nil, 404, nil)
	slot := uuid.NewString()
	begin := func(client *http.Client, platform string) map[string]any {
		t.Helper()
		var response map[string]any
		requestPreview(t, client, host.URL, "POST", "/api/v1/deployment-attempts", "",
			map[string]string{"slot": slot, "target": platform}, 200, &response)
		return response
	}
	var tenant, member string
	if err := s.DB.QueryRow(`SELECT t.id,m.id FROM tenants t JOIN members m ON m.tenant=t.id
		WHERE t.name='Download tenant' AND m.role='admin'`).Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	publish := func(sha string) string {
		t.Helper()
		release, deployer := uuid.NewString(), uuid.NewString()
		manifest := protocol.ReleaseManifest{ID: release, Tenant: tenant, Mode: protocol.ReleaseModeProduction,
			Model: s.Config.Model, Price: s.Config.Price.ID, Spec: protocol.ReleaseSpec{Deployer: deployer,
				Support: []protocol.OSSupport{{OS: "windows", Arch: "x64", Builds: []string{build}}}},
			Components: []protocol.Artifact{{ID: deployer, Version: protocol.Version, Size: int64(len(name)), SHA256: sha}}}
		signed, err := protocol.SignRelease(t.Context(), manifest, s.signer)
		if err != nil {
			t.Fatal(err)
		}
		execFixture(t, s.DB, `INSERT INTO releases(id,tenant,version,state,manifest,signature,digest,created,creator)
			VALUES($1,$2,$1,'approved',$3,$4,$5,$6,$7)`, release, tenant, []byte(signed.Manifest), signed.Signature,
			protocol.SHA(signed.Manifest), time.Now().Unix(), member)
		return release
	}
	publish(protocol.SHA([]byte("different installer")))
	pending := begin(owner, target)
	if pending["installer"] != installerApprovalPending || pending["download_url"] != nil || pending["code"] == nil {
		t.Fatalf("unmatched approved release opened download or blocked enrollment: %+v", pending)
	}
	id := pending["attempt_id"].(string)
	path := "/deployment-download/" + id
	requestPreview(t, owner, host.URL, "GET", path, "", nil, 404, nil)
	sha := protocol.SHA([]byte(name))
	release := publish(sha)
	if ready := begin(owner, target); ready["attempt_id"] != id || ready["download_url"] != path || ready["installer_sha256"] != sha {
		t.Fatalf("matching approval did not unlock the exact installer: %+v", ready)
	}
	for _, check := range []struct {
		client *http.Client
		target string
	}{{outsider, target}, {owner, "macos-x64"}} {
		if result := begin(check.client, check.target); result["download_url"] != nil {
			t.Fatalf("approval escaped its tenant or platform: %+v", result)
		}
	}
	requestPreview(t, outsider, host.URL, "GET", path, "", nil, 404, nil)
	requestPreview(t, owner, host.URL, "HEAD", path, "", nil, 200, nil)
	got := requestPreviewKey(t, owner, host.URL, "GET", path, "", uuid.NewString(), nil, 206, nil, map[string]string{"Range": "bytes=0-2"})
	if got != name[:3] {
		t.Fatalf("unexpected immutable download data %q", got)
	}
	code := pending["code"].(string)
	report := protocol.DeploymentPrecheck{OS: "windows", Arch: "x64", Build: build, Agent: protocol.Version, Result: "candidate"}
	requestPreview(t, anonymous, host.URL, "POST", "/api/v1/deployment-precheck", code, report, 200, nil)
	verifier := protocol.Token()
	var authorization protocol.DeviceAuthorization
	requestPreviewKey(t, anonymous, host.URL, "POST", "/api/v1/device-authorizations", "", uuid.NewString(),
		map[string]string{"device_alias": "Pinned Windows fixture", "os": report.OS, "arch": report.Arch, "os_build": build,
			"agent_version": protocol.Version, "code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256"},
		201, &authorization, map[string]string{protocol.DeploymentCodeHeader: code})
	requestPreview(t, owner, host.URL, "POST", "/api/v1/device-authorizations/confirm", "",
		map[string]string{"authorization_id": authorization.ID, "user_code": authorization.UserCode, "decision": "approve"}, 200, nil)
	var device protocol.DeviceToken
	requestPreview(t, anonymous, host.URL, "POST", "/api/v1/device-authorizations/token", "",
		map[string]string{"device_code": authorization.DeviceCode, "code_verifier": verifier}, 200, &device)
	bound, err := targetFor(t.Context(), s.DB, tenant, device.Device)
	if err != nil || bound.installerSHA256 != sha || bound.installerVersion != protocol.Version {
		t.Fatalf("binding did not retain the approved portal snapshot: %+v, %v", bound, err)
	}
	execFixture(t, s.DB, "UPDATE releases SET state='revoked' WHERE id=$1", release)
	requestPreview(t, owner, host.URL, "HEAD", path, "", nil, 404, nil)
	requestPreviewKey(t, owner, host.URL, "GET", path, "", uuid.NewString(), nil, 404, nil, map[string]string{"Range": "bytes=3-5"})

	// A restart can install a fresh, separately approved snapshot at the same
	// product version. A partial download must never resume with those bytes.
	host.Close()
	replacement := strings.ToLower(name)
	s.downloads = pinnedDownloadFixture(t, replacement)
	host = httptest.NewServer(s.Handler())
	defer host.Close()
	s.Config.PublicURL = host.URL
	replacementRelease := publish(protocol.SHA([]byte(replacement)))
	requestPreviewKey(t, owner, host.URL, "GET", path, "", uuid.NewString(), nil, 409, nil, map[string]string{"Range": "bytes=3-5"})
	if changed := begin(owner, target); changed["attempt_id"] != id || changed["installer"] != "changed" || changed["download_url"] != nil {
		t.Fatalf("old attempt acquired a new archive: %+v", changed)
	}
	r, err := s.releaseReady(t.Context(), s.DB, tenant, replacementRelease)
	if err != nil {
		t.Fatal(err)
	}
	identity := Identity{Tenant: tenant, Member: member}
	if err := s.checkTarget(t.Context(), s.DB, identity, r, bound, "apply_release", ""); !errors.Is(err, releaseInstallerMismatch) {
		t.Fatalf("a device enrolled with the old archive was eligible for a different archive: %v", err)
	}
	if err := s.checkTarget(t.Context(), s.DB, identity, r, bound, "rollback_managed_state", "skills"); err != nil {
		t.Fatalf("rollback of approved configuration became unavailable: %v", err)
	}
	// An attempt from a previous database version can safely start an entire
	// download, but cannot assume its earlier partial file was the new archive.
	slot = uuid.NewString()
	fresh := begin(owner, target)
	newID := fresh["attempt_id"].(string)
	newPath := fresh["download_url"].(string)
	execFixture(t, s.DB, "UPDATE deployment_attempts SET downloaded=1 WHERE id=$1", newID)
	requestPreviewKey(t, owner, host.URL, "GET", newPath, "", uuid.NewString(), nil, 409, nil, map[string]string{"Range": "bytes=3-5"})
	if got := requestPreview(t, owner, host.URL, "GET", newPath, "", nil, 200, nil); got != replacement {
		t.Fatalf("full download returned unexpected bytes %q", got)
	}
	requestPreviewKey(t, owner, host.URL, "GET", newPath, "", uuid.NewString(), nil, 206, nil, map[string]string{"Range": "bytes=3-5"})
}

func pinnedDownloadFixture(t *testing.T, windowsPayload string) web.Downloads {
	t.Helper()
	dir := t.TempDir()
	const notices = "THIRD-PARTY-NOTICES.txt"
	root := protocol.SHA([]byte("isolated root fixture"))
	macArm, macIntel := deploymentInstallers["macos-arm64"], deploymentInstallers["macos-x64"]
	digests := map[string]string{}
	put := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		digests[name] = protocol.SHA(data)
	}
	for platform, files := range map[string][]string{
		"windows": {deploymentInstallers["windows-x64"], "yue-server-windows-x64.exe", notices},
		"macos":   {macArm, macIntel, "yue-server-macos-amd64", "yue-server-macos-arm64", notices},
	} {
		entries := map[string]any{}
		for _, file := range files {
			payload := file
			if file == deploymentInstallers["windows-x64"] {
				payload = windowsPayload
			}
			put(file, []byte(payload))
			entries[file] = map[string]any{"sha256": digests[file], "size_bytes": len(payload)}
		}
		signing := map[string]map[string]any{
			"windows": {"certificate_thumbprint": strings.Repeat("A", 40), "verified": []string{"setup", "server", "agent_payload", "uninstaller_payload"}},
			"macos":   {"team_id": "ABCDE12345", "notarized_application_archives": map[string]string{macArm: uuid.NewString(), macIntel: uuid.NewString()}},
		}
		proof, err := json.Marshal(map[string]any{"schema_version": 1, "target": platform, "source_revision": strings.Repeat("a", 40),
			"verified_at": at(time.Now().Unix()), "trust_root_sha256": root, "files": entries, "signing": signing[platform]})
		if err != nil {
			t.Fatal(err)
		}
		put("release-evidence-"+platform+".json", proof)
	}
	var sums strings.Builder
	for name, hash := range digests {
		fmt.Fprintf(&sums, "%s  %s\n", hash, name)
	}
	put("SHA256SUMS.txt", []byte(sums.String()))
	downloads, err := web.OpenDownloads(dir, false, digests["SHA256SUMS.txt"], root)
	if err != nil {
		t.Fatal(err)
	}
	return downloads
}
