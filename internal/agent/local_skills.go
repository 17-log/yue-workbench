package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

// LocalDiscoveredSkill describes a skill folder discovered locally across
// ~/.codex/skills, ~/.agents/skills, ~/.claude/skills, and other client roots.
type LocalDiscoveredSkill struct {
	Source        string   `json:"source"`
	FolderName    string   `json:"folder_name"`
	Path          string   `json:"path"`
	Slug          string   `json:"slug"`
	DisplayName   string   `json:"display_name"`
	Summary       string   `json:"summary"`
	HasOpenAIYAML bool     `json:"has_openai_yaml"`
	Managed       bool     `json:"managed"`
	FilesCount    int      `json:"files_count"`
	Connectors    []string `json:"required_connectors,omitempty"`
}

// DirectPushSkillOptions customizes metadata when pushing a local skill folder
// to the team server via POST /api/v1/client/skills/push.
type DirectPushSkillOptions struct {
	DisplayName        string
	Slug               string
	Summary            string
	Scenario           string
	Version            string
	Visibility         string
	DepartmentID       string
	RequiredConnectors []string
	TargetClients      []string
	IsDefault          bool
}

// DirectPushSkillResult mirrors the server response from POST /api/v1/client/skills/push.
type DirectPushSkillResult struct {
	SkillID        string   `json:"skill_id"`
	VersionID      string   `json:"version_id"`
	SkillVersionID string   `json:"skill_version_id"`
	Slug           string   `json:"slug"`
	Name           string   `json:"name"`
	DisplayName    string   `json:"display_name"`
	Summary        string   `json:"summary,omitempty"`
	Version        string   `json:"version"`
	State          string   `json:"state"`
	IsDefault      bool     `json:"is_default,omitempty"`
	HasOpenAIYAML  bool     `json:"has_openai_yaml,omitempty"`
	Files          []string `json:"files,omitempty"`
}

// ScanLocalSkills scans ~/.codex/skills (or YUE_CODEX_SKILLS_DIR),
// ~/.agents/skills, ~/.claude/skills, and other client skill roots for skills
// containing SKILL.md (including Chinese folder names!).
func (a *Agent) ScanLocalSkills() ([]LocalDiscoveredSkill, error) {
	home, err := a.userHomeDir()
	if err != nil {
		return nil, err
	}
	roots := []struct {
		source string
		dir    string
	}{
		{"codex", codexSkillsDir(home)},
		{"agents", filepath.Join(home, ".agents", "skills")},
		{"claude_code", filepath.Join(home, ".claude", "skills")},
		{"opencode", filepath.Join(home, ".config", "opencode", "skills")},
		{"qwen_code", filepath.Join(home, ".qwen", "skills")},
		{"cursor", filepath.Join(home, ".cursor", "skills")},
		{"gemini_cli", filepath.Join(home, ".gemini", "skills")},
	}
	seenPaths := map[string]bool{}
	var out []LocalDiscoveredSkill
	for _, r := range roots {
		cleanRoot := filepath.Clean(r.dir)
		entries, err := os.ReadDir(cleanRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() || strings.HasPrefix(name, ".") {
				continue
			}
			fullDir := filepath.Join(cleanRoot, name)
			if seenPaths[fullDir] {
				continue
			}
			info, lErr := os.Lstat(fullDir)
			if lErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			item, ok := inspectLocalSkillDir(r.source, fullDir)
			if !ok {
				continue
			}
			seenPaths[fullDir] = true
			out = append(out, item)
		}
	}
	slices.SortFunc(out, func(x, y LocalDiscoveredSkill) int {
		if c := strings.Compare(x.Source, y.Source); c != 0 {
			return c
		}
		return strings.Compare(x.FolderName, y.FolderName)
	})
	return out, nil
}

func inspectLocalSkillDir(source, dir string) (LocalDiscoveredSkill, bool) {
	skillMDPath := filepath.Join(dir, "SKILL.md")
	rawMD, err := os.ReadFile(skillMDPath)
	if err != nil {
		return LocalDiscoveredSkill{}, false
	}
	folderName := filepath.Base(dir)
	item := LocalDiscoveredSkill{
		Source:     source,
		FolderName: folderName,
		Path:       dir,
		Managed:    isManagedSkillMarkerDir(dir),
	}

	if fm, body, _, pErr := skillpack.ParseSkillMarkdown(rawMD); pErr == nil {
		if fm.Name != "" {
			item.DisplayName = fm.Name
		}
		if name, ok := fm.Metadata["display_name"].(string); ok && strings.TrimSpace(name) != "" {
			item.DisplayName = name
		}
		if fm.Description != "" {
			item.Summary = fm.Description
		}
		if item.DisplayName == "" {
			for _, line := range strings.Split(body, "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "#") {
					item.DisplayName = strings.TrimSpace(strings.TrimLeft(t, "#"))
					break
				}
			}
		}
	}

	// Prefer agents/openai.yaml localized display_name & short_description if present.
	openaiPath := filepath.Join(dir, filepath.FromSlash(skillpack.OpenAIYAMLPath))
	if rawYAML, yErr := os.ReadFile(openaiPath); yErr == nil {
		item.HasOpenAIYAML = true
		if doc, pErr := skillpack.ParseOpenAIYAML(rawYAML); pErr == nil {
			if doc.Interface.DisplayName != "" {
				item.DisplayName = doc.Interface.DisplayName
			}
			if doc.Interface.ShortDescription != "" {
				item.Summary = doc.Interface.ShortDescription
			}
			if doc.Dependencies != nil {
				for _, t := range doc.Dependencies.Tools {
					if v := strings.TrimSpace(t.Value); v != "" {
						item.Connectors = append(item.Connectors, v)
					}
				}
			}
		}
	}

	if item.DisplayName == "" || (skillpack.IsValidSlug(item.DisplayName) && skillpack.ContainsCJK(folderName)) {
		item.DisplayName = folderName
	}
	if skillpack.IsValidSlug(folderName) {
		item.Slug = folderName
	} else {
		item.Slug = skillpack.GenerateSlug(item.DisplayName)
	}
	if item.Summary == "" {
		item.Summary = item.DisplayName
	}

	// Count regular non-ignored files in the skill directory.
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return nil
		}
		rel, rErr := filepath.Rel(dir, p)
		if rErr != nil {
			return nil
		}
		if isIgnoredLocalSkillFile(filepath.ToSlash(rel)) {
			return nil
		}
		item.FilesCount++
		return nil
	})
	return item, true
}

func isIgnoredLocalSkillFile(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		lower := strings.ToLower(seg)
		if lower == ".git" || lower == "__macosx" || lower == ".ds_store" || lower == "thumbs.db" ||
			lower == directSkillMetaFile || lower == ".yue-managed.json" {
			return true
		}
	}
	return false
}

// DirectPushLocalSkill locates a local skill directory (by direct path or by
// scanning local client roots for matching folder name/slug/display name),
// packages it into a clean ZIP archive, and uploads it to
// POST /api/v1/client/skills/push.
func (a *Agent) DirectPushLocalSkill(ctx context.Context, pathOrSlug string, opts DirectPushSkillOptions) (DirectPushSkillResult, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return DirectPushSkillResult{}, errDirectNotLoggedIn
	}
	apiKey, err := a.DirectAPIKey()
	if err != nil {
		return DirectPushSkillResult{}, err
	}
	portal, err := allowedURLWithHTTP(session.PortalURL, false, session.AllowHTTP)
	if err != nil {
		return DirectPushSkillResult{}, err
	}

	skillDir, discovered, err := a.resolveLocalSkillForPush(pathOrSlug)
	if err != nil {
		return DirectPushSkillResult{}, err
	}

	zipBytes, err := packLocalSkillDirZip(skillDir)
	if err != nil {
		return DirectPushSkillResult{}, err
	}

	displayName := strings.TrimSpace(opts.DisplayName)
	if displayName == "" {
		displayName = discovered.DisplayName
	}
	slug := strings.TrimSpace(opts.Slug)
	if slug == "" && skillpack.IsValidSlug(discovered.FolderName) {
		slug = discovered.FolderName
	}
	summary := strings.TrimSpace(opts.Summary)
	if summary == "" {
		summary = discovered.Summary
	}
	connectors := opts.RequiredConnectors
	if len(connectors) == 0 {
		connectors = discovered.Connectors
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	writeField := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			_ = mw.WriteField(k, strings.TrimSpace(v))
		}
	}
	writeField("display_name", displayName)
	writeField("slug", slug)
	writeField("summary", summary)
	writeField("scenario", opts.Scenario)
	writeField("version", opts.Version)
	writeField("visibility", opts.Visibility)
	writeField("department_id", opts.DepartmentID)
	if len(connectors) > 0 {
		writeField("required_connectors", strings.Join(connectors, ","))
	}
	if len(opts.TargetClients) > 0 {
		writeField("target_clients", strings.Join(opts.TargetClients, ","))
	}
	if opts.IsDefault {
		writeField("is_default", "true")
	}

	zipName := discovered.Slug
	if zipName == "" {
		zipName = "skill"
	}
	fw, err := mw.CreateFormFile("file", zipName+".zip")
	if err != nil {
		return DirectPushSkillResult{}, err
	}
	if _, err := fw.Write(zipBytes); err != nil {
		return DirectPushSkillResult{}, err
	}
	if err := mw.Close(); err != nil {
		return DirectPushSkillResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, portal+"/api/v1/client/skills/push", &body)
	if err != nil {
		return DirectPushSkillResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-YUE-Client-Version", protocol.Version)
	req.Header.Set("Accept", "application/json")

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return DirectPushSkillResult{}, fmt.Errorf("上传技能失败（%s）：%w", portal, err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return DirectPushSkillResult{}, parseDirectPushError(resp.StatusCode, rawResp)
	}

	var out DirectPushSkillResult
	if err := json.Unmarshal(rawResp, &out); err != nil {
		return DirectPushSkillResult{}, fmt.Errorf("解析上传响应失败: %w", err)
	}
	return out, nil
}

func (a *Agent) resolveLocalSkillForPush(pathOrSlug string) (string, LocalDiscoveredSkill, error) {
	query := strings.TrimSpace(pathOrSlug)
	if query == "" {
		return "", LocalDiscoveredSkill{}, errors.New("LOCAL_SKILL_REQUIRED: 请指定本地技能路径或名称")
	}
	// Expand leading ~/ if provided.
	candidate := query
	if strings.HasPrefix(candidate, "~/") || strings.HasPrefix(candidate, `~\`) {
		if home, err := a.userHomeDir(); err == nil {
			candidate = filepath.Join(home, candidate[2:])
		}
	}
	if info, err := os.Stat(candidate); err == nil && info.IsDir() {
		absDir, _ := filepath.Abs(candidate)
		if item, ok := inspectLocalSkillDir("local", absDir); ok {
			return absDir, item, nil
		}
		return "", LocalDiscoveredSkill{}, fmt.Errorf("SKILL_MD_MISSING: 目录 %s 中未找到 SKILL.md", absDir)
	}

	// Fallback: search discovered skills across ~/.codex/skills, ~/.agents/skills, ~/.claude/skills, etc.
	discovered, err := a.ScanLocalSkills()
	if err != nil {
		return "", LocalDiscoveredSkill{}, err
	}
	for _, item := range discovered {
		if item.FolderName == query || item.Slug == query || strings.EqualFold(item.DisplayName, query) {
			return item.Path, item, nil
		}
	}
	return "", LocalDiscoveredSkill{}, fmt.Errorf("LOCAL_SKILL_NOT_FOUND: 未在本机技能目录找到 %q（可直接传入目录路径，或先运行 `yue-agent skills local` 查看）", query)
}

func packLocalSkillDirZip(dir string) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fileCount := 0
	var totalBytes int64
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if isIgnoredLocalSkillFile(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("SKILL_SYMLINK_FORBIDDEN: 技能目录包含不支持的符号链接 (%s)", relSlash)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		totalBytes += int64(len(data))
		fileCount++
		if totalBytes > maxDirectUnpackedBytes || fileCount > maxDirectSkillFiles {
			return errors.New("SKILL_ARCHIVE_TOO_LARGE: 本地技能目录超出打包大小或文件数限制")
		}
		hdr := &zip.FileHeader{
			Name:   relSlash,
			Method: zip.Deflate,
		}
		hdr.SetMode(info.Mode().Perm())
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if fileCount == 0 {
		return nil, errors.New("SKILL_DIR_EMPTY: 本地技能目录为空")
	}
	return buf.Bytes(), nil
}

func parseDirectPushError(status int, raw []byte) error {
	var errBody struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			Findings []struct {
				File   string `json:"file"`
				Line   int    `json:"line"`
				RuleID string `json:"rule_id"`
			} `json:"findings"`
		} `json:"details"`
	}
	if json.Unmarshal(raw, &errBody) == nil && len(errBody.Details.Findings) > 0 {
		var parts []string
		for _, f := range errBody.Details.Findings {
			parts = append(parts, fmt.Sprintf("%s:%d [%s]", f.File, f.Line, f.RuleID))
		}
		return apiError{
			Status:  status,
			Code:    errBody.Code,
			Message: fmt.Sprintf("%s（命中位置：%s）", errBody.Message, strings.Join(parts, "; ")),
		}
	}
	return parseDirectHTTPError(status, raw)
}
