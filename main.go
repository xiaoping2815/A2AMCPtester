package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"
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

	// OAuth 授权进行中的状态，供前端轮询展示
	oauthPending   bool
	oauthAuthURL   string
	oauthRedirect  string
	oauthProgress  string

	// 最近一次 Connector 包校验结果
	lastConnector *ConnectorReport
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

// ─── OAuth ────────────────────────────────────────────────────────────────

// OAuthProbe 只做发现，不触发浏览器：返回该 MCP 的授权要求概览
func (a *App) OAuthProbe(urlStr string) string {
	var b strings.Builder
	b.WriteString("【1】探测鉴权要求\n")
	needsAuth, metaHint, challenge, err := ProbeAuthRequirement(urlStr)
	if err != nil {
		b.WriteString("  探测失败: " + err.Error() + "\n")
	}
	if challenge != "" {
		b.WriteString("  WWW-Authenticate: " + truncate(challenge, 200) + "\n")
	}
	if !needsAuth {
		b.WriteString("  未返回 401，可能无需鉴权\n")
	} else {
		b.WriteString("  需要鉴权: 是\n")
	}

	b.WriteString("\n【2】受保护资源元数据 (RFC 9728)\n")
	prm, prmURL, err := DiscoverProtectedResource(urlStr, metaHint)
	if err != nil {
		b.WriteString("  失败: " + err.Error() + "\n")
		return b.String()
	}
	b.WriteString("  " + prmURL + "\n")
	b.WriteString("  resource: " + prm.Resource + "\n")
	b.WriteString("  authorization_servers: " + strings.Join(prm.AuthorizationServers, ", ") + "\n")
	b.WriteString("  scopes_supported: " + strings.Join(prm.ScopesSupported, ", ") + "\n")

	b.WriteString("\n【3】授权服务器元数据 (RFC 8414)\n")
	asm, asmURL, err := DiscoverAuthServer(prm.AuthorizationServers[0])
	if err != nil {
		b.WriteString("  失败: " + err.Error() + "\n")
		return b.String()
	}
	b.WriteString("  " + asmURL + "\n")
	b.WriteString("  issuer: " + asm.Issuer + "\n")
	b.WriteString("  authorization_endpoint: " + asm.AuthorizationEndpoint + "\n")
	b.WriteString("  token_endpoint: " + asm.TokenEndpoint + "\n")
	if asm.RegistrationEndpoint != "" {
		b.WriteString("  registration_endpoint: " + asm.RegistrationEndpoint + "（支持 DCR 自动注册）\n")
	} else {
		b.WriteString("  registration_endpoint: 未提供（需手工填 client_id）\n")
	}
	b.WriteString("  PKCE: " + strings.Join(asm.CodeChallengeMethodsSupported, ", ") + "\n")
	b.WriteString("\n结论: 可使用「OAuth 授权」一键完成登录")
	return b.String()
}

// StartOAuthAsync 发起 OAuth 授权（异步）。
// 立即返回，前端通过 GetOAuthPending 轮询授权链接，通过 GetOAuthStatus 查看结果。
func (a *App) StartOAuthAsync(idx int, timeoutSec int) string {
	a.mu.Lock()
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	if a.oauthPending {
		a.mu.Unlock()
		return "已有授权流程在进行中，请稍候"
	}
	target := a.config.MCPServers[idx]
	a.oauthPending = true
	a.oauthAuthURL = ""
	a.oauthRedirect = ""
	a.oauthProgress = "① 正在探测鉴权要求…"
	a.mu.Unlock()

	if timeoutSec <= 0 {
		timeoutSec = 300
	}

	go func() {
		setProgress := func(s string) {
			a.mu.Lock()
			a.oauthProgress = s
			a.mu.Unlock()
		}

		flow, err := RunOAuthFlow(target.URL, time.Duration(timeoutSec)*time.Second, true,
			func(authURL, redirectURI string) {
				a.mu.Lock()
				a.oauthAuthURL = authURL
				a.oauthRedirect = redirectURI
				a.oauthProgress = "⑤ 等待你在浏览器完成登录授权…"
				a.mu.Unlock()
				// 自动打开浏览器
				if e := OpenBrowser(authURL); e != nil {
					setProgress("⑤ 请手动打开下方链接完成登录授权…")
				}
			})
		_ = setProgress

		if err != nil || flow == nil || flow.State == nil {
			a.mu.Lock()
			a.oauthPending = false
			msg := "授权失败"
			if err != nil {
				msg = err.Error()
			}
			if flow != nil && len(flow.Log) > 0 {
				msg += "\n\n" + strings.Join(flow.Log, "\n")
			}
			a.oauthProgress = "❌ " + msg
			a.mu.Unlock()
			return
		}

		// 写回配置
		a.mu.Lock()
		a.config.MCPServers[idx].Auth.Type = "oauth"
		a.config.MCPServers[idx].Auth.OAuth = flow.State
		a.config.MCPServers[idx].Auth.AccessToken = flow.State.AccessToken
		a.config.MCPServers[idx].Auth.RefreshToken = flow.State.RefreshToken
		saveErr := a.config.Save()
		a.oauthPending = false
		if saveErr != nil {
			a.oauthProgress = "✅ 授权成功（但配置保存失败: " + saveErr.Error() + "）"
		} else {
			a.oauthProgress = "✅ 授权成功，凭据已保存"
		}
		a.mu.Unlock()
	}()

	return "授权流程已启动"
}

// GetOAuthPending 返回进行中的授权状态，前端轮询用。
// 格式：状态码|授权URL|回调地址|进度文本
func (a *App) GetOAuthPending() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := "idle"
	if a.oauthPending {
		state = "pending"
	} else if a.oauthProgress != "" && !strings.HasPrefix(a.oauthProgress, "①") {
		state = "done"
	}
	return strings.Join([]string{state, a.oauthAuthURL, a.oauthRedirect, a.oauthProgress}, "\x01")
}

// ClearOAuthPending 前端确认已看到结果后清空状态
func (a *App) ClearOAuthPending() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.oauthAuthURL = ""
	a.oauthRedirect = ""
	a.oauthProgress = ""
	a.oauthPending = false
}

// StartOAuth 同步版（保留给 CLI 与兼容调用）：阻塞直到授权完成
func (a *App) StartOAuth(idx int, timeoutSec int) string {
	a.mu.Lock()
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	target := a.config.MCPServers[idx]
	a.mu.Unlock()

	if timeoutSec <= 0 {
		timeoutSec = 180
	}

	var authURL string
	flow, err := RunOAuthFlow(target.URL, time.Duration(timeoutSec)*time.Second, true,
		func(u, redirect string) {
			authURL = u
		})
	if err != nil {
		detail := ""
		if flow != nil {
			detail = "\n\n" + strings.Join(flow.Log, "\n")
		}
		return "OAuth 授权失败: " + err.Error() + detail
	}

	// 回写配置
	a.mu.Lock()
	a.config.MCPServers[idx].Auth.Type = "oauth"
	a.config.MCPServers[idx].Auth.OAuth = flow.State
	a.config.MCPServers[idx].Auth.AccessToken = flow.State.AccessToken
	a.config.MCPServers[idx].Auth.RefreshToken = flow.State.RefreshToken
	a.mu.Unlock()

	if err := a.config.Save(); err != nil {
		return "授权成功但保存失败: " + err.Error()
	}

	var b strings.Builder
	b.WriteString("✅ OAuth 授权成功\n\n")
	b.WriteString("授权地址（供核对）:\n" + authURL + "\n\n")
	b.WriteString("流程记录:\n")
	for _, l := range flow.Log {
		b.WriteString(l + "\n")
	}
	if flow.State.ExpiresAt > 0 {
		left := flow.State.ExpiresAt - time.Now().Unix()
		b.WriteString(fmt.Sprintf("\nToken 有效期剩余约 %d 秒，到期前会自动刷新", left))
	}
	return b.String()
}

// GetOAuthStatus 返回某目标的 OAuth 状态
func (a *App) GetOAuthStatus(idx int) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if idx < 0 || idx >= len(a.config.MCPServers) {
		return ""
	}
	au := a.config.MCPServers[idx].Auth
	if au.Type != "oauth" || au.OAuth == nil {
		return "未授权"
	}
	st := au.OAuth
	if st.AccessToken == "" {
		return "未授权"
	}
	if st.ExpiresAt > 0 {
		left := st.ExpiresAt - time.Now().Unix()
		if left <= 0 {
			if st.RefreshToken != "" {
				return "已过期（可自动刷新）"
			}
			return "已过期"
		}
		return fmt.Sprintf("已授权，剩余 %d 分钟", left/60)
	}
	return "已授权"
}

// RefreshOAuth 手动刷新 token
func (a *App) RefreshOAuth(idx int) string {
	a.mu.Lock()
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	au := &a.config.MCPServers[idx].Auth
	if au.OAuth == nil || au.OAuth.RefreshToken == "" {
		a.mu.Unlock()
		return "该目标没有 refresh_token，需重新授权"
	}
	st := au.OAuth
	a.mu.Unlock()

	tr, err := RefreshAccessToken(st.TokenEndpoint, st.ClientID, st.ClientSecret, st.RefreshToken, st.ResourceServer)
	if err != nil {
		return "刷新失败: " + err.Error()
	}

	a.mu.Lock()
	st.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		st.RefreshToken = tr.RefreshToken
	}
	if tr.ExpiresIn > 0 {
		st.ExpiresAt = time.Now().Unix() + tr.ExpiresIn
	}
	a.mu.Unlock()
	if err := a.config.Save(); err != nil {
		return "刷新成功但保存失败: " + err.Error()
	}
	return "✅ token 已刷新"
}

// ─── Connector 校验 ───────────────────────────────────────────────────────

// PickAndValidateConnector 打开文件选择框选 zip 并校验，返回文本报告。
// spec 为规范类型（workbuddy / ta）；取消选择时返回空串。
func (a *App) PickAndValidateConnector(spec string) (string, error) {
	if a.ctx == nil {
		return "", fmt.Errorf("窗口未就绪")
	}
	path, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择 Connector 包（.zip）",
		Filters: []runtime.FileFilter{
			{DisplayName: "Connector 包 (*.zip)", Pattern: "*.zip"},
			{DisplayName: "所有文件", Pattern: "*.*"},
		},
	})
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", nil // 用户取消
	}
	rep := ValidateConnectorZipWithSpec(path, NormalizeSpec(spec))
	a.mu.Lock()
	a.lastConnector = rep
	a.mu.Unlock()
	// 同时备份一份，刷新后可重新读取
	return rep.FormatReport(), nil
}

// ValidateConnectorPath 校验指定路径的 zip（CLI/调试用）
func (a *App) ValidateConnectorPath(path, spec string) string {
	rep := ValidateConnectorZipWithSpec(path, NormalizeSpec(spec))
	a.mu.Lock()
	a.lastConnector = rep
	a.mu.Unlock()
	return rep.FormatReport()
}

// GetConnectorReport 返回最近一次校验的结构化结果（前端渲染用）
func (a *App) GetConnectorReport() *ConnectorReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastConnector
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
