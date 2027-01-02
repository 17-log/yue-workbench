# 本地工具与任务恢复

`yue` 内置三个默认离线的工具。可以在未登录工作台时运行，无需模型密钥或办公账号。它们按固定规则把你选择的材料整理为带行号的草稿，不发送草稿、改写输入文件或执行技能中的脚本。只有明确选择钉钉工作表时才用官方 dws 联网读取。团队技能仍可通过 `yue skills search` 和 `yue skills show` 交给助手解读。

## 第一次生成客户晨会草稿

用 UTF-8 保存下面的示例为 `followups.csv`。

```csv
客户,跟进日期,进展,下一步,负责人,风险
示例甲,2026-10-21,等待回复,确认时间,小林,
示例乙,2026-10-20,已发送样例,核对反馈,小李,待确认
示例丙,,收到需求,补充跟进日期,小周,
```

先查看可用工具和输入格式。`tool prepare` 和 `run --dry-run` 只显示将读取的文件及操作，不打开文件内容，不创建任务。`tool status` 检查内置执行器是否可用，不代表已登录任何办公平台。

```sh
yue tool list 晨会
yue tool schema ke-hu-chen-hui --json
yue tool status ke-hu-chen-hui
yue tool prepare ke-hu-chen-hui --input followups.csv
yue run ke-hu-chen-hui --input followups.csv --date 2026-10-21 --dry-run
```

确认文件正确后运行下列命令。日期省略时取首次运行时的本地日期。`--draft` 为默认行为。`yue tool run` 和 `yue run` 使用同一个执行器。

```sh
yue run ke-hu-chen-hui --input followups.csv --date 2026-10-21 --request-id brief-01 --draft
yue result brief-01 --json
yue result brief-01 --input followups.csv --json
```

示例甲进入今日到期，示例乙进入逾期，示例丙进入待核实。日期格式为 `YYYY-MM-DD`。同名客户保留每条记录并提示核对。日期按跟进日分组，工具不会根据自由文本推测客户是否已经完成跟进。至少需提供客户列和跟进日期、进展、下一步或风险中的一列。英文表头可用 `customer,due_date,status,next_action,owner,risk`。

## 可选来源 · 钉钉在线电子表格

仅客户晨会支持这一来源。先安装支持 [`sheet +read`](https://github.com/DingTalk-Real-AI/dingtalk-workspace-cli/blob/main/skills/multi/dingtalk-misc/references/sheet/sheet-read-data.md) 的官方 dws，并自行完成个人账号授权。核对当前账号能读取所选表格。这里的工作表指普通在线电子表格，AI 表格暂不支持。文档和工作表使用 ID，仅允许英文字母、数字、短横线及下划线，首字符须为字母或数字。不要传链接、密钥或工作表标题。

将 NODE_ID、SHEET_ID 和范围替换为自己选择的目标。下列两条命令分别为预览和执行。

```sh
yue run ke-hu-chen-hui --dingtalk-sheet NODE_ID --sheet-id SHEET_ID --range B6:G20 --dry-run
yue run ke-hu-chen-hui --dingtalk-sheet NODE_ID --sheet-id SHEET_ID --range B6:G20 --draft --request-id brief-02
```

- 预览不查找或执行 dws，也不创建回执。`network=false` 说明本次没有联网，`execution_network=true` 表示正式运行要联网。
- 执行时只调用一次 `dws sheet +read`，请求格式化值。不会自动登录、扫描其他表、写入原表或发消息。当前 dws 的授权和网络策略由官方 CLI 管理。
- 第一行应有不重复的非空表头，下面至少一条非空记录。按前面的 CSV 列名准备数据。使用明确的矩形范围，最多 30,000 格、256 列、5,000 行数据。日期显示为 `YYYY-MM-DD` 才自动分组。行号沿用钉钉的原始坐标。
- 仅接受完整且坐标一致的结果，截断、嵌套值、格式不符、超时或权限不足时停止。可核对授权、选择更精确的范围，或换一个请求编号改用本地 CSV。
- `yue result brief-02` 只读取本地摘要。回执用摘要校验所选来源和数据，未保存原始表格、文档 ID 或工作表 ID。要恢复或重新生成时显式重读同一范围，内容已变化则使用新的请求编号。

```sh
yue resume brief-02 --dingtalk-sheet NODE_ID --sheet-id SHEET_ID --range B6:G20
```

## 周报及表格对账

周报使用 UTF-8 纯文本或 Markdown，每行一项。以 `已完成：`、`进行中：`、`风险：` 或 `下周计划：` 开头，其他内容放入待核实。工具保留原文和行号。

```sh
yue run weekly-report --input notes.md --draft
```

表格对账可用一份 CSV，列名为 `编号,应收,实收` 或 `id,expected,actual`。也可提供两份 CSV，每份列名为 `编号,金额` 或 `id,amount`。

```sh
yue run sheet-reconcile --input balances.csv
yue run sheet-reconcile --input expected.csv --against actual.csv --json
```

请事先核对币种、单位和统计区间。表 A 为 `--input`，表 B 为 `--against`。差额按前者减后者计算，使用整数分精确比较。金额可带负号，整数部分最多 15 位，小数部分最多 2 位。空值、千分位或多余小数位会列为待核实。重复编号不会自动合并。缺失编号、重复和格式异常需自行复核。

## 请求编号、失败恢复与隐私

- `--request-id` 可省略，默认生成随机编号。自定义编号以英文字母或数字开头，限 64 个英文字母、数字、点、下划线或短横线。编号用于本机查询，请勿填入敏感信息。
- 同一编号、工具、日期及输入内容再次运行时，只重新生成草稿，不增加回执。`replayed` 为 `true`。更换已完成任务的输入会返回 `TASK_REQUEST_CONFLICT` 和退出码 3，请换新编号。
- 读取或格式校验失败可修正文件后用 `yue resume brief-01 --input followups.csv` 继续。执行中断时须提供原始内容。两份输入的任务还应提供原来的 `--against` 文件。恢复会按原日期重新计算，无外部写入。
- `yue result` 查看最近更新的回执，也可显式传入编号。`ok` 表示查询是否成功，`status` 才表示任务阶段，可为 `running`、`failed` 或 `completed`。失败时查看 `failure_code`。查看完整草稿需要重新提供原文件，`resume` 也可以省略编号以选择最近的任务。
- 当前状态目录下的 `draft-receipts.json` 只保留最近 128 条本地回执，记录编号、工具、日期、状态、输入摘要、计数和错误码。不保存输入路径、原文或草稿。较旧编号移出记录后不再参与去重。终端或 JSON 返回的草稿包含原文，分享前请核对。
- 每个输入文件限 1 MiB，最多 5,000 条数据，CSV 最多 256 列。请使用本机普通文件。CSV 支持 UTF-8 BOM、双引号及引号内换行。来源行号按物理行计算，多行记录取首行。
