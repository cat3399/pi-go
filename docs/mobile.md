# pi-go Mobile

Android 应用复用 `surface/ui` 的 React Workbench，通过 Wails WebView 与 Go 网络桥接访问远程
`pi-go web`。会话和 Agent 在服务器上运行，移动端模块不链接 Go Core。宿主更新仅复用根模块的产品信息、文件锁与发布更新包。

## 工具链

- 设备：Android 8.0 / API 26 及以上，arm64-v8a。
- 构建：JDK 21、Android SDK API 35、Build Tools 35.0.0、Platform Tools、NDK 26.3.11579264。
- 环境：`JAVA_HOME` 指向 JDK，`ANDROID_HOME` 指向本机 Android SDK。

使用真机时启用 USB 调试即可，不需要模拟器或 Android 系统镜像。

## 配置与构建

从仓库根目录执行：

```sh
make setup SURFACE=mobile
make doctor SURFACE=mobile
make check SURFACE=mobile
make build SURFACE=mobile
```

产物为 `surface/mobile/bin/pi-go-mobile.apk`。默认构建 debug APK，使用
`~/.android/debug.keystore`。构建 release APK：

```sh
PI_GO_ANDROID_BUILD_TYPE=release make build SURFACE=mobile VERSION=1.2.3
```

APK 能否覆盖升级取决于签名证书是否一致。CI 固定证书与 Secret 配置见
[构建与发布](RELEASING.md)。

## 设备运行

连接已开启 USB 调试的设备后：

```sh
make devices SURFACE=mobile
make dev SURFACE=mobile
```

多设备时指定 adb serial：

```sh
DEVICE_ID=<adb-serial> make dev SURFACE=mobile
```

## 远程 Core

在运行 Agent 的电脑上启动 API：

```sh
PI_GO_WEB_PASSWORD='change-me' ./bin/pi-go web \
  --api-only --listen 0.0.0.0:30141 --cwd /path/to/project
```

在移动端“设置 → 连接”中保存节点名称与 HTTP 局域网地址或 HTTPS endpoint，
点击已保存节点即可切换；每次只连接一个节点，并记住上次选择。
节点可编辑或从列表移除，登录凭据由 Android 原生存储按地址分别保存。
请求由 Go 网络桥接发送；HTTP 不依赖 WebView mixed content 设置，HTTPS 使用系统证书根，
SSE 断开后可以重连。协议见 [Surface](SURFACES.md)，源码归属见
[共享 UI 第三方说明](../surface/ui/THIRD_PARTY_NOTICES.md)。

历史图片按条目与内容块通过鉴权资源接口延迟读取，本地及远端执行环境的工作区文件预览、嵌入式媒体预览与下载统一经所连 Hub 由同一 Go 网络桥代理转发，不从手机直连远端执行机，也不把需要凭据的远端 URL 交给 WebView 直接加载。图片预览限制 10MB，音频/PDF 的嵌入式预览限制 32MB，与桌面本地 IPC 使用同一投影；浏览器 Web 的直接媒体 URL 和 Range 播放方式保持不变。

连接到配置了多执行环境的 Hub 后，移动端可同样在项目目录、文件面板和原生会话顶栏右上角「更多操作」菜单中使用多环境工作区、终端和环境切换，并通过会话菜单向其他在线环境派生会话（详见[执行环境与多机协作](environments.md)）。

## 返回与链接

系统返回先关闭最上层菜单、确认、图片预览或对话框，再退出设置和侧面板。
没有界面层级可返回时，交由 WebView 历史及 Android 默认返回行为处理。
普通 HTTP/HTTPS 外链和公共下载链接由系统浏览器打开，App 保留当前会话；
长按超链接使用 Android 原生菜单，可打开或复制链接地址到系统剪贴板。
应用页面不会导航到远端网站，原生凭据继续由网络桥管理。

## 应用更新

在“设置 → 关于 → 应用更新”检查当前平台的最新版，点击“下载 APK”后由系统浏览器下载，
完成后手动安装。应用不申请安装权限。该入口不依赖远程 Core 连接，版本显示来自已安装的
Android 包；完整说明见[更新程序](usage.md#更新程序)。
