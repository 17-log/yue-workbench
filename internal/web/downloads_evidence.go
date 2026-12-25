package web

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
	"github.com/google/uuid"
)

const sourceNotices = "THIRD-PARTY-NOTICES.txt"

type builtFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size_bytes"`
}

type buildSigning struct {
	Certificate string            `json:"certificate_thumbprint"`
	Verified    []string          `json:"verified"`
	Team        string            `json:"team_id"`
	Notarized   map[string]string `json:"notarized_application_archives"`
}

type buildEvidence struct {
	Schema     int                  `json:"schema_version"`
	Target     string               `json:"target"`
	Revision   string               `json:"source_revision"`
	RootSHA256 string               `json:"trust_root_sha256"`
	VerifiedAt string               `json:"verified_at"`
	Signing    buildSigning         `json:"signing"`
	Files      map[string]builtFile `json:"files"`
}

var (
	sourceRevision = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	winThumbprint  = regexp.MustCompile(`^[0-9A-F]{40}$`)
	macTeamID      = regexp.MustCompile(`^[A-Z0-9]{10}$`)
)

func approvedInstallerFiles(root *os.Root, pins map[string]string, rootSHA256 string) (map[string]builtFile, error) {
	win, err := readBuildEvidence(root, pins, "windows", rootSHA256, []string{windowsInstaller, "yue-server-windows-x64.exe", sourceNotices})
	if err != nil {
		return nil, err
	}
	mac, err := readBuildEvidence(root, pins, "macos", rootSHA256, []string{
		macArmInstaller, macIntelInstaller, "yue-server-macos-arm64", "yue-server-macos-amd64", sourceNotices,
	})
	if err != nil {
		return nil, err
	}
	if win.Revision != mac.Revision || win.Files[sourceNotices] != mac.Files[sourceNotices] {
		return nil, errors.New("Windows and macOS installers require the same source revision and notices")
	}
	if _, ok := pins[cliManifest]; ok {
		if err := verifyCLIManifestEvidence(root, pins, win, mac); err != nil {
			return nil, err
		}
	}
	return map[string]builtFile{
		windowsInstaller:  win.Files[windowsInstaller],
		macArmInstaller:   mac.Files[macArmInstaller],
		macIntelInstaller: mac.Files[macIntelInstaller],
	}, nil
}

func readBuildEvidence(root *os.Root, pins map[string]string, target, rootSHA256 string, files []string) (buildEvidence, error) {
	var evidence buildEvidence
	name := "release-evidence-" + target + ".json"
	raw, err := readPinned(root, pins, name, 64<<10)
	if err != nil {
		return evidence, err
	}
	if err := json.Unmarshal(raw, &evidence); err != nil || evidence.Schema != 1 || evidence.Target != target ||
		!sourceRevision.MatchString(evidence.Revision) {
		return evidence, fmt.Errorf("invalid native build evidence: %s", name)
	}
	if evidence.RootSHA256 != rootSHA256 {
		return evidence, fmt.Errorf("installer trust root does not match management configuration: %s", name)
	}
	if _, err := time.Parse(time.RFC3339, evidence.VerifiedAt); err != nil || !evidence.Signing.valid(target) {
		return evidence, fmt.Errorf("missing native signature or notarization evidence: %s", name)
	}
	for _, file := range files {
		if _, ok := evidence.Files[file]; !ok {
			return evidence, fmt.Errorf("missing release file: %s", file)
		}
	}
	for file, entry := range evidence.Files {
		platform, cli := cliPlatforms[file]
		if !protocol.IsSHA256(entry.SHA256) || entry.Size < 1 || pins[file] == "" {
			return evidence, fmt.Errorf("invalid release evidence: %s", file)
		}
		// The pinned combined manifest can differ from each native manifest.
		if file == cliManifest {
			continue
		}
		if pins[file] != entry.SHA256 || !(slices.Contains(files, file) || cli && platform.os == target) {
			return evidence, fmt.Errorf("release item differs from native build evidence: %s", file)
		}
		if cli {
			if err := verifyCLIBinary(root, file, entry); err != nil {
				return evidence, err
			}
		}
	}
	return evidence, nil
}

func (s buildSigning) valid(target string) bool {
	switch target {
	case "windows":
		return winThumbprint.MatchString(s.Certificate) && (len(s.Verified) == 4 || len(s.Verified) == 5 && slices.Contains(s.Verified, "cli_payload")) &&
			slices.Contains(s.Verified, "setup") && slices.Contains(s.Verified, "agent_payload") &&
			slices.Contains(s.Verified, "uninstaller_payload") && slices.Contains(s.Verified, "server")
	case "macos":
		if !macTeamID.MatchString(s.Team) || len(s.Notarized) != 2 {
			return false
		}
		for _, name := range []string{macArmInstaller, macIntelInstaller} {
			raw := s.Notarized[name]
			id, err := uuid.Parse(raw)
			if err != nil || id == uuid.Nil || id.String() != raw {
				return false
			}
		}
		return true
	default:
		return false
	}
}

const cliManifest = "cli-release.json"

var cliPlatforms = map[string]struct{ os, arch string }{
	"yue-linux-x64":       {"linux", "x64"},
	"yue-linux-arm64":     {"linux", "arm64"},
	"yue-macos-arm64":     {"macos", "arm64"},
	"yue-macos-x64":       {"macos", "x64"},
	"yue-windows-x64.exe": {"windows", "x64"},
}

func verifyCLIBinary(root *os.Root, name string, entry builtFile) error {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != entry.Size {
		return fmt.Errorf("invalid CLI file: %s", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return fmt.Errorf("invalid CLI file: %s", name)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, entry.Size+1))
	if err != nil || n != entry.Size || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("CLI checksum or size mismatch: %s", name)
	}
	return nil
}

func verifyCLIManifestEvidence(root *os.Root, pins map[string]string, win, mac buildEvidence) error {
	raw, err := readPinned(root, pins, cliManifest, 64<<10)
	if err != nil {
		return err
	}
	var m protocol.CLIReleaseManifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Assets == nil {
		return errors.New("invalid CLI release manifest")
	}
	if _, err := semver.Parse(m.Version); err != nil {
		return err
	}
	// Native binaries were streamed while reading their receipts.
	native := map[string]builtFile{}
	for name := range cliPlatforms {
		for _, receipt := range []buildEvidence{win, mac} {
			if entry, ok := receipt.Files[name]; ok {
				native[name] = entry
			}
		}
	}
	seen := map[string]bool{}
	for _, a := range m.Assets {
		p, ok := cliPlatforms[a.File]
		if !ok || seen[a.File] || p.os != a.OS || p.arch != a.Arch || !protocol.IsSHA256(a.SHA256) || a.Size < 1 || pins[a.File] != a.SHA256 {
			return fmt.Errorf("invalid CLI release asset: %s", a.File)
		}
		seen[a.File] = true
		if a.SignatureB64 != "" {
			sig, err := base64.StdEncoding.DecodeString(a.SignatureB64)
			if err != nil || len(sig) != ed25519.SignatureSize {
				return fmt.Errorf("invalid CLI signature encoding: %s", a.File)
			}
		}
		entry := builtFile{SHA256: a.SHA256, Size: a.Size}
		if verified, ok := native[a.File]; ok {
			if verified != entry {
				return fmt.Errorf("CLI asset differs from receipt: %s", a.File)
			}
			delete(native, a.File)
		} else if err := verifyCLIBinary(root, a.File, entry); err != nil {
			return err
		}
	}
	if len(native) != 0 {
		return errors.New("CLI manifest is missing native assets")
	}
	return nil
}
