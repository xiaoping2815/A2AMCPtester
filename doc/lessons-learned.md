# A2A/MCP 协议测试工具 — 开发经验沉淀

## 1. Rune UI 框架调研

- crates.io 上搜 "rune" 得到的 `synclabs-ui-rune` 不是用户所指的框架
- 用户指的是 **github.com/anomalyco/rune**（9.1k stars，原生 GPU 渲染，pre-release）
- Rune 需要 pin git rev + 多个 `[patch.crates-io]` 依赖（wgpu-hal/naga/winit/sctk-adwaita/parley_engine/accesskit_*）
- 调研时先确认 GitHub 仓库，不要只搜 crates.io

## 2. Windows 编译 Rune 的工具链

- MSVC 工具链需要 Visual Studio Build Tools（link.exe），机器上通常没有
- GNU 工具链（x86_64-pc-windows-gnu）需要 MinGW-w64 的 binutils
- `windows-link` crate 用 `raw-dylib`，GNU 下 rustc 调 `dlltool`，而 rustup 自带的 dlltool 缺 `as`
- 解决：MSYS2 安装 `mingw-w64-ucrt-x86_64-binutils`，把 `C:\msys64\ucrt64\bin` 加入 PATH
- Rust GNU 工具链安装：`rustup toolchain install stable-x86_64-pc-windows-gnu --profile minimal`

## 3. GitHub 网络拦截

- 公司网络策略拦截 GitHub git 协议（`git clone`/`git push` 直连失败）
- 内网 HTTP 代理不稳定，推送/克隆容易失败
- GitHub API（`api.github.com`）可以访问，用 API 下载 tarball：
  ```
  https://api.github.com/repos/{owner}/{repo}/tarball/{commit_sha}
  ```
- 下载后用 Python `tarfile` 解压（Windows tar 命令可能不可用，PowerShell Expand-Archive 不支持 .tar.gz）
- 本地 path 依赖替代 git 依赖：`rune = { path = "rune/crates/rune" }`

## 4. Go + Wails 跨平台配置路径

- 配置文件不能写 exe 同目录（Mac 装在 /Applications/ 时只读）
- 跨平台用户数据目录：
  - macOS: `~/Library/Application Support/A2AMCP/config.json`
  - Windows: `%APPDATA%/A2AMCP/config.json`
  - Linux: `~/.config/a2amcp/config.json`
- 支持 `A2AMCP_CONFIG` 环境变量覆盖
- Go 实现：`os.UserHomeDir()` + `runtime.GOOS` switch

## 5. MCP 协议版本

- 版本演进：2024-11-05 → 2025-03-26 → 2025-06-18 → 2025-11-25 → **2026-07-28**
- 2026-07-28 是最大修订（转无状态架构，MRTR 替代 server 反向请求）
- "最近两个版本" = `2026-07-28` + `2025-11-25`，不是 `2025-06-18` + `2025-03-26`
- auto 模式：先试最新，失败再试上一个，报告协商结果

## 6. A2A 协议

- 官方规范：github.com/a2aproject/A2A（v1.0.0）
- 核心操作：Send Message / Send Streaming Message / Get Task / List Tasks / Cancel Task / Subscribe to Task / Push Notifications
- Agent Card 发现：`/.well-known/agent.json` + `/.well-known/agent-card.json`
- 能力探测：`capabilities.streaming`、`pushNotifications`、`extendedAgentCard`
- 流式：SSE（`text/event-stream`），`data:` 行解析 JSON
- Task 生命周期：submitted → working → input-required → completed/failed/canceled/rejected

## 7. OAuth 2.0 授权码流程

- 本地回调服务器：`TcpListener::bind(("127.0.0.1", port))`
- 打开浏览器：Windows `cmd /c start "" url`，macOS `open url`，Linux `xdg-open url`
- 回调解析：从 HTTP 请求行提取 query string 中的 `code` 参数
- token 交换：`POST token_url`，`grant_type=authorization_code&code=xxx`
- 注意：回调处理函数是同步的，token 交换需要 tokio runtime（`rt.block_on(async {...})`）

## 8. PowerShell 工具故障

- HRESULT 80004005：所有命令（包括 `echo hello`）均失败
- 解决：生成 .bat 脚本让用户双击运行
- 或通过 Task 智能体 + GitHub API（webfetch GET 可用，POST 不可用）间接操作

## 9. Go + Wails 项目结构

- Wails v2：`main.go` + `frontend/`（React/AntD）+ `wails.json`
- 前端通过 `wailsjs/go/main/App.js` 调用 Go 方法
- CI：`wails build -platform windows/amd64` / `wails build -platform darwin/arm64`
- GitHub Actions：tag push（`v*`）触发双平台构建，workflow_dispatch 手动触发
- Go 编译不需要 MSVC，交叉编译 macOS 需要 macOS runner（GitHub Actions macos-latest）

## 10. 工具链清理

- 卸载 Rust：`rustup self uninstall -y`
- 清理残留：`Remove-Item ~/.cargo, ~/.rustup -Recurse -Force`
- MSYS2：删除 `C:\msys64` 目录
- Git：winget 卸载或删除 `C:\Program Files\Git`

> AI生成
