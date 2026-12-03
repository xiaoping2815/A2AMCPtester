package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

//go:embed all:frontend/dist
var assets embed.FS

// ─── App ─────────────────────────────────────────────────────────────────

type App struct {
	ctx       context.Context
	mu        sync.Mutex
	config    *AppConfig
	results   map[string]string
	entries   map[string]ReportEntry
	running   string
	notice    string
	formError string
	prodArmed string
}

func NewApp() *App {
	cfg, _ := LoadConfig()
	return &App{
		config:  cfg,
		results: make(map[string]string),
		entries: make(map[string]ReportEntry),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// ─── 配置 ─────────────────────────────────────────────────────────────────

func (a *App) GetConfig() AppConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	return *a.config
}

func (a *App) SaveConfig(cfg AppConfig) string {
	a.mu.Lock()
	a.config = &cfg
	a.mu.Unlock()
	if err := cfg.Save(); err != nil {
		return err.Error()
	}
	return ""
}

func (a *App) GetConfigPath() string { return ConfigPath() }
func (a *App) GetProfile() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.config.Profile
}
func (a *App) IsProd() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.config.IsProd()
}

// ─── 测试 ─────────────────────────────────────────────────────────────────

func (a *App) TestMCP(idx int) string {
	a.mu.Lock()
	if a.running != "" {
		a.mu.Unlock()
		return "已有任务在跑"
	}
	cfg := *a.config
	a.running = fmt.Sprintf("MCP %s", cfg.MCPServers[idx].Name)
	a.mu.Unlock()

	if cfg.IsProd() && a.prodArmed != fmt.Sprintf("mcp-%d", idx) {
		a.mu.Lock()
		a.running = ""
		a.prodArmed = fmt.Sprintf("mcp-%d", idx)
		a.mu.Unlock()
		return "⚠️ 当前为生产环境，再点一次确认"
	}

	s := cfg.MCPServers[idx]
	r := TestMCP(s.URL, s.Auth.BearerHeader(), s.ProtocolVersion, cfg.ProtocolVersions)

	a.mu.Lock()
	a.results[s.ID] = r.FormatReport()
	a.entries[s.ID] = MCPReportEntry(s.Name, s.URL, &r)
	a.running = ""
	a.mu.Unlock()
	return ""
}

func (a *App) TestA2A(idx int) string {
	a.mu.Lock()
	if a.running != "" {
		a.mu.Unlock()
		return "已有任务在跑"
	}
	cfg := *a.config
	a.running = fmt.Sprintf("A2A %s", cfg.A2AAgents[idx].Name)
	a.mu.Unlock()

	if cfg.IsProd() && a.prodArmed != fmt.Sprintf("a2a-%d", idx) {
		a.mu.Lock()
		a.running = ""
		a.prodArmed = fmt.Sprintf("a2a-%d", idx)
		a.mu.Unlock()
		return "⚠️ 当前为生产环境，再点一次确认"
	}

	ag := cfg.A2AAgents[idx]
	r := TestA2A(ag.URL, ag.Auth.BearerHeader())

	a.mu.Lock()
	a.results[ag.ID] = r.FormatReport()
	a.entries[ag.ID] = A2AReportEntry(ag.Name, ag.URL, &r)
	a.running = ""
	a.mu.Unlock()
	return ""
}

func (a *App) CallTool(idx int, tool, argsJSON string) string {
	a.mu.Lock()
	cfg := *a.config
	a.mu.Unlock()

	s := cfg.MCPServers[idx]
	var args map[string]interface{}
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return fmt.Sprintf("参数不是合法 JSON: %v", err)
		}
	}
	if args == nil {
		args = map[string]interface{}{}
	}
	text, err := CallTool(s.URL, s.Auth.BearerHeader(), tool, args)
	if err != nil {
		return fmt.Sprintf("❌ %s 调用失败: %v", tool, err)
	}
	return fmt.Sprintf("✅ %s 调用成功:\n%s", tool, text)
}

// ─── 服务 ─────────────────────────────────────────────────────────────────

func (a *App) StartServer(port uint16, bind, token string) string {
	opts := ServerOptions{Port: port, Bind: bind, Token: token, MaxConcurrent: 8}
	p, err := StartServer(opts)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("内置 MCP Server 已启动：http://%s:%d/mcp", bind, p)
}

func (a *App) StopServer() string {
	StopServer()
	return "内置 MCP Server 已停止"
}

func (a *App) GetServerStatus() string {
	running, port, bind := IsServerRunning()
	if running {
		return fmt.Sprintf("运行中：http://%s:%d/mcp", bind, port)
	}
	return "未启动"
}

// ─── 报告 ─────────────────────────────────────────────────────────────────

func (a *App) ExportReport(kind string) string {
	a.mu.Lock()
	var entries []ReportEntry
	for _, e := range a.entries {
		if kind == "all" || e.Kind == kind {
			entries = append(entries, e)
		}
	}
	a.mu.Unlock()

	if len(entries) == 0 {
		return "当前页还没有测试结果，先跑一次测试再导出"
	}
	path := DefaultReportPath()
	if err := WriteHTML(path, "A2AMCP 测试报告", entries); err != nil {
		return err.Error()
	}
	return fmt.Sprintf("报告已生成: %s", path)
}

func (a *App) GetHistory(limit int) []HistoryRow {
	return ReadHistory(limit)
}

// ─── 添加 / 删除 ──────────────────────────────────────────────────────────

func (a *App) AddMCPServer(s McpServerConfig) string {
	if err := ValidateURL(s.URL); err != nil {
		return err.Error()
	}
	if s.ID == "" {
		s.ID = NewID("mcp")
	}
	a.mu.Lock()
	a.config.MCPServers = append(a.config.MCPServers, s)
	a.mu.Unlock()
	if err := a.config.Save(); err != nil {
		return err.Error()
	}
	return ""
}

func (a *App) AddA2AAgent(ag A2AAgentConfig) string {
	if err := ValidateURL(ag.URL); err != nil {
		return err.Error()
	}
	if ag.ID == "" {
		ag.ID = NewID("a2a")
	}
	a.mu.Lock()
	a.config.A2AAgents = append(a.config.A2AAgents, ag)
	a.mu.Unlock()
	if err := a.config.Save(); err != nil {
		return err.Error()
	}
	return ""
}

func (a *App) DeleteMCPServer(idx int) string {
	a.mu.Lock()
	if idx < len(a.config.MCPServers) {
		a.config.MCPServers = append(a.config.MCPServers[:idx], a.config.MCPServers[idx+1:]...)
	}
	a.mu.Unlock()
	if err := a.config.Save(); err != nil {
		return err.Error()
	}
	return ""
}

func (a *App) DeleteA2AAgent(idx int) string {
	a.mu.Lock()
	if idx < len(a.config.A2AAgents) {
		a.config.A2AAgents = append(a.config.A2AAgents[:idx], a.config.A2AAgents[idx+1:]...)
	}
	a.mu.Unlock()
	if err := a.config.Save(); err != nil {
		return err.Error()
	}
	return ""
}

// ─── 通知 ─────────────────────────────────────────────────────────────────

func (a *App) GetNotice() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.notice
}

func (a *App) GetResult(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.results[id]
}

func (a *App) GetRunning() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// ─── 批量 ─────────────────────────────────────────────────────────────────

func (a *App) RunAll() string {
	entries := runAllEntries()
	if len(entries) == 0 {
		return "配置中没有任何 MCP / A2A 目标"
	}
	path := DefaultReportPath()
	WriteHTML(path, "A2AMCP 批量测试报告", entries)
	return fmt.Sprintf("批量完成: %d 项，报告: %s", len(entries), path)
}

// ─── 更新 ─────────────────────────────────────────────────────────────────

func (a *App) CheckUpdate() string {
	latest, name, hasUpdate := CheckUpdate()
	if !hasUpdate {
		return fmt.Sprintf("已是最新版本 %s", currentVersion)
	}
	return fmt.Sprintf("发现新版本 %s（%s）", latest, name)
}

func (a *App) DownloadUpdate() string {
	_, assetURL, hasUpdate := CheckUpdate()
	if !hasUpdate {
		return "已是最新版本"
	}
	return DownloadAndUpdate(assetURL)
}

// ─── main ─────────────────────────────────────────────────────────────────

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--cli" {
		runCLI(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--test-update" {
		runTest()
		return
	}

	app := NewApp()

	err := wails.Run(&options.App{
		Title:            "A2A / MCP 协议测试工具",
		Width:            1024,
		Height:           768,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 248, G: 249, B: 251, A: 1},
		OnStartup:       app.startup,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
