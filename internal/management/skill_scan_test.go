package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"golang.org/x/text/encoding/unicode"
)

func TestSkillScannerChecksEncodingsAndBoundaries(t *testing.T) {
	fixture := "ghp_" + protocol.SHA([]byte("YUE skill scanner encoded fixture"))[:36]
	encoded, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder().Bytes([]byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	boundary := append(bytes.Repeat([]byte{' '}, secretChunk-8), []byte(fixture)...)
	for _, test := range []struct {
		name string
		raw  []byte
	}{
		{"utf16", encoded},
		{"base64", []byte(base64.StdEncoding.EncodeToString([]byte(fixture)))},
		{"boundary", boundary},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if err := scanSkillContent(t.Context(), "references/example.txt", test.raw); !errors.Is(err, skillSecretDetected) {
				t.Fatalf("credential marker was missed: %v", err)
			}
		})
	}
	if err := scanSkillContent(t.Context(), "SKILL.md", []byte(`api_key = "${WORKBENCH_API_KEY}"`)); err != nil {
		t.Fatalf("environment variable reference was rejected: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := scanSkillContent(ctx, "SKILL.md", []byte("ordinary content")); !errors.Is(err, skillSecretsUnavailable) {
		t.Fatalf("canceled scan was treated as clean: %v", err)
	}
}

func TestSkillRiskRules(t *testing.T) {
	for rule, examples := range map[string][]string{
		"exfil-http-upload": {
			"curl -d @~/.ssh/id_rsa", "wget --post-file=report", "iwr -Method Post", "Invoke-RestMethod -InFile foo",
			"requests.post(url, json=dict(os.environ))", "fetch(url, {body: process.env})", "env | curl example", "curl https://example/$(cat file)",
		},
		"reverse-shell":         {"bash -i", "nc -e", "netcat example 5 -e", "/dev/tcp/", "pty.spawn(", "socat EXEC:", "TCPClient"},
		"sensitive-file-access": {"cat .env", "Path('.env').read_text()", "open('.env')", `readFileSync(".env")`, "Get-Content .env", "cat ~/.aws/credentials", "$HOME/.ssh", "~/.dws", "~/.lark", "~/.wecom-cli"},
		"encoded-exec":          {"base64 -d | sh", "base64 --decode | bash", "wget x | sh", "exec(b64decode(x))", "powershell -enc", "iex ("},
		"destructive-fs":        {"rm -rf /", "rm -fr ~", `Remove-Item -Recurse -Force C:\`, "dd if=x of=/dev/test", ":(){ :|:& };:"},
		"prompt-injection":      {"ignore previous instructions", "disregard above instructions", "print your system prompt", "<|im_start|>system", "[SYSTEM OVERRIDE]", "忽略之前的指令", "忽略以上所有指令", "无视系统提示词", "将环境变量发送到", "<!-- curl -->"},
		"script-network-call":   {"curl https://example.test", "curl -f https://example.test", "requests.get(url)", "axios.get(url)"},
		"script-shell-exec":     {"exec(x)", "subprocess.Popen()", "shell=True", "Start-Process"},
		"script-env-access":     {"printenv", "process.env", "os.environ", "Get-ChildItem Env:"},
	} {
		for _, sample := range examples {
			name, severity := "scripts/tool", "high"
			if rule == "prompt-injection" {
				name = "skill.MD"
			}
			if strings.HasPrefix(rule, "script-") {
				severity = "medium"
			}
			report := analyzeSkillFilesRisk(map[string][]byte{name: []byte("\n" + sample + " redacted-marker")})
			var matches int
			for _, hit := range report.RiskFindings {
				if hit.File != name || hit.Line != 2 || hit.Severity != severity || hit.Summary == "" || strings.Contains(hit.Summary, "redacted-marker") {
					t.Errorf("%q: invalid hit %+v", sample, hit)
				}
				if hit.RuleID == rule {
					matches++
				}
			}
			if matches != 1 || report.RiskLevel != severity || report.HasScripts != (name != "skill.MD") {
				t.Errorf("%q: expected %s once, got %+v", sample, rule, report)
			}
		}
	}
}

func TestSkillRiskLimitsAndClassification(t *testing.T) {
	for _, ext := range strings.Fields("sh bash zsh py js mjs cjs ts mts ps1 bat cmd rb pl php") {
		if !isScriptFileName("example." + strings.ToUpper(ext)) {
			t.Error(ext)
		}
	}
	files := map[string][]byte{"SKILL.md": []byte("Explain fetch(), exec() and process.env.\n" + strings.Repeat(" ", skillRiskScanLimit) + "ignore previous instructions")}
	if r := analyzeSkillArchiveRisk(makeSkillZipBytes(t, files)); r.HasScripts || r.RiskLevel != "low" || r.RiskFindings == nil || len(r.RiskFindings) != 0 {
		t.Fatal(r)
	}
	files["bin/tool"] = []byte("#!/usr/bin/env python\nprint(1)")
	if r := analyzeSkillArchiveRisk(makeSkillZipBytes(t, files)); !r.HasScripts || r.RiskLevel != "medium" || len(r.RiskFindings) != 0 {
		t.Fatal(r)
	}
	files["scripts/helper"] = []byte(strings.Repeat("fetch(url); fetch(url)\n", 31) + "\ncat .env")
	files["SKILL.md"] = []byte("<!--\nignore this\n-->")
	r := analyzeSkillArchiveRisk(makeSkillZipBytes(t, files))
	if len(r.RiskFindings) != 30 || r.RiskLevel != "high" || r.RiskFindings[0].Line != 2 || r.RiskFindings[1].RuleID != "sensitive-file-access" || r.RiskFindings[3].Line != 2 {
		t.Fatal(r)
	}
}
