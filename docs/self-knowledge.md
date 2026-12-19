# 版本、运行状态与本地源码

原生会话启用内置 `pi-go` 控制工具后，`BuildSystemPrompt` 直接依赖 `pi-go` 工具自身定义（`env`、`session`、`docs`、`artifact` 与 `--help`）实现渐进式发现，不在静态 `SystemPrompt` 中重复编写控制工具指南，也不把宿主机文档路径或可变执行环境状态写入静态系统提示；查阅内置文档按需通过 `["docs","list"]`、`["docs","read","configuration.md"]` 进行。技能保持普通只读文件，继续在 `<available_skills>` 中保留完整 `<location>` 路径，按需通过 `read` 或跨环境 `pi-go ["env","read","<env>","<path>"]` 读取。未启用 `pi-go` 控制工具的本地会话及外部 ACP 会话会在系统提示中获得本地资料根目录；`README.md` 和 `docs/` 都从该目录解析。如果指定了 `--docs-dir`，则分别给出内置 README 和替代文档目录的绝对路径。

控制面核心配置文件（`settings.json`、`auth.json`、`models.json`、`environments.json`）集中存放在 `AgentDir`，具体路径与字段见[配置与目录](configuration.md)。静态 `SystemPrompt` 始终锚定会话主工作区且不包含可变执行环境状态；当会话运行在非 `local` 环境，或发生环境切换、换窗、重开、分支导航、派生与离线状态变化时，由控制面在回合边界动态注入隐藏的 `[Execution environment]` 提示（详见[执行环境与多机协作](environments.md)）。

正式版的源码和文档位于 `knowledge/<版本号>/`（例如 `knowledge/1.2.3/`）。终端、Web 和 GUI
共用同一份公共资料；如果先用终端版，再启动同版本的 GUI，只会补入 GUI 独有的源码。
已安装的文件可以修改、补充或移走，后续启动不会覆盖或补回。旧版的长哈希目录保留原状。

开发版使用 `knowledge/dev-<短指纹>/` 区分同一版本号下的不同编译输入。`manifest.json`
记录版本、完整构建指纹和原始文件 SHA-256；正式版的公共资料和附加模块分别记录。
这套资料可以直接用 `read`、`grep` 或 `bash` 阅读，不需要联网。程序版本可用 `pi-go --version` 查询。

普通 `go build`、开发入口和发布构建使用同一套 `go:embed` 输入，不依赖生成后可能过期的源码
副本。源码树包含 Go Core、同模块 Surface、文档、测试 fixture 与构建脚本；GUI 作为独立模块
额外提供自己的源码。依赖安装目录、凭据和生成的 UI 产物不进入资料树。

Agent 会读取本地修改后的文件内容。要改变程序执行逻辑，需要
重新编译；构建方式见 [发布说明](RELEASING.md)。

## 当前模型、环境与会话

原生会话默认通过内置 `pi-go` 控制工具（`env`、`session`、`docs`、`artifact`）查询实时状态、内置文档、归档输出与多环境信息（例如 `["session","info","--json"]`、`["docs","list"]`、`["env","list"]`、`["env","test","<id>"]`），不再依赖执行机上的 `PI_EXECUTABLE` 或 `127.0.0.1` 回环连接。

启用 `bash` 时，每次模型调用 `bash` 按活跃执行环境注入以下会话变量：

| 变量 | 内容 |
|---|---|
| `PI_SESSION_ID` | 当前会话 ID |
| `PI_ENVIRONMENT_ID` | 当前活跃执行环境 ID（如 `local`、`dev-linux`） |
| `PI_PROVIDER` | 当前选中的 Provider |
| `PI_MODEL` | 当前选中的模型 ID |
| `PI_REASONING_LEVEL` | 当前有效推理级别 |
| `PI_EXECUTABLE` | 仅 `local`（或显式装配本地 CLI 访问时）提供：运行当前 Core 的程序路径 |
| `PI_SESSION_FILE` | 仅 `local` 持久会话提供：当前 JSONL 路径（远端环境与内存会话不设置） |

非 `local` 执行环境的 `bash` 与 `terminal` 绝不继承控制面宿主机环境变量（包括 API Key、Web 密码等凭据），也不注入宿主机本地路径或 loopback 令牌。切换模型、推理级别、活跃环境、会话或 reload 后，下一次工具调用使用新值。用户直接输入的 `!` / `!!` Bash 命令不注入这些会话变量，子进程继承的旧值也会先清除。

Agent 通过 `terminal` 工具打开的持久终端在创建时注入稳定的会话变量，不注入会随会话变化的 `PI_PROVIDER`、`PI_MODEL` 和 `PI_REASONING_LEVEL`。所有持久终端（包括用户在面板中新建的终端）启动前都会清除进程继承的旧会话变量。

通过 ACP 启动的外部 Agent 始终运行在控制面宿主机，通过追加指令获得宿主身份、本地文档根目录、受信任的 `APPEND_SYSTEM.md` 以及渐进式多环境指引（Antigravity 使用 `_meta.antigravity.systemPrompt.append` 字符串，OpenCode 通过合并 `OPENCODE_CONFIG_CONTENT.instructions` 注入临时指令文件；标准 `sessionCapabilities.systemPrompt` 优先），进程环境仅注入稳定的会话变量（`PI_EXECUTABLE`、`PI_BACKEND`、`PI_SESSION_ID`、`PI_SESSION_AGENT_DIR`、远端项目时的 `PI_ENVIRONMENT_ID`/`PI_REMOTE_CWD`、可用时的 `PI_DOCS_DIR` 及流式 loopback CLI 访问变量），启动前先清除继承的旧值，不设置 `PI_SESSION_FILE`，也不注入会随会话变化的 `PI_PROVIDER`、`PI_MODEL` 和 `PI_REASONING_LEVEL`。外部会话不持有可切换的会话级活跃环境，通过 `"$PI_EXECUTABLE" session info` 读取实时状态，并按需通过 `"$PI_EXECUTABLE" env list|info|test|exec|read|write|edit|ls|grep|find|cp ...` 经控制面 loopback 桥操作已接入的执行环境（含实时在线 Worker）。

自定义 `SYSTEM.md` 按[配置](configuration.md)中的规则替换默认系统提示（仅作用于原生会话）。
