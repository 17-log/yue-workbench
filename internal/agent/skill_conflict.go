package agent

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"
)

func validLocalSkillSlug(slug string) bool {
	return len(slug) <= 64 && filepath.IsLocal(slug) && skillSlug.MatchString(slug)
}

func skillFileHashes(dir string) (map[string]string, error) {
	hashes := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return errSkillConflict
		}
		if rel == directSkillMetaFile || d.Name() == ".DS_Store" || d.Name() == "Thumbs.db" {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		h := sha256.New()
		if _, err := io.Copy(h, file); err != nil {
			return err
		}
		hashes[filepath.ToSlash(rel)] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	return hashes, err
}

func skillDirModified(dir string, meta LocalSkillMeta) bool {
	if meta.FileHashes == nil {
		return false
	}
	hashes, err := skillFileHashes(dir)
	return err != nil || !maps.Equal(hashes, meta.FileHashes)
}

func (a *Agent) stagedSkill(target, slug string) string {
	return filepath.Join(a.Dir, "skill-staged", target, slug)
}

func (m LocalSkillMeta) conflict(target string) DirectSkillConflict {
	reason := "local_modified"
	if m.StagedVersion == "" && m.StagedSHA256 == "" {
		reason = "revoked_local_modified"
	}
	return DirectSkillConflict{m.Slug, m.Name, target, m.Version, m.StagedVersion, m.StagedAt, reason}
}

func (a *Agent) markConflict(dir, target string, live, incoming *LocalSkillMeta) error {
	live.LocalModified, live.UpdateConflict = true, true
	live.StagedAt = protocol.Now()
	live.StagedVersion, live.StagedSHA256 = "", ""
	if incoming != nil {
		live.StagedVersion, live.StagedSHA256 = incoming.Version, incoming.SHA256
	} else {
		if err := os.RemoveAll(a.stagedSkill(target, filepath.Base(dir))); err != nil {
			return err
		}
	}
	return writeJSON(filepath.Join(dir, directSkillMetaFile), live)
}

// Read conflicts from the live markers so restarts, manual installs and
// unrelated 304 responses do not clear unresolved choices.
func (a *Agent) localConflicts() []DirectSkillConflict {
	out := []DirectSkillConflict{}
	targets, _ := a.DirectSkillTargets()
	for _, t := range targets {
		entries, _ := os.ReadDir(t.AbsPath)
		for _, e := range entries {
			if !e.IsDir() || !validLocalSkillSlug(e.Name()) {
				continue
			}
			m, _ := readLocalSkillMeta(filepath.Join(t.AbsPath, e.Name()))
			if m != nil && m.UpdateConflict {
				out = append(out, m.conflict(t.ID))
			}
		}
	}
	return out
}

// Keep the old tree until the final same-volume rename succeeds. Recheck
// the moved tree before discarding it in case an edit raced with extraction.
func replaceSkillTree(tmp, dir, backup string, previous *LocalSkillMeta) error {
	old := ""
	if backup != "" {
		if err := moveDirSafely(dir, backup); err != nil {
			return err
		}
		old = backup
	} else if previous != nil {
		old = filepath.Join(filepath.Dir(dir), ".yue-skill-old-"+uuid.NewString())
		if err := os.Rename(dir, old); err != nil {
			return err
		}
		if skillDirModified(old, *previous) {
			return errors.Join(errSkillConflict, os.Rename(old, dir))
		}
	}
	if tmp != "" {
		if err := os.Rename(tmp, dir); err != nil {
			if old != "" {
				err = errors.Join(err, moveDirSafely(old, dir))
			}
			return err
		}
	}
	if old != "" && backup == "" {
		if err := os.RemoveAll(old); err != nil {
			return err
		}
	}
	syncDirectory(filepath.Dir(dir))
	return nil
}

func (a *Agent) retireSkill(dir, target string, meta LocalSkillMeta) error {
	backup := ""
	if meta.FileHashes == nil {
		backup = a.externalSkillBackupDir(target, filepath.Base(dir))
	}
	return replaceSkillTree("", dir, backup, &meta)
}

// tmp is a complete, private directory in the destination filesystem.
// Never write a company file into a live modified directory.
func (a *Agent) publishSkillTree(tmp, dir, target string, meta LocalSkillMeta) (*DirectSkillConflict, error) {
	previous, _ := readLocalSkillMeta(dir)
	backup := ""
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() {
			return nil, fmt.Errorf("SKILL_LOCAL_SYMLINK_CONFLICT: 目标目录不安全")
		}
		if previous == nil {
			if personalSlug.MatchString(meta.Slug) {
				return nil, errSkillConflict
			}
			backup = a.externalSkillBackupDir(target, meta.Slug)
			meta.BackupDir = backup
		} else {
			meta.BackupDir = previous.BackupDir
			if previous.FileHashes == nil {
				backup = a.externalSkillBackupDir(target, meta.Slug)
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	hashes, err := skillFileHashes(tmp)
	if err != nil {
		return nil, err
	}
	meta.FileHashes = hashes
	if err := writeJSON(filepath.Join(tmp, directSkillMetaFile), meta); err != nil {
		return nil, err
	}
	if previous != nil && skillDirModified(dir, *previous) {
		staged := a.stagedSkill(target, meta.Slug)
		if err := os.MkdirAll(filepath.Dir(staged), 0700); err != nil {
			return nil, err
		}
		pending := staged + "-" + uuid.NewString()
		if err := moveDirSafely(tmp, pending); err != nil {
			return nil, err
		}
		defer os.RemoveAll(pending)
		if err := os.RemoveAll(staged); err != nil {
			return nil, err
		}
		if err := os.Rename(pending, staged); err != nil {
			return nil, err
		}
		if err := a.markConflict(dir, target, previous, &meta); err != nil {
			return nil, err
		}
		c := previous.conflict(target)
		return &c, nil
	}
	return nil, replaceSkillTree(tmp, dir, backup, previous)
}

var personalSlug = regexp.MustCompile(`-mine(-[0-9]+)?$`)

type personalSkill struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// Only rewrite private copies. CopyFS preserves symbolic links on Go 1.26,
// so reject links anywhere in the copy before touching its files.
func forkSkill(dir string, meta LocalSkillMeta) (personalSkill, error) {
	var fork personalSkill
	root := filepath.Dir(dir)
	for n := 1; ; n++ {
		suffix := "-mine"
		if n > 1 {
			suffix += fmt.Sprintf("-%d", n)
		}
		slug := filepath.Base(dir)
		slug = strings.TrimRight(slug[:min(len(slug), 64-len(suffix))], "-") + suffix
		fork = personalSkill{slug, cmp.Or(meta.Name, meta.Slug) + "（我的版本）", filepath.Join(root, slug)}
		if _, err := os.Lstat(fork.Path); os.IsNotExist(err) {
			break
		} else if err != nil {
			return personalSkill{}, err
		}
	}
	tmp, err := os.MkdirTemp(root, ".yue-fork-*")
	if err != nil {
		return personalSkill{}, err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, os.DirFS(dir)); err != nil {
		return personalSkill{}, err
	}
	if err := filepath.WalkDir(tmp, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errSkillConflict
		}
		return nil
	}); err != nil {
		return personalSkill{}, err
	}
	if err := removeManagedMarkers(tmp); err != nil {
		return personalSkill{}, err
	}
	md := filepath.Join(tmp, "SKILL.md")
	raw, err := os.ReadFile(md)
	if err != nil {
		return personalSkill{}, err
	}
	normalized, err := personalMarkdown(raw, fork)
	if err != nil {
		return personalSkill{}, err
	}
	if err := os.WriteFile(md, []byte(normalized), 0600); err != nil {
		return personalSkill{}, err
	}
	config := filepath.Join(tmp, filepath.FromSlash(skillpack.OpenAIYAMLPath))
	if data, err := os.ReadFile(config); err == nil {
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return personalSkill{}, err
		}
		if doc == nil {
			doc = map[string]any{}
		}
		ui, _ := doc["interface"].(map[string]any)
		if ui == nil {
			ui = map[string]any{}
			doc["interface"] = ui
		}
		ui["display_name"] = fork.Name
		data, err = yaml.Marshal(doc)
		if err != nil {
			return personalSkill{}, err
		}
		if err := os.WriteFile(config, data, 0600); err != nil {
			return personalSkill{}, err
		}
	} else if !os.IsNotExist(err) {
		return personalSkill{}, err
	}
	if err := os.Rename(tmp, fork.Path); err != nil {
		return personalSkill{}, err
	}
	return fork, nil
}

// Preserve custom frontmatter fields (for example allowed-tools) and body
// text when making a personal copy. Only change the copy's identity.
func personalMarkdown(raw []byte, fork personalSkill) (string, error) {
	text := skillpack.StripSkillMarker(strings.TrimPrefix(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\ufeff"))
	_, _, has, err := skillpack.ParseSkillMarkdown([]byte(text))
	if err != nil {
		return "", err
	}
	if !has {
		normalized, _, _, err := skillpack.NormalizeSkillMarkdown([]byte(text), fork.Slug, fork.Name, "")
		if err != nil {
			return "", err
		}
		text = normalized
	}
	lines := strings.Split(text, "\n")
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") != "---" {
			continue
		}
		head := map[string]any{}
		if err := yaml.Unmarshal([]byte(strings.Join(lines[1:i], "\n")), &head); err != nil {
			return "", err
		}
		if head == nil {
			head = map[string]any{}
		}
		head["name"] = fork.Slug
		extra, _ := head["metadata"].(map[string]any)
		if extra == nil {
			extra = map[string]any{}
			head["metadata"] = extra
		}
		extra["display_name"] = fork.Name
		data, err := yaml.Marshal(head)
		if err != nil {
			return "", err
		}
		return "---\n" + string(data) + strings.Join(lines[i:], "\n"), nil
	}
	return "", errSkillConflict
}

func removeManagedMarkers(dir string) error {
	for _, file := range []string{directSkillMetaFile, ".yue-managed.json"} {
		if err := os.Remove(filepath.Join(dir, file)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

type skillChoice struct {
	Slug   string `json:"slug"`
	Target string `json:"target"`
	Action string `json:"action"`
}

func (a *Agent) choiceTargets(in skillChoice) ([]DirectSkillTargetMeta, error) {
	if !validLocalSkillSlug(in.Slug) {
		return nil, errors.New("技能名称无效")
	}
	all, err := a.DirectSkillTargets()
	if err != nil {
		return nil, err
	}
	if in.Target == "" {
		return all, nil
	}
	for _, t := range all {
		if in.Target == t.ID {
			return []DirectSkillTargetMeta{t}, nil
		}
	}
	return nil, errors.New("请选择有效的客户端")
}

func (g *LocalGUI) handleForkLocal(w http.ResponseWriter, r *http.Request) {
	var in skillChoice
	if !readGUIRequest(w, r, &in) {
		return
	}
	a := g.agent
	targets, err := a.choiceTargets(in)
	if err != nil {
		writeGUIError(w, 400, err.Error())
		return
	}
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	for _, t := range targets {
		dir := filepath.Join(t.AbsPath, in.Slug)
		meta, _ := readLocalSkillMeta(dir)
		if meta == nil {
			continue
		}
		fork, err := forkSkill(dir, *meta)
		if err != nil {
			writeGUIError(w, 500, "无法创建个人副本，请检查技能内容和目录权限")
			return
		}
		writeGUIJSON(w, 200, map[string]any{"ok": true, "slug": fork.Slug, "name": fork.Name, "path": fork.Path, "opened": a.openLocal(fork.Path)})
		return
	}
	writeGUIError(w, 404, "未找到已安装的团队技能")
}

type DirectSkillResolveResult struct {
	OK      bool             `json:"ok"`
	Slug    string           `json:"slug"`
	Action  string           `json:"action"`
	Targets []string         `json:"targets"`
	Results []map[string]any `json:"results"`
}

var errNoSkillConflict = errors.New("没有待处理的技能冲突")

func (a *Agent) DirectResolveSkillConflict(slug, action string, targets []string) (DirectSkillResolveResult, error) {
	res := DirectSkillResolveResult{Slug: slug, Action: action}
	if action != "use_company" && action != "keep_local" && action != "fork_local" {
		return res, errors.New("请选择有效的处理方式")
	}
	if !validLocalSkillSlug(slug) {
		return res, errors.New("技能名称无效")
	}
	ids, err := a.normalizeSkillTargets(targets, true)
	if err != nil {
		return res, err
	}
	home, err := a.userHomeDir()
	if err != nil {
		return res, err
	}
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	for _, id := range ids {
		_, _, root, _ := a.resolveSkillTargetDir(home, id)
		dir := filepath.Join(root, slug)
		m, _ := readLocalSkillMeta(dir)
		if m == nil || !m.UpdateConflict {
			continue
		}
		result, err := a.resolveConflict(dir, id, skillChoice{Slug: slug, Target: id, Action: action}, *m)
		if err != nil {
			return res, err
		}
		result["target"] = id
		res.Results = append(res.Results, result)
		res.Targets = append(res.Targets, id)
	}
	if len(res.Results) == 0 {
		return res, errNoSkillConflict
	}
	res.OK = true
	return res, nil
}

func (g *LocalGUI) handleResolveConflict(w http.ResponseWriter, r *http.Request) {
	var in skillChoice
	if !readGUIRequest(w, r, &in) {
		return
	}
	if in.Action != "use_company" && in.Action != "keep_local" && in.Action != "fork_local" {
		writeGUIError(w, 400, "请选择有效的处理方式")
		return
	}
	targets, err := g.agent.choiceTargets(in)
	if err != nil {
		writeGUIError(w, 400, err.Error())
		return
	}
	var ids []string
	for _, t := range targets {
		ids = append(ids, t.ID)
	}
	res, err := g.agent.DirectResolveSkillConflict(in.Slug, in.Action, ids)
	if errors.Is(err, errNoSkillConflict) {
		writeGUIError(w, 404, err.Error())
		return
	}
	if err != nil {
		writeGUIError(w, 500, "无法处理技能冲突，请检查目录权限或重新同步")
		return
	}
	writeGUIJSON(w, 200, res.Results[0])
}

func (a *Agent) resolveConflict(dir, target string, in skillChoice, live LocalSkillMeta) (map[string]any, error) {
	result := map[string]any{"ok": true, "action": in.Action, "slug": in.Slug}
	staged := a.stagedSkill(target, in.Slug)
	revoked := live.conflict(target).Reason == "revoked_local_modified"
	if in.Action == "keep_local" {
		if revoked {
			return result, removeManagedMarkers(dir)
		}
		live.UpdateConflict = false
		live.IgnoredVersion = live.StagedVersion
		live.StagedVersion, live.StagedSHA256, live.StagedAt = "", "", ""
		if err := writeJSON(filepath.Join(dir, directSkillMetaFile), live); err != nil {
			return nil, err
		}
		return result, os.RemoveAll(staged)
	}
	tmp := ""
	if !revoked {
		company, _ := readLocalSkillMeta(staged)
		if company == nil || company.Slug != in.Slug || company.Version != live.StagedVersion || company.SHA256 != live.StagedSHA256 || len(company.FileHashes) == 0 {
			return nil, errSkillConflict
		}
		var err error
		tmp, err = os.MkdirTemp(filepath.Dir(dir), ".yue-company-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		if err := os.CopyFS(tmp, os.DirFS(staged)); err != nil {
			return nil, err
		}
		hashes, err := skillFileHashes(tmp)
		if err != nil || !maps.Equal(hashes, company.FileHashes) {
			return nil, errSkillConflict
		}
		company.UpdateConflict, company.LocalModified = false, false
		company.StagedAt, company.StagedVersion, company.StagedSHA256, company.IgnoredVersion = "", "", "", ""
		company.FileHashes = hashes
		company.InstalledAt = protocol.Now()
		company.BackupDir = live.BackupDir
		if err := writeJSON(filepath.Join(tmp, directSkillMetaFile), company); err != nil {
			return nil, err
		}
	}
	if in.Action == "fork_local" {
		fork, err := forkSkill(dir, live)
		if err != nil {
			return nil, err
		}
		result["fork_slug"], result["fork_path"] = fork.Slug, fork.Path
	}
	backup := a.externalSkillBackupDir(target, in.Slug)
	if err := replaceSkillTree(tmp, dir, backup, &live); err != nil {
		return nil, err
	}
	result["backup_path"] = backup
	if err := os.RemoveAll(staged); err != nil {
		return nil, err
	}
	if target == "cursor" {
		if revoked {
			return result, removeCursorRule(dir, in.Slug)
		}
		return result, writeCursorRule(dir, in.Slug, "")
	}
	return result, nil
}
