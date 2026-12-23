package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupTempConfig(t *testing.T, cfg *AppConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("A2AMCP_CONFIG", path)
	if cfg != nil {
		if err := cfg.SaveTo(path); err != nil {
			t.Fatalf("save temp config: %v", err)
		}
	}
	return path
}

func TestFixSaveConfigPreservesOAuthAndAssignsIDs(t *testing.T) {
	cfg := defaultConfig()
	cfg.MCPServers = []McpServerConfig{{
		ID: "mcp-one", Name: "server", URL: "https://example.invalid/mcp", ProtocolVersion: "auto",
		Auth: AuthConfig{Type: "oauth", OAuth: &OAuthState{ResourceServer: "https://example.invalid/mcp", ClientID: "cid", AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Unix() + 60}, AccessToken: "old-access", RefreshToken: "old-refresh"},
	}}
	setupTempConfig(t, cfg)
	app := NewApp()
	if app.GetConfigError() != "" {
		t.Fatalf("unexpected config error: %s", app.GetConfigError())
	}
	stale := app.GetConfig()
	// 后端 OAuth 刷新后，前端仍持有旧快照。
	app.mu.Lock()
	st := app.config.MCPServers[0].Auth.OAuth
	app.mu.Unlock()
	if err := st.ApplyTokenResponse(&TokenResponse{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 3600}); err != nil {
		t.Fatal(err)
	}
	// 模拟旧快照保存 OpenAI 页（含两条空 ID 的新配置）。
	stale.OpenAICfgs = []OpenAIConfig{{Name: "a"}, {Name: "b"}}
	if msg := app.SaveConfig(stale); msg != "" {
		t.Fatalf("SaveConfig: %s", msg)
	}
	disk, cfgErr := LoadConfig()
	if cfgErr != "" {
		t.Fatalf("reload config: %s", cfgErr)
	}
	if len(disk.MCPServers) != 1 {
		t.Fatalf("MCP servers changed: %+v", disk.MCPServers)
	}
	au := disk.MCPServers[0].Auth
	if au.Type != "oauth" || au.OAuth == nil || au.OAuth.AccessToken != "new-access" || au.OAuth.RefreshToken != "new-refresh" {
		t.Fatalf("OAuth credentials lost after stale SaveConfig: %+v", au)
	}
	if len(disk.OpenAICfgs) != 2 || disk.OpenAICfgs[0].ID == "" || disk.OpenAICfgs[1].ID == "" || disk.OpenAICfgs[0].ID == disk.OpenAICfgs[1].ID {
		t.Fatalf("new OpenAI configs did not receive unique IDs: %+v", disk.OpenAICfgs)
	}
	// GetConfig 返回深拷贝，不与应用内状态共享指针或切片。
	got := app.GetConfig()
	got.MCPServers[0].Name = "mutated"
	if app.GetConfig().MCPServers[0].Name != "server" {
		t.Fatal("GetConfig leaked mutable internal state")
	}
}

func TestFixCorruptConfigIsNotOverwritten(t *testing.T) {
	path := setupTempConfig(t, nil)
	const bad = `{"mcp_servers": [ this is broken`
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewApp()
	if app.GetConfigError() == "" {
		t.Fatal("corrupt config should be reported")
	}
	if msg := app.SaveConfig(*defaultConfig()); !strings.Contains(msg, "配置加载失败") {
		t.Fatalf("SaveConfig should refuse to overwrite corrupt config, got %q", msg)
	}
	if msg := app.AddMCPServer(McpServerConfig{Name: "x", URL: "https://example.invalid/mcp"}); !strings.Contains(msg, "配置加载失败") {
		t.Fatalf("AddMCPServer should refuse: %q", msg)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != bad {
		t.Fatalf("corrupt config was modified: %q", string(raw))
	}
}

func TestFixBoundsAndProdConfirmationAreOneShot(t *testing.T) {
	cfg := defaultConfig()
	cfg.Profile = "prod"
	cfg.MCPServers = []McpServerConfig{{ID: "mcp-p", Name: "prod-server", URL: "", ProtocolVersion: "auto"}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a2a-p", Name: "prod-agent", URL: ""}}
	setupTempConfig(t, cfg)
	app := NewApp()
	if msg := app.TestMCP(-1); msg != "目标不存在" {
		t.Fatalf("TestMCP(-1) = %q", msg)
	}
	if msg := app.TestMCP(99); msg != "目标不存在" {
		t.Fatalf("TestMCP(99) = %q", msg)
	}
	if msg := app.TestA2A(-1); msg != "目标不存在" {
		t.Fatalf("TestA2A(-1) = %q", msg)
	}
	if msg := app.TestA2A(99); msg != "目标不存在" {
		t.Fatalf("TestA2A(99) = %q", msg)
	}
	if msg := app.CallTool(-1, "x", "{}"); msg != "目标不存在" {
		t.Fatalf("CallTool(-1) = %q", msg)
	}
	if msg := app.CallTool(99, "x", "{}"); msg != "目标不存在" {
		t.Fatalf("CallTool(99) = %q", msg)
	}
	if msg := app.DeleteMCPServer(-1); msg != "目标不存在" {
		t.Fatalf("DeleteMCPServer(-1) = %q", msg)
	}
	if msg := app.DeleteA2AAgent(99); msg != "目标不存在" {
		t.Fatalf("DeleteA2AAgent(99) = %q", msg)
	}
	// MCP：首次仅确认，第二次执行，第三次必须重新确认。
	if msg := app.TestMCP(0); !strings.Contains(msg, "再点一次确认") {
		t.Fatalf("first prod MCP click = %q", msg)
	}
	if msg := app.TestMCP(0); msg != "" {
		t.Fatalf("second prod MCP click should run: %q", msg)
	}
	if msg := app.TestMCP(0); !strings.Contains(msg, "再点一次确认") {
		t.Fatalf("third prod click should require confirmation again: %q", msg)
	}
	// A2A 同理。
	if msg := app.TestA2A(0); !strings.Contains(msg, "再点一次确认") {
		t.Fatalf("first prod A2A click = %q", msg)
	}
	if msg := app.TestA2A(0); msg != "" {
		t.Fatalf("second prod A2A click should run: %q", msg)
	}
	if msg := app.TestA2A(0); !strings.Contains(msg, "再点一次确认") {
		t.Fatalf("third prod A2A click should require confirmation again: %q", msg)
	}
	// CallTool 与 RunAll 也必须确认。
	if msg := app.CallTool(0, "x", "{}"); !strings.Contains(msg, "再点一次确认") {
		t.Fatalf("first prod CallTool click = %q", msg)
	}
	if msg := app.RunAll(); !strings.Contains(msg, "再点一次确认") {
		t.Fatalf("first prod RunAll click = %q", msg)
	}
}

func TestFixMaskToken(t *testing.T) {
	if got := maskToken("short-token-x"); got != "****" {
		t.Fatalf("short token overexposed: %q", got)
	}
	tok := "abcdefghijklmnopqrstuvwxyz0123456789"
	got := maskToken(tok)
	if strings.Contains(got, "efghijklmnop") || !strings.HasPrefix(got, "abcd") || !strings.HasSuffix(got, "6789") {
		t.Fatalf("unexpected mask: %q", got)
	}
}

func TestFixBuiltinServerBlocksProdTools(t *testing.T) {
	cfg := defaultConfig()
	cfg.Profile = "prod"
	setupTempConfig(t, cfg)
	for _, name := range []string{"check_mcp", "check_a2a", "call_mcp_tool", "run_all", "export_report"} {
		_, err := dispatch("tools/call", map[string]interface{}{"name": name, "arguments": map[string]interface{}{"url": "http://127.0.0.1:1", "tool": "x"}})
		if err == nil {
			t.Fatalf("built-in tool %s should be blocked in production", name)
		}
		re, ok := err.(*rpcError)
		if !ok || re.Code != -32001 || !strings.Contains(re.Message, "生产环境") {
			t.Fatalf("unexpected error for %s: %#v", name, err)
		}
	}
	// 只读列出目标不触发测试，应仍可使用。
	if _, err := dispatch("tools/call", map[string]interface{}{"name": "list_targets", "arguments": map[string]interface{}{}}); err != nil {
		t.Fatalf("list_targets should be allowed: %v", err)
	}
	// 非生产环境不拦截（这里使用无效 URL 快速失败，不会访问网络）。
	cfg.Profile = "stable"
	setupTempConfig(t, cfg)
	if _, err := dispatch("tools/call", map[string]interface{}{"name": "check_mcp", "arguments": map[string]interface{}{"url": ""}}); err != nil {
		if re, ok := err.(*rpcError); ok && re.Code == -32001 {
			t.Fatalf("stable profile should not hit production guard: %v", err)
		}
	}
}
