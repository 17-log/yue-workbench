package management

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

const linuxRelease = "cli-release?os=linux&arch=x64"
const linuxDownload = clientBase + "cli-release/download?os=linux&arch=x64"

func writeV104File(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func setupV104Release(e *cliTestEnv) ([]byte, cliReleaseManifest) {
	e.t.Helper()
	dir := e.t.TempDir()
	e.s.Config.CLIReleaseDir = dir
	payload := []byte("YUE\x00CLI\n")
	a := cliReleaseAsset{OS: "linux", Arch: "x64", File: "yue-linux-x64", Size: int64(len(payload)), SHA256: strings.ToUpper(protocol.SHA(payload))}
	m := cliReleaseManifest{Version: "1.0.4", PublishedAt: "2026-12-25T00:00:00Z", Notes: "新增登录授权", Assets: []cliReleaseAsset{a}}
	writeV104File(e.t, dir, a.File, payload)
	writeV104File(e.t, dir, "cli-release.json", []byte(j(m)))
	return payload, m
}

func TestV104A9CLIReleaseMetadataDownloadAndTampering(t *testing.T) {
	e := newCLIEnv(t)
	for _, path := range []string{"cli-release", "cli-release/download"} {
		for _, platform := range []string{"", "?os=linux", "?arch=x64", "?os=darwin&arch=arm64", "?os=windows&arch=amd64"} {
			v104JSON(e.a2Env, "", "GET", clientBase+path+platform, e.token, nil, 400, "INVALID_REQUEST")
		}
	}
	get := func(path string) map[string]any { return v104Get(e.a2Env, e.token, path) }
	if out := get(linuxRelease); j(out) != `{"configured":false,"ok":true}` {
		t.Fatal(out)
	}
	e.call("", "GET", linuxDownload, nil, 404, nil, "Authorization", "Bearer "+e.token)
	data, m := setupV104Release(e)
	sum := protocol.SHA(data)
	want := map[string]any{"ok": true, "configured": true, "available": true, "version": "1.0.4", "published_at": "2026-12-25T00:00:00Z", "notes": "新增登录授权",
		"os": "linux", "arch": "x64", "file": "yue-linux-x64", "size": len(data), "sha256": sum, "signature_b64": "", "download_path": linuxDownload}
	if out := get(linuxRelease); j(out) != j(want) {
		t.Fatal(out)
	}
	if out := get("cli-release?os=macos&arch=arm64"); j(out) != `{"available":false,"configured":true,"ok":true,"version":"1.0.4"}` {
		t.Fatal(out)
	}
	e.call("", "GET", clientBase+"cli-release/download?os=macos&arch=arm64", nil, 404, nil, "Authorization", "Bearer "+e.token)
	w := e.call("", "GET", linuxDownload, nil, 200, nil, "Authorization", "Bearer "+e.token)
	h := w.Header()
	if !bytes.Equal(w.Body.Bytes(), data) || h.Get("Content-Length") != strconv.Itoa(len(data)) || h.Get("Content-Type") != "application/octet-stream" || h.Get("X-YUE-CLI-SHA256") != sum || !strings.Contains(h.Get("Content-Disposition"), "yue-linux-x64") {
		t.Fatal(h, w.Body)
	}
	dir := e.s.Config.CLIReleaseDir
	m.Assets[0].Signature = "dGVzdA=="
	writeV104File(t, dir, "cli-release.json", []byte(j(m)))
	if got := get(linuxRelease)["signature_b64"]; got != m.Assets[0].Signature {
		t.Fatal(got)
	}
	for _, bad := range [][]byte{[]byte("tampered"), []byte("short")} {
		writeV104File(t, dir, m.Assets[0].File, bad)
		v104JSON(e.a2Env, "", "GET", linuxDownload, e.token, nil, 409, "CLI_RELEASE_MISMATCH")
	}
}

func TestV104A9RejectInvalidManifestsAndSymlinks(t *testing.T) {
	e := newCLIEnv(t)
	_, m := setupV104Release(e)
	dir := e.s.Config.CLIReleaseDir
	check := func(configured bool) {
		t.Helper()
		out := v104Get(e.a2Env, e.token, linuxRelease)
		if out["configured"] != configured || configured && out["available"] != false {
			t.Fatal(out)
		}
		e.call("", "GET", linuxDownload, nil, 404, nil, "Authorization", "Bearer "+e.token)
	}
	manifest := "cli-release.json"
	raw := j(m)
	for _, bad := range []string{
		"{", strings.Repeat(" ", 64<<10) + raw, strings.Replace(raw, "1.0.4", "not-semver", 1),
		strings.Replace(raw, "yue-linux-x64", "../x", 1), strings.Replace(raw, m.Assets[0].SHA256, strings.Repeat("g", 64), 1),
		strings.Replace(raw, `"linux"`, `"android"`, 1), strings.Replace(raw, `"x64"`, `"x86"`, 1),
		strings.Replace(raw, `"size":8`, `"size":0`, 1), strings.Replace(raw, `"size":8`, `"size":134217729`, 1),
	} {
		writeV104File(t, dir, manifest, []byte(bad))
		check(false)
	}
	writeV104File(t, dir, manifest, []byte(raw))
	for _, file := range []string{m.Assets[0].File, manifest} {
		path := filepath.Join(dir, file)
		if err := os.Rename(path, path+".real"); err != nil {
			t.Fatal(err)
		}
		check(file != manifest)
		if err := os.Symlink(file+".real", path); err != nil {
			t.Fatal(err)
		}
		check(file != manifest)
	}
}

func TestCLIReleaseRolloutAndPause(t *testing.T) {
	e := newCLIEnv(t)
	_, m := setupV104Release(e)
	write := func() { writeV104File(t, e.s.Config.CLIReleaseDir, "cli-release.json", []byte(j(m))) }
	get := func() map[string]any { return v104Get(e.a2Env, e.token, linuxRelease) }
	pct := 0
	m.RolloutPercent = &pct
	for _, code := range []string{"UPDATE_DEFERRED", "UPDATE_PAUSED"} {
		m.Paused = code == "UPDATE_PAUSED"
		write()
		if got := get(); got["available"] != false || got["code"] != code || got["download_path"] != nil {
			t.Fatal(got)
		}
		v104JSON(e.a2Env, "", "GET", linuxDownload, e.token, nil, 409, code)
	}
	m.Paused = false
	for _, v := range []int{-1, 101} {
		pct = v
		write()
		if got := get(); got["configured"] != false {
			t.Fatal(got)
		}
	}
	pct = 100
	write()
	if got := get(); got["available"] != true {
		t.Fatal(got)
	}
	e.call("", "GET", linuxDownload, nil, 200, nil, "Authorization", "Bearer "+e.token)
	// Raising the rollout threshold must never drop an existing member.
	var eligible int
	for i := range 200 {
		id := Identity{Tenant: "tenant", Member: strconv.Itoa(i)}
		pct = 30
		if m.holdReason(id) == "" {
			eligible++
			pct = 50
			if m.holdReason(id) != "" {
				t.Fatal(id)
			}
		}
	}
	if eligible == 0 || eligible == 200 {
		t.Fatalf("eligible: %d", eligible)
	}
}
