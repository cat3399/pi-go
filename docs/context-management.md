# 上下文管理与历史读取

`pi-go session` 提供会话发现、实时状态查看、原始历史读取、上下文余量和短交接换窗。
交接使用现有 Agent 工具循环，窗口边界与原始记录由 SessionManager 管理。

## 入口与会话选择

```sh
pi-go session --help
pi-go session list
pi-go session info
pi-go session --id <session-id> history --help
pi-go session --id <session-id> context --help
```

所有会话级命令位于 `session` 下。`--id`、`--agent-dir`、`--file`、`--json` 可作为命令组参数放在子命令前，
`--json`（以及 `info` / `list` 的 `--id`、`--agent-dir`）也可放在子命令后。CLI 下显式 `--id` 优先（`pi-go session info --id <id>` 可检查任意已保存会话），否则使用 `PI_SESSION_ID`。
外部 ACP 会话通过同一套会话专属 loopback 连接支持 `info`、`list` 与 `history`；`context` 换窗与状态命令仅适用于原生会话。

原生会话中的模型通过内置 `pi-go` 控制工具在控制面进程内直接调用同一套命令树（不依赖远端执行环境的 shell、二进制或回环端口）；其中工具内的 `session info` 仅检查当前活跃会话并拒绝其他会话的 `--id`（跨会话查阅使用 `session list` 或 `session history --id <id>`）：

```json
{"args":["session","context","status"]}
{"args":["session","history","read","--view","dialogue"]}
```

外部 ACP 会话和人类终端使用完全相同的子命令与参数，在宿主机通过 `"$PI_EXECUTABLE" session ...` 或 `pi-go session ...` 调用：

```sh
"$PI_EXECUTABLE" session context status
"$PI_EXECUTABLE" session history read --view dialogue
```

GUI 程序同样支持 `pi-go-gui session ...`。远程 GUI、移动端的模型工具运行于所连接的 Core。
自行嵌入 Go 核心时，可使用 typed Application command/query API 或 `internal/control` 窄接口；核心不依赖 CLI 传输。

默认系统提示不注入交接细节；交接说明随运行时提醒提供，换窗后的恢复消息指引模型按需检索历史。
没有启用 `pi-go` 工具或 bash 的接入可以直接调用相同核心 API。

## 统一的短交接流程

### 手动请求交接

原生会话可通过 `pi-go` 控制工具请求交接：

```json
{"args":["session","context","compact"]}
{"args":["session","context","compact","--instructions","优先保留未完成事项"]}
```

命令行或脚本可通过 `pi-go session` 调用：

```sh
"$PI_EXECUTABLE" session context compact
"$PI_EXECUTABLE" session context compact --instructions '优先保留未完成事项'
```

界面压缩、`/compact` 和此命令都向当前 Agent 发送运行时交接要求；`--instructions`
是补充关注点。Agent 使用正常工具循环准备交接，再通过下面的 `context new` 命令提交。
普通文本回复不视为提交，不会由程序提取正文或自动换窗。

系统提示、活动消息、工具定义、模型、thinking、输出配置、认证和重试都沿用正常 Agent 请求；
交接没有单独的输出 token 上限，也不禁用工具。运行中收到手动要求时进入既有 steering 队列，
不中断当前工具批次；空闲时通过同一 Agent 执行路径启动交接，在提交完成后结束手动操作。

### 提交已经写好的交接

原生会话通过 `pi-go` 控制工具提交（将交接正文放在 `stdin`，无需 shell 转义）：

```json
{"args":["session","context","new","--handoff-stdin"],"stdin":"当前进度、相关文件或引用，以及后续方向。"}
```

命令行或外部脚本同样可使用 `--handoff-stdin`、`--handoff TEXT` 或 `--handoff-file PATH`（三种输入方式必须选一种）：

```sh
pi-go session context new --handoff-stdin <<'HANDOFF'
当前进度、相关文件或引用，以及后续方向。
HANDOFF
```

交接只需要当前进度、主要文件或模块、后续方向；不要求详尽复述历史，也不要求固定模板。若会话在多个执行环境间工作或切换过活跃环境，交接正文应一并写明当前活跃及相关的执行环境与工作目录/路径，避免换窗后混淆文件归属。

该命令直接保存主模型已写好的交接，不再调用摘要模型。切换后的活动上下文包含当前系统配置、
最新短交接、随后交付的排队输入和本窗口的新消息，不自动挑选或携带旧对话。
历史读取结果作为普通工具结果进入新窗口，模型自主决定如何查询以及需要读多少。

换窗发生在同一 Session 内。窗口 ID 是检查点 entry ID，第一个窗口为 `initial`。
连续换窗只使用最新一份交接；更早的交接和完整原文仍能直接查询，不需要递归展开摘要链。
活跃执行环境与工作目录记录在会话分支的 `pi-go.environment-change.v1` 条目上，因此会跨换窗、分支摘要、会话重开与树导航保持一致；在非 `local` 会话、换窗/压缩后、重开、分支切换或派生场景下，控制面会在下一次模型请求边界自动注入隐藏的 `[Execution environment]` 状态提示（未切换过环境的普通 `local` 会话不注入额外提示，详见[执行环境与多机协作](environments.md)）。

交接沿用当前 provider 请求配置和会话标识，缓存用量和成本以 provider 报告为准。

## 提醒与余量

原生会话使用 `pi-go` 工具 `{"args":["session","context","status","--json"]}`，命令行或外部脚本使用：

```sh
"$PI_EXECUTABLE" session --json context status
```

提醒依据当前模型窗口的剩余 tokens：窗口容量减去活动上下文估算用量，超出容量时余量为零。
用量估算综合 provider usage、消息尾部以及系统提示和工具定义；整个 Session 历史的累计大小
不参与计算。

`settings.json` 的 `compaction.enabled` 控制自动提醒，手动交接不受影响。
`reminderAtTokens` 和 `handoffAtTokens` 都表示余量阈值：剩余 tokens 降到前者时提醒准备交接，
降到后者时提醒立即提交交接。提前提醒阈值应不小于交接阈值。
未配置 `handoffAtTokens` 时沿用 `reserveTokens`；未配置 `reminderAtTokens` 时沿用原有的
提前提醒规则。`keepRecentTokens` 保持兼容读取，新交接流程不使用近期消息保留预算。

状态中的 `remainingTokens` 是当前估算余量，`reserveTokens` 和 `reminderTokens` 分别是
有效交接余量和提前提醒余量。`requestBudget` 保留为兼容字段，表示窗口减去交接余量的派生值。
配置加载和 reload 不改写原配置或历史会话。

每次请求模型前检查余量。同一窗口、模型和阈值下，每级只提醒一次；模型或阈值改变后重新判断。
提醒沿用正常 Agent 请求和工具循环，不改变系统提示或输出配置。正常最终答复后不追加交接调用。
换窗以 `session context new` 提交的检查点为准；提交前失败或取消、provider 上下文溢出都保留原窗口。

## 原始历史与对话视图

需要核对原文时，先搜索关键词，再用命中记录的 entry ID 读取完整内容。原生会话通过内置 `pi-go` 工具调用：

```json
{"args":["session","history","search","关键词"]}
{"args":["session","history","read","--entry","<entry-id>"]}
```

外部 ACP 会话与命令行使用相同子命令：

```sh
"$PI_EXECUTABLE" session history search '关键词'
"$PI_EXECUTABLE" session history read --entry <entry-id>
```

默认只查对话；若要查工具调用或结果，在搜索或读取命令上加 `--view raw`。其他常用查询：

```sh
"$PI_EXECUTABLE" session history windows
"$PI_EXECUTABLE" session history read --view dialogue
"$PI_EXECUTABLE" session history read --window initial --view dialogue
```

默认查询当前分支的全部窗口。`--window current` 选择当前窗口，`--window <entry-id>` 选择
指定窗口；`--leaf <entry-id>` 显式选择其他分支。`--entry` 可以重复，按原始顺序返回。
`--from`、`--to` 是包含端点的记录范围；`--limit` 限定完整记录数量，默认 0 表示全部。
超过数量时返回下一条记录 ID，以 `--from` 续读；不会截断单条消息。

JSON 输出（`HistoryView`）除会话与记录外，还包含环境元数据：顶层的 `environmentId`（会话主环境）、`activeEnvironmentId` 与 `activeCwd`（所选分支叶节点的活跃环境与工作目录），以及 `windows` 中每个 `ContextWindowInfo` 的 `environmentId` 与 `cwd`（该窗口边界生效时的环境与目录）。

对话视图是原始记录的确定性过滤，跨 provider 使用相同规则：

| 内容 | 对话视图 |
| --- | --- |
| 用户和助手可见 text | 完整保留，包括中间说明和最终回答 |
| 原始 phase | 有则保留，没有则不推断；也读取统一文本块保存的 signature phase |
| 图片、附件 | 保留类型、位置、可用名称/MIME 和 entry/block 引用 |
| 执行环境切换（`environment_change`） | 保留为可读的切换记录（目标环境与工作目录）；`raw` 视图保留原始 `custom` JSON |
| thinking、工具参数、工具回执 | 排除，可通过 raw 显式读取 |
| 合成交接、压缩摘要、系统提醒 | 排除 |

保留文本块顺序与边界，不强行配成一问一答，不归纳任务状态或推断执行过程。
工具并行调用的参数、toolCallId、结果、顺序和终止状态保留在原始记录中。
没有工具回执只表示日志中没有对应记录，不能据此断言执行失败。

搜索默认不区分大小写，`--case-sensitive` 可改为区分。返回命中原始行、entry ID、窗口、角色、
文本块 index、行号及块内 UTF-8 字节偏移；以同一 entry ID 展开即可读取完整内容。
raw 搜索也能查工具、thinking 和状态字段；`block=-1` 表示在完整原始 JSON 中命中。
默认 dialogue 查询不会再次搜索历史检索工具的输出副本；显式 raw 查询忠实保留这些工具记录。

命令输出本身不另设字符预算、消息正文截断或自动摘要。超长输出统一受 2,000 行/50 KiB
限制并归档到控制面 `<agentDir>/artifacts/`；原生会话可通过 `pi-go` 工具 `["artifact","read","<ref>"]`（`local` 也可直接用 `read`）按行续读。归档文件是临时读取材料，
Session 原始记录与稳定引用仍是长期依据。

读取未运行的会话：

```sh
pi-go session --agent-dir /path/to/agent --id <session-id> history read
pi-go session --file /path/to/session.jsonl history read --view dialogue
```

`--file` 只读，不打开 writer、不迁移或改写文件。历史读取使用已有 ReadIndex，索引可从原始
JSONL 重建，不是第二份权威历史。旧格式若需要迁移，先通过原有会话打开流程完成迁移。

## 请求与执行边界

运行进程拥有 AgentSession。原生会话的 `pi-go` 工具直接在控制面进程内执行会话控制命令，不再为原生会话开启每会话 `127.0.0.1` loopback HTTP 监听；外部 ACP 会话仍由控制面宿主机通过只监听 loopback 的会话专属控制连接（经 `PI_SESSION_ENDPOINT`、`PI_SESSION_TOKEN` 注入）执行 `session` 与 `env` 命令，会话关闭时同步关闭对应连接。

运行中的请求先返回 `accepted`，表示已排队，不表示已切换成功。当前工具批次全部结束并按
原有顺序落盘后，AgentSession 消费请求，SessionManager 先提交检查点，再更新 Agent 消息。
下一次 provider 请求使用重建后的上下文。steering/follow-up 沿用现有队列，在检查点之后交付。
已经落盘但尚未被模型处理的新输入由检查点引用保留，重启后也不会丢失。
历史中可展开换窗提醒，查看提示原文。交接检查点提交后，界面显示“已切换上下文窗口”，
可展开查看交接正文和恢复提示。
控制工具与 CLI 都不在调用内部阻塞等待切换完成，因而不会形成父 Agent 与子调用的互相等待。

空闲会话通过既有运行准入同步执行请求；`compact` 等到模型通过 `context new` 提交后返回 `completed`，
未提交则返回失败。运行中的 `compact` 只接受交接要求，随后 `new` 的提交完成才将该要求标为完成。
手动交接取消会中止正在生成或执行工具的 Agent 调用，并撤回尚未交付的交接要求；用户队列保持原有语义。
外部终端可使用 `--id` 对未运行的会话执行命令；已有其他进程持有 writer 时会被文件锁拒绝，不会另开第二个 writer。

`context status` 显示当前进程最近一次请求的 `accepted`、`completed`、`failed` 或 `cancelled`。
中止或失败的 run 若没有到达切换边界，待处理请求会取消，不带入之后的新任务。
落盘失败保留原活动上下文；存储层原有的 commit-unknown/poisoned 语义保持不变。
若进程在检查点提交前退出，会话仍从原窗口恢复；历史中的提醒不代表换窗成功。

交接可传 `--request-id <stable-id>`：同一分支上重试相同 ID 和内容会返回已有检查点，
包括进程重启后的重试；相同 ID 配不同内容被拒绝。扩展 hook 改写交接正文时，检查点同时保留
原提交内容用于重放校验。请求状态本身是运行态，持久化依据是检查点。
手动请求模型生成交接的 `compact` 命令不提供跨重启的请求 ID 重放；需要安全重放时，
使用 `new` 提交固定交接与稳定 request ID。

## 存储与兼容性

换窗提醒和交接检查点分别存为 v3 `custom` entry。`pi-go.context-reminder.v1` 记录自动提醒或已交付的
手动请求原文，仅供查阅，不作为待处理输入。

`pi-go.context-handoff.v1` 是交接检查点，保存请求 ID、交接正文、恢复提示（`recoveryPrompt`）、
上一窗口 ID、切换前估算 tokens、未处理输入的 entry 引用及可选扩展元数据。
模型生成交接时的 usage 随普通 assistant entry 保存。旧版本的 `noHandoff` 检查点仍可读取。
entry 的 `parentId` 指向切换前的分支位置，entry ID 即新窗口 ID。读取器需要识别该 `customType`
才能应用换窗边界。

SessionManager 从同一条分支恢复上下文。交接检查点提供恢复提示和未处理的输入；若检查点不含
`recoveryPrompt`，则根据交接正文生成恢复提示。`compaction` 条目按记录中的摘要与保留范围读取。模型、thinking 与活跃执行环境（`pi-go.environment-change.v1`）从完整分支恢复。
换窗不改写旧 entry ID、分支结构或消息原文。

职责和依赖见[核心架构](ARCHITECTURE.md)。
