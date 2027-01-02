# YUE AI Workbench 1.3.0

### 先选对文件

| 系统 | 独立命令行 | 桌面助手 |
|---|---|---|
| Windows x64 | `yue-windows-x64.exe` | `YUE-Workbench-Windows-x64-Setup.exe` |
| Mac Apple Silicon | `yue-macos-arm64` | `YUE-Workbench-macOS-Apple-Silicon.zip` |
| Mac Intel | `yue-macos-x64` | `YUE-Workbench-macOS-Intel.zip` |
| WSL 或 Linux x64 | `yue-linux-x64` | `YUE-Workbench-Linux-x64` |
| Linux arm64 | `yue-linux-arm64` | `YUE-Workbench-Linux-arm64` |

从工作台的 `/cli-install.md` 安装，或下载对应文件并核对 `SHA256SUMS.txt`。独立命令在 Windows 命名为 `yue.exe`，在 macOS/Linux 命名为 `yue` 并设为可执行。Windows 和 WSL 请分别安装。公开社区包没有 Authenticode、Apple Developer ID 签名或公证，请遵循设备管理策略。

### 首次使用

- 用 `yue setup --portal https://work.example.com --target cursor` 预览。换成自己的地址，确认后加 `--apply`。也支持 Codex 和 Claude Code。
- 用 `yue find --local` 浏览内置工具。登录后用 `yue find` 一起查团队技能。晨会、周报和对账生成带来源的草稿，支持 `result` 和 `resume`，不会自动发消息。
- 需要办公授权时，用 `yue verify-connectors` 检查钉钉、飞书和企业微信的个人登录状态。钉钉表格读取需本人明确指定范围并具备权限。

### 从旧版升级

管理员先更新工作台。Docker 镜像包含五个平台的命令行。二进制部署请把 `cli-release.json` 和同版的五个 CLI 文件放进 `YUE_CLI_RELEASE_DIR`。使用固定信任根时，请按组织流程签署清单。

独立 CLI 登录后按顺序执行 `yue update --check`、`yue update --yes`、`yue version`。1.3 起，可选择 `yue update --auto on`。在常用查询成功后触发，默认关闭。用 `yue update --status` 查回执。只有由新版更新器保存且校验通过的备份才能用 `yue update --rollback --yes` 恢复。桌面应用请使用对应安装包升级。

[安装与使用](https://github.com/17-log/yue-workbench/blob/v1.3.0/docs/cli-guide.md) · [任务样例](https://github.com/17-log/yue-workbench/blob/v1.3.0/docs/cli-tasks.md) · [分批发布与回退](https://github.com/17-log/yue-workbench/blob/v1.3.0/docs/cli-updates.md)

### English

Use your portal’s `/cli-install.md` or verify the matching file against `SHA256SUMS.txt`. Upgrade the server first. Run `yue update --check`, then `yue update --yes` on signed-in standalone clients. Automatic CLI upgrades are opt-in from 1.3. Rollback requires a backup verified by the new updater. Desktop apps use the platform packages. Public builds have no Authenticode signature, Apple Developer ID signature or notarization.
