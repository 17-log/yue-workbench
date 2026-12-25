package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

type testCLIRelease struct {
	rel       cliRelease
	body      []byte
	downloads int
	exe       string
}

func newTestCLIRelease(t *testing.T) (*cliFixture, *testCLIRelease) {
	t.Helper()
	oldVersion, oldRoot := buildVersion, protocol.EmbeddedTrustRoot
	oldPath, oldSelf, oldRename := cliExecutablePath, cliSelfTest, cliUpdateRename
	t.Cleanup(func() {
		buildVersion, protocol.EmbeddedTrustRoot = oldVersion, oldRoot
		cliExecutablePath, cliSelfTest, cliUpdateRename = oldPath, oldSelf, oldRename
	})
	buildVersion = "1.0.3"
	protocol.EmbeddedTrustRoot = ""
	osName, arch := cliPlatform()
	exeName := "yue"
	if runtime.GOOS == "windows" {
		exeName = "yue.exe"
	}
	x := &testCLIRelease{body: []byte("new bytes"), exe: filepath.Join(t.TempDir(), exeName)}
	writeTestFile(t, x.exe, []byte("original"))
	cliExecutablePath = func() (string, error) { return x.exe, nil }
	x.rel = cliRelease{OK: true, Configured: true, Available: true, Version: "1.0.4",
		CLIReleaseAsset: protocol.CLIReleaseAsset{OS: osName, Arch: arch, File: "yue-next", SHA256: protocol.SHA(x.body), Size: int64(len(x.body))},
		DownloadPath:    cliDownloadEndpoint + "?os=" + osName + "&arch=" + arch}
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+cliKey || r.URL.Query().Get("os") != osName || r.URL.Query().Get("arch") != arch {
			t.Fatal(r.URL)
		}
		switch r.URL.Path {
		case "/api/v1/client/cli-release":
			if err := json.NewEncoder(w).Encode(x.rel); err != nil {
				t.Fatal(err)
			}
		case cliDownloadEndpoint:
			x.downloads++
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(x.body)
		default:
			t.Fatal(r.URL)
		}
	})
	return f, x
}

func TestB9UpdateCheckStatuses(t *testing.T) {
	f, x := newTestCLIRelease(t)
	writer, err := Open(f.a.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for _, tc := range []struct {
		configured, available bool
		version, code         string
	}{
		{false, false, "", "UPDATE_NOT_CONFIGURED"},
		{true, false, "1.0.4", "UPDATE_UNSUPPORTED_PLATFORM"},
		{true, true, "1.0.3", "UP_TO_DATE"},
		{true, true, "v1.0.3-rc.1", "UP_TO_DATE"},
		{true, true, "1.0.3+build.99", "UP_TO_DATE"},
		{true, true, "1.0.2", "UP_TO_DATE"},
		{true, true, "1.0.10", "UPDATE_AVAILABLE"},
	} {
		x.rel.Configured, x.rel.Available, x.rel.Version = tc.configured, tc.available, tc.version
		got := f.json(t, 0, "update", "--check", "--yes", "--json")
		if got["code"] != tc.code || got["current"] != "1.0.3" || got["latest"] != tc.version || got["signature"] != "unpinned" || got["configured"] != tc.configured || got["available"] != (tc.code == "UPDATE_AVAILABLE") || got["applied"] != nil {
			t.Fatal(got)
		}
		if tc.code != "UPDATE_AVAILABLE" {
			if got = f.json(t, 0, "update", "--yes", "--compact"); got["applied"] != false || got["code"] != tc.code {
				t.Fatal(got)
			}
		}
	}
	protocol.EmbeddedTrustRoot = "pinned"
	if got := f.json(t, 0, "update", "--check", "--json"); got["signature"] != "required" || x.downloads != 0 {
		t.Fatal(got)
	}
	x.rel.Version = "unknown"
	if got := f.json(t, 1, "update", "--yes", "--json"); got["code"] != "UPDATE_CHECK_FAILED" || x.downloads != 0 {
		t.Fatal(got)
	}
	f.json(t, 1, "update", "--force", "--json")
}

func TestB10UpdateApplySecurityAndRollback(t *testing.T) {
	rootPub, root, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	serverPub, server, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, code string
		downloads  int
	}{
		{"short", "CLI_UPDATE_CHECKSUM_MISMATCH", 1},
		{"oversize", "CLI_UPDATE_CHECKSUM_MISMATCH", 1},
		{"checksum", "CLI_UPDATE_CHECKSUM_MISMATCH", 1},
		{"size-limit", "CLI_UPDATE_CHECKSUM_MISMATCH", 0},
		{"zero", "CLI_UPDATE_CHECKSUM_MISMATCH", 0},
		{"invalid-hash", "CLI_UPDATE_CHECKSUM_MISMATCH", 0},
		{"external", "UPDATE_CHECK_FAILED", 0},
		{"traversal", "UPDATE_CHECK_FAILED", 0},
		{"platform", "UPDATE_CHECK_FAILED", 0},
		{"missing", "CLI_UPDATE_SIGNATURE_REQUIRED", 1},
		{"bad", "CLI_UPDATE_SIGNATURE_INVALID", 1},
		{"server-key", "CLI_UPDATE_SIGNATURE_INVALID", 1},
		{"invalid-root", "CLI_UPDATE_SIGNATURE_INVALID", 1},
		{"self-test", "CLI_UPDATE_SELFTEST_FAILED", 1},
		{"first-rename", "CLI_ERROR", 1},
		{"rollback", "CLI_ERROR", 1},
		{"app", "UPDATE_MANAGED_BY_INSTALLER", 0},
		{"json", "UPDATE_AVAILABLE", 0},
		{"compact", "UPDATE_AVAILABLE", 0},
		{"decline", "UPDATE_AVAILABLE", 0},
		{"unpinned", "UPDATED", 1},
		{"pinned", "UPDATED", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, x := newTestCLIRelease(t)
			r := &x.rel
			protocol.EmbeddedTrustRoot = base64.StdEncoding.EncodeToString(rootPub)
			msg := protocol.CLIReleaseMessage(r.OS, r.Arch, r.Version, r.SHA256)
			r.SignatureB64 = base64.StdEncoding.EncodeToString(ed25519.Sign(root, msg))
			tests, renames := 0, 0
			cliSelfTest = func(ctx context.Context, path, version string) error {
				tests++
				if filepath.Dir(path) != filepath.Dir(x.exe) || version != r.Version || waveRead(t, path) != string(x.body) {
					t.Fatal(path, version)
				}
				if tc.name == "self-test" {
					return errors.New("wrong version")
				}
				return nil
			}
			cliUpdateRename = func(a, b string) error {
				renames++
				if (tc.name == "rollback" && renames == 2) || (tc.name == "first-rename" && renames == 1) {
					return errors.New("simulated failure")
				}
				return replace(a, b)
			}
			args := []string{"update", "--yes", "--json"}
			switch tc.name {
			case "short":
				x.body = x.body[:3]
			case "oversize":
				x.body = append(x.body, '!')
			case "checksum":
				x.body[0] = '!'
			case "zero":
				r.Size = 0
			case "size-limit":
				r.Size = (128 << 20) + 1
			case "invalid-hash":
				r.SHA256 = strings.Repeat("z", 64)
			case "external":
				r.DownloadPath = "https://example.org" + r.DownloadPath
			case "traversal":
				r.DownloadPath = cliDownloadEndpoint + "/../logout"
			case "platform":
				r.OS = "other"
			case "missing":
				r.SignatureB64 = ""
			case "bad":
				r.SignatureB64 = "!!!"
			case "invalid-root":
				protocol.EmbeddedTrustRoot = "YQ=="
			case "server-key":
				s, err := f.a.LoadDirectSession()
				if err != nil {
					t.Fatal(err)
				}
				s.SigningPublicKeyB64 = base64.StdEncoding.EncodeToString(serverPub)
				if err := f.a.SaveDirectSession(s); err != nil {
					t.Fatal(err)
				}
				r.SignatureB64 = base64.StdEncoding.EncodeToString(ed25519.Sign(server, msg))
			case "app":
				cliExecutablePath = func() (string, error) { return "/Applications/YUE.app/Contents/MacOS/yue", nil }
			case "json", "compact":
				args = []string{"update", "--" + tc.name}
			case "unpinned":
				protocol.EmbeddedTrustRoot = " "
				r.SignatureB64 = ""
			}
			switch tc.code {
			case "UPDATED":
				writeTestFile(t, x.exe+".bak", []byte("older"))
				got := f.json(t, 0, args...)
				if got["code"] != tc.code || got["applied"] != true || got["version"] != r.Version || got["path"] != x.exe || got["backup_path"] != x.exe+".bak" || got["hint"] != "运行 yue sync 刷新 AI 客户端授权" || tests != 1 || renames != 2 || waveRead(t, x.exe+".bak") != "original" || waveRead(t, x.exe) != string(x.body) {
					t.Fatal(got)
				}
				if st, err := os.Stat(x.exe); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0755 {
					t.Fatal(st, err)
				}
			case "UPDATE_AVAILABLE":
				if tc.name == "decline" {
					if out := f.run(t, 0, "update"); !strings.Contains(out, "[y/N]") {
						t.Fatal(out)
					}
				} else if got := f.json(t, 0, args...); got["applied"] != false || got["code"] != tc.code {
					t.Fatal(got)
				}
			default:
				got := f.json(t, 1, args...)
				if got["code"] != tc.code || got["applied"] != false {
					t.Fatal(got)
				}
				if tc.name == "rollback" && renames != 3 {
					t.Fatal(renames)
				}
				if (strings.Contains(tc.code, "SIGNATURE") || strings.Contains(tc.code, "CHECKSUM")) && tests != 0 {
					t.Fatal("unverified file executed")
				}
			}
			if tc.code != "UPDATED" && waveRead(t, x.exe) != "original" {
				t.Fatal("original changed")
			}
			left, err := filepath.Glob(filepath.Join(filepath.Dir(x.exe), ".yue-update-*"))
			if err != nil || len(left) != 0 || x.downloads != tc.downloads {
				t.Fatal(left, err, x.downloads)
			}
		})
	}
}

func TestB11YueTrustSignCLIReleaseEndToEnd(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "yue-trust")
	binary := filepath.Join(dir, "yue-next")
	if runtime.GOOS == "windows" {
		tool += ".exe"
		binary += ".exe"
	}
	build := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("go", append([]string{"build"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	build("-o", tool, "../../cmd/yue-trust")
	build("-ldflags", "-X github.com/17-log/yue-workbench/internal/agent.buildVersion=1.0.4", "-o", binary, "../../cmd/yue")
	seed := filepath.Join(dir, "seed")
	manifest := filepath.Join(dir, "cli-release.json")
	public, err := exec.Command(tool, "--seed-file", seed, "init").Output()
	if err != nil {
		t.Fatal(err)
	}
	pub, err := exec.Command(tool, "--seed-file", seed, "public").Output()
	if err != nil || !bytes.Equal(pub, public) {
		t.Fatal(err)
	}
	osName, arch := cliPlatform()
	unsigned := fmt.Sprintf(`{"version":"1.0.4","published_at":"2026-12-25T00:00:00Z","assets":[{"os":%q,"arch":%q,"file":%q}]}`, osName, arch, filepath.Base(binary))
	writeTestFile(t, manifest, []byte(unsigned))
	flags := []string{"--seed-file", seed, "--manifest", manifest}
	sign := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command(tool, args...).CombinedOutput()
		if err != nil || string(out) != waveRead(t, manifest) {
			t.Fatalf("%v: %s", err, out)
		}
		return out
	}
	out := sign(append([]string{"sign-cli-release"}, flags...)...)
	if !bytes.Equal(out, sign(append(flags, "sign-cli-release")...)) {
		t.Fatal("different signatures")
	}
	var m protocol.CLIReleaseManifest
	if err := json.Unmarshal(out, &m); err != nil || len(m.Assets) != 1 {
		t.Fatal(err)
	}
	asset := m.Assets[0]
	data, err := os.ReadFile(binary)
	if err != nil || asset.Size != int64(len(data)) || asset.SHA256 != protocol.SHA(data) || asset.SignatureB64 == "" {
		t.Fatal(asset, err)
	}
	f, x := newTestCLIRelease(t)
	protocol.EmbeddedTrustRoot = strings.TrimSpace(string(pub))
	x.rel.CLIReleaseAsset = asset
	x.rel.Version = m.Version
	x.body = data
	if err := runUpdateSelfTest(t.Context(), binary, "1.0.5"); err == nil {
		t.Fatal("wrong version passed self-test")
	}
	got := f.json(t, 0, "update", "--yes", "--json")
	if got["code"] != "UPDATED" || got["signature"] != "required" || x.downloads != 1 || waveRead(t, x.exe+".bak") != "original" {
		t.Fatal(got)
	}
	if err := runUpdateSelfTest(t.Context(), x.exe, m.Version); err != nil {
		t.Fatal(err)
	}

	oversized := filepath.Join(dir, "too-large")
	writeTestFile(t, oversized, nil)
	if err := os.Truncate(oversized, (128<<20)+1); err != nil {
		t.Fatal(err)
	}
	invalid := []string{
		`{"version":"1.0.4","assets":[]}`,
		strings.Replace(unsigned, "1.0.4", "", 1),
		unsigned + strings.Repeat(" ", 65537),
		strings.Replace(unsigned, filepath.Base(binary), "../other", 1),
		strings.Replace(unsigned, filepath.Base(binary), "too-large", 1),
		strings.Replace(unsigned, osName, "invalid", 1),
		strings.Replace(unsigned, arch, "bad", 1),
	}
	if os.Symlink(binary, filepath.Join(dir, "link")) == nil {
		invalid = append(invalid, strings.Replace(unsigned, filepath.Base(binary), "link", 1))
	}
	for _, raw := range invalid {
		writeTestFile(t, manifest, []byte(raw))
		if err := exec.Command(tool, append(flags, "sign-cli-release")...).Run(); err == nil || waveRead(t, manifest) != raw {
			t.Fatal("invalid manifest signed or changed")
		}
	}
}

// These checks compile and link the clients. They do not execute either target.
func TestB12CLIStaticBuilds(t *testing.T) {
	for _, target := range []struct{ osName, arch string }{{"windows", "amd64"}, {"darwin", "arm64"}} {
		t.Run(target.osName+"-"+target.arch, func(t *testing.T) {
			cmd := exec.Command("go", "build", "-o", filepath.Join(t.TempDir(), "yue"), "../../cmd/yue")
			cmd.Env = append(os.Environ(), "GOOS="+target.osName, "GOARCH="+target.arch, "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}
