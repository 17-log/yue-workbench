package management

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestConnectorsAndOneClickDistributionBundles(t *testing.T) {
	dir := t.TempDir()
	downloadsDir := filepath.Join(dir, "dist")
	if err := os.MkdirAll(downloadsDir, 0755); err != nil {
		t.Fatal(err)
	}
	fakeWinInstaller := []byte("MZ-FAKE-SIGNED-WINDOWS-INSTALLER-PAYLOAD-DO-NOT-TOUCH")
	if err := os.WriteFile(filepath.Join(downloadsDir, "YUE-Workbench-Windows-x64-Setup.exe"), fakeWinInstaller, 0644); err != nil {
		t.Fatal(err)
	}
	// Create a valid fake macOS installer zip with an executable file inside.
	var macZipBuf bytes.Buffer
	zw := zip.NewWriter(&macZipBuf)
	hdr := &zip.FileHeader{Name: "YUE Workbench.app/Contents/MacOS/YUE-Launcher", Method: zip.Deflate}
	hdr.SetMode(0755)
	fw, _ := zw.CreateHeader(hdr)
	_, _ = fw.Write([]byte("MACHO-BINARY"))
	_ = zw.Close()
	if err := os.WriteFile(filepath.Join(downloadsDir, "YUE-Workbench-macOS-Apple-Silicon.zip"), macZipBuf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
	fakeLinuxArm64 := []byte("\x7fELF-FAKE-LINUX-ARM64-BINARY")
	if err := os.WriteFile(filepath.Join(downloadsDir, "YUE-Workbench-Linux-arm64"), fakeLinuxArm64, 0755); err != nil {
		t.Fatal(err)
	}

	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{
		PublicURL:  h.URL,
		GatewayURL: h.URL,
		DataDir:    filepath.Join(dir, "data"),
		Downloads:  downloadsDir,
		Mode:       "all",
		SelfHosted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	adminCode := protocol.Token()
	if err := s.Bootstrap("分发测试企业", "管理员", adminCode, 10_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, csrf := loginPortal(t, h.URL, adminCode)

	// 1. Create an Enterprise MCP Connector with encrypted header.
	var conn connectorView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors", map[string]any{
		"slug":         "dingtalk-mcp",
		"name":         "钉钉办公连接器",
		"summary":      "对接企业钉钉审批、日程与知识库",
		"transport":    "streamable_http",
		"endpoint_url": "https://mcp.example.internal/dingtalk",
		"headers":      map[string]string{"Authorization": "Bearer secret-mcp-token"},
	}, 201, &conn)
	if !conn.HasHeaders || len(conn.Headers) != 0 {
		t.Fatalf("portal create response should hide raw headers: %+v", conn)
	}

	// Portal listing should not leak secret headers.
	var portalList struct {
		Items []connectorView `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/connectors", nil, 200, &portalList)
	if len(portalList.Items) != 1 || portalList.Items[0].Slug != "dingtalk-mcp" || len(portalList.Items[0].Headers) != 0 {
		t.Fatalf("unexpected portal connector list: %+v", portalList.Items)
	}

	// A bound device only receives the gateway URL, never corporate credentials.
	deviceToken, _ := enrollTestDevice(t, s, h.URL, adminClient, csrf)
	devReq, _ := http.NewRequest("GET", h.URL+"/api/v1/connectors", nil)
	devReq.Header.Set("Authorization", "Bearer "+deviceToken)
	devResp, err := http.DefaultClient.Do(devReq)
	if err != nil || devResp.StatusCode != 200 {
		t.Fatalf("device connector list failed: %v %v", devResp, err)
	}
	var devList struct {
		Items []connectorView `json:"items"`
	}
	_ = json.NewDecoder(devResp.Body).Decode(&devList)
	devResp.Body.Close()
	if len(devList.Items) != 1 || !devList.Items[0].Proxied || devList.Items[0].EndpointURL != h.URL+"/gateway/mcp/dingtalk-mcp" || len(devList.Items[0].Headers) != 0 || strings.Contains(j(devList), "secret-mcp-token") {
		t.Fatalf("expected a secret-free device proxy, got %+v", devList.Items)
	}

	// 2. Fetch onboarding config + token and verify round-trip parsing.
	var onboardResp struct {
		Filename string                     `json:"filename"`
		Profile  protocol.OnboardingProfile `json:"profile"`
		Token    string                     `json:"token"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/onboarding-config", nil, 200, &onboardResp)
	if !strings.HasPrefix(onboardResp.Token, protocol.OnboardingTokenPrefix) {
		t.Fatalf("unexpected token format: %q", onboardResp.Token)
	}
	parsed, err := protocol.ParseOnboarding([]byte(onboardResp.Token))
	if err != nil {
		t.Fatalf("parse onboarding token failed: %v", err)
	}
	if parsed.PortalURL != h.URL || parsed.TrustRoot != s.TrustRoot() || parsed.TenantName != "分发测试企业" {
		t.Fatalf("unexpected parsed onboarding profile: %+v", parsed)
	}

	// 3. Download one-click Windows bundle ZIP and verify untouched installer bytes + yue-onboard.json.
	winResp, err := adminClient.Get(h.URL + "/api/v1/deployment-bundles/windows-x64")
	if err != nil || winResp.StatusCode != 200 {
		t.Fatalf("windows bundle download failed: %v %v", winResp, err)
	}
	winBundleBytes, _ := io.ReadAll(winResp.Body)
	winResp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(winBundleBytes), int64(len(winBundleBytes)))
	if err != nil {
		t.Fatalf("invalid windows bundle zip: %v", err)
	}
	entries := map[string][]byte{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		entries[f.Name], _ = io.ReadAll(rc)
		rc.Close()
	}
	if !bytes.Equal(entries["YUE-Workbench-Windows-x64-Setup.exe"], fakeWinInstaller) {
		t.Fatal("windows installer bytes inside bundle were altered!")
	}
	bundleProfile, err := protocol.ParseOnboarding(entries["yue-onboard.json"])
	if err != nil || bundleProfile.PortalURL != h.URL || bundleProfile.TrustRoot != s.TrustRoot() {
		t.Fatalf("invalid yue-onboard.json inside bundle: %+v %v", bundleProfile, err)
	}
	if len(entries["安装与接入说明.txt"]) == 0 || len(entries["SHA256SUMS.txt"]) == 0 {
		t.Fatal("missing readme or SHA256SUMS.txt in bundle")
	}

	// 4. Download one-click macOS Apple Silicon bundle ZIP and verify executable mode preserved.
	macResp, err := adminClient.Get(h.URL + "/api/v1/deployment-bundles/macos-arm64")
	if err != nil || macResp.StatusCode != 200 {
		t.Fatalf("macos bundle download failed: %v %v", macResp, err)
	}
	macBundleBytes, _ := io.ReadAll(macResp.Body)
	macResp.Body.Close()
	mzr, err := zip.NewReader(bytes.NewReader(macBundleBytes), int64(len(macBundleBytes)))
	if err != nil {
		t.Fatalf("invalid macos bundle zip: %v", err)
	}
	foundLauncher := false
	foundOnboard := false
	macEntries := map[string][]byte{}
	for _, f := range mzr.File {
		rc, _ := f.Open()
		macEntries[f.Name], _ = io.ReadAll(rc)
		rc.Close()
		if f.Name == "YUE Workbench.app/Contents/MacOS/YUE-Launcher" {
			foundLauncher = true
			if f.Mode()&0111 == 0 {
				t.Fatalf("macOS launcher lost executable permission bit: mode=%o", f.Mode())
			}
		}
		if f.Name == "yue-onboard.json" {
			foundOnboard = true
		}
	}
	if !foundLauncher || !foundOnboard {
		t.Fatalf("macOS bundle missing entries: launcher=%v onboard=%v", foundLauncher, foundOnboard)
	}
	macReadme := string(macEntries["安装与接入说明.txt"])
	if !strings.Contains(macReadme, `xattr -cr "./YUE Workbench.app"`) {
		t.Fatalf("macOS bundle README missing Gatekeeper xattr workaround:\n%s", macReadme)
	}
	macSums := string(macEntries["SHA256SUMS.txt"])
	if strings.Contains(macSums, "YUE-Workbench-macOS-Apple-Silicon.zip") {
		t.Fatalf("macOS bundle SHA256SUMS.txt referenced missing outer zip:\n%s", macSums)
	}
	expectedLauncherLine := protocol.SHA(macEntries["YUE Workbench.app/Contents/MacOS/YUE-Launcher"]) + "  YUE Workbench.app/Contents/MacOS/YUE-Launcher"
	expectedOnboardLine := protocol.SHA(macEntries["yue-onboard.json"]) + "  yue-onboard.json"
	if !strings.Contains(macSums, expectedLauncherLine) || !strings.Contains(macSums, expectedOnboardLine) {
		t.Fatalf("macOS bundle SHA256SUMS.txt missing expected extracted entries:\n%s", macSums)
	}

	// 5. Download one-click Linux ARM64 bundle ZIP and verify executable mode + untouched bytes + checksums.
	armResp, err := adminClient.Get(h.URL + "/api/v1/deployment-bundles/linux-arm64")
	if err != nil || armResp.StatusCode != 200 {
		t.Fatalf("linux-arm64 bundle download failed: %v %v", armResp, err)
	}
	armBundleBytes, _ := io.ReadAll(armResp.Body)
	armResp.Body.Close()
	azr, err := zip.NewReader(bytes.NewReader(armBundleBytes), int64(len(armBundleBytes)))
	if err != nil {
		t.Fatalf("invalid linux-arm64 bundle zip: %v", err)
	}
	armEntries := map[string][]byte{}
	foundArmBin := false
	for _, f := range azr.File {
		rc, _ := f.Open()
		armEntries[f.Name], _ = io.ReadAll(rc)
		rc.Close()
		if f.Name == "YUE-Workbench-Linux-arm64" {
			foundArmBin = true
			if f.Mode()&0111 == 0 {
				t.Fatalf("linux-arm64 binary lost executable permission bit: mode=%o", f.Mode())
			}
		}
	}
	if !foundArmBin || !bytes.Equal(armEntries["YUE-Workbench-Linux-arm64"], fakeLinuxArm64) {
		t.Fatalf("linux-arm64 bundle missing or altered binary")
	}
	expectedArmLine := protocol.SHA(fakeLinuxArm64) + "  YUE-Workbench-Linux-arm64"
	if !strings.Contains(string(armEntries["SHA256SUMS.txt"]), expectedArmLine) {
		t.Fatalf("linux-arm64 SHA256SUMS.txt missing binary checksum:\n%s", string(armEntries["SHA256SUMS.txt"]))
	}
}
