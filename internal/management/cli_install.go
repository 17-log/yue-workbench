package management

import (
	_ "embed"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/docs"
)

//go:embed cli_install.md.tmpl
var cliInstallTemplate string

type publicCLIAsset struct{ name, os, arch, label string }

var publicCLIAssets = []publicCLIAsset{
	{"yue-linux-x64", "linux", "x64", "Linux x64"},
	{"yue-linux-arm64", "linux", "arm64", "Linux arm64"},
	{"yue-macos-arm64", "macos", "arm64", "macOS Apple 芯片"},
	{"yue-macos-x64", "macos", "x64", "macOS Intel"},
	{"yue-windows-x64.exe", "windows", "x64", "Windows x64"},
}

func writeCLIMarkdown(w http.ResponseWriter, body []byte) error {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, err := w.Write(body)
	return err
}

func (s *Server) cliInstall(w http.ResponseWriter, r *http.Request) error {
	portal := strings.TrimRight(s.Config.PublicURL, "/")
	brand := strings.NewReplacer("\r", "", "\n", "").Replace(s.BrandName())
	version, httpFlag := "未发布", ""
	if strings.HasPrefix(portal, "http://") {
		httpFlag = " --allow-http"
	}
	var rows []string
	if root, m := s.openCLIRelease(); m != nil {
		defer root.Close()
		version = m.Version
		for _, p := range publicCLIAssets {
			if a := m.asset(root, p.os, p.arch); a != nil {
				rows = append(rows, fmt.Sprintf("| %s | `%s` | `%s` |", p.label, p.name, a.SHA256))
			}
		}
	}
	if len(rows) == 0 {
		rows = append(rows, "| — | 管理员尚未发布 CLI 安装包 | — |")
	}
	body := strings.NewReplacer("{{PORTAL}}", portal, "{{BRAND}}", brand, "{{VERSION}}", version,
		"{{HTTPFLAG}}", httpFlag, "{{ASSET_ROWS}}", strings.Join(rows, "\n")).Replace(cliInstallTemplate)
	return writeCLIMarkdown(w, []byte(body))
}

func cliGuide(w http.ResponseWriter, r *http.Request) error {
	return writeCLIMarkdown(w, docs.CLIGuide)
}

func (s *Server) cliChecksums(w http.ResponseWriter, r *http.Request) error {
	root, m := s.openCLIRelease()
	if m == nil {
		return notFound
	}
	defer root.Close()
	assets := slices.Clone(publicCLIAssets)
	slices.SortFunc(assets, func(a, b publicCLIAsset) int { return strings.Compare(a.name, b.name) })
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, p := range assets {
		if a := m.asset(root, p.os, p.arch); a != nil {
			fmt.Fprintf(w, "%s  %s\n", a.SHA256, p.name)
		}
	}
	return nil
}

func (s *Server) publicCLIDownload(w http.ResponseWriter, r *http.Request) error {
	for _, p := range publicCLIAssets {
		if p.name == r.PathValue("asset") {
			return s.downloadCLI(w, r, p.os, p.arch, p.name, nil)
		}
	}
	return notFound
}
