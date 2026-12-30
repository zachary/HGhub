# HGhub（Go · Wails 3）

HGhub 插件驱动视频播放器的 Go + Wails 3 版本，按原 Tauri 2 / Rust 宿主协议重新实现并复用原有 React 前端。

- 宿主核心（`internal/hpp`）：HPP 插件协议、插件管理与分发、QuickJS 插件运行时、网络策略与 Cookie、媒体会话与本地回环代理（Range / HEAD / HLS 改写 / SRT→VTT / 资源变换）、片库与本地存储。
- 应用外壳（`main.go`、`service.go`、`window_state.go`）：Wails v3 服务绑定、无边框窗口、窗口状态持久化、原生菜单、macOS 状态栏托盘、单实例、文件选择与系统浏览器打开。
- 前端（`frontend/`）：复用原 React/TypeScript 界面，通过 `frontend/src/tauri/` 适配层把 `invoke` 映射到 `hghub.BridgeService`。

## 常用命令

```bash
pnpm --dir frontend install
pnpm --dir frontend build      # tsc + 单测 + vite 构建
wails3 generate bindings -ts   # 生成 frontend/bindings
wails3 build                  # 构建 bin/hghub（含前端资源嵌入）
wails3 dev                    # 开发模式
go test ./internal/hpp         # 宿主核心测试
```

需要 Go 1.27+、Node 22+、pnpm 10+、Wails v3.2 CLI（`go install github.com/wailsapp/wails/v3/cmd/wails3@latest`）以及平台 WebView 工具链。

## 结构

```text
main.go / service.go        Wails 应用、BridgeService（Manage/Invoke）
window_state.go             窗口尺寸与最大化状态持久化
internal/hpp/
  prelude.js                插件运行时前导（与宿主桥接）
  runtime.go                QuickJS Worker（quickjs-go 引擎，ES 模块经 esbuild 转 CommonJS）
  manager.go                插件生命周期、调用、设置、线路、Worker 池
  distribution.go           本地/远程导入预览与应用、更新检查、回滚
  updater.go                更新策略、订阅、暂存更新队列
  media.go                  媒体会话、字幕、HLS 改写、回环代理
  network.go / proxy.go     HTTP/Jar/缓存/重试、代理设置与探测
  network_policy.go         严格安全模式与 SSRF 防护
  native.go                 codec / crypto / url / html（Cascadia 选择器）宿主 API
  library.go / store.go     本地片库与插件键值存储
  model.go / forms.go / content.go  返回数据校验（宽进严出）
frontend/src/tauri/         Tauri → Wails 适配层（invoke / window / events）
frontend/src/App.tsx        复用原界面，并接入原生菜单导航事件
```

## 与原 Rust 实现的差异

- 插件运行时基于 `quickjs-go` 的 QuickJS（cgo），每个插件 Worker 串行执行单次 JS 调用，保留预加载缓冲与超时/取消/内存上限；原实现的多调用并发调度被简化为每插件串行调用。
- 媒体预加载/预取缓存未实现（`media.preload` 返回 0 字节），代理保留 Range、HEAD、HLS 改写、字幕转换与 AES/插件资源变换。
- 网页登录（`webview.open`）返回 `UNSUPPORTED`；`meta.requires` 中的 `webview` 能力因此判为不兼容。
- 未移植 Android/iOS 原生工程与文档站生成脚本；协议文档见原仓库 `docs/plugin-protocol`。
- 更新/分发与片库接口保持原 IPC 契约，已通过本地文件导入、复用、回滚与插件调用测试覆盖。

## 许可

沿用原项目 PolyForm Noncommercial 1.0.0，详见 [LICENSE](LICENSE)。
