# YUE 工作台命令行指南

## 安装与校验

打开工作台的 [CLI 安装指南](/cli-install.md)，按系统和处理器选择文件。也可以把该页面的完整网址发给 AI 助手，请它按指南安装。

先下载到临时文件，核对同一工作台发布的 [SHA-256 校验清单](/downloads/cli/SHA256SUMS.txt)，一致后再安装。遇到跨域跳转、文件缺失或校验失败就停止并联系管理员。请勿把下载内容直接交给终端执行。

安装后运行 `yue version --json`。若找不到命令，请确认安装目录已加入 PATH，再打开新终端。

## 在浏览器授权

把示例网址换成自己的工作台地址。请本人在浏览器完成授权，无需把密码或密钥交给 AI 助手。

```sh
yue auth login --start --no-browser --portal https://work.example.com --json
```

1. 打开返回的 `verification_url`，核对企业、客户端名称、权限和授权码 `user_code`，确认后点击「授权」。
2. 用上一步返回的 `flow_id` 替换下方示例值，继续同一次登录。

```sh
yue auth login --resume FLOW_ID --json
```

- `approved` 表示登录成功。运行 `yue whoami --compact` 核对身份。
- `pending` 表示仍在等待。按 `retry_after` 提示的秒数等待，再执行同一条 `--resume` 命令。`--once` 只查询一次。
- 授权过期或被拒绝后，重新运行 `--start`。新流程会覆盖上一次待授权记录。
- 也可直接运行 `yue auth login` 并等待授权完成。退出登录用 `yue auth logout`。

## 限定本次登录的权限

省略 `--scopes` 时使用当前角色允许的全部权限。只需搜索技能和查预算时，在发起授权时指定权限，用逗号分隔。

```sh
yue auth login --start --portal https://work.example.com --scopes skills:read,budget:read --json
```

- 指定权限后自动包含 `profile:read`。空值 `--scopes ""`、仅有逗号或空格的列表以及接口中的 `scopes: []` 都会被拒绝。
- 限权登录默认使用独立客户端名 `YUE CLI Scoped · 主机名`，避免替换常用客户端的密钥。手动设置 `--client-name` 时请选用不同的名称。
- `--resume` 沿用发起时的权限和工作台地址。要调整权限，请重新发起登录。
- `skills:write` 用于发布技能，`usage:read` 用于查用量，`connectors:read` 用于查看办公工具，`gateway:invoke` 用于调用模型和 MCP。缺少 `budget:read` 时余额显示为未知。

## 配置 AI 助手

以 Codex 为例，先预览文件路径，确认后再写入。Claude Code 使用 `claude_code`，Cursor 使用 `cursor`。多个目标用逗号分隔。

```sh
yue agent setup --target codex --json
yue agent setup --target codex --apply --json
```

这一步安装工作台技能，并为 Codex 和 Claude Code 添加只读命令规则。Cursor 只安装技能。现有模型和 MCP 配置保持不变。完成后新开一个会话，试着询问「团队有哪些客户晨会技能？」

## 为当前助手安装团队技能

浏览技能后，先核对目标客户端。只给 Cursor 安装「客户晨会」时，用下面两条命令查看详情、确认后安装。

```sh
yue skills show ke-hu-chen-hui --json
yue skills install ke-hu-chen-hui --targets cursor --json
```

只配置了一个受管助手时，技能详情中的标准安装建议会带上该客户端。直接省略 `--targets` 仍默认安装到 Codex 和 Claude Code。多个目标请用逗号分隔。运行 `yue skills list --compact` 查看安装目标。

## 只读命令

下表省略命令开头的 `yue`。加 `--json` 获取结构化结果，加 `--compact` 获取精简结果。

| 用途 | 命令 |
| --- | --- |
| 身份和连接 | `auth status`、`whoami`、`me`、`status`、`doctor` |
| 团队和本机技能 | `skills list`、`skills ls`、`skills search "客户晨会 SOP"`、`skills show <标识>`、`skills local` |
| 额度、用量和工具 | `budget`、`usage --days 7`、`connectors` |
| 查找命令与参数 | `discover`、`schema skills search` |

搜索结果中 `match` 为 `any` 时只命中了部分关键词。用 `yue skills show <标识> --raw` 阅读原文，执行其中的脚本前必须得到本人确认。安装、发布、登录和更新也需要确认。

只读命令后不能追加 `--state-dir`、`--portal`、`--allow-http` 或 `--desktop-config`。确需使用时，请本人确认后将全局参数放在命令之前。

## 退出码

| 退出码 | 含义与处理 |
| --- | --- |
| 0 | 命令成功。登录还要检查 `status` 是否为 `approved`。 |
| 1 | 参数、网络、本机或安装文件校验出错。查看 `code` 和 `hint`。 |
| 2 | 需要重新登录或权限不足。核对授权状态和所需权限。 |
| 3 | 状态冲突或部分失败。刷新后检查冲突项再重试。 |
| 4 | 清理时保留了本地修改。检查保留的文件。 |
