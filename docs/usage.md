# 启动与日常使用

```sh
pi-go --version
pi-go --help
pi-go run --model openai/gpt-4.1 -p "检查当前项目的构建配置"
pi-go run --env dev-linux --model openai/gpt-4.1 -p "检查远端构建日志"
pi-go tui --cwd /path/to/project
pi-go tui --env dev-linux --cwd /srv/app
pi-go rpc --cwd /path/to/project --env dev-linux
```

模型需要有可用的[认证](providers.md)。`run` 要求显式提供 `-p`，结束后退出；`tui` 提供
持续交互；`rpc` 提供 JSONL 命令与事件。原生 `run`、`rpc` 与 `tui` 均支持 `--env <id>` 指定目标执行环境（默认 `local`），新建会话与打开已有会话时均可生效（在已有会话上同时传 `--env` 会在打开时切换活跃环境）；CLI `run` / `rpc` 用 `--session /path/to/session.jsonl` 打开或建立指定会话，TUI 用 `--session <session-id>` 打开已有会话，也可以使用 `/resume`。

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
| `/env` | 查看可用执行环境或切换当前会话的活跃环境与工作目录 |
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

通过 `/help` 查看当前界面的完整命令和快捷键。原生会话以 JSONL 保存，包含消息、工具结果、模型
切换、分支和压缩等记录。队列、重试、压缩和持久化由核心统一执行。

## 外部 Agent

Web、桌面和移动端默认使用原生 pi-go，也可通过 ACP 接入 Antigravity 或 OpenCode。
移动端只连接远程主机。TUI 和 JSONL RPC 仅支持原生 Agent。

1. 在运行 Core 的主机上安装并登录一次所选 CLI（远端执行环境无需安装）。Antigravity 用 `agy acp --login` 登录，OpenCode 用 `opencode auth login`。已有登录可复用。
2. 在「设置 → 外部 Agent」勾选「用于新对话」，检测连接，按需设置默认模型。
3. 在新对话的模型菜单里选择后端和模型。首次发送即锁定后端，之后仍可切换该后端支持的模型和推理强度。

关闭「用于新对话」不影响已有会话。完整对话由外部 Agent 保存，pi-go 只保存会话索引和统计。
启动外部 Agent 时，pi-go 会通过追加指令提供宿主说明、本地文档路径、多环境入口指引与受信任的 `APPEND_SYSTEM.md`（不覆盖基础提示，也不重复注入项目 `AGENTS.md`）；当会话指向远端执行环境时，外部 Agent 在控制面本地隔离 scratch 目录启动。外部会话不持有可切换的会话级活跃执行环境，始终按需通过 `"$PI_EXECUTABLE" env ...` 跨环境操作目标机器。变量与实时状态查询见[版本、运行状态与本地源码](self-knowledge.md)和[执行环境与多机协作](environments.md)。
删除会话时，若外部 Agent 握手声明支持 `session/delete`（如 OpenCode），会同步删除远端会话；否则界面显示“从 pi-go 移除”，仅删除本地绑定。
运行期间继续发送消息遵循「设置 → 输入 → 任务运行时发送」的设置：支持运行中插话的外部 Agent（如 Antigravity 1.5+、OpenCode 2.4+）可直接插入当前运行，否则自动排入 Follow-up 队列在当前轮结束后顺序发送（支持 `/clear-queue` 清空等待队列）。
外部会话在对话末尾且服务端声明 `session/fork` 时支持直接分支（含 `/clone`），不支持从历史消息中间分支。
TPS 表示最近一轮的模型生成速度。Antigravity 的 TPS 需要主机安装 `sqlite3`。缺失的统计项显示为 `—`。

启用后端后，也可在项目目录运行 `pi-go run`。回答写入标准输出，会话 ID 写入标准错误。
`MODEL_ID` 取自所选后端，`SESSION_ID` 也可从页面的会话菜单复制。

```sh
pi-go run --backend antigravity -p "检查失败的测试"
pi-go run --backend opencode --model "$MODEL_ID" -p "检查项目结构"
pi-go run --resume "$SESSION_ID" -p "继续修复"
```

## 执行环境与多机命令

```sh
pi-go env list
pi-go env add --id dev-linux --driver ssh --host dev.example.com --user ubuntu --cwd /srv/app
pi-go env test dev-linux
pi-go env exec dev-linux -- uname -a
pi-go env cp local:./README.md dev-linux:/tmp/README.md
pi-go worker --hub https://hub.example.com --token "$PI_WORKER_TOKEN" --id mac-box
```

`pi-go env test <id> [--json]` 支持独立探测已配置环境，在外部 ACP 会话内则自动通过控制面 loopback 桥探测实时连接池与在线 Worker。完整的多机接入、状态语义、零预装 SSH/Docker 驱动、反向 Worker 配对及单会话跨环境切换见[执行环境与多机协作](environments.md)。

## 上下文与历史

```sh
pi-go session list --json
pi-go session info --id <session-id> --json
pi-go session --id <session-id> history read --view dialogue
pi-go session --file /path/to/session.jsonl history search '关键词'
```

`pi-go session info` 与 `list` 支持将 `--json`、`--id`、`--agent-dir` 放在子命令前或后（例如 `pi-go session --json list` 或 `pi-go session list --json`）；CLI `pi-go session info --id <id>` 可检查任意已保存会话，而原生会话中内置 `pi-go` 控制工具的 `session info` 仅检查当前活跃会话（拒绝其他会话 `--id`）。原生会话中的模型通过内置 `pi-go` 控制工具查询当前会话、提交短交接后换窗，或请求当前 Agent 准备并提交交接（外部 ACP 会话通过 `"$PI_EXECUTABLE" session`）。新窗口保留最新交接和未处理输入，原始历史仍可按 entry ID 读取。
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
