package management

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/google/uuid"
)

func TestV106WholesaleCostPrivacyBoundary(t *testing.T) {
	for _, cfg := range []struct{ self, hide bool }{{true, false}, {true, true}, {false, false}, {false, true}} {
		t.Run(fmt.Sprintf("self=%t/hide=%t", cfg.self, cfg.hide), func(t *testing.T) {
			e := newA2Env(t)
			dept := e.dept("销售", 0)
			user := e.member("销售员工", "member", dept)
			ch := e.channel("a2", "渠道", "official", 1)
			id := e.usage(user, dept, ch.ID, time.Now(), 10000000)
			e.s.Config.SelfHosted = cfg.self
			e.s.Config.HideTenantWholesaleCost = cfg.hide
			for _, role := range []string{"member", "dept_admin", "ops", "admin", "finance", "platform"} {
				e.exec("UPDATE members SET role=$1 WHERE id=$2", role, user)
				visible := role == "platform" || cfg.self && !cfg.hide && (role == "admin" || role == "finance")
				if e.s.canSeeTenantWholesale(Identity{Role: role}) != visible {
					t.Fatal(role)
				}
				const tenant = "/api/v1/tenant/usage"
				status := 200
				if role == "member" || role == "ops" {
					status = 403
				}
				csv := e.call(user, "GET", tenant+"/export.csv", nil, status, nil).Body.String()
				wantHeaders := 0
				if visible {
					wantHeaders = 2
				}
				if strings.Count(csv, "上游成本") != wantHeaders {
					t.Fatal(role, csv)
				}
				for _, path := range []string{tenant, tenant + "/" + id, "/api/v1/usage/" + id} {
					var obj map[string]any
					raw := e.call(user, "GET", path, nil, 200, &obj).Body.String()
					if path == tenant {
						obj = obj["items"].([]any)[0].(map[string]any)
					}
					if strings.Contains(raw, "margin_micro") || strings.Contains(raw, "wholesale_micro") != visible || visible && obj["wholesale_micro"] != float64(4000000) {
						t.Fatal(role, path, raw)
					}
				}
				contract := e.call(user, "GET", tenant, nil, 200, nil, "Accept", "application/json").Body.String()
				if strings.Contains(contract, "wholesale_micro") || strings.Contains(contract, "margin_micro") {
					t.Fatal(role, contract)
				}
				for _, base := range []string{tenant, "/api/v1/usage"} {
					if base == tenant && role == "member" {
						e.call(user, "GET", base+"/analytics", nil, 403, nil)
						continue
					}
					var a struct {
						Visible *bool `json:"wholesale_visible"`
						Totals  analyticsTotals
						Members json.RawMessage `json:"by_member"`
					}
					raw := e.call(user, "GET", base+"/analytics", nil, 200, &a).Body.String()
					if a.Visible == nil || *a.Visible != visible || a.Totals.Requests != 1 || strings.Contains(string(a.Members), "wholesale_micro") || strings.Contains(string(a.Members), "margin_micro") {
						t.Fatal(role, base, raw)
					}
					if visible {
						if a.Totals.WholesaleMicro != 4000000 || a.Totals.MarginMicro != 6000000 || strings.Count(raw, "wholesale_micro") < 5 {
							t.Fatal(role, base, raw)
						}
					} else if strings.Contains(raw, "wholesale_micro") || strings.Contains(raw, "margin_micro") {
						t.Fatal(role, base, raw)
					}
				}
			}
		})
	}
}

func TestV106SelfHostedWalletPositiveNegativeAndOverDeduction(t *testing.T) {
	e := newA2Env(t)
	ctx := t.Context()
	const path = "/api/v1/tenant/wallet/self-hosted-credit"
	post := func(delta int64, key string, status int) map[string]any {
		t.Helper()
		var result map[string]any
		e.call(e.admin, "POST", path, map[string]int64{"amount_micro": delta}, status, &result, "Idempotency-Key", key)
		return result
	}
	var initial int64
	if err := e.s.DB.QueryRow("SELECT posted FROM wallets WHERE tenant=$1", e.tenant).Scan(&initial); err != nil {
		t.Fatal(err)
	}
	balance := initial + 10000000
	if got := post(10000000, uuid.NewString(), 200); got["balance_micro"] != float64(balance) {
		t.Fatal(got)
	}
	l := e.s.Ledger()
	now := time.Now()
	const held = 3000000
	_, err := l.Reserve(ctx, ledger.Request{Tenant: e.tenant, Member: e.admin, Device: uuid.NewString(), Route: e.s.Config.Model, Month: billingMonth(now, Identity{}.billingLocation()), Price: e.s.Config.Price, Reserved: held}, now, func(*sql.Tx) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	balance -= 2000000
	got := post(-2000000, key, 200)
	if got["balance_micro"] != float64(balance) || got["available_micro"] != float64(balance-held) || got["reference"] == nil || post(-2000000, key, 200)["reference"] != got["reference"] {
		t.Fatal(got)
	}
	check := func() {
		t.Helper()
		var posted, reserved, n int64
		if err := e.s.DB.QueryRow("SELECT posted,reserved FROM wallets WHERE tenant=$1", e.tenant).Scan(&posted, &reserved); err != nil || posted != balance || reserved != held {
			t.Fatal(posted, reserved, err)
		}
		if err := e.s.DB.QueryRow(`SELECT COUNT(*) FROM adjustments a JOIN wallet_entries w ON a.tenant=w.tenant AND a.id=w.source WHERE a.tenant=$1 AND a.correction='manual_adjustment' AND a.reason='扣减企业内部额度池' AND a.amount=-2000000 AND w.amount=a.amount AND w.kind='adjustment'`, e.tenant).Scan(&n); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if incidents, err := l.Reconcile(ctx); err != nil || incidents != 0 {
			t.Fatal(incidents, err)
		}
	}
	check()
	if failed := post(-(balance - held + 1), uuid.NewString(), 409); !strings.Contains(j(failed), "ADJUSTMENT_EXCEEDS_AVAILABLE") {
		t.Fatal(failed)
	}
	check()
}

func TestV106UnifiedOfficeCLIPresets(t *testing.T) {
	e := newA2Env(t)
	for _, tc := range []struct{ preset, slug, name, cmd, pkg, docs, auth string }{
		{"feishu_cli", "feishu-cli", "飞书办公 CLI", "lark-cli", "@larksuite/cli", "https://github.com/larksuite/cli", "lark-cli auth login"},
		{"dingtalk_cli", "dingtalk-cli", "钉钉办公 CLI (dws)", "dws", "dingtalk-workspace-cli", "https://github.com/DingTalk-Real-AI/dingtalk-workspace-cli", "dws auth login"},
		{"wecom_cli", "wecom-cli", "企业微信 CLI (wecom-cli)", "wecom-cli", "@wecom/cli", "https://github.com/WecomTeam/wecom-cli", "wecom-cli auth init"},
	} {
		const path = "/api/v1/tenant/connectors"
		var c connectorView
		e.call(e.admin, "POST", path, connectorInput{Preset: tc.preset}, 201, &c)
		if c.Name != tc.name {
			t.Fatal(c)
		}
		var health connectorView
		e.call(e.admin, "POST", path+"/"+c.ID+"/test", nil, 200, &health)
		for _, v := range []connectorView{c, health} {
			if v.Slug != tc.slug || v.Command != tc.cmd || v.Package != tc.pkg || v.InstallHint != "npm install -g "+tc.pkg || v.AuthCommand != tc.auth || v.DocsURL != tc.docs {
				t.Fatal(v)
			}
		}
	}
	legacy := connectorView{Preset: "feishu_cli", Command: "lark"}
	enrichConnectorView(&legacy)
	if legacy.Command != "lark-cli" || legacy.Package != "@larksuite/cli" {
		t.Fatal(legacy)
	}
}

func TestV106KeHuChenHuiStarterSkill(t *testing.T) {
	for _, mode := range []string{"zh", "bilingual", "en"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("YUE_SEED_SKILLS", mode)
			e := newA2Env(t)
			slug, gate := "ke-hu-chen-hui", "写入办公文档或发送群消息前必须先展示草稿并经员工确认"
			if mode == "en" {
				slug, gate = "customer-morning-brief", "obtain employee confirmation"
			}
			var archive []byte
			var name string
			if err := e.s.DB.QueryRow("SELECT s.name,v.archive FROM skills s JOIN skill_versions v ON v.skill=s.id WHERE s.slug=$1", slug).Scan(&name, &archive); err != nil {
				t.Fatal(err)
			}
			zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
			if err != nil {
				t.Fatal(err)
			}
			body, err := fs.ReadFile(zr, "SKILL.md")
			if err != nil || bytes.Contains(body, []byte("yue_")) {
				t.Fatal(err, string(body))
			}
			for _, word := range []string{".csv", ".xlsx", ".md", "lark-cli", "dws", gate} {
				if !bytes.Contains(body, []byte(word)) {
					t.Fatal(word)
				}
			}
			yaml, err := fs.ReadFile(zr, skillpack.OpenAIYAMLPath)
			if err != nil || bytes.Contains(yaml, []byte("yue_")) {
				t.Fatal(err, string(yaml))
			}
			doc, err := skillpack.ParseOpenAIYAML(yaml)
			if err != nil || doc.Interface.DisplayName != name {
				t.Fatal(doc, err)
			}
		})
	}
}

func TestV106ModelCatalogConsistency(t *testing.T) {
	seen := map[string]ModelCatalogPreset{}
	for _, m := range BuiltinModelCatalog() {
		key := strings.ToLower(strings.TrimSpace(m.Model))
		if _, exists := seen[key]; exists || m.Model == "" || m.DisplayName == "" || m.Protocol == "" || m.Provider == "" || m.InputLimit <= 0 || m.OutputLimit <= 0 || m.OfficialCachedCNY1M > m.OfficialInputCNY1M {
			t.Fatal(m)
		}
		for _, price := range []float64{m.OfficialInputCNY1M, m.OfficialCachedCNY1M, m.OfficialOutputCNY1M} {
			if price < 0 || math.IsInf(price, 0) || math.IsNaN(price) {
				t.Fatal(m)
			}
		}
		seen[key] = m
	}
	for pool, model := range map[string]string{"sub2api-codex-pool": "gpt-5.2-codex", "sub2api-claude-pool": "claude-sonnet-4-5"} {
		a, b := seen[pool], seen[model]
		if a.Model == "" || b.Model == "" {
			t.Fatal(pool, model)
		}
		a.Model, a.DisplayName, a.Provider = b.Model, b.DisplayName, b.Provider
		if a != b {
			t.Fatal(a, b)
		}
	}
	for _, raw := range []string{"", "NaN", "Inf", "-1", "0"} {
		t.Setenv("YUE_FX_CNY_PER_USD", raw)
		if fxCNYPerUSD() != 7.25 {
			t.Fatal(raw)
		}
	}
}
