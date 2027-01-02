# CLI 升级、回退与分批发布

适用于独立安装的 `yue`，登录后从当前工作台获取本机平台的版本。桌面助手和 macOS 应用包由各自的安装程序管理。Windows 与 WSL 使用各自的程序、登录状态和更新设置。

## 手动升级

```sh
yue update --status --json
yue update --check --json
yue update --yes --json
yue version --json
```

`--status` 只读本机回执。可查看当前版本、自动更新是否启用、最近一次检查时间与结果，以及是否有可核验的回退版本。`--check` 联网查看发布情况，不写本机回执，也不会安装。脚本应检查 `code`、`available` 和 `applied`。程序只升级到更高的语义版本。

安装前核对平台、文件大小、SHA-256 和下载程序自报的版本。若已固定信任根，还会用该根强制验证 Ed25519 签名。返回的 `signature` 为 `required` 时必须有签名，为 `unpinned` 时没有固定签名根，请确保工作台及下载链路可信。命令行升级不会重配已有模型、MCP 或个人登录。

## 同时同步团队技能

```sh
yue update --all --json
yue update --all --yes --json
yue update --all --targets cursor --yes --json
```

第一条列出计划中的客户端，第二条确认执行。没有显式指定时只选择有受管技能的客户端，没有目标会返回 `skills.status=no_managed_targets`。第三条可用于只同步 Cursor，多个目标以逗号分隔。

技能同步沿用 `yue skills sync` 的默认策略，更新已安装的团队技能、安装团队默认项并处理撤下的受管项。不会把整个可见目录全部安装。遇到本地修改冲突或同步失败时退出码为 3，查看 `cli_code`、`applied` 和 `skills` 分别判断程序与技能状态。已成功安装的 CLI 会保留。要刷新内置助手指引和只读规则，请在升级后单独预览 `yue agent setup --target cursor --json`，核对再加 `--apply`。

## 按需自动更新

默认关闭。仅为本人信任的工作台启用，要求 HTTPS、本机回环地址或已固定签名根。启用后，工作台发布的合格新版本可以自动替换当前独立 CLI。请先执行 `yue update --check --json` 确认发布和签名状态。

```sh
yue update --auto on --json
yue whoami --compact
yue update --status --json
yue update --auto off --json
```

授权绑定当前账号、工作台、命令行路径和信任根。首次成功执行 `whoami`、`skills list`、`budget`、`usage` 等常用查询后，CLI 在独立进程检查更新，无常驻服务。查询先返回，升级结果稍后写入本机回执。自动检查通常每 6 小时最多一次，重新开启会重置间隔。自更新进程最长运行约 90 秒，自动模式只更新程序。其他命令仍可能显示即时版本提示。

- 测试环境可直接执行 `yue update --auto run --json` 等待本次到期检查完成。未启用或尚未到期时返回 `AUTO_UPDATE_SKIPPED`。
- 设置环境变量 `YUE_NO_AUTO_UPDATE=1` 可临时禁用自动更新，适合 CI 或要求只读的脚本。手工更新仍需明确确认。
- 遇到 `AGENT_BUSY`，请等待其他写入完成或退出桌面助手，再重试。
- 本机回执保存在工作台状态目录的 `cli-update.json`，不保存凭据、账号明文、完整发布说明或程序输出。

## 从上一次升级回退

```sh
yue update --rollback --json
yue update --rollback --yes --json
yue version --json
```

先预览，再确认。回退只恢复程序，不撤销技能或配置。无需联网。仅接受本机更新器记录的上一份备份，核对程序路径、前后版本和两个文件摘要，再运行备份版本自检。回退后自动更新关闭，排查完成后可重新开启。

旧版更新器只留下的 `.bak` 没有可验证回执，或用户手工更换过的可执行文件，不能通过此命令回退。请从受信任的既往发布中重新下载、校验并安装。若更新期间磁盘写入异常，应先核验 `yue version` 和 `yue update --status`。

## 管理员控制更新范围

在已验证的 `cli-release.json` 顶层维护两个可选字段。保留原有版本与所有文件条目。

| 字段 | 默认值 | 含义 |
| --- | --- | --- |
| `rollout_percent` | 100 | 0 到 100 之间的整数。按租户和成员标识稳定分组，逐步增大比例时已覆盖账号继续保留。 |
| `paused` | false | 设为 true 暂停全部账号的更新，优先于比例设置。 |

建议先在隔离工作台完成旧版升级与回退测试，再从小比例开始并观察回执，最后放量至 100。清单应先在临时目录完成校验并原子替换。发布比例与暂停是服务端分发配置，程序签名覆盖平台、版本与文件摘要。

新版服务端在已登录的更新查询及下载入口均检查上述策略。暂停时返回 `UPDATE_PAUSED`，未覆盖时返回 `UPDATE_DEFERRED`，均不会替换程序。工作台首装页面与公开文件下载仍可用。要撤下有问题的首装包，请另行切换到已验证的完整发布目录。旧服务端不识别上述策略，部署时先更新服务端。
