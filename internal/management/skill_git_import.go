package management

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
)

const (
	gitArchiveLimit  = 50 << 20
	gitUnpackedLimit = 100 << 20
	gitFileLimit     = 2000
	gitSkillLimit    = 50
)

var (
	gitRefPattern     = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	invalidGitURL     = fault{400, "INVALID_GIT_REPO_URL", "请输入可安全访问的 HTTP(S) 仓库或归档地址"}
	invalidGitArchive = fault{422, "INVALID_GIT_ARCHIVE", "仓库归档格式无效、包含不安全文件或超过大小限制"}
	gitFetchFailed    = fault{422, "GIT_FETCH_FAILED", "无法读取仓库，请检查地址、分支和访问权限"}
)

type gitSkillImport struct {
	RepoURL      string   `json:"repo_url"`
	Ref          string   `json:"ref"`
	Subpath      string   `json:"subpath"`
	IsDefault    bool     `json:"is_default"`
	Visibility   string   `json:"visibility"`
	DepartmentID string   `json:"department_id"`
	Category     string   `json:"category"`
	Tags         []string `json:"tags"`
}

func (in *gitSkillImport) validate(allowLAN bool) (*url.URL, error) {
	in.RepoURL = strings.TrimSpace(in.RepoURL)
	if ValidateOutboundURL(in.RepoURL, allowLAN) != nil {
		return nil, invalidGitURL
	}
	repo, err := url.Parse(in.RepoURL)
	if err != nil || strings.ContainsAny(repo.Host, "%\\") || strings.ContainsAny(repo.Path, "\\\x00\r\n") || strings.Contains("/"+repo.Path+"/", "/../") {
		return nil, invalidGitURL
	}
	// Only the public repository location belongs in the catalog and audit.
	public := *repo
	public.RawQuery = ""
	public.ForceQuery = false
	in.RepoURL = public.String()
	parts := strings.Split(strings.Trim(repo.Path, "/"), "/")
	if strings.EqualFold(repo.Hostname(), "github.com") && len(parts) >= 4 && parts[2] == "tree" {
		if in.Ref == "" {
			in.Ref = parts[3]
		}
		if in.Subpath == "" {
			in.Subpath = strings.Join(parts[4:], "/")
		}
		repo.Path = "/" + strings.Join(parts[:2], "/")
		repo.RawPath = ""
	}
	if in.Ref != "" && (len(in.Ref) > 128 || !gitRefPattern.MatchString(in.Ref) || strings.HasPrefix(in.Ref, "-") ||
		strings.Contains(in.Ref, "..") || !fs.ValidPath(in.Ref) || in.Ref == ".") {
		return nil, fault{400, "INVALID_GIT_REF", "分支或标签格式无效"}
	}
	if strings.HasPrefix(in.Subpath, "/") || strings.Contains(in.Subpath, "..") || strings.ContainsAny(in.Subpath, "\\:\x00\r\n") {
		return nil, fault{400, "INVALID_GIT_SUBPATH", "子目录必须是仓库内的相对路径"}
	}
	in.Subpath = strings.TrimSuffix(strings.TrimPrefix(in.Subpath, "./"), "/")
	if in.Subpath == "." {
		in.Subpath = ""
	}
	if in.Subpath != "" && !fs.ValidPath(in.Subpath) {
		return nil, fault{400, "INVALID_GIT_SUBPATH", "子目录格式无效"}
	}
	return repo, nil
}

func (s *Server) importSkillsFromGit(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	var in gitSkillImport
	if err := decode(w, r, &in); err != nil {
		return err
	}
	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	repo, err := in.validate(allowLAN)
	if err != nil {
		return err
	}
	files, err := fetchSkillRepository(r.Context(), repo, in.Ref, allowLAN)
	if err != nil {
		return err
	}
	files, rootName := gitArchiveRoot(files, in.Subpath)
	dirs := gitSkillDirectories(files, in.Subpath)
	if len(dirs) == 0 {
		return fault{422, "SKILL_MD_MISSING", "指定目录下未找到 SKILL.md"}
	}

	imported := []map[string]any{}
	skipped := []map[string]any{}
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		if err := r.Context().Err(); err != nil {
			return err
		}
		p, err := in.skillPayload(r.Context(), dirs[dir], dir, rootName)
		var out map[string]any
		if err == nil {
			out, err = s.ingestAndPublishSkill(r.Context(), w, i, p, "skill.import_git")
		}
		if err != nil {
			// Upstream URLs, filenames and parser errors can themselves contain
			// credentials. Return only a known error code and a safe location.
			var f fault
			if !errors.As(err, &f) {
				return err
			}
			safeDir := dir
			if scanSkillContent(r.Context(), "", []byte(dir)) != nil {
				safeDir = "[已隐藏]"
			}
			skipped = append(skipped, map[string]any{"path": safeDir, "code": f.code, "message": "技能未通过导入检查"})
		} else {
			imported = append(imported, out)
		}
		if len(imported)+len(skipped) == gitSkillLimit {
			break
		}
	}
	if len(imported) == 0 {
		return detailedFault{fault: fault{422, "SKILL_IMPORT_FAILED", "没有可导入的技能"}, details: map[string]any{"skipped": skipped}}
	}
	respond(w, http.StatusOK, map[string]any{
		"repo_url": in.RepoURL, "ref": in.Ref, "subpath": in.Subpath, "imported_count": len(imported), "skipped_count": len(skipped),
		"imported": imported, "skipped": skipped,
	})
	return nil
}

func gitArchiveURLs(repo *url.URL, ref string) (urls []string, direct bool) {
	lower := strings.ToLower(repo.Path)
	if strings.HasSuffix(lower, ".zip") || strings.HasSuffix(lower, ".tgz") || strings.HasSuffix(lower, ".tar.gz") {
		return []string{repo.String()}, true
	}
	base := *repo
	base.Path = strings.TrimSuffix(strings.TrimRight(repo.Path, "/"), ".git")
	base.RawPath = ""
	branch := firstNonEmptyString(ref, "HEAD")
	add := func(suffix string) {
		next := base
		next.Path += suffix
		if !slices.Contains(urls, next.String()) {
			urls = append(urls, next.String())
		}
	}
	host := strings.ToLower(repo.Hostname())
	if host == "github.com" {
		if ref != "" {
			add("/archive/refs/heads/" + ref + ".zip")
		}
		add("/archive/" + branch + ".zip")
	} else {
		gitlab := "/-/archive/" + branch + "/" + path.Base(base.Path) + "-" + strings.ReplaceAll(branch, "/", "-") + ".tar.gz"
		if strings.Contains(host, "gitlab") {
			add(gitlab)
		}
		add("/archive/" + branch + ".zip")
		add("/archive/" + branch + ".tar.gz")
		add(gitlab)
	}
	return urls, false
}

func fetchSkillRepository(ctx context.Context, repo *url.URL, ref string, allowLAN bool) (map[string][]byte, error) {
	client := SafeHTTPClient(30*time.Second, allowLAN)
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DisableCompression = true
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) > 3 || ValidateOutboundURL(next.URL.String(), allowLAN) != nil {
			return invalidGitURL
		}
		return nil
	}
	defer client.CloseIdleConnections()
	urls, direct := gitArchiveURLs(repo, ref)
	for _, candidate := range urls {
		if ValidateOutboundURL(candidate, allowLAN) != nil {
			return nil, invalidGitURL
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, nil)
		if err != nil {
			return nil, invalidGitURL
		}
		resp, err := client.Do(req)
		if err != nil {
			if errors.Is(err, invalidGitURL) {
				return nil, invalidGitURL
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, gitArchiveLimit+1))
		resp.Body.Close()
		if len(data) > gitArchiveLimit {
			return nil, invalidGitArchive
		}
		if err != nil {
			continue
		}
		if !direct && !bytes.HasPrefix(data, []byte("PK")) && !bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			continue
		}
		return unpackGitArchive(data)
	}
	if direct {
		return nil, gitFetchFailed
	}
	return cloneSkillRepository(ctx, repo, ref, allowLAN)
}

// Never check untrusted trees out onto disk. Stream git archive through the
// same path, link and size checks as a downloaded tarball.
func cloneSkillRepository(ctx context.Context, repo *url.URL, ref string, allowLAN bool) (map[string][]byte, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, gitFetchFailed
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	host := repo.Hostname()
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, gitFetchFailed
	}
	for _, addr := range ips {
		if isBlockedOutboundIP(addr.IP, allowLAN) {
			return nil, invalidGitURL
		}
	}
	dir, err := os.MkdirTemp("", "yue-skill-import-*")
	if err != nil {
		return nil, gitFetchFailed
	}
	defer os.RemoveAll(dir)
	protocols := "https"
	if allowLAN {
		protocols = "http:https"
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ALLOW_PROTOCOL=" + protocols, "GIT_LFS_SKIP_SMUDGE=1"}
	args := []string{"-c", "core.symlinks=false", "-c", "protocol.file.allow=never", "-c", "http.followRedirects=false"}
	if net.ParseIP(host) == nil {
		port := repo.Port()
		if port == "" {
			port = "443"
			if repo.Scheme == "http" {
				port = "80"
			}
		}
		addr := ips[0].IP.String()
		if strings.Contains(addr, ":") {
			addr = "[" + addr + "]"
		}
		args = append(args, "-c", "http.curloptResolve="+host+":"+port+":"+addr)
	}
	args = append(args, "clone", "--depth=1", "--single-branch", "--no-checkout", "--no-tags")
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	args = append(args, "--", repo.String(), "repo")
	clone := exec.CommandContext(ctx, git, args...)
	clone.Env, clone.Dir = env, dir
	if err := clone.Run(); err != nil {
		return nil, gitFetchFailed
	}
	root := filepath.Join(dir, "repo")
	var size int64
	err = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		if size > gitArchiveLimit {
			return invalidGitArchive
		}
		return nil
	})
	if err != nil {
		return nil, invalidGitArchive
	}
	archive := exec.CommandContext(ctx, git, "archive", "--format=tar", "--prefix="+path.Base(strings.TrimSuffix(repo.Path, ".git"))+"/", "HEAD")
	archive.Env, archive.Dir = env, root
	stdout, err := archive.StdoutPipe()
	if err != nil || archive.Start() != nil {
		return nil, gitFetchFailed
	}
	files, err := readGitTar(stdout)
	if err != nil {
		cancel()
	}
	if waitErr := archive.Wait(); err == nil && waitErr != nil {
		return nil, gitFetchFailed
	}
	return files, err
}

type gitArchiveFiles struct {
	files map[string][]byte
	count int
	size  int64
}

func (a *gitArchiveFiles) add(name string, reader io.Reader) error {
	a.count++
	if a.count > gitFileLimit {
		return invalidGitArchive
	}
	data, err := io.ReadAll(io.LimitReader(reader, gitUnpackedLimit-a.size+1))
	a.size += int64(len(data))
	if err != nil || a.size > gitUnpackedLimit {
		return invalidGitArchive
	}
	if isIgnoredUploadEntry(name) || strings.Contains("/"+strings.ToLower(name)+"/", "/node_modules/") {
		return nil
	}
	if _, duplicate := a.files[name]; duplicate {
		return invalidGitArchive
	}
	a.files[name] = data
	return nil
}

func gitArchivePath(name string) (string, error) {
	name = strings.TrimPrefix(strings.TrimSuffix(name, "/"), "./")
	if len(name) > 4096 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00\r\n") {
		return "", invalidGitArchive
	}
	return name, nil
}

func unpackGitArchive(raw []byte) (map[string][]byte, error) {
	if len(raw) > gitArchiveLimit {
		return nil, invalidGitArchive
	}
	var files map[string][]byte
	if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, invalidGitArchive
		}
		defer gz.Close()
		files, err = readGitTar(gz)
		if err != nil {
			return nil, err
		}
	} else {
		z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return nil, invalidGitArchive
		}
		a := gitArchiveFiles{files: make(map[string][]byte)}
		for _, file := range z.File {
			name, err := gitArchivePath(file.Name)
			if err != nil || file.Mode()&fs.ModeSymlink != 0 {
				return nil, invalidGitArchive
			}
			if file.FileInfo().IsDir() {
				continue
			}
			if !file.Mode().IsRegular() || file.UncompressedSize64 > uint64(gitUnpackedLimit-a.size) {
				return nil, invalidGitArchive
			}
			reader, err := file.Open()
			if err != nil {
				return nil, invalidGitArchive
			}
			err = a.add(name, reader)
			reader.Close()
			if err != nil {
				return nil, err
			}
		}
		files = a.files
	}
	return files, nil
}

// Some direct archives have no repository wrapper. If a requested subpath
// already starts at the archive root, keep that path addressable as supplied.
func gitArchiveRoot(files map[string][]byte, subpath string) (map[string][]byte, string) {
	wrapper := detectSingleTopWrapperDir(slices.Collect(maps.Keys(files)))
	if wrapper == "" || subpath == wrapper || strings.HasPrefix(subpath, wrapper+"/") {
		return files, ""
	}
	stripped := make(map[string][]byte, len(files))
	for name, data := range files {
		stripped[strings.TrimPrefix(name, wrapper+"/")] = data
	}
	return stripped, wrapper
}

func readGitTar(reader io.Reader) (map[string][]byte, error) {
	// Bound archive headers and padding as well as the sum of file lengths.
	limited := &io.LimitedReader{R: reader, N: gitUnpackedLimit + (8 << 20)}
	tr := tar.NewReader(limited)
	a := gitArchiveFiles{files: make(map[string][]byte)}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, invalidGitArchive
		}
		name, err := gitArchivePath(h.Name)
		if err != nil {
			return nil, err
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg, tar.TypeRegA:
			if h.Size > gitUnpackedLimit-a.size {
				return nil, invalidGitArchive
			}
			if err := a.add(name, tr); err != nil {
				return nil, err
			}
		default:
			return nil, invalidGitArchive
		}
	}
	if _, err := io.Copy(io.Discard, limited); err != nil || limited.N == 0 {
		return nil, invalidGitArchive
	}
	return a.files, nil
}

// Assign each file to the nearest skill root. Children beyond the import
// limit are still separate roots, so they cannot be bundled with a parent.
func gitSkillDirectories(files map[string][]byte, subpath string) map[string]map[string][]byte {
	dirs := make(map[string]map[string][]byte)
	for name := range files {
		if subpath != "" && !strings.HasPrefix(name, subpath+"/") {
			continue
		}
		if strings.EqualFold(path.Base(name), "SKILL.md") {
			dirs[path.Dir(name)] = make(map[string][]byte)
		}
	}
	for name, data := range files {
		for dir := path.Dir(name); ; dir = path.Dir(dir) {
			if skill, ok := dirs[dir]; ok {
				skill[strings.TrimPrefix(name, dir+"/")] = data
				break
			}
			if dir == "." {
				break
			}
		}
	}
	return dirs
}

func (in gitSkillImport) skillPayload(ctx context.Context, files map[string][]byte, dir, rootName string) (quickPublishPayload, error) {
	p := quickPublishPayload{Category: in.Category, Tags: in.Tags, Visibility: in.Visibility, DepartmentID: in.DepartmentID,
		IsDefault: in.IsDefault, sourceRepoURL: in.RepoURL, rawFiles: make(map[string][]byte)}
	var markdown []byte
	for name, data := range files {
		if !strings.EqualFold(name, "SKILL.md") && !strings.EqualFold(name, skillpack.OpenAIYAMLPath) {
			p.rawFiles[name] = data
			continue
		}
		// Scan the original files too, before normalization replaces metadata.
		if err := scanSkillContent(ctx, name, data); err != nil {
			return p, err
		}
		if strings.EqualFold(name, "SKILL.md") {
			if markdown != nil || len(data) == 0 {
				return p, invalidGitArchive
			}
			markdown = data
		} else {
			p.applyOpenAIYAML(data)
		}
	}
	p.SkillMD = string(markdown)
	if p.DisplayName == "" {
		fm, body, _, err := skillpack.ParseSkillMarkdown(markdown)
		if err != nil {
			return p, fault{422, "SKILL_FRONTMATTER_INVALID", "无法解析技能说明"}
		}
		p.DisplayName = fm.Name
		if p.DisplayName == "" {
			for line := range strings.SplitSeq(body, "\n") {
				if heading, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
					p.DisplayName = strings.TrimSpace(heading)
					break
				}
			}
		}
		if p.DisplayName == "" {
			p.DisplayName = path.Base(dir)
			if dir == "." {
				p.DisplayName = rootName
				if p.DisplayName == "" {
					repo, _ := url.Parse(in.RepoURL)
					p.DisplayName = path.Base(repo.Path)
				}
				for _, suffix := range []string{".git", ".zip", ".tar.gz", ".tgz"} {
					p.DisplayName = strings.TrimSuffix(p.DisplayName, suffix)
				}
			}
		}
	}
	return p, nil
}
