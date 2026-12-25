package skillpack

import (
	"strings"
	"testing"
)

func TestSkillMarker(t *testing.T) {
	for _, nl := range []string{"\n", "\r\n"} {
		head := strings.Join([]string{"---", "name: sample  ", "description: '中文'", "---", ""}, nl)
		body := nl + "# Example" + nl + "end"
		old := "<!-- yue:skill=old@1.0 -->"
		md := head + old + nl + nl + "# Example" + nl + "  " + old + nl + "end"
		got := InjectSkillMarker(md, "sample", "1.0.0")
		if got != head+"<!-- yue:skill=sample@1.0.0 -->"+nl+body || InjectSkillMarker(got, "sample", "1.0.0") != got {
			t.Fatalf("unexpected marker or changed frontmatter: %q", got)
		}
		next := InjectSkillMarker(got, "sample", "1.1.0-rc.2")
		if next != head+"<!-- yue:skill=sample@1.1.0-rc.2 -->"+nl+body || StripSkillMarker(next) != head+body {
			t.Fatalf("replacement failed: %q", next)
		}
	}
	const text = "inline <!-- yue:skill=old@1 --> stays\n"
	if got := InjectSkillMarker(text+"<!-- yue:skill=old@1 -->", "new-skill", "v1"); got != "<!-- yue:skill=new-skill@v1 -->\n"+text {
		t.Fatalf("no frontmatter: %q", got)
	}
	for _, version := range []string{"", "1+build", strings.Repeat("a", 33)} {
		if InjectSkillMarker(text, "sample", version) != text {
			t.Errorf("injected invalid version %q", version)
		}
	}
}
