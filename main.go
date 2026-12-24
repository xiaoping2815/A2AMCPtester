package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"sort"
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
	configErr string
	results   map[string]string
	entries   map[string]ReportEntry
	running   string
	notice    string
	formError string
	prodArmed string

	// OAuth 授权进行中的状态，供前端轮询展示
	oauthPending  bool
	oauthAuthURL  string
	oauthRedirect string
	oauthProgress string
	oauthCancel   context.CancelFunc
	oauthGen      uint64
	oauthTargetID string

	// 最近一次 Connector 包校验结果
	lastConnector *ConnectorReport

	// 大模型 → A2A 流式对话：requestID → 取消句柄（带唯一 token，避免旧请求 defer 误删新请求）
	chatMu      sync.Mutex
	chatCancels map[string]*chatCancelEntry
	chatSeq     uint64
}

type chatCancelEntry struct {
	cancel context.CancelFunc
	token  uint64
}

func NewApp() *App {
	cfg, cfgErr := LoadConfig()
	return &App{
		config:      cfg,
		configErr:   cfgErr,
		results:     make(map[string]string),
		entries:     make(map[string]ReportEntry),
		chatCancels: make(map[string]*chatCancelEntry),
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	CleanupOldBinary()
}

func (a *App) jsonRoundTrip(in, out interface{}) bool {
	data, err := json.Marshal(in)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, out) == nil
}

// ─── 配置 ─────────────────────────────────────────────────────────────────

func (a *App) GetConfig() AppConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	// 返回深拷贝，避免 Wails 序列化期间与 OAuth 刷新/配置修改共享指针。
	// 配置加载失败时返回空配置外壳，由前端通过 GetConfigError 展示错误并阻止保存。
	if a.config == nil {
		return AppConfig{}
	}
	var out AppConfig
	if !a.jsonRoundTrip(a.config, &out) {
		return AppConfig{}
	}
	return out
}

func (a *App) SaveConfig(cfg AppConfig) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	// 前端可能持有旧的配置快照。MCP/A2A 目标（及 OAuth 凭据）只由后端专用方法修改，
	// 这里保留后端的当前列表，只接受 OpenAI 配置和其他标量设置，防止旧快照抹掉刚刷新的 token。
	current := a.config
	next := cfg
	next.MCPServers = current.MCPServers
	next.A2AAgents = current.A2AAgents
	next.migrate()
	// ID 为空的新增 OpenAI 配置在会话内立即获得唯一 ID。
	seen := map[string]bool{}
	for i := range next.OpenAICfgs {
		id := next.OpenAICfgs[i].ID
		if id == "" || seen[id] {
			id = NewID("ai")
			next.OpenAICfgs[i].ID = id
		}
		seen[id] = true
	}
	if err := next.Save(); err != nil {
		return err.Error()
	}
	a.config = &next
	return ""
}

func (a *App) GetConfigPath() string { return ConfigPath() }
func (a *App) GetConfigError() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.configErr
}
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
	if a.configErr != "" {
		a.mu.Unlock()
		return "配置加载失败：" + a.configErr
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	if a.running != "" {
		a.mu.Unlock()
		return "已有任务在跑"
	}
	target := a.config.MCPServers[idx]
	versions := append([]string(nil), a.config.ProtocolVersions...)
	prod := a.config.IsProd()
	confirmKey := fmt.Sprintf("mcp-%d-%s-%s", idx, target.ID, target.URL)
	if prod && a.prodArmed != confirmKey {
		// 每次生产环境测试都必须先点击一次确认，第二次点击立即消费确认状态。
		a.prodArmed = confirmKey
		a.mu.Unlock()
		return "⚠️ 当前为生产环境，再点一次确认"
	}
	a.prodArmed = ""
	a.running = fmt.Sprintf("MCP %s", target.Name)
	a.mu.Unlock()

	r := TestMCP(target.URL, target.Auth.BearerHeader(), target.ProtocolVersion, versions)
	ApplyMCPExpectations(&r, target.Expect)

	a.mu.Lock()
	a.results[target.ID] = r.FormatReport()
	a.entries[target.ID] = MCPReportEntry(target.Name, target.URL, &r)
	a.running = ""
	a.mu.Unlock()
	return ""
}

func (a *App) TestA2A(idx int) string {
	a.mu.Lock()
	if a.configErr != "" {
		a.mu.Unlock()
		return "配置加载失败：" + a.configErr
	}
	if idx < 0 || idx >= len(a.config.A2AAgents) {
		a.mu.Unlock()
		return "目标不存在"
	}
	if a.running != "" {
		a.mu.Unlock()
		return "已有任务在跑"
	}
	ag := a.config.A2AAgents[idx]
	prod := a.config.IsProd()
	confirmKey := fmt.Sprintf("a2a-%d-%s-%s", idx, ag.ID, ag.URL)
	if prod && a.prodArmed != confirmKey {
		a.prodArmed = confirmKey
		a.mu.Unlock()
		return "⚠️ 当前为生产环境，再点一次确认"
	}
	a.prodArmed = ""
	a.running = fmt.Sprintf("A2A %s", ag.Name)
	a.mu.Unlock()
	r := TestA2A(ag.URL, ag.Auth.BearerHeader())
	ApplyA2AExpectations(&r, ag.Expect)

	a.mu.Lock()
	a.results[ag.ID] = r.FormatReport()
	a.entries[ag.ID] = A2AReportEntry(ag.Name, ag.URL, &r)
	a.running = ""
	a.mu.Unlock()
	return ""
}

func (a *App) CallTool(idx int, tool, argsJSON string) string {
	a.mu.Lock()
	if a.configErr != "" {
		a.mu.Unlock()
		return "配置加载失败：" + a.configErr
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	s := a.config.MCPServers[idx]
	prod := a.config.IsProd()
	confirmKey := fmt.Sprintf("call-%d-%s-%s-%s", idx, s.ID, s.URL, tool)
	if prod && a.prodArmed != confirmKey {
		a.prodArmed = confirmKey
		a.mu.Unlock()
		return "⚠️ 当前为生产环境，再点一次确认后才执行工具调用"
	}
	a.prodArmed = ""
	a.mu.Unlock()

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
	if a.configErr != "" {
		a.mu.Unlock()
		return "配置加载失败：" + a.configErr
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	if a.oauthPending {
		a.mu.Unlock()
		return "已有授权流程在进行中，请稍候"
	}
	targetID := a.config.MCPServers[idx].ID
	targetURL := a.config.MCPServers[idx].URL
	ctx, cancel := context.WithCancel(context.Background())
	a.oauthGen++
	gen := a.oauthGen
	a.oauthCancel = cancel
	a.oauthTargetID = targetID
	a.oauthPending = true
	a.oauthAuthURL = ""
	a.oauthRedirect = ""
	a.oauthProgress = "① 正在探测鉴权要求…"
	a.mu.Unlock()

	if timeoutSec <= 0 {
		timeoutSec = 300
	}

	go func() {
		defer cancel()
		setProgress := func(s string) {
			a.mu.Lock()
			if a.oauthGen == gen {
				a.oauthProgress = s
			}
			a.mu.Unlock()
		}

		flow, err := RunOAuthFlowContext(ctx, targetURL, time.Duration(timeoutSec)*time.Second, false,
			func(authURL, redirectURI string) {
				a.mu.Lock()
				if a.oauthGen == gen {
					a.oauthAuthURL = authURL
					a.oauthRedirect = redirectURI
					a.oauthProgress = "⑤ 等待你在浏览器完成登录授权…"
				}
				a.mu.Unlock()
				// 自动打开浏览器（RunOAuthFlowContext 内部不再重复打开）
				if ctx.Err() == nil {
					if e := OpenBrowser(authURL); e != nil {
						setProgress("⑤ 请手动打开下方链接完成登录授权…")
					}
				}
			})

		a.mu.Lock()
		defer a.mu.Unlock()
		if a.oauthGen != gen {
			return // 已被取消或被新流程取代，不得改回状态
		}
		a.oauthPending = false
		a.oauthCancel = nil
		if err != nil || flow == nil || flow.State == nil {
			msg := "授权失败"
			if err != nil {
				msg = err.Error()
			}
			if flow != nil && len(flow.Log) > 0 {
				msg += "\n\n" + strings.Join(flow.Log, "\n")
			}
			a.oauthProgress = "❌ " + msg
			return
		}

		// 按稳定 ID 回查目标：等待授权期间可能删除或重排了其他条目。
		targetIdx := -1
		for i := range a.config.MCPServers {
			if a.config.MCPServers[i].ID == targetID {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			a.oauthProgress = "❌ 授权成功，但目标已被删除，凭据未保存"
			return
		}
		au := &a.config.MCPServers[targetIdx].Auth
		au.Type = "oauth"
		au.OAuth = flow.State
		au.AccessToken = flow.State.AccessToken
		au.RefreshToken = flow.State.RefreshToken
		saveErr := a.config.Save()
		if saveErr != nil {
			a.oauthProgress = "✅ 授权成功（但配置保存失败: " + saveErr.Error() + "）"
		} else {
			a.oauthProgress = "✅ 授权成功，凭据已保存"
		}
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
	if a.oauthCancel != nil {
		a.oauthCancel()
		a.oauthCancel = nil
	}
	// 让旧 goroutine 的回调/写回全部失效。
	a.oauthGen++
	a.oauthTargetID = ""
	a.oauthAuthURL = ""
	a.oauthRedirect = ""
	a.oauthProgress = ""
	a.oauthPending = false
}

// StartOAuth 同步版（保留给 CLI 与兼容调用）：阻塞直到授权完成
func (a *App) StartOAuth(idx int, timeoutSec int) string {
	a.mu.Lock()
	if a.configErr != "" {
		a.mu.Unlock()
		return "配置加载失败：" + a.configErr
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	targetID := a.config.MCPServers[idx].ID
	targetURL := a.config.MCPServers[idx].URL
	a.mu.Unlock()

	if timeoutSec <= 0 {
		timeoutSec = 180
	}

	var authURL string
	flow, err := RunOAuthFlowContext(context.Background(), targetURL, time.Duration(timeoutSec)*time.Second, true,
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
	defer a.mu.Unlock()
	targetIdx := -1
	for i := range a.config.MCPServers {
		if a.config.MCPServers[i].ID == targetID {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return "授权成功，但目标已被删除，凭据未保存"
	}
	au := &a.config.MCPServers[targetIdx].Auth
	au.Type = "oauth"
	au.OAuth = flow.State
	au.AccessToken = flow.State.AccessToken
	au.RefreshToken = flow.State.RefreshToken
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
	populated := a.populatedOAuth(flow.State)
	if populated.ExpiresAt > 0 {
		left := populated.ExpiresAt - time.Now().Unix()
		b.WriteString(fmt.Sprintf("\nToken 有效期剩余约 %d 秒，到期前会自动刷新", left))
	}
	return b.String()
}

// populatedOAuth 返回加锁后的 OAuthState 快照（不共享内部指针）。
func (a *App) populatedOAuth(st *OAuthState) *OAuthState {
	if st == nil {
		return nil
	}
	var snap OAuthState
	if data, err := json.Marshal(st); err == nil {
		_ = json.Unmarshal(data, &snap)
		return &snap
	}
	return nil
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
	st := a.populatedOAuth(au.OAuth)
	if st == nil || st.AccessToken == "" {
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
	return "已授权（有效期未知）"
}

// RefreshOAuth 手动刷新 token
func (a *App) RefreshOAuth(idx int) string {
	a.mu.Lock()
	if a.configErr != "" {
		a.mu.Unlock()
		return "配置加载失败：" + a.configErr
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		a.mu.Unlock()
		return "目标不存在"
	}
	targetID := a.config.MCPServers[idx].ID
	st := a.config.MCPServers[idx].Auth.OAuth
	if st == nil || a.populatedOAuth(st).RefreshToken == "" {
		a.mu.Unlock()
		return "该目标没有 refresh_token，需重新授权"
	}
	a.mu.Unlock()

	_, err := st.ForceRefresh()
	if err != nil {
		return "刷新失败: " + err.Error()
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	// 按稳定 ID 找当前配置项（等待网络期间 SaveConfig 可能替换过配置指针）。
	targetIdx := -1
	for i := range a.config.MCPServers {
		if a.config.MCPServers[i].ID == targetID {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return "刷新成功，但目标已被删除"
	}
	snap := a.populatedOAuth(st)
	au := &a.config.MCPServers[targetIdx].Auth
	// 若配置项仍是同一个 OAuthState，更新镜像字段；否则把刷新后的状态挂到当前目标。
	if au.OAuth == st && snap != nil {
		au.AccessToken = snap.AccessToken
		au.RefreshToken = snap.RefreshToken
	}
	if err := a.config.Save(); err != nil {
		return "刷新成功但保存失败: " + err.Error()
	}
	return "✅ token 已刷新"
}

// ─── 大模型 → A2A 对话 ────────────────────────────────────────────────────

// lookupChatTargets 按稳定 ID 取模型/Agent 配置副本与当前 profile。
func (a *App) lookupChatTargets(modelID, agentID string) (OpenAIConfig, A2AAgentConfig, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return OpenAIConfig{}, A2AAgentConfig{}, "", fmt.Errorf("配置加载失败：%s", a.configErr)
	}
	var modelCfg OpenAIConfig
	foundModel := false
	for i := range a.config.OpenAICfgs {
		if a.config.OpenAICfgs[i].ID == modelID {
			modelCfg = a.config.OpenAICfgs[i]
			foundModel = true
			break
		}
	}
	if !foundModel {
		return OpenAIConfig{}, A2AAgentConfig{}, "", fmt.Errorf("所选模型配置不存在（可能已被删除），请重新选择")
	}
	var agentCfg A2AAgentConfig
	foundAgent := false
	for i := range a.config.A2AAgents {
		if a.config.A2AAgents[i].ID == agentID {
			agentCfg = a.config.A2AAgents[i]
			foundAgent = true
			break
		}
	}
	if !foundAgent {
		return OpenAIConfig{}, A2AAgentConfig{}, "", fmt.Errorf("所选 A2A Agent 不存在（可能已被删除），请先在 A2A 页添加")
	}
	return modelCfg, agentCfg, a.config.Profile, nil
}

func chatModelLabel(cfg OpenAIConfig) string {
	if s := strings.TrimSpace(cfg.Name); s != "" {
		return s
	}
	if s := strings.TrimSpace(cfg.Model); s != "" {
		return s
	}
	return strings.TrimSpace(cfg.BaseURL)
}

func chatAgentLabel(cfg A2AAgentConfig) string {
	if s := strings.TrimSpace(cfg.Name); s != "" {
		return s
	}
	return strings.TrimSpace(cfg.URL)
}

// recordChatResult 把一轮对话写入 OpenAI 报告条目与测试历史（只含脱敏后的结果）。
func (a *App) recordChatResult(modelCfg OpenAIConfig, agentCfg A2AAgentConfig, profile string, res ChatAndSendResult) {
	entry := ReportEntry{
		Kind:      "OpenAI",
		Name:      chatModelLabel(modelCfg) + " → " + chatAgentLabel(agentCfg),
		URL:       agentCfg.URL,
		Connected: res.Success,
		LatencyMs: res.TotalLatencyMs,
		Report:    res.FormatReport(),
	}
	a.mu.Lock()
	key := "chat:" + modelCfg.ID + ":" + agentCfg.ID
	a.entries[key] = entry
	a.results[key] = res.FormatReport()
	a.mu.Unlock()
	_ = AppendHistory(profile, []ReportEntry{entry})
}

// ChatWithA2A 使用所选 OpenAI 兼容模型配置生成回答，再把回答转发给所选 A2A Agent。
// historyJSON 是调用方传入的 JSON 数组（[{role:"user"|"assistant", content:"..."}]），用于兼容旧调用；
// GUI 使用 ChatWithA2AStream，由后端从持久化会话自动还原多轮上下文。
func (a *App) ChatWithA2A(modelID, agentID, prompt, historyJSON string) ChatAndSendResult {
	fail := func(stage, msg string) ChatAndSendResult {
		return ChatAndSendResult{Stage: stage, Error: msg, Prompt: prompt}
	}
	modelCfg, agentCfg, profile, err := a.lookupChatTargets(modelID, agentID)
	if err != nil {
		return fail("input", err.Error())
	}
	if strings.TrimSpace(prompt) == "" {
		return fail("input", "请输入要发送的内容")
	}
	var history []ChatMessage
	if strings.TrimSpace(historyJSON) != "" {
		if len(historyJSON) > 4<<20 {
			return fail("input", "对话历史过大，请清空对话后重试")
		}
		if err := json.Unmarshal([]byte(historyJSON), &history); err != nil {
			return fail("input", "对话历史不是合法 JSON："+err.Error())
		}
	}

	res := ChatAndSendA2A(modelCfg, agentCfg, prompt, history)
	a.recordChatResult(modelCfg, agentCfg, profile, res)
	return res
}

// ChatWithA2AStream 是 GUI 使用的流式版本：
//   - 通过 Wails 事件 "a2amcp:chat-delta" 实时推送 {requestId, content, reasoning} 增量
//   - 使用持久化会话的历史（含 A2A Agent 回复）作为双向多轮上下文
//   - 完成后把本轮追加到会话文件；CancelChat(requestID) 可中断大模型流或 A2A 等待
func (a *App) ChatWithA2AStream(requestID, conversationID, modelID, agentID, prompt string) ChatAndSendResult {
	fail := func(stage, msg string) ChatAndSendResult {
		// 输入阶段失败不会写入会话文件，因此不返回 ConversationID/Persisted，前端不会追加幽灵轮次。
		return ChatAndSendResult{Stage: stage, Error: msg, Prompt: prompt}
	}
	modelCfg, agentCfg, profile, err := a.lookupChatTargets(modelID, agentID)
	if err != nil {
		return fail("input", err.Error())
	}
	if strings.TrimSpace(prompt) == "" {
		return fail("input", "请输入要发送的内容")
	}
	var conv *Conversation
	if strings.TrimSpace(conversationID) != "" {
		conv, err = getConversationStore(conversationID)
		if err != nil {
			return fail("input", err.Error())
		}
		if conv.ModelID != modelID || conv.AgentID != agentID {
			return fail("input", "该会话已绑定其它模型或 A2A Agent，请新建对话后重试")
		}
	}
	history := conversationHistory(conv)
	if strings.TrimSpace(requestID) == "" {
		requestID = NewID("chat")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.chatMu.Lock()
	if a.chatCancels == nil {
		a.chatCancels = make(map[string]*chatCancelEntry)
	}
	a.chatSeq++
	entry := &chatCancelEntry{cancel: cancel, token: a.chatSeq}
	if old, exists := a.chatCancels[requestID]; exists {
		old.cancel()
	}
	a.chatCancels[requestID] = entry
	a.chatMu.Unlock()
	defer func() {
		cancel()
		a.chatMu.Lock()
		// 只有当前 map 中仍是本请求的句柄时才删除，避免旧请求误删同 requestID 的新请求。
		if cur, ok := a.chatCancels[requestID]; ok && cur == entry {
			delete(a.chatCancels, requestID)
		}
		a.chatMu.Unlock()
	}()

	a.mu.Lock()
	wctx := a.ctx
	a.mu.Unlock()
	onDelta := func(contentDelta, reasoningDelta string) {
		if wctx == nil || (contentDelta == "" && reasoningDelta == "") {
			return
		}
		runtime.EventsEmit(wctx, "a2amcp:chat-delta", map[string]interface{}{
			"requestId": requestID,
			"content":   contentDelta,
			"reasoning": reasoningDelta,
		})
	}
	res := chatAndSendA2A(ctx, modelCfg, agentCfg, prompt, history, true, onDelta)
	convID := strings.TrimSpace(conversationID)
	if conv != nil {
		convID = conv.ID
	}
	saved, saveErr := appendConversationTurn(convID, modelID, agentID, chatModelLabel(modelCfg), chatAgentLabel(agentCfg), prompt, res)
	if saveErr != nil {
		res.Success = false
		res.Stage = "save"
		if res.Error != "" {
			res.Error += "；"
		}
		res.Error += "会话保存失败: " + saveErr.Error()
	} else {
		res.ConversationID = saved.ID
		res.Persisted = true
	}
	a.recordChatResult(modelCfg, agentCfg, profile, res)
	return res
}

// CancelChat 取消指定 requestID 的流式对话（中断大模型 SSE 读取或 A2A 等待/轮询）。
func (a *App) CancelChat(requestID string) string {
	a.chatMu.Lock()
	entry := a.chatCancels[requestID]
	a.chatMu.Unlock()
	if entry == nil || entry.cancel == nil {
		return "没有正在进行的对话请求"
	}
	entry.cancel()
	return "已请求取消"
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
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Kind != entries[j].Kind {
			return entries[i].Kind < entries[j].Kind
		}
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].URL < entries[j].URL
	})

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
	if err := ValidateExpectConfig(s.Expect); err != nil {
		return err.Error()
	}
	s.Expect = NormalizeExpectConfig(s.Expect)
	if s.ID == "" {
		s.ID = NewID("mcp")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	old := a.config.MCPServers
	next := make([]McpServerConfig, len(old), len(old)+1)
	copy(next, old)
	next = append(next, s)
	a.config.MCPServers = next
	if err := a.config.Save(); err != nil {
		a.config.MCPServers = old
		return err.Error()
	}
	return ""
}

func (a *App) AddA2AAgent(ag A2AAgentConfig) string {
	if err := ValidateURL(ag.URL); err != nil {
		return err.Error()
	}
	if err := ValidateExpectConfig(ag.Expect); err != nil {
		return err.Error()
	}
	ag.Expect = NormalizeExpectConfig(ag.Expect)
	if ag.ID == "" {
		ag.ID = NewID("a2a")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	old := a.config.A2AAgents
	next := make([]A2AAgentConfig, len(old), len(old)+1)
	copy(next, old)
	next = append(next, ag)
	a.config.A2AAgents = next
	if err := a.config.Save(); err != nil {
		a.config.A2AAgents = old
		return err.Error()
	}
	return ""
}

func (a *App) DeleteMCPServer(idx int) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		return "目标不存在"
	}
	old := a.config.MCPServers
	deletedID := old[idx].ID
	next := make([]McpServerConfig, 0, len(old)-1)
	next = append(next, old[:idx]...)
	next = append(next, old[idx+1:]...)
	a.config.MCPServers = next
	if err := a.config.Save(); err != nil {
		a.config.MCPServers = old
		return err.Error()
	}
	a.prodArmed = ""
	if a.oauthPending && a.oauthTargetID == deletedID {
		a.cancelOAuthLocked("授权已取消：目标已被删除")
	}
	return ""
}

// SetMCPExpectation 保存指定 MCP Server 的期望配置；传入空配置等价于清除期望。
// 修改后清除该目标旧结果，避免旧判定被误当作按新期望得到的结果。
func (a *App) SetMCPExpectation(idx int, exp *ExpectConfig) string {
	if err := ValidateExpectConfig(exp); err != nil {
		return err.Error()
	}
	norm := NormalizeExpectConfig(exp)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	if idx < 0 || idx >= len(a.config.MCPServers) {
		return "目标不存在"
	}
	old := a.config.MCPServers
	next := append([]McpServerConfig(nil), old...)
	next[idx].Expect = norm
	a.config.MCPServers = next
	if err := a.config.Save(); err != nil {
		a.config.MCPServers = old
		return err.Error()
	}
	delete(a.results, next[idx].ID)
	delete(a.entries, next[idx].ID)
	a.prodArmed = ""
	return ""
}

// SetA2AExpectation 保存指定 A2A Agent 的期望配置；传入空配置等价于清除期望。
func (a *App) SetA2AExpectation(idx int, exp *ExpectConfig) string {
	if err := ValidateExpectConfig(exp); err != nil {
		return err.Error()
	}
	norm := NormalizeExpectConfig(exp)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	if idx < 0 || idx >= len(a.config.A2AAgents) {
		return "目标不存在"
	}
	old := a.config.A2AAgents
	next := append([]A2AAgentConfig(nil), old...)
	next[idx].Expect = norm
	a.config.A2AAgents = next
	if err := a.config.Save(); err != nil {
		a.config.A2AAgents = old
		return err.Error()
	}
	delete(a.results, next[idx].ID)
	delete(a.entries, next[idx].ID)
	a.prodArmed = ""
	return ""
}

func (a *App) DeleteA2AAgent(idx int) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configErr != "" {
		return "配置加载失败，为避免覆盖原文件，请先修复或备份配置后重启"
	}
	if idx < 0 || idx >= len(a.config.A2AAgents) {
		return "目标不存在"
	}
	old := a.config.A2AAgents
	next := make([]A2AAgentConfig, 0, len(old)-1)
	next = append(next, old[:idx]...)
	next = append(next, old[idx+1:]...)
	a.config.A2AAgents = next
	if err := a.config.Save(); err != nil {
		a.config.A2AAgents = old
		return err.Error()
	}
	a.prodArmed = ""
	return ""
}

// cancelOAuthLocked 取消进行中的授权并使旧 goroutine 失效；调用方需持有 a.mu。
func (a *App) cancelOAuthLocked(message string) {
	if a.oauthCancel != nil {
		a.oauthCancel()
		a.oauthCancel = nil
	}
	a.oauthGen++
	a.oauthTargetID = ""
	a.oauthPending = false
	a.oauthAuthURL = ""
	a.oauthRedirect = ""
	a.oauthProgress = message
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

// GetVerdict 返回指定目标最近一次结果的期望判定（pass/warn/fail/unverified），未测为空串。
func (a *App) GetVerdict(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.entries[id]; ok {
		return e.Verdict
	}
	return ""
}

func (a *App) GetRunning() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// ─── 批量 ─────────────────────────────────────────────────────────────────

func (a *App) RunAll() string {
	a.mu.Lock()
	if a.configErr != "" {
		A := a.configErr
		a.mu.Unlock()
		return "配置加载失败：" + A
	}
	if a.config.IsProd() && a.prodArmed != "run-all" {
		a.prodArmed = "run-all"
		a.mu.Unlock()
		return "⚠️ 当前为生产环境，再点一次确认执行全部测试"
	}
	a.prodArmed = ""
	a.mu.Unlock()
	entries := runAllEntries()
	if len(entries) == 0 {
		return "配置中没有任何 MCP / A2A 目标"
	}
	path := DefaultReportPath()
	if err := WriteHTML(path, "A2AMCP 批量测试报告", entries); err != nil {
		return "报告写入失败: " + err.Error()
	}
	return fmt.Sprintf("批量完成: %d 项，报告: %s", len(entries), path)
}

// ─── 更新 ─────────────────────────────────────────────────────────────────

func (a *App) CheckUpdate() string {
	info, err := CheckUpdateDetailed()
	if err != nil {
		return err.Error()
	}
	if !info.HasUpdate {
		return fmt.Sprintf("已是最新版本 %s", currentVersion)
	}
	return fmt.Sprintf("发现新版本 %s（%s）", info.Latest, info.Name)
}

func (a *App) DownloadUpdate() string {
	info, err := CheckUpdateDetailed()
	if err != nil {
		return err.Error()
	}
	if !info.HasUpdate {
		return "已是最新版本"
	}
	msg := DownloadAndUpdateVerified(info.AssetURL, info.AssetDigest, info.AssetSize)
	if strings.HasPrefix(msg, "更新完成") {
		a.mu.Lock()
		ctx := a.ctx
		a.mu.Unlock()
		if ctx != nil {
			// 给前端返回提示留出时间，然后退出旧进程；新进程已由 restartApp 启动。
			go func() {
				time.Sleep(1200 * time.Millisecond)
				runtime.Quit(ctx)
			}()
		}
	}
	return msg
}

// ─── main ─────────────────────────────────────────────────────────────────

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--cli" {
		runCLI(os.Args[2:])
		return
	}

	app := NewApp()

	err := wails.Run(&options.App{
		Title:  "A2A / MCP 协议测试工具",
		Width:  1024,
		Height: 768,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 248, G: 249, B: 251, A: 1},
		OnStartup:        app.startup,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
