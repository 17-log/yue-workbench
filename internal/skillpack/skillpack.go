package skillpack

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
	"github.com/dlclark/regexp2"
	"github.com/gowebpki/jcs"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

//go:embed skill-manifest.schema.json
var schemaBytes []byte

const MaxArchive = 50_000_000
const maxUnpacked = 200_000_000
const maxFiles = 2000
const schemaID = "urn:yue:skill-distribution-manifest:v1"

// DefaultVersionRange is a broad bounded SemVer range satisfying the v1 schema
// without pinning skills to a single Codex patch release.
const DefaultVersionRange = ">=0.1.0 <99.0.0"

// StandardClientTargets lists all supported Agent Skills client target IDs.
var StandardClientTargets = []string{
	"codex",
	"claude_code",
	"opencode",
	"qwen_code",
	"cursor",
	"gemini_cli",
}

// NormalizeClientID maps adapter names or aliases to canonical client target IDs.
func NormalizeClientID(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "codex", "codex-local-skills", "codex_local_skills":
		return "codex"
	case "claude", "claude_code", "claude-code":
		return "claude_code"
	case "opencode", "open-code", "open_code":
		return "opencode"
	case "qwen", "qwen_code", "qwen-code":
		return "qwen_code"
	case "cursor":
		return "cursor"
	case "gemini", "gemini_cli", "gemini-cli":
		return "gemini_cli"
	case "*", "all", "universal":
		return "*"
	default:
		return ""
	}
}

// NormalizeTargetAdapter maps client target IDs/aliases to schema-compliant
// host_targets adapter_id strings.
func NormalizeTargetAdapter(raw string) string {
	switch NormalizeClientID(raw) {
	case "codex":
		return protocol.Adapter
	case "claude_code":
		return "claude-code"
	case "opencode":
		return "opencode"
	case "qwen_code":
		return "qwen-code"
	case "cursor":
		return "cursor"
	case "gemini_cli":
		return "gemini-cli"
	case "*":
		return "universal"
	default:
		return ""
	}
}

// DefaultHostTargets returns multi-client host_targets compatible with Codex,
// Claude Code, OpenCode, Qwen Code, Cursor, and Gemini CLI across versions.
func DefaultHostTargets() []Target {
	return TargetsFromClients(StandardClientTargets)
}

// TargetsFromClients converts client IDs (or empty / "*") into deduplicated
// schema-compliant Target entries.
func TargetsFromClients(clients []string) []Target {
	if len(clients) == 0 {
		clients = StandardClientTargets
	}
	seen := make(map[string]bool, len(clients))
	out := make([]Target, 0, len(clients))
	for _, raw := range clients {
		norm := NormalizeClientID(raw)
		if norm == "*" {
			return TargetsFromClients(StandardClientTargets)
		}
		adapter := NormalizeTargetAdapter(norm)
		if adapter == "" || seen[adapter] {
			continue
		}
		seen[adapter] = true
		out = append(out, Target{Adapter: adapter, Range: DefaultVersionRange})
	}
	if len(out) == 0 {
		return TargetsFromClients(StandardClientTargets)
	}
	return out
}

// ClientsFromTargets converts manifest host_targets back into canonical client IDs.
func ClientsFromTargets(targets []Target) []string {
	if len(targets) == 0 {
		return slices.Clone(StandardClientTargets)
	}
	seen := make(map[string]bool, len(targets))
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		cid := NormalizeClientID(t.Adapter)
		if cid == "*" {
			return slices.Clone(StandardClientTargets)
		}
		if cid == "" || seen[cid] {
			continue
		}
		seen[cid] = true
		out = append(out, cid)
	}
	if len(out) == 0 {
		return slices.Clone(StandardClientTargets)
	}
	return out
}

type File struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Size   int64  `json:"size_bytes"`
	Digest string `json:"sha256"`
}
type Target struct {
	Adapter string `json:"adapter_id"`
	Range   string `json:"version_range"`
}
type Permissions struct {
	Read       []string          `json:"file_read"`
	Write      []string          `json:"file_write"`
	Network    []string          `json:"network_domains"`
	Connectors []json.RawMessage `json:"connectors"`
}
type Manifest struct {
	Schema       int               `json:"schema_version"`
	Tenant       string            `json:"tenant_id"`
	Skill        string            `json:"skill_id"`
	Version      string            `json:"version"`
	Slug         string            `json:"slug"`
	Name         string            `json:"display_name"`
	Summary      string            `json:"summary"`
	Format       string            `json:"package_format"`
	Entry        string            `json:"entrypoint"`
	Targets      []Target          `json:"host_targets"`
	Permissions  Permissions       `json:"permissions"`
	Dependencies []json.RawMessage `json:"dependencies"`
	Digest       string            `json:"archive_sha256"`
	Size         int64             `json:"archive_size_bytes"`
	Unpacked     int64             `json:"unpacked_size_bytes"`
	Files        []File            `json:"files"`
	Smoke        *string           `json:"smoke_test_id"`
	Created      string            `json:"created_at"`
	Example      bool              `json:"example_only,omitempty"`
}
type Envelope struct {
	Version   int    `json:"schema_version"`
	Algorithm string `json:"algorithm"`
	KeyID     string `json:"key_id"`
	Digest    string `json:"manifest_sha256"`
	Signature []byte `json:"signature_base64"`
	Signed    string `json:"signed_at"`
}
type regexpEngine struct{ *regexp2.Regexp }

func (r regexpEngine) MatchString(s string) bool { match, _ := r.Regexp.MatchString(s); return match }

var schemas = sync.OnceValues(func() ([2]*jsonschema.Schema, error) {
	var out [2]*jsonschema.Schema
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	c.UseRegexpEngine(func(s string) (jsonschema.Regexp, error) {
		re, err := regexp2.Compile(s, regexp2.ECMAScript)
		if err != nil {
			return nil, err
		}
		re.MatchTimeout = 200 * time.Millisecond
		return regexpEngine{re}, nil
	})
	obj, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaBytes))
	if err != nil {
		return out, err
	}
	if err = c.AddResource(schemaID, obj); err != nil {
		return out, err
	}
	out[0], err = c.Compile(schemaID)
	if err != nil {
		return out, err
	}
	out[1], err = c.Compile(schemaID + "#/$defs/signatureEnvelope")
	return out, err
})

func validate(data []byte, index int) error {
	s, err := schemas()
	if err != nil {
		return err
	}
	obj, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return s[index].Validate(obj)
}

type InspectOptions struct {
	AllowScripts bool
}

// BuildParams configures BuildPackage for clean, multi-client skill packaging.
type BuildParams struct {
	Tenant        string
	SkillID       string
	Slug          string
	Name          string
	Summary       string
	Version       string
	Body          string
	ExtraFiles    map[string][]byte
	Smoke         *string
	TargetClients []string
	Options       InspectOptions
}

func Build(tenant, id, slug, name, summary, version, body string) ([]byte, []byte, error) {
	return BuildWithSmoke(tenant, id, slug, name, summary, version, body, nil)
}

func BuildWithExtraFiles(tenant, id, slug, name, summary, version, body string, extraFiles map[string][]byte, opts InspectOptions) ([]byte, []byte, error) {
	return BuildPackage(BuildParams{
		Tenant:     tenant,
		SkillID:    id,
		Slug:       slug,
		Name:       name,
		Summary:    summary,
		Version:    version,
		Body:       body,
		ExtraFiles: extraFiles,
		Options:    opts,
	})
}

func BuildWithSmoke(tenant, id, slug, name, summary, version, body string, smoke *string) ([]byte, []byte, error) {
	return BuildPackage(BuildParams{
		Tenant:  tenant,
		SkillID: id,
		Slug:    slug,
		Name:    name,
		Summary: summary,
		Version: version,
		Body:    body,
		Smoke:   smoke,
	})
}

// BuildPackage builds a schema-compliant manifest and verified ZIP archive for
// a skill with optional extra files, smoke_test_id, and multi-client targets.
func BuildPackage(p BuildParams) ([]byte, []byte, error) {
	if len(p.Body) < 1 || len(p.Body) > 128_000 {
		return nil, nil, errors.New("SKILL_MD_SIZE")
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	f, err := z.Create("SKILL.md")
	if err != nil {
		return nil, nil, err
	}
	if _, err = io.WriteString(f, p.Body); err != nil {
		return nil, nil, err
	}
	files := []File{{"SKILL.md", "file", int64(len(p.Body)), protocol.SHA([]byte(p.Body))}}
	unpacked := int64(len(p.Body))
	extraKeys := make([]string, 0, len(p.ExtraFiles))
	for k := range p.ExtraFiles {
		extraKeys = append(extraKeys, k)
	}
	slices.Sort(extraKeys)
	for _, relPath := range extraKeys {
		clean := strings.TrimPrefix(strings.TrimSpace(relPath), "/")
		if clean == "" || clean == "SKILL.md" {
			return nil, nil, errors.New("SKILL_FILE_DUPLICATE")
		}
		data := p.ExtraFiles[relPath]
		ew, cErr := z.Create(clean)
		if cErr != nil {
			return nil, nil, cErr
		}
		if _, cErr = ew.Write(data); cErr != nil {
			return nil, nil, cErr
		}
		files = append(files, File{clean, "file", int64(len(data)), protocol.SHA(data)})
		unpacked += int64(len(data))
	}
	if err = z.Close(); err != nil {
		return nil, nil, err
	}
	m := Manifest{
		Schema: 1, Tenant: p.Tenant, Skill: p.SkillID, Version: p.Version, Slug: p.Slug, Name: p.Name, Summary: p.Summary,
		Format: "skill-dir-v1", Entry: "SKILL.md", Targets: TargetsFromClients(p.TargetClients),
		Permissions:  Permissions{[]string{"workspace"}, []string{"workspace"}, []string{}, []json.RawMessage{}},
		Dependencies: []json.RawMessage{}, Digest: protocol.SHA(b.Bytes()), Size: int64(b.Len()), Unpacked: unpacked,
		Files: files, Smoke: p.Smoke, Created: protocol.Now(),
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	_, err = InspectEntriesWithOptions(raw, b.Bytes(), p.Options, nil)
	return raw, b.Bytes(), err
}

func Sign(ctx context.Context, raw []byte, signer protocol.MessageSigner) ([]byte, error) {
	canon, err := jcs.Transform(raw)
	if err != nil {
		return nil, err
	}
	sig, err := signer.Sign(ctx, canon)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{1, "Ed25519", protocol.SigningKeyID(signer.PublicKey()), protocol.SHA(canon), sig, protocol.Now()})
}
func Verify(raw, signature, archive []byte, key ed25519.PublicKey, tenant string) (Manifest, error) {
	return VerifyWithKeys(raw, signature, archive, []ed25519.PublicKey{key}, tenant)
}

func VerifyWithKeys(raw, signature, archive []byte, keys []ed25519.PublicKey, tenant string) (Manifest, error) {
	var m Manifest
	if err := validate(signature, 1); err != nil {
		return m, err
	}
	var sig Envelope
	if err := json.Unmarshal(signature, &sig); err != nil {
		return m, err
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return m, err
	}
	if protocol.SHA(canon) != sig.Digest {
		return m, errors.New("SKILL_SIGNATURE_INVALID")
	}
	var matched ed25519.PublicKey
	for _, key := range keys {
		if len(key) == ed25519.PublicKeySize && sig.KeyID == protocol.SigningKeyID(key) {
			matched = key
			break
		}
	}
	if matched == nil || !ed25519.Verify(matched, canon, sig.Signature) {
		return m, errors.New("SKILL_SIGNATURE_INVALID")
	}
	m, err = InspectEntriesWithOptions(raw, archive, InspectOptions{AllowScripts: true}, nil)
	if err == nil && m.Tenant != tenant {
		err = errors.New("SKILL_TENANT_MISMATCH")
	}
	return m, err
}
func safeName(name string) bool {
	if !utf8.ValidString(name) || !fs.ValidPath(name) || name == "." || len(name) > 240 || strings.ContainsAny(name, `\:*?"<>|`) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			return false
		}
		for _, ch := range part {
			if unicode.IsControl(ch) {
				return false
			}
		}
		stem, _, _ := strings.Cut(strings.ToUpper(part), ".")
		switch stem {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return false
		}
		if (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && len([]rune(stem)) == 4 && strings.ContainsRune("123456789¹²³", []rune(stem)[3]) {
			return false
		}
	}
	return true
}

func compatible(target Target) bool {
	if NormalizeClientID(target.Adapter) == "" {
		return false
	}
	fields := strings.Fields(target.Range)
	if len(fields) == 1 {
		_, err := semver.Parse(fields[0])
		return err == nil
	}
	if len(fields) != 2 || !strings.HasPrefix(fields[0], ">=") || !strings.HasPrefix(fields[1], "<") {
		return false
	}
	low, e1 := semver.Parse(strings.TrimPrefix(fields[0], ">="))
	right := strings.TrimPrefix(fields[1], "<")
	inclusive := strings.HasPrefix(right, "=")
	high, e2 := semver.Parse(strings.TrimPrefix(right, "="))
	if e1 != nil || e2 != nil {
		return false
	}
	if inclusive {
		return low.LTE(high)
	}
	return low.LT(high)
}

func ParseManifest(raw []byte) (Manifest, error) {
	return ParseManifestWithOptions(raw, InspectOptions{})
}

func ParseManifestWithOptions(raw []byte, opts InspectOptions) (Manifest, error) {
	var m Manifest
	if len(raw) > 1<<20 {
		return m, errors.New("SKILL_SIZE_LIMIT")
	}
	// Canonicalization also rejects ambiguous JSON input before publication.
	if _, err := jcs.Transform(raw); err != nil {
		return m, err
	}
	if err := validate(raw, 0); err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	created, err := time.Parse(time.RFC3339Nano, m.Created)
	if err != nil || created.After(time.Now().Add(5*time.Minute)) {
		return m, errors.New("SKILL_CREATED_AT")
	}
	if m.Example || m.Size > MaxArchive || m.Unpacked > maxUnpacked || len(m.Files) > maxFiles {
		return m, errors.New("SKILL_ARCHIVE_INVALID")
	}
	supportedSmoke := protocol.MeetingSmoke(m.Slug, m.Smoke) || protocol.DocumentDigestSmoke(m.Slug, m.Smoke)
	smokeFilesOK := len(m.Files) > 0 && len(m.Files) <= 2
	for _, f := range m.Files {
		if f.Path != "SKILL.md" && f.Path != OpenAIYAMLPath {
			smokeFilesOK = false
			break
		}
	}
	smokeAllowed := m.Smoke == nil || (supportedSmoke && smokeFilesOK)
	if !safeName(m.Slug) || !smokeAllowed {
		return m, errors.New("SKILL_APPROVAL_REQUIRED")
	}
	if !opts.AllowScripts && (len(m.Dependencies) > 0 || len(m.Permissions.Connectors) > 0 || len(m.Permissions.Network) > 0) {
		return m, errors.New("SKILL_APPROVAL_REQUIRED")
	}
	hostOK := false
	for _, t := range m.Targets {
		hostOK = hostOK || compatible(t)
	}
	if !hostOK {
		return m, errors.New("SKILL_HOST_UNSUPPORTED")
	}
	return m, nil
}

func ManifestDigest(raw []byte) (string, error) {
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", err
	}
	return protocol.SHA(canon), nil
}

func Inspect(raw, archive []byte) (Manifest, error) {
	return InspectEntries(raw, archive, nil)
}

// InspectEntries gives a caller each regular entry after its type, size and
// digest have been checked against the manifest. It does not extract files.
func InspectEntries(raw, archive []byte, inspect func(string, []byte) error) (Manifest, error) {
	return InspectEntriesWithOptions(raw, archive, InspectOptions{}, inspect)
}

func InspectEntriesWithOptions(raw, archive []byte, opts InspectOptions, inspect func(string, []byte) error) (Manifest, error) {
	m, err := ParseManifestWithOptions(raw, opts)
	if err != nil {
		return m, err
	}
	if len(archive) > MaxArchive || m.Digest != protocol.SHA(archive) || m.Size != int64(len(archive)) {
		return m, errors.New("SKILL_ARCHIVE_INVALID")
	}
	z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return m, err
	}
	exp := make(map[string]File)
	folded := make(map[string]string)
	var total int64
	for _, f := range m.Files {
		if f.Digest == strings.Repeat("0", 64) || !safeName(f.Path) || f.Size > maxUnpacked-total {
			return m, errors.New("SKILL_FILE_INVALID")
		}
		if _, exists := exp[f.Path]; exists {
			return m, errors.New("SKILL_FILE_DUPLICATE")
		}
		for p := f.Path; p != "."; p = path.Dir(p) {
			k := cases.Fold().String(norm.NFC.String(p))
			if last, ok := folded[k]; ok && last != p {
				return m, errors.New("SKILL_PATH_CONFLICT")
			}
			folded[k] = p
		}
		exp[f.Path] = f
		total += f.Size
	}
	if len(z.File) > maxFiles*2 || total != m.Unpacked {
		return m, errors.New("SKILL_SIZE_MISMATCH")
	}
	seen := make(map[string]bool)
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			p := strings.TrimSuffix(f.Name, "/")
			if !safeName(p) || f.Mode().Type() != fs.ModeDir || folded[cases.Fold().String(norm.NFC.String(p))] != p || exp[p].Path != "" || f.UncompressedSize64 != 0 || seen[f.Name] {
				return m, errors.New("SKILL_ARCHIVE_DIRECTORY")
			}
			seen[f.Name] = true
			continue
		}
		spec, ok := exp[f.Name]
		if !ok || !f.Mode().IsRegular() || seen[f.Name] || f.UncompressedSize64 != uint64(spec.Size) {
			return m, errors.New("SKILL_ARCHIVE_FILE")
		}
		if opts.AllowScripts {
			if binaryExecutableSuffix(f.Name) {
				return m, errors.New("SKILL_EXECUTABLE_UNSUPPORTED")
			}
		} else if strings.HasPrefix(strings.ToLower(f.Name), "scripts/") || f.Mode().Perm()&0111 != 0 || executableSuffix(f.Name) {
			return m, errors.New("SKILL_EXECUTABLE_UNSUPPORTED")
		}
		for parent := path.Dir(f.Name); parent != "."; parent = path.Dir(parent) {
			if _, exists := exp[parent]; exists {
				return m, errors.New("SKILL_PATH_CONFLICT")
			}
		}
		seen[f.Name] = true
		content, err := readEntry(f, spec.Size)
		if err != nil || int64(len(content)) != spec.Size || protocol.SHA(content) != spec.Digest {
			return m, errors.New("SKILL_FILE_DIGEST")
		}
		if IsBinaryExecutableContent(content) {
			return m, errors.New("SKILL_EXECUTABLE_UNSUPPORTED")
		}
		if f.Name == "SKILL.md" {
			if err = validateMarkdown(m.Slug, content); err != nil {
				return m, err
			}
		}
		if inspect != nil {
			if err = inspect(f.Name, content); err != nil {
				return m, err
			}
		}
	}
	for p := range exp {
		if !seen[p] {
			return m, errors.New("SKILL_FILE_MISSING")
		}
	}
	return m, nil
}

func executableSuffix(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".exe", ".dll", ".msi", ".ps1", ".bat", ".cmd", ".com", ".sh", ".py", ".js", ".mjs", ".vbs", ".app", ".jar", ".so", ".dylib":
		return true
	}
	return false
}

func binaryExecutableSuffix(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".exe", ".dll", ".msi", ".com", ".app", ".jar", ".so", ".dylib":
		return true
	}
	return false
}

// IsBinaryExecutableContent detects native executable headers (ELF, Mach-O,
// Windows PE) by magic bytes regardless of filename extension.
func IsBinaryExecutableContent(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	// ELF (\x7fELF)
	if data[0] == 0x7f && data[1] == 'E' && data[2] == 'L' && data[3] == 'F' {
		return true
	}
	// Mach-O 32/64 (big/little endian) and Mach-O universal fat / Java class
	magic := binary.BigEndian.Uint32(data[:4])
	switch magic {
	case 0xfeedface, 0xcefaedfe, 0xfeedfacf, 0xcffaedfe, 0xcafebabe, 0xbebafeca:
		return true
	}
	// Windows PE: DOS header ("MZ") pointing via e_lfanew (offset 60) to "PE\0\0"
	if data[0] == 'M' && data[1] == 'Z' && len(data) >= 64 {
		peOffset := int(binary.LittleEndian.Uint32(data[60:64]))
		if peOffset >= 64 && peOffset+4 <= len(data) &&
			data[peOffset] == 'P' && data[peOffset+1] == 'E' && data[peOffset+2] == 0 && data[peOffset+3] == 0 {
			return true
		}
	}
	return false
}

func readEntry(f *zip.File, limit int64) ([]byte, error) {
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, limit+1))
}

func markdownParts(body []byte) (head, content string, ok bool) {
	if !utf8.Valid(body) {
		return "", "", false
	}
	text := strings.TrimPrefix(strings.ReplaceAll(string(body), "\r\n", "\n"), "\ufeff")
	lines := strings.Split(text, "\n")
	if len(lines) < 3 || strings.TrimRight(lines[0], " \t") != "---" {
		return "", "", false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			return strings.Join(lines[1:i], "\n"), strings.Join(lines[i+1:], "\n"), true
		}
	}
	return "", "", false
}

func validateMarkdown(slug string, body []byte) error {
	head, content, ok := markdownParts(body)
	var h struct {
		Name        string
		Description string
	}
	if !ok || yaml.Unmarshal([]byte(head), &h) != nil || h.Name != slug ||
		strings.TrimSpace(h.Description) == "" || strings.TrimSpace(StripSkillMarker(content)) == "" {
		return errors.New("SKILL_FRONTMATTER")
	}
	return nil
}

// Extract accepts an already verified archive and writes into a fresh staging root.
func Extract(m Manifest, archive []byte, root *os.Root) error {
	z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return err
	}
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if err = root.MkdirAll(path.Dir(f.Name), 0700); err != nil {
			return err
		}
		b, err := readEntry(f, int64(f.UncompressedSize64))
		if err != nil {
			return err
		}
		out, err := root.OpenFile(f.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		if _, err = out.Write(b); err != nil {
			out.Close()
			return err
		}
		if err = out.Sync(); err != nil {
			out.Close()
			return err
		}
		if err = out.Close(); err != nil {
			return err
		}
	}
	return CheckTree(m, root)
}

func CheckTree(m Manifest, root *os.Root) error {
	exp := make(map[string]File)
	directories := map[string]bool{".": true}
	for _, f := range m.Files {
		exp[f.Path] = f
		for parent := path.Dir(f.Path); !directories[parent]; parent = path.Dir(parent) {
			directories[parent] = true
		}
	}
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && directories[p] {
			return nil
		}
		f, ok := exp[p]
		if !ok || !d.Type().IsRegular() {
			return fmt.Errorf("SKILL_LOCAL_CONFLICT")
		}
		file, err := root.Open(p)
		if err != nil {
			return err
		}
		defer file.Close()
		b, err := io.ReadAll(io.LimitReader(file, f.Size+1))
		if err != nil || int64(len(b)) != f.Size || protocol.SHA(b) != f.Digest {
			return errors.New("SKILL_LOCAL_CONFLICT")
		}
		delete(exp, p)
		return nil
	})
	if err == nil && len(exp) != 0 {
		return errors.New("SKILL_LOCAL_CONFLICT")
	}
	return err
}
