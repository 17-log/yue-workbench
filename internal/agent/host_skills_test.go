package agent

import (
	"bufio"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostSkillDiscoveryRequiresMatchingEnabledRepoEntry(t *testing.T) {
	enabled, disabled := true, false
	root := t.TempDir()
	slug := "synthetic-skill"
	path := filepath.Join(root, ".agents", "skills", slug, "SKILL.md")
	for _, tc := range []struct {
		name  string
		entry hostSkill
		want  string
	}{
		{"managed repo", hostSkill{slug, path, "repo", &enabled}, "yes"},
		{"managed user", hostSkill{slug, path, "user", &enabled}, "yes"},
		{"disabled", hostSkill{slug, path, "repo", &disabled}, "no"},
		{"other scope", hostSkill{slug, path, "system", &enabled}, "no"},
		{"other file", hostSkill{slug, filepath.Join(root, "SKILL.md"), "repo", &enabled}, "no"},
		{"missing status", hostSkill{slug, path, "repo", nil}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := hostSkillList{Skills: []hostSkill{tc.entry}}
			if found := list.discovered(slug, path); found != tc.want {
				t.Fatalf("discovered = %s, wanted %s", found, tc.want)
			}
		})
	}
	if found := (hostSkillList{}).discovered(slug, path); found != "unknown" {
		t.Fatal("failed discovery was treated as evidence:", found)
	}
}

func TestHostReadSkipsNotificationsAndRejectsUnexpectedReplies(t *testing.T) {
	valid := `{"method":"account/updated","params":{}}` + "\n" + `{"id":2,"result":{"data":[]}}`
	var value struct{ Data []hostSkillList }
	if err := readHostResult(bufio.NewScanner(strings.NewReader(valid)), 2, &value); err != nil || value.Data == nil {
		t.Fatalf("result %+v, error %v", value, err)
	}
	for _, bad := range []string{`{"id":1,"result":{"data":[]}}`, `{"id":2,"error":{"code":-32601}}`} {
		if readHostResult(bufio.NewScanner(strings.NewReader(bad)), 2, &value) == nil {
			t.Fatal("accepted unrelated or failed response", bad)
		}
	}
}
