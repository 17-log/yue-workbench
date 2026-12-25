package web

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestInstallerDownloadsRequireAnApprovedSnapshot(t *testing.T) {
	testInstallerSnapshot(t, "")
}

func TestMergedCLIRelease(t *testing.T) {
	for _, scenario := range []string{"valid", "binary", "linux", "manifest", "missing", "signature", "extra", "duplicate check", "unknown check"} {
		t.Run(scenario, func(t *testing.T) { testInstallerSnapshot(t, scenario) })
	}
}

func testInstallerSnapshot(t *testing.T, scenario string) {
	dir := t.TempDir()
	first := installers[0]
	rootSHA256 := protocol.SHA([]byte("offline trust root"))
	put := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	builds := []buildEvidence{
		{Target: "windows", Signing: buildSigning{Certificate: strings.Repeat("A", 40), Verified: []string{"setup", "server", "agent_payload", "uninstaller_payload"}},
			Files: map[string]builtFile{windowsInstaller: {}, "yue-server-windows-x64.exe": {}, sourceNotices: {}}},
		{Target: "macos", Signing: buildSigning{Team: "ABCDE12345", Notarized: map[string]string{
			macArmInstaller: "ad1cc89a-a609-4cf9-8b28-b7ab83a6a4fd", macIntelInstaller: "76230434-0960-45b0-a660-9ccf3d2bd8ec",
		}}, Files: map[string]builtFile{macArmInstaller: {}, macIntelInstaller: {}, "yue-server-macos-arm64": {}, "yue-server-macos-amd64": {}, sourceNotices: {}}},
	}
	var files []string
	for _, item := range builds {
		for name := range item.Files {
			put(name, name)
			item.Files[name] = builtFile{SHA256: protocol.SHA([]byte(name)), Size: int64(len(name))}
			files = append(files, name)
		}
		files = append(files, "release-evidence-"+item.Target+".json")
	}
	sort.Strings(files)
	writeEvidence := func(e buildEvidence) {
		t.Helper()
		e.Schema, e.RootSHA256, e.Revision = 1, rootSHA256, strings.Repeat("a", 40)
		e.VerifiedAt = time.Now().UTC().Format(time.RFC3339)
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		put("release-evidence-"+e.Target+".json", string(raw))
	}
	for _, item := range builds {
		writeEvidence(item)
	}
	repin := func() string {
		t.Helper()
		var sums strings.Builder
		for i, name := range files {
			if i > 0 && name == files[i-1] {
				continue
			}
			body, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&sums, "%s  %s\n", protocol.SHA(body), name)
		}
		put(checksumFile, sums.String())
		return protocol.SHA([]byte(sums.String()))
	}
	if scenario != "" {
		m := protocol.CLIReleaseManifest{Version: "1.0.6", PublishedAt: "2026-01-01T00:00:00Z"}
		for _, name := range []string{"yue-linux-x64", "yue-linux-arm64", "yue-macos-arm64", "yue-macos-x64", "yue-windows-x64.exe"} {
			platform := cliPlatforms[name]
			put(name, name)
			files = append(files, name)
			entry := builtFile{SHA256: protocol.SHA([]byte(name)), Size: int64(len(name))}
			for _, build := range builds {
				if build.Target == platform.os {
					build.Files[name] = entry
				}
			}
			m.Assets = append(m.Assets, protocol.CLIReleaseAsset{OS: platform.os, Arch: platform.arch, File: name, SHA256: entry.SHA256, Size: entry.Size, SignatureB64: base64.StdEncoding.EncodeToString(make([]byte, 64))})
		}
		checks := append(builds[0].Signing.Verified, "cli_payload")
		switch scenario {
		case "missing":
			m.Assets = m.Assets[:4]
		case "signature":
			m.Assets[0].SignatureB64 = "AQ=="
		case "extra":
			put("other", "other")
			files = append(files, "other")
			builds[0].Files["other"] = builtFile{SHA256: protocol.SHA([]byte("other")), Size: 5}
		case "duplicate check":
			checks[4] = "server"
		case "unknown check":
			checks[4] = "other"
		}
		builds[0].Signing.Verified = checks
		for _, build := range builds {
			build.Files[cliManifest] = builtFile{SHA256: protocol.SHA([]byte(build.Target)), Size: 100}
			writeEvidence(build)
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, cliManifest)
		put(cliManifest, string(raw))
		pin := repin()
		switch scenario {
		case "binary":
			put("yue-macos-arm64", "Yue-macos-arm64")
		case "linux":
			put("yue-linux-x64", "Yue-linux-x64")
		case "manifest":
			put(cliManifest, string(raw)+" ")
		}
		_, err = OpenDownloads(dir, false, pin, rootSHA256)
		if (err == nil) != (scenario == "valid") {
			t.Fatalf("unexpected result for %s: %v", scenario, err)
		}
		return
	}
	pin := repin()
	get := func(d Downloads, name string, rangeHeader string, status int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/downloads/"+name, nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		Handler(d).ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s returned %d, want %d", name, rec.Code, status)
		}
		return rec.Body.String()
	}
	none, err := OpenDownloads(dir, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if none.Format() != "" {
		t.Fatal("production exposed candidate directory")
	}
	get(none, first, "", 404)
	demo, err := OpenDownloads(dir, true, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if demo.Format() != "preview" || get(demo, first, "", 200) != first {
		t.Fatal("preview download was lost")
	}
	if _, err = OpenDownloads(dir, false, protocol.SHA([]byte("another manifest")), rootSHA256); err == nil {
		t.Fatal("mismatched manifest was accepted")
	}
	if _, err = OpenDownloads(dir, false, pin, protocol.SHA([]byte("different offline root"))); err == nil {
		t.Fatal("installer for a different trust root was accepted")
	}
	approved, err := OpenDownloads(dir, false, pin, rootSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if approved.Format() != "signed" || get(approved, first, "", 200) != first || get(approved, first, "bytes=0-2", 206) != first[:3] {
		t.Fatal("approved download failed")
	}
	for _, p := range []struct{ os, arch, file string }{
		{"windows", "x64", windowsInstaller}, {"macos", "arm64", macArmInstaller}, {"macos", "x64", macIntelInstaller},
	} {
		digest, size := protocol.SHA([]byte(p.file)), int64(len(p.file))
		if !approved.MatchesInstaller(p.os, p.arch, digest, size) || approved.MatchesInstaller(p.os, p.arch, digest, size+1) ||
			demo.MatchesInstaller(p.os, p.arch, digest, size) {
			t.Fatalf("installer evidence not scoped to %s/%s", p.os, p.arch)
		}
	}
	if approved.MatchesInstaller("macos", "x64", protocol.SHA([]byte(macArmInstaller)), int64(len(macArmInstaller))) {
		t.Fatal("Intel release accepted an Apple Silicon installer")
	}
	put(first, "wrong bytes")
	if got := get(approved, first, "", 200); got != first {
		t.Fatal("unexpected modified download bytes")
	}
	if _, err = OpenDownloads(dir, false, pin, rootSHA256); err == nil {
		t.Fatal("modified bytes passed validation")
	}
	if _, err = OpenDownloads(dir, false, repin(), rootSHA256); err == nil || !strings.Contains(err.Error(), "differs from native build evidence") {
		t.Fatalf("updated checksums alone should not authorize other installer bytes: %v", err)
	}
	put(first, first)
	for _, c := range []struct {
		name, target, want string
		change             func(*buildEvidence)
	}{
		{"revisions", "macos", "same source revision", func(e *buildEvidence) { e.Revision = strings.Repeat("b", 40) }},
		{"Windows signer", "windows", "missing native signature", func(e *buildEvidence) { e.Signing.Verified = e.Signing.Verified[1:] }},
		{"macOS notarization", "macos", "missing native signature", func(e *buildEvidence) { delete(e.Signing.Notarized, macIntelInstaller) }},
		{"installer size", "macos", "installer size differs", func(e *buildEvidence) {
			file := e.Files[macArmInstaller]
			file.Size++
			e.Files[macArmInstaller] = file
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := "release-evidence-" + c.target + ".json"
			original, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			defer put(name, string(original))
			var evidence buildEvidence
			if err = json.Unmarshal(original, &evidence); err != nil {
				t.Fatal(err)
			}
			c.change(&evidence)
			raw, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			put(name, string(raw))
			if _, err = OpenDownloads(dir, false, repin(), rootSHA256); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("inconsistent release proof accepted: %v", err)
			}
		})
	}
	pin = repin()
	if err = os.Remove(filepath.Join(dir, "release-evidence-macos.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenDownloads(dir, false, pin, rootSHA256); err == nil {
		t.Fatal("missing release evidence was accepted")
	}
}
