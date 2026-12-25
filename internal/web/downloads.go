package web

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const checksumFile = "SHA256SUMS.txt"
const maxPackageBytes = 64 << 20

const (
	windowsInstaller  = "YUE-Workbench-Windows-x64-Setup.exe"
	macArmInstaller   = "YUE-Workbench-macOS-Apple-Silicon.zip"
	macIntelInstaller = "YUE-Workbench-macOS-Intel.zip"
)

var installers = []string{windowsInstaller, macArmInstaller, macIntelInstaller}

var optionalPreviewInstallers = []string{
	"YUE-Workbench-Linux-x64.tar.gz",
	"YUE-Workbench-Linux-x64.zip",
	"YUE-Workbench-Linux-arm64.tar.gz",
	"YUE-Workbench-Linux-arm64.zip",
	"YUE-Workbench-Linux-x64",
	"YUE-Workbench-Linux-arm64",
}

func isAllowedPreviewInstaller(name string) bool {
	return slices.Contains(installers, name) || slices.Contains(optionalPreviewInstallers, name)
}

type Downloads struct {
	preview  string
	approved map[string][]byte
	evidence map[string]builtFile
}

func OpenDownloads(dir string, demo bool, pin, rootSHA256 string) (Downloads, error) {
	if pin == "" {
		if demo {
			return Downloads{preview: dir}, nil
		}
		return Downloads{}, nil
	}
	if dir == "" || !protocol.IsSHA256(pin) || !protocol.IsSHA256(rootSHA256) {
		return Downloads{}, errors.New("signed downloads require a directory, a SHA-256 pin and the offline trust root")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Downloads{}, err
	}
	defer root.Close()
	checksums, err := readDownload(root, checksumFile, 64<<10)
	if err != nil {
		return Downloads{}, err
	}
	if protocol.SHA(checksums) != pin {
		return Downloads{}, errors.New("download checksum manifest does not match the approved SHA-256")
	}
	pinned := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(string(checksums), "\n"), "\n") {
		hash, name, ok := strings.Cut(line, "  ")
		if !ok || !protocol.IsSHA256(hash) || !validDownloadName(name) || pinned[name] != "" {
			return Downloads{}, errors.New("invalid or duplicate row in download checksum manifest")
		}
		pinned[name] = hash
	}
	verified, err := approvedInstallerFiles(root, pinned, rootSHA256)
	if err != nil {
		return Downloads{}, err
	}
	d := Downloads{approved: map[string][]byte{checksumFile: checksums}, evidence: verified}
	for _, name := range installers {
		d.approved[name], err = readPinned(root, pinned, name, maxPackageBytes)
		if err != nil {
			return Downloads{}, err
		}
		if int64(len(d.approved[name])) != verified[name].Size {
			return Downloads{}, fmt.Errorf("installer size differs from native build evidence: %s", name)
		}
	}
	return d, nil
}

func validDownloadName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "\\/\r\n\x00")
}

func readPinned(root *os.Root, pins map[string]string, name string, limit int64) ([]byte, error) {
	body, err := readDownload(root, name, limit)
	if err != nil {
		return nil, err
	}
	if pins[name] == "" || protocol.SHA(body) != pins[name] {
		return nil, fmt.Errorf("download archive does not match the approved SHA-256: %s", name)
	}
	return body, nil
}

func readDownload(root *os.Root, name string, limit int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit {
		return nil, fmt.Errorf("invalid release item: %s", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if len(body) == 0 || int64(len(body)) > limit {
		return nil, fmt.Errorf("invalid release item: %s", name)
	}
	return body, nil
}

func (d Downloads) Format() string {
	if d.approved != nil {
		return "signed"
	}
	if d.preview != "" {
		return "preview"
	}
	return ""
}

func (d Downloads) HasInstaller(name string) bool {
	if d.approved != nil {
		return slices.Contains(installers, name) && len(d.approved[name]) > 0
	}
	if d.preview == "" || !isAllowedPreviewInstaller(name) {
		return false
	}
	info, err := os.Stat(filepath.Join(d.preview, name))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (d Downloads) InstallerSHA256(name string) string {
	return d.evidence[name].SHA256
}

func (d Downloads) ReadInstaller(name string) ([]byte, error) {
	if body, ok := d.approved[name]; ok && slices.Contains(installers, name) {
		return body, nil
	}
	if d.preview == "" || !isAllowedPreviewInstaller(name) {
		return nil, os.ErrNotExist
	}
	root, err := os.OpenRoot(d.preview)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readDownload(root, name, maxPackageBytes)
}

func (d Downloads) MatchesInstaller(os, arch, digest string, size int64) bool {
	var name string
	switch os + "/" + arch {
	case "windows/x64":
		name = windowsInstaller
	case "macos/arm64":
		name = macArmInstaller
	case "macos/x64":
		name = macIntelInstaller
	default:
		return false
	}
	entry, ok := d.evidence[name]
	return ok && entry.SHA256 == digest && entry.Size == size
}

func (d Downloads) serve(w http.ResponseWriter, r *http.Request) bool {
	name := filepath.Base(r.URL.Path)
	if r.URL.Path != "/downloads/"+name {
		return false
	}
	if body, ok := d.approved[name]; ok {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
		return true
	}
	if d.preview == "" {
		return false
	}
	if name == checksumFile || isAllowedPreviewInstaller(name) {
		path := filepath.Join(d.preview, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
			http.ServeFile(w, r, path)
			return true
		}
	}
	return false
}
