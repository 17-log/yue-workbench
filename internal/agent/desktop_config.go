package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Keep the original TOML bytes between root settings and the provider table.
const (
	desktopRootStart     = "# YUE Workbench · begin desktop settings\n"
	desktopRootEnd       = "# YUE Workbench · end desktop settings\n"
	desktopProviderStart = "\n\n# YUE Workbench · begin desktop provider\n"
	desktopProviderEnd   = "# YUE Workbench · end desktop provider\n"
)

type desktopConfigPatch struct {
	Device   string `json:"device"`
	Original string `json:"original_sha256"`
	Root     string `json:"root"`
	Provider string `json:"provider"`
}

type desktopConfigChange struct {
	Before string              `json:"before"`
	After  string              `json:"after"`
	Patch  *desktopConfigPatch `json:"patch,omitempty"`
}

type desktopConfigJournal struct {
	Schema  int                  `json:"schema"`
	Target  string               `json:"target"`
	Active  *desktopConfigPatch  `json:"active,omitempty"`
	Pending *desktopConfigChange `json:"pending,omitempty"`
}

var errDesktopJournal = errors.New("DESKTOP_JOURNAL_CONFLICT: 无法确认桌面配置的变更记录，请保持现有文件并交由 IT 核对")
var errDesktopCanceled = errors.New("DESKTOP_CONFIG_CANCELED: 已取消桌面配置操作")
var errDesktopUnreadable = errors.New("DESKTOP_CONFIG_UNREADABLE: 无法读取桌面配置或配置路径需要人工核对")

func desktopJournalPath(dir string) string {
	return filepath.Join(dir, "desktop-config.json")
}

func readDesktopJournal(dir string) (desktopConfigJournal, error) {
	var journal desktopConfigJournal
	raw, err := desktopConfigFile(desktopJournalPath(dir))
	if err != nil {
		return journal, errDesktopJournal
	}
	if raw == nil {
		return desktopConfigJournal{Schema: 1}, nil
	}
	if err = json.Unmarshal(raw, &journal); err != nil || journal.Schema != 1 {
		return journal, errDesktopJournal
	}
	if journal.Target == "" {
		if journal.Active != nil || journal.Pending != nil {
			return journal, errDesktopJournal
		}
	} else if !filepath.IsAbs(journal.Target) || filepath.Base(journal.Target) != "config.toml" {
		return journal, errDesktopJournal
	}
	return journal, nil
}

func (j *desktopConfigJournal) reconcile(raw []byte) error {
	if j.Pending == nil {
		return nil
	}
	switch configDigest(raw) {
	case j.Pending.After:
		j.Active = j.Pending.Patch
	case j.Pending.Before:
	default:
		return errDesktopJournal
	}
	j.Pending = nil
	return nil
}

func desktopConfigFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, errDesktopUnreadable
	}
	return atomRead(path)
}

func desktopCanMerge(doc map[string]any, ownedMCP map[string]bool) bool {
	for _, key := range []string{"model", "model_provider", "web_search", "profile"} {
		if _, exists := doc[key]; exists {
			return false
		}
	}
	if value, exists := doc["model_providers"]; exists {
		providers, ok := value.(map[string]any)
		if !ok {
			return false
		}
		if _, exists := providers[desktopProvider]; exists {
			return false
		}
	}
	if len(ownedMCP) > 0 {
		if value, exists := doc["mcp_servers"]; exists {
			servers, ok := value.(map[string]any)
			if !ok {
				return false
			}
			for slug := range ownedMCP {
				if _, conflict := servers[slug]; conflict {
					return false
				}
			}
		}
	}
	return true
}

func (p desktopPlan) ownedMCPSet() map[string]bool {
	if len(p.mcpServers) == 0 {
		return nil
	}
	out := make(map[string]bool, len(p.mcpServers))
	for k := range p.mcpServers {
		out[k] = true
	}
	return out
}

func (p desktopPlan) patchFor(original []byte) (*desktopConfigPatch, error) {
	root := maps.Clone(p.config)
	delete(root, "model_providers")
	delete(root, "mcp_servers")
	rootRaw, err := toml.Marshal(root)
	if err != nil {
		return nil, err
	}
	provider := maps.Clone(p.provider)
	auth := provider["auth"]
	delete(provider, "auth")
	providerRaw, err := toml.Marshal(provider)
	if err != nil {
		return nil, err
	}
	authRaw, err := toml.Marshal(auth)
	if err != nil {
		return nil, err
	}
	mcpSuffix := ""
	if len(p.mcpServers) > 0 {
		slugs := make([]string, 0, len(p.mcpServers))
		for slug := range p.mcpServers {
			slugs = append(slugs, slug)
		}
		slices.Sort(slugs)
		var b strings.Builder
		for _, slug := range slugs {
			rawSection, mErr := formatDesktopMCPTable(slug, p.mcpServers[slug])
			if mErr != nil {
				return nil, mErr
			}
			b.WriteByte('\n')
			b.WriteString(rawSection)
		}
		mcpSuffix = b.String()
	}
	return &desktopConfigPatch{
		Device: p.state.Device, Original: configDigest(original),
		Root: desktopRootStart + string(rootRaw) + desktopRootEnd,
		Provider: fmt.Sprintf("%s[model_providers.%s]\n%s\n[model_providers.%s.auth]\n%s%s%s",
			desktopProviderStart, desktopProvider, providerRaw, desktopProvider, authRaw, mcpSuffix, desktopProviderEnd),
	}, nil
}

func formatTOMLKeyIdent(k string) string {
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			b, _ := toml.Marshal(map[string]string{"k": k})
			// fallback quoted string
			_ = b
			return fmt.Sprintf("%q", k)
		}
	}
	if k == "" {
		return `""`
	}
	return k
}

func formatDesktopMCPTable(slug string, table map[string]any) (string, error) {
	scalars := maps.Clone(table)
	httpHeaders, hasHeaders := scalars["http_headers"]
	delete(scalars, "http_headers")
	envMap, hasEnv := scalars["env"]
	delete(scalars, "env")

	scalarRaw, err := toml.Marshal(scalars)
	if err != nil {
		return "", err
	}
	ident := formatTOMLKeyIdent(slug)
	var out strings.Builder
	fmt.Fprintf(&out, "[mcp_servers.%s]\n%s", ident, scalarRaw)
	if hasHeaders && httpHeaders != nil {
		hdrRaw, hErr := toml.Marshal(httpHeaders)
		if hErr != nil {
			return "", hErr
		}
		fmt.Fprintf(&out, "\n[mcp_servers.%s.http_headers]\n%s", ident, hdrRaw)
	}
	if hasEnv && envMap != nil {
		envRaw, eErr := toml.Marshal(envMap)
		if eErr != nil {
			return "", eErr
		}
		fmt.Fprintf(&out, "\n[mcp_servers.%s.env]\n%s", ident, envRaw)
	}
	return out.String(), nil
}

func (patch desktopConfigPatch) apply(original []byte) []byte {
	return bytes.Join([][]byte{[]byte(patch.Root), original, []byte(patch.Provider)}, nil)
}

func (patch desktopConfigPatch) ownedMCPSet() map[string]bool {
	enterprise, err := decodeConfig(patch.apply(nil))
	if err != nil {
		return nil
	}
	mcp, ok := enterprise["mcp_servers"].(map[string]any)
	if !ok || len(mcp) == 0 {
		return nil
	}
	out := make(map[string]bool, len(mcp))
	for k := range mcp {
		out[k] = true
	}
	return out
}

func (patch desktopConfigPatch) remove(raw []byte) ([]byte, error) {
	if !strings.HasPrefix(patch.Root, desktopRootStart) || !strings.HasSuffix(patch.Root, desktopRootEnd) ||
		!strings.HasPrefix(patch.Provider, desktopProviderStart) || !strings.HasSuffix(patch.Provider, desktopProviderEnd) {
		return nil, errDesktopJournal
	}
	body, rootFound := bytes.CutPrefix(raw, []byte(patch.Root))
	if !rootFound {
		return nil, errDesktopConflict
	}
	original, tail, providerFound := bytes.Cut(body, []byte(patch.Provider))
	if !providerFound {
		return nil, errDesktopConflict
	}
	personal := append(bytes.Clone(original), tail...)
	want, err := decodeConfig(personal)
	if err != nil || !desktopCanMerge(want, patch.ownedMCPSet()) {
		return nil, errDesktopConflict
	}
	if !patch.matches(raw, want) {
		return nil, errDesktopConflict
	}
	return personal, nil
}

func (patch desktopConfigPatch) matches(raw []byte, original map[string]any) bool {
	enterprise, err := decodeConfig(patch.apply(nil))
	if err != nil {
		return false
	}
	ownedProviders, ok := enterprise["model_providers"].(map[string]any)
	if !ok || len(ownedProviders) != 1 || ownedProviders[desktopProvider] == nil {
		return false
	}
	expected := maps.Clone(original)
	for _, key := range []string{"model", "model_provider", "web_search"} {
		expected[key] = enterprise[key]
	}
	providers, _ := original["model_providers"].(map[string]any)
	providers = maps.Clone(providers)
	if providers == nil {
		providers = map[string]any{}
	}
	providers[desktopProvider] = ownedProviders[desktopProvider]
	expected["model_providers"] = providers
	if ownedMCP, ok := enterprise["mcp_servers"].(map[string]any); ok && len(ownedMCP) > 0 {
		mcp, _ := original["mcp_servers"].(map[string]any)
		mcp = maps.Clone(mcp)
		if mcp == nil {
			mcp = map[string]any{}
		}
		for k, v := range ownedMCP {
			mcp[k] = v
		}
		expected["mcp_servers"] = mcp
	}
	actual, err := decodeConfig(raw)
	return err == nil && reflect.DeepEqual(actual, expected)
}

type desktopConfigUpdate struct {
	old, next []byte
	journal   desktopConfigJournal
	patch     *desktopConfigPatch
	recovered bool
}

func desktopConfigScope(dir, target string) error {
	relative, err := filepath.Rel(dir, target)
	if filepath.Base(target) != "config.toml" || (err == nil && filepath.IsLocal(relative)) {
		return errors.New("DESKTOP_CONFIG_PATH: 请选择企业 CLI 状态目录之外的 config.toml")
	}
	return nil
}

func (p desktopPlan) prepare() (desktopConfigUpdate, error) {
	var update desktopConfigUpdate
	if err := desktopConfigScope(p.dir, p.target); err != nil {
		return update, err
	}
	journal, err := readDesktopJournal(p.dir)
	if err != nil {
		return update, err
	}
	if journal.Target != "" && journal.Target != p.target {
		return update, errDesktopJournal
	}
	if err = ensureSkillDirectory(filepath.Dir(p.target), false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return update, errDesktopConflict
	}
	old, err := desktopConfigFile(p.target)
	if err != nil {
		return update, err
	}
	update.recovered = journal.Pending != nil
	if err = journal.reconcile(old); err != nil {
		return update, err
	}
	original := old
	if journal.Active != nil && old != nil {
		if journal.Active.Device != p.state.Device {
			return update, errDesktopJournal
		}
		if original, err = journal.Active.remove(old); err != nil {
			return update, err
		}
	}
	update.old, update.journal = old, journal
	if p.checkRaw(old) == nil {
		return update, nil
	}
	personal, err := decodeConfig(original)
	if err != nil || !desktopCanMerge(personal, p.ownedMCPSet()) {
		return update, errDesktopConflict
	}
	update.patch, err = p.patchFor(original)
	if err != nil {
		return update, err
	}
	update.next = update.patch.apply(original)
	if len(update.next) > maxLocalStateBytes || !update.patch.matches(update.next, personal) || p.checkRaw(update.next) != nil {
		return update, errDesktopConflict
	}
	return update, nil
}

func commitDesktopConfig(dir, target string, journal desktopConfigJournal, old, next []byte, patch *desktopConfigPatch) error {
	if next == nil {
		next = []byte{}
	}
	file := desktopJournalPath(dir)
	pending := journal
	pending.Target = target
	pending.Pending = &desktopConfigChange{Before: configDigest(old), After: configDigest(next), Patch: patch}
	if err := writeJSON(file, pending); err != nil {
		return err
	}
	if err := atomicWithPermissions(target, old, next, copyConfigPermissions); err != nil {
		return errors.Join(err, writeJSON(file, journal))
	}
	pending.Pending, pending.Active = nil, patch
	if patch == nil {
		pending.Target = ""
	}
	return writeJSON(file, pending)
}

func (a *Agent) ensureDesktopReady(ctx context.Context) {
	if a.Client == nil || a.State.Device == "" || a.State.Portal == "" {
		return
	}
	_, _ = a.RefreshConnectors(ctx)
	if _, _, err := a.configuredModel(); errors.Is(err, errGatewayUnconfigured) {
		if devTok, tokErr := a.deviceToken(); tokErr == nil {
			if p, polErr := a.policy(ctx, devTok); polErr == nil && (p.SelfHosted || p.Demo) {
				p.Connectors = a.State.CachedConnectors
				if a.configure(p, func() error { return nil }) == nil {
					_ = a.save()
				}
			}
		}
	}
}

func (a *Agent) ConfigureDesktop(ctx context.Context, target string) error {
	a.ensureDesktopReady(ctx)
	plan, err := planDesktop(a.Dir, target)
	if err != nil {
		return err
	}
	if !plan.credentialsCurrent() {
		return errDesktopExpired
	}
	update, err := plan.prepare()
	if err != nil {
		return err
	}
	if update.patch == nil {
		if update.recovered {
			if err = writeJSON(desktopJournalPath(a.Dir), update.journal); err != nil {
				return err
			}
		}
		fmt.Fprintln(a.Output, "企业桌面配置已匹配。桌面业务验收待完成。")
		return nil
	}
	fmt.Fprintf(a.Output, "桌面配置 %s\n模型 %s · 网关 %s\n", plan.target, plan.config["model"], plan.provider["base_url"])
	if a.Prompt == nil || !a.Prompt("确认应用企业配置。请先退出 Codex 桌面和其他配置管理器") {
		return errDesktopCanceled
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = ensureSkillDirectory(filepath.Dir(plan.target), true); err != nil {
		return errDesktopConflict
	}
	if err = commitDesktopConfig(a.Dir, plan.target, update.journal, update.old, update.next, update.patch); err != nil {
		return err
	}
	fmt.Fprintln(a.Output, "企业桌面配置已应用。重新打开 Codex 桌面后完成业务验收。")
	return nil
}

func (a *Agent) RestoreDesktop(ctx context.Context, target string, confirmed bool) (bool, error) {
	journal, err := readDesktopJournal(a.Dir)
	if err != nil || journal.Target == "" {
		return false, err
	}
	if target != "" && filepath.Clean(target) != journal.Target {
		return false, errDesktopJournal
	}
	if err = desktopConfigScope(a.Dir, journal.Target); err != nil {
		return false, err
	}
	if err = ensureSkillDirectory(filepath.Dir(journal.Target), false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, errDesktopConflict
	}
	old, err := desktopConfigFile(journal.Target)
	if err != nil {
		return false, err
	}
	if err = journal.reconcile(old); err != nil {
		return false, err
	}
	if journal.Active == nil || old == nil {
		journal.Target, journal.Active = "", nil
		return false, writeJSON(desktopJournalPath(a.Dir), journal)
	}
	next, err := journal.Active.remove(old)
	if err != nil {
		return false, err
	}
	if !confirmed && (a.Prompt == nil || !a.Prompt("确认移除 "+journal.Target+" 中由工作台应用的桌面配置")) {
		return false, errDesktopCanceled
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if err = commitDesktopConfig(a.Dir, journal.Target, journal, old, next, nil); err != nil {
		return false, err
	}
	return true, nil
}
