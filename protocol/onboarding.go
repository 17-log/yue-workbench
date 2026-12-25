package protocol

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

const OnboardingSchema = "yue.onboarding.v1"
const OnboardingTokenPrefix = "yue1:"

// OnboardingProfile carries non-secret bootstrap metadata for connecting a
// universal YUE Workbench installer to a specific enterprise deployment.
// Permanent credentials never belong in an onboarding profile.
type OnboardingProfile struct {
	Schema         string `json:"schema"`
	PortalURL      string `json:"portal_url"`
	GatewayURL     string `json:"gateway_url,omitempty"`
	TenantName     string `json:"tenant_name,omitempty"`
	TrustRoot      string `json:"trust_root,omitempty"`
	DeploymentCode string `json:"deployment_code,omitempty"`
	AllowHTTP      bool   `json:"allow_http,omitempty"`
	GeneratedAt    string `json:"generated_at"`
}

func (p OnboardingProfile) Validate() error {
	if p.Schema != OnboardingSchema {
		return errors.New("ONBOARDING_SCHEMA_INVALID: 不支持的接入配置格式")
	}
	u, err := url.Parse(strings.TrimSpace(p.PortalURL))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimRight(u.Path, "/") != "" {
		return errors.New("ONBOARDING_URL_INVALID: 企业工作台地址无效")
	}
	host := u.Hostname()
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && (isLoopback || p.AllowHTTP)) {
		return errors.New("ONBOARDING_TLS_REQUIRED: 企业工作台地址必须使用 HTTPS")
	}
	if p.TrustRoot != "" {
		if _, err := DecodePublicKey(p.TrustRoot); err != nil {
			return errors.New("ONBOARDING_TRUST_INVALID: 企业信任根公钥格式无效")
		}
	}
	if p.GatewayURL != "" {
		gu, err := url.Parse(strings.TrimSpace(p.GatewayURL))
		if err != nil || gu.Host == "" || gu.User != nil || gu.RawQuery != "" || gu.Fragment != "" {
			return errors.New("ONBOARDING_GATEWAY_INVALID: 模型网关地址无效")
		}
	}
	if len(p.TenantName) > 200 || len(p.DeploymentCode) > 256 {
		return errors.New("ONBOARDING_PROFILE_INVALID: 接入配置字段超长")
	}
	return nil
}

func (p OnboardingProfile) EncodeToken() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return OnboardingTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func ParseOnboarding(raw []byte) (OnboardingProfile, error) {
	trimmed := strings.TrimSpace(string(raw))
	var payload []byte
	if strings.HasPrefix(trimmed, OnboardingTokenPrefix) {
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(trimmed, OnboardingTokenPrefix))
		if err != nil {
			return OnboardingProfile{}, errors.New("ONBOARDING_TOKEN_INVALID: 接入码解码失败")
		}
		payload = decoded
	} else {
		payload = []byte(trimmed)
	}
	var p OnboardingProfile
	if err := json.Unmarshal(payload, &p); err != nil {
		return OnboardingProfile{}, errors.New("ONBOARDING_JSON_INVALID: 接入配置 JSON 解析失败")
	}
	p.PortalURL = strings.TrimRight(strings.TrimSpace(p.PortalURL), "/")
	p.GatewayURL = strings.TrimRight(strings.TrimSpace(p.GatewayURL), "/")
	p.TenantName = strings.TrimSpace(p.TenantName)
	p.TrustRoot = strings.TrimSpace(p.TrustRoot)
	p.DeploymentCode = strings.TrimSpace(p.DeploymentCode)
	if err := p.Validate(); err != nil {
		return OnboardingProfile{}, err
	}
	return p, nil
}
