package management

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
)

const (
	maxCLIManifestSize = 64 << 10
	maxCLIAssetSize    = 128 << 20
)

type cliHashKey struct {
	File          string
	Size, ModNano int64
}

var cliHashComputations atomic.Int64

type cliReleaseAsset struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Signature string `json:"signature_b64"`
}
type cliReleaseManifest struct {
	Version        string            `json:"version"`
	PublishedAt    string            `json:"published_at"`
	Notes          string            `json:"notes"`
	Paused         bool              `json:"paused,omitempty"`
	RolloutPercent *int              `json:"rollout_percent,omitempty"`
	Assets         []cliReleaseAsset `json:"assets"`
}

func validDownloadName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "\\/") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func openCLIFile(root *os.Root, name string) (*os.File, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return nil, os.ErrInvalid
	}
	return f, nil
}

func readCLIManifest(root *os.Root) (*cliReleaseManifest, error) {
	f, err := openCLIFile(root, "cli-release.json")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCLIManifestSize+1))
	if err != nil {
		return nil, err
	}
	var m cliReleaseManifest
	if len(data) > maxCLIManifestSize || json.Unmarshal(data, &m) != nil || m.Assets == nil {
		return nil, os.ErrInvalid
	}
	if m.RolloutPercent != nil && (*m.RolloutPercent < 0 || *m.RolloutPercent > 100) {
		return nil, os.ErrInvalid
	}
	if _, err := semver.Parse(m.Version); err != nil {
		return nil, os.ErrInvalid
	}
	for i := range m.Assets {
		a := &m.Assets[i]
		a.SHA256 = strings.ToLower(a.SHA256)
		if !validCLIPlatform(a.OS, a.Arch) || !validDownloadName(a.File) || !protocol.IsSHA256(a.SHA256) || a.Size < 1 || a.Size > maxCLIAssetSize {
			return nil, os.ErrInvalid
		}
	}
	return &m, nil
}

// Keep the same directory handle for the manifest and the selected asset.
func (s *Server) openCLIRelease() (*os.Root, *cliReleaseManifest) {
	if s.Config.CLIReleaseDir == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(s.Config.CLIReleaseDir)
	if err == nil {
		var m *cliReleaseManifest
		m, err = readCLIManifest(root)
		if err == nil {
			return root, m
		}
		root.Close()
	}
	slog.Warn("CLI 发布清单不可用", "error", err)
	return nil, nil
}

func (m *cliReleaseManifest) asset(root *os.Root, osName, arch string) *cliReleaseAsset {
	for i := range m.Assets {
		a := &m.Assets[i]
		if a.OS == osName && a.Arch == arch {
			if info, err := root.Lstat(a.File); err == nil && info.Mode().IsRegular() {
				return a
			}
			return nil
		}
	}
	return nil
}

// Keep cohorts stable across release versions and personal key rotations.
// These are distribution controls for authenticated updates, not access controls
// for public, first-install downloads.
func (m *cliReleaseManifest) holdReason(id Identity) string {
	if m.Paused {
		return "UPDATE_PAUSED"
	}
	if pct := m.RolloutPercent; pct != nil {
		h := sha256.Sum256([]byte(id.Tenant + "\x00" + id.Member))
		if int(binary.BigEndian.Uint32(h[:4])%100) >= *pct {
			return "UPDATE_DEFERRED"
		}
	}
	return ""
}

func (s *Server) clientCLIRelease(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	q := r.URL.Query()
	osName, arch := q.Get("os"), q.Get("arch")
	if !validCLIPlatform(osName, arch) {
		return invalid
	}
	root, m := s.openCLIRelease()
	if m == nil {
		respond(w, 200, map[string]bool{"ok": true, "configured": false})
		return nil
	}
	defer root.Close()
	a := m.asset(root, osName, arch)
	if a == nil {
		respond(w, 200, map[string]any{"ok": true, "configured": true, "available": false, "version": m.Version})
		return nil
	}
	if code := m.holdReason(ac.Identity); code != "" {
		respond(w, 200, map[string]any{"ok": true, "configured": true, "available": false, "version": m.Version, "code": code})
		return nil
	}
	respond(w, 200, map[string]any{
		"ok": true, "configured": true, "available": true, "version": m.Version, "published_at": m.PublishedAt, "notes": m.Notes,
		"os": a.OS, "arch": a.Arch, "file": a.File, "size": a.Size, "sha256": a.SHA256, "signature_b64": a.Signature,
		"download_path": "/api/v1/client/cli-release/download?os=" + a.OS + "&arch=" + a.Arch,
	})
	return nil
}

func (s *Server) clientCLIReleaseDownload(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	q := r.URL.Query()
	osName, arch := q.Get("os"), q.Get("arch")
	if !validCLIPlatform(osName, arch) {
		return invalid
	}
	return s.downloadCLI(w, r, osName, arch, "", &ac.Identity)
}

func (s *Server) downloadCLI(w http.ResponseWriter, r *http.Request, osName, arch, downloadName string, id *Identity) error {
	root, m := s.openCLIRelease()
	if m == nil {
		return notFound
	}
	defer root.Close()
	if id != nil {
		if code := m.holdReason(*id); code != "" {
			return fault{http.StatusConflict, code, "当前发布暂停或尚未覆盖此账号"}
		}
	}
	a := m.asset(root, osName, arch)
	if a == nil {
		return notFound
	}
	f, err := openCLIFile(root, a.File)
	if err != nil {
		return notFound
	}
	defer f.Close()
	return s.serveCLIAsset(w, r, a, f, downloadName)
}

func (s *Server) serveCLIAsset(w http.ResponseWriter, r *http.Request, a *cliReleaseAsset, f *os.File, downloadName string) error {
	mismatch := fault{409, "CLI_RELEASE_MISMATCH", "安装文件与发布清单不一致"}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != a.Size {
		return mismatch
	}
	key := cliHashKey{File: a.File, Size: info.Size(), ModNano: info.ModTime().UnixNano()}
	n, sum := info.Size(), ""
	if s.serverState != nil {
		s.cliHash.mu.Lock()
		sum = s.cliHash.m[key]
		s.cliHash.mu.Unlock()
	}
	if sum == "" {
		cliHashComputations.Add(1)
		hash := sha256.New()
		n, err = io.Copy(hash, io.LimitReader(f, maxCLIAssetSize+1))
		if err != nil {
			return err
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		sum = hex.EncodeToString(hash.Sum(nil))
		if n == info.Size() && s.serverState != nil {
			s.cliHash.mu.Lock()
			if s.cliHash.m == nil || len(s.cliHash.m) >= 16 {
				s.cliHash.m = make(map[cliHashKey]string)
			}
			s.cliHash.m[key] = sum
			s.cliHash.mu.Unlock()
		}
	}
	if n != a.Size || sum != a.SHA256 {
		return mismatch
	}
	if downloadName == "" {
		downloadName = a.File
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": downloadName}))
	w.Header().Set("Content-Length", strconv.FormatInt(a.Size, 10))
	w.Header().Set("X-YUE-CLI-SHA256", a.SHA256)
	w.WriteHeader(http.StatusOK)
	if _, err = io.CopyN(w, f, a.Size); err != nil {
		slog.WarnContext(r.Context(), "CLI 文件传输中断", "error", err)
	}
	return nil
}
