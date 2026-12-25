package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

const runtimeStagePrefix = ".runtime-stage-"
const runtimeBackupPrefix = ".runtime-previous-"
const runtimeJournal = "runtime-switch.json"
const maxRuntimeBytes = 900_000_000

var errRuntimeIntegrity = errors.New("RUNTIME_INTEGRITY_INVALID")
var errRuntimeRecovery = errors.New("RUNTIME_RECOVERY_REQUIRED")

func (a *Agent) runtimeParent() string { return filepath.Join(a.Dir, "runtime") }

func realRuntimeDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errRuntimeIntegrity
	}
	return nil
}

// runtimeTreeDigest covers directory names, all file bytes, lengths and the
// owner execute bit on Unix. Its encoding matches packaging/runtime-tree.py.
func runtimeTreeDigest(ctx context.Context, dir string, windows bool) (string, error) {
	if err := realRuntimeDirectory(dir); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	digest, _, err := scanRuntimeTree(ctx, root, windows)
	return digest, err
}

type runtimeTreeEntry struct {
	path, line string
	dir        bool
}

func scanRuntimeTree(ctx context.Context, root *os.Root, windows bool) (string, []runtimeTreeEntry, error) {
	nodes := make([]runtimeTreeEntry, 0, 64)
	var total int64
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if len(nodes) >= 4096 || strings.ContainsAny(name, "\x00\r\n\\") || entry.Type()&fs.ModeSymlink != 0 {
			return errRuntimeIntegrity
		}
		if entry.IsDir() {
			nodes = append(nodes, runtimeTreeEntry{name, "d\x00" + name + "\n", true})
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxRuntimeBytes-total {
			return errRuntimeIntegrity
		}
		file, err := root.FS().Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || info.Size() != opened.Size() {
			return errRuntimeIntegrity
		}
		hash := sha256.New()
		size, err := io.Copy(hash, io.LimitReader(file, info.Size()+1))
		if err != nil {
			return err
		}
		if size != info.Size() {
			return errRuntimeIntegrity
		}
		executable := 0
		if !windows && opened.Mode().Perm()&0100 != 0 {
			executable = 1
		}
		nodes = append(nodes, runtimeTreeEntry{name, fmt.Sprintf("f\x00%s\x00%d\x00%d\x00%x\n", name, size, executable, hash.Sum(nil)), false})
		total += size
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	slices.SortFunc(nodes, func(a, b runtimeTreeEntry) int { return strings.Compare(a.path, b.path) })
	hash := sha256.New()
	_, _ = io.WriteString(hash, "YUE/runtime-tree/v1\n")
	for _, n := range nodes {
		_, _ = io.WriteString(hash, n.line)
	}
	return hex.EncodeToString(hash.Sum(nil)), nodes, nil
}

func verifyRuntimeTree(ctx context.Context, dir string, pin protocol.RuntimePin) error {
	digest, err := runtimeTreeDigest(ctx, dir, strings.HasPrefix(pin.Platform, "win32-"))
	if err != nil {
		return err
	}
	if digest != pin.TreeSHA256 {
		return errRuntimeIntegrity
	}
	return nil
}

func (a *Agent) checkRuntime(ctx context.Context) error {
	pin, ok := protocol.RuntimeFor(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return errors.New("OS_UNSUPPORTED")
	}
	if err := realRuntimeDirectory(a.runtimeParent()); err != nil {
		return err
	}
	return verifyRuntimeTree(ctx, filepath.Join(a.runtimeParent(), protocol.Codex), pin)
}

type runtimeSwitch struct {
	Version    string
	ArchiveSHA string
	Stage      string
	Backup     string
}

func runtimeName(name, prefix string) bool {
	return strings.HasPrefix(name, prefix) && len(name) > len(prefix) && len(name) <= 96 &&
		filepath.IsLocal(name) && filepath.Base(name) == name
}

func runtimeChild(root *os.Root, name string) (bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, errRuntimeRecovery
	}
	return true, nil
}

func (a *Agent) recoverRuntime(ctx context.Context) error {
	pin, ok := protocol.RuntimeFor(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return nil
	}
	return recoverRuntimeSwitch(ctx, a.runtimeParent(), pin)
}

func recoverRuntimeSwitch(ctx context.Context, parent string, pin protocol.RuntimePin) error {
	if err := realRuntimeDirectory(parent); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(runtimeJournal)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return errRuntimeRecovery
	}
	var plan runtimeSwitch
	if err = readJSON(filepath.Join(parent, runtimeJournal), &plan); err != nil ||
		plan.Version != protocol.Codex || plan.ArchiveSHA != pin.SHA256 ||
		!runtimeName(plan.Stage, runtimeStagePrefix) || (plan.Backup != "" && !runtimeName(plan.Backup, runtimeBackupPrefix)) {
		return errRuntimeRecovery
	}
	active, err := runtimeChild(root, protocol.Codex)
	if err != nil {
		return err
	}
	// A staged runtime is never activated on restart. An interrupted
	// operation may restore only the already installed, pinned tree.
	if !active && plan.Backup != "" {
		backup, err := runtimeChild(root, plan.Backup)
		if err != nil {
			return err
		}
		if backup && verifyRuntimeTree(ctx, filepath.Join(parent, plan.Backup), pin) == nil {
			if err = root.Rename(plan.Backup, protocol.Codex); err != nil {
				return errors.Join(errRuntimeRecovery, err)
			}
			syncDirectory(parent)
		}
	}
	staged, err := runtimeChild(root, plan.Stage)
	if err != nil {
		return err
	}
	if staged && verifyRuntimeTree(ctx, filepath.Join(parent, plan.Stage), pin) == nil {
		if err = root.RemoveAll(plan.Stage); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = root.Remove(runtimeJournal); err != nil {
		return err
	}
	syncDirectory(parent)
	return nil
}

func activateRuntime(ctx context.Context, parent string, pin protocol.RuntimePin, stage string) error {
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	if !runtimeName(stage, runtimeStagePrefix) {
		return errRuntimeRecovery
	}
	active, err := runtimeChild(root, protocol.Codex)
	if err != nil {
		return err
	}
	plan := runtimeSwitch{Version: protocol.Codex, ArchiveSHA: pin.SHA256, Stage: stage}
	if active {
		plan.Backup = runtimeBackupPrefix + protocol.Token()[:12]
		if _, err = root.Lstat(plan.Backup); !errors.Is(err, os.ErrNotExist) {
			return errRuntimeRecovery
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = writeJSON(filepath.Join(parent, runtimeJournal), plan); err != nil {
		return err
	}
	if active {
		if err = root.Rename(protocol.Codex, plan.Backup); err != nil {
			return errors.Join(err, recoverRuntimeSwitch(context.WithoutCancel(ctx), parent, pin))
		}
		syncDirectory(parent)
	}
	if err = root.Rename(stage, protocol.Codex); err != nil {
		return errors.Join(err, recoverRuntimeSwitch(context.WithoutCancel(ctx), parent, pin))
	}
	syncDirectory(parent)
	if err = root.Remove(runtimeJournal); err != nil {
		return err
	}
	syncDirectory(parent)
	return nil
}
