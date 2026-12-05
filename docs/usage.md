# 启动与日常使用

```sh
pi-go --version
pi-go --help
pi-go run --model openai/gpt-4.1 -p "检查当前项目的构建配置"
pi-go tui --cwd /path/to/project
pi-go rpc --cwd /path/to/project
```

模型需要有可用的[认证](providers.md)。`run` 要求显式提供 `-p`，结束后退出；`tui` 提供
持续交互；`rpc` 提供 JSONL 命令与事件。CLI 用 `--session /path/to/session.jsonl` 打开或建立
指定会话。TUI 用 `--session <session-id>` 打开已有会话，也可以使用 `/resume`。

Web 入口需要带 Web UI 的构建：

```sh
make build SURFACE=web
PI_GO_WEB_PASSWORD='your-password' ./bin/pi-go web --listen 0.0.0.0:30141 --cwd /path/to/project
```

绑定到非 loopback 地址时要求密码。开发时使用 `make dev SURFACE=web`，Next HMR 代理 API-only
Go 服务；生产程序内嵌静态 UI，运行时不需要 Node。GUI 可以运行本机核心或连接远程核心，
移动端连接远程核心。参见 [Surface 架构](SURFACES.md)。

TUI 常用命令：

| 命令 | 用途 |
|---|---|
| `/model`、`/thinking` | 选择模型与推理级别 |
| `/login`、`/logout` | 管理 Provider 凭据 |
| `/new`、`/resume` | 新建或打开会话 |
| `/tree`、`/fork`、`/clone` | 浏览和派生会话 |
| `/compact` | 压缩当前上下文 |
| `/tools` | 选择活动工具 |
| `/trust` | 信任当前项目的本地资源 |
| `/reload` | 重新加载资源和动态配置 |
| `/settings`、`/stats` | 修改设置、查看统计 |
| `/export`、`/import` | 导出或导入会话 |
| `/abort`、`/clear-queue` | 终止操作、清空等待消息 |

通过 `/help` 查看当前界面的完整命令和快捷键。会话以 JSONL 保存，包含消息、工具结果、模型
切换、分支和压缩等记录。队列、重试、压缩和持久化由核心统一执行。

## 外部 Agent

Web、桌面和移动端可以使用运行 pi-go 服务的主机上安装的 Antigravity CLI（`agy`）
或 OpenCode（`opencode`）。pi-go 提供 ACP v1 适配，两款 CLI 需单独安装。手机只连接
远程主机。TUI 和 JSONL RPC 仍使用原生 Agent。

1. 在主机上完成官方 CLI 的登录。Antigravity 可运行 `agy acp --login`，OpenCode 可运行
   `opencode auth login`。已有登录可直接复用。
2. 在「设置 → 外部 Agent」勾选「用于新对话」，检测连接，按需设置默认模型。检测不会发送
   任务。主机找不到 CLI 时，在高级设置中填写程序的绝对路径。附加参数每行一个，不要填入凭据。
3. 在新对话输入框的模型菜单里选择 Agent 和模型。默认仍使用原生 pi-go。外部模型优先采用
   本次手选值，其次采用该后端的默认值，未指定时跟随 Agent。可选项以会话返回的配置为准。

首次发送并成功创建会话后，后端固定。可以在同一后端内切换模型和支持的推理强度。
关闭「用于新对话」不影响已有会话。同一外部会话一次执行一个任务，可停止当前任务后
再提交。原生会话树、队列、按条目分支和 JSONL 操作只适用于原生会话。

完整对话由外部 Agent 保存。pi-go 在主机的 Agent 目录下用 `external-agents/sessions`
保存会话关联、列表摘要、输入哈希、模型、时间和用量等元数据。浏览器刷新可以接回
运行中的任务。服务重启后通过 ACP 的 `session/load` 重新加载历史。若外部历史已丢失，
pi-go 的记录无法还原对话。

主机优先采用 ACP 返回的工具内容。展开缺少结果的网页搜索时，Antigravity 适配器用
`sqlite3` 只读查询对应会话，按工具调用 ID 和查询词取回摘要与来源。无法读取会话库时，
只有本机文本记录与该轮输入、时间、查询词唯一匹配才会补全。补回的内容不写入 pi-go
的会话记录。

输入框的 TPS 按最近一轮全部模型请求的输出 token 总数除以生成耗时之和计算，排除
首个 token 前的等待和工具执行时间。Antigravity 从会话库读取每次请求的生成耗时，
需要主机上有 `sqlite3`。OpenCode 使用 `opencode session export` 返回的首个 token
和流结束时间。缺少计时或输出数量无法核对时，TPS 显示为 `—`。这些补充数据依赖 CLI
版本和本机会话记录。会话累计用量来自 pi-go 收到的每轮统计，费用采用 Agent 报告的
累计金额和单位。缺少完整用量或费用时，对应项显示为 `—`。

CLI 使用同一主机配置。先在设置中启用后端，在项目目录运行任务。标准错误输出 pi-go
会话 ID，标准输出为回答。下例的 `MODEL_ID` 是该后端的模型 ID，`SESSION_ID` 可在页面的
会话菜单里复制。

```sh
pi-go run --backend antigravity -p "检查失败的测试"
pi-go run --backend opencode --model "$MODEL_ID" -p "检查项目结构"
pi-go run --resume "$SESSION_ID" -p "继续修复"
```

## 上下文与历史

```sh
pi-go session list
pi-go session --id <session-id> history read --view dialogue
pi-go session --file /path/to/session.jsonl history search '关键词'
```

模型也可从 bash 使用 `"$PI_EXECUTABLE" session` 查询当前会话、提交短交接后换窗，或请求
当前 Agent 准备并提交交接。新窗口保留最新交接和未处理输入，原始历史仍可按 entry ID 读取。
运行中的请求先返回 accepted，交接提交在工具批次落盘后生效；通过 `context status` 检查结果。完整命令与语义见
[上下文管理与历史读取](context-management.md)。

## 更新程序

各个 surface 只更新自身的发布产物。Terminal/Web 使用 `pi-go update`，GUI 使用
`pi-go-gui update` 或“设置 → 关于 → 应用更新”，Android 使用同一设置入口。命令行示例：

~~~sh
pi-go --version
pi-go update --check
pi-go update
pi-go update --version 0.2.3
pi-go update --force
pi-go update --check --json
~~~

示例版本号需替换为实际发布版本。`--check` 展示当前版本、目标版本、surface、平台、实际安装路径
及更新状态，只读取发布元数据和校验和，不下载程序或修改安装。检查与执行共用同一套版本选择：
按当前构建的 surface、操作系统和架构选择具有发布产物与 SHA-256 记录的最高稳定版本。仓库最新
Release 如果只包含其他 surface，不会成为当前安装的目标。web 版即使运行 TUI，也仍更新为 web 版。

默认更新不会降级；`--version` 接受 `MAJOR.MINOR.PATCH` 或 `vMAJOR.MINOR.PATCH`，用于安装
指定稳定版本，也可明确降级。目标版本缺少对应资产时直接报错。`--force` 允许同版本重装，不绕过
校验，也不允许默认更新隐式降级。`--self` 是默认自身更新的显式写法。模型数据更新使用
[pi-go models update](models.md)，不属于程序自身更新。

普通源码构建先使用 `--check` 查询；切换为官方便携包时显式传入 `--version`，若版本相同再加
`--force`。`go install` 安装会提示通过原 Go 安装流程重建目标版本，保留原构建选项。安装目录需要可写；
更新器不会自动提权。GUI 的设置入口也支持指定版本与同版本重装；
更新始终作用于当前设备上的客户端，与正在连接的远程 Core 无关。

下载经 HTTPS 和发布的 `SHA256SUMS` 校验后，程序会核对新二进制的 Go 构建身份、surface、
平台及版本，再替换当前文件。GUI 的单个程序包含前端和内嵌 Core，两者一起更新；
旧版 GUI 的版本从二进制符号读取，新版也提供 `--version`。更新不会创建 Agent 会话、修改设置或重启服务。
成功后重新启动程序以使用新版本；正在运行的进程继续使用已加载版本。

下载包与解压文件放在安装目录旁的同一个临时目录中，更新成功或失败返回时都会清理；
清理失败会报告具体路径。下载或验证失败不会修改原程序。Linux/macOS 原子替换目标文件，
不保留旧程序副本。Windows 将旧程序暂存到固定的 `.<程序文件名>.old` 路径，例如
`.pi-go.exe.old` 或 `.pi-go-gui.exe.old`；替换成功后尝试删除，仍被进程占用时留待下一次
更新前清理。如果上次旧程序仍被占用，本次更新直接报错。Windows 的第二次移动失败会恢复
旧程序；恢复失败时保留该固定旧文件并在错误中报告恢复路径。
校验和提供下载完整性校验；当前发布尚未对校验文件签名。

Android 在应用内检查匹配当前平台的最新版 APK，点击“下载 APK”后交给系统浏览器下载，
完成后手动打开 APK 安装。应用不申请安装权限、不自动覆盖自身，也不会把打开下载链接报告为
安装成功。源码 APK 同样可以下载最新版；实际手动覆盖安装仍由 Android 检查签名和版本。

`--json` 把检查计划或安装结果写入 stdout，进度及错误写入 stderr。检查结果包括
`current_version`、`target_version`、`surface`、`os`、`arch`、`executable`、
`update_available`、`can_update`、`action` 和可能的 `reason`；安装结果另外包含 `updated`。
退出码：`0` 表示检查或操作成功（包括无需更新），`1` 表示失败，
`2` 表示参数错误。网络错误不会被当作“已经最新”。
