package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestReleaseObservationAllowsCodexAccessibilityMarker(t *testing.T) {
	a := Agent{Dir: t.TempDir(), State: State{Release: "signed-release"}}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(a.codexHome(), "config.toml")
	initial := "model = 'primary'\nsandbox_mode = 'workspace-write'\n"
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(initial)
	a.State.ReleaseConfigSHA = protocol.SHA([]byte(initial))
	if got := a.observedRelease(protocol.Codex, nil); got != a.State.Release || a.State.ReleaseSettingsSHA == "" {
		t.Fatalf("could not verify and upgrade old configuration digest: %q", got)
	}
	write("[tui]\nscreen_reader_detection_done = true\n" + "\n# root is serialized before the table\n")
	if got := a.observedRelease(protocol.Codex, nil); got != "" {
		t.Fatal("lost configuration root remained verified")
	}
	write(initial + "\n[tui]\nscreen_reader_detection_done = true\n")
	if got := a.observedRelease(protocol.Codex, nil); got != a.State.Release {
		t.Fatalf("Codex startup marker invalidated the signed release: %q", got)
	}
	for _, changed := range []string{
		"model = 'another'\nsandbox_mode = 'workspace-write'\n",
		"model = 'primary'\nsandbox_mode = 'danger-full-access'\n",
		initial + "\n[projects.'/another-workspace']\ntrust_level = 'trusted'\n",
		initial + "\n[tui]\nscreen_reader_detection_done = 'invalid'\n",
	} {
		write(changed)
		if a.observedRelease(protocol.Codex, nil) != "" {
			t.Fatalf("configuration change remained verified: %q", changed)
		}
	}
}
