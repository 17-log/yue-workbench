# 部署与运维

## 服务角色

服务端可使用同一可执行文件启动合并模式，或用 `-mode management` 与 `-mode gateway` 拆开入口。演练模式可使用同机 SQLite。配置 `YUE_DATABASE_URL` 后，管理端与网关可以用同一 PostgreSQL 16 数据库独立运行。管理端在 `-data-dir` 保存邀请分发和临时链接的独立密钥。多管理实例以受限权限分发同一套文件，并配置同一份签名信任清单。服务的默认端口为 8780，管理端用 `-public-url` 公布工作台地址，用 `-gateway-url` 公布模型准入地址。非回环监听需要给出 `-tls-cert` 和 `-tls-key`。

拆分部署时，两端使用相同的工作台与网关公开地址。为两端复用同一份模型名称、上游 HTTPS 地址、计量选项、上界和价格配置。将 `YUE_UPSTREAM_KEY` 仅注入网关进程。OIDC、OpenBao、SMTP 和制品存储凭据注入管理端。两个进程可分别指定监听端口、TLS 证书和数据目录。合并模式需要对应的全部凭据。

### 多模型授权与销售费率

`YUE_MODEL` 是受管发布和会议样例所用的默认模型。需要额外模型时，为管理端和网关配置同一份 `YUE_MODEL_ROUTES_FILE`。文件保存已认证的模型资料和凭证变量名。将变量值通过凭证管理服务注入网关。

```json
[
  {
    "public_name": "example-approved-text",
    "display_name": "企业文本模型",
    "responses_url": "https://provider.example.test/v1/responses",
    "credential_env": "YUE_TEXT_PROVIDER_KEY",
    "certification_reference": "对应企业验收记录编号",
    "processor": "获准服务商的主体名称",
    "processing_region": "对应已批准路由的实际处理地区",
    "provider_retention": "依据已批准服务条款登记保留范围与期限",
    "input_limit": 32768,
    "output_limit": 2048,
    "count_input": false,
    "price_version": "text-pricing-v1",
    "price_effective_at": "2026-11-01T00:00:00Z",
    "input_cny_per_million": "3.20",
    "cached_input_cny_per_million": "0.30",
    "output_cny_per_million": "8.80"
  }
]
```

生产配置的公开模型名须与上游返回的模型 ID 一致。各模型分别校验端点、输入输出上限和费率。需要测试输入计数时，先核对该路由的计数接口和计费口径。使用演练模式时，额外模型由本机模拟，省略 `responses_url` 和 `credential_env`，并将 `count_input` 设为 `false`。

平台运营员从「企业开通 → 模型授权」授予企业所需模型。企业管理员在「设置 → 模型权限」启用模型，并从成员的「管理 → 模型访问」限制个人范围。已有的单模型停用记录在升级时继续参与判定。新增模型在平台和企业分别授权后进入成员的可用范围。员工在「可用模型」核对公开模型名、费率和生效时间。部署器的「启动企业 Codex」和「验证会议样例」会查询网关的当前授权。配置模型不可用时，只有一个选项则显示并使用该模型，有多个则在部署器选择。也可使用 `YUE-Workbench models` 查询模型，或用 `YUE-Workbench launch <公开模型名>`、`YUE-Workbench verify <公开模型名>` 指定本次会话或样例的模型。本次选择作为启动参数交给 Codex。发布验收仍核对签名配置里的模型、网关和策略。Codex 首次启动写入的屏幕阅读器检测标记可随产品更新。门户发起的任务遇到多个可选模型时，从本机菜单完成选择。

设备授权页和「使用指引 → 数据去向」展示当前成员获准使用的模型。通过 `YUE_PROCESSING_OPERATOR` 登记工作台处理主体，主模型使用 `YUE_MODEL_PROCESSOR`、`YUE_MODEL_PROCESSING_REGION` 和 `YUE_MODEL_PROVIDER_RETENTION`，其他模型使用上面 JSON 中的公开说明字段。填写已核实的法律主体、实际处理地区、保留范围与期限。企业登记的服务区域独立显示。已有配置可继续启动，缺少的说明字段显示「待企业登记」。门户说明接口只返回当前身份获准的公开信息，凭证和上游地址由运维单独管理。

定价运营员在「销售价格」切换模型，登记销售价格并复核单条路由的异常。网关在预留和派发阶段检查授权，按请求所用模型和已锁定费率结算。单条路由因计量异常暂停时，其他路由可继续提供已授权的服务。

启动首家演练企业时运行 `-demo -init`。需要第二家测试企业时，指定不同的 `YUE_TENANT_NAME` 后再次初始化。演练数据库、签名密钥、登录码和凭证均应由运维分别保管。

会议样例用量显示实际结算的模型。用另一款已授权模型可以完成设备的 CLI 样例，发布组合的验证状态须用清单中锁定的模型完成验收。带计费的发布探针按目标发布模型执行。部署器 v0.65.0 的样例核对读取新版网关返回的模型名，升级时先更新服务端。

「企业发布」从已批准的配置制品读取模型。每个发布固定一个获准模型及其生效价格，平台和企业须授权该模型，兼容性报告须覆盖同一模型、价格及每个平台的签名制品。签发核对和发布列表显示这一组合。更换模型时上传并审批对应配置与报告，再签发新的发布。发布时的模型和价格会随清单签名。CLI 与桌面验收回执都按这一组合检查结算。发布模型停用、失去企业授权或价格变更时，将停止新部署和灰度推进。其他模型的发布可继续办理。

## PostgreSQL 与企业登录

部署配置模板见 [release.env.example](release.env.example)。数据库推荐 PostgreSQL 16。管理端与网关从环境读取相同的 `YUE_DATABASE_URL`，连接远程数据库时建议以 `sslmode=verify-full` 校验证书。服务启动时串行完成版本化数据库迁移。已有 SQLite 演练库在原路径自动升级，SQLite 与 PostgreSQL 各自使用独立数据。

启用企业登录时配置 `YUE_OIDC_ISSUER`、`YUE_OIDC_CLIENT_ID` 和 `YUE_OIDC_CLIENT_SECRET`，并在身份提供方登记回调 `<工作台HTTPS地址>/auth/oidc/callback`。身份提供方需返回经过验证的邮箱。运行 `-init` 时设置 `YUE_ADMIN_EMAIL` 为该企业初始管理员的邮箱。启用 OIDC 后，当前服务只接受 OIDC 门户会话，旧的演练登录码和会话需要重新认证。

从工作台的侧栏或账户菜单进入「管理后台」，默认打开「成员管理」。这里可按姓名或邮箱搜索，也可按角色、部门和状态筛选。创建邮箱邀请或导入 UTF-8 CSV 时，必填列为 `email,display_name`，另支持 `department_id,role`，其中角色可为 `member`、`skill_reviewer` 或 `tenant_admin`。名单先预览，管理员确认后才写入。新邀请会废止同一待接受成员的旧链接。

成员默认可绑定 2 台有效设备。管理员可在成员「管理 → 设备上限」调整为 1 至 10 台，填写原因后可在审计记录核对变更。降低上限时保留已有有效设备，新增绑定须有空余名额。同一次引导的待确认设备可替换其未曾上报心跳的临时绑定。员工在「我的设备」查看本人的使用量。确认绑定和领取凭证会分别核对名额。如果授权确认后名额发生变化，部署器会在该次授权有效期内继续尝试。

员工工作台的设备选择器和「我的设备」仅显示本人绑定的设备。管理员在「管理后台 → 设备管理」按设备名称、编号、成员姓名、邮箱或连接状态查找，也可从成员的「管理 → 查看设备」进入。设备详情保留上次心跳、四层验证结果及各自的时间。撤销时填写原因，已签发的设备及模型凭证失效，未执行的任务取消，变更写入审计。

标准 `GET /api/v1/devices` 按 OpenAPI 返回 `DevicePage`，支持 `member_id`、`online`、`limit` 和 `cursor`。游标绑定身份和筛选条件，修改筛选时从第一页开始。标准撤销请求使用详情响应的强 ETag 作为 `If-Match`，并提供 `Idempotency-Key` 与撤销原因。原门户扩展字段可通过 `Accept: application/vnd.yue.device-legacy+json` 获取。

在「额度与用量 → 成员限额」可设置新成员默认限额。单人邀请或批量导入创建成员时保存当时的默认值，已有成员及已发出的邀请沿用原限额。企业预算、个人限额和申请按企业计费时区的自然月办理。「本月」只影响当月，「下月起默认」从下月第一天起持续生效。留空表示该层不限额，填 0 停止新模型准入。已在途的预留仍归原月结算，企业钱包余额由账本管理。

申请的办理月份在提交时确定。管理员审批时核对申请版本和目标预算版本，指定最终金额；超过办理月份的未处理申请显示已过期。标准预算 API 使用 `applies_to`、`limit_micro` 和 `If-Match`，可带 `X-YUE-Budget-Period` 核对页面预览的周期。旧版技术验证接口的限额写入作用于原有长期基线，有效的月度规则优先。

管理员在「设置 → 默认技能」从已发布的签名版本选择最多 12 项，每项技能选定一个版本。员工从「我的工作台 → 常用技能」看到符合当前部门权限的选定版本。添加默认技能后，员工可查看输入、产物、文件和联网权限及已声明依赖，选择设备并确认安装。离线设备任务显示等待上线和有效期，完成状态来自设备回执。撤销版本后，管理员可在原列表查看不可用状态并选择替换版本。

设备策略合并可见默认技能和已批准发布锁定的技能。同一技能以签名发布锁定的版本为准。通过标准 `GET /api/v1/skills` 可按名称、简介、标签、发布者、分类和部门搜索，默认每页 20 条。技能卡片扩展字段使用 `Accept: application/vnd.yue.skill-directory+json`。

管理后台的「额度与用量」提供企业钱包、成员限额和预算审批，金额沿用人民币账本。「组织设置」可修改组织显示名及联系邮箱，并维护部门。企业编号用作后台审计和标识，请在联系支持时提供。「单点登录」显示当前服务的认证状态和回调地址，凭据通过服务端环境配置。

设置 `YUE_SMTP_HOST` 与 `YUE_SMTP_FROM` 后，后台通过 TLS SMTP 投递邀请。默认使用 587 端口和 STARTTLS，支持通过 `YUE_SMTP_TLS_MODE=implicit` 使用隐式 TLS。中断后的重试沿用同一条单次邀请。未配置 SMTP 时，管理员可借助「待接受邀请」复制链接并通过企业邮箱分发。

员工打开邀请后，使用受邀邮箱对应的企业账号登录。身份服务会收到账号选择请求。选错账号时，从邀请页重试。已使用、过期或撤销的链接会提示普通登录或请管理员重新发出邀请。需要管理员协助时，提供页面显示的错误码和追踪号。员工接受邀请后直接进入「使用指引」，按设备平台选择安装包并取得部署接续码。

在 OIDC 模式下，`-add-finance <企业ID>` 从 `YUE_FINANCE_NAME`、`YUE_FINANCE_EMAIL` 获取独立财务账户的信息。演练登录码模式继续使用 `YUE_FINANCE_CODE`。

## 安装包签名与分发

在同一源提交的两个干净检出中分别运行 Windows 和 macOS 签名构建。两台机器使用 Go 1.26.2 和 Python 3.9 或更新版本，环境均设置为同一个离线根公钥 `YUE_TRUST_ROOT`。构建产物会嵌入该公钥。构建输出使用新目录，全部校验通过后才将文件移入该目录。

在 Windows Bash 使用 Windows SDK SignTool 和 NSIS。代码签名证书由企业配置在签名用户的 `My` 存储区。通过环境给出 `YUE_WINDOWS_CERT_THUMBPRINT`、`YUE_WINDOWS_TIMESTAMP_URL`（HTTPS RFC 3161）以及可选 `YUE_SIGNTOOL`。若命令名为 `python`，设置 `YUE_PYTHON=python`。

```bash
./packaging/build.sh --release --target windows --output-dir /path/to/windows-release
```

构建签署部署器、嵌入 Setup 的卸载器、Setup 自身和 Windows 服务端，并核对可信签名身份与时间戳。可以在干净的测试账户用 `tests/native_preview.py --verify-signed --trust-fixture <隔离签名演练目录>` 检查实际安装后的部署器和卸载器。测试门户需要安装包内置根签发的演练清单。[Microsoft SignTool](https://learn.microsoft.com/en-us/windows/win32/seccrypto/signtool) · [NSIS 卸载器签名回调](https://nsis.sourceforge.io/Docs/Chapter5.html#uninstfinalize)

在 macOS 使用 Xcode 命令行工具，配置 `YUE_MAC_SIGN_IDENTITY`（Developer ID Application）、`YUE_MAC_TEAM_ID` 和已保存在钥匙串中的 `YUE_MAC_NOTARY_PROFILE`。

```bash
./packaging/build.sh --release --target macos --output-dir /path/to/macos-release
```

构建核对 Apple 芯片和 Intel 应用的签名团队，读取公证状态并装订票据，重新解包最终 ZIP 后执行签名、公证票据与 Gatekeeper 检查。服务端二进制另行核验 Developer ID 签名。启动器使用 Apple Events 向 Terminal 打开界面，首次启动时由实际员工账户完成系统授权。若 Terminal 启动请求失败，复制错误框中的命令，在「终端」里执行。排查时可把错误码 `YUE_LAUNCH_TERMINAL` 提供给企业 IT。[Apple 公证文档](https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution) · [Apple Events 权限](https://developer.apple.com/documentation/bundleresources/entitlements/com.apple.security.automation.apple-events)

原生构建输出带 `release-evidence.json`，其中记录源提交、公开签名身份、内置根的指纹和各制品 SHA-256。对签过名的 Windows 和 macOS 包分别运行原生 smoke，并在实际员工账户验收 macOS Finder 首启后，再从同一源提交的两个输出目录合并。合并会重新核对制品字节、源提交和内置根，保留两份构建证明。

```bash
python3 packaging/assemble-release.py --windows /path/to/windows-release \
  --macos /path/to/macos-release --output /path/to/portal-downloads
sha256sum /path/to/portal-downloads/SHA256SUMS.txt
```

部署时将审批通过的清单 SHA-256 设置到 `YUE_DOWNLOADS_SHA256`，然后使用 `-downloads /path/to/portal-downloads` 启动管理端。管理端启动时交叉核对清单、两份原生构建证明、源提交、根公钥指纹、签名身份和公证编号，并逐个核对三个安装包的实际摘要与大小。正式下载要求两份证明来自同一源提交，且包与证明一致。下载使用验证时读取的字节。系统签名和公证由上方的原生构建步骤验证。更新门户安装包集合时，变更清单配置并重启管理端。

正式门户中，员工使用「使用指引」获取绑定当前账号、企业和平台的下载入口及 SHA-256。对应平台需有仍可部署的批准发布，发布引用的安装包版本、摘要和大小须与门户安装包一致。撤回最后一条匹配发布后，旧链接的新下载和断点续传立即失效。设备任务按独立的灰度分组派发。尚未批准发布时，可使用企业 IT 提供的安装包并领取接续码完成设备绑定。演练门户可直接使用候选包。

正式下载开始时，门户将归档的 SHA-256 固定在本次部署记录，并用它作为 HTTP ETag。安装包目录切换后，旧链接只在原摘要仍匹配时可用。员工可在原引导中为新包发起新部署，原记录仍可按部署编号查询。升级前无摘要的旧下载需先重新完整下载，后续才可续传。设备绑定时有门户下载记录且部署器版本仍一致的，派发、重试、签名计划和制品下发均核对该摘要。没有门户记录的 IT 分发设备沿用版本、平台及系统构建校验。配置和技能回退继续按已批准发布的范围校验。门户摘要记录用于关联下载和派发，安装文件的签名由各平台原生工具核验。

## 企业签名和密钥轮换

正式管理端在 OpenBao Transit 中使用不可导出的 Ed25519 密钥签发任务租约、发布清单和技能清单。启用默认的 `transit/` 挂载点。为管理端分配仅有 `transit/sign/<密钥名>` 写入权限的短期凭证，由企业密钥代理续领并更新 `YUE_TRANSIT_TOKEN_FILE` 指向的文件。OpenBao 地址经 HTTPS 访问，服务账户须信任该地址的证书。发布管理人员通过独立账户创建和轮换密钥，读取各版本的公开密钥。[OpenBao Transit API](https://openbao.org/docs/api/secret/transit/)

在隔离的签名主机上生成离线根。将输出的 Base64 公钥提供给构建和管理端。根私钥留在离线签名主机，由发布负责人按企业制度保管。

```bash
go run ./cmd/yue-trust -seed-file /offline/yue-root.seed init > root.pub
go run ./cmd/yue-trust -seed-file /offline/yue-root.seed -manifest trust.json sign > signing-trust.json
```

在 `trust.json` 填写以下内容。时间使用 UTC 对应的 Unix 秒，`portal_origin` 与管理端 `-public-url` 一致，末尾省略斜线。公钥使用 Ed25519 的原始 32 字节 Base64，从 Transit 指定版本读取。

| 字段 | 值 |
| --- | --- |
| `schema_version` | `1` |
| `portal_origin` | 工作台公开 HTTPS 地址 |
| `sequence` | 正整数。每次续签、换钥或撤销都递增 |
| `not_before_unix`、`expires_unix` | 生效时间和到期时间。到期前签发下一份清单 |
| `active_public_key` | 当前允许签发的 Transit 公钥 |
| `verify_only_public_keys` | 仍需验签的历史公钥数组，可为空，最多 16 把 |

管理端配置 `YUE_TRUST_ROOT`、`YUE_SIGNING_TRUST_FILE`、`YUE_TRANSIT_ADDRESS`、`YUE_TRANSIT_KEY`、`YUE_TRANSIT_KEY_VERSION` 和 `YUE_TRANSIT_TOKEN_FILE`。启动会发起一次受限签名并按清单公钥验签。清单到期、管理端使用旧序号或同一序号出现不同内容时，服务停止签发新的任务和制品。网关入口无需加载签名材料。

1. 迁移旧客户端时，第一份信任清单包含设备当前固定的公钥。先用原密钥继续签发，分发内置根的新版部署器，并在工作台核对员工设备升级。受控导入原发布密钥时使用企业批准的 Transit 导入流程。升级保留现有设备绑定。
2. 预建或轮换 Transit 密钥。用离线根签发更高序号的清单，切换活动公钥，并把仍需回退的旧签名公钥列入仅验签清单。用新的清单和 Transit 版本更新管理实例。数据库记录已接收的最高序号，仍运行的旧配置实例会停止签发。
3. 停用旧公钥前，按需要重新审核并签发仍要安装的技能和发布清单。签发更高序号的清单，从历史公钥数组移除旧钥。设备拒绝安装只由该旧钥签署的制品。已安装制品的停用使用现有撤回和设备任务流程。
4. 轮换离线根本身时，用旧根签发更高序号的过渡清单，再用新根对同一清单加签。发布过渡清单后，把门户根公钥与批准的安装包切换为新根。两代部署器可以在同一门户继续同步。设备升级完成后，用新根单独签发下一份清单。若旧根已失陷，应通过企业的平台签名渠道优先分发内置新根的安装包。

```bash
go run ./cmd/yue-trust -seed-file /offline/new-root.seed -manifest trust.json \
  -add-to signing-trust.json sign > signing-trust-transition.json
```

从 v0.8.2 或更早版本升级后，如之前签发的短期上传或导出链接仍在使用，请在门户重新获取链接。后续轮换发布签名密钥时，临时链接继续使用其独立密钥。

## 本机预检

Windows 安装器面向 Windows 11 原生 x64，运行在员工登录账户中。Setup 在写入应用目录和注册表前检查系统及账户，静默安装遇到不支持的环境返回退出码 5。交互安装可从完成页打开部署器，静默安装后可从开始菜单打开。部署器的 `probe` 子命令以 JSON 输出本机预检，仅报告账户类别、状态目录范围、程序及系统架构、构建号、空间和受管运行包状态。预检可用于尚未创建的状态目录。若报告切换待恢复，请以员工身份打开部署器完成恢复。[NSIS Modern UI](https://nsis.sourceforge.io/Docs/Modern%20UI%202/Readme.html)

独立预检结果 `candidate` 表示本机基础检查通过。正式安装任务核对当前签名清单里的构建号、原生架构和部署器版本后，才报告该组合 `supported`。业务就绪仍由安装、启动、工具回传和批准样例四层证据确认。

## 网络诊断和本机样例

部署器菜单的「网络诊断」分别检查管理端 `GET /api/v1/health` 与网关 `GET /gateway/v1/health`。绑定前可在已安装设备上使用以下命令检查企业给出的门户地址。此操作仅探测指定门户，且不创建本机状态目录。绑定后去掉 `-portal` 和地址运行，分别输出门户和已配置网关的 JSON 结果。

Windows 默认安装位置的 PowerShell 命令

```powershell
& "$env:LOCALAPPDATA\Programs\YUE Workbench\YUE-Workbench.exe" -portal https://workbench.example.com network
```

macOS 将应用放入「应用程序」后的终端命令

```bash
"/Applications/YUE Workbench.app/Contents/MacOS/YUE-Workbench" -portal https://workbench.example.com network
```

部署器优先读取 `HTTPS_PROXY`、`HTTP_PROXY` 和 `ALL_PROXY`，沿用 `NO_PROXY` 的绕过配置。未指定代理地址时，读取 Windows 当前用户与 WinHTTP 静态代理，或 macOS 的系统静态代理和例外。部署器启动的 CLI 使用同一套静态地址及绕过设置。修改系统代理后重新启动部署器。官方 Codex 桌面客户端由本机策略独立配置。[Windows 代理配置](https://learn.microsoft.com/en-us/windows/win32/winhttp/setting-wininet-proxy-configurations-in-winhttp) · [macOS 代理设置](https://support.apple.com/en-euro/guide/mac-help/-mchlp2591/mac)

企业网络若依赖 PAC 或自动发现，请由 IT 提供该部署器可用的明确代理地址。固定版 Codex 使用 HTTP 或 HTTPS 代理访问模型网关。部署器按系统信任配置校验证书，诊断显示直连或代理、服务状态、时钟偏差与错误码。可以分别排查 DNS、超时、代理认证、代理拒绝、证书信任、证书域名和证书有效期。

就绪响应包含服务自身的 UTC 时间。部署器计入请求往返时间，并在门户明确偏差超过两分钟时提示 `CLOCK_SKEW`。同步系统时间后重新绑定或同步设备任务。部署器在设备授权、同步策略及签名发布下载前检查门户就绪状态。网关健康检查单独报告，门户处于故障状态时也能诊断本机已配置的独立网关。旧版就绪端点仍可识别服务，其时钟显示为未核对。

服务探测只读取角色标记、存储可用性和基本网关配置状态。模型权限、服务政策、预算和用量继续在实际模型请求中检查。「验证会议样例」经本机确认后使用已安装的会议纪要技能及有效模型凭证，经网关执行并计量。门户暂时不可用时，本机仍可使用独立网关。网关故障会显示网关不可用，原有产物保存在设备上。模型凭证缺失或过期时，在门户可用后执行一次「同步设备任务」恢复凭证。

样例通过时会记录官方 Codex 启动和流式完成回执。部署器分别核对速记读取与纪要写入的工具调用 ID，再比较写入回执与本机文件的 SHA-256，并检查必需字段。样例未通过时，任务区分协议回执异常、模型失败、超时、工具失败和产物不符。已安装运行包的状态依据本机文件校验。

样例请求通过 `X-YUE-Sample-Run` 关联本次用量，沿用正常的模型准入和账本。受管任务使用本任务编号，本机主动验证生成新的编号。部署器用设备管理凭证读取已批准网关上的该设备用量回执。回执仅包含本次样例的请求数、已结算数和微元金额。门户首页展示当前设备最后一次带有账本记录的样例用量。

业务验收需要本机产物通过检查，并且本次样例的请求全部结算。回执未确认时显示 `SAMPLE_USAGE_UNCONFIRMED` 并保留产物。同步设备或再次选择「验证会议样例」会先核对现有样例的配置摘要、文件摘要和用量，沿用原有模型请求。升级既有部署器后，可在门户可用时同步一次，登记与企业策略一致的网关。

## 首次部署引导和部署漏斗

签名发布、单独安装运行包、配置修复和受管回退会在本机确认前展示已验签的计划。部署器读取签名清单和需要核对的小型配置制品，显示发布版本、模型和价格、预计下载量、受管字段及将同步或移除的技能。运行包与技能在确认后下载。配置在预览后被改动时，部署器保留本机内容并返回 `CFG_CONFLICT`。员工需要重新核对新的计划。计划中的复用运行包须在执行前再次通过本机摘要校验。该发布的计费探针也会在确认前显示锁定的模型和价格版本。

员工在「使用指引」选择设备平台，下载对应的安装包并复制接续码。在部署器选择「首次部署引导」，填入门户地址和接续码。预检通过后在浏览器看设备信息并核对一次性设备授权码。CLI 演练可用 `YUE-Workbench -portal <门户地址> onboard`，接续码从交互输入读取。已有企业安装包也可使用同一引导。

同一账号、浏览器和平台在绑定前会打开同一次部署。接续码有效期覆盖签发当天和下一个 UTC 自然日。过期时回原浏览器再次打开即可取得同一尝试的新码。一台设备完成绑定后，可显式为另一台设备发起。首次授权令牌已经签发且设备尚无回执时，可重新确认同一尝试，服务器撤销上次未确认的设备令牌。

预检遇到阻断时，在部署器或平台指引复制部署编号，交给企业 IT。部署编号用于查找记录，接续码用于本机上报。收到预检回执后，员工在平台指引点「刷新进度」可看到当前结果、错误码和下一步。管理员在「部署漏斗」点「按编号查找」，可核对首次错误、当前结果、绑定设备、分配发布和最近核验发布，再打开设备任务。已有尝试仍保留历史阻断。升级前的记录可能缺少最后一次预检的准确时间和错误码，再次上报后显示最新结果。

「部署漏斗」按首次下载或预检的上海时间日期分组。同期邀请按成员去重。装包、CLI 运行验证及 CLI 样例通过分别使用签名任务和设备回执。首次真实使用来自 CLI 样例通过后的同设备非演练路由实际结算，带样例关联标记的请求单独统计。已开始且符合已批准版本支持条件的设备尝试构成 CLI 自助成功率分母，全部发起构成 CLI 激活率分母。桌面版单独验收。安装器在打开部署器前被系统拦截时，已下载记录保留为未收到预检回执。

近 7、30、90 天以及累计 CLI 自助部署均展示有效样本、成功次数和 Wilson 95% 置信区间。累计统计独立于日期筛选。正式环境累计至少 100 个有效样本后，系统按原始计数判断观测成功率是否达到 98% 运营目标。区间描述样本的不确定性。演练库单独使用，演练界面显示样本统计并标明演练数据。[NIST 比例置信区间](https://www.itl.nist.gov/div898/handbook/prc/section2/prc241.htm)

阻断、不支持、任务失败、员工取消和人工介入记录保留在原尝试。企业管理员可登记人工代装或管理员介入及原因，完成验证由任务、设备和账本提供证据。有介入或员工取消记录的尝试独立于自助成功。预检上报系统、架构、构建、部署器版本、错误码、账户类型和门户连接类别。账户类型和连接类别使用固定枚举，演练环境例如员工账户与直连。先升级服务端，再分发 v0.41.0 部署器。接续码只用于本次部署的上报及关联，绑定仍经成员身份与设备授权码确认。

设备绑定后，员工可在首次部署引导刷新状态，查看等待分配、等待模型授权、等待设备同步、待样例或需要重试。等待分配及失败时可复制部署编号交给企业 IT。发布运营员在启动或扩大灰度时按设备名、成员或设备编号搜索，选择当前可部署的设备。门户检查系统构建、架构、安装包摘要、成员模型权限、技能范围和现有任务。跨页选择会保留。提交与领取任务时重新检查权限，单个成员被撤销时可恢复其授权后重试该设备。

「使用指引」按平台显示安装包来源、当前部署器适用的企业获准构建号和 Codex 运行包大小。尚待批准时，员工可先获取接续码和连接设备，交由企业分配发布。浏览器提供可分别复制的工作台地址和接续码。

导引端点包括 `GET /api/v1/deployment-options`、`POST /api/v1/deployment-attempts`、`GET /deployment-download/{id}` 和 `POST /api/v1/deployment-precheck`。前三项使用门户会话，安装包接续按成员限制访问。平台选项和本机预检使用相同的发布校验。预检使用接续码作为 Bearer，发起设备授权时通过 `X-YUE-Deployment-Code` 关联。管理员通过 `GET /api/v1/tenant/deployment-funnel` 读取统计与最近 100 次记录，通过 `POST /api/v1/tenant/deployment-funnel/{id}/assistance` 追加介入记录。

## Codex 桌面企业网关

企业 IT 使用员工账户通过批准的系统渠道部署官方 Codex 桌面版。Windows 采用 Microsoft Store 或企业 MDM。macOS 的探测以官方 Codex CLI 的应用标识与 Apple 签名团队核对标准位置的应用。部署器菜单中的「检查 Codex 桌面配置」显示安装观察、配置匹配与待验收状态。可用 `desktop-probe` 取得同样的 JSON 结果。[OpenAI Windows 部署](https://learn.chatgpt.com/docs/enterprise/windows-deployment) · [Codex macOS 安装发现](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/cli/src/desktop_app/mac.rs)

1. 在 IT 指定的员工账户完成 YUE 设备绑定，执行企业配置任务和同步。桌面配置采用同一企业批准的模型网关、Responses 协议和设备现有的限定用途模型凭证。
2. 选择「检查 Codex 桌面配置」。可配置时，退出 Codex 桌面和其他配置管理器，选择「应用桌面企业配置」，核对显示的路径、模型与网关后确认。对应命令为 `desktop-configure`。默认目标为 Windows 的 `%USERPROFILE%\.codex\config.toml` 或 macOS 的 `~/.codex/config.toml`。[OpenAI 企业网关连接指南](https://learn.chatgpt.com/docs/enterprise/connect-to-a-gateway)
3. 部署器验证合并后的 TOML，保留原配置字节和注释，记录前后摘要后以同目录临时文件写入。Windows 将原文件的 DACL 应用到临时文件。已有个人模型、选定的 profile、受管字段变化或确认过程中发现并发编辑时，交由 IT 核对，选择唯一配置负责人。应用后可用 `desktop-probe` 确认 `profile=configured`。[Microsoft 文件安全描述符接口](https://learn.microsoft.com/en-us/windows/win32/api/aclapi/nf-aclapi-setnamedsecurityinfow)
4. 由试点员工重新启动官方桌面客户端，按企业要求完成登录。核对已启动版本和选用的企业 provider，按下方步骤验证桌面会议样例。

需走 IT 审核流程时，可导出单独的配置草稿，或对已批准的隔离路径使用 `-desktop-config <绝对路径>`。导出命令在目标不存在或与导出内容匹配时可执行。

Windows 命令提示符

```bat
"%LOCALAPPDATA%\Programs\YUE Workbench\YUE-Workbench.exe" desktop-profile > yue-desktop.review.toml
```

macOS 终端

```bash
"/Applications/YUE Workbench.app/Contents/MacOS/YUE-Workbench" desktop-profile > yue-desktop.review.toml
```

应用或导出的 `auth.command` 为部署器绝对路径。Codex 启动该命令后通过子进程管道读取模型凭证。助手每次核对配置路径、企业网关、设备和模型凭证有效期，从 Windows Credential Manager 或 macOS Keychain 读取凭证。助手独立于同步进程，凭证续期由部署器同步。

撤回桌面接入时选择「恢复桌面配置」或运行 `desktop-restore`。该操作使用配置收据定位工作台应用的字段，保留原配置和同文件后续可核验的个人设置。曾由 IT 手工应用的配置由原负责人恢复。卸载时选择「清理受管内容」也会尝试恢复工作台应用的桌面配置。遇到收据与实际文件不符时保留当前文件并报告需核对。

测试可用 `-desktop-config <绝对路径>` 指定隔离的 `config.toml`。桌面客户端仍按自身配置机制加载文件。

### 桌面会议样例

1. 安装批准的会议纪要助手。在部署器选择「准备桌面会议样例」，或运行 `desktop-sample`。该步骤准备独立目录和 20 分钟内可用的验收编号。
2. 在部署器选择「在 Codex 桌面打开会议样例」，或运行 `desktop-launch-sample`。部署器核对当前账户默认配置、样例目录及其项目配置摘要，再通过系统把这个目录交给官方 Codex 桌面。Windows 指定官方应用包，macOS 指定已验签的应用路径。若系统未接受打开请求，可在 Codex 桌面手动打开准备步骤显示的目录。信任目录后，在新会话提交 `验收提示.txt` 全文，按提示允许样例读取速记及写入纪要。核对流式回复、工具调用和生成的纪要。[Codex Windows 启动实现](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/cli/src/desktop_app/windows.rs) · [Codex macOS 启动实现](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/cli/src/desktop_app/mac.rs) · [Windows 官方应用包选择](https://learn.microsoft.com/en-us/uwp/api/windows.system.launcheroptions.targetapplicationpackagefamilyname)
3. 返回部署器选择「核对桌面会议样例」，或运行 `desktop-check-sample` 取得 JSON。部署器核对原桌面配置、技能版本、工具回执、文件摘要和至少三笔结算。选择「提交桌面验收回执」，或运行 `desktop-submit-sample`，确认上传摘要。工作台封存本轮桌面样例，并在「我的工作台」显示待管理员见证。
4. 由本企业另一名管理员进入「管理后台 → 桌面验收」，查看提交的系统版本、纪要摘要及结算。实际见证后填入 Codex 桌面版本、见证记录编号和复核说明，可登记见证通过或退回重测。见证材料保存在企业批准的验收记录中，工作台接收编号和摘要。系统构建、部署器或发布组合变更，以及发布或技能撤回时，该回执显示需重新验收。

验收提交需要服务端、模型网关和部署器均更新至 v0.37.0，并同步设备。旧版生成的样例可保留在本机，重新准备样例可取得能被服务端识别的独立桌面计量记录。

样例目录使用 Codex 受信任的项目级 MCP 配置，模型和凭证继续使用用户级企业配置。设备用管理凭证登记验收编号。网关仅将本设备当前有效编号对应的模型请求计入样例，费用沿用企业计量规则。过期或重新准备后，请在新的会话使用新的样例提示。[Codex 项目配置](https://learn.chatgpt.com/docs/config-file/config-advanced#project-config-files-codexconfigtoml) · [Codex MCP 说明](https://learn.chatgpt.com/docs/extend/mcp)

## 技能发现和版本验证

设备同步时使用当前固定版本 Codex 的本地 stdio `skills/list` 检查工作区。部署器核对受管技能的已签名文件清单、入口路径和启用状态。门户分别显示文件安装、Codex 发现和样例验证。宿主报告禁用时显示「Codex 未发现」，查询不可用时显示「发现待验证」。

自动发现待验证时，设备所有者可先在该设备的 Codex 工作区核对技能，再到技能详情选择「确认 Codex 已发现」。记录包含设备、已观测版本、摘要、确认人及时间，证据类型为 `manual_evidence`。技能卡片分别展示人工发现和业务样例结果，自动发现指标使用设备回执。系统构建、运行包、部署器、配置或技能摘要发生变化，技能被移除，或宿主返回明确的观察结果时，系统按新的本机状态重新核对。管理员可查看本企业的发现证据和 `skill.discovery.confirm` 审计。

人工确认通过 `POST /api/v1/devices/{id}/installations/{skill}/manual-discovery` 提交 `skill_version_id`、`observed_digest` 和 `witnessed`，并按门户规则提供幂等键。安装清单用 `evidence_type`、`verified_at` 和 `evidence_member_id` 返回人工证据。确认只用于当前设备所有者可见的已发布技能。

会议纪要样例仅为清单明确引用该批准样例的技能版本记录自动通过。成功需要同版本入口已被发现、本机纪要通过核对，以及网关结算记录属于同一技能版本。更换技能后使用新版本取证。已有发布的清单和签名沿用原版本，旧清单如未引用批准样例，仍可查看安装和宿主发现状态。

资料摘要助手安装后，在部署器选择「验证资料摘要样例」，或在终端运行 `verify-document` 子命令。可附加当前获准的模型名称。确认后，官方 Codex 通过本机验收工具读取合成的 `项目资料.md` 并写入新的 `资料摘要.md`。部署器核对两次工具回执、产物 SHA-256、关键要点和待核实事项。已签名的原版企业模板同样可运行该样例。

资料摘要使用独立的样例编号和技能版本结算。全部请求结算后，在部署器再次同步，技能中心显示「样例已验证」。如果结算还在确认中，保留产物并继续核对原请求。文件或已安装技能变动后，下次同步会按当前文件重新核对证据。部署漏斗、签名发布和桌面见证继续使用会议纪要样例。

## 设备策略与任务协议

集成方通过设备 Bearer 凭证访问 `GET /api/v1/devices/{id}/policy`，并发送 `Accept: application/json`。响应给出当前受管发布和配置引用、获准模型及可见默认技能。管理端在受管内容或签名信任变化时递增该设备的策略版本，重复读取保持同一版本。部署器另用经设备授权的 `runtime-policy` 读取运行信息及签名清单。

请求 `POST /api/v1/devices/{id}/tasks/lease` 时发送 `supported_schema_versions: [1]`，可指定 0 到 25 秒的等待时间。签名覆盖 JCS 规范化的任务载荷及策略版本。载荷中的 nonce 对应任务、租约代数和签发时的截止时间，部署器核对设备登记摘要及租约信息后再执行。被替换的策略会让已签发的 OpenAPI 租约在下一处续租时停止推进。

升级时先更新管理端，再分发新版部署器。现有旧部署器保留原策略和租约格式，新版对有受管引用的标准动作使用 OpenAPI 租约。工作台演练样例和部分旧操作通过部署器协商的专用任务格式交付，通用 OpenAPI 客户端收到 `TASK_PROTOCOL_REQUIRED`。

在原员工账户覆盖安装后，选择「同步设备任务」。门户保留设备绑定、已应用发布和旧任务，并显示当前部署器版本。部署器版本或系统构建与当前发布不匹配时，发布显示待验收。管理员可为原设备分配匹配的新发布，由员工同步并运行新的 CLI 会议样例。样例回执绑定本次运行的部署器、系统构建、发布、配置和技能。旧纪要与账单继续可查。

员工可从「我的设备」点「更新部署器」。门户按设备登记的平台、架构和系统构建查找更高版本的批准安装包。尚无对应批准时显示等待状态，企业自行分发时提示联系 IT。正式升级链接限定设备所属员工，并提供该包的 SHA-256。首个下载请求固定该设备和版本的摘要，后续请求重新核对发布状态。撤回或更换归档后，旧链接拒绝继续下载。设备上报新版部署器后，后续发布按该版本的门户下载记录核对摘要。覆盖安装沿用原绑定和状态目录，升级下载单独记录，首次部署统计保持原口径。

新版心跳报告四层验证状态和实际观测时间，发送序号保存在本机设备状态。服务端只用新序号的有效观察更新设备状态。完全相同的心跳重试会返回当前策略版本和待处理任务数，设备上线时间仍以最近一次新观察为准。设备接收新版心跳后，继续使用带序号的心跳和任务回执。

事件序号按任务递增，跨租约接续。领取租约时返回 `X-YUE-Task-Event-Sequence`，值是服务端最后确认的序号，新任务为 0。部署器将事件 ID、序号和结果写入本机 journal 后再发送，收到确认后清理待发送记录。服务端拒绝旧租约、跳号、状态倒退和同一 ID 的不同内容。员工和授权运营人员可从门户查看历史，设备 Bearer 凭证可读取该设备自己的任务事件。

从 v0.29.0 开始，部署器在本机保存任务目标、完成时间和与动作有关的本机证据。重新取得同一任务的签名租约后，先核对受管配置字段、固定运行包、技能或样例，核对通过后补报原完成时间。若受管证据已变化，任务回执显示「需要人工核对」并保留本机现状。已提交服务端但设备未收到响应时，同步会查回原回执，服务端按原事件编号确认。旧版已写入且缺少证据的任务记录沿用升级前的回执行为。

任务创建和取消返回 HTTP 202 与任务视图。创建需要幂等键，取消同时需要任务详情返回的 ETag。任务列表支持状态过滤和游标分页。旧演练任务仍显示在门户历史，程序如需读取这类记录，可以使用 `Accept: application/vnd.yue.device-legacy+json`。

从「诊断与任务」可以重装当前设备所分配的已批准 Codex 运行包，也可单独修复企业配置。设备校验签名清单和制品摘要，下载授权限定在该任务的制品范围内。修复使用最近一次心跳记录的文件摘要。如果本机文件已发生变化，部署器返回 `CFG_CONFLICT`，用户可重新同步并核对最新状态。修复成功时保留原配置备份。发布暂停时停止下发该发布的独立安装与修复任务。

部署器校验 Codex 归档的大小、SHA-256 和 SHA-512，解压后逐一校验平台目录、运行文件及 Unix 执行权限，再用官方 CLI 自带的版本命令确认。环境预检、设备心跳和启动前均重新检查本机运行包。原有安装通过整包校验时，重复安装任务直接使用该版本。校验失败时，员工可从「诊断与任务」提交已批准版本的修复，修复时原目录保留为 `runtime/.runtime-previous-*`。

运行包下载遇到断流、限流或服务暂时不可用时，同一任务最多尝试三次。每次重试前等待并续查租约。受管发布每次取得新的限任务下载票据，从头写入同一临时位置。进程中断留下的下载文件在下次安装时清理。授权拒绝和摘要不符会停止当前安装。门户的「诊断与任务」显示当前阶段和错误处理说明，`GET /api/v1/tasks/{task_id}/events` 留存下载、等待重试、摘要校验、解压及安装各阶段的时间。

切换前在本机状态目录写入 `runtime/runtime-switch.json`。进程中断后，部署器按磁盘实际状态处理。若当前目录缺失且原备份仍通过整包校验，则恢复原备份。需要重新安装时，从门户领取已批准任务并确认执行。更新 Codex 版本时，维护者可用 Python 3.11 或更新版本从已核对的归档计算新的整包摘要。下例使用 Windows x64 归档，`YUE_RUNTIME_ARCHIVE_SHA256` 为该归档的已批准摘要。

```bash
python3 packaging/runtime-tree.py codex-win32-x64.tgz --windows \
  --target x86_64-pc-windows-msvc --archive-sha256 "$YUE_RUNTIME_ARCHIVE_SHA256"
```

## 制品、签发与灰度

发布运营账号与企业管理员账号独立。使用同一管理端的数据和身份配置运行 `yue-server -add-release-operator <企业ID>`。OIDC 模式配置 `YUE_RELEASE_OPERATOR_NAME` 和 `YUE_RELEASE_OPERATOR_EMAIL`。演练模式配置 `YUE_RELEASE_OPERATOR_NAME` 和至少 18 字符的 `YUE_RELEASE_OPERATOR_CODE`。登录后进入「企业发布」。

先上传本版部署器安装包、官方 Codex 平台包和配置文件，再上传覆盖精确摘要、模型、价格和构建号的验收报告。批准制品后签发发布版本。签发记录含平台范围、技能版本锁和恢复策略；修订时签发新版本。企业发布使用与受管技能相同的服务端签名信任材料，安装器签名和公证分别由平台工具完成。

签发时选择 Windows x64、macOS Apple 芯片或 macOS Intel，为每个系统和架构填写构建号并选择对应的部署器与 Codex 运行包。点击「核对发布」后，服务端校验验收证据，显示每个平台的配置摘要、制品摘要和获准构建号。确认签发时校验刚核对过的内容；配置、价格、制品或审批变更时需重新核对。配置了正式下载目录时，服务端还核对同平台安装包的摘要与大小。

调用 API 时，`deployer_artifacts` 为包含 `os`、`arch` 和 `deployer_artifact_id` 的数组，`os_support` 提供构建号。每个构建号的报告应覆盖同平台部署器、官方 Codex 运行包和配置摘要。`POST /api/v1/platform/releases/preview` 接收签发请求，返回待核对的制品及 `preview_sha256`。调用 `POST /api/v1/platform/releases` 时可通过 `X-YUE-Release-Preview` 提交该摘要，内容与核对时不一致时返回 `412 RELEASE_PREVIEW_CHANGED`。API 支持原有单平台 `deployer_artifact_id` 和直接签发调用。

自 v0.42.0 起，签名清单包含 `release_mode`，取值为 `production`（正式）或 `demonstration`（演练）。发布页显示该值。正式环境在制品审批、发布签发、灰度扩大和恢复时都会重新核对已存验收报告。演练签名清单在正式环境中拒绝分配、派发和下载。旧版清单保留原签名，正式环境按其引用报告、模型、价格和支持矩阵重新核对。依据合成报告的历史清单须用正式证据签发新版本。演练库继续用于演练。

配置制品为 JSON，包含 `schema_version`、`adapter_id`、`model` 和 `sandbox_mode`，可选 `reasoning_effort`。当前适配器标识为 `codex-local-skills`，沙箱模式支持 `workspace-write` 和 `read-only`。会议写入样例需要 `workspace-write`。兼容性报告字段可见 `protocol.CompatibilityEvidence`。合成报告只可用于演练。

内部灰度显式指定 3 至 5 台正式设备。部署器下载已批准的组件，在本机确认后应用受管配置和技能。完成四层验证并上传验收报告后可申请扩大。客户试点至少需要 5 台新增设备。进入 20% 灰度前，至少 5 台客户试点设备必须通过当前发布的 CLI 样例，各已部署系统环境还需独立桌面见证。观察期从本阶段最后一次有效的 CLI 样例通过时间起算，按企业时区将周一至周五计为工作日。灰度进度显示本阶段通过台数、当前阻断原因和最早可扩大时间，提交时重新核验。若已验证的固定设备达到 20% 或全量阶段所需范围，该阶段可提交证据并保留原设备集合。发布暂停期间，现有租约可完成当前安全步骤。发布撤回会作废对应的安装授权。回退只操作已批准且适用于当前设备的配置与技能，继续使用固定版本的 Codex。

发布运营员在「企业发布」选定目标版本，打开「受管回退」。先选择配置、技能或两者，再按设备名、成员或设备编号查找。工作台显示设备最近应用的完整版本或上次局部回退，并说明缺少模型权限、系统构建不匹配或存在待执行任务等限制。提交时填写原因。服务端重查设备状态，状态变化时提示重新查找并核对。回退配置时，成员需要目标模型权限。回退技能时，成员需要对应的技能权限。领取和续租时会重新校验。

局部回退回执会使完整发布的验证失效。运营员仍可从已记录的局部状态提交后续回退。设备在本机确认后执行，并根据实际配置和技能状态重新核验。设备预览接口 `GET /api/v1/platform/releases/{id}/targets` 支持 `rollback_scope`。网页提交回退时携带预览返回的 `expected_release_state`，历史 API 客户端可继续使用原请求字段。审计记录保留当前回退依据、目标发布、设备、范围及理由。

自 v0.38.0 起，正式和演练的灰度批次在进入 20% 或全量前，按累计部署成功的系统、架构与构建号核对桌面见证。每种环境至少有一台批次内设备通过当前发布的 CLI 验证，并由企业管理员复核其最新桌面样例。发布运营员可在「企业发布 → 灰度批次 → 查看进度」查看待见证的环境。版本或环境变化、旧回执失效，或提交新的待审回执后，相应环境需要有效见证才能继续扩大。

进入全量后，「灰度进度」分别显示部署回执和当前 CLI 样例验证。全部目标设备均需通过当前发布的 CLI 样例，新增系统环境也需取得独立桌面见证。最后一份有效证据到齐后，服务端记录完成时间和 `rollout.complete` 审计。详情接口返回 `cli_verified_count` 与完成时的 `verified_completed_at`。旧版已完成批次显示「历史完成 · 待核对」，可根据后续心跳或桌面复核补核证据。

灰度进度的「客户试点」只统计该批次固定的客户试点设备。收到部署任务事件后计入有设备回执。当前发布的 CLI 通过、独立桌面见证、任务失败、曾阻断和人工介入分别计数。关联部署尝试曾报告阻断，或该批次任务取消、过期时，计入曾阻断。人工代装和管理员介入按设备合并。按固定系统构建、预检账户类型和门户连接类别查看覆盖情况，旧记录缺少分类时显示未记录。进入 20% 灰度时固化此刻聚合结果和放行状态，可在企业审计查询 `rollout.pilot_checkpoint`。灰度详情接口通过 `pilot_progress` 和 `advancement` 返回进度与放行条件，演练批次标记为演练数据。PRD 要求的至少 20 台真实设备按项目试点验收记录核定，包含实际权限策略和网络组合的证据。

发布运营员可在「客户试点」选择「导出试点明细 CSV」。文件每台固定试点设备一行，包含生成时间、发布与设备编号、系统构建、预检账户与网络类别、任务结果、CLI 通过时间和有效的桌面回执编号。历史失败与阻断、人工代装和管理员介入各有字段，布尔值以 `1` 和 `0` 表示。`evidence_mode` 标记正式、演练或待核对。下载地址绑定发起导出的企业账号，最长有效 5 分钟。文件快照保留 24 小时，生成与下载均可审计。CSV 只包含验收所需的设备标识和状态字段。

`POST /api/v1/platform/rollouts/{id}/pilot-export` 接收空 JSON 对象和 `Idempotency-Key`，返回 `202` 及下载回执。审计动作 `rollout.pilot_export` 记录发布、批次、导出编号、证据模式和行数。汇总、检查点与下载共用核对口径。导出是生成时的状态快照，归档后可结合试点人员、企业网络与安全策略证据开展项目验收。

失败、取消或过期的最近任务出现在灰度进度的「待处理设备」。环境修复和风险关闭后，发布运营员可填写原因，给原分组的同一台设备重新下发同一签名发布。设备同步后仍需员工确认。重试检查当前灰度状态、设备身份、固定系统构建、版本和现有任务。旧任务与事件保留，客户试点的曾失败、曾阻断和设备回执仍按设备去重统计。顶部灰度进度显示最近任务的状态。

`GET /api/v1/platform/rollouts/{id}` 的 `devices_needing_attention` 返回待处理设备、最近任务编号和是否可重试。`POST /api/v1/platform/rollouts/{id}/devices/{device}/retry` 请求体为 `{"reason":"已修复的情况"}`，使用灰度版本作为 `If-Match`，并提供 `Idempotency-Key`。审计动作 `rollout.device_retry` 记录操作原因与新旧任务编号。

单机管理端默认把制品按企业和 SHA-256 保存在 `-data-dir/artifact-data`。多管理实例配置共享的 S3 桶，使用 `YUE_S3_ENDPOINT`、`YUE_S3_BUCKET`、`YUE_S3_REGION`、`YUE_S3_ACCESS_KEY` 与 `YUE_S3_SECRET_KEY`。保持桶为私有，在备份恢复时同时保留对象与发布数据库。安装时的制品和技能下载经过工作台的短时授权代理，绑定企业、设备、任务和租约代数，撤回后可立即阻止下一次下载请求。发布关联的技能被撤回时，发布同步撤回；企业管理员和技能版本作者可通过短时票据导出已发布原包。

## 平台开通、定价和企业导出

使用 `yue-server -add-tenant-operator <运营企业ID>` 配置平台开通账号，读取 `YUE_TENANT_OPERATOR_NAME`、`YUE_TENANT_OPERATOR_EMAIL` 或演练码 `YUE_TENANT_OPERATOR_CODE`。开通通过 OIDC 邀请首位管理员，新钱包余额为零。开通时登记服务计划、服务区域和 IANA 计费时区，默认为 `Asia/Shanghai`。平台运营可在「企业 → 服务设置」按当前版本修订并填写原因。出现钱包流水、模型准入、月度额度、额度申请或月账单后，计费时区锁定。服务区域是企业登记信息，实际处理位置由获准的模型路由和企业数据处理协议决定。暂停企业会阻断新模型准入和设备任务，保留账单与导出。关闭会撤销设备并保留历史财务记录。已有多企业成员可在门户切换企业，会话随之轮换，设备绑定另由本机管理。

设置 `-add-pricing-operator <运营企业ID>` 及 `YUE_PRICING_OPERATOR_NAME`、`YUE_PRICING_OPERATOR_EMAIL` 或 `YUE_PRICING_OPERATOR_CODE`，单独授权登记定价。新价格在指定时间生效，现有预留按准入时保存的单价结算。发布版本中的计费验收需覆盖当前有效版本。

企业管理员可从「企业导出」下载成员、用量、安装清单、审计 CSV 和技能源包 ZIP。财务角色可导出用量。文件限 64 MiB，可通过时间条件缩小范围。文件保留 24 小时，下载链接最长 5 分钟，并绑定申请时的企业与账户。

「账单明细」按成员、模型、准入日期和状态查询。管理员和财务查阅本企业账单，普通成员查阅本人账单。门户日期按企业计费时区解释，截止日期含当天。费率、成员和部门使用准入时的记录。详情包含请求编号、token 拆分、原扣费、逐笔费用更正和净扣费。钱包调整正值为返还，负值为补扣，净扣费等于原扣费减去钱包调整。待核对请求的扣费留空，原预留可在详情查看。用量 CSV 同步提供调整合计和净扣费。

接口调用可用 `GET /api/v1/tenant/usage` 并发送 `Accept: application/json`，返回配套 OpenAPI 的 `UsageRecordPage`。支持 `member_id`、`model_id`、`start_at`、`end_at`、`state`、`limit` 和 `cursor`。`start_at` 和 `end_at` 使用 UTC，包含开始时点、排除结束时点。也可传 `start_date` 或 `end_date`（`YYYY-MM-DD`），由服务器按企业计费时区解释且包含截止日期当天。同一边界只接受一种格式。游标绑定当前账户、企业和筛选条件。`GET /api/v1/tenant/usage/options` 返回当前身份可用的筛选项，`GET /api/v1/tenant/usage/{id}` 返回逐笔更正。旧接口的字段可通过不指定 `Accept` 继续读取。

### 月度账单

管理员和财务可读取本企业月度账单。账期从企业计费时区的月首开始，在下一月月首结束。网关在准入事务内保存该月和当时的价格，后续结算沿用准入月份。账期响应同时给出时区和 UTC 边界。财务先保存「暂结」，按已处理、待核对和费用更正分组核对。月底结束且账本校验通过后，财务可确认关账。关账前如果收到新的用量或更正，先保存新的暂结再重试。待核对请求单列数量和原预留，原扣费和净扣费留空。

关账后收到可信计量或发生费用更正时，「有新增账务」提示财务保存并关账一个修订版本。旧版本与对应 CSV 保留原有金额、状态及关联流水。费用更正按原请求归属月列示，充值及其调整在钱包流水核对。已经人工结算的请求收到迟到计量时，修订版可记录新计算额，客户原扣费由既有入账及调整决定。

月单接口位于 `/api/v1/tenant/monthly-bills/{month}`。详情使用 `/versions/{version}`，可按 `section=settled|pending|corrections` 切换，并通过 `cursor` 翻页。各组可从末尾加 `/download` 的接口下载该版本 CSV。财务通过向 `/versions` 提交 `action`、`expected_version` 和 `reason` 保存版本。动作接受 `draft` 或 `close`，首次暂结的预期版本为 0。变更沿用门户权限、CSRF 和 `Idempotency-Key`。

可选计量回执入口读取 `YUE_METERING_SOURCE` 和至少 32 字符的 `YUE_METERING_KEY`，用途独立于平台、模型和设备凭证。回执必须匹配原请求保存的模型路由和适配器版本 `openai-responses-text-v1`。服务调用须使用独立凭证、UTC 发送时间和一次性 UUID，回执匹配准入请求与上游尝试编号。直接转发和独立回执共用同一 PostgreSQL 账本。

## 异常用量与路由恢复

「财务核对」按进入队列的时间显示本企业待核对请求。超过 10 分钟显示预警，超过 24 小时列为人工升级。网关日志按相同口径报告数量。财务优先用请求编号和上游尝试编号查找供应商账单或计量证据。有可信终止用量时，优先通过既有计量入口回传。

最终无法取得可信终止用量时，财务可记录复核证据文件的 SHA-256、原因和客户扣费微元数。金额可以为 0，最高为原预留。提交后按原准入月份释放预留并登记实际扣费。人工复核、钱包流水与审计一同入库。迟到的可信用量单独保存，原结算金额保持可追溯。确需更正时，使用引用原流水的财务调整。

定价运营员在「销售价格」查看当前暂停的模型路由和关联请求。相关请求已关闭且相关企业账本通过校验后，可用重新认证报告的 SHA-256 和原因登记恢复。报告应覆盖当前端点、适配器、价格、输入和输出上界，以及多轮工具回传与费用校验。提交绑定当前暂停记录、配置摘要和生效价格，新异常或配置变更会要求重新核对。分开部署管理端和网关时使用同一模型路由配置。网关独立检查企业的准入状态。

门户使用以下服务扩展。变更接口沿用会话、CSRF 和 `Idempotency-Key` 约定。

| 接口 | 用途 |
| --- | --- |
| `GET /api/v1/tenant/billing-reviews` | 财务查询本企业待核对请求。可用 `status=reviewed` 查询人工复核记录，或用 `request_id` 精确查询。 |
| `POST /api/v1/tenant/billing-reviews/{id}/resolve` | 财务提交 `charge_micro_cny`、`evidence_sha256` 和 `reason`。金额使用十进制字符串。 |
| `GET /api/v1/platform/billing-route` | 定价运营读取路由状态、当前配置摘要、生效价格和最近一次认证。 |
| `GET /api/v1/platform/billing-route/incidents` | 定价运营核对当前暂停相关的请求状态和金额。 |
| `POST /api/v1/platform/billing-route/revalidate` | 定价运营提交 `pause_id`、`route_sha256`、`price_version_id`、`evidence_sha256` 和 `reason`。 |

从 v0.13.0 升级时，先停止旧管理端和网关并备份数据库。新版把仍生效的暂停记录纳入复核流程，历史钱包流水与未结算的预留继续有效。

## 真实模型联调参数

单路文本 Responses 可继续使用下面的变量配置。多路模型使用前文的 `YUE_MODEL_ROUTES_FILE`。联调时先确认认证的费用边界，再在隔离环境去掉 `-demo`。本机联调可用 `-billing-lab` 运行，监听地址、门户地址和网关地址都必须是回环地址。联调启动时会在服务日志中标记。

| 变量 | 含义 |
| --- | --- |
| `YUE_MODEL` | 上游接受且在响应中返回的固定模型 ID。上游若将别名展开为不同的模型 ID，请配置实际模型 ID。 |
| `YUE_UPSTREAM_RESPONSES` | 包含 Responses 路径的 HTTPS 地址 |
| `YUE_UPSTREAM_KEY` | 受控上游凭证 |
| `YUE_UPSTREAM_COUNT_INPUT` | 默认为 `false`。上游确认同一路由的输入计数端点兼容且免费后，设为 `true`。 |
| `YUE_CERTIFIED_INPUT_LIMIT` | 启用计数时，网关按此值拦截超限请求。否则使用已证实由上游强制执行的计费输入上界。 |
| `YUE_CERTIFIED_OUTPUT_LIMIT` | 经验证的计费输出上界 |
| `YUE_PRICE_VERSION` | 本次联调的固定价格标识 |
| `YUE_INPUT_PRICE`、`YUE_CACHED_PRICE`、`YUE_OUTPUT_PRICE` | 每百万 token 的人民币价格，十进制字符串 |

出站 Responses 请求固定使用 `store:false`、`service_tier:"default"` 与 `truncation:"disabled"`，并按认证策略限制输出与允许的客户端工具。启用计数后，网关先鉴权并按上界预留，再将影响输入计数的请求字段提交给同一上游的 `/responses/input_tokens`。超限或计数失败会释放预留。计数通过后重新核对设备和模型权限，持久化发送状态，再调用生成接口。请用实际企业路由确认计数和生成两处的工具与模型兼容性。[OpenAI 输入计数](https://developers.openai.com/api/reference/resources/responses/subresources/input_tokens/methods/count) · [OpenAI 创建 Responses](https://developers.openai.com/api/reference/resources/responses/methods/create)

缺少可信终止用量时保留预留。用量超出输入或输出上界时，客户扣费最多为预留金额，并暂停路由。响应明确显示其他模型、其他服务等级、单独收费的缓存写入或音频 token 时，保留预留并暂停路由，由运营和财务核对。新结算的输入、缓存读取、输出和推理 token 随用量记录和 CSV 导出提供，历史无记录的字段为空。[OpenAI Responses 用量结构](https://raw.githubusercontent.com/openai/openai-python/main/src/openai/types/responses/response_usage.py) · [OpenAI 提示缓存计费](https://developers.openai.com/api/docs/guides/prompt-caching)

从 v0.12.0 升级前，备份账本并暂停模型流量。先停止所有旧管理端和网关，再启动新版迁移数据库，核对余额及未结算的预留后恢复流量。旧版服务无法启动已迁移的数据库，回退需要使用升级前的备份。

财务登录后核对银行到账记录并确认充值，企业管理员可另行设置周期预算。上游通道费用和 YUE 客户钱包各自保持独立。

## 技能作者归档上传

在「我的发布」登记归档技能，页面显示企业、技能和英文标识。以配套 `skill-manifest.schema.json` 与示例为清单结构，填写实际身份、版本、ZIP 摘要、字节数及文件清单。如只维护单个 `SKILL.md`，也可使用原来的草稿编辑器，由工作台生成清单与归档。

归档和清单核验通过后才能送审。审核员和发布人不能批准自己编写的版本。企业管理员可以配置一个或多个有权阅读的部门；变更展示信息时原始已签名归档保留原样。版本内容修订须重新上传、审核与签发。

## 支持工单与诊断

在「支持工单」查看按设备、错误码、环境和版本聚合的故障，可从一条失败任务登记工单。使用 `yue-server -add-support-operator <企业ID>` 开通独立支持账号。配置 `YUE_SUPPORT_OPERATOR_NAME`，并按当前身份模式配置 `YUE_SUPPORT_OPERATOR_EMAIL` 或 `YUE_SUPPORT_OPERATOR_CODE`。企业管理员对单个工单授予限期访问，支持人员登录后只看到当前授权涵盖的工单和故障。

请求诊断时选择系统及部署器、网关连通性或受管状态。员工在部署器预览实际字段，再确认上传。诊断摘要使用白名单字段，工作文件、提示词、进程输出及路径无需提交。下载票据绑定当前账户与工单，每次下载重新校验授权。企业或设备所有者可以提前删除。授权撤销、提前删除或到期时，后续下载立即受限，管理端维护任务随后删除对象并记录审计。S3 桶启用对象版本保留时，按诊断保留期配置历史版本清理。

新版摘要和工单详情可按原失败任务核对 `error_code`、`stage`、`retryable`、`user_action` 和 `trace_id`。追踪号使用原失败任务编号。部署器用当前诊断任务的设备凭证与租约代数读取这五个字段，服务端在接收摘要时重新核对工单权限和字段值。故障动作来自固定指引。未知错误统一显示为 `LOCAL_ACTION_FAILED`，工单仍可通过追踪号关联原任务。新版摘要使用 `schema_version: 2`，已保存的历史摘要继续按原格式下载。

修复后从工单发起重新验证，在设备确认后运行合成会议样例。安装、CLI、模型工具及业务产物四层都返回通过，工单才显示为已验证恢复。

## 本地恢复

Windows 默认使用当前用户的 LocalAppData，macOS 使用当前用户 Application Support。安装失败时重新排队部署。配置异常可以检查企业专用 profile 中的 `config.previous.toml`，通过「修复企业配置」重新应用字段。部署器在切换技能目录前写入 journal。再次启动时先核对活动目录和备份，再恢复技能清单。Windows 遇到文件共享锁时会保留当前版本，门户显示「等待关闭占用技能的程序」。关闭后再次同步同一任务。同步后上报实际可校验的本机技能清单，门户区分任务回执、已观察到的技能与本机未确认。`SKILL_LOCAL_CONFLICT` 表示本地内容已变化并得到保留。`SKILL_RECOVERY_REQUIRED` 表示无法根据摘要自动确认完整状态，需要人工核对活动目录、备份和 journal。

从 v0.77.0 起，每次应用签名配置后，企业专用 profile 保留最近两份可核验的不同配置快照。遇到 TOML 语法损坏，请先同步设备，然后从设备操作发起「修复企业配置」。员工在部署器核对签名计划、恢复来源摘要和损坏文件另存名，再确认执行。恢复使用快照中的本地设置和本次批准的受管字段，原件按原字节另存为 `config.damaged-<SHA-256>.toml`。提交后若文件又变化，重新同步并发起修复。`CFG_REPAIR_SNAPSHOT_REQUIRED` 表示需要企业 IT 核查可用备份，现有文件已保留。旧版 `config.previous.toml` 须匹配本机记录的发布配置 SHA-256 才可作为恢复来源。

切换企业时，在部署器选择「解除本机绑定」或运行 `unlink`，预览原目录和桌面设置的处理方式后确认。部署器先向原工作台提交设备撤销，收到回执后删除本机设备和模型凭证。工作台也可提前撤销，部署器随后仍能核对同一设备的撤销回执。原工作台暂不可达时保留当前绑定，恢复连接后可重试。已发出的用量仍进入结算或待核对。

同一系统用户的当前绑定记录放在默认状态目录，更换 `-state-dir` 也会核对。解绑保留原企业专用 profile、工作区、业务文件和会话数据，恢复可核验的原企业桌面配置。桌面受管字段已被编辑时，保留现场并提示核对。在原企业解绑完成后，部署器可在另一企业确认新的设备授权。新企业使用独立的 profile 和技能目录。

## 卸载与本机受管内容

Windows 从已安装应用卸载时选择「否」可保留本机内容，「是」会先清理已核验的受管内容。静默卸载默认保留本机内容，`/S /CLEANMANAGED` 显式选择清理。部署器仍在使用时，清理停止并保留安装，可在关闭后重试。

macOS 移除应用前可打开部署器，在菜单选择「清理本机受管内容」并确认。直接将 `YUE Workbench.app` 移至废纸篓会保留本机内容。两个平台均可从部署器运行 `cleanup` 进入带确认的清理流程。

清理使用本机安装记录和文件摘要核对技能、可核验的技能备份及运行包。配置记录保留工作台写入前的字段值，清理恢复仍与工作台最后一次写入一致的字段。个人配置、员工文档、会话历史和非受管技能保留。无归属记录的旧版配置或备份以及设备上修改过的内容，会在清理结果中列为保留项。清理末尾联系原工作台并撤销设备，再从系统凭据库删除本机绑定凭证。

## 备份和核对

停止演练实例后，将 SQLite 数据目录和测试签名材料分别备份到访问受控的位置。恢复应在隔离目录启动，并执行 `yue-server -mode gateway -reconcile -data-dir <恢复目录>`。核对余额、未关闭的用量预留和设备记录，再决定是否开放联调。已发送且结果不明的模型请求会保留预留。

PostgreSQL 可用 `pg_dump -Fc` 和 `pg_restore --exit-on-error` 执行逻辑备份和隔离恢复演练。备份通过受控账号读取。邀请分发及临时链接密钥、离线根和 OpenBao 分别备份。恢复时加载最新已批准的签名信任清单，并运行 `-mode gateway -reconcile` 核对钱包流水、余额、未关闭预留及账本异常标记。点时间恢复和生产 RPO/RTO 需要在客户数据库环境下单独验证。

自 v0.15.0 起，网关在开放监听前完成账本校验。校验对比钱包余额和流水、在途用量和预留、准入月份的企业及成员周期，以及原始扣费和请求的对应关系。账本异常的企业继续保留历史账务，新收费请求返回 `ACCOUNT_RECONCILIATION_REQUIRED`。

数据库恢复完成后，财务可在「财务核对」复看本企业四项校验。全部通过后，登记本次恢复证据文件的 SHA-256 和原因，提交「验证并恢复收费」。服务端在同一事务中复核账本、关闭当前冻结并记录审计。在途或待核对请求仍按原尝试编号和原金额保留。网关模型路由处于暂停时，还需要定价运营独立复核并恢复路由。

财务门户通过 `GET /api/v1/tenant/wallet/reconciliation` 读取当前冻结和校验结果，通过 `POST /api/v1/tenant/wallet/reconciliation/resume` 提交 `incident_id`、`evidence_sha256` 和 `reason`。写操作沿用门户 CSRF 与 `Idempotency-Key`。

同步副本演练使用 PostgreSQL 原生物理流复制和 `synchronous_commit=remote_apply`。演练先核对副本已接收且应用确认的财务事务，再中止网关与主库、提升副本、切换服务连接并复核账本。生产需按声明的故障域配置独立存储、旧主隔离和可观测的故障切换，并在客户环境验证。[PostgreSQL 16 流复制与切换](https://www.postgresql.org/docs/16/warm-standby.html) · [PostgreSQL 16 同步提交](https://www.postgresql.org/docs/16/runtime-config-wal.html)

正式模式下，新模型准入、上游派发、终止用量入账、充值确认和财务调整按当前 PostgreSQL 会话的持久化设置执行。主库需启用 `fsync`，使用 `synchronous_commit=on` 或 `remote_apply`，并维持 `synchronous_standby_names` 要求数量的活动同步物理副本。为应用数据库角色提供同步复制统计的读取权限，例如 `GRANT pg_read_all_stats TO yue_app`。服务依据 PostgreSQL 的 WAL 接收和回放位置校验副本。SQLite、单节点接管及同步副本不足时，网关健康检查返回 503，新请求返回 `BILLING_STORAGE_UNAVAILABLE`，财务与设备可通过管理端查询历史记录。先复核账本，再建立满足同步策略的副本。保持旧主隔离，在恢复期间按原请求编号核对未结算用量。[PostgreSQL 16 复制统计](https://www.postgresql.org/docs/16/monitoring-stats.html#MONITORING-PG-STAT-REPLICATION-VIEW)

使用有权启动本地 PostgreSQL 实例的普通用户运行复现脚本。脚本创建三个临时回环实例和模拟 TLS 上游。传入同架构的 v0.14.0 与当前服务端，PostgreSQL 路径可从本机 `pg_config --bindir` 和 `pg_config --sharedir` 取得。

```bash
python3 tests/postgres_failover.py --server dist/yue-server \
  --previous-server /path/to/v0.14.0/yue-server \
  --pg-bin /path/to/postgresql/bin --pg-share /path/to/postgresql/share
```

正式付费部署需要经过数据库灾备、客户身份和签名服务、真实模型认证以及目标机器放行。

## 企业审计

企业管理员在管理后台的「审计记录」查看最近操作，或在「企业导出」选择审计记录生成 CSV。查询沿用登录身份所属企业。`GET /api/v1/tenant/audit-events` 支持 `actor_id`、`action`、UTC 的 `start_at` 与 `end_at`，并使用 `cursor` 和 `limit` 翻页。审计追踪号与原请求的 `X-Request-Id` 对应。金额以十进制微元记录。

在「支持工单」打开已授权工单后查看「审计记录」。`GET /api/v1/support/cases/{id}/audit-events` 仅检索该工单及其诊断包相关操作。企业管理员可在本企业审计中核对支持人员的查阅记录。授权撤销或到期后，支持人员失去工单审计访问权。

v0.26.0 的数据库迁移为历史记录保留操作、操作者、对象和时间。迁移前的自由文本继续保存在数据库，审计页面与 CSV 使用结构化记录的原因和前后值。

## 技能使用指引与统计

技能作者在 `SKILL.md` 的 YAML `metadata` 中填写四个字符串，随归档送审。发布后的指引随版本和签名归档一起确定。字段缺失或超出 2000 字符时，送审或发布返回 `SKILL_GUIDE_REQUIRED`。历史版内置会议纪要和资料摘要提供配套指引并沿用原归档。历史自定义版本可以继续安装，作者可在新版本补齐指引。[Agent Skills 格式](https://agentskills.io/specification)

```yaml
metadata:
  yue_example: 请使用企业技能处理工作区内的合成速记并写入纪要.md。
  yue_sample_input: 试用部署定于周五，验证负责人和日期待确认。
  yue_output: 纪要.md 含会议结论、行动项与待确认信息。
  yue_troubleshoot: 找不到输入时检查工作区和文件名，并在 Codex 中确认文件访问。
```

企业管理员可在「技能统计」按上海时间查看近 7、30 或 90 个自然日，并导出相同范围内的 CSV。可见范围与技能中心的企业及部门权限一致。浏览、详情、复制和反馈按成员、版本和自然日去重。反馈保存类别，同一天改选更新该条反馈。安装和更新申请以接受的任务为准，核验来自设备库存及签名归档摘要，回退单列。Codex 发现按设备和版本记录。样例验证按已结算的样例编号记录，且与实测技能版本一致。从 v0.28.0 开始记录这些事件。

`GET /api/v1/skill-versions/{id}/guide` 返回可访问的已发布版本指引。`POST /api/v1/skill-versions/{id}/activity` 记录浏览器可见动作，保留设备验证和样例结果的独立回执。`GET /api/v1/tenant/skill-activity` 返回聚合数据，支持 `days`、`limit` 和 `cursor`。`GET /api/v1/tenant/skill-activity/export` 导出对应周期的可见技能。
