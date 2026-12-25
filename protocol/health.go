package protocol

const (
	PortalHealthPath = "/api/v1/health"
	PortalService    = "yue-management"
	GatewayService   = "yue-model-gateway"
)

type EndpointHealth struct {
	Service string `json:"service"`
	Status  string `json:"status"`
	Time    string `json:"server_time,omitempty"`
}

func NetworkRetryable(code string) bool {
	switch code {
	case "NETWORK_DNS_FAILED", "PROXY_DNS_FAILED", "NETWORK_TIMEOUT", "NETWORK_UNREACHABLE", "PROXY_CONNECT_FAILED", "SERVICE_UNAVAILABLE":
		return true
	}
	return false
}

func NetworkIssue(code string) string {
	switch code {
	case "PROXY_AUTH_REQUIRED":
		return "代理需要认证，请核对企业代理配置"
	case "PROXY_CONNECT_DENIED":
		return "代理拒绝建立连接，请核对企业代理策略"
	case "PROXY_CONNECT_FAILED":
		return "未能连接代理，请核对代理地址与网络"
	case "PROXY_AUTO_CONFIGURATION_REQUIRED":
		return "系统使用代理脚本，请由企业 IT 为部署器配置明确的代理地址"
	case "PROXY_CONFIGURATION_INVALID":
		return "系统代理配置无法使用，请由企业 IT 核对代理地址"
	case "PROXY_CODEX_HTTP_REQUIRED":
		return "当前 Codex 版本需要 HTTP 或 HTTPS 模型网关代理，请联系企业 IT"
	case "TLS_CA_UNTRUSTED":
		return "证书签发机构未被当前系统信任，请由企业 IT 核对证书链"
	case "TLS_HOSTNAME_MISMATCH":
		return "服务地址与证书名称不一致，请核对工作台地址或证书"
	case "TLS_CERTIFICATE_TIME":
		return "证书已过期或尚未生效，请核对系统时间和服务证书"
	case "TLS_HANDSHAKE_FAILED":
		return "TLS 握手失败，请核对服务证书及代理策略"
	case "NETWORK_DNS_FAILED", "PROXY_DNS_FAILED":
		return "DNS 无法解析服务或代理，请核对企业网络"
	case "NETWORK_TIMEOUT":
		return "建立连接或读取就绪响应超时"
	case "NETWORK_CANCELED":
		return "本机已取消网络检查"
	case "SERVICE_UNAVAILABLE":
		return "服务暂未就绪，请联系企业 IT 核对服务状态"
	case "SERVICE_REDIRECTED":
		return "收到重定向，请核对企业工作台入口"
	case "SERVICE_HEALTH_UNAVAILABLE":
		return "服务未提供可用的就绪检查"
	case "SERVICE_ACCESS_DENIED":
		return "服务拒绝就绪检查，请核对入口和访问策略"
	case "SERVICE_NOT_VERIFIED":
		return "响应与预期的服务身份或就绪状态不符"
	case "SERVER_URL_INVALID":
		return "请填写正确的企业工作台 HTTPS 地址"
	case "CLOCK_SKEW":
		return "系统时钟与服务相差超过两分钟，请同步系统时间"
	case "NETWORK_UNREACHABLE":
		return "无法连接到服务，请核对本机网络和访问策略"
	}
	return ""
}
