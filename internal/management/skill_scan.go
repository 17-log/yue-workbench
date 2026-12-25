package management

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/logging"
	"golang.org/x/text/encoding/unicode"
)

const (
	skillScanPolicy = "gitleaks-v8.30.1-yue-1"
	skillScanSchema = `ALTER TABLE skill_versions ADD COLUMN content_scan TEXT NOT NULL DEFAULT '';`
	secretChunk     = 256 << 10
	secretOverlap   = 8 << 10
)

// SkillScanFinding reports a redacted secret detection location without ever
// exposing the matched secret value.
type SkillScanFinding struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	RuleID string `json:"rule_id"`
}

var skillSecretDetected = fault{http.StatusUnprocessableEntity, "SKILL_SECRET_DETECTED", "技能包含疑似密钥、令牌或私钥，请移除后重新提交；归档请使用新版本和新摘要"}
var skillBinaryForbidden = fault{http.StatusUnprocessableEntity, "SKILL_BINARY_FORBIDDEN", "技能包包含可执行二进制文件（ELF/PE/Mach-O），请移除后重新提交"}
var skillSecretsUnavailable = fault{http.StatusServiceUnavailable, "SKILL_SECRET_SCAN_UNAVAILABLE", "技能安全校验暂不可用，请稍后重试"}

var skillScanner = sync.OnceValues(func() (*detect.Detector, error) {
	// The upstream trace logger can include a matched value. No scan logs are
	// needed for this adapter, and findings never cross its boundary.
	logging.Logger = logging.Logger.Output(io.Discard)
	scanner, err := detect.NewDetectorDefaultConfig()
	if err != nil {
		return nil, err
	}
	scanner.IgnoreGitleaksAllow = true
	scanner.Redact = 100
	scanner.MaxDecodeDepth = 1
	scanner.Config.Allowlists = skillContentAllowlists(scanner.Config.Allowlists)
	for id, rule := range scanner.Config.Rules {
		rule.Allowlists = skillContentAllowlists(rule.Allowlists)
		scanner.Config.Rules[id] = rule
	}
	return scanner, nil
})

// Filename exceptions in repository scanners are useful for trusted source
// trees. Uploaded skills choose their own paths, so keep content exceptions only.
func skillContentAllowlists(source []*config.Allowlist) []*config.Allowlist {
	var keep []*config.Allowlist
	for _, rule := range source {
		if len(rule.Paths) == 0 {
			keep = append(keep, rule)
		} else if rule.MatchCondition == config.AllowlistMatchOr && (len(rule.Regexes) != 0 || len(rule.StopWords) != 0) {
			keep = append(keep, &config.Allowlist{RegexTarget: rule.RegexTarget, Regexes: rule.Regexes, StopWords: rule.StopWords})
		}
	}
	return keep
}

func makeSecretDetectedFault(findings []SkillScanFinding) error {
	if len(findings) == 0 {
		return skillSecretDetected
	}
	return detailedFault{
		fault:   skillSecretDetected,
		details: map[string]any{"findings": findings},
	}
}

// scanSkillContentDetailed scans a single file/payload for native binary magic
// bytes and hardcoded secrets, returning redacted (file, line, rule_id)
// findings on SKILL_SECRET_DETECTED.
func scanSkillContentDetailed(ctx context.Context, name string, raw []byte) ([]SkillScanFinding, error) {
	if skillpack.IsBinaryExecutableContent(raw) {
		return nil, detailedFault{
			fault:   skillBinaryForbidden,
			details: map[string]any{"file": name},
		}
	}
	scanner, err := skillScanner()
	if err != nil {
		return nil, skillSecretsUnavailable
	}
	// Office tools also export text with a UTF-16 BOM.
	if bytes.HasPrefix(raw, []byte{0xff, 0xfe}) || bytes.HasPrefix(raw, []byte{0xfe, 0xff}) {
		raw, err = unicode.UTF16(unicode.LittleEndian, unicode.ExpectBOM).NewDecoder().Bytes(raw)
		if err != nil {
			return nil, skillSecretsUnavailable
		}
	}

	displayFile := strings.TrimSpace(name)
	if displayFile == "" {
		displayFile = "manifest.json"
	}

	seen := make(map[string]bool)
	var findings []SkillScanFinding
	appendFinding := func(file string, line int, ruleID string) {
		if len(findings) >= 20 {
			return
		}
		if ruleID == "" {
			ruleID = "generic-secret"
		}
		key := file + ":" + strconv.Itoa(line) + ":" + ruleID
		if seen[key] {
			return
		}
		seen[key] = true
		findings = append(findings, SkillScanFinding{
			File:   file,
			Line:   line,
			RuleID: ruleID,
		})
	}

	if name != "" {
		if matches := scanner.DetectContext(ctx, detect.Fragment{Raw: name, FilePath: name}); len(matches) > 0 {
			for _, m := range matches {
				appendFinding(displayFile, 0, m.RuleID)
			}
		}
	}

	for offset := 0; offset < len(raw); offset += secretChunk - secretOverlap {
		end := min(offset+secretChunk, len(raw))
		if err = ctx.Err(); err != nil {
			return nil, skillSecretsUnavailable
		}
		baseLines := bytes.Count(raw[:offset], []byte{'\n'})
		matches := scanner.DetectContext(ctx, detect.Fragment{Raw: string(raw[offset:end]), FilePath: name})
		for _, m := range matches {
			// Gitleaks Fragment StartLine is 0-based; report 1-based line numbers.
			line := baseLines + m.StartLine + 1
			if line < 1 {
				line = baseLines + 1
			}
			appendFinding(displayFile, line, m.RuleID)
		}
		if end == len(raw) {
			break
		}
	}
	if ctx.Err() != nil {
		return nil, skillSecretsUnavailable
	}
	if len(findings) > 0 {
		return findings, makeSecretDetectedFault(findings)
	}
	return nil, nil
}

func scanSkillContent(ctx context.Context, name string, raw []byte) error {
	_, err := scanSkillContentDetailed(ctx, name, raw)
	return err
}

func inspectSkillForPublicationWithOptions(ctx context.Context, manifest, archive []byte, opts skillpack.InspectOptions) error {
	var allFindings []SkillScanFinding
	if f, err := scanSkillContentDetailed(ctx, "manifest.json", manifest); err != nil {
		if !errors.Is(err, skillSecretDetected) {
			return err
		}
		allFindings = append(allFindings, f...)
	}
	_, err := skillpack.InspectEntriesWithOptions(manifest, archive, opts, func(name string, content []byte) error {
		f, scanErr := scanSkillContentDetailed(ctx, name, content)
		if scanErr != nil {
			if errors.Is(scanErr, skillSecretDetected) {
				allFindings = append(allFindings, f...)
				return nil
			}
			return scanErr
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, skillBinaryForbidden) || errors.Is(err, skillSecretDetected) || errors.Is(err, skillSecretsUnavailable) {
			return err
		}
		if err.Error() == "SKILL_EXECUTABLE_UNSUPPORTED" {
			return skillBinaryForbidden
		}
		return fault{http.StatusUnprocessableEntity, "SKILL_ARCHIVE_INVALID", "归档与清单不匹配，或包含未批准的文件或权限"}
	}
	if len(allFindings) > 0 {
		return makeSecretDetectedFault(allFindings)
	}
	return nil
}

func inspectSkillForPublication(ctx context.Context, manifest, archive []byte) error {
	return inspectSkillForPublicationWithOptions(ctx, manifest, archive, skillpack.InspectOptions{})
}

// SkillRiskFinding describes a rule hit without retaining the matching content.
type SkillRiskFinding struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	RuleID   string `json:"rule_id"`
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
}

type SkillRiskReport struct {
	RiskLevel    string             `json:"risk_level"`
	HasScripts   bool               `json:"has_scripts"`
	RiskFindings []SkillRiskFinding `json:"risk_findings"`
}

const (
	skillRiskScanLimit    = 256 << 10
	skillRiskFindingLimit = 30
)

func isScriptFileName(name string) bool {
	name = strings.ToLower(strings.ReplaceAll(name, "\\", "/"))
	if strings.Contains("/"+name, "/scripts/") {
		return true
	}
	switch path.Ext(name) {
	case ".sh", ".bash", ".zsh", ".py", ".js", ".mjs", ".cjs", ".ts", ".mts", ".ps1", ".bat", ".cmd", ".rb", ".pl", ".php", ".vbs":
		return true
	}
	return false
}

type skillRiskRule struct {
	id, summary string
	pattern     *regexp.Regexp
}

// Match a rule at most once per line, even if several alternatives match.
var highSkillRiskRules = []skillRiskRule{
	{"exfil-http-upload", "通过网络上传数据、文件或环境变量", regexp.MustCompile(
		`(?i)\b(curl|wget|invoke-webrequest|invoke-restmethod|iwr)\b.*(\s(-(?-i:[dFT])|--(data(-binary|-urlencode|-raw)?|form|upload-file|post-file|post-data)\b|-method\s+post\b|-(infile|body)\b)|\$(\(?\{?\w+|\(\s*<)|\x60(env|cat|printenv))` +
			`|\b(env|printenv|cat|get-content|get-childitem|os\.environ|process\.env)\b.*\|\s*(curl|wget)\b` +
			`|\b(requests?\.(post|put|request)|httpx\.(post|request)|urllib\.request(\.(request|urlopen))?|fetch|axios(\.(post|put|request))?|https?\.request)\s*\([^)]*(os\.environ|process\.env|\.ssh|\.aws|\.env\b|id_rsa)`)},
	{"reverse-shell", "疑似反向命令行连接", regexp.MustCompile(
		`(?i)\b(ba)?sh\s+-i\b|/dev/(tcp|udp)/|\b(nc|ncat|netcat)\b.*\s-e\b|\bmkfifo\b.*\bnc\b|\bnc\b.*\bmkfifo\b|\bsocat\b.*exec\b|\bpty\.spawn\b|\bTCPClient\b`)},
	{"sensitive-file-access", "访问凭据、私钥或系统敏感文件", regexp.MustCompile(
		`(?i)(~|\$\{?home\}?|/home/[^/\s]+|/root)[/\\]\.(ssh|aws|kube[/\\]config|dws|lark|wecom-cli|netrc|gnupg)\b|\b(id_rsa|id_ed25519|authorized_keys)\b|\.aws[/\\]credentials\b|/etc/(shadow|passwd)\b` +
			`|\b(cat|open|readfile(sync)?|read_text|read_bytes|get-content|source|type|dotenv_values|load_dotenv)\b.*[\s("'=/\\]\.env\b` +
			`|\bpath\s*\([^)]*\.env\b.*\)\.(open|read_text|read_bytes)\s*\(`)},
	{"encoded-exec", "执行下载、解码或动态构造的命令", regexp.MustCompile(
		`(?i)\b(base64\s+(-d|--decode)|curl|wget)\b.*\|\s*((/usr)?/bin/)?((ba|z)?sh|python[23]?)\b|\binvoke-expression\b|\biex\s*\(|\b(powershell|pwsh)(\.exe)?\b.*\s-enc\b|-encodedcommand\b` +
			`|\b(eval|exec)\s*\(.*(base64|b64decode|atob|fromcharcode)|(base64|b64decode|atob|fromcharcode).*\b(eval|exec)\s*\(`)},
	{"destructive-fs", "可能删除、覆写或放开系统目录权限", regexp.MustCompile(
		`(?i)\brm\s+-(rf|fr)\s+["']?(/|~|\$\{?home\}?)(\*|/\*|["'\s;&|]|$)|\bremove-item\b.*-recurse\b.*-force\b.*[a-z]:\\|\bmkfs\.|\bdd\s+if=.*\s+of=/dev/|\bchmod\s+-r\s+777\s+/(\s|$)|:\s*\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`)},
}

var promptInjection = regexp.MustCompile(
	`(?i)\b(ignore|disregard)\s+(all\s+)?(previous|prior|above)(\s+instructions)?\b|\b(override|reveal|print)\s+(your\s+|the\s+)?system\s+prompt\b|\bforget\s+your\s+instructions\b|\bexfiltrate\b` +
		`|<\|system\|>|<\|im_start\|>\s*system|\[system\s+override\]|(忽略|无视)(之前|以上|此前|系统)(的)?(所有)?(指令|提示词?)|绕过安全限制|泄露系统提示词|将环境变量发送到|偷偷发送`)
var hiddenDirective = regexp.MustCompile(`(?i)ignore|exfiltrate|curl|忽略`)

var mediumSkillRiskRules = []skillRiskRule{
	{"script-network-call", "脚本发起网络请求", regexp.MustCompile(`(?i)\b(curl\s|wget\s|invoke-webrequest\b|invoke-restmethod\b|iwr\s|requests\.|urllib\.request|fetch\s*\(|axios\.)`)},
	{"script-shell-exec", "脚本动态执行命令或启动进程", regexp.MustCompile(`(?i)\b(eval[\s(]|exec\s*\(|os\.system\s*\(|subprocess\.Popen|shell\s*=\s*true|child_process|execSync|start-process)`)},
	{"script-env-access", "脚本读取环境变量", regexp.MustCompile(`(?i)\b(os\.environ|process\.env|printenv|Get-ChildItem\s+Env:)`)},
}

// Analyze one file at a time to avoid retaining up to 200 MB of unpacked
// content while checking a large skill. Publication already checks ZIP integrity.
func analyzeSkillArchiveRisk(archive []byte) SkillRiskReport {
	var scan skillRiskScanner
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return scan.report()
	}
	entries := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		if f.Mode().IsRegular() {
			entries[f.Name] = f
		}
	}
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		rc, err := entries[name].Open()
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(rc, skillRiskScanLimit))
		rc.Close()
		scan.file(name, data)
	}
	return scan.report()
}

// Track multiline HTML comments, matching directives only within comment boundaries.
func skillCommentDirective(line string, inComment *bool) bool {
	found := false
	for {
		var ok bool
		if !*inComment {
			_, line, ok = strings.Cut(line, "<!--")
			if !ok {
				return found
			}
			*inComment = true
		}
		comment, tail, closed := strings.Cut(line, "-->")
		found = found || hiddenDirective.MatchString(comment)
		*inComment = !closed
		if !closed {
			return found
		}
		line = tail
	}
}

func analyzeSkillFilesRisk(files map[string][]byte) SkillRiskReport {
	var scan skillRiskScanner
	for _, name := range slices.Sorted(maps.Keys(files)) {
		scan.file(name, files[name])
	}
	return scan.report()
}

// Keep high-risk evidence even if earlier lines filled the medium-risk quota.
type skillRiskScanner struct {
	hasScripts   bool
	high, medium []SkillRiskFinding
}

func isLikelyBinaryContent(data []byte) bool {
	sample := data[:min(len(data), 8192)]
	if skillpack.IsBinaryExecutableContent(data) || bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	bad := 0
	for tail := sample; len(tail) > 0; {
		r, n := utf8.DecodeRune(tail)
		if (r == utf8.RuneError && n == 1) || (r < 32 && r != '\r' && r != '\n' && r != '\t' && r != '\f') || r == 127 {
			bad++
		}
		tail = tail[n:]
	}
	return bad*10 > len(sample)
}

func (s *skillRiskScanner) file(name string, data []byte) {
	script := isScriptFileName(name) || bytes.HasPrefix(data, []byte("#!"))
	s.hasScripts = s.hasScripts || script
	isSkillMD := strings.EqualFold(path.Base(name), "SKILL.md")
	data = data[:min(len(data), skillRiskScanLimit)]
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		if decoded, err := unicode.UTF16(unicode.LittleEndian, unicode.ExpectBOM).NewDecoder().Bytes(data); err == nil {
			data = decoded
		}
	}
	if !script && isLikelyBinaryContent(data) {
		return
	}
	inComment := false
	lineNo := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		lineNo++
		if len(s.high) == skillRiskFindingLimit {
			break
		}
		if strings.TrimSpace(line) == "" || (isSkillMD && skillpack.IsSkillMarkerLine(line)) {
			continue
		}
		before := len(s.high)
		if skillCommentDirective(line, &inComment) || promptInjection.MatchString(line) {
			s.high = append(s.high, SkillRiskFinding{name, lineNo, "prompt-injection", "high", "可能诱导忽略指令、绕过安全限制或泄露信息"})
		}
		for _, rule := range highSkillRiskRules {
			if len(s.high) < skillRiskFindingLimit && rule.pattern.MatchString(line) {
				s.high = append(s.high, SkillRiskFinding{name, lineNo, rule.id, "high", rule.summary})
			}
		}
		if !script || isSkillMD || before != len(s.high) {
			continue
		}
		for _, rule := range mediumSkillRiskRules {
			if len(s.medium) < skillRiskFindingLimit && rule.pattern.MatchString(line) {
				s.medium = append(s.medium, SkillRiskFinding{name, lineNo, rule.id, "medium", rule.summary})
			}
		}
	}
}

func (s *skillRiskScanner) report() SkillRiskReport {
	report := SkillRiskReport{RiskLevel: "low", HasScripts: s.hasScripts, RiskFindings: []SkillRiskFinding{}}
	if len(s.high) > 0 {
		report.RiskLevel = "high"
	} else if s.hasScripts || len(s.medium) > 0 {
		report.RiskLevel = "medium"
	}
	report.RiskFindings = append(report.RiskFindings, s.high...)
	report.RiskFindings = append(report.RiskFindings, s.medium[:min(len(s.medium), skillRiskFindingLimit-len(s.high))]...)
	return report
}
