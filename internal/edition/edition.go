package edition

import (
	"os"
	"strings"
)

// Kind identifies the product distribution profile.
type Kind string

const (
	Community  Kind = "community"
	Enterprise Kind = "enterprise"
)

// Capabilities describes the feature and default-policy contract for an edition.
// Community Edition prioritizes zero-friction self-hosting with user-configured
// model sources; Enterprise Edition enables multi-tenant governance, external
// signing, durable PostgreSQL billing, and separated operator roles.
type Capabilities struct {
	Edition                Kind   `json:"edition"`
	SingleTenant           bool   `json:"single_tenant"`
	DynamicChannelsPrimary bool   `json:"dynamic_channels_primary"`
	BillingModeDefault     string `json:"billing_mode_default"`
	RequireDurablePG       bool   `json:"require_durable_pg"`
	RequireExternalSigning bool   `json:"require_external_signing"`
	EnablePlatformAPI      bool   `json:"enable_platform_api"`
	EnableStrictRollout    bool   `json:"enable_strict_rollout"`
	SeparatedOperators     bool   `json:"separated_operators"`
	SeedDemoSkills         bool   `json:"seed_demo_skills"`
	DefaultWebhookProvider string `json:"default_webhook_provider"`
	DefaultCurrency        string `json:"default_currency"`
	DefaultBrandName       string `json:"default_brand_name"`
}

// ParseKind normalizes an edition string into a canonical Kind.
func ParseKind(raw string) (Kind, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "community", "oss", "self-hosted", "selfhosted":
		return Community, true
	case "enterprise", "ent":
		return Enterprise, true
	default:
		return "", false
	}
}

// ForKind returns the default capability profile for the given edition Kind.
func ForKind(kind Kind) Capabilities {
	if kind == Enterprise {
		return Capabilities{
			Edition:                Enterprise,
			SingleTenant:           false,
			DynamicChannelsPrimary: true,
			BillingModeDefault:     "prepaid_ledger",
			RequireDurablePG:       true,
			RequireExternalSigning: true,
			EnablePlatformAPI:      true,
			EnableStrictRollout:    true,
			SeparatedOperators:     true,
			SeedDemoSkills:         true,
			DefaultWebhookProvider: "dingtalk",
			DefaultCurrency:        "CNY",
			DefaultBrandName:       "YUE AI Workbench",
		}
	}
	return Capabilities{
		Edition:                Community,
		SingleTenant:           true,
		DynamicChannelsPrimary: true,
		BillingModeDefault:     "metering_only",
		RequireDurablePG:       false,
		RequireExternalSigning: false,
		EnablePlatformAPI:      false,
		EnableStrictRollout:    false,
		SeparatedOperators:     false,
		SeedDemoSkills:         false,
		DefaultWebhookProvider: "generic",
		DefaultCurrency:        "CNY",
		DefaultBrandName:       "YUE AI Workbench",
	}
}

// Resolve determines the active edition capabilities for CLI/server startup.
// Priority: explicit flag > legacy -self-hosted > YUE_EDITION env > compile-time DefaultKind().
func Resolve(flagVal string, legacySelfHosted bool) Capabilities {
	if kind, ok := ParseKind(flagVal); ok {
		return applyEnvDefaults(ForKind(kind))
	}
	if legacySelfHosted {
		return applyEnvDefaults(ForKind(Community))
	}
	if kind, ok := ParseKind(os.Getenv("YUE_EDITION")); ok {
		return applyEnvDefaults(ForKind(kind))
	}
	return applyEnvDefaults(ForKind(DefaultKind()))
}

// ResolveForConfig resolves capabilities for management.Open(Config{}).
// When neither Edition, Caps.Edition, nor SelfHosted is set (e.g. legacy
// management unit tests constructing Config{} directly), it defaults to
// Enterprise so existing enterprise test suites remain backward compatible.
func ResolveForConfig(editionFlag string, existing Capabilities, legacySelfHosted bool) Capabilities {
	if existing.Edition != "" {
		return normalizeCaps(existing)
	}
	if kind, ok := ParseKind(editionFlag); ok {
		return ForKind(kind)
	}
	if legacySelfHosted {
		return ForKind(Community)
	}
	return ForKind(Enterprise)
}

func applyEnvDefaults(c Capabilities) Capabilities {
	if cur := NormalizeCurrency(os.Getenv("YUE_CURRENCY"), ""); cur != "" {
		c.DefaultCurrency = cur
	}
	if brand := strings.TrimSpace(os.Getenv("YUE_BRAND_NAME")); brand != "" {
		c.DefaultBrandName = brand
	}
	return c
}

func normalizeCaps(c Capabilities) Capabilities {
	base := ForKind(c.Edition)
	if c.BillingModeDefault == "" {
		c.BillingModeDefault = base.BillingModeDefault
	}
	if c.DefaultWebhookProvider == "" {
		c.DefaultWebhookProvider = base.DefaultWebhookProvider
	}
	if c.DefaultCurrency == "" {
		c.DefaultCurrency = base.DefaultCurrency
	}
	if c.DefaultBrandName == "" {
		c.DefaultBrandName = base.DefaultBrandName
	}
	return c
}

// NormalizeBillingMode validates and normalizes billing mode names.
func NormalizeBillingMode(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "metering_only", "metering", "unlimited":
		return "metering_only"
	case "prepaid_ledger", "prepaid", "ledger":
		return "prepaid_ledger"
	default:
		if fallback != "" {
			return fallback
		}
		return "prepaid_ledger"
	}
}

// NormalizeCurrency validates and normalizes currency codes (CNY or USD).
func NormalizeCurrency(raw, fallback string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "USD":
		return "USD"
	case "CNY", "RMB":
		return "CNY"
	default:
		return fallback
	}
}
