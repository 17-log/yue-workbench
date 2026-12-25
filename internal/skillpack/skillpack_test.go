package skillpack

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestApprovedBundle(t *testing.T) {
	tenant, id := uuid.NewString(), uuid.NewString()
	m, z, err := Build(tenant, id, "yue-example", "示例技能", "测试说明", "1.0.0", "---\nname: yue-example\ndescription: test fixture\n---\n\n# example\n")
	if err != nil {
		t.Fatal(err)
	}
	key, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := Sign(context.Background(), m, protocol.LocalSigner(private))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := Verify(m, sign, z, key, tenant)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = Extract(manifest, z, root); err != nil {
		t.Fatal(err)
	}
	if err = root.WriteFile("SKILL.md", []byte("employee edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = CheckTree(manifest, root); err == nil {
		t.Fatal("local edits overlooked")
	}
	bad := bytes.Clone(z)
	bad[10] ^= 1
	if _, err = Verify(m, sign, bad, key, tenant); err == nil {
		t.Fatal("corrupt archive accepted")
	}
	if _, err = Verify(m, sign, z, key, uuid.NewString()); err == nil {
		t.Fatal("cross-tenant archive accepted")
	}
	if _, err = Verify(bytes.Replace(m, []byte("1.0.0"), []byte("1.0.1"), 1), sign, z, key, tenant); err == nil {
		t.Fatal("tampered manifest accepted")
	}
}

func TestArchiveNamesFailBeforeExtraction(t *testing.T) {
	for _, test := range []struct {
		name  string
		files []string
	}{
		{"traversal", []string{"../outside.md"}},
		{"case collision", []string{"ASSETS/a.md", "Assets/b.md"}},
		{"reserved", []string{"CON.md"}},
		{"drive", []string{"C:/outside.md"}},
		{"unicode collision", []string{"é.md", "e\u0301.md"}},
		{"script", []string{"scripts/hook.sh"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, _, err := Build(uuid.NewString(), uuid.NewString(), "yue-example", "示例技能", "测试说明", "1.0.0", "---\nname: yue-example\ndescription: test fixture\n---\n\n# example\n")
			if err != nil {
				t.Fatal(err)
			}
			var m Manifest
			if err = json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			var a bytes.Buffer
			writer := zip.NewWriter(&a)
			skill := "---\nname: yue-example\ndescription: test fixture\n---\n\n# example\n"
			content, err := writer.Create("SKILL.md")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = content.Write([]byte(skill)); err != nil {
				t.Fatal(err)
			}
			for _, p := range test.files {
				fixture := []byte("fixture")
				f, err := writer.Create(p)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.Write(fixture); err != nil {
					t.Fatal(err)
				}
				m.Files = append(m.Files, File{p, "file", int64(len(fixture)), protocol.SHA(fixture)})
				m.Unpacked += int64(len(fixture))
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			m.Size = int64(a.Len())
			m.Digest = protocol.SHA(a.Bytes())
			raw, err = json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = Inspect(raw, a.Bytes()); err == nil {
				t.Fatal("insecure archive accepted")
			}
		})
	}
}

func TestGenerateSlugChineseAndMixed(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"客户晨会", "ke-hu-chen-hui"},
		{"会议纪要助手", "hui-yi-ji-yao-zhu-shou"},
		{"Customer Morning Brief", "customer-morning-brief"},
		{"客户 CRM 日报 v2", "ke-hu-crm-ri-bao-v2"},
	}
	for _, tc := range cases {
		got := GenerateSlug(tc.title)
		if got != tc.want {
			t.Errorf("GenerateSlug(%q) = %q, want %q", tc.title, got, tc.want)
		}
		if !IsValidSlug(got) {
			t.Errorf("GenerateSlug(%q) = %q is not a valid slug", tc.title, got)
		}
	}

	// Deterministic and collision-safe fallback for rare/non-ASCII titles.
	rare1 := GenerateSlug("饕餮⚡测试")
	rare2 := GenerateSlug("饕餮⚡测试")
	rare3 := GenerateSlug("貔貅⚡测试")
	if rare1 != rare2 {
		t.Fatalf("GenerateSlug not deterministic: %q != %q", rare1, rare2)
	}
	if rare1 == rare3 {
		t.Fatalf("distinct unmapped titles collided: %q", rare1)
	}
	if !IsValidSlug(rare1) || !IsValidSlug(rare3) {
		t.Fatalf("invalid fallback slug: %q, %q", rare1, rare3)
	}
	emptySlug := GenerateSlug("   ")
	if !IsValidSlug(emptySlug) || !strings.HasPrefix(emptySlug, "skill-") {
		t.Fatalf("unexpected empty fallback slug: %q", emptySlug)
	}
	// Very long title stays <= 64 bytes and valid.
	longSlug := GenerateSlug(strings.Repeat("客户晨会周报汇总分析", 8))
	if len(longSlug) > 64 || !IsValidSlug(longSlug) {
		t.Fatalf("long slug invalid (len=%d): %q", len(longSlug), longSlug)
	}
}

func TestOpenAIYAMLBuildAndParse(t *testing.T) {
	raw := BuildOpenAIYAML(
		"客户晨会",
		"读取跟进表，整理今日优先联系客户并输出晨会简报",
		"",
		[]string{"feishu-crm", "cli:gh", "connector:feishu-crm"},
	)
	text := string(raw)
	if !strings.Contains(text, "display_name: 客户晨会") && !strings.Contains(text, `display_name: "客户晨会"`) {
		t.Fatalf("expected unescaped UTF-8 Chinese display_name, got:\n%s", text)
	}
	if !strings.Contains(text, "allow_implicit_invocation: true") {
		t.Fatalf("expected allow_implicit_invocation: true, got:\n%s", text)
	}
	doc, err := ParseOpenAIYAML(raw)
	if err != nil {
		t.Fatalf("ParseOpenAIYAML failed: %v", err)
	}
	if doc.Interface.DisplayName != "客户晨会" {
		t.Fatalf("display_name=%q", doc.Interface.DisplayName)
	}
	if !strings.Contains(doc.Interface.DefaultPrompt, "客户晨会") {
		t.Fatalf("default_prompt missing display_name: %q", doc.Interface.DefaultPrompt)
	}
	if !doc.Policy.AllowImplicitInvocation {
		t.Fatalf("expected allow_implicit_invocation=true")
	}
	if doc.Dependencies == nil || len(doc.Dependencies.Tools) != 2 {
		t.Fatalf("expected 2 deduplicated tool deps, got %+v", doc.Dependencies)
	}
	if doc.Dependencies.Tools[0].Type != "connector" || doc.Dependencies.Tools[0].Value != "feishu-crm" {
		t.Fatalf("unexpected first tool dep: %+v", doc.Dependencies.Tools[0])
	}
	if doc.Dependencies.Tools[1].Type != "cli" || doc.Dependencies.Tools[1].Value != "gh" {
		t.Fatalf("unexpected second tool dep: %+v", doc.Dependencies.Tools[1])
	}
}

func TestCleanSkillMarkdownStripsYueMetadataAndPreservesChinese(t *testing.T) {
	legacy := []byte("\ufeff---\nname: 客户晨会\ndescription: 整理今日优先联系客户\nmetadata:\n  yue_example: old\n  yue_sample_input: old\n  yue_output: old\n  yue_troubleshoot: old\n  author: xiaozhou\n---\n\n# 客户晨会\n\n步骤一：读取跟进表。\n")
	slug := GenerateSlug("客户晨会")
	normMD, displayName, summary, err := NormalizeSkillMarkdown(legacy, slug, "", "")
	if err != nil {
		t.Fatalf("NormalizeSkillMarkdown: %v", err)
	}
	if displayName != "客户晨会" {
		t.Fatalf("displayName=%q, want 客户晨会", displayName)
	}
	if summary != "整理今日优先联系客户" {
		t.Fatalf("summary=%q", summary)
	}
	if strings.Contains(normMD, "yue_example") || strings.Contains(normMD, "yue_sample_input") {
		t.Fatalf("legacy yue_* metadata leaked into SKILL.md:\n%s", normMD)
	}
	if !strings.Contains(normMD, "name: ke-hu-chen-hui") {
		t.Fatalf("expected ascii slug in frontmatter:\n%s", normMD)
	}
	if !strings.Contains(normMD, "客户晨会：整理今日优先联系客户") {
		t.Fatalf("expected display_name + summary in description:\n%s", normMD)
	}
	if !strings.Contains(normMD, "author: xiaozhou") {
		t.Fatalf("non-yue metadata unexpectedly dropped:\n%s", normMD)
	}
	if err := validateMarkdown(slug, []byte(normMD)); err != nil {
		t.Fatalf("normalized SKILL.md failed validateMarkdown: %v", err)
	}

	// GuideMarkdown also emits zero metadata.yue_* fields.
	gm, err := GuideMarkdown("ke-hu-chen-hui", "客户晨会：每日简报", "# 客户晨会\n\n内容", Guide{
		Example: "ex", SampleInput: "in", Output: "out", Troubleshoot: "ts",
	})
	if err != nil {
		t.Fatalf("GuideMarkdown: %v", err)
	}
	if strings.Contains(gm, "yue_") || strings.Contains(gm, "metadata:") {
		t.Fatalf("GuideMarkdown should not inject metadata.yue_*:\n%s", gm)
	}
}

func TestMultiClientAndFutureCodexVersionsCompatible(t *testing.T) {
	tenant, id := uuid.NewString(), uuid.NewString()
	md, err := BuildSkillMarkdown("ke-hu-chen-hui", "客户晨会", "输出今日客户晨会简报", "# 客户晨会\n\n按优先级整理。")
	if err != nil {
		t.Fatal(err)
	}
	raw, archive, err := BuildPackage(BuildParams{
		Tenant:        tenant,
		SkillID:       id,
		Slug:          "ke-hu-chen-hui",
		Name:          "客户晨会",
		Summary:       "输出今日客户晨会简报",
		Version:       "1.0.0",
		Body:          md,
		ExtraFiles:    map[string][]byte{OpenAIYAMLPath: BuildOpenAIYAML("客户晨会", "输出今日客户晨会简报", "", nil)},
		TargetClients: []string{"codex", "claude_code", "opencode", "qwen_code", "cursor", "gemini_cli"},
	})
	if err != nil {
		t.Fatalf("BuildPackage failed: %v", err)
	}
	m, err := Inspect(raw, archive)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if len(m.Targets) != 6 {
		t.Fatalf("expected 6 multi-client targets, got %+v", m.Targets)
	}

	// Future Codex version (e.g. 0.250.0, 2.0.0) and non-codex target alone must pass.
	m.Targets = []Target{{Adapter: protocol.Adapter, Range: "0.250.0"}, {Adapter: "cursor", Range: ">=0.40.0 <5.0.0"}}
	updated, _ := json.Marshal(m)
	if _, err := ParseManifest(updated); err != nil {
		t.Fatalf("future Codex / Cursor target rejected: %v", err)
	}

	// Unknown adapter or inverted range still fails.
	m.Targets = []Target{{Adapter: "unknown-host", Range: "1.0.0"}}
	badAdapter, _ := json.Marshal(m)
	if _, err := ParseManifest(badAdapter); err == nil {
		t.Fatal("unknown adapter should fail")
	}
	m.Targets = []Target{{Adapter: protocol.Adapter, Range: ">=2.0.0 <1.0.0"}}
	badRange, _ := json.Marshal(m)
	if _, err := ParseManifest(badRange); err == nil {
		t.Fatal("inverted range should fail")
	}
}

func TestBinaryMagicByteRejectionEvenWithAllowScripts(t *testing.T) {
	elf := []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}
	macho := []byte{0xcf, 0xfa, 0xed, 0xfe, 0, 0, 0, 0}
	pe := make([]byte, 128)
	pe[0], pe[1] = 'M', 'Z'
	binary.LittleEndian.PutUint32(pe[60:64], 0x40)
	copy(pe[0x40:], []byte{'P', 'E', 0, 0})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"elf-disguised-as-py", elf},
		{"macho-disguised-as-sh", macho},
		{"pe-disguised-as-txt", pe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !IsBinaryExecutableContent(tc.data) {
				t.Fatalf("IsBinaryExecutableContent(%s) = false", tc.name)
			}
			_, _, err := BuildWithExtraFiles(
				uuid.NewString(), uuid.NewString(),
				"safe-slug", "测试", "说明", "1.0.0",
				"---\nname: safe-slug\ndescription: desc\n---\n\n# body\n",
				map[string][]byte{"scripts/helper.py": tc.data},
				InspectOptions{AllowScripts: true},
			)
			if err == nil {
				t.Fatalf("disguised %s binary was accepted", tc.name)
			}
		})
	}

	// Normal text starting with MZ must NOT trigger false positive.
	if IsBinaryExecutableContent([]byte("MZ is just normal markdown text without PE header")) {
		t.Fatal("false positive PE detection on normal text")
	}
}
