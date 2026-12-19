# 执行环境与多机协作

pi-go 将控制面（Core）与执行面（Environment）分离：会话历史（JSONL）、Provider 凭据与 OAuth、模型配置、全局技能、输入草稿及截断输出归档集中存放在控制面 `AgentDir`；文件读写、命令执行、交互终端、Git 与 Worktree 通过统一的 `Environment` 契约路由到目标执行环境。

单机使用时内置 `local` 环境进程内直连，不需要启动额外守护进程或修改已有会话。

## 环境类型与接入方式

环境配置保存在 `~/.pi-go/agent/environments.json`（权限 `0600`，公开视图与 API 响应均脱敏），可通过 Web/桌面「设置 → 执行环境」或 `pi-go env` 管理。

| 驱动 | 适用场景 | 目标环境要求 | 连接方式 |
|---|---|---|---|
| `local` | 本机默认执行环境（内置，不可删除） | 无 | 进程内直调 |
| `ssh` | 远端 Linux/macOS 服务器 | 常规 `sshd`，**无需预装 pi-go 或 ACP** | 持久 SSH 连接池（复用 `~/.ssh/config`、SSH Agent、密钥或密码）、SFTP v3 与 POSIX shell 回退 |
| `docker` | 本地或指定 Docker Host 上的容器 | 容器可执行 `exec`，**无需预装 pi-go 或 ACP** | `docker exec` 命令/PTY 与流式文件传输 |
| `worker` | 位于 NAT 或内网、无法正向直连的机器 | 运行单二进制 `pi-go worker`（无凭据、无会话落盘） | 反向长连 WebSocket 多路复用流 + 配对令牌鉴权 |

SSH 与 Docker 采用按需懒连接、连接池复用与空闲回收；空闲回收计入活跃命令与 PTY 引用计数，不会误断挂载着活跃终端的连接。会话目录、概览与环境列表读取不触发远端网络 I/O。

## 单会话跨多环境

- **主工作区与活跃环境**：每个项目由 `(environmentId, path)` 唯一标识，会话在创建时绑定主工作区 `(environmentId, cwd)`。系统提示词、主工作区 `AGENTS.md`、项目信任和项目设置始终锚定主工作区，不随切换活跃环境重写静态提示词。
- **渐进式发现与切换**：系统提示词不预注入环境清单，基础工具（`read`/`bash`/`edit`/`write`/`terminal` 及可选 `grep`/`find`/`ls`）保持原有 Schema。模型或用户按需查看可用环境后：
  - **模型自主切换**：通过内置 `pi-go` 控制工具执行 `["env", "list"]`、`["env", "info", "<id>"]`、`["env", "use", "<id>", "<cwd>"]`（运行中经预检后返回 `accepted`，在当前工具批次落盘后的回合边界生效），或在不切主上下文时直接调用 `["env", "exec", ...]`、`["env", "cp", "<srcEnv>:<path>", "<dstEnv>:<path>"]` 跨环境执行与流式复制文件；
  - **用户手动切换**：在 Workbench 顶栏环境切换器或 TUI `/env <id> [cwd]` 切换（会话空闲时立即生效）。
- **持久化与离线恢复**：环境切换以 v3 兼容的 `custom` 条目 `pi-go.environment-change.v1` 记入会话树，分支导航和重开会话会自动对齐对应分支的活跃环境。执行环境离线或容器销毁后，控制面中的历史、搜索、导出依然可读，并可通过 `ForkSessionTo`（或 Web `POST /api/v1/sessions/{id}/fork-to`）直接从离线会话派生到任意在线环境。
- **持久终端归属**：已打开的 `terminal` 始终绑定创建时所属的 `environmentId`；切换会话活跃环境不会关闭旧环境的终端，新打开的终端落在新的活跃环境。

## 安全与隔离边界

- **凭据不外流**：非 `local` 驱动严禁继承控制面进程 `os.Environ()`（如 `OPENAI_API_KEY`、`ANTHROPIC_API_KEY`、`PI_GO_WEB_PASSWORD`），仅使用目标机自身环境与该环境配置中显式声明的环境变量；非 `local` 的 `shellPath` 与 `shellCommandPrefix` 同样按环境独立配置。
- **跨 OS 路径与分桶**：非 `local` 路径按目标环境的 `PathStyle`（POSIX/Windows）做词法规范化，物理校验交由对应驱动完成。`local` 会话沿用 `--<编码路径>--` 分桶与裸路径 `trust.json` 键；非 `local` 会话使用 `--env-<id>--<编码路径>--` 分桶与 `env:<id>:<path>` 信任键，不同环境的同名路径互不冲突。
- **统一溢出归档**：远程 `bash`、`terminal` 与 `pi-go` 控制工具的截断完整输出统一归档在控制面 `<agentDir>/artifacts/`，模型通过 `pi-go` 工具 `["artifact", "read", "<ref>"]` 读取，UI 直接从控制面查阅。
- **故障语义**：远程命令或连接取消/断开时立即清理远端进程组/子进程树并返回中断错误（fail-fast，不做断线续接）。`worker` 支持在 Hub 配置与启动参数双向约束 `AllowedRoots`。

## 外部 ACP 后端的多环境协作

Antigravity、OpenCode 等外部 ACP 后端只需在控制面宿主机安装并登录一次，目标执行环境无需安装任何 ACP 组件：

- **远端项目会话**：ACP 子进程锚定在控制面本地按 `(envId, cwd)` 分桶的独立 scratch 目录启动，避免远端路径在宿主机不存在导致启动失败；侧栏文件树、Git 与 Worktree 仍直接指向真实远端工作区。
- **跨环境调用**：无论本地还是远端 ACP 会话，均通过宿主机注入的 `PI_EXECUTABLE` 与流式 loopback 控制桥执行 `"$PI_EXECUTABLE" env list|info|exec|read|write|edit|ls|grep|find|cp ...`，共享控制面已建立的连接池与在线 Worker。

## 命令行用法

```sh
# 环境配置管理
pi-go env list
pi-go env info <env-id>
pi-go env add --id dev-linux --driver ssh --host dev.example.com --user ubuntu --cwd /srv/app --note "Linux 构建机"
pi-go env add --id build-box --driver docker --container my-dev --cwd /workspace
pi-go env test dev-linux
pi-go env remove dev-linux

# 无状态跨环境操作与流式复制
pi-go env exec dev-linux --cwd /srv/app -- go test ./...
pi-go env read dev-linux /srv/app/README.md --offset 1 --limit 80
pi-go env cp local:./artifact.tar.gz dev-linux:/tmp/artifact.tar.gz

# 反向长连 Worker（在位于 NAT/内网的目标机器上运行；token 由 Web/GUI 设置页生成）
pi-go worker --hub https://hub.example.com --token "$PI_WORKER_TOKEN" \
  --id mac-workstation --note "本机工作站（含已授权 gh/kubectl）" --root /Users/dev/projects
```

更多核心职责与接口边界见[核心架构](ARCHITECTURE.md)、[工具、技能与提示模板](tools.md)和[Surface 架构](SURFACES.md)。
