package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type CleanupResult struct {
	Config       int
	Skills       int
	SkillBackups int
	Runtimes     int
	Retained     int
	Bound        bool
	Credentials  bool
}

func (r CleanupResult) Summary() string {
	binding := "本机无绑定"
	if r.Credentials {
		binding = "本机绑定与凭证已清除"
	} else if r.Bound {
		binding = "本机绑定与凭证尚待清除"
	}
	return fmt.Sprintf("受管设置已恢复 %d 项，已停用技能 %d 个，已清理技能备份 %d 个、运行包 %d 个。保留本地修改或归属未确认的项目 %d 项。%s。",
		r.Config, r.Skills, r.SkillBackups, r.Runtimes, r.Retained, binding)
}

var ErrCleanupRetained = errors.New("CLEANUP_RETAINED: 本地修改或归属未确认的项目已保留")

var errCleanupScope = errors.New("CLEANUP_SCOPE_INVALID: 无法确认本机受管目录")

func (a *Agent) CleanManaged(ctx context.Context) (CleanupResult, error) {
	_, sessionErr := os.Lstat(a.directSessionFile())
	hasDirectSession := sessionErr == nil || a.HasDirectSession()
	result := CleanupResult{Bound: a.State.Device != "" || hasDirectSession}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if a.State.Device != "" {
		device, err := uuid.Parse(a.State.Device)
		if err != nil || device.String() != a.State.Device || a.State.Tenant == "" {
			return result, errCleanupScope
		}
	}
	desktopRestored, err := a.RestoreDesktop(ctx, "", true)
	switch {
	case errors.Is(err, errDesktopConflict), errors.Is(err, errDesktopJournal), errors.Is(err, errDesktopUnreadable):
		result.Retained++
	case err != nil:
		return result, err
	case desktopRestored:
		result.Config++
	}
	if a.State.Tenant != "" {
		tenant, err := uuid.Parse(a.State.Tenant)
		if err != nil || tenant.String() != a.State.Tenant {
			return result, errCleanupScope
		}
		profile := a.codexHome()
		for _, path := range []string{filepath.Dir(profile), profile} {
			if err = ensureSkillDirectory(path, false); errors.Is(err, os.ErrNotExist) {
				break
			} else if err != nil {
				return result, errors.Join(errCleanupScope, err)
			}
		}
		restored, retained, err := a.cleanManagedConfig()
		if err != nil {
			return result, err
		}
		result.Config += restored
		result.Retained += retained
		if err = a.cleanManagedSkills(ctx, &result); err != nil {
			return result, err
		}
	}
	count, err := a.cleanSyncedClientConfigs(ctx)
	result.Config += count
	if err != nil {
		return result, err
	}
	if err := a.cleanDirectManagedSkills(ctx, &result); err != nil {
		return result, err
	}
	if err := a.cleanManagedRuntime(ctx, &result); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if hasDirectSession {
		if err := a.DirectLogout(); err != nil {
			return result, err
		}
		result.Credentials = true
	}
	if a.State.Device != "" {
		if err := a.unlink(ctx, false); err != nil {
			return result, err
		}
		result.Credentials = true
	}
	return result, nil
}

func (a *Agent) cleanManagedSkills(ctx context.Context, result *CleanupResult) error {
	root, err := a.openSkillWorkspace(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.Join(errCleanupScope, err)
	}
	defer root.Close()
	inventory := filepath.Dir(a.skillFile("skill"))
	entries, err := readCleanupDirectory(inventory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return err
		}
		slug, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		var rec installRecord
		if err = readJSON(a.skillFile(slug), &rec); err != nil || !a.validInstallRecord(slug, &rec) ||
			checkSkillChild(root, filepath.Join(".agents", "skills", slug), &rec) != nil {
			result.Retained++
			continue
		}
		plan := skillSwitch{Old: &rec, Slug: slug, Backup: filepath.Join(a.workspace(), skillDisabledPrefix+uuid.NewString())}
		if err = a.switchSkill(plan, nil); err != nil {
			return err
		}
		result.Skills++
	}
	entries, err = fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	receiptDir := a.skillBackupDir()
	haveReceipts := ensureSkillDirectory(receiptDir, false) == nil
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if skillStageName.MatchString(name) {
			result.Retained++
		}
		if !skillBackupName.MatchString(name) {
			continue
		}
		receipt := filepath.Join(receiptDir, name+".json")
		var rec installRecord
		if !haveReceipts || readCleanupRecord(receipt, &rec) != nil || !a.validInstallRecord(rec.Manifest.Slug, &rec) ||
			checkSkillChild(root, name, &rec) != nil {
			result.Retained++
			continue
		}
		if err = removeSkillFiles(root, name, &rec); err != nil {
			return err
		}
		syncDirectory(a.workspace())
		if err = os.Remove(receipt); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		syncDirectory(receiptDir)
		result.SkillBackups++
	}
	return nil
}

func linkedPath(home, path string) bool {
	for dir := filepath.Clean(path); dir != home && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if st, err := os.Lstat(dir); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func (a *Agent) cleanDirectManagedSkills(ctx context.Context, result *CleanupResult) error {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	home, err := a.userHomeDir()
	if err != nil {
		return err
	}
	targets, err := a.DirectSkillTargets()
	if err != nil {
		return err
	}
	ledger, err := a.readMultiClientLedger()
	if err != nil {
		return err
	}
	for _, target := range targets {
		rec := ledger.Clients[target.ID]
		if rec == nil {
			rec = &syncClientRecord{}
		}
		if err := a.restoreClientSkills(ctx, home, target.ID, rec, result); err != nil {
			return err
		}
		if len(rec.SkillDirs) == 0 {
			delete(ledger.Clients, target.ID)
		} else {
			ledger.Clients[target.ID] = rec
		}
	}
	dir := filepath.Join(home, ".agents", "skills", metaSkillSlug)
	if !linkedPath(home, dir) && !fileMissing(dir) {
		meta, _ := readLocalSkillMeta(dir)
		if meta != nil && meta.BuiltinMeta && meta.ManagedBy == metaSkillSlug && meta.Slug == metaSkillSlug {
			if len(meta.FileHashes) == 0 || meta.UpdateConflict || skillDirModified(dir, *meta) {
				result.Retained++
			} else if err := replaceSkillTree("", dir, "", meta); err != nil {
				return err
			} else {
				result.Skills++
			}
		}
	}
	if fileMissing(a.multiClientLedgerPath()) {
		return nil
	}
	return a.saveMultiClientLedger(ledger)
}

func (a *Agent) restoreClientSkills(ctx context.Context, home, id string, rec *syncClientRecord, result *CleanupResult) error {
	dirs, err := a.clientSkillDirs(home, id, rec)
	if err != nil {
		return err
	}
	retained := map[string]bool{}
	rec.SkillDirs = nil
	for _, sd := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, slug := sd.DestDir, sd.Slug
		// The shared Codex path has stricter ownership checks in cleanDirectManagedSkills.
		if dir == filepath.Join(home, ".agents", "skills", metaSkillSlug) || linkedPath(home, dir) {
			continue
		}
		_, statErr := os.Lstat(dir)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		if statErr == nil {
			if !isManagedSkillMarkerDir(dir) {
				continue
			}
			meta, _ := readLocalSkillMeta(dir)
			if meta == nil || (meta.Slug != "" && meta.Slug != slug) || meta.UpdateConflict || skillDirModified(dir, *meta) {
				result.Retained++
				retained[slug] = true
				rec.SkillDirs = append(rec.SkillDirs, sd)
				continue
			}
			sd.BackupDir = cmp.Or(meta.BackupDir, sd.BackupDir)
			if err := replaceSkillTree("", dir, "", meta); err != nil {
				return err
			}
			staged := a.stagedSkill(id, slug)
			if !linkedPath(a.Dir, staged) {
				if err := os.RemoveAll(staged); err != nil {
					return err
				}
			}
			// The common sweep below counts canonical rules and skips retained slugs.
			if id == "cursor" && filepath.Dir(dir) != filepath.Join(home, ".cursor", "skills") && validLocalSkillSlug(slug) && !linkedPath(home, filepath.Join(filepath.Dir(filepath.Dir(dir)), "rules")) {
				if err := removeCursorRule(dir, slug); err != nil {
					return err
				}
			}
			result.Skills++
		}
		for _, backup := range []string{sd.BackupDir, dir + ".yue.bak"} {
			root := a.Dir
			if backup == dir+".yue.bak" {
				root = home
			}
			if backup == "" || linkedPath(root, backup) {
				continue
			}
			if backup != dir+".yue.bak" && filepath.Dir(backup) != filepath.Join(a.Dir, "skill-backups", id) {
				continue
			}
			if info, err := os.Lstat(backup); err == nil && info.IsDir() {
				if err := moveDirSafely(backup, dir); err != nil {
					return err
				}
				if statErr != nil {
					result.Skills++
				}
				break
			}
		}
	}
	if id == "cursor" && !linkedPath(home, filepath.Join(home, ".cursor")) {
		count, err := restoreCursorRules(home, retained)
		result.Config += count
		return err
	}
	return nil
}

func removeSkillFiles(root *os.Root, name string, record *installRecord) error {
	skill, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer skill.Close()
	parents := make(map[string]bool)
	for _, file := range record.Manifest.Files {
		filename := filepath.FromSlash(file.Path)
		info, err := skill.Lstat(filename)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errSkillConflict
		}
		if err = skill.Remove(filename); err != nil {
			return err
		}
		for parent := filepath.Dir(filename); parent != "."; parent = filepath.Dir(parent) {
			parents[parent] = true
		}
	}
	dirs := make([]string, 0, len(parents))
	for parent := range parents {
		dirs = append(dirs, parent)
	}
	slices.Sort(dirs)
	for index := len(dirs) - 1; index >= 0; index-- {
		if err = skill.Remove(dirs[index]); err != nil {
			return err
		}
	}
	if err = skill.Close(); err != nil {
		return err
	}
	return root.Remove(name)
}

func readCleanupDirectory(dir string) ([]os.DirEntry, error) {
	err := ensureSkillDirectory(dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return os.ReadDir(dir)
}

func readCleanupRecord(path string, record *installRecord) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errCleanupScope
	}
	return readJSON(path, record)
}

func (a *Agent) cleanManagedRuntime(ctx context.Context, result *CleanupResult) error {
	pin, ok := protocol.RuntimeFor(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return nil
	}
	parent := a.runtimeParent()
	if err := realRuntimeDirectory(parent); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return errors.Join(errCleanupScope, err)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if name == ".runtime-download" {
			result.Retained++
		}
		if name != protocol.Codex && !runtimeName(name, runtimeBackupPrefix) && !runtimeName(name, runtimeStagePrefix) {
			continue
		}
		if err = removeVerifiedRuntime(ctx, root, name, pin); errors.Is(err, errRuntimeIntegrity) {
			result.Retained++
			continue
		} else if err != nil {
			return err
		}
		syncDirectory(parent)
		result.Runtimes++
	}
	return nil
}

func removeVerifiedRuntime(ctx context.Context, root *os.Root, name string, pin protocol.RuntimePin) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errRuntimeIntegrity
	}
	tree, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer tree.Close()
	digest, entries, err := scanRuntimeTree(ctx, tree, strings.HasPrefix(pin.Platform, "win32-"))
	if err != nil {
		return err
	}
	if digest != pin.TreeSHA256 {
		return errRuntimeIntegrity
	}
	for index := len(entries) - 1; index >= 0; index-- {
		if err = ctx.Err(); err != nil {
			return err
		}
		entry := entries[index]
		path := filepath.FromSlash(entry.path)
		info, err := tree.Lstat(path)
		if err != nil {
			return err
		}
		if (entry.dir && !info.IsDir()) || (!entry.dir && !info.Mode().IsRegular()) {
			return errRuntimeIntegrity
		}
		if err = tree.Remove(path); err != nil {
			return err
		}
	}
	if err = tree.Close(); err != nil {
		return err
	}
	return root.Remove(name)
}
