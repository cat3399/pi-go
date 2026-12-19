# pi-go GUI

桌面应用在 `pi-go-gui` 进程中运行完整的 `application.Service` 和 Agent Runtime，
Workbench 通过 Wails IPC 使用本地 Core。设置中的远程模式使用与 Web UI 相同的 HTTP/SSE 协议。

## 模块

下表路径相对于 `surface/gui/`：

| 路径 | 职责 |
|---|---|
| `main.go` | 桌面入口、窗口、静态资源和 Core 装配 |
| `bridge.go` | 本地 Core 的 query/command/event IPC |
| `update_bridge.go` | 当前 GUI 的发布检查与更新 IPC |
| `frontend/` | Wails 前端宿主 |
| `../ui/` | 共享 Workbench |
| `../web/` | 远程 HTTP/SSE 和认证 |

本 Go module 通过 `replace github.com/cat3399/pi-go => ../..` 链接根模块。
GUI 的源码资料与 Core 一起内嵌，安装规则见[本地源码](self-knowledge.md)。

## 开发与构建

从仓库根目录执行：

```sh
make setup SURFACE=gui
make check SURFACE=gui
make dev SURFACE=gui
make build SURFACE=gui
```

检查使用 Wails `server` build tag，可以在无窗口环境运行。构建输出 `bin/pi-go-gui`。
macOS 需要 Xcode Command Line Tools；Windows 和 Linux 需要对应的编译工具链与 WebView 依赖。

Workbench 提供会话管理、流式对话、模型与思考等级选择、Markdown、图片附件、工具详情、文件预览、
多执行环境工作区、本地/远程模式切换及远程密码登录。公共通信契约见 [Surface](SURFACES.md)，
源码归属与许可证见[共享 UI 第三方说明](../surface/ui/THIRD_PARTY_NOTICES.md)。

## 多执行环境与 Worker 边界

- **Workbench 多环境界面**：通过「设置 → 执行环境」管理环境配置并探测连通性；顶栏右上角「更多操作」菜单折叠「终端」面板开关与原生会话的「执行环境」切换器（手动切换仅在会话空闲时可用）；目录选择器与侧栏文件浏览/预览/上传/下载均按目标环境路由；会话右键菜单支持「派生到其他环境…」（可直接从离线环境会话派生到任意在线环境）。详见[执行环境与多机协作](environments.md)。
- **GUIBridge / IPC 多环境能力**：Go `GUIBridge` 与 Wails IPC 除上述界面入口外，还按 `env` 参数化路由项目信任、技能列表、Git 状态/差异与 Worktree 操作，与 `application.API` 保持对称契约。
- **反向 Worker 边界**：桌面应用本地独立模式在进程内直接运行 Core，不对外暴露 HTTP/WebSocket Worker Hub 端点。本机模式可直接连接并操作 `ssh` 与 `docker` 环境；如需配对位于 NAT/内网的反向连接 `pi-go worker` 节点，请先部署 `pi-go web` 作为 Hub，再在桌面「设置 → 连接」以远程模式接入该 Hub。

在“设置 → 关于 → 应用更新”中检查并更新本机 GUI，也可运行 `pi-go-gui update --check`
或 `pi-go-gui update`。更新后退出并重新打开应用；行为与恢复方法见[更新程序](usage.md#更新程序)。
