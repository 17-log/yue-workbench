# 开源方案与复用

| 组件 | 采用方式 |
| --- | --- |
| [CC Switch 配置实现](https://github.com/Farion1231/cc-switch/blob/de14050163aca0d8341c0b66f25c8af2d65e268a/src-tauri/src/codex_config.rs) | 参考 provider 设置、写前比较和原子写入。YUE 沿用现有 TOML 解析与写入机制，CLI 使用独立 profile，桌面仅在本机确认后写入受管字段。 |
| [CC Switch 技能服务](https://github.com/Farion1231/cc-switch/blob/de14050163aca0d8341c0b66f25c8af2d65e268a/src-tauri/src/services/skill.rs) | 参考技能目录分发、替换和备份。服务端增加企业权限、签名和撤销校验。 |
| [CC Switch 更新实现](https://github.com/Farion1231/cc-switch/blob/de14050163aca0d8341c0b66f25c8af2d65e268a/src-tauri/src/app_update.rs) | 参考更新验签和设备确认的流程。部署器在每个写入边界重查授权。 |
| [OpenBao Transit](https://openbao.org/docs/api/secret/transit/) · [TUF 规范](https://theupdateframework.github.io/specification/latest/) | 复用 OpenBao 保存在线私钥、轮换密钥版本和签发 Ed25519 签名。参考 TUF 的离线委派、版本递增与过期校验，沿用工作台现有的制品签名和打包格式。 |
| [MinIO Go SDK](https://github.com/minio/minio-go/tree/v7.0.100) | 复用 S3 签名、对象读写与传输能力，制品按企业和 SHA-256 存放。 |
| [Codex CLI 官方发行物](https://github.com/openai/codex/releases/tag/rust-v0.172.0) | 固定 0.172.0。按架构复用官方 npm 平台包及 CLI 版本自检。使用 Go 标准库校验归档摘要、安装后的全部文件及目录，再切换运行目录。 |
| [Codex 企业网关配置](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway) · [Codex macOS 安装发现](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/cli/src/desktop_app/mac.rs) | 复用官方模型提供方的凭证命令和 macOS 应用签名身份。YUE 发布配置导出及本机凭证助手，桌面安装由平台渠道负责。 |
| [Codex Windows 工作区入口](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/cli/src/desktop_app/windows.rs) · [Codex macOS 工作区入口](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/cli/src/desktop_app/mac.rs) | 沿用官方桌面线程 URI，将经核对的会议样例目录交给已安装的官方桌面应用。 |
| [官方 MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk/tree/v1.8.0) | 通过 stdio 提供验收专用的读取和写入工具，复用现成的 MCP 协议实现。 |
| [Codex 项目级配置](https://learn.chatgpt.com/docs/config-file/config-advanced#project-config-files-codexconfigtoml) · [固定版本技能上下文](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/ext/skills/src/fragments.rs) | 用可信验收目录声明桌面样例工具。网关识别本轮用户提交的验收编号，并处理固定版本 Codex 添加的会议技能上下文。 |
| [固定版本 Codex JSONL 事件定义](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/exec/src/exec_events.rs) | 读取线程与工具事件，按调用 ID 核对工具回执。使用 MCP 结构化结果与本机文件摘要作为业务验收证据。 |
| [固定版本 Codex 配置覆盖](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/utils/cli/src/config_override.rs) | 通过官方 CLI 配置覆盖给本次验收附加请求关联编号，沿用既有模型网关及账本。 |
| [固定版本 Codex SkillsListResponse](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/app-server-protocol/schema/json/v2/SkillsListResponse.json) | 复用 app-server 的本机工作区发现结果，核对技能的作用域、路径与启用状态。 |
| [Agent Skills 格式](https://agentskills.io/specification) | 业务说明沿用 SKILL.md，企业清单与归档分离。 |
| [pgx](https://github.com/jackc/pgx/tree/v5.9.2) | 通过现有 PostgreSQL 驱动接入事务、连接池和服务端参数。 |
| [CoreOS go-oidc](https://github.com/coreos/go-oidc/tree/v3.18.0) · [Go OAuth2](https://github.com/golang/oauth2) | 复用 OIDC 服务发现、签名验证、授权码交换和 PKCE。 |
| [go-mail](https://github.com/wneessen/go-mail/tree/v0.7.3) | 复用 TLS SMTP 客户端，邀请分发支持投递结果和重试。 |
| [go-ieproxy](https://github.com/mattn/go-ieproxy/tree/v0.0.12) · [Go httpproxy](https://pkg.go.dev/golang.org/x/net@v0.48.0/http/httpproxy) | Windows 使用现成的 WinHTTP 与注册表代理读取，macOS 通过系统 `scutil --proxy` 获取静态配置。Go HTTP 客户端复用标准代理选择和绕过匹配。 |
| [NSIS](https://nsis.sourceforge.io/) · [MS SignTool](https://learn.microsoft.com/en-us/windows/win32/seccrypto/signtool) | NSIS 生成当前用户的安装与卸载程序，正式模式通过 NSIS 回调签署嵌入的卸载器，并使用 Windows 验证 API 核对证书和时间戳。 |
| [Apple Developer ID 公证](https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution) | 正式模式复用 codesign、notarytool、stapler 和 Gatekeeper，校验最终应用归档。 |
| [OpenAI 网关兼容性](https://learn.chatgpt.com/docs/enterprise/gateway-compatibility) | 采用 Responses 流式边界，计费和授权留在 YUE。 |
| [OpenAI Responses 输入计数](https://developers.openai.com/api/reference/resources/responses/subresources/input_tokens/methods/count) | 已认证的上游可直接提供模型对应的输入计数，覆盖上下文、工具定义和工具结果。YUE 按认证上界作准入判断。 |
| [LiteLLM](https://docs.litellm.ai/docs/proxy/users)、[New API](https://github.com/QuantumNous/new-api) | 可作为经认证的 Responses 上游。工作台为每条配置路由分别执行授权、输入输出界限、计价及异常暂停，正式接入以真实多轮、工具结果和用量认证为准。 |

Go 组件的固定版本见 `go.mod` 和 `go.sum`。主要复用 SQLite 驱动、系统钥匙串访问、TOML 解析、JSON Schema 2020-12、JCS 规范化和文件锁。CC Switch 的许可证见 [MIT 声明](CC-Switch-MIT.txt)。
