package agent

import (
	"debug/pe"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func replace(from, to string) error {
	a, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(a, b, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
func platform() (string, string) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "windows", "unknown"
	}
	defer k.Close()
	build, _, err := k.GetStringValue("CurrentBuildNumber")
	if err != nil || build == "" {
		return "windows", "unknown"
	}
	revision, _, err := k.GetIntegerValue("UBR")
	if err != nil {
		return "windows", "unknown"
	}
	return "windows", fmt.Sprintf("%s.%d", build, revision)
}
func openBrowser(url string) error {
	windowsDir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	return exec.Command(filepath.Join(windowsDir, "rundll32.exe"), "url.dll,FileProtocolHandler", url).Start()
}
func availableSpace(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(p, &available, nil, nil)
	return available, err
}
func accountKind() string {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "unknown"
	}
	if u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return "system"
	}
	if u.User.Sid.IsWellKnown(windows.WinLocalServiceSid) || u.User.Sid.IsWellKnown(windows.WinNetworkServiceSid) {
		return "service"
	}
	return "user"
}

func nativeArchitecture() (string, error) {
	var process, native uint16
	if err := windows.IsWow64Process2(windows.CurrentProcess(), &process, &native); err != nil {
		return "", err
	}
	switch native {
	case pe.IMAGE_FILE_MACHINE_AMD64:
		return "amd64", nil
	case pe.IMAGE_FILE_MACHINE_ARM64:
		return "arm64", nil
	case pe.IMAGE_FILE_MACHINE_I386:
		return "386", nil
	default:
		return "", errors.New("unknown Windows architecture")
	}
}

func writableDirectory(dir string) error {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	// On a directory these access bits mean FILE_ADD_FILE and FILE_ADD_SUBDIRECTORY.
	handle, err := windows.CreateFile(path, windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	return windows.CloseHandle(handle)
}

func configDir() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_LocalAppData, windows.KF_FLAG_DONT_VERIFY)
}

func socketTimedOut(err error) bool { return errors.Is(err, windows.WSAETIMEDOUT) }

func skillFileBusy(dir string, manifest skillpack.Manifest, err error) bool {
	if sharingConflict(err) {
		return true
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	// An open directory or child can cause a rename to return ACCESS_DENIED.
	// Check for an actual sharing conflict before asking the user to retry.
	probe := func(name string, flags uint32) bool {
		path, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return false
		}
		handle, err := windows.CreateFile(path, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, flags|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == nil {
			_ = windows.CloseHandle(handle)
		}
		return sharingConflict(err)
	}
	if probe(dir, windows.FILE_FLAG_BACKUP_SEMANTICS) {
		return true
	}
	for _, f := range manifest.Files {
		if probe(filepath.Join(dir, filepath.FromSlash(f.Path)), 0) {
			return true
		}
	}
	return false
}

func sharingConflict(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
