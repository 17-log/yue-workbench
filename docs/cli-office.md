# 办公工具的安装与授权检查

登录 YUE 工作台后，先查看当前账号可用的连接器和本机工具。

```sh
yue connectors --json
yue doctor --json
```

这两条命令检查安装情况，不运行办公程序，也不读取办公程序的账号文件。仅有配置、偏好设置或旧登录记录时，授权状态仍是未验证。共享 MCP 的 `configured` 仅表示已配置，尚未检查服务连通性或业务权限。

确认 PATH 中的办公工具来自可信来源后，显式执行以下命令。

```sh
yue verify-connectors --json
```

它调用已安装的三种官方工具的状态命令，包括可选的本机工具。每种工具最多等待 5 秒，不运行门户下发的任意命令，不发起登录。结果只提取必要的状态，不回传第三方 CLI 的原始输出、用户标识或令牌。官方程序可能访问本机钥匙串。Windows、macOS、WSL 分别检查各自的环境。

命令行和桌面助手验证时，只会执行 PATH 中的 `dws`、`lark-cli` 或 `wecom-cli`。若工作台设置了别名（例如 `lark`），或者检测到的 `binary_path` 与 PATH 中的官方命令路径不一致，报告将显示 `auth_state=command_mismatch` 和 `verification=not_checked`。请检查工作台的命令设置，将可信的官方程序目录加入 PATH，重启终端或桌面助手后重新验证。

| JSON 字段 | 判断依据 |
|---|---|
| `enabled_by_org` | 工作台是否对当前账号启用了这个工具。未启用时，本机仍可能安装了该工具 |
| `installed` | 本机检测到命令。如检查失败，先确认当前终端可运行官方命令 |
| `auth_state` | `unverified` 未检查，`authorized` 本地身份可用，`signed_out` 未登录，`needs_refresh` 待刷新。超时、旧版本和无法判断单独标记 |
| `verification`、`checked_at` | 区分未检查、本机程序报告和无法确认，并记录检查时间 |
| `permissions` | `not_checked` 表示尚未验证具体文档、表格或群聊的访问权限 |

成功执行检查只表示取得了报告。请逐项检查 `auth_ready`，操作前由官方工具继续校验目标资源的权限。

## 分平台设置

- [钉钉](https://github.com/DingTalk-Real-AI/dingtalk-workspace-cli/blob/main/README_zh.md)使用 `dws auth status --readonly --format json`。已有登录但令牌待刷新时不自动重新登录。状态有歧义时，请在终端核对当前账号。需要登录时可运行 `dws auth login`，无浏览器时使用 `dws auth login --device`。
- [飞书](https://github.com/larksuite/cli/blob/main/README.zh.md)使用 `lark-cli auth status --json`。仅有机器人身份不代表个人授权。首次未配置应用时先运行 `lark-cli config init`。已有配置请跳过这一步。运行 `lark-cli auth login` 时核对授权范围。
- [企业微信](https://github.com/WecomTeam/wecom-cli/blob/main/skills/wecomcli-shared/SKILL.md)先检查版本不低于 1.2.1，再运行 `wecom-cli auth show --status`。未授权时，在本人可见的终端运行 `wecom-cli auth init --noninteractive` 并扫码。

桌面助手的“安装并设置”使用预设的官方 npm 包。飞书配置和企微扫码会显示需要在终端执行的步骤，完成后点击“重新检测”。选择“核验本机授权并同步状态”会将团队已启用的连接器状态同步到工作台，仅在本机安装的可选工具不会同步。
