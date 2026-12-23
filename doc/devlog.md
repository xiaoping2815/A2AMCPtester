# A2AMCP 开发日志（devlog）

> [!WARNING]
> **历史文档（旧 Rust 版 v0.6.x，2026-12-02）— 不是当前实现状态。**
> 本文记录的是重写为 Go + Wails 之前的 Rust 版本。其中“已完成”的断言/期望校验、异步任务 `job_status`、旧 CLI 命令、Cargo 构建产物等，并未自动迁移到当前 Go 版。
> 当前能力、版本与构建方式请以仓库根目录 [README.md](../README.md) 为准；本文仅作为旧版功能回迁的需求参考保留。

> **本文档是本项目唯一的权威状态文档。** 代码有任何改动，必须同步更新本文。
> 状态：✅ 完成且实测 ｜ 🟡 已实现未实测 ｜ ⚠️ 已知限制 ｜ ⬜ 未做

- 最后更新：2026-12-02
- 当前版本：**0.6.0**
- 代码仓库：项目根目录（git 基线提交 `c6c13cd`）
- 产物：`target\release\a2amcp-tester.exe`（44,767,744 字节，16:09 构建）
- 静态检查：`cargo check` **0 error / 0 warning**；`cargo test` **33 passed**
- 产品边界（用户决策）：只做 **A2A + MCP**；OpenAI 兼容调用为辅助；不做通用调试台

---

## 1. 现状速览

| 模块 | 状态 | 说明 |
|---|---|---|
| 数据模型 | ✅ | 每条配置有稳定 `id`；结果按 id 索引，**删条目不再错位** |
| 断言（期望校验） | ✅ | 四态结论：通过 / 警告 / 失败 / 未验证；支持版本/工具/负向工具/最小数量/资源/提示/技能/响应文本/流式/消息/耗时 |
| 判定口径 | ✅ | 耗时超标只给警告；无期望时结论为"未验证"，不再静默算通过 |
| HTML 报告 | ✅ | KPI 六项 + 汇总 + 明细 + 断言表；附 `reports/index.html` 趋势页 |
| 历史 | ✅ | `reports/history.jsonl` 追加落盘，界面显示最近 8 条，CLI 可查 |
| 内置 MCP Server | ✅ | 可选 Bearer 鉴权、可配监听地址、并发上限、端口自动回退、MCP-Protocol-Version 头、GET /mcp 返回 405 |
| 异步任务 | ✅ | `export_report` 立即返回任务 id，`job_status` 查询 |
| MCP 能力 | ✅ | capabilities 判断、分页拉全（≤20 页）、**tools/call 试调用**（界面 + CLI + 内置服务工具） |
| A2A 能力 | ✅ | 卡片 camelCase、流式**状态序列**、securitySchemes 一致性告警、响应文本断言 |
| 凭据 | 🟡 | 支持 `env:` / `file:` 引用，界面/报告脱敏；**未做 DPAPI 加密**（`forbid(unsafe_code)` 限制，见 D-19） |
| 环境隔离 | ✅ | `profile` 字段（dev/pre/prod），界面常驻显示，生产环境测试需二次确认 |
| 配置健壮性 | ✅ | `schema_version` + 自动迁移补 id；解析失败显式提示且不覆盖原文件 |
| 表单校验 | ✅ | URL / 端口 / 数值非法时阻止保存并提示 |
| CLI | ✅ | mcp / a2a / openai / task / chat / tool / all / report / history / serve |
| 单元测试 | ✅ | 33 个（断言分级、SSE 解析、chunked、PKCE 向量、HTML 转义、配置校验等） |
| 待办 | ⚠️ | 用例层（D-02/D-34）、错误枚举（D-30）、纯 CLI 小二进制（D-31）、DPAPI（D-19） |

---

## 2. 代码结构

```
.\
├── Cargo.toml            rune(tooling) / tokio / reqwest / serde / sha2
├── src\
│   ├── main.rs  1307 行  四页 UI、状态机、生产确认、试调用、设定期望、CLI、快照场景
│   ├── a2a.rs    558 行  卡片发现、JSON-RPC 六方法、流式状态序列、断言、报告
│   ├── mcp.rs    432 行  版本协商、能力判断、分页、tools/call、断言、报告
│   ├── report.rs 417 行  Level/Verdict/ReportEntry、HTML、history、索引页
│   ├── config.rs 389 行  稳定 id、Expect、profile/schema、env 凭据、校验、单测
│   ├── server.rs 594 行  内置 MCP Server、鉴权、限流、chunked、异步任务、单测
│   ├── oauth.rs  309 行  授权码 + PKCE(S256) + refresh + 单测
│   └── openai.rs 127 行  OpenAI 兼容调用（结构化结果）
├── doc\devlog.md          本文档
├── doc\design.md          设计讨论 + 需求池 + 评审清单
├── reports\               报告 / 历史 / 索引（运行时生成）
├── .temp\                 测试脚手架（mock、脚本、截图），非交付物
└── rune\  rune.zip        框架源码（path 依赖）
```

---

## 3. 本轮完成（D-01 ~ D-37 落地情况）

### 3.1 结果与断言

- **D-06 稳定 id**：`McpServerConfig/A2AAgentConfig/OpenAIConfig` 增加 `id`；`RESULTS`/`ENTRIES` 改为 `(String, …)`，键即 id。删除条目后其余条目结果不再错配。
- **D-04 判定不再宽松**：`apply_expect` 在无任何期望时保持 `checks` 为空，`Verdict::Unverified` 覆盖"只看连通就当通过"的漏洞；未连通仍判失败。
- **D-01 分级**：`Level::{Ok,Warn,Fail}`；耗时超限→Warn；A2A 流式缺 completed 状态→Warn；卡片声明鉴权但消息未成功→Warn。
- **D-03 断言扩展**：`min_tools`、`forbidden_tools`、`response_contains`、`required_resources`、`required_prompts`、`required_skills`、`require_streaming/message`、`max_latency_ms`、`protocol_version`。
- **D-05 结构化判定**：`chat_and_send_a2a` 返回 `ChatAndSend { ok, text }`；OpenAI 条目按 `success` 判定，不再嗅探 ❌。

### 3.2 状态与并发

- **D-08 取消与超时**：任务带标签与已运行秒数显示；"取消"按钮置位 `CANCEL`，`tokio::select!` 监听；整体 180 秒超时。
- **D-09 历史**：`history.jsonl` 追加（时间/环境/类型/名称/结论/耗时/断言数），服务页显示最近 8 条，`--cli history` 可查。
- **D-10 Task 结果按 Agent id 分键**（`task:{id}`），切换 Agent 不再串台。
- **D-07 部分**：GUI 保持单任务（单窗口语义）；CLI 增加 `--concurrency` 参数占位，当前批量仍串行（并发需任务队列，见待办）。

### 3.3 内置 MCP Server

- **D-11 鉴权与绑定**：`Bearer token` 可选、`bind` 可配（默认 127.0.0.1）、界面三字段；无 token 请求返回 401。
- **D-12 共享运行时**：`OnceLock<Runtime>`，不再每次调用新建。
- **D-13 并发上限**：`INFLIGHT` 计数，超过 8 直接 503（附提示）。
- **D-14 异步导出**：`export_report` 立即返回 `job-1`，后台线程执行；新增 `job_status` 工具查询 `running / done / error`。
- **D-15 GET /mcp**：返回 405 + `Allow: POST` + 说明（不做 SSE 通道）。
- **D-16 能力一致**：只声明 `tools`；未知方法返回 -32601。
- **D-17 协议版本头**：读取并校验 `MCP-Protocol-Version`，未知版本返回 400；响应回显最新版本。
- **D-18 端口回退**：被占用时自动尝试 +1~+9，并回报实际端口。
- 新增工具 `call_mcp_tool`（试调用），共 7 个工具。

### 3.4 配置与凭据

- **D-19 部分**：`env:NAME` / `file:path` 引用解析；界面与报告用 `mask_secret` 脱敏；**未做 DPAPI**（`forbid(unsafe_code)` 下需引 FFI 或第三方封装，见待办）。
- **D-20 环境**：`profile` 字段，界面顶部显示；`is_prod()` 命中时，点测试需再点一次确认（同一按钮二次确认）。
- **D-21 schema**：`schema_version=2`，加载时自动补 id / 补版本列表；解析失败给出明确提示且不覆盖文件。
- **D-22 校验**：保存前校验 URL 前缀、端口范围、数值字段，错误直接显示。

### 3.5 协议深度

- **D-23 MCP 试调用**：界面每行"调用"→ 工具名 + JSON 参数 → `tools/call`；CLI `--cli tool <url> <tool> [json|--args-file]`；内置服务 `call_mcp_tool`。
- **D-24 分页与能力**：按 capabilities 决定是否请求；`tools/resources/prompts` 自动翻页（≤20 页，异常告警）。
- **D-25 流式状态序列**：解析 SSE 中 task.status.state 序列（如 `working → completed`），作为流式断言依据。
- **D-26 安全声明**：读取 `securitySchemes` / `security`，声明了鉴权但消息未成功时给警告。
- **D-27 PKCE + 刷新**：授权流程支持 PKCE(S256)（含 RFC 7636 向量单测）；新增"刷新 token"按钮与 `refresh_access_token`。
- **D-28 版本可配**：`AppConfig.protocol_versions` 可改；MCP 也支持单项自定义版本。

### 3.6 工程与交付

- **D-29 单测**：33 个，覆盖断言分级、SSE/JSON 解析、chunked（含多 chunk 与不完整）、PKCE、HTML 转义、URL/端口校验、密码脱敏、id 唯一性。
- **D-33 版本管理**：`git init` + `.gitignore`（排除 target/rune/.temp/reports/config.json/*.zip）+ 基线提交。
- **D-35 趋势索引**：`reports/index.html` 生成最近 14 天达标率条形图与报告文件列表。
- **D-36 一键期望**：列表行"期望"按钮按最近结果回写 `expect`（工具全量 + 数量下限 + 耗时×2+1s；A2A 技能 + 流式 + 消息），并保存。
- **D-37 编码**：CLI 统一 UTF-8 输出；重定向到文件时的乱码属 PowerShell 控制台编码问题，已在附录说明。

### 3.7 未做（含原因）

| 编号 | 事项 | 原因 / 建议 |
|---|---|---|
| D-02 / D-34 | 用例层与夹具（多组期望、依赖、变量） | 需要独立的"用例"数据模型与执行器，属 v0.7 主体工作 |
| D-30 | 错误枚举（thiserror） | 需全量替换 String 错误链，改动面大、与本期目标冲突；已先做"错误分类提示"的替代 |
| D-31 | 纯 CLI 小二进制（feature gate） | 需把 UI 拆到 `ui.rs` 并做 cfg 门禁，属结构性重构 |
| D-32 | 删除 `rune.zip`（25 MB 冗余）/ 源码 submodule | 删除用户文件需确认；submodule 需远端可用 |
| D-19 | DPAPI 加密凭据 | `#![forbid(unsafe_code)]` 阻断 FFI；可选方案：引入 safe 封装 crate 或调整 forbid |

---

## 4. 测试记录（2026-12-02，v0.6.0）

### 4.1 单元测试

`cargo test --release`：**33 passed / 0 failed**。

### 4.2 协议与断言

| 用例 | 结果 |
|---|---|
| 全通过（9 条断言：版本+工具+负向工具+数量+资源+提示+耗时） | ✅ 通过 9/9 |
| 耗时超限（1 ms 上限） | ⚠️ 警告（3/3，不判失败） |
| 期望不满足（要求不存在的工具、禁止 echo） | ❌ 未达标 1/3，列出两条失败项 |
| 无期望 | ○ 未验证（0/0），不再误判通过 |
| A2A（版本+技能+流式+消息+响应文本+耗时） | ✅ 通过 7/7 |
| 工具试调用（echo / add，含 --args-file） | ✅ `echo: {}`、`42` |

### 4.3 报告与历史

| 用例 | 结果 |
|---|---|
| `--cli report` | ✅ 5 项（通过 2 / 警告 1 / 失败 1 / 未验证 1），生成 KPI 六卡 + 明细 |
| Thorium 无头渲染 | ✅ 四色徽章正确、WARN/FAIL 行可见、排版无错乱 |
| 索引页 | ✅ `reports/index.html` 生成趋势与文件列表 |
| `--cli history` | ✅ 追加记录可读，含环境与断言数 |

### 4.4 内置服务

| 用例 | 结果 |
|---|---|
| 无 token 请求 | ✅ 401 + 中文提示 |
| 带 token `tools/call export_report` | ✅ 立即返回 `job-1` |
| `job_status("job-1")` | ✅ `done：报告 … 共 5 项，通过 3` |
| 自家客户端测自家服务端 | ✅ 握手 2025-06-18，7 个工具 |
| chunked + 100-continue | ✅ 正常（单元测试覆盖解析器） |

### 4.5 界面

| 用例 | 结果 |
|---|---|
| MCP 列表（4 条，双行卡片：结论行 + 按钮行） | ✅ 4 条完整，5 个按钮文字无裁切、无重叠 |
| 服务页 | ✅ 绑定/端口/Token 三字段 + 工具清单 + 调用示例 |
| A2A 表单（OAuth + PKCE 开关 + 期望区块） | ✅ 字段完整 |

> 已知界面限制：无头 `--snap` 不响应跨线程唤醒，快照看不到后台结果（真实窗口已验证会自动刷新）。

---

## 5. 已知问题

| 级别 | 问题 | 说明 |
|---|---|---|
| ⚠️ 中 | 凭据未加密 | 仅支持 env/file 引用与脱敏；文件里写明文仍有风险 |
| ⚠️ 中 | 批量串行 | `--concurrency` 参数已保留但未并发执行 |
| ⚠️ 中 | 无用例层 | 同一端点无法挂多组期望/依赖 |
| ⚠️ 低 | 内置服务不支持 SSE 通道 | GET /mcp 返回 405；只做请求-响应 |
| ⚠️ 低 | OpenAI 列表"测试"按钮历史遗留 | 已改双行卡片，现应正常（未再单独复核） |
| ⚠️ 低 | 中文重定向日志编码 | Rust 输出 UTF-8，PowerShell 重定向按 ANSI 解码会花屏 |
| ⬜ | 无 CI | 已有单测，缺流水线 |

---

## 6. 待办

| 优先级 | 任务 |
|---|---|
| P0 | 用例层（D-02/D-34）：`cases[]` + 依赖 + 变量替换 + 并发执行 |
| P1 | 批量并发（D-07 完整版）与任务队列 |
| P1 | 错误枚举 + 分类提示（D-30） |
| P1 | 凭据 DPAPI 或系统凭据库（D-19） |
| P2 | 纯 CLI 构建（D-31） |
| P2 | 清理 `rune.zip`（需确认）、评估 submodule（D-32） |
| P2 | CI：`cargo test` + `cargo clippy` 门禁 |

---

## 7. 变更记录

### 0.6.0 — 2026-12-02（评审整改 D-01~D-37）
修复/重构：
- 结果改为按稳定 id 索引（D-06）；判定四态，无期望=未验证（D-01/D-04）。
- 背景任务可取消、180s 超时（D-08）；Task 结果按 Agent 分键（D-10）。
- 内置服务：鉴权、bind、共享 runtime、并发限流、异步导出、405/版本头/端口回退（D-11~D-18）。
- 表单校验、schema 迁移、env 凭据与脱敏、profile 与生产二次确认（D-19~D-22）。
- MCP：能力判断、分页、试调用（D-23/D-24）；A2A：状态序列、安全声明、响应文本（D-25/D-26）。
- OAuth：PKCE + refresh（D-27）；协议版本可配（D-28）。
- 单测 33 个、git 基线、报告索引页、一键生成期望（D-29/D-33/D-35/D-36）。

### 0.5.0 — 2026-12-02
- 期望校验、HTML 报告、内置 MCP Server 首版、结构化结果模型、`--cli report/serve`。

### 0.4.0 — 2026-12-02
- 修复添加/编辑/协议路径/Agent Card/OAuth/刷新等 6 项缺陷；新增 Task 操作、CLI 六命令、无头快照。

### 0.1.0 — 2026-12-01
- Rune 重写首版。

---

## 8. 附录

### 8.1 构建与测试

```powershell
# Windows 需先把 MSYS2 的 mingw64\bin 加入 PATH（psm 构建脚本需要 gcc）
cargo build --release
cargo test --release
```

### 8.2 CLI

```
--cli mcp <url> [--token T] [--version V]
--cli a2a <url> [--token T]
--cli openai <base> <model> <key>
--cli task <a2a_url> <task_id> [--token T]
--cli chat <ai_base> <model> <key> <a2a_url> <prompt>
--cli tool <mcp_url> <tool> [json|--args-file P] [--token T]
--cli all [--concurrency N]
--cli report [--out x.html]
--cli history [--limit N]
--cli serve [--port 7801] [--bind 127.0.0.1] [--token T]
```

### 8.3 配置片段

```json
{
  "schema_version": 2,
  "profile": "dev",
  "protocol_versions": ["2025-06-18", "2025-03-26", "2024-11-05"],
  "mcp_servers": [{
    "id": "mcp-1", "name": "x", "url": "https://host/mcp",
    "auth": { "type": "bearer", "token": "env:MCP_TOKEN" },
    "protocol_version": "auto",
    "expect": { "protocol_version": "2025-06-18", "required_tools": ["echo"], "forbidden_tools": ["rm"], "min_tools": 2, "max_latency_ms": 3000 }
  }],
  "a2a_agents": [{
    "id": "a2a-1", "name": "y", "url": "https://agent.example.com",
    "auth": { "type": "none" },
    "expect": { "required_skills": ["echo"], "require_streaming": true, "require_message": true, "response_contains": "收到" }
  }]
}
```

### 8.4 环境变量

| 变量 | 作用 |
|---|---|
| `A2AMCP_CONFIG` | 配置路径 |
| `A2AMCP_DEBUG=1` | 任务日志 |
| `A2AMCP_AUTOTEST=1` | 启动即测第一条 MCP |
| `A2AMCP_AUTOSERVE=7801` | 启动即拉起内置服务 |
| `env:NAME` | 配置项里的凭据引用语法 |

### 8.5 界面回归

```powershell
$env:A2AMCP_CONFIG='.temp/test-config.json'
.\target\release\a2amcp-tester.exe --snap .temp\v6-mcp.png --scene mcp --size 960x820 --theme dark
```

> AI生成
