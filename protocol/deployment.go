package protocol

const DeploymentCodeHeader = "X-YUE-Deployment-Code"

type DeploymentPrecheck struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Build   string `json:"os_build"`
	Agent   string `json:"agent_version"`
	Result  string `json:"result"`
	Code    string `json:"code"`
	Account string `json:"account,omitempty"`
	Network string `json:"portal_route,omitempty"`
}

var deploymentIssues = map[string]string{
	"INSTALLER_TARGET_MISMATCH":    "安装包与接续码所选平台不一致，请在工作台选择当前设备的平台",
	"OS_USER_UNSUPPORTED":          "请在员工登录账户中运行部署器",
	"OS_USER_UNKNOWN":              "无法确认当前运行账户，请从员工桌面重新打开部署器",
	"OS_BUILD_UNKNOWN":             "无法读取系统构建号，请从系统设置核对版本并联系企业 IT",
	"OS_BUILD_UNSUPPORTED":         "当前系统构建不支持，请在使用指引核对企业批准的版本",
	"OS_ARCH_UNKNOWN":              "无法读取系统原生架构，请在系统设置核对处理器",
	"OS_ARCH_UNSUPPORTED":          "请选择与系统原生架构一致的批准安装包",
	"STATE_DIRECTORY_UNKNOWN":      "无法定位工作台状态目录，请联系企业 IT",
	"STATE_DIRECTORY_INACCESSIBLE": "无法访问状态目录，请核对目录及当前账户权限",
	"STATE_DIRECTORY_READ_ONLY":    "当前账户无法写入状态目录，请联系企业 IT 核对权限",
	"DISK_SPACE_UNKNOWN":           "无法读取可用磁盘空间，请在系统设置核对磁盘",
	"DISK_SPACE_LOW":               "请为运行包下载与解压预留至少 2 GiB 空间",
	"RUNTIME_RECOVERY_REQUIRED":    "运行包切换待恢复，请在员工会话重新启动部署器",
	"RUNTIME_ACCESS_DENIED":        "当前账户无法读取运行包，请联系企业 IT 核对安装目录权限",
}

func DeploymentIssue(code string) string {
	if instruction := deploymentIssues[code]; instruction != "" {
		return instruction
	}
	return NetworkIssue(code)
}
