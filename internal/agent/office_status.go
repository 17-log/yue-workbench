package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/blang/semver/v4"
)

// A local identity check says nothing about a particular file, organization
// or API permission. Keep those facts separate, even for compact output.
type officeStatus struct {
	expectedCommand string
	AuthReady       bool   `json:"auth_ready"`
	AuthState       string `json:"auth_state"`
	Verification    string `json:"verification"`
	CheckedAt       string `json:"checked_at,omitempty"`
	Permissions     string `json:"permissions"`
}

func uncheckedOffice(state string) officeStatus {
	return officeStatus{AuthState: state, Verification: "not_checked", Permissions: "not_checked"}
}

func (s officeStatus) display() (string, string) {
	switch s.AuthState {
	case "authorized":
		return "ready", "本机工具报告已授权，具体业务权限尚未验证"
	case "signed_out":
		return "needs_auth", "本机工具报告未登录，请完成个人授权"
	case "needs_refresh":
		return "needs_auth", "当前授权需要刷新，请在官方工具中确认"
	case "needs_setup":
		return "needs_auth", "请先在终端运行 lark-cli config init，再运行 lark-cli auth login"
	case "unsupported_version":
		return "unknown", "请更新企业微信 CLI 到 1.2.1 或更高版本后重试"
	case "command_mismatch":
		return "unknown", "未验证。请将工作台命令设为 " + s.expectedCommand + "，并确保 PATH 中的程序与检测路径一致"
	case "timeout":
		return "unknown", "本机工具检查超时，请检查系统钥匙串或稍后重试"
	case "unverified":
		return "unknown", "已安装，授权未验证。可运行 yue verify-connectors 检查"
	default:
		return "unknown", "暂时无法确定授权状态，请在官方工具中核对"
	}
}

type officeRead func(context.Context, string, ...string) ([]byte, error)

// Limit output before parsing. Never log, persist, or return command output,
// identities, stderr or raw errors in user-visible responses.
const maxOfficeStatus = 64 << 10

type limitedOfficeOutput struct{ strings.Builder }

func (b *limitedOfficeOutput) Write(p []byte) (int, error) {
	if len(p) > maxOfficeStatus-b.Len() {
		return 0, io.ErrShortBuffer
	}
	return b.Builder.Write(p)
}

func readOfficeStatus(ctx context.Context, name string, args ...string) ([]byte, error) {
	exe, err := lookupOfficeExecutable(name)
	if err != nil {
		return nil, err
	}
	return exe.readStatus(ctx, name, args...)
}

func (exe officeExecutable) readStatus(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != exe.name {
		return nil, errors.New("unexpected office status command")
	}
	cmd, err := exe.command(ctx, args...)
	if err != nil {
		return nil, err
	}
	var out limitedOfficeOutput
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
}

var wecomVersionPattern = regexp.MustCompile(`(?i)^(?:wecom-cli(?: version)?[ :]+)?v?([0-9]+\.[0-9]+\.[0-9]+(?:[-+][\w.+-]+)?)$`)

// Discovery also finds aliases and files outside PATH. Never attribute one
// program's login to another, even if the portal assigns them the same preset.
func checkDetectedOfficeStatus(ctx context.Context, preset, command, path string, read officeRead) officeStatus {
	official := officeDefaults[preset].Command
	if official == "" {
		return uncheckedOffice("unverified")
	}
	exe, err := lookupOfficeExecutable(official)
	if err != nil || command != official || path != exe.path {
		mismatch := uncheckedOffice("command_mismatch")
		mismatch.expectedCommand = official
		return mismatch
	}
	if read == nil {
		read = exe.readStatus
	}
	return checkOfficeStatus(ctx, preset, read)
}

// Only built-in executables and literal arguments are eligible. A custom
// executable, alias, portal install hint, or MCP command is never executed.
func checkOfficeStatus(ctx context.Context, preset string, read officeRead) officeStatus {
	if read == nil {
		read = readOfficeStatus
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	state := "unknown"
	switch preset {
	case "dingtalk_cli":
		b, err := read(ctx, "dws", "auth", "status", "--readonly", "--format", "json")
		if err == nil {
			state = dingTalkAuthState(b)
		}
	case "feishu_cli":
		b, err := read(ctx, "lark-cli", "auth", "status", "--json")
		if err == nil {
			state = larkAuthState(b)
		}
	case "wecom_cli":
		b, err := read(ctx, "wecom-cli", "--version")
		if err != nil {
			break
		}
		match := wecomVersionPattern.FindStringSubmatch(strings.TrimSpace(string(b)))
		if len(match) != 2 {
			break
		}
		v, err := semver.Parse(match[1])
		if err != nil {
			break
		}
		if v.LT(semver.MustParse("1.2.1")) {
			state = "unsupported_version"
			break
		}
		b, err = read(ctx, "wecom-cli", "auth", "show", "--status")
		if err == nil {
			switch strings.TrimSpace(string(b)) {
			case "authorized":
				state = "authorized"
			case "unauthorized":
				state = "signed_out"
			}
		}
	default:
		return uncheckedOffice("unverified")
	}
	if ctx.Err() != nil {
		state = "timeout"
	}
	out := uncheckedOffice(state)
	out.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	out.Verification = "local_cli"
	if state == "unknown" || state == "timeout" || state == "unsupported_version" {
		out.Verification = "inconclusive"
	}
	out.AuthReady = state == "authorized"
	return out
}

func dingTalkAuthState(raw []byte) string {
	var status struct {
		Success       bool   `json:"success"`
		Reason        string `json:"reason"`
		Authenticated *bool  `json:"authenticated"`
		Valid         bool   `json:"token_valid"`
		Renewable     bool   `json:"refresh_token_valid"`
	}
	if json.Unmarshal(raw, &status) != nil || !status.Success || status.Reason != "" || status.Authenticated == nil {
		return "unknown"
	}
	if !*status.Authenticated {
		return "signed_out"
	}
	if status.Valid {
		return "authorized"
	}
	if status.Renewable {
		return "needs_refresh"
	}
	return "unknown"
}

func larkAuthState(raw []byte) string {
	var status struct {
		Identity   string `json:"identity"`
		Verified   *bool  `json:"verified"`
		Identities struct {
			User struct {
				Available bool   `json:"available"`
				Status    string `json:"status"`
				Verified  *bool  `json:"verified"`
			} `json:"user"`
		} `json:"identities"`
	}
	if json.Unmarshal(raw, &status) != nil {
		return "unknown"
	}
	u := status.Identities.User
	switch u.Status {
	case "ready":
		if status.Identity == "user" && u.Available && (status.Verified == nil || *status.Verified) && (u.Verified == nil || *u.Verified) {
			return "authorized"
		}
	case "missing":
		return "signed_out"
	case "not_configured":
		return "needs_setup"
	case "needs_refresh":
		return "needs_refresh"
	}
	return "unknown"
}
