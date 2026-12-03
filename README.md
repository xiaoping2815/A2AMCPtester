# A2AMCP 协议测试工具

一个用来验证 **MCP Server** 与 **A2A Agent** 是否真的可用的桌面工具。支持 GUI、CLI 两种用法，并且自身可以作为一个 MCP Server，被其他 Agent 调用。

- **GUI**：双击即用（React + Ant Design，亮色主题）
- **CLI**：六条命令，可进流水线
- **内置 MCP Server**：对外暴露 6 个工具，供其他 Agent 调用

## 特性

| 能力 | 说明 |
|---|---|
| MCP 测试 | `initialize` 握手、版本协商与回退、capabilities 判断、tools/resources/prompts 分页拉全、`tools/call` 试调用 |
| A2A 测试 | Agent Card 发现、`message/send`、`message/stream`（含状态序列） |
| 凭据 | Bearer（支持 `env:变量名` 引用） |
| 环境 | `profile`（dev/pre/prod）常驻显示，生产环境执行需二次确认 |
| 报告 | 单文件 HTML（亮色 CSS，KPI + 汇总 + 明细） |
| 内置服务 | 可选 Bearer 鉴权、可配监听地址、并发上限、端口自动回退 |

## 快速开始

### 构建

```bash
cd a2amcp-tester
wails build
```

产物：`build/bin/a2amcp-tester`（Windows 为 `.exe`）。

### 运行

```bash
./build/bin/a2amcp-tester            # GUI
./build/bin/a2amcp-tester --cli mcp http://host/mcp   # CLI
```

## 配置

默认读取程序同级目录下的 `config.json`，可用环境变量 `A2AMCP_CONFIG` 指定其它路径。

```json
{
  "schema_version": 2,
  "profile": "dev",
  "protocol_versions": ["2025-06-18", "2025-03-26", "2024-11-05"],
  "mcp_servers": [
    {
      "id": "mcp-1",
      "name": "demo-mcp",
      "url": "http://127.0.0.1:8000/mcp",
      "auth": { "type": "bearer", "token": "env:MCP_TOKEN" },
      "protocol_version": "auto"
    }
  ],
  "a2a_agents": [
    {
      "id": "a2a-1",
      "name": "demo-agent",
      "url": "http://127.0.0.1:8001",
      "auth": { "type": "none" }
    }
  ]
}
```

凭据不要写明文：`"token": "env:MCP_TOKEN"` 或 `"api_key": "file:C:/secrets/key.txt"`，运行时解析。

## CLI

| 命令 | 作用 |
|---|---|
| `--cli mcp <url>` | 测试单个 MCP Server |
| `--cli a2a <url>` | 测试单个 A2A Agent |
| `--cli all` | 批量测试并导出 HTML 报告 |
| `--cli report` | 批量测试并导出 HTML 报告 |
| `--cli serve` | 以 MCP Server 形式常驻 |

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
| `a2a.go` | A2A 卡片 / message/send / stream 状态序列 / 报告 |
| `server.go` | 内置 MCP Server（net/http / 鉴权 / 限流 / 端口回退） |
| `report.go` | HTML 报告渲染 / history |
| `cli.go` | CLI 模式 |
| `frontend/dist/index.html` | 四页 UI（React + Ant Design） |

## 许可证

MIT，见 [LICENSE](LICENSE)。

> AI生成
