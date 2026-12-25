# 执行环境与多机协作

pi-go 将控制面（Core）与执行面（Environment）分离：会话历史（JSONL）、Provider 凭据与 OAuth、模型配置、全局技能、输入草稿及截断输出归档集中存放在控制面 `AgentDir`；文件读写、命令执行、交互终端、Git 与 Worktree 通过统一的 `Environment` 契约路由到目标执行环境。

单机使用时内置 `local` 环境进程内直连，不需要启动额外守护进程或修改已有会话。

## 环境类型与接入方式

环境配置保存在 `~/.pi-go/agent/environments.json`（权限 `0600`，公开视图与 API 响应均脱敏，完整字段见[配置与目录](configuration.md#执行环境配置)），可通过 Web/桌面「设置 → 执行环境」或 `pi-go env` 管理。

| 驱动 | 适用场景 | 目标环境要求 | 连接方式 |
|---|---|---|---|
| `local` | 本机默认执行环境（内置，不可删除） | 无 | 进程内直调 |
| `ssh` | 远端 Linux/macOS 服务器 | 常规 `sshd`，**无需预装 pi-go 或 ACP** | 持久 SSH 连接池（复用 `~/.ssh/config`、SSH Agent、密钥或密码）、SFTP v3 与 POSIX shell 回退 |
| `docker` | 本地或指定 Docker Host 上的容器 | 容器可执行 `exec`，**无需预装 pi-go 或 ACP** | `docker exec` 命令/PTY 与流式文件传输 |
| `worker` | 位于 NAT 或内网、无法正向直连的机器 | 运行单二进制 `pi-go worker`（无凭据、无会话落盘） | 反向长连 WebSocket 多路复用流 + 配对令牌鉴权 |

SSH 与 Docker 采用按需懒连接、连接池复用与空闲回收；空闲回收计入活跃命令与 PTY 引用计数，不会误断挂载着活跃终端的连接。会话目录、概览与环境列表读取不触发远端网络 I/O。

### 环境状态语义

| 状态 | 界面标签 | 含义 |
|---|---|---|
| `online` | 在线 | 内置 `local`、已建立活跃连接池的 `ssh`、已连上 Hub 的反向 `worker` |
| `ready` | 待命 | 按需连接且当前空闲/未建池的 `ssh`，以及已配置或探测正常的 `docker`（无状态按次执行） |
| `connecting` | 连接中 | `ssh` 正在执行建连握手 |
| `offline` | 离线 | 反向 `worker` 当前未连接 |
| `error` | 异常 | 连通性探测失败、连接异常断开或单条配置校验失败（附带 `lastError`） |

## 单会话跨多环境

- **工作区归属**。会话创建时确定主工作区 `(environmentId, cwd)`，未指定环境时默认使用 `local`。切换执行环境只改变工具运行的位置，项目设置、信任、`AGENTS.md` 和静态系统提示仍属于主工作区。
- **显式切换**。用户可用 TUI 的 `/env <id> [cwd]`，或在会话空闲时打开 Workbench 的「更多操作 → 执行环境」。模型可用 `pi-go ["env", "use", "<id>", "<cwd>"]`。空闲时立即切换，运行中返回 `accepted`，当前批次的工具结果落盘后生效。`env exec` 和 `env cp` 只作用于本次调用。
- **会话上下文**。重开会话或切换分支时沿用该分支记录的执行位置。Core 在用户消息前或工具续跑时按需提示模型。普通本机会话省略提示，模型主动切换时直接从工具结果获取环境信息。
- **断开与恢复**。环境异常断开、被删除或被替换时，会话暂停执行，不会回退到 `local`。自动重连、探测成功、重载、重开会话和切换分支都不会解除暂停。恢复前须显式选择并验证原环境或其他环境。正常空闲回收不影响后续执行。
- **暂停期间**。工作区工具、`!` 命令、终端输入和会话内的跨环境操作会报错并提示 `env use`。仍可查看历史、文档和归档，用 `env list`、`env info`、`env test` 检查环境，或通过「派生到其他环境…」指定新工作区。普通分支派生继承暂停状态。
- **持久终端**。已打开的终端仍属于创建它的环境，新终端使用当前选择的环境。

## 安全与隔离边界

- **凭据不外流**：非 `local` 驱动严禁继承控制面进程 `os.Environ()`（如 `OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`PI_GO_WEB_PASSWORD`），仅使用目标机自身环境与该环境配置中显式声明的环境变量；非 `local` 的 `shellPath` 与 `commandPrefix` 同样按环境独立配置。
- **跨 OS 路径与分桶**：非 `local` 路径按目标环境的 `PathStyle`（POSIX/Windows）做词法规范化，物理校验交由对应驱动完成。`local` 会话沿用 `--<编码路径>--` 分桶与裸路径 `trust.json` 键；非 `local` 会话使用 `--env-<id>--<编码路径>--` 分桶与 `env:<id>:<path>` 信任键，不同环境的同名路径互不冲突。
- **输出归档**。远端命令和终端日志保存在 Core，读取方式与限制见[控制面工具](tools.md#控制面工具-pi-go)。
- **命令中断**。取消命令时驱动尝试清理远端进程树。断连后不会自动重放命令，恢复前应确认执行结果。`worker` 的 `AllowedRoots` 同时受 Hub 配置与启动参数约束。

## 外部 ACP 后端的多环境协作

Antigravity、OpenCode 等外部 ACP 后端只需在控制面宿主机安装并登录一次，目标执行环境无需安装任何 ACP 组件：

- **远端项目会话**：ACP 子进程锚定在控制面本地按 `(envId, cwd)` 分桶的独立 scratch 目录启动，避免远端路径在宿主机不存在导致启动失败；侧栏文件树以及 Git/Worktree 等工作区 API 仍直接指向真实远端工作区。
- **无状态按需跨环境调用**：外部 ACP 会话本身不持有可切换的会话级活跃执行环境（Workbench 顶栏不提供环境切换器，`env use` 对外部会话禁用）。无论本地还是远端 ACP 会话，均通过宿主机注入的 `PI_EXECUTABLE` 与流式 loopback 控制桥按需执行 `"$PI_EXECUTABLE" env list|info|test|exec|read|write|edit|ls|grep|find|cp ...`，共享控制面已建立的连接池与在线 Worker。

## 命令行用法

```sh
# 直接在指定执行环境启动或打开原生会话（run / tui / rpc 均支持 --env，含打开已有会话时切换活跃环境）
pi-go run --env dev-linux --model openai/gpt-4.1 -p "检查构建日志"
pi-go tui --env dev-linux --cwd /srv/app
pi-go rpc --env dev-linux --cwd /srv/app

# 环境配置管理与连通性探测
pi-go env list
pi-go env info <env-id>
pi-go env add --id dev-linux --driver ssh --host dev.example.com --user ubuntu --cwd /srv/app --note "Linux 构建机"
pi-go env add --id build-box --driver docker --container my-dev --cwd /workspace
pi-go env test dev-linux
pi-go env test dev-linux --json
pi-go env remove dev-linux

# 无状态跨环境操作与流式复制
pi-go env exec dev-linux --cwd /srv/app -- go test ./...
pi-go env read dev-linux /srv/app/README.md --offset 1 --limit 80
pi-go env cp local:./artifact.tar.gz dev-linux:/tmp/artifact.tar.gz

# 反向长连 Worker（在位于 NAT/内网的目标机器上运行；token 由 Web Hub 设置页生成）
pi-go worker --hub https://hub.example.com --token "$PI_WORKER_TOKEN" \
  --id mac-workstation --note "本机工作站（含已授权 gh/kubectl）" --root /Users/dev/projects
```

`pi-go env test <id> [--json]` 既可独立探测 `environments.json` 中的 `local` / `ssh` / `docker` 环境，也会在注入 `PI_SESSION_ENDPOINT` / `PI_SESSION_TOKEN` 的外部 ACP 会话内自动经控制面 loopback 桥探测实时在线的反向 `worker` 节点。

更多核心职责与接口边界见[核心架构](ARCHITECTURE.md)、[工具、技能与提示模板](tools.md)和[Surface 架构](SURFACES.md)。
