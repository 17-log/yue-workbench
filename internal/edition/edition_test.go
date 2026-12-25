package edition

import "testing"

func TestParseKindAndForKind(t *testing.T) {
	cases := []struct {
		in   string
		want Kind
		ok   bool
	}{
		{"community", Community, true},
		{"OSS", Community, true},
		{"self-hosted", Community, true},
		{"selfhosted", Community, true},
		{"enterprise", Enterprise, true},
		{"ENT", Enterprise, true},
		{"", "", false},
		{"unknown", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseKind(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("ParseKind(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	comm := ForKind(Community)
	if comm.Edition != Community || !comm.SingleTenant || !comm.DynamicChannelsPrimary ||
		comm.BillingModeDefault != "metering_only" || comm.RequireDurablePG ||
		comm.RequireExternalSigning || comm.EnablePlatformAPI || comm.EnableStrictRollout ||
		comm.SeparatedOperators || comm.SeedDemoSkills || comm.DefaultWebhookProvider != "generic" ||
		comm.DefaultBrandName != "YUE AI Workbench" {
		t.Fatalf("unexpected Community capabilities: %+v", comm)
	}

	ent := ForKind(Enterprise)
	if ent.Edition != Enterprise || ent.SingleTenant || !ent.DynamicChannelsPrimary ||
		ent.BillingModeDefault != "prepaid_ledger" || !ent.RequireDurablePG ||
		!ent.RequireExternalSigning || !ent.EnablePlatformAPI || !ent.EnableStrictRollout ||
		!ent.SeparatedOperators || !ent.SeedDemoSkills || ent.DefaultWebhookProvider != "dingtalk" {
		t.Fatalf("unexpected Enterprise capabilities: %+v", ent)
	}
}

func TestResolvePriorityAndEnvOverrides(t *testing.T) {
	t.Setenv("YUE_EDITION", "")
	t.Setenv("YUE_CURRENCY", "USD")
	t.Setenv("YUE_BRAND_NAME", "Acme AI")

	// Default build (without -tags enterprise) defaults to Community.
	gotDefault := Resolve("", false)
	if gotDefault.Edition != DefaultKind() || gotDefault.DefaultCurrency != "USD" || gotDefault.DefaultBrandName != "Acme AI" {
		t.Fatalf("Resolve default mismatch: %+v", gotDefault)
	}

	// Explicit flag overrides env and legacySelfHosted.
	t.Setenv("YUE_EDITION", "community")
	gotEnt := Resolve("enterprise", true)
	if gotEnt.Edition != Enterprise || !gotEnt.EnablePlatformAPI {
		t.Fatalf("explicit flag should select Enterprise, got %+v", gotEnt)
	}

	// Legacy -self-hosted overrides YUE_EDITION=enterprise when flag is empty.
	t.Setenv("YUE_EDITION", "enterprise")
	gotLegacy := Resolve("", true)
	if gotLegacy.Edition != Community || gotLegacy.EnablePlatformAPI {
		t.Fatalf("legacySelfHosted should select Community, got %+v", gotLegacy)
	}

	// Env applies when neither flag nor legacySelfHosted is set.
	gotEnv := Resolve("", false)
	if gotEnv.Edition != Enterprise {
		t.Fatalf("YUE_EDITION=enterprise should select Enterprise, got %+v", gotEnv)
	}
}

func TestResolveForConfigBackwardCompat(t *testing.T) {
	// Empty Config{} (direct test construction) defaults to Enterprise to keep legacy tests green.
	if c := ResolveForConfig("", Capabilities{}, false); c.Edition != Enterprise || !c.EnablePlatformAPI {
		t.Fatalf("expected Enterprise default for empty Config{}, got %+v", c)
	}
	// SelfHosted: true maps to Community.
	if c := ResolveForConfig("", Capabilities{}, true); c.Edition != Community || c.EnablePlatformAPI {
		t.Fatalf("expected Community for SelfHosted:true, got %+v", c)
	}
	// Explicit Edition overrides SelfHosted.
	if c := ResolveForConfig("enterprise", Capabilities{}, true); c.Edition != Enterprise {
		t.Fatalf("expected explicit Enterprise, got %+v", c)
	}
	// Explicit Caps struct is preserved and normalized.
	custom := Capabilities{Edition: Community, SingleTenant: true, EnablePlatformAPI: true}
	if c := ResolveForConfig("", custom, false); !c.EnablePlatformAPI || c.DefaultBrandName == "" {
		t.Fatalf("expected custom Caps preserved and normalized, got %+v", c)
	}
}

func TestNormalizeHelpers(t *testing.T) {
	if got := NormalizeBillingMode("metering_only", "prepaid_ledger"); got != "metering_only" {
		t.Fatalf("unexpected billing mode: %q", got)
	}
	if got := NormalizeBillingMode("prepaid", "metering_only"); got != "prepaid_ledger" {
		t.Fatalf("unexpected billing mode: %q", got)
	}
	if got := NormalizeBillingMode("", "metering_only"); got != "metering_only" {
		t.Fatalf("unexpected billing mode fallback: %q", got)
	}
	if got := NormalizeCurrency("usd", "CNY"); got != "USD" {
		t.Fatalf("unexpected currency: %q", got)
	}
	if got := NormalizeCurrency("rmb", "USD"); got != "CNY" {
		t.Fatalf("unexpected currency: %q", got)
	}
	if got := NormalizeCurrency("EUR", "CNY"); got != "CNY" {
		t.Fatalf("unexpected currency fallback: %q", got)
	}
}
