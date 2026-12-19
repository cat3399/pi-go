# 配置与目录

| 内容 | 默认位置 |
|---|---|
| 用户设置 | `~/.pi-go/agent/settings.json` |
| Provider 凭据 | `~/.pi-go/agent/auth.json` |
| 模型配置 | `~/.pi-go/agent/models.json` |
| 执行环境配置 | `~/.pi-go/agent/environments.json` |
| 会话 | `~/.pi-go/agent/sessions/<编码后的工作目录>/`（非 `local` 为 `--env-<id>--<编码路径>--`） |
| 截断输出与终端日志归档 | `~/.pi-go/agent/artifacts/` |
| 模型失败原始记录 | `~/.pi-go/agent/diagnostics/providers/` |
| 项目目录列表 | `~/.pi-go/agent/projects.json`（按 `(environmentId, path)` 隔离） |
| 项目信任记录 | `~/.pi-go/agent/trust.json`（非 `local` 按 `env:<id>:<path>` 隔离） |
| 用户技能、模板 | `~/.pi-go/agent/skills/`、`prompts/` |
| 项目设置、技能、模板 | `<主工作区>/.pi-go/settings.json`、`skills/`、`prompts/` |
| 内置源码和文档 | 正式版 `~/.pi-go/knowledge/<版本号>/`；开发版见[本地源码](self-knowledge.md) |

`PI_GO_AGENT_DIR` 覆盖用户数据目录；支持 `--agent-dir` 的入口以该参数为最高优先级。相对路径
相对于指定的工作目录解析，`~` 展开为用户主目录。内置资料放在所选 agent 目录的同级
`knowledge` 目录下。`--help` 与 `--version` 不初始化数据目录。

TUI、Web 和 GUI 的 `--docs-dir` 可以指定替代文档目录。该选项只覆盖文档位置，
README 和源码位置由随二进制携带的资料决定。

全局 `settings.json` 示例：

```json
{
  "defaultProvider": "openai",
  "defaultModel": "gpt-4.1",
  "defaultThinkingLevel": "medium",
  "steeringMode": "one-at-a-time",
  "followUpMode": "one-at-a-time",
  "compaction": { "enabled": true },
  "retry": { "enabled": true },
  "images": { "autoResize": true }
}
```

### 控制面配置与工作区文件边界

- **控制面集中配置（`<agentDir>`）**：`settings.json`、`auth.json`、`models.json`、`environments.json`、`projects.json`、`trust.json`，以及控制面全局 `skills/`、`prompts/`、`sessions/`、`artifacts/`、`drafts/` 和 `diagnostics/` 统一存放在运行 Core 的宿主机，不复制到远端执行环境。
- **工作区级项目文件（`<主工作区>`）**：项目级 `.pi-go/settings.json`、`skills/`、`prompts/` 与自定义提示词锚定在会话主工作区 `(environmentId, cwd)`，经对应 `(environmentId, path)` 项目信任后生效；项目根目录和祖先目录的 `AGENTS.md` / `CLAUDE.md` 作为共享项目指令加载，`.agents/skills` 的发现规则保持独立。用户和项目的 `SYSTEM.md` 替换默认系统提示，`APPEND_SYSTEM.md` 追加指令，同类文件优先选择项目版本。修改后可使用 `/reload`。
- **Shell 与进程环境隔离**：`settings.json` 中的本机 `shellPath` / `shellCommandPrefix` 仅作用于 `local`；非 `local` 执行环境的 `shellPath`、`commandPrefix` 与附加环境变量在 `environments.json` 中按环境独立配置，不继承宿主机 `os.Environ()`。

上下文交接的余量阈值与兼容规则见[上下文管理](context-management.md#提醒与余量)。

## 执行环境配置

`<agentDir>/environments.json` 与 `settings.json`、`auth.json`、`models.json` 同属控制面核心配置文件，可通过 `pi-go env add` / `remove`、Web/桌面「设置 → 执行环境」或直接编辑文件管理。写入受跨进程文件锁 `environments.json.lock` 保护并采用原子替换，文件权限固定为 `0600`。

顶层结构包含 `version`（当前为 `1`）与 `environments` 数组（内置 `local` 环境默认可用，仅在自定义覆盖时落盘）：

```json
{
  "version": 1,
  "environments": [
    {
      "id": "dev-linux",
      "name": "Linux Build Box",
      "driver": "ssh",
      "description": "Linux 构建与测试环境",
      "defaultCwd": "/srv/app",
      "shellPath": "/bin/bash",
      "commandPrefix": "source ~/.profile",
      "env": { "GOPROXY": "https://proxy.golang.org,direct" },
      "ssh": {
        "host": "dev.example.com",
        "port": 22,
        "user": "ubuntu",
        "identityFile": "~/.ssh/id_ed25519",
        "knownHosts": "~/.ssh/known_hosts",
        "useSshConfig": true
      }
    }
  ]
}
```

- **通用字段**：`id`（1–64 位 `[a-zA-Z0-9._-]`，不能为 `.`、`..`，`local` 保留给内置本机驱动）、`name`、`driver`（`local` | `ssh` | `docker` | `worker`）、`description`、`defaultCwd`、`shellPath`、`commandPrefix`、`env`（附加环境变量键值表）。
- **驱动专有字段**：
  - `ssh`：`host`（必填，可为 `~/.ssh/config` 别名）、`port`、`user`、`identityFile`、`password`、`knownHosts`、`insecureIgnoreHostKey`、`useSshConfig`（默认启用 `~/.ssh/config` 解析）。
  - `docker`：`container`（必填，容器名或 ID）、`host`（覆盖 `DOCKER_HOST`）、`user`（`docker exec -u`）、`binary`（默认 `docker`，可指定 `podman` 等兼容 CLI）。
  - `worker`：`tokenHash`（仅保存配对令牌的 `sha256:...` 摘要，不落盘明文）、`allowedRoots`（允许访问的根目录白名单）。
- **密钥脱敏与容错**：所有 API、UI 与 CLI 输出均自动剥离 `ssh.password` 和 `worker.tokenHash`，仅返回存在标记 `hasPassword` / `hasToken`；更新已有配置时省略密钥字段会保留原磁盘密钥。单条非 `local` 配置解析或校验失败仅将该条目标记为 `error` 状态，不影响 `local` 及其他有效环境加载。

各驱动连接机制、状态语义、单会话跨环境切换与 Worker 配对流程详见[执行环境与多机协作](environments.md)。

## 环境变量

| 变量 | 用途与边界 |
|---|---|
| `PI_GO_AGENT_DIR` | 覆盖控制面用户数据目录（优先级低于显式 `--agent-dir`） |
| `PI_CODING_AGENT_DIR` | 仅在首次启动自动导入时指定旧目录来源，不影响已初始化的数据目录 |
| `PI_GO_WEB_PASSWORD` | `pi-go web` 绑定非 loopback 地址时的登录密码 |
| `PI_WORKER_TOKEN` | `pi-go worker` 省略 `--token` 时的默认反向配对令牌 |
| `PI_ENVIRONMENT_ID` | 运行时注入：原生 `bash`/`terminal` 中为当前活跃环境 ID；远端外部 ACP 会话中为目标环境 ID |
| `PI_REMOTE_CWD` | 运行时注入：外部 ACP 会话指向远端工作区时的目标工作目录 |
| `PI_EXECUTABLE` | 运行时注入：当前运行的 `pi-go` 二进制路径（仅 `local` 工具与外部 ACP 宿主机进程，绝不透传至非 `local` 环境） |
| `PI_SESSION_*` | 会话元数据与控制桥：`PI_SESSION_ID`（当前会话 ID）、`PI_SESSION_FILE`（仅 `local` 持久原生会话）、`PI_SESSION_AGENT_DIR`（控制面数据目录，仅注入外部 ACP 宿主机进程及旧版 `AttachSession` 嵌入方，不注入使用内置 `pi-go` 工具的原生 `local` bash 会话）、`PI_SESSION_ENDPOINT` 与 `PI_SESSION_TOKEN`（外部 ACP 宿主机及 `AttachSession` 专属 loopback 控制桥，绝不透传至非 `local` 环境） |

按工具与后端细分的变量注入与清除规则见[当前模型、环境与会话](self-knowledge.md#当前模型、环境与会话)。

## 模型传输

`settings.json` 的 `transport` 选择支持多种传输方式的模型请求使用哪种方式：

| 值 | 行为 |
|---|---|
| `auto`（默认） | Codex 默认尝试 WebSocket；普通和 Azure Responses 在渠道或模型声明支持时尝试，可使用增量上下文。 |
| `sse` | 使用 HTTP SSE。 |
| `websocket` | 尝试 WebSocket，每次发送完整上下文。 |
| `websocket-cached` | 尝试 WebSocket；条件满足时使用 `previous_response_id` 和增量输入，否则发送完整上下文。 |

`transport` 是设置级选择；渠道或模型可以通过 `compat.supportsWebsockets` 声明能力，
配置示例见[模型配置](models.md#responses-websocket)。`sse` 始终选择 SSE；显式声明能力为
`false` 时，即使选择了 WebSocket 也会使用 SSE。普通 Responses 未声明能力时，显式选择
`websocket` 或 `websocket-cached` 仍会尝试 WebSocket。

即使显式选择 WebSocket，流开始前连接失败也可能回退 SSE；流开始后不会在同一次请求中切换。

## 模型失败与重试

自动重试默认开启，失败后最多再请求 3 次，依次等待 2、4、8 秒：

```json
{
  "retry": { "enabled": true, "maxRetries": 3, "baseDelayMs": 2000 }
}
```

网络异常、单次模型请求超时、服务端过载、流提前结束和无法解析的响应都允许有限重试。
用户取消、认证或明确的请求配置错误、额度耗尽不重试；上下文超限保留错误和当前窗口，等待显式交接或调整模型。
会话重试保留已完成的工具结果，只重新请求失败的模型回复。标题生成使用会话的重试设置，
模型连通性测试使用全局重试设置。`retry.provider.maxRetries` 是独立的 provider 内部重试次数，
默认 0；通常保持默认即可。

每次失败的模型请求都会在 `diagnostics/providers/` 留下同名的两个文件：

- `failure-*.json`：时间、会话和模型、请求地址、请求内容（Base64）、HTTP 状态、服务端请求 ID、
  具体错误及响应原文路径。`attempt` 是本次 provider 调用中的尝试序号。
- `failure-*.response`：HTTP 响应的原始字节，包括解析失败的内容和出错前已收到的流内容。
  WebSocket 使用逐帧 JSONL，每行的 `data` 是原始帧内容的 Base64，保留帧边界和非法 UTF-8。

记录发生在解析和 JSON 修复之前，不随错误显示文本截断。HTTP 错误正文完整读取并保存；
断流、超时或解析提前终止时保存已经收到的字节，JSON 中记录是否读到 EOF 及读取错误。
会话失败消息的 `diagnostics` 关联这些文件。重试或 WebSocket 回退成功后，先前失败的记录仍保留；
成功请求的临时捕获会清理。诊断写入失败通过 `recordingError` 报告，不替换原本的模型错误。
诊断目录和文件使用私有权限，不保存请求认证头。

## 首次导入

默认用户目录尚不存在时，pi-go 会从已有的 `~/.pi/agent` 一次性导入数据。若设置了
`PI_CODING_AGENT_DIR`，它只用于选择这次导入的来源。显式设置 `PI_GO_AGENT_DIR` 或
`--agent-dir` 表示使用独立的指定目录，不自动从其他用户目录导入。

导入包括配置、凭据、会话、技能、模板、用户指令，以及已有的 pi-go 项目和信任记录。项目的
`.pi` 在首次使用该项目时单独导入 `.pi-go`。已存在的目标目录是权威数据，不做合并或覆盖，
后续启动不再从旧目录加载默认资源。

导入保留来源，通过临时目录完成复制后一次性发布目标。完成记录在目标的 `.migration.json`，
包括复制文件、跳过的资源和格式诊断。中途失败保留临时目录，目标保持不存在，下次可以重试。
并发启动由进程锁串行化，进程退出后锁自动释放。

设置中的技能、模板和会话目录引用，以及会话头部的 `parentSession`，会按导入范围重新定位。
树内符号链接指向新位置；指向外部共享资源的链接保留其外部引用。凭据和配置文件会成为新的
私有普通文件。自定义指令、命令内容和历史消息保持原内容，不对任意文本做路径替换。

扩展、主题、工具下载缓存和进程锁不会导入；跳过项记录在导入清单，源文件不变。

完整设置字段以 `internal/model/runtime.go` 的 `Settings`、校验和默认值方法为准；
认证与模型配置分别见 [Provider](providers.md) 和 [模型](models.md)。
