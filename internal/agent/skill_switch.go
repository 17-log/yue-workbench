package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const skillStagePrefix = ".yue-stage-"
const skillBackupPrefix = ".yue-backup-"
const skillDisabledPrefix = ".yue-disabled-"

var skillSlug = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
var skillStageName = regexp.MustCompile(`^\.yue-stage-[0-9]{1,10}$`)
var skillBackupName = regexp.MustCompile(`^\.yue-(?:backup|disabled)-[a-f0-9-]{36}(?:-[a-f0-9-]{36})?$`)
var errSkillConflict = errors.New("SKILL_LOCAL_CONFLICT")
var errSkillRecovery = errors.New("SKILL_RECOVERY_REQUIRED: 请联系企业 IT 核对本地技能目录")
var errSkillWaiting = errors.New(protocol.SkillWaitingRestart)

func (a *Agent) validSkillSwitch(s skillSwitch) bool {
	workspace := a.workspace()
	if len(s.Slug) > 64 || !filepath.IsLocal(s.Slug) || !skillSlug.MatchString(s.Slug) ||
		s.Backup != filepath.Join(workspace, filepath.Base(s.Backup)) ||
		!skillBackupName.MatchString(filepath.Base(s.Backup)) {
		return false
	}
	for _, record := range []*installRecord{s.Old, s.Next} {
		if record == nil {
			continue
		}
		if !a.validInstallRecord(s.Slug, record) {
			return false
		}
	}
	if s.Next == nil {
		return s.Old != nil && s.Stage == "" && strings.HasPrefix(filepath.Base(s.Backup), skillDisabledPrefix)
	}
	return s.Stage == filepath.Join(workspace, filepath.Base(s.Stage)) && skillStageName.MatchString(filepath.Base(s.Stage)) &&
		len(filepath.Base(s.Backup)) == len(skillBackupPrefix)+36+1+36 &&
		strings.HasPrefix(filepath.Base(s.Backup), skillBackupPrefix) && strings.HasSuffix(s.Backup, "-"+s.Next.ID)
}

func (a *Agent) validInstallRecord(slug string, record *installRecord) bool {
	id, err := uuid.Parse(record.ID)
	return err == nil && id.String() == record.ID && len(slug) <= 64 && filepath.IsLocal(slug) && skillSlug.MatchString(slug) &&
		record.Manifest.Tenant == a.State.Tenant && record.Manifest.Slug == slug &&
		protocol.IsSHA256(record.Manifest.Digest) && len(record.Manifest.Files) > 0
}

func (a *Agent) skillBackupDir() string {
	return filepath.Join(a.codexHome(), "skill-backups")
}

func (a *Agent) openSkillWorkspace(create bool) (*os.Root, error) {
	for _, dir := range []string{filepath.Dir(a.workspace()), a.workspace()} {
		if err := ensureSkillDirectory(dir, create); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(a.workspace())
	if err != nil {
		return nil, err
	}
	for _, name := range []string{".agents", filepath.Join(".agents", "skills")} {
		info, err := root.Lstat(name)
		if create && errors.Is(err, os.ErrNotExist) {
			err = root.Mkdir(name, 0700)
			if err == nil {
				info, err = root.Lstat(name)
			}
		}
		if err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			err = errSkillConflict
		}
		if err != nil {
			root.Close()
			return nil, err
		}
	}
	return root, nil
}

func ensureSkillDirectory(dir string, create bool) error {
	info, err := os.Lstat(dir)
	if create && errors.Is(err, os.ErrNotExist) {
		if err = os.Mkdir(dir, 0700); err == nil {
			info, err = os.Lstat(dir)
		}
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errSkillConflict
	}
	return nil
}

func checkSkillChild(root *os.Root, name string, record *installRecord) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errSkillConflict
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer child.Close()
	return skillpack.CheckTree(record.Manifest, child)
}

func (a *Agent) syncSkillDirs() {
	syncDirectory(filepath.Dir(a.installedDir("skill")))
	syncDirectory(a.workspace())
}

func (a *Agent) finishSkillSwitch(root *os.Root, s skillSwitch) error {
	if s.Next != nil {
		stage := filepath.Base(s.Stage)
		// Keep any unexpected data in a leftover staging directory.
		if checkSkillChild(root, stage, s.Next) == nil {
			if err := root.RemoveAll(stage); err != nil {
				return errors.Join(errSkillRecovery, err)
			}
			syncDirectory(a.workspace())
		}
	}
	if err := os.Remove(a.skillJournal()); err != nil {
		return errors.Join(errSkillRecovery, err)
	}
	syncDirectory(a.codexHome())
	a.refreshSyncedClientSkillsBestEffort()
	return nil
}

// EnterpriseSkillSummary describes a locally available enterprise skill ready for multi-client sync.
type EnterpriseSkillSummary struct {
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Summary string `json:"summary,omitempty"`
	Dir     string `json:"dir"`
}

// ListEnterpriseSkills returns all verified locally installed enterprise skills
// under the tenant workspace (.agents/skills/<slug>).
func (a *Agent) ListEnterpriseSkills() []EnterpriseSkillSummary {
	if a.State.Tenant == "" {
		return []EnterpriseSkillSummary{}
	}
	seen := map[string]bool{}
	var out []EnterpriseSkillSummary
	if managed, err := a.scanManagedSkills(); err == nil {
		for _, rec := range managed {
			slug := rec.Manifest.Slug
			if seen[slug] {
				continue
			}
			seen[slug] = true
			name := rec.Manifest.Name
			if name == "" {
				name = slug
			}
			out = append(out, EnterpriseSkillSummary{
				Slug:    slug,
				Name:    name,
				Version: rec.Manifest.Version,
				Summary: rec.Manifest.Summary,
				Dir:     a.installedDir(slug),
			})
		}
	}
	skillsBase := filepath.Join(a.workspace(), ".agents", "skills")
	if entries, err := os.ReadDir(skillsBase); err == nil {
		for _, e := range entries {
			slug := e.Name()
			if seen[slug] || !e.IsDir() || !skillSlug.MatchString(slug) || len(slug) > 64 {
				continue
			}
			dir := filepath.Join(skillsBase, slug)
			info, statErr := os.Lstat(dir)
			if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			skillMD := filepath.Join(dir, "SKILL.md")
			mdInfo, mdErr := os.Lstat(skillMD)
			if mdErr != nil || !mdInfo.Mode().IsRegular() {
				continue
			}
			seen[slug] = true
			out = append(out, EnterpriseSkillSummary{
				Slug: slug,
				Name: slug,
				Dir:  dir,
			})
		}
	}
	slices.SortFunc(out, func(x, y EnterpriseSkillSummary) int {
		return strings.Compare(x.Slug, y.Slug)
	})
	if out == nil {
		return []EnterpriseSkillSummary{}
	}
	return out
}

func (a *Agent) copySkillDirectoryTreeWithMeta(srcDir, dstDir string, meta LocalSkillMeta, summary, clientID string) (*DirectSkillConflict, error) {
	srcInfo, err := os.Lstat(srcDir)
	if err != nil {
		return nil, err
	}
	if !srcInfo.IsDir() || srcInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errSkillConflict
	}
	parentDir := filepath.Dir(dstDir)
	if err := os.MkdirAll(parentDir, 0700); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp(parentDir, ".yue-skill-sync-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	err = filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(srcDir, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." || rel == directSkillMetaFile || rel == ".yue-managed.json" {
			return nil
		}
		if clientID != "codex" && strings.EqualFold(filepath.ToSlash(rel), skillpack.OpenAIYAMLPath) {
			return nil
		}
		info, lErr := os.Lstat(path)
		if lErr != nil {
			return lErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errSkillConflict
		}
		targetPath := filepath.Join(tmpDir, rel)
		if info.IsDir() {
			return os.MkdirAll(targetPath, 0700)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, rErr := atomRead(path)
		if rErr != nil {
			return rErr
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0700); err != nil {
			return err
		}
		return os.WriteFile(targetPath, data, 0600)
	})
	if err != nil {
		return nil, err
	}
	if clientID == "codex" {
		if err := ensureOpenAIYAMLInDir(tmpDir, meta.Slug, meta.Name, summary, nil); err != nil {
			return nil, err
		}
	}
	if meta.ManagedBy == "" {
		meta.ManagedBy = "yue-workbench"
	}
	return a.publishSkillTree(tmpDir, dstDir, clientID, meta)
}

func (a *Agent) recoverSkill() error {
	info, err := os.Lstat(a.skillJournal())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errors.Join(errSkillRecovery, err)
	}
	var s skillSwitch
	if err = readJSON(a.skillJournal(), &s); err != nil {
		return errors.Join(errSkillRecovery, err)
	}
	if !a.validSkillSwitch(s) {
		return errSkillRecovery
	}
	root, err := a.openSkillWorkspace(false)
	if err != nil {
		return errors.Join(errSkillRecovery, err)
	}
	defer root.Close()
	dest := filepath.Join(".agents", "skills", s.Slug)
	backup := filepath.Base(s.Backup)
	receipt := a.skillFile(s.Slug)
	newActivated := false
	if s.Next != nil {
		_, stageErr := root.Lstat(filepath.Base(s.Stage))
		newActivated = errors.Is(stageErr, os.ErrNotExist)
		if newActivated && s.Old != nil {
			_, backupErr := root.Lstat(backup)
			newActivated = backupErr == nil
		}
	}
	_, err = root.Lstat(dest)
	var record *installRecord
	switch {
	case err == nil && newActivated && checkSkillChild(root, dest, s.Next) == nil:
		record = s.Next
	case err == nil && s.Old != nil && checkSkillChild(root, dest, s.Old) == nil:
		record = s.Old
	case errors.Is(err, os.ErrNotExist) && s.Old != nil:
		if err = checkSkillChild(root, backup, s.Old); err != nil {
			return errors.Join(errSkillRecovery, err)
		}
		if s.Next != nil {
			if err = root.Rename(backup, dest); err != nil {
				return errors.Join(errSkillRecovery, err)
			}
			a.syncSkillDirs()
			record = s.Old
		}
	case errors.Is(err, os.ErrNotExist) && s.Old == nil:
		// The new installation never reached the active directory.
	default:
		return errSkillRecovery
	}
	if s.Old != nil && (record == s.Next || (s.Next == nil && record == nil)) && checkSkillChild(root, backup, s.Old) == nil {
		dir := a.skillBackupDir()
		if err = ensureSkillDirectory(dir, true); err != nil {
			return errors.Join(errSkillRecovery, err)
		}
		if err = writeJSON(filepath.Join(dir, backup+".json"), s.Old); err != nil {
			return errors.Join(errSkillRecovery, err)
		}
	}

	if record != nil {
		if err = writeJSON(receipt, record); err != nil {
			return errors.Join(errSkillRecovery, err)
		}
	} else if s.Next == nil {
		if err = os.Remove(receipt); err == nil {
			syncDirectory(filepath.Dir(receipt))
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.Join(errSkillRecovery, err)
		}
	}
	return a.finishSkillSwitch(root, s)
}

func skillConflict(dir string, record *installRecord, err error) error {
	if skillFileBusy(dir, record.Manifest, err) {
		return errSkillWaiting
	}
	return errSkillConflict
}

func (a *Agent) switchSkill(s skillSwitch, journaled *bool) error {
	if !a.validSkillSwitch(s) {
		return errSkillRecovery
	}
	root, err := a.openSkillWorkspace(false)
	if err != nil {
		return err
	}
	defer root.Close()
	dest := filepath.Join(".agents", "skills", s.Slug)
	backup, stage := filepath.Base(s.Backup), filepath.Base(s.Stage)
	if _, err = root.Lstat(backup); !errors.Is(err, os.ErrNotExist) {
		return errSkillConflict
	}
	if s.Old == nil {
		if _, err = root.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			return errSkillConflict
		}
	} else if err = checkSkillChild(root, dest, s.Old); err != nil {
		return skillConflict(a.installedDir(s.Slug), s.Old, err)
	}
	if s.Next != nil {
		if err = checkSkillChild(root, stage, s.Next); err != nil {
			return skillConflict(s.Stage, s.Next, err)
		}
		syncDirectory(s.Stage)
		a.syncSkillDirs()
	}
	if err = writeJSON(a.skillJournal(), s); err != nil {
		return err
	}
	if journaled != nil {
		*journaled = true
	}
	if s.Old != nil {
		if err = root.Rename(dest, backup); err != nil {
			// A refused rename leaves the live directory untouched.
			if cleanupErr := a.finishSkillSwitch(root, s); cleanupErr != nil {
				return cleanupErr
			}
			if skillFileBusy(a.installedDir(s.Slug), s.Old.Manifest, err) {
				return errSkillWaiting
			}
			return err
		}
		a.syncSkillDirs()
		if err = checkSkillChild(root, backup, s.Old); err != nil {
			// An edit concurrent with the move belongs back at its original path.
			if _, statErr := root.Lstat(dest); !errors.Is(statErr, os.ErrNotExist) {
				return errSkillRecovery
			}
			if restoreErr := root.Rename(backup, dest); restoreErr != nil {
				return errors.Join(errSkillRecovery, restoreErr)
			}
			a.syncSkillDirs()
			if cleanupErr := a.finishSkillSwitch(root, s); cleanupErr != nil {
				return cleanupErr
			}
			return skillConflict(a.installedDir(s.Slug), s.Old, err)
		}
	}
	if s.Next != nil {
		if err = root.Rename(stage, dest); err != nil {
			busy := skillFileBusy(s.Stage, s.Next.Manifest, err)
			if recovery := a.recoverSkill(); recovery != nil {
				return recovery
			}
			if busy {
				return errSkillWaiting
			}
			return err
		}
		a.syncSkillDirs()
	}
	return a.recoverSkill()
}
