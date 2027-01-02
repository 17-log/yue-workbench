package protocol

import (
	"os"
	"strings"
	"testing"
)

func TestVersionMatchesMacBundle(t *testing.T) {
	if Version != "1.0.0" {
		t.Fatalf("Version = %q, want 1.0.0", Version)
	}
	plist, err := os.ReadFile("../packaging/macos/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"CFBundleVersion", "CFBundleShortVersionString"} {
		if !strings.Contains(string(plist), "<key>"+key+"</key><string>"+ProductVersion+"</string>") {
			t.Errorf("Info.plist %s must match %s", key, ProductVersion)
		}
	}
}
