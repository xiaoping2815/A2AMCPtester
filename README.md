# A2AMCP 协议测试工具

一个用来验证 **MCP Server** 与 **A2A Agent** 是否真的可用的桌面工具。支持 GUI、CLI 两种用法，并且自身可以作为一个 MCP Server，被其他 Agent 调用。

- **GUI**：双击即用（React + Ant Design，亮色主题）
- **CLI**：六条命令，可进流水线
- **内置 MCP Server**：对外暴露 6 个工具，供其他 Agent 调用

## 特性

| 能力 | 说明 |
|---|---|
| MCP 测试 | `initialize` 握手、版本协商与回退、capabilities 判断、tools/resources/prompts 分页拉全、`tools/call` 试调用 |
| **MCP OAuth** | **完整授权链路：401 探测 → RFC 9728 资源元数据 → RFC 8414 授权服务器元数据 → RFC 7591 动态注册(DCR) → RFC 7636 PKCE(S256) → 授权码换 token → 自动刷新** |
| A2A 测试 | Agent Card 发现、`message/send`、`message/stream`（含状态序列）；任务管理 `tasks/get`、`tasks/cancel`、`tasks/list`（CLI） |
| **期望校验（断言）** | **通过/警告/失败/未验证四态；MCP 校验协议版本、必需/禁止工具、工具数量、资源、提示模板（纯协议拉取，不调用大模型）；A2A 校验技能、流式、消息、响应文本、耗时，模型生成/验证链路走 OpenAI → A2A；耗时超标只给警告，失败项写入报告/历史并展示原因** |
| **大模型 → A2A 对话** | **在 OpenAI 页选择模型配置和 A2A Agent，以 SSE 流式调用 OpenAI 兼容 `/chat/completions` 实时显示回答，再自动以 A2A `message/send` 转发给 Agent；支持取消生成、异步 Task 轮询、本地持久化多会话、包含 A2A 回复的双向多轮上下文** |
| **连接器校验** | **支持 WorkBuddy / TeleAgent(TA) 两套规范**，上传 Connector zip 离线校验：包结构、元信息、MCP/CLI 配置、凭证表单、Skill 文档、安全扫描、版本兼容性 |
| 凭据 | Bearer（支持 `env:变量名` 引用）、OAuth 授权（凭据持久化到配置） |
| 环境 | `profile`（默认 `stable`，可设 dev/pre/prod）常驻显示，生产环境执行需二次确认 |
| 报告 | 单文件 HTML（亮色 CSS，KPI + 汇总 + 明细）；CLI 另支持 CSV（UTF-8 BOM）、JUnit XML（CI）、JSON 结构化导出 |
| 内置服务 | 可选 Bearer 鉴权、可配监听地址、并发上限、端口自动回退 |

## 连接器（Connector）包校验

支持两套交付规范，在页面顶部选择规范类型后上传 zip 即可。**全部本地解析，不上传任何文件。**

| 规范 | 依据文档 | 适用 |
|---|---|---|
| **WorkBuddy** | [open.workbuddy.cn/docs/connector](https://open.workbuddy.cn/docs/connector) | WorkBuddy / CodeBuddy 生态 |
| **TeleAgent（TA）** | 《TeleAgent Connector 第三方开发者对接规范》v1.0 | TeleAgent 应用连接专区 |

命令行：

```bash
a2amcp-tester --cli connector ./my-connector.zip                 # 默认 WorkBuddy 规范
a2amcp-tester --cli connector ./my-connector.zip --spec ta       # 按 TA 规范
```

输出评分（0-100）、阻断性问题、警告与修复建议；有阻断问题时 CLI 退出码为 1，可直接接入提交流水线。

> **校验口径：只做格式校验，字段内容允许为空。** 即检查「字段是否存在、类型是否正确、取值是否合法、跨文件引用是否一致」，不检查文案长度、是否填写了内容。例如 `"name": ""` 通过，`"name": 123` 报错；`url` 字段必须声明，但可以留空。

### 两套规范的关键差异

工具会自动按所选规范切换判定，同一个包用不同规范校验会得到不同结论：

| 维度 | WorkBuddy | TeleAgent（TA） |
|---|---|---|
| 中文字段后缀 | `_zh`（`name_zh`） | **`_cn`**（`name_cn`），原字段填英文 |
| 英文标识字段 | 需 `name_en` / `description_en` | 原字段 `name` / `description` 即英文 |
| 多语言写法 | 平行字段 | 平行字段，**禁止对象写法** `{"zh":..,"en":..}` |
| `auth_mode` | 省略 / `server-side` / `token` | 省略 / **仅 `token`**（OAuth 由客户端内置托管） |
| `server_auth` | server-side 时必填 | **不存在该字段**，出现即提示 |
| 版本字段 | `minWorkbuddyVersion` | **`minTeleagentVersion`** |
| `type` 取值 | `mcp` / `cli` | `mcp` / `cli` / **`skill-only`** |
| 提交目录名 | 无强制要求 | **必须等于 `source`** |
| MCP Server key | 建议同 source | **必须等于 `source`** |
| 私有字段 | 未禁止 | **禁止规范外字段**（警告并要求移除） |
| 版本兼容 | 特性→版本速查表 | v3.0.0 起全量支持，通常无需声明 |

### 检查项

| 类别 | 覆盖内容 |
|---|---|
| 包结构 | `connector-meta.json` 存在且为合法 JSON；`mcp.json`/`cli.json` 二选一；自动剥离 zip 顶层目录；TA 校验目录名=source |
| 元信息 | 字段存在性与类型、中文字段后缀（`_zh`/`_cn`）、`source` 命名、`version` 语义化、`type`/`auth_mode` 枚举、示例为字符串数组、TA 多语言禁止对象写法与私有字段 |
| MCP 配置 | 仅允许一个 Server、key 命名（TA 要求等于 source）、传输类型枚举、按类型要求声明 `url`/`command` 字段、**强制 HTTPS**、`args`/`headers`/`env`/`timeout` 类型 |
| CLI 配置 | `init`/`status`/`unAuth` 三平台字段结构、`type` 必须为 `cli`、`auth` 支持多步数组、`statusMatch` 与 `statusMatchJson` 互斥、`authQrModal` 与 `authDeviceFlow` 互斥、正则合法性、禁止硬编码客户端目录 |
| 凭证表单 | `token-schema.json` 顶层字段与 `fields[]` 结构、`type` 枚举、敏感字段必须 `password`、**`${VAR}` 占位符与 `fields[].key` 双向一致性** |
| 服务端授权 | 仅 WorkBuddy：`mcp_oauth` 的 `server_url`；`oauth2_code` 的 `oauth2` / `provider_config` 结构、枚举取值、禁止系统维护字段 |
| Skill 文档 | CLI 方案必须提供；TA `skill-only` 必须提供；frontmatter 含 `name`/`description`；支持 `skills/SKILL.md` 单 Skill 布局 |
| 图标 | `icon.svg`/`icon.png` 存在与有效性 |
| 安全 | 私钥、AWS/GitHub/OpenAI/Slack Token、JWT、高熵密钥的字面量（自动放行 `${VAR}` 与示例占位符） |
| 版本兼容 | 按所选规范的版本字段与特性表推算下限；`max ≥ min` |

> 规则编号（如 `META-02`、`MCP-11`、`TOK-07`、`SA-05`、`SEC-01`、`VER-03`）对应规范条目，便于对照修改。
>
> 文案类建议（描述长度、示例数量、Skill 正文充实度、未声明最低版本）以 **提示（info）** 呈现，不影响评分与提交结论。

## OAuth 保护的 MCP 服务

很多线上 MCP 服务（如 `https://mcp.58pic.com/mcp`）只接受 OAuth，直接请求会返回：

```
HTTP 401
WWW-Authenticate: Bearer realm="...", resource_metadata="https://.../.well-known/oauth-protected-resource"
```

本工具内置完整客户端实现，无需手工拼参数：

1. 添加 Server 时把「鉴权方式」选为 **OAuth**
2. 列表里点 **授权** → 自动完成发现与客户端注册，并弹出授权链接
3. 在浏览器/手机完成登录，回调自动落到本机 `127.0.0.1`，凭据写入配置
4. token 到期前自动用 `refresh_token` 续期；也可点「刷新」手动续

点「探测 OAuth 支持」可先看该服务的能力（是否支持 DCR、PKCE、有哪些 scope），不触发授权。

> 授权必须在真实浏览器里由你本人登录，工具不代填账号密码、不保存登录态，只保存换取到的 token。

命令行同样可用：

```bash
a2amcp-tester --cli oauth https://mcp.58pic.com/mcp
```

## 快速开始

### 直接下载（推荐）

到 [Releases](https://github.com/xiaoping2815/A2AMCPtester/releases/latest) 下载对应平台产物：

| 平台 | 文件 | 说明 |
|---|---|---|
| Windows (x64) | `a2amcp-tester.exe` | 单文件，双击即用 |
| macOS (Apple Silicon / arm64) | `a2amcp-tester-darwin-arm64.app.zip` | 解压后拖进「应用程序」 |

**macOS 首次打开会被 Gatekeeper 拦截**（未做代码签名）：右键点 App → 打开，或到 系统设置 → 隐私与安全性 点「仍要打开」。之后可正常双击。

> 仅提供 arm64，Intel Mac 需自行编译。

### 从源码构建

**一条命令出双平台产物：**

```powershell
powershell -ExecutionPolicy Bypass -File build-all.ps1
```

脚本会依次完成：`go vet` → 单元测试 → 本地编译 Windows → 推送触发 GitHub Actions 编译 macOS → 汇总两个产物到 `dist/`。

常用参数：

| 参数 | 作用 |
|---|---|
| `-SkipMac` | 只编译 Windows，不走云构建 |
| `-SkipPush` | 不推送代码（仅本地出 Windows） |
| `-OutDir dist` | 指定汇总目录 |

**关于 macOS 交叉编译的说明**：Wails 官方不支持在 Windows 上交叉编译 macOS（需要 macOS SDK 与 Cocoa 框架，会提示 `Crosscompiling to Mac not currently supported`）。因此本项目的 macOS 产物由 GitHub Actions 的 macOS runner 原生编译，脚本只负责拉取汇总。这也是 `-platform windows/amd64,darwin/arm64` 无法一次出双平台包的原因。

单独构建某个平台：

```bash
wails build -platform windows/amd64 -clean   # Windows
wails build -platform darwin/arm64 -clean    # macOS（需在 macOS 上执行）
```

产物：`build/bin/a2amcp-tester`（Windows 为 `a2amcp-tester.exe`，macOS 为 `a2amcp-tester.app` 应用包）。

> ⚠️ 构建前请关闭正在运行的程序，否则 Wails 无法替换 `build/bin` 下的文件。脚本会检测并提示。

### 运行

```bash
./build/bin/a2amcp-tester            # GUI
./build/bin/a2amcp-tester --cli mcp http://host/mcp   # CLI
```

### 自动更新

GUI 顶部「检查更新」会查 GitHub 最新 Release：

- **Windows**：自动下载、备份旧 exe、替换并重启
- **macOS**：下载 zip 到「下载」文件夹，提示手动解压覆盖（程序在 `.app` 包内，无法自替换）
- 下载后按 GitHub Release API 提供的 `size` 与 `sha256` digest 校验文件完整性；校验失败不会替换旧版本

## 配置

默认读取用户数据目录下的 `config.json`，可用环境变量 `A2AMCP_CONFIG` 指定其它路径：

| 平台 | 默认配置路径 |
|---|---|
| Windows | `%APPDATA%\A2AMCP\config.json` |
| macOS | `~/Library/Application Support/A2AMCP/config.json` |
| Linux | `~/.config/a2amcp/config.json` |

```json
{
  "schema_version": 2,
  "profile": "stable",
  "tool_version": "0.18.2",
  "protocol_versions": ["2026-07-28", "2025-11-25"],
  "mcp_servers": [
    {
      "id": "mcp-1",
      "name": "demo-mcp",
      "url": "http://127.0.0.1:8000/mcp",
      "auth": { "type": "bearer", "token": "env:MCP_TOKEN" },
      "protocol_version": "auto",
      "expect": {
        "protocol_version": "2025-11-25",
        "required_tools": ["echo"],
        "forbidden_tools": ["rm"],
        "min_tools": 1,
        "max_latency_ms": 3000
      }
    }
  ],
  "a2a_agents": [
    {
      "id": "a2a-1",
      "name": "demo-agent",
      "url": "http://127.0.0.1:8001",
      "auth": { "type": "none" },
      "expect": {
        "required_skills": ["echo"],
        "require_streaming": true,
        "require_message": true,
        "response_contains": "收到",
        "max_latency_ms": 5000
      }
    }
  ],
  "openai_configs": [
    {
      "id": "ai-1",
      "name": "demo-llm",
      "base_url": "https://api.openai.com/v1",
      "api_key": "env:OPENAI_API_KEY",
      "model": "gpt-4o-mini",
      "temperature": 0.7,
      "max_tokens": 0,
      "system_prompt": ""
    }
  ]
}
```

凭据不要写明文：`"token": "env:MCP_TOKEN"` 或 `"api_key": "file:C:/secrets/key.txt"`，运行时解析。

### 期望校验（断言）

在 MCP / A2A 页每个目标的「期望」按钮中配置，或直接写入配置文件的 `expect`。保存后旧结果会被清除，需重新点击「测试」得到按新期望计算的判定。

| 目标 | 可校验字段（`expect`） | 说明 |
|---|---|---|
| MCP | `protocol_version`、`required_tools`、`forbidden_tools`、`min_tools`、`required_resources`、`required_prompts`、`max_latency_ms` | 仅使用 MCP 协议本身（initialize、tools/resources/prompts list），**不接入大模型**；资源和提示模板可按 URI/名称或模板名匹配 |
| A2A | `protocol_version`、`required_skills`、`require_streaming`、`require_message`、`response_contains`、`max_latency_ms` | 校验 Agent Card 技能、message/send、message/stream 状态到达 completed、响应文本包含；A2A 的大模型生成/验证链路使用 OpenAI 页的「大模型 → A2A 对话」 |

判定口径：

- **通过（pass）**：连通且配置的断言全部满足
- **警告（warn）**：连通、无失败项，但有 `max_latency_ms` 超标，或流式调用成功却未以 `completed` 收尾（只警告，不误判失败）
- **失败（fail）**：未连通，或任一断言不满足（报告会列出具体缺失工具、禁止工具出现、响应不包含等实际值）
- **未验证（unverified）**：连通但未配置任何期望；不再把“只看连通”静默算作满足业务期望

MCP 与 A2A 的首次探测结果仍要求连通；配置了期望且失败时，批量 `all/report`、报告/JUnit、测试历史都会记为失败。历史行新增 `verdict` 与 `assertions` 数量。**未配置期望的“未验证”不再算作通过**：批量 `all/report` 会单独统计未验证项并返回非 0，JUnit 记为 skipped，JSON 报告单独给出 `unverified` 数量。

### 大模型 → A2A 对话

在 GUI 的「OpenAI」页添加模型配置（Base URL、模型名、API Key、temperature、max_tokens、可选 System Prompt），再在下方选择模型和 A2A Agent，输入内容即可：

1. 以 `stream:true` 调用 `{base_url}/chat/completions`（自动兼容 Base URL 末尾是否带 `/v1`、`/`、或已写完整的 `/chat/completions`），通过 SSE 实时显示正文增量；若服务端忽略 `stream` 返回普通 JSON 会自动回退解析。API Key 只在调用瞬间解析，不写入结果、日志、会话或报告。
2. 生成过程中可点击「取消生成」，会立即中断大模型流读取或正在等待的 A2A 请求/任务轮询；已输出的部分内容会保留展示。
3. 把模型生成的回答作为文本消息发送给 Agent Card 声明的 JSON-RPC 端点（跨源/降级端点不会附带 Authorization）。
4. 如果 Agent 返回 `submitted`/`working` 异步 Task，会按 `tasks/get` 轮询到 `completed`/`failed`/`canceled`/`rejected` 等终态；`input-required`/`auth-required` 会提示需要人工处理。
5. 每轮对话自动持久化到配置目录的 `reports/conversations/<会话ID>.json`，页面支持历史会话下拉切换、新建对话、删除当前会话；会话文件只保存脱敏后的模型/Agent 标签与结果，不保存任何 API Key/Token。
6. 多轮上下文由后端从持久化会话还原：除用户输入与大模型上轮输出外，还会把上一轮 **A2A Agent 的真实回复**一并提供给模型，形成双向上下文；同一会话绑定首次选择的模型与 Agent，切换需新建对话。
7. 页面逐轮展示用户输入、实时/最终大模型回答、A2A Agent 回复及耗时/token 用量；结果也会写入报告条目和测试历史（报告/历史保留每个模型+Agent 组合的最新一轮，完整多轮保存在会话文件中）。

> 带 reasoning 的模型（例如 DeepSeek 系列）会把部分 `completion_tokens` 用于内部推理。`max_tokens` 过小可能只消耗推理 token 而没有正文，建议留空（使用服务端默认值）或设置为 512 及以上。

## CLI

| 命令 | 作用 |
|---|---|
| `--cli mcp <url> [--token T] [--version V]` | 测试单个 MCP Server（可选 Bearer Token、指定协议版本） |
| `--cli a2a <url> [--token T]` | 测试单个 A2A Agent（可选 Bearer Token） |
| `--cli tool <mcp_url> <tool> [--args JSON] [--token T]` | 调用 MCP 工具（先初始化握手，支持 JSON 参数） |
| `--cli task <a2a_url> <task_id> [--token T] [--cancel] [--json]` | 查询 A2A 任务状态/回复；加 `--cancel` 请求取消任务 |
| `--cli tasks <a2a_url> [--token T] [--context ID] [--page-size N] [--page-token P] [--json]` | 列出 A2A 任务，可按 context 过滤与分页 |
| `--cli history [--limit N] [--json] [--kind MCP\|A2A\|OpenAI] [--profile NAME] [--failed] [--search TEXT] [--clear]` | 查看/筛选测试历史（默认最近 20 条，支持 JSON 输出）；`--clear` 清空历史文件 |
| `--cli openai <base_url> <model> <api_key> [--stream] [--prompt TEXT]` | 调用 OpenAI 兼容 `/chat/completions` 做连通性验证；`--stream` 实时打印 SSE 正文 |
| `--cli chat <base_url> <model> <api_key> <a2a_url> <prompt>` | 大模型生成回答并转发给 A2A Agent，打印两段回复与耗时/token |
| `--cli oauth <url>` | 执行 OAuth 授权（发现→DCR→PKCE→换 token），可加 `--save` 写入配置 |
| `--cli connector <zip>` | 校验 Connector 交付包，`--spec workbuddy\|ta` 指定规范（默认 workbuddy） |
| `--cli all\|report [--format html\|csv\|json\|junit] [--out path] [--title text]` | 批量测试并导出报告；默认 HTML，可选 CSV/JUnit XML/JSON 与自定义输出路径 |
| `--cli serve [--bind addr] [--port n] [--token t]` | 以 MCP Server 形式常驻（默认 `127.0.0.1:7801`） |

## 作为 MCP Server 被调用

```json
{
  "mcpServers": {
    "a2amcp-tester": { "url": "http://127.0.0.1:7801/mcp" }
  }
}
```

对外工具：`list_targets`、`check_mcp`、`check_a2a`、`call_mcp_tool`、`run_all`、`export_report`。

> 默认只监听 `127.0.0.1`。需要跨机访问时显式设置 `--bind 0.0.0.0` 并配置 Bearer 鉴权。

## 模块结构

| 文件 | 职责 |
|---|---|
| `main.go` | App struct + Wails 绑定 + 入口 |
| `config.go` | AppConfig / AuthConfig / env 凭据 / 校验 |
| `mcp.go` | MCP 版本协商 / capabilities / 分页 / tools/call / 报告 |
| `oauth.go` | **OAuth 2.1 客户端：元数据发现 / DCR / PKCE / token 交换与刷新** |
| `connector.go` | **Connector 校验引擎：结构 / 元信息 / 配置 / 凭证 / Skill / 安全 / 版本** |
| `connector_workbuddy.go` | WorkBuddy 规范规则定义（`_zh`、server_auth、4.x 版本表） |
| `connector_ta.go` | TeleAgent 规范规则定义（`_cn`、无 server_auth、skill-only、私有字段管控） |
| `a2a.go` | A2A 卡片 / message/send / stream 状态序列 / 报告 |
| `a2a_tasks.go` | **A2A 任务管理：tasks/get、tasks/cancel、tasks/list 与文本报告** |
| `openai.go` | **OpenAI 兼容 `/chat/completions` 调用、大模型 → A2A 转发、异步 Task 轮询与结构化结果** |
| `conversation.go` | **对话会话持久化（reports/conversations/）、多会话列表/读取/重命名/删除、双向多轮上下文还原** |
| `server.go` | 内置 MCP Server（net/http / 鉴权 / 限流 / 端口回退） |
| `report.go` | HTML 报告渲染 / history |
| `report_export.go` | **CSV / JUnit XML / JSON 报告导出与 `--cli report --format` 参数处理** |
| `expectation.go` | **期望配置、四态判定引擎、MCP/A2A 断言执行与断言报告** |
| `build/make_icon.py` | **应用图标生成脚本（Pillow）：输出 appicon.png、Windows icon.ico、macOS iconfile.icns 与前端 favicon** |
| `cli.go` | CLI 模式 |
| `cli_extra.go` | **CLI 扩展：mcp/a2a 可选 Token、tool、task/tasks、history、openai --stream** |
| `zz_regression_test.go` / `oauth_test.go` / `connector_test.go` / `connector_ta_test.go` / `*_fix_test.go` / `openai_test.go` | 回归测试（配置、服务、OAuth 全链路、两套 Connector 规范、MCP/A2A 协议、安全与更新、OpenAI→A2A 对话） |
| `frontend/dist/index.html` | 五页 UI（MCP / A2A / 连接器 / OpenAI / 服务，React + Ant Design） |

## 文档

| 文档 | 内容 |
|---|---|
| [doc/design.md](doc/design.md) | **历史设计讨论稿（已标注过时）**：旧 Rust 架构、功能地图、界面结构、技术选型取舍；仅作回迁参考 |
| [doc/devlog.md](doc/devlog.md) | **历史开发日志（Rust v0.6，已标注过时）**：旧版逐项状态记录；当前状态以 README 为准 |
| [doc/lessons-learned.md](doc/lessons-learned.md) | 开发经验沉淀：工具链、跨平台配置、协议版本与 OAuth 踩坑记录 |

## 许可证

MIT，见 [LICENSE](LICENSE)。

> AI生成
