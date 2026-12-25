package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/pelletier/go-toml/v2"
)

// Only these leaves can be restored by local cleanup. The prior values are
// encoded as TOML so a receipt retains the exact TOML types.
var managedConfigLeaves = []string{
	"model", "sandbox_mode", "model_reasoning_effort", "model_provider", "web_search", "check_for_update_on_startup",
	"shell_environment_policy.inherit",
	"model_providers.yue_enterprise.name", "model_providers.yue_enterprise.base_url", "model_providers.yue_enterprise.env_key",
	"model_providers.yue_enterprise.wire_api", "model_providers.yue_enterprise.supports_websockets",
	"model_providers.yue_enterprise.request_max_retries", "model_providers.yue_enterprise.stream_max_retries",
	"model_context_window", "features.code_mode", "features.apply_patch_freeform",
}

var managedConfigTables = []string{
	"model_providers.yue_enterprise", "model_providers", "shell_environment_policy", "features", "mcp_servers",
}

type configClaim struct {
	Original string `json:"original,omitempty"`
	Applied  string `json:"applied,omitempty"`
}

type configClaims struct {
	Legacy     bool                   `json:"legacy,omitempty"`
	Fields     map[string]configClaim `json:"fields,omitempty"`
	Tables     map[string]bool        `json:"tables,omitempty"`
	MCPServers map[string]string      `json:"mcp_servers,omitempty"`
}

type configPending struct {
	After    string           `json:"after"`
	Next     configClaims     `json:"next"`
	Recovery []configRecovery `json:"recovery,omitempty"`
}

type configOwnership struct {
	loaded   bool
	Schema   int              `json:"schema"`
	Claims   configClaims     `json:"claims"`
	Recovery []configRecovery `json:"recovery,omitempty"`
	Pending  *configPending   `json:"pending,omitempty"`
}

var errConfigOwnership = errors.New("CFG_OWNERSHIP_INVALID: 无法核对受管配置记录")
var errConfigPath = errors.New("CFG_CONFLICT: 本地配置路径已变化")

func configDigest(raw []byte) string {
	if raw == nil {
		return ""
	}
	return protocol.SHA(raw)
}

func (a *Agent) configOwnershipFile() string {
	return filepath.Join(a.codexHome(), "config-ownership.json")
}

func (a *Agent) loadConfigOwnership(current []byte) (configOwnership, error) {
	result := configOwnership{Schema: 1}
	file := a.configOwnershipFile()
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, errConfigOwnership
	}
	if err = readJSON(file, &result); err != nil || result.Schema != 1 {
		return result, errors.Join(errConfigOwnership, err)
	}
	result.loaded = true
	if result.Pending != nil {
		// Only the full observed target can establish a pending claim. A lost
		// or externally changed target leaves the previously proven fields.
		if configDigest(current) == result.Pending.After {
			result.Claims = result.Pending.Next
			if result.Pending.Recovery != nil {
				result.Recovery = result.Pending.Recovery
			}
		}
		result.Pending = nil
	}
	return result, nil
}

func configValue(doc map[string]any, location string) (any, bool) {
	table := doc
	for {
		part, rest, nested := strings.Cut(location, ".")
		value, exists := table[part]
		if !nested || !exists {
			return value, exists
		}
		table, _ = value.(map[string]any)
		location = rest
	}
}

func configLeaf(doc map[string]any, location string) (string, error) {
	value, exists := configValue(doc, location)
	if !exists {
		return "", nil
	}
	raw, err := toml.Marshal(map[string]any{"value": value})
	return string(raw), err
}

func setConfigLeaf(doc map[string]any, location, encoded string) error {
	path := strings.Split(location, ".")
	for _, name := range path[:len(path)-1] {
		child, ok := doc[name].(map[string]any)
		if !ok || child == nil {
			return errConfigPath
		}
		doc = child
	}
	name := path[len(path)-1]
	if encoded == "" {
		delete(doc, name)
		return nil
	}
	var receipt map[string]any
	if err := toml.Unmarshal([]byte(encoded), &receipt); err != nil {
		return errors.Join(errConfigOwnership, err)
	}
	value, ok := receipt["value"]
	if !ok || len(receipt) != 1 {
		return errConfigOwnership
	}
	doc[name] = value
	return nil
}

func decodeConfig(raw []byte) (map[string]any, error) {
	doc := map[string]any{}
	err := toml.Unmarshal(raw, &doc)
	return doc, err
}

func encodeMCPServerClaim(doc map[string]any, slug string) (string, error) {
	mcpTable, ok := doc["mcp_servers"].(map[string]any)
	if !ok || mcpTable == nil {
		return "", nil
	}
	entry, exists := mcpTable[slug]
	if !exists || entry == nil {
		return "", nil
	}
	raw, err := toml.Marshal(map[string]any{"entry": entry})
	return string(raw), err
}

func (a *Agent) applyConfigWithOwnership(path string, edit configurationEdit) error {
	ownership, err := a.loadConfigOwnership(edit.old)
	if err != nil {
		return err
	}
	claims := ownership.Claims
	if edit.recovery != nil {
		claims = edit.recovery.Claims
	}
	updated := configClaims{
		Legacy:     claims.Legacy,
		Fields:     make(map[string]configClaim),
		Tables:     make(map[string]bool),
		MCPServers: make(map[string]string),
	}
	if !ownership.loaded && edit.before["model_provider"] == "yue_enterprise" {
		updated.Legacy = true
	}
	for _, location := range managedConfigLeaves {
		claim, claimed := claims.Fields[location]
		original, err := configLeaf(edit.before, location)
		if err != nil {
			return err
		}
		applied, err := configLeaf(edit.after, location)
		if err != nil {
			return err
		}
		if original != applied {
			if !claimed || original != claim.Applied {
				claim.Original = original
			}
			claim.Applied = applied
			claimed = claim.Applied != claim.Original
		}
		if claimed {
			updated.Fields[location] = claim
		}
	}
	for _, slug := range edit.managedMCP {
		encoded, err := encodeMCPServerClaim(edit.after, slug)
		if err != nil {
			return err
		}
		if encoded != "" {
			updated.MCPServers[slug] = encoded
		}
	}
	for slug, prevApplied := range claims.MCPServers {
		if slices.Contains(edit.managedMCP, slug) {
			continue
		}
		currentAfter, err := encodeMCPServerClaim(edit.after, slug)
		if err != nil {
			return err
		}
		if currentAfter != "" && currentAfter != prevApplied {
			updated.MCPServers[slug] = prevApplied
		}
	}
	if len(updated.MCPServers) == 0 {
		updated.MCPServers = nil
	}
	for _, location := range managedConfigTables {
		_, existed := configValue(edit.before, location)
		_, exists := configValue(edit.after, location)
		if exists && (claims.Tables[location] || !existed) {
			updated.Tables[location] = true
		}
	}
	var recovery []configRecovery
	if edit.checkpoint {
		recovery, err = a.stageConfigRecovery(edit.next, updated, ownership.Recovery)
		if err != nil {
			return err
		}
	}
	return a.commitConfigWithOwnership(path, edit.old, edit.next, ownership, updated, recovery)
}

func (a *Agent) commitConfigWithOwnership(path string, old, next []byte, ownership configOwnership, updated configClaims, recovery []configRecovery) error {
	file := a.configOwnershipFile()
	ownership.Pending = &configPending{After: configDigest(next), Next: updated, Recovery: recovery}
	if err := writeJSON(file, ownership); err != nil {
		return err
	}
	if err := swapConfig(path, old, next); err != nil {
		return err
	}
	ownership.Claims, ownership.Pending = updated, nil
	previous := ownership.Recovery
	if recovery != nil {
		ownership.Recovery = recovery
	}
	if err := writeJSON(file, ownership); err != nil {
		return err
	}
	if recovery != nil {
		a.pruneConfigRecovery(previous, recovery)
	}
	return nil
}

func (a *Agent) cleanManagedConfig() (restored, retained int, err error) {
	path := filepath.Join(a.codexHome(), "config.toml")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, 1, nil
	}
	old, err := atomRead(path)
	if err != nil {
		return 0, 0, err
	}
	if _, err = os.Lstat(a.configOwnershipFile()); errors.Is(err, os.ErrNotExist) {
		return 0, 1, nil
	} else if err != nil {
		return 0, 0, err
	}
	ownership, err := a.loadConfigOwnership(old)
	if errors.Is(err, errConfigOwnership) {
		return 0, 1, nil
	}
	if err != nil {
		return 0, 0, err
	}
	if ownership.Claims.Legacy {
		retained++
	}
	if len(ownership.Claims.Fields) == 0 && len(ownership.Claims.Tables) == 0 && len(ownership.Claims.MCPServers) == 0 {
		return 0, retained, nil
	}
	doc, err := decodeConfig(old)
	if err != nil {
		return 0, 1, nil
	}
	remaining := configClaims{
		Legacy:     ownership.Claims.Legacy,
		Fields:     make(map[string]configClaim),
		Tables:     make(map[string]bool),
		MCPServers: make(map[string]string),
	}
	for slug, applied := range ownership.Claims.MCPServers {
		current, err := encodeMCPServerClaim(doc, slug)
		if err != nil {
			return 0, 0, err
		}
		if current == "" {
			continue
		}
		if current != applied {
			remaining.MCPServers[slug] = applied
			retained++
			continue
		}
		if mcpTable, ok := doc["mcp_servers"].(map[string]any); ok {
			delete(mcpTable, slug)
			restored++
		}
	}
	if len(remaining.MCPServers) == 0 {
		remaining.MCPServers = nil
	}
	for _, location := range managedConfigLeaves {
		claim, exists := ownership.Claims.Fields[location]
		if !exists {
			continue
		}
		current, err := configLeaf(doc, location)
		if err != nil {
			return 0, 0, err
		}
		if current != claim.Applied {
			remaining.Fields[location] = claim
			retained++
			continue
		}
		if err = setConfigLeaf(doc, location, claim.Original); err != nil {
			if !errors.Is(err, errConfigPath) {
				return 0, 0, err
			}
			remaining.Fields[location] = claim
			retained++
			continue
		}
		restored++
	}
	for _, location := range managedConfigTables {
		if !ownership.Claims.Tables[location] {
			continue
		}
		value, exists := configValue(doc, location)
		if !exists {
			continue
		}
		if table, ok := value.(map[string]any); ok && len(table) == 0 {
			if err := setConfigLeaf(doc, location, ""); err != nil {
				return 0, 0, err
			}
			restored++
		} else {
			remaining.Tables[location] = true
		}
	}
	if restored == 0 {
		return 0, retained, nil
	}
	next, err := toml.Marshal(doc)
	if err != nil {
		return 0, 0, err
	}
	if _, err = decodeConfig(next); err != nil {
		return 0, 0, err
	}
	err = a.commitConfigWithOwnership(path, old, next, ownership, remaining, nil)
	return restored, retained, err
}
