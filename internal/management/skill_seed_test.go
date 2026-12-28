package management

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestStarterSkillExamplesValidAndClean(t *testing.T) {
	root := filepath.Join("..", "..", "examples", "starter-skills")
	readmeBytes, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("read starter-skills README.md: %v", err)
	}
	readme := string(readmeBytes)
	if len(strings.TrimSpace(readme)) < 400 {
		t.Fatalf("starter-skills README.md looks unexpectedly short (%d bytes)", len(readme))
	}

	type starterExpect struct {
		dir       string
		slug      string
		name      string
		mustTerms []string
	}
	expected := []starterExpect{
		{
			dir:  "meeting-notes",
			slug: "meeting-notes",
			name: "会议纪要助手",
			mustTerms: []string{
				"行动项",
				"负责人",
				"截止日期",
				"待确认",
			},
		},
		{
			dir:  "weekly-report",
			slug: "weekly-report",
			name: "周报汇总助手",
			mustTerms: []string{
				"本周核心产出",
				"关键数据",
				"下周重点计划",
				"风险与需协同",
				"向上汇报版",
				"团队同步版",
			},
		},
		{
			dir:  "contract-review",
			slug: "contract-review",
			name: "合同风险初审",
			mustTerms: []string{
				"付款与开票",
				"交付验收与 SLA",
				"知识产权归属",
				"违约与责任上限",
				"自动续约与退出条款",
				"高风险红线",
				"建议修订条款",
				"缺失条款",
				"不构成正式法律意见",
			},
		},
		{
			dir:  "sheet-reconcile",
			slug: "sheet-reconcile",
			name: "表格对账分析",
			mustTerms: []string{
				"缺失键",
				"重复记录",
				"异常波动",
				"差异明细",
				"下一步排查清单",
			},
		},
		{
			dir:  "customer-morning-brief",
			slug: "ke-hu-chen-hui",
			name: "客户晨会",
			mustTerms: []string{
				".csv",
				".xlsx",
				".md",
				"lark-cli",
				"dws",
				"写入办公文档或发送群消息前必须先展示草稿并经员工确认",
			},
		},
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read starter-skills dir: %v", err)
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, entry.Name())
		}
	}
	wantDirs := make([]string, 0, len(expected))
	for _, item := range expected {
		wantDirs = append(wantDirs, item.dir)
	}
	slices.Sort(dirs)
	slices.Sort(wantDirs)
	if !slices.Equal(dirs, wantDirs) {
		t.Fatalf("examples/starter-skills dirs = %v, want %v", dirs, wantDirs)
	}

	forbiddenPaths := []string{"/home/", "/Users/", `C:\Users\`, "yue_sk_"}
	for _, leak := range forbiddenPaths {
		if strings.Contains(readme, leak) {
			t.Fatalf("examples/starter-skills/README.md contains forbidden string %q", leak)
		}
	}

	tenantID := uuid.NewString()
	for _, tc := range expected {
		t.Run(tc.dir, func(t *testing.T) {
			if !strings.Contains(readme, tc.dir) || !strings.Contains(readme, tc.slug) || !strings.Contains(readme, tc.name) {
				t.Fatalf("README.md missing index reference for dir=%q slug=%q name=%q", tc.dir, tc.slug, tc.name)
			}

			skillDir := filepath.Join(root, tc.dir)
			skillMD, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
			if err != nil {
				t.Fatalf("read SKILL.md: %v", err)
			}
			yamlBytes, err := os.ReadFile(filepath.Join(skillDir, "agents", "openai.yaml"))
			if err != nil {
				t.Fatalf("read agents/openai.yaml: %v", err)
			}

			if bytes.Contains(skillMD, []byte("yue_")) {
				t.Fatalf("%s/SKILL.md must not contain legacy yue_* strings", tc.dir)
			}
			if bytes.Contains(yamlBytes, []byte("yue_")) {
				t.Fatalf("%s/agents/openai.yaml must not contain legacy yue_* strings", tc.dir)
			}
			for _, leak := range forbiddenPaths {
				if strings.Contains(string(skillMD), leak) || strings.Contains(string(yamlBytes), leak) {
					t.Fatalf("%s contains forbidden string %q", tc.dir, leak)
				}
			}

			fm, body, hasFM, err := skillpack.ParseSkillMarkdown(skillMD)
			if err != nil || !hasFM {
				t.Fatalf("ParseSkillMarkdown failed: hasFM=%v err=%v", hasFM, err)
			}
			if fm.Name != tc.slug {
				t.Fatalf("frontmatter name = %q, want %q", fm.Name, tc.slug)
			}
			if strings.TrimSpace(fm.Description) == "" || strings.TrimSpace(body) == "" {
				t.Fatalf("frontmatter description or body is empty")
			}

			for _, term := range tc.mustTerms {
				if !strings.Contains(string(skillMD), term) {
					t.Fatalf("%s/SKILL.md missing required content %q", tc.dir, term)
				}
			}

			doc, err := skillpack.ParseOpenAIYAML(yamlBytes)
			if err != nil {
				t.Fatalf("ParseOpenAIYAML failed: %v", err)
			}
			if doc.Interface.DisplayName != tc.name {
				t.Fatalf("openai.yaml display_name = %q, want %q", doc.Interface.DisplayName, tc.name)
			}
			if doc.Interface.ShortDescription == "" || doc.Interface.DefaultPrompt == "" {
				t.Fatalf("openai.yaml missing short_description or default_prompt: %+v", doc)
			}
			if !doc.Policy.AllowImplicitInvocation {
				t.Fatalf("openai.yaml allow_implicit_invocation = false, want true")
			}

			manifest, archive, err := skillpack.BuildPackage(skillpack.BuildParams{
				Tenant:     tenantID,
				SkillID:    uuid.NewString(),
				Slug:       tc.slug,
				Name:       doc.Interface.DisplayName,
				Summary:    doc.Interface.ShortDescription,
				Version:    "1.0.0",
				Body:       string(skillMD),
				ExtraFiles: map[string][]byte{skillpack.OpenAIYAMLPath: yamlBytes},
			})
			if err != nil {
				t.Fatalf("skillpack.BuildPackage failed: %v", err)
			}

			if err := inspectSkillForPublication(t.Context(), manifest, archive); err != nil {
				t.Fatalf("Gitleaks/publication scan failed for %s: %v", tc.dir, err)
			}
			risk := analyzeSkillArchiveRisk(archive)
			if risk.RiskLevel != "low" || risk.HasScripts || len(risk.RiskFindings) != 0 {
				t.Fatalf("unexpected risk report for %s: %+v", tc.dir, risk)
			}
		})
	}
}

func TestSeedSkillsZHSQLiteSignedAndVerified(t *testing.T) {
	modes := []struct {
		mode       string
		wantSkills map[string]string
	}{
		{
			mode: "zh",
			wantSkills: map[string]string{
				"meeting-notes":   "会议纪要助手",
				"weekly-report":   "周报汇总助手",
				"contract-review": "合同风险初审",
				"sheet-reconcile": "表格对账分析",
				"ke-hu-chen-hui":  "客户晨会",
			},
		},
		{
			mode: "bilingual",
			wantSkills: map[string]string{
				"meeting-notes":   "会议纪要助手 / Meeting Notes",
				"weekly-report":   "周报汇总助手 / Weekly Report",
				"contract-review": "合同风险初审 / Contract Risk Review",
				"sheet-reconcile": "表格对账分析 / Sheet Reconcile",
				"ke-hu-chen-hui":  "客户晨会 / Customer Morning Brief",
			},
		},
		{
			mode: "en",
			wantSkills: map[string]string{
				"meeting-notes":          "Meeting Notes",
				"weekly-report":          "Weekly Report",
				"contract-review":        "Contract Risk Review",
				"sheet-reconcile":        "Sheet Reconcile",
				"customer-morning-brief": "Customer Morning Brief",
			},
		},
		{
			mode: "",
			wantSkills: map[string]string{
				protocol.DocumentDigestSkillSlug: "资料摘要助手",
				protocol.MeetingSkillSlug:        "会议纪要助手",
			},
		},
	}

	for _, tc := range modes {
		name := tc.mode
		if name == "" {
			name = "default"
		}
		t.Run("mode_"+name, func(t *testing.T) {
			t.Setenv("YUE_SEED_SKILLS", tc.mode)
			s := openTestServer(t, Config{
				Mode:       "all",
				Demo:       true,
				PublicURL:  "http://127.0.0.1:8780",
				GatewayURL: "http://127.0.0.1:8780",
				DataDir:    t.TempDir(),
			})
			if err := s.Bootstrap("星辰科技", "管理员", protocol.Token(), 100_000_000); err != nil {
				t.Fatalf("Bootstrap: %v", err)
			}

			var tenantID string
			if err := s.DB.QueryRow("SELECT id FROM tenants LIMIT 1").Scan(&tenantID); err != nil {
				t.Fatalf("select tenant: %v", err)
			}

			rows, err := s.DB.Query(`
				SELECT s.slug, s.name, v.state, v.manifest, v.archive, v.signature, v.guide_json
				FROM skills s
				JOIN skill_versions v ON v.skill = s.id
				WHERE s.tenant = $1
			`, tenantID)
			if err != nil {
				t.Fatalf("query seeded skills: %v", err)
			}
			defer rows.Close()

			seen := map[string]string{}
			for rows.Next() {
				var slug, displayName, state, guideJSON string
				var manifest, archive, signature []byte
				if err := rows.Scan(&slug, &displayName, &state, &manifest, &archive, &signature, &guideJSON); err != nil {
					t.Fatalf("scan skill row: %v", err)
				}
				seen[slug] = displayName

				if state != "published" {
					t.Fatalf("skill %s state = %q, want published", slug, state)
				}
				if strings.TrimSpace(guideJSON) == "" {
					t.Fatalf("skill %s missing guide_json", slug)
				}

				// Verify Ed25519 signature and archive integrity against active server signing key.
				verified, err := skillpack.Verify(manifest, signature, archive, s.signer.PublicKey(), tenantID)
				if err != nil {
					t.Fatalf("skill %s Ed25519 verify failed: %v", slug, err)
				}
				if verified.Slug != slug || verified.Name != displayName {
					t.Fatalf("verified manifest mismatch: got (%q,%q), want (%q,%q)", verified.Slug, verified.Name, slug, displayName)
				}

				// Verify Gitleaks scan and risk level.
				if err := inspectSkillForPublication(t.Context(), manifest, archive); err != nil {
					t.Fatalf("skill %s failed Gitleaks scan: %v", slug, err)
				}
				risk := analyzeSkillArchiveRisk(archive)
				if risk.RiskLevel != "low" || risk.HasScripts || len(risk.RiskFindings) != 0 {
					t.Fatalf("skill %s unexpected risk report: %+v", slug, risk)
				}

				// Inspect SKILL.md and agents/openai.yaml inside the signed archive.
				zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
				if err != nil {
					t.Fatalf("open archive %s: %v", slug, err)
				}
				mdBytes, err := fs.ReadFile(zr, "SKILL.md")
				if err != nil {
					t.Fatalf("read SKILL.md for %s: %v", slug, err)
				}
				if bytes.Contains(mdBytes, []byte("yue_")) {
					t.Fatalf("seeded SKILL.md for %s contains legacy yue_* text", slug)
				}
				wantMarker := "<!-- yue:skill=" + slug + "@1.0.0 -->"
				if !strings.Contains(string(mdBytes), wantMarker) {
					t.Fatalf("seeded SKILL.md for %s missing ROI marker %q", slug, wantMarker)
				}

				yamlBytes, err := fs.ReadFile(zr, skillpack.OpenAIYAMLPath)
				if err != nil {
					t.Fatalf("read agents/openai.yaml for %s: %v", slug, err)
				}
				doc, err := skillpack.ParseOpenAIYAML(yamlBytes)
				if err != nil {
					t.Fatalf("ParseOpenAIYAML for %s: %v", slug, err)
				}
				if doc.Interface.DisplayName != displayName || doc.Interface.ShortDescription == "" || doc.Interface.DefaultPrompt == "" || !doc.Policy.AllowImplicitInvocation {
					t.Fatalf("invalid openai.yaml for %s: %+v", slug, doc)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("iterate seeded skills: %v", err)
			}

			if len(seen) != len(tc.wantSkills) {
				t.Fatalf("mode=%q seeded %d skills (%v), want %d (%v)", tc.mode, len(seen), seen, len(tc.wantSkills), tc.wantSkills)
			}
			for slug, wantName := range tc.wantSkills {
				if gotName, ok := seen[slug]; !ok || gotName != wantName {
					t.Fatalf("mode=%q skill %q = %q (ok=%v), want %q", tc.mode, slug, gotName, ok, wantName)
				}
			}
		})
	}
}
