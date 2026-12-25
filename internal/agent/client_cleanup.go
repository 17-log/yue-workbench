package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Unlink removes connection data but keeps installed skills and their backup records.
func (a *Agent) cleanSyncedClientConfigs(ctx context.Context) (int, error) {
	home, err := a.userHomeDir()
	if err != nil {
		return 0, err
	}
	ledger, err := a.readMultiClientLedger()
	if err != nil {
		return 0, err
	}
	ledger.SelectedModel = ""
	count := 0
	for _, id := range SupportedClientIDs {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		rec := ledger.Clients[id]
		if rec == nil {
			if id != "codex" {
				continue
			}
			rec = &syncClientRecord{}
		}
		n, err := a.restoreClientConfigs(home, id, rec)
		count += n
		if err != nil {
			return count, err
		}
		if ledger.Clients[id] != nil {
			if len(rec.SkillDirs) == 0 {
				delete(ledger.Clients, id)
			}
			if err := a.saveMultiClientLedger(ledger); err != nil {
				return count, err
			}
		}
	}
	return count, nil
}

func (a *Agent) restoreClientConfigs(home, id string, rec *syncClientRecord) (int, error) {
	count := 0
	paths := a.pathsForClient(home, id)
	settings := filepath.Join(home, ".claude", "settings.json")
	handledSettings := false
	for _, f := range rec.Files {
		if !slices.Contains(paths.configFiles, f.Path) || linkedPath(home, f.Path) {
			return count, errCleanupScope
		}
		if f.BackupPath != "" && f.BackupPath != f.Path+".yue.bak" && !isConfigSnapshot(f.Path, f.BackupPath) {
			return count, errCleanupScope
		}
		// A later snapshot may contain the PAT. Never promote it to the original backup.
		for _, bak := range f.ResyncBackups {
			if isConfigSnapshot(f.Path, bak) {
				if err := os.Remove(bak); err != nil && !errors.Is(err, os.ErrNotExist) {
					return count, err
				}
			}
		}
		if f.ExistedBefore && (f.BackupPath == "" || fileMissing(f.BackupPath)) {
			f.BackupPath = firstConfigBackup(f.Path)
		}
		changed, err := restoreSingleFile(f.Path, f.BackupPath, f.ExistedBefore)
		if err != nil {
			return count, err
		}
		if !changed && f.ExistedBefore {
			changed, err = stripClientConfig(f.Path, id, rec)
			if err != nil {
				return count, err
			}
		}
		if changed {
			count++
		}
		if f.Path == settings {
			handledSettings = true
		}
	}
	changed, err := cleanCLIAllowlists(home, id, handledSettings, rec)
	if err != nil {
		return count, err
	}
	if changed {
		count++
	}
	*rec = syncClientRecord{SkillDirs: rec.SkillDirs}
	return count, nil
}

func isConfigSnapshot(path, backup string) bool {
	suffix, ok := strings.CutPrefix(backup, path+".yue.")
	return ok && configBackupName.MatchString(suffix)
}

func fileMissing(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

// If the pre-sync backup is gone, remove only fields written by this client.
func stripClientConfig(path, id string, rec *syncClientRecord) (bool, error) {
	raw, err := readRegularFileOptional(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false, err
	}
	doc := map[string]any{}
	if id == "codex" {
		if err := toml.Unmarshal(raw, &doc); err != nil {
			return false, err
		}
		providers, _ := doc["model_providers"].(map[string]any)
		delete(providers, "yue")
		removeModel := doc["model_provider"] == "yue" && doc["model"] == rec.Model
		if doc["model_provider"] == "yue" {
			delete(doc, "model_provider")
		}
		if removeModel {
			delete(doc, "model")
		}
		mergeManagedMapKey(doc, "mcp_servers", nil, &syncClientRecord{SyncedMCPKeys: rec.SyncedMCPKeys})
		data, err := patchCodexConfigTOML(raw, doc, removeModel, rec.SyncedMCPKeys)
		if err != nil || bytes.Equal(raw, data) {
			return false, err
		}
		return true, writeAtomic0600(path, data)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !json.Valid(raw) {
		return false, errors.New("客户端配置不是有效的 JSON")
	}
	if err := dec.Decode(&doc); err != nil {
		return false, err
	}
	changed := false
	stripEnv := func(env map[string]any, key, base, model string) {
		if token, _ := env[key].(string); !strings.HasPrefix(token, "yue_sk_") {
			return
		}
		delete(env, key)
		delete(env, base)
		if model != "" && env[model] == rec.Model {
			delete(env, model)
		}
		changed = true
	}
	env, _ := doc["env"].(map[string]any)
	mcpField := "mcpServers"
	switch id {
	case "claude_code":
		if filepath.Base(path) == "settings.json" {
			changed = stripClaudeGrants(doc, rec)
			if rec.Applied || len(rec.Files) > 0 {
				stripEnv(env, "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL")
			}
			mcpField = ""
		}
	case "qwen_code":
		for _, m := range []map[string]any{doc, env} {
			stripEnv(m, "OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL")
		}
	case "gemini_cli":
		stripEnv(env, "GEMINI_API_KEY", "GEMINI_API_BASE_URL", "GEMINI_MODEL")
		stripEnv(env, "OPENAI_API_KEY", "OPENAI_BASE_URL", "")
	case "opencode":
		mcpField = "mcp"
		providers, _ := doc["provider"].(map[string]any)
		if _, ok := providers["yue"]; ok {
			delete(providers, "yue")
			changed = true
		}
		if doc["model"] == "yue/"+rec.Model {
			delete(doc, "model")
			changed = true
		}
	case "cherry_studio":
		provider, _ := doc["provider"].(map[string]any)
		if provider["id"] == "yue" {
			delete(provider, "apiKey")
			changed = true
		}
	}
	if mcpField != "" {
		servers, _ := doc[mcpField].(map[string]any)
		for _, slug := range rec.SyncedMCPKeys {
			if _, ok := servers[slug]; ok {
				delete(servers, slug)
				changed = true
			}
		}
	}
	if !changed {
		return false, nil
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, err
	}
	return true, writeAtomic0600(path, append(data, '\n'))
}

// DirectLogout holds skillSyncMu throughout credential removal.
func (a *Agent) scrubDirectLogoutCredentials(revokedToken, keyPrefix string) error {
	token := strings.TrimSpace(revokedToken)
	if token == "" {
		token = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(keyPrefix), "..."), "****")
		if len(token) < 10 || !strings.HasPrefix(token, "yue_sk_") {
			return nil
		}
	}
	home, err := a.userHomeDir()
	if err != nil {
		return err
	}
	ledger, result := a.readMultiClientLedger()
	dirty := false
	for _, id := range SupportedClientIDs {
		rec := ledger.Clients[id]
		for _, path := range a.pathsForClient(home, id).configFiles {
			if linkedPath(home, path) {
				continue
			}
			model := ""
			if rec != nil {
				model = rec.Model
			}
			changed, err := scrubLiveConfig(path, id, model, token)
			if err != nil {
				result = errors.Join(result, err)
			}
			if changed && rec != nil && rec.Applied {
				rec.Applied = false
				dirty = true
			}
			modified, err := pruneLogoutBackups(home, path, token, rec)
			if err != nil {
				result = errors.Join(result, err)
			}
			dirty = dirty || modified
		}
	}
	if dirty && !fileMissing(a.multiClientLedgerPath()) {
		result = errors.Join(result, a.saveMultiClientLedger(ledger))
	}
	return result
}

func isYUEConfigBackup(cfgPath, candidate string) bool {
	return candidate == cfgPath+".yue.bak" || isConfigSnapshot(cfgPath, candidate)
}

func matchingRegularFile(path, token string) ([]byte, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(raw, []byte(token)) {
		return nil, err
	}
	return raw, nil
}

func pruneLogoutBackups(home, path, token string, rec *syncClientRecord) (bool, error) {
	dir := filepath.Dir(path)
	entries, result := os.ReadDir(dir)
	if errors.Is(result, os.ErrNotExist) {
		result = nil
	}
	candidates := map[string]bool{}
	for _, entry := range entries {
		p := filepath.Join(dir, entry.Name())
		if isYUEConfigBackup(path, p) {
			candidates[p] = true
		}
	}
	if rec != nil {
		for _, f := range rec.Files {
			candidates[f.BackupPath] = true
			for _, p := range f.ResyncBackups {
				candidates[p] = true
			}
		}
	}
	dirty := false
	for p := range candidates {
		if !isYUEConfigBackup(path, p) || linkedPath(home, p) {
			continue
		}
		raw, err := matchingRegularFile(p, token)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if raw == nil {
			continue
		}
		if err := os.Remove(p); err != nil {
			result = errors.Join(result, err)
			continue
		}
		syncDirectory(dir)
		if rec == nil {
			continue
		}
		for i := range rec.Files {
			f := &rec.Files[i]
			if f.BackupPath == p {
				f.BackupPath = ""
				dirty = true
			}
			if slices.Contains(f.ResyncBackups, p) {
				f.ResyncBackups = slices.DeleteFunc(f.ResyncBackups, func(v string) bool { return v == p })
				dirty = true
			}
		}
	}
	return dirty, result
}

func configTable(v any) map[string]any { m, _ := v.(map[string]any); return m }

func containsCredential(v any, token string) bool {
	s, ok := v.(string)
	return ok && strings.Contains(s, token)
}

func scrubServerCredentials(servers any, token string, fields ...string) []string {
	var touched []string
	for slug, v := range configTable(servers) {
		server := configTable(v)
		changed := false
		for _, field := range fields {
			values := configTable(server[field])
			for key, value := range values {
				if containsCredential(value, token) {
					delete(values, key)
					changed = true
					if len(values) == 0 {
						delete(server, field)
					}
				}
			}
		}
		if changed {
			touched = append(touched, slug)
		}
	}
	return touched
}

func scrubLiveConfig(path, id, model, token string) (bool, error) {
	raw, err := matchingRegularFile(path, token)
	if raw == nil {
		return false, err
	}
	var doc map[string]any
	var encoded []byte
	if id == "codex" {
		if err := toml.Unmarshal(raw, &doc); err != nil {
			return false, err
		}
		providers := configTable(doc["model_providers"])
		removeModel, changed := false, false
		for _, name := range []string{"yue", desktopProvider} {
			data, err := toml.Marshal(configTable(providers[name]))
			if err != nil {
				return false, err
			}
			if !bytes.Contains(data, []byte(token)) {
				continue
			}
			changed = true
			delete(providers, name)
			if len(providers) == 0 {
				delete(doc, "model_providers")
			}
			if doc["model_provider"] == name {
				delete(doc, "model_provider")
				if model != "" && doc["model"] == model {
					delete(doc, "model")
					removeModel = true
				}
			}
		}
		touched := scrubServerCredentials(doc["mcp_servers"], token, "http_headers", "headers", "env")
		if !changed && len(touched) == 0 {
			return false, nil
		}
		encoded, err = patchCodexConfigTOML(raw, doc, removeModel, touched)
		if err == nil && bytes.Contains(encoded, []byte(token)) {
			encoded, err = toml.Marshal(doc)
		}
	} else {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if !json.Valid(raw) {
			return false, errors.New("无法清理无效的客户端配置 " + path)
		}
		if err := decoder.Decode(&doc); err != nil {
			return false, err
		}
		if !scrubJSONCredentials(doc, id, path, model, token) {
			return false, nil
		}
		encoded, err = json.MarshalIndent(doc, "", "  ")
		encoded = append(encoded, '\n')
	}
	if err != nil {
		return false, err
	}
	if err := writeAtomic0600(path, encoded); err != nil {
		return false, err
	}
	return true, nil
}

func scrubJSONCredentials(doc map[string]any, id, path, model, token string) bool {
	changed := false
	clearKey := func(m map[string]any, key, base, modelKey string) {
		if !containsCredential(m[key], token) {
			return
		}
		delete(m, key)
		delete(m, base)
		if modelKey != "" && model != "" && m[modelKey] == model {
			delete(m, modelKey)
		}
		changed = true
	}
	env := configTable(doc["env"])
	provider := configTable(doc["provider"])
	switch id {
	case "claude_code":
		if filepath.Base(path) == "settings.json" {
			for _, key := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
				clearKey(env, key, "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL")
			}
			for k, v := range env {
				if v == token {
					delete(env, k)
					changed = true
				}
			}
		}
	case "qwen_code":
		for _, m := range []map[string]any{doc, env} {
			clearKey(m, "OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL")
		}
	case "gemini_cli":
		clearKey(env, "GEMINI_API_KEY", "GEMINI_API_BASE_URL", "GEMINI_MODEL")
		clearKey(env, "OPENAI_API_KEY", "OPENAI_BASE_URL", "")
	case "opencode":
		if containsCredential(configTable(configTable(provider["yue"])["options"])["apiKey"], token) {
			delete(provider, "yue")
			if model != "" && doc["model"] == "yue/"+model {
				delete(doc, "model")
			}
			changed = true
		}
	case "cherry_studio":
		if containsCredential(provider["apiKey"], token) {
			delete(provider, "apiKey")
			changed = true
		}
	}
	for _, key := range []string{"mcpServers", "mcp"} {
		if key == "mcp" && id != "opencode" {
			continue
		}
		if len(scrubServerCredentials(doc[key], token, "headers", "http_headers", "env", "environment")) > 0 {
			changed = true
		}
	}
	return changed
}
