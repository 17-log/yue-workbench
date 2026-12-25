# 二次开发与商业定制

## 品牌与模型渠道

用 `YUE_BRAND_NAME` 设置工作台名称。将模型渠道写入 JSON 或 YAML 文件，
用 `-channels-file` 或 `YUE_CHANNELS_FILE` 指定路径。容器部署时，把文件只读挂载到该路径。
用 `YUE_FX_CNY_PER_USD` 设置每美元折合的人民币金额，Compose 默认值为 `7.25`。

## 转售定价与成本保密

`metering_only` 仅记录用量和费用，适合内部核算；`prepaid_ledger` 启用预付余额和复式账本，适合按余额结算。
版本默认值可能被环境变量覆盖，部署时请明确设置 `YUE_BILLING_MODE`。
对外商业交付或渠道转售时，在社区版设置 `YUE_HIDE_WHOLESALE_COST=true` 即可对租户管理员、财务及所有成员隐藏上游成本与毛利（API 响应、网页报表与 CSV 导出同步生效）；企业版默认对租户侧隐藏，仅平台运营可见。

## 行业技能包

Compose 首次初始化按 `YUE_SEED_SKILLS` 选择示例技能，默认 `zh`，也可选 `none`、`en`、`bilingual`。
每项技能用 `SKILL.md` 写明适用场景和操作步骤，可附脚本、模板和 `agents/openai.yaml`。
上传时由 Gitleaks 扫描密钥。移除敏感信息后再发布，按部门限定可见范围，并用其他部门账号检查权限。

## 企业连接器

在服务端配置 MCP 上游地址和凭据，客户端访问 `/gateway/mcp/{slug}`。
个人密钥或设备身份用于统一鉴权和审计，上游凭据留在服务端。
飞书、钉钉和企业微信的本地 CLI 连接器分别使用 `lark-cli`、`dws`、`wecom-cli`，由成员在本机登录。

## 分发命令行工具

Docker 镜像在 `/opt/yue/cli-release` 内置 Linux x64 和 arm64 版本。
启动后访问 `/cli-install.md` 查看安装步骤，文件由 `/downloads/cli/*` 提供。参阅[命令行指南](cli-guide.md)。

要替换为多平台签名包，各平台打包时统一设置 `YUE_CLI_VERSION=1.0.6`。
使用相同源码版本和信任根的 Windows、macOS 正式构建目录。没有 Linux 包时可省略 `--linux linux`。
在离线 Linux 签名环境执行以下命令，输出目录必须尚未创建。

```sh
python3 packaging/assemble-release.py --windows windows --macos macos --linux linux --output release
yue-trust sign-cli-release -seed-file "$SEED_FILE" -manifest release/cli-release.json
chmod 0644 release/cli-release.json
(cd release && sha256sum -- THIRD-* YUE-* cli-release.json release-evidence-* yue-* > SHA256SUMS.txt)
```

签名会改写清单。用更新后的 `SHA256SUMS.txt` 计算并登记下载校验值。
将发布目录只读挂载到容器，把 `YUE_CLI_RELEASE_DIR` 设为容器内路径。私钥留在离线环境。

## 版本能力

`internal/edition` 集中定义版本能力。默认构建为社区版，`-tags enterprise` 将构建默认值改为企业版。
运行时使用 `-edition=community|enterprise` 或 `YUE_EDITION` 选择，显式参数优先。
社区版面向单租户，企业版要求持久化 PostgreSQL 和外部签名，并分离运营职责。
新增差异化功能时沿用能力配置，共用网关和账本代码。
