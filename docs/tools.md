# 工具、技能与提示模板

默认活动工具为 `read`、`bash`、`edit`、`write`、`terminal` 和 `pi-go`，从首次模型请求起提供完整定义。
注册表同时提供 `grep`、`find`、`ls`。活动工具由当前会话控制；TUI 的 `/tools` 与 Workbench 工具预设可调整配置，
系统提示随实际活动工具重建。

`read` 支持文本和图片，文本可用 `offset` / `limit` 分段读取；`write` 写入完整文件；
`edit` 对匹配的文本进行替换；`bash` 在当前活跃执行环境的工作目录中执行命令，并报告截断信息与完整输出归档；
`pi-go` 在控制面进程内直接执行会话控制、多环境调度与控制面资源读取。
工作区工具（`read`/`write`/`edit`/`bash`/`terminal` 及可选 `grep`/`find`/`ls`）统一通过当前活跃执行环境驱动执行；当活跃环境离线或不可达时，工作区工具以 fail-closed 方式返回 `env.ErrOffline`，而 `pi-go` 工具保持可用，支持切换至在线环境恢复。
准确参数以当前工具 schema 为准，实现见[工具定义](../internal/tool/registry.go)与[控制工具](../internal/control/tool.go)。

查阅产品文档时，原生会话通过 `pi-go` 工具的 `docs` 子命令按需浏览与读取（`local` 也可直接用绝对路径读取本地资料）。
工作区工具的相对路径以当前活跃执行环境的工作目录为基准；当前模型、环境与会话信息见[运行状态](self-knowledge.md)。

## 控制面工具 `pi-go`

`pi-go` 是默认内置的控制面工具，直接在 Core 进程内执行，不依赖目标执行环境预装二进制、shell 或回环网络。入参仅包含参数数组 `args` 与可选 `stdin`：

```json
{"args":["--help"]}
{"args":["env","list"]}
{"args":["env","test","dev-linux"]}
{"args":["env","use","dev-linux","/srv/app"]}
{"args":["session","info","--json"]}
{"args":["session","context","new","--handoff-stdin"],"stdin":"当前进度、相关文件与下一步方向。"}
{"args":["artifact","read","pi-bash-xxxx.log","--offset","1","--limit","100"]}
```

允许的子命令按能力白名单限定在会话作用域内（`BuildSystemPrompt` 依赖 `pi-go` 工具自身定义与 `--help` 实现渐进式发现，不在静态 `SystemPrompt` 中重复编写控制工具指南）：

- `env`：环境发现（`list`/`info`）、连通性探测（`test`）、活跃环境切换（`use`）、单次跨环境执行与读写（`exec`/`read`/`write`/`edit`/`ls`/`grep`/`find`）及跨环境流式复制（`cp`）；
- `session`：实时状态（`info`，仅检查当前活跃会话，包含主环境、活跃环境、驱动、平台、路径风格、状态及离线原因等元数据）、会话列表（`list`）、历史检索（`history`）与短交接换窗（`context`）；
- `docs`：内置文档只读浏览（`list`/`read`）；
- `artifact`：控制面归档的截断输出分页读取（`read <ref> [--offset N] [--limit N] [--json]`）。

`pi-go` 控制工具、远端 `bash` 与远端 `terminal` 的超长输出均受 2,000 行 / 50 KiB 限制，完整内容统一归档到控制面 `<agentDir>/artifacts/`（如 `pi-bash-*.log`、`pi-control-*.log`、`term_*.log`），并在截断尾部返回统一的归档提示（不暴露宿主机绝对路径）：

```text
Full output archived on Core as <ref> (read via pi-go tool args ["artifact", "read", "<ref>", "--offset", "1", "--limit", "100"]).
```

详见[执行环境与多机协作](environments.md)和[上下文管理与历史读取](context-management.md)。

## 持久终端

`terminal` 是默认内置工具，模型可直接创建和操作终端，调用过程中不改变工具集合或系统提示。
Workbench 顶栏右上角「更多操作」菜单中的「终端」打开右侧面板，可新建、
切换和输入；工具调用卡片也能打开对应终端。面板只负责终端交互，不修改模型的工具配置。
关闭面板只断开视图，停止按钮才结束进程。TUI 保持普通工具结果展示，不提供终端面板。
原有 `bash` 和 `! / !!` 行为不变。

Agent 整轮运行期间（包括工具执行、重试等待和压缩），用户终端只读：可查看、切换、滚动和复制，
不能输入、新建、中断或停止终端。此限制由 AgentSession 执行，适用于所有 Surface；Agent 自身的
终端工具调用不受影响。运行结束后恢复用户操作，已启动的进程继续运行。

`action: "open"` 是唯一的新建操作，创建真实交互 shell 并返回 ID；`list` 列出当前会话的终端。
`run`、`read`、`write`、`interrupt`、`close` 必须提供已有终端的非空 `id`；缺失、空白或未知 ID
都会报错，不会创建终端。`cd`、环境变量、交互程序及后台任务保留在对应 shell 中，不同终端相互独立。
`run` 发送命令文本并补换行，支持多行命令；`write` 发送原始输入，`interrupt` 发送 Ctrl-C，
`close` 结束终端。`cwd` 和 `title` 用于 `open`，后续调用通过 ID 选择终端。

```json
{"action":"open","title":"开发终端","wait_ms":0}
{"action":"run","id":"<返回的 ID>","command":"export PROJECT=demo; pwd","wait_ms":1000}
{"action":"run","id":"<返回的 ID>","command":"npm run dev","wait_ms":0}
{"action":"read","id":"<返回的 ID>","mode":"follow","wait_ms":1000}
```

每次执行只读取发送输入之后的输出，默认 `read` 从模型自己的游标继续，不重复历史。
`since` 读取增量，`tail` 查看最近输出，`follow` 等待下一段输出；可用 `after` 指定字节游标。
各 Surface 独立读取，不会消费模型或其他视图的输出。`include_user: true` 可查看用户活动；
默认按最近一次输入来源省略用户区间。这是普通终端流的近似归属，并发后台输出可能交叠，
不使用命令后缀、提示符解析或 shell hook 来制造精确命令边界。

`wait_ms` 默认 1000，设为 0 立即返回，单次操作硬上限为 30 秒；等待结束不会杀死命令，
`idle` 也不表示命令执行完成。`max_bytes` / `max_lines` 可降低每次返回的上限，硬上限为
50 KiB / 2000 行。进程退出码仅表示整个 shell 退出，不表示单条命令的状态。

原始输出统一写入控制面 `<agentDir>/artifacts/` 下的私有日志：远端终端截断时同样返回 `Full output archived on Core as <ref> ...` 提示，通过 `pi-go` 工具 `artifact read` 分页查阅；`local` 终端与 `local` `bash` 保留本机日志路径提示。每个终端的内存回放保留最近
1 MiB；日志达到 32 MiB 或写入失败时停止该终端并报告原因。单次输入最多 64 KiB，
每个会话最多 16 个活动终端、32 个可重开的终端记录。淘汰记录不会删除已经返回的日志。
重新打开视图回放保留区间，超过区间的早期屏幕状态不会恢复。

终端服务归 AgentSession 所有，每个终端记住创建时所属的 `environmentId`；工具 reload、切换会话活跃环境和浏览器断连不影响已有进程（新打开的终端落在当前活跃环境）；会话关闭或运行时替换
会结束终端。活跃终端阻止空闲会话回收，但不会让 Agent 显示为正在生成。终端进程不会跨
应用重启恢复，也不复制到 fork 会话中。Agent 创建的终端注入稳定的会话变量，不注入会动态
变化的模型变量；所有终端启动前都会清除继承的旧会话变量，非 `local` 终端绝不继承控制面宿主机环境变量，详见 [运行状态](self-knowledge.md#当前模型、环境与会话)。

## 技能

控制面全局技能位于用户数据目录的 `skills/` 与 `~/.agents/skills/`；项目技能位于主工作区的 `.pi-go/skills/` 和祖先目录的 `.agents/skills/`，遵循按 `(environmentId, path)` 隔离的项目信任设置。

每个技能目录包含 `SKILL.md`：

```markdown
---
name: review
description: Review the project's code and explain actionable findings.
---
Read the relevant code and tests before producing the review.
```

系统提示在 `<available_skills>` 中保持标准格式与提示文案，统一列出可用技能的名称、说明与 `<location>` 路径（不隐藏控制面全局技能路径）。技能保持普通只读文件，Agent 按需通过 `read` 读取当前环境内的技能文件，或在跨环境场景下通过 `pi-go` 工具 `["env", "read", "<env>", "<path>"]` 读取（例如远端会话读取控制面全局技能时使用 `local`）。也可使用
`/skill:review <任务>` 显式调用。`disable-model-invocation: true` 将技能从自动发现提示中隐藏，
显式调用仍可使用。技能内的相对引用以技能目录为基准；控制面全局技能内的本地脚本不会自动同步到远端执行机。

## 提示模板

用户模板位于用户数据目录的 `prompts/`；项目模板位于 `.pi-go/prompts/`。例如
`prompts/review.md`：

```markdown
---
description: Review a specific component
---
Review $1, with attention to $ARGUMENTS.
```

使用 `/review parser` 展开模板。模板支持位置参数、默认值和参数切片，完整语法实现见
[模板展开实现](../internal/resource/prompt.go)。资源配置、信任和 `/reload` 见 [配置](configuration.md)。

## 扩展契约

扩展由宿主在 Go 进程内装配。核心提供生命周期 hook，以及表示事件、工具结果、自定义消息和资源来源的类型。
接口定义见[扩展契约](../internal/agent/extensions.go)，状态所有权见 [核心架构](ARCHITECTURE.md)。
