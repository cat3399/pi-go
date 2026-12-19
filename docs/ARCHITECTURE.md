# 核心架构

pi-go 的运行链为 `Runtime → AgentSession → Agent → AgentLoop`。
SessionManager 管理持久会话的语义，Session Store 管理可靠存储；两者与运行循环分工独立。

## 调用关系

```mermaid
flowchart TB
    TUI[TUI] --> Service[application.Service]
    GUI[GUI / Wails IPC] --> Service
    Web[Web / HTTP + SSE] --> Service
    Service --> AppSession[ApplicationSession]
    Service --> EnvMgr[env.Manager]
    RPC[JSONL RPC] --> AppSession
    AppSession --> Runtime[Runtime]
    CLI[CLI run] --> Runtime
    Runtime --> Session[AgentSession]
    Session --> Agent[Agent]
    Session --> Manager[SessionManager]
    Manager --> Store[Session Store]
    Agent --> Loop[AgentLoop]
    Loop --> Provider[Provider]
    Loop --> Control[pi-go control tool]
    Loop --> Tools[Tool executor]
    Tools --> Env[Environment driver]
    EnvMgr --> Env
```

`internal/app` 装配模型、认证、设置、资源和工具服务，并创建 Runtime。
`cmd/pi-go` 装配 CLI、TUI、RPC 和 Web；独立模块 `surface/gui` 装配桌面应用。
Android 宿主通过 Web 协议访问远程 Core。

## 状态与职责

| 层次 | 职责与拥有的状态 |
|---|---|
| AgentLoop | 一次运行中的 provider streaming、工具调度、多轮调用与事件顺序 |
| Agent | 长期 AgentState、prompt/continue、steering/follow-up 队列、abort 与监听器 |
| Session Store | 文件锁、追加、原子发布和故障恢复 |
| SessionManager | 会话树、分支、context、fork、恢复、压缩记录、活跃环境记录与 custom data |
| AgentSession | 组合 Agent 和 SessionManager，负责有序持久化、重试、压缩、活跃环境切换、动态配置、reload、standalone bash 和产品事件 |
| Runtime | 服务装配、AgentSession 生命周期、session replacement 与独立 fork 的创建 |
| Environment (`internal/env`) | 传输无关的执行面契约（`Driver`、`LocalDriver` 与 `ssh`/`docker`/`worker` 驱动）、`Manager`、懒连接池、跨 OS 路径与目标机文件/进程/PTY 原语 |
| Control (`internal/control`) | 跑在控制面进程内的会话控制命令分发与 `pi-go` 内置工具（`env`/`session`/`docs`/`artifact`） |
| ApplicationSession | 单会话 command、snapshot、有序 event stream 和 shutdown |
| application.Service | 多会话发现、打开去重、通过完全传输无关且零 `net/http` 依赖的 `application.API` 提供环境管理与规范化 `(ctx, envID, ...)` 工作区路由（反向 Worker 的 WebSocket 升级由组合根通过 `web.Options.WorkerWebSocket` 从具体 `*application.Service` 注入 `surface/web`）、空闲回收、应用级 revision/event stream 和独立草稿文本存储 |
| Surface | 输入、渲染、连接和协议编解码（含 `surface/web` 的 HTTP/SSE 与 Worker WebSocket 升级），以及选中标签、滚动、草稿等呈现状态 |

运行中的 model、thinking、system prompt、tools 和 messages 由 AgentState 持有。
AgentSession 发布配置与活跃执行环境变更，AgentLoop 在每一轮开始时取得不可变快照。Provider 通过统一契约接入；
`tool`、`terminal`、`resource`、`model` 与 `application` 统一经 `internal/env` 的 `LocalDriver` / `EnvResolver` 消费执行面能力（本机走 `LocalDriver`，动态按次解析保证配置更新或重连后始终命中最新活跃驱动），通用运行循环不依赖具体厂商的 wire 类型或底层执行环境传输。
控制面与执行面分离、凭据隔离与多环境协作契约见[执行环境与多机协作](environments.md)。

## 持久化与会话发现

JSONL 会话文件是持久对话和会话树的事实源，集中存放在控制面 `AgentDir`。SessionManager 将 entry 解释为当前分支上下文，
保留 header `environmentId`、model/thinking change、environment change（`pi-go.environment-change.v1`）、compaction、branch summary、name、label 和 custom entry/message。
短交接是带版本的 custom 检查点，SessionManager 在同一投影中识别其窗口边界；原始历史不变。
AgentSession 在现有工具回合结束边界提交交接与运行中活跃环境切换，并复用请求前准备更新 Agent 上下文、工具执行器和交付队列；当活跃环境非 `local`、发生变化、换窗、重开或进入离线态时，在回合边界动态注入隐藏的 `[Execution environment]` 提示而不改写静态 `SystemPrompt`。活跃环境不可达时工作区工具以 fail-closed 方式拒绝执行，同时保持 `pi-go` 控制工具可用。
手动要求和余量提醒均由原生 Agent 使用内置 `pi-go` 控制工具提交交接（外部 ACP 会话通过宿主机 CLI 控制桥）；上下文溢出保留原窗口和
失败结果。交接说明随运行时提醒提供，历史检索入口在换窗后的恢复消息中提供，系统提示词不注入这些细节。
`surface/cli` 提供参数、帮助、输出与面向外部 ACP 的本地控制连接，通过 typed Application API 与共享控制命令层调用核心。
历史 dialogue/raw 视图与搜索属于 SessionManager，可复用 ReadIndex。具体契约见
[上下文管理](context-management.md)。

多会话发现使用进程内 catalog 和可从 JSONL 重建的本机缓存，查询不触发远端环境网络 I/O。它们只保存列表投影，
不拥有第二份会话树。

Application Service 管理每个活动会话的独立 Runtime 以及共享的 `env.Manager`。通过 Service 执行 fork 时，Runtime 复制
所选历史并创建独立实例，由 Service 注册新会话；源会话的生成、工具与队列继续运行。当源执行环境离线时，
`ForkSessionTo` 直接从控制面 JSONL 派生到目标在线环境，无需为源环境创建 Runtime。
直接调用 `Runtime.Fork` 会替换该 Runtime 的当前会话；`Runtime.CreateFork` 返回独立 Runtime。
两者共用节点选择、before-fork hook 和历史复制逻辑。

`SessionManager.ReadSnapshot` 在同一读取边界取得摘要、选中 leaf、按需生成的上下文和树，
并返回数据代次、条目日志版本与分支视图版本。追加和切分支分别推进对应版本；首次 assistant
触发落盘时延续原数据代次，重新打开、替换或新建会话则使用新代次。这些版本不写入会话 JSONL。
`SubscribeChanges` 提供可合并的版本失效通知，Application 将其转发为独立资源事件；它不替代
Agent 的运行事件。`AppendMessageWithReceipt` 区分条目已接受、已落盘和写入结果不确定，首次
落盘失败时仍返回已进入内存视图的条目身份，不把 `message_end` 当成提交回执。
Agent 在自身状态锁内分配运行消息身份与运行态、配置、队列版本；`ReadSnapshot` 只投影当前
生成内容、待确认消息和工具进度，不复制已完成的历史。AgentSession 的观察接口为消息事件
附上运行消息身份，并在实际写入后发出 `MessageReceipt`。读取与写入确认共用短期串行边界，避免
同一消息既出现在已接受历史中，又留在待确认快照中。Application 转发这些元数据，不另建消息状态。
Agent 的配置和队列另有可合并通知；AgentSession 在 lifecycle 与 bash 的各自锁内维护读版本，
在状态变化时推进版本，例如发出 `auto_retry_start` 后进入等待。相关事件
附带当时的 activity 快照与版本，读取时分别校验 Agent、activity 和 bash，不用 Agent 的状态
版本代替整个产品生命周期。Runtime control 写入与 reload 发出配置失效通知；有效配置仍由
原有 settings 解析器提供。Application 在 Runtime 入驻、回收和替换时通知资源可用性变化；
模型定义、认证、项目信任和技能配置写入后，按全局或工作目录发布配置失效通知，不替代 AgentSession
执行 reload。
资源失效、写入回执与运行消息身份用于 Application 资源同步；JSONL RPC 的会话事件不携带这组元数据。
Application 的会话快照保留这组版本，并校验历史与运行态来自同一 Runtime binding；运行态和
目录解析出的父会话关系仍是独立资源，不能用会话日志版本把它们宣称为全局原子快照。

`ReadHistory` 沿完整分支返回有界页面，`ReadNodes` 独立查询完整日志中的节点；二者不改变
模型使用的压缩上下文。历史游标固定数据代次、日志前缀、分支锚点与位置，支持前后翻页、
节点定位和尾部补读。正文与思考随页完整返回；字节预算是软边界，超大单条记录独占一页。
节点查询可以沿用原有树的深度优先顺序与分支缩进，读取元数据而不复制整棵树的消息正文。
Application 对未打开的会话使用不可变只读索引，合并同一来源的并发加载，并按估算字节量淘汰
索引。索引流式解码并验证 JSONL，只保留条目关系、预览、用量、标签和正文偏移；普通正文分页、
轮次概览与单条读取按需物化完整条目，不长期缓存整个日志的原始字节和解码正文。每个索引另保留
最多 4 MiB 估算占用的正文工作集（最多 256 条），其全部额度预先计入原有索引缓存预算；超大单条
不进入工作集，避免为了重复读同一页而无界保留正文。它不保留 Runtime、
文件句柄或 writer claim。元数据与节点查询无需物化正文；全文搜索按条目读取原始字节。显式请求完整
context/tree 时仍保留原来的全量投影语义，不把页面预算套到模型上下文上。轻量来源身份可跨载荷淘汰保留，使大文件
仍能继续翻页。每次复用检查文件身份、大小、mtime 与变更时间，不支持变更时间的平台校验内容摘要。
新文件的变更时间在文件系统时钟粒度内可能未推进，因此在短暂稳定窗口内及窗口之后至少一次
进行内容校验。分页读取前后也检查来源；正文范围额外校验内容 token，文件替换或截断时返回
来源变化，而不是用旧偏移读取新文件。已经返回的完整条目仍独立、不可变。
旧格式仍先经过既有 writer 所拥有的迁移，防止只读迁移产生临时 entryId，随后命令却引用另一组 ID。

读取优化以资源边界为单位推进：历史条目、当前分支、模型上下文、运行态和目录摘要分别提供
可验证的读取结果。缓存与索引是可重建的投影，不拥有第二份 Agent/Session 权威状态。
完整历史浏览不改变模型上下文的压缩语义；编辑历史用户节点仍沿用创建新分支的语义。
资源版本、分页、缓存失效和实施顺序见 [Surface 数据读取与同步改造](SURFACES.md#数据读取与同步改造)。

## 事件与并发

- 每个 Agent 同时只有一个 active run；steering 和 follow-up 由 Agent 的队列交付。
- assistant tool call 在工具执行前进入 AgentState 和持久化顺序。
- 并行工具可以按完成顺序发事件，ToolResult message 按调用顺序进入上下文。
- `agent_end` 表示一次底层运行结束；`agent_settled` 表示高层操作收束，此时 session 已 idle。
- active tools、tool registry、system prompt 和 resources 共用重建路径，reload 保留一致的配置代次。
- abort 和 shutdown 收束 provider、工具及持久化工作，再完成生命周期退出。

## 产品目录与安装资料

`internal/product` 定义产品名称、版本和目录规则；`internal/installation` 负责首次数据导入与
随二进制携带的资料安装。`internal/app` 在服务读取配置和资源前完成初始化，然后把 README
和文档目录交给 resource service，供默认提示词生成文档导航。

详见[配置与目录](configuration.md)和[本地源码](self-knowledge.md)。
