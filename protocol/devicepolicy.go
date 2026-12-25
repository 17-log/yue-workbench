package protocol

const LegacyDeviceMediaType = "application/vnd.yue.device-legacy+json"
const RuntimeTaskMediaType = "application/vnd.yue.runtime-task+json"
const RuntimeTaskAccept = "application/json, " + RuntimeTaskMediaType

type DevicePolicy struct {
	Revision            int64    `json:"policy_revision"`
	Release             *string  `json:"release_id"`
	Configuration       *string  `json:"configuration_version_id"`
	Models              []string `json:"allowed_model_ids"`
	Skills              []string `json:"default_skill_version_ids"`
	ServerTime          string   `json:"server_time"`
	AuthorizationExpiry string   `json:"authorization_expires_at"`
}

type RuntimePolicy struct {
	Tenant      string       `json:"tenant_id"`
	Member      string       `json:"member_id"`
	PublicKey   string       `json:"public_key"`
	KeyID       string       `json:"key_id"`
	Gateway     string       `json:"gateway_url"`
	Model       string       `json:"model"`
	Version     string       `json:"client_version"`
	Demo        bool         `json:"demo"`
	SelfHosted  bool         `json:"self_hosted,omitempty"`
	TrustBundle *TrustBundle `json:"signing_trust,omitempty"`
	Revision    int64        `json:"policy_revision,omitempty"`
}
