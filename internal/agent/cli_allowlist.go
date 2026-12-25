package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Keep both policy formats on the same narrow set of literal command prefixes.
func readOnlyPrefixes() []string {
	var prefixes []string
	for _, cmd := range cliCommands {
		if cmd.AgentSafe {
			prefixes = append(prefixes, cmd.Name)
			prefixes = append(prefixes, cmd.AgentSafeAliases...)
		}
	}
	return prefixes
}

func cliPrefixes() []string {
	var prefixes []string
	commands := readOnlyPrefixes()
	for _, bin := range []string{"yue", "yue-agent"} {
		for _, cmd := range commands {
			prefixes = append(prefixes, bin+" "+cmd)
		}
	}
	return prefixes
}

func claudeRules() []string {
	rules := cliPrefixes()
	for i, prefix := range rules {
		rules[i] = "Bash(" + prefix + ":*)"
	}
	return rules
}

func mergeClaudeRules(doc map[string]any, rec *syncClientRecord) bool {
	if os.Getenv("YUE_NO_CLI_ALLOWLIST") == "1" {
		return false
	}
	perms, ok := doc["permissions"].(map[string]any)
	if !ok {
		if doc["permissions"] != nil {
			return false
		}
		perms = map[string]any{}
		doc["permissions"] = perms
	}
	allow, ok := perms["allow"].([]any)
	if !ok && perms["allow"] != nil {
		return false
	}
	before := len(allow)
	for _, rule := range claudeRules() {
		if !slices.Contains(allow, any(rule)) {
			allow = append(allow, rule)
			// Record only additions. An identical pre-existing grant belongs to the user.
			if !slices.Contains(rec.CLIGrants, rule) {
				rec.CLIGrants = append(rec.CLIGrants, rule)
			}
		}
	}
	perms["allow"] = allow
	return len(allow) > before
}

const codexRulesHeader = "# Managed by YUE Workbench (yue-readonly.rules)"

func codexRulesPath(home string) string {
	return filepath.Join(home, ".codex", "rules", "yue-readonly.rules")
}

func codexRules() []byte {
	var b strings.Builder
	fmt.Fprintln(&b, codexRulesHeader)
	for _, prefix := range cliPrefixes() {
		pattern, _ := json.Marshal(strings.Fields(prefix))
		fmt.Fprintf(&b, "prefix_rule(pattern = %s, decision = \"allow\", justification = \"Read-only YUE query\")\n", pattern)
	}
	return []byte(b.String())
}

// Do not follow linked rule directories or replace a user's file at the same path.
func updateCodexRules(home string, remove bool) (bool, error) {
	return codexRulesChange(home, remove, true)
}

func codexRulesChange(home string, remove, apply bool) (bool, error) {
	if !remove && os.Getenv("YUE_NO_CLI_ALLOWLIST") == "1" {
		return false, nil
	}
	path := codexRulesPath(home)
	for _, dir := range []string{filepath.Join(home, ".codex"), filepath.Dir(path)} {
		st, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return false, err
		}
		if !st.IsDir() {
			return false, nil
		}
	}
	st, err := os.Lstat(path)
	if err == nil {
		if !st.Mode().IsRegular() {
			return false, nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		first, _, _ := strings.Cut(string(data), "\n")
		if strings.TrimSpace(first) != codexRulesHeader {
			return false, nil
		}
		if remove {
			return true, os.Remove(path)
		}
		if bytes.Equal(data, codexRules()) {
			return false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if remove {
		return false, nil
	}
	if !apply {
		return true, nil
	}
	return true, writeAtomic0600(path, codexRules())
}

// Restoring the original settings already restores the user's grants.
// Only edit grants separately for older ledgers without a settings entry.
func cleanCLIAllowlists(home, id string, handledSettings bool, rec *syncClientRecord) (bool, error) {
	switch id {
	case "codex":
		return updateCodexRules(home, true)
	case "claude_code":
		settings := filepath.Join(home, ".claude", "settings.json")
		if !handledSettings && len(rec.CLIGrants) > 0 && !linkedPath(home, settings) {
			return stripClientConfig(settings, id, &syncClientRecord{CLIGrants: rec.CLIGrants})
		}
	}
	return false, nil
}

func stripClaudeGrants(doc map[string]any, rec *syncClientRecord) bool {
	perms, _ := doc["permissions"].(map[string]any)
	allow, _ := perms["allow"].([]any)
	rules := claudeRules()
	kept := slices.DeleteFunc(allow, func(entry any) bool {
		s, ok := entry.(string)
		return ok && slices.Contains(rules, s) && slices.Contains(rec.CLIGrants, s)
	})
	if len(kept) != len(allow) {
		perms["allow"] = kept
		return true
	}
	return false
}

func inspectCLIAllowlist(home string) map[string]any {
	doc, _ := readExistingJSONMap(filepath.Join(home, ".claude", "settings.json"))
	perms, _ := doc["permissions"].(map[string]any)
	allow, _ := perms["allow"].([]any)
	configured := true
	for _, rule := range claudeRules() {
		configured = configured && slices.Contains(allow, any(rule))
	}
	path := codexRulesPath(home)
	data, _ := readRegularFileOptional(path)
	return map[string]any{"claude_code_configured": configured, "codex_configured": bytes.Equal(data, codexRules()), "codex_rules_path": path}
}
