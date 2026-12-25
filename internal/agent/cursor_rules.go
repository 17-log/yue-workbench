package agent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/17-log/yue-workbench/internal/skillpack"
)

func cursorRuleMarker(slug string) string { return "<!-- yue-managed-rule: " + slug + " -->" }

// Read only a regular, YUE-owned rule beside this Cursor skills root. An
// unrelated file with the same name must survive install, update and restore.
func cursorRulePath(skillDir, slug string) (string, []byte, error) {
	if !skillSlug.MatchString(slug) || filepath.Base(skillDir) != slug {
		return "", nil, errSkillConflict
	}
	return readCursorRule(filepath.Join(filepath.Dir(filepath.Dir(skillDir)), "rules"), slug)
}

func readCursorRule(dir, slug string) (string, []byte, error) {
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return "", nil, errSkillConflict
	}
	path := filepath.Join(dir, slug+".mdc")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	if !bytes.Contains(raw, []byte(cursorRuleMarker(slug))) {
		return "", nil, nil
	}
	return path, raw, nil
}

func writeCursorRule(skillDir, slug, summary string) error {
	path, old, err := cursorRulePath(skillDir, slug)
	if err != nil || path == "" {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
	if err != nil {
		return err
	}
	body := string(raw)
	if fm, md, has, err := skillpack.ParseSkillMarkdown(raw); err == nil && has {
		summary = cmp.Or(strings.TrimSpace(summary), fm.Description)
		body = md
	}
	desc, _ := json.Marshal(cmp.Or(strings.TrimSpace(summary), slug))
	content := fmt.Sprintf("---\ndescription: %s\nalwaysApply: false\n---\n%s\n\n%s\n", desc, cursorRuleMarker(slug), strings.TrimSpace(body))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return atomic(path, old, []byte(content))
}

func removeCursorRule(skillDir, slug string) error {
	path, old, err := cursorRulePath(skillDir, slug)
	if err != nil || old == nil {
		return err
	}
	return os.Remove(path)
}

// Direct installs do not appear in the configuration sync ledger.
func restoreCursorRules(home string, retained map[string]bool) (int, error) {
	dir := filepath.Join(home, ".cursor", "rules")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, entry := range entries {
		slug, ok := strings.CutSuffix(entry.Name(), ".mdc")
		if retained[slug] || !ok || !skillSlug.MatchString(slug) {
			continue
		}
		path, raw, err := readCursorRule(dir, slug)
		if err != nil {
			return changed, err
		}
		if raw != nil {
			if err := os.Remove(path); err != nil {
				return changed, err
			}
			changed++
		}
	}
	return changed, nil
}
