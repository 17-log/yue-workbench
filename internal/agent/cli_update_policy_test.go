package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestUpdateAutoOptInBindingAndReceipt(t *testing.T) {
	f, x := newTestCLIRelease(t)
	t.Setenv("YUE_NO_AUTO_UPDATE", "")
	run := func(want string) {
		t.Helper()
		if got := f.json(t, 0, "update", "--auto", "run", "--json"); got["code"] != want {
			t.Fatal(got)
		}
	}
	status := func() cliObject { return f.json(t, 0, "update", "--status", "--json") }
	if got := status(); got["auto_enabled"] != false || got["rollback_available"] != false {
		t.Fatal(got)
	}
	run("AUTO_UPDATE_SKIPPED")
	before := waveRead(t, x.exe)
	if got := f.json(t, 0, "update", "--auto", "on", "--json"); got["auto_enabled"] != true {
		t.Fatal(got)
	}
	session, err := f.a.LoadDirectSession()
	if err != nil {
		t.Fatal(err)
	}
	wrong := session
	wrong.PortalURL = "https://different.invalid"
	if err := f.a.SaveDirectSession(wrong); err != nil {
		t.Fatal(err)
	}
	run("AUTO_UPDATE_SKIPPED")
	if err := f.a.SaveDirectSession(session); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YUE_NO_AUTO_UPDATE", "1")
	run("AUTO_UPDATE_SKIPPED")
	t.Setenv("YUE_NO_AUTO_UPDATE", "")
	for _, code := range []string{"UPDATE_PAUSED", "UPDATE_DEFERRED"} {
		f.json(t, 0, "update", "--auto", "on", "--json")
		x.rel.Code = code
		run(code)
		if got := status(); got["last_code"] != code || got["last_checked_at"] == "" {
			t.Fatal(got)
		}
		run("AUTO_UPDATE_SKIPPED")
	}
	x.rel.Code = ""
	if x.downloads != 0 || waveRead(t, x.exe) != before {
		t.Fatal("installed without authorization")
	}
	f.json(t, 0, "update", "--auto", "on", "--json")
	var probes int
	cliSelfTest = func(ctx context.Context, path, version string) error {
		probes++
		if version != x.rel.Version || waveRead(t, path) != string(x.body) {
			t.Fatalf("unexpected %s", version)
		}
		return nil
	}
	run("UPDATED")
	buildVersion = x.rel.Version
	run("AUTO_UPDATE_SKIPPED")
	if got := status(); got["last_code"] != "UPDATED" || got["auto_enabled"] != true || got["backup_version"] != "1.0.3" || got["rollback_available"] != true || probes != 1 || x.downloads != 1 {
		t.Fatal(got)
	}
	for _, bad := range []string{session.PortalURL, session.KeyRef, cliKey, x.exe} {
		if strings.Contains(waveRead(t, f.a.updateStateFile()), bad) {
			t.Fatalf("unexpected update state field")
		}
	}
	f.json(t, 0, "update", "--auto", "off", "--json")
	if status()["auto_enabled"] != false {
		t.Fatal("failed to disable")
	}
}

func TestUpdateRollbackRefusesTampering(t *testing.T) {
	f, x := newTestCLIRelease(t)
	old := buildVersion
	var probes int
	cliSelfTest = func(ctx context.Context, path, version string) error {
		probes++
		if probes == 2 && (version != old || waveRead(t, path) != "original") {
			t.Fatalf("unexpected backup version %s", version)
		}
		return nil
	}
	rollback := func(exit int, code string) {
		t.Helper()
		if got := f.json(t, exit, "update", "--rollback", "--yes", "--compact"); got["code"] != code {
			t.Fatal(got)
		}
	}
	writeTestFile(t, x.exe+".bak", []byte("not a managed backup"))
	rollback(1, "ROLLBACK_UNAVAILABLE")
	f.json(t, 0, "update", "--auto", "on", "--json")
	f.json(t, 0, "update", "--yes", "--json")
	buildVersion = x.rel.Version
	preview := f.json(t, 0, "update", "--rollback", "--json")
	if preview["applied"] != false || preview["version"] != old || probes != 1 {
		t.Fatal(preview)
	}
	writeTestFile(t, x.exe+".bak", []byte("untrusted"))
	rollback(1, "ROLLBACK_MISMATCH")
	writeTestFile(t, x.exe+".bak", []byte("original"))
	writeTestFile(t, x.exe, []byte("tampered"))
	rollback(1, "ROLLBACK_MISMATCH")
	writeTestFile(t, x.exe, x.body)
	if probes != 1 {
		t.Fatal("untrusted program ran")
	}
	// A rollback must work without network or valid credentials.
	if err := f.a.DirectLogout(); err != nil {
		t.Fatal(err)
	}
	rollback(0, "ROLLED_BACK")
	buildVersion = old
	if probes != 2 || waveRead(t, x.exe) != "original" {
		t.Fatal("rollback did not restore original")
	}
	rollback(1, "ROLLBACK_UNAVAILABLE")
	if st, err := f.a.readUpdateState(); err != nil || st.AutoFor != "" || st.LastCode != "ROLLED_BACK" || st.BackupSHA != "" {
		t.Fatal(st, err)
	}
}

func TestUpdateWriterAndSwapFailure(t *testing.T) {
	f, x := newTestCLIRelease(t)
	lock, err := lockCLIExecutable(x.exe)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.json(t, 1, "update", "--yes", "--json"); got["code"] != "AGENT_BUSY" || x.downloads != 0 {
		t.Fatal(got)
	}
	lock.Close()
	writer, err := Open(f.a.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	f.json(t, 0, "update", "--check", "--json")
	f.json(t, 0, "update", "--status", "--json")
	if got := f.json(t, 1, "update", "--yes", "--json"); got["code"] != "AGENT_BUSY" || x.downloads != 0 {
		t.Fatal(got)
	}
	writer.Close()
	writeTestFile(t, x.exe+".bak", []byte("previous"))
	cliSelfTest = func(context.Context, string, string) error { return nil }
	cliUpdateRename = func(from, to string) error {
		if to == x.exe && from != x.exe+".bak" {
			return errors.New("simulated")
		}
		return replace(from, to)
	}
	f.json(t, 1, "update", "--yes", "--json")
	if waveRead(t, x.exe) != "original" || waveRead(t, x.exe+".bak") != "previous" {
		t.Fatal("lost previous copy")
	}
	if got := f.json(t, 0, "update", "--status", "--json"); got["last_code"] != "UPDATE_FAILED" {
		t.Fatal(got)
	}
}

func TestUpdateRejectsUnsafeModes(t *testing.T) {
	f, x := newTestCLIRelease(t)
	for _, args := range []string{"--auto unknown", "--rollback --check", "--status --all", "--yes --auto on", "--targets codex", "--rollback --all", "--all --targets nope --yes", "foo --yes"} {
		f.json(t, 1, append([]string{"update", "--json"}, strings.Fields(args)...)...)
	}
	if x.downloads != 0 || waveRead(t, x.exe) != "original" {
		t.Fatal("unexpected update")
	}
	session, _ := f.a.LoadDirectSession()
	session.PortalURL = "http://work.example.org"
	session.AllowHTTP = true
	if err := f.a.SaveDirectSession(session); err != nil {
		t.Fatal(err)
	}
	if got := f.json(t, 1, "update", "--auto", "on", "--json"); got["code"] != "AUTO_UPDATE_INSECURE_PORTAL" {
		t.Fatal(got)
	}
	session.PortalURL = "http://127.0.0.1:8780"
	if err := f.a.SaveDirectSession(session); err != nil {
		t.Fatal(err)
	}
	f.json(t, 0, "update", "--auto", "on", "--json")
	f.a.State.TrustRoot = "pin"
	if f.a.updateRoot() != "pin" {
		t.Fatal("profile root ignored")
	}
	protocol.EmbeddedTrustRoot = "embedded"
	if f.a.updateRoot() != "embedded" {
		t.Fatal("embedded trust must take precedence")
	}
}

func TestUpdateAllTargetsAndPartialFailure(t *testing.T) {
	f := newCLIFixture(t)
	if got := f.json(t, 0, "update", "--all", "--yes", "--json"); got["skills"].(cliObject)["status"] != "no_managed_targets" {
		t.Fatal(got)
	}
	f.json(t, 0, "agent", "setup", "--target", "cursor", "--apply", "--json")
	dir := filepath.Join(f.home, ".cursor", "skills", "weekly", "SKILL.md")
	if got := f.json(t, 0, "update", "--all", "--json"); got["applied"] != false || got["skills"] != nil || !fileMissing(dir) {
		t.Fatal(got)
	}
	f.broken = true
	if got := f.json(t, 3, "update", "--all", "--yes", "--compact"); got["code"] != "UPDATE_SKILLS_PARTIAL" || got["skills"].(cliObject)["failed"] != float64(1) {
		t.Fatal(got)
	}
	f.broken = false
	got := f.json(t, 0, "update", "--all", "--yes", "--compact")
	if got["targets"].([]any)[0] != "cursor" || got["skills"].(cliObject)["installed"] != float64(1) || fileMissing(dir) {
		t.Fatal(got)
	}
	if !fileMissing(filepath.Join(f.home, ".claude", "skills", "weekly", "SKILL.md")) {
		t.Fatal("wrong client")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
