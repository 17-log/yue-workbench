//go:build !windows

package agent

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"golang.org/x/sys/unix"
)

func replace(from, to string) error { return os.Rename(from, to) }
func platform() (string, string) {
	name := runtime.GOOS
	command := exec.Command("/usr/bin/uname", "-r")
	if runtime.GOOS == "darwin" {
		name = "macos"
		command = exec.Command("/usr/bin/sw_vers", "-buildVersion")
	}
	out, err := command.Output()
	build := strings.TrimSpace(string(out))
	if err != nil || build == "" {
		build = "unknown"
	}
	return name, build
}
func openBrowser(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("/usr/bin/open", url).Run()
	}
	return exec.Command("xdg-open", url).Start()
}
func availableSpace(dir string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}
func accountKind() string {
	if os.Geteuid() == 0 {
		return "system"
	}
	return "user"
}

func writableDirectory(dir string) error { return unix.Access(dir, unix.W_OK|unix.X_OK) }

func configDir() (string, error) {
	if runtime.GOOS != "darwin" {
		return os.UserConfigDir()
	}
	current, err := user.Current()
	if err != nil || !filepath.IsAbs(current.HomeDir) {
		return "", errors.New("STATE_DIRECTORY_INACCESSIBLE: 无法确认当前 macOS 用户的应用支持目录")
	}
	return filepath.Join(current.HomeDir, "Library", "Application Support"), nil
}

func socketTimedOut(err error) bool { return errors.Is(err, unix.ETIMEDOUT) }

func skillFileBusy(_ string, _ skillpack.Manifest, err error) bool { return errors.Is(err, unix.EBUSY) }
