package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 验证：配置 JSON 字段名必须是 snake_case，且与前端 dataIndex 一致
func TestConfigJSONFieldNames(t *testing.T) {
	dir := t.TempDir()
	old := os.Getenv("A2AMCP_CONFIG")
	os.Setenv("A2AMCP_CONFIG", filepath.Join(dir, "config.json"))
	defer os.Setenv("A2AMCP_CONFIG", old)

	cfg, _ := LoadConfig()
	cfg.MCPServers = append(cfg.MCPServers, McpServerConfig{
		ID: "mcp-test", Name: "demo", URL: "http://127.0.0.1:8000/mcp",
		Auth:            AuthConfig{Type: "bearer", Token: "env:T"},
		ProtocolVersion: "auto",
	})
	if err := cfg.Save(); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	s := string(data)

	// 前端依赖的字段名必须存在
	for _, key := range []string{
		`"mcp_servers"`, `"a2a_agents"`, `"openai_configs"`,
		`"protocol_version"`, `"name"`, `"url"`, `"id"`, `"auth"`,
	} {
		if !strings.Contains(s, key) {
			t.Errorf("配置缺少前端所需字段 %s\n%s", key, s)
		}
	}
	// 前端不认识的旧式大写字段不应出现
	for _, bad := range []string{`"MCPServers"`, `"ProtocolVersion"`, `"A2AAgents"`} {
		if strings.Contains(s, bad) {
			t.Errorf("出现前端无法识别的字段 %s", bad)
		}
	}
}

// 验证：重新加载后条目仍在（列表为空 bug 的直接回归测试）
func TestConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	old := os.Getenv("A2AMCP_CONFIG")
	os.Setenv("A2AMCP_CONFIG", filepath.Join(dir, "config.json"))
	defer os.Setenv("A2AMCP_CONFIG", old)

	cfg, _ := LoadConfig()
	cfg.MCPServers = append(cfg.MCPServers, McpServerConfig{ID: "m1", Name: "a", URL: "http://x/mcp"})
	cfg.A2AAgents = append(cfg.A2AAgents, A2AAgentConfig{ID: "a1", Name: "b", URL: "http://y"})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded, _ := LoadConfig()
	if len(reloaded.MCPServers) != 1 {
		t.Fatalf("MCP 条目丢失, got %d", len(reloaded.MCPServers))
	}
	if len(reloaded.A2AAgents) != 1 {
		t.Fatalf("A2A 条目丢失, got %d", len(reloaded.A2AAgents))
	}
	if reloaded.MCPServers[0].Name != "a" || reloaded.MCPServers[0].URL != "http://x/mcp" {
		t.Errorf("MCP 内容不一致: %+v", reloaded.MCPServers[0])
	}
}

// 验证：ID 重启后不重复（多进程/多次调用场景）
func TestNewIDUniqueAcrossTime(t *testing.T) {
	a := NewID("mcp")
	time.Sleep(time.Millisecond)
	b := NewID("mcp")
	if a == b {
		t.Fatalf("ID 重复: %s", a)
	}
	// 模拟"重启"：重置计数器后仍不应重复
	idSeq = 0
	c := NewID("mcp")
	if c == a || c == b {
		t.Fatalf("计数器重置后 ID 重复: %s", c)
	}
}

// 验证：服务能启动、能响应、停止后端口真正释放
func TestServerStartReceiveStop(t *testing.T) {
	port, err := StartServer(ServerOptions{Port: 17899, Bind: "127.0.0.1", MaxConcurrent: 8})
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer StopServer()

	running, p, bind := IsServerRunning()
	if !running || p != port || bind != "127.0.0.1" {
		t.Fatalf("状态异常: running=%v port=%d bind=%s", running, p, bind)
	}

	// health
	resp, err := http.Get("http://127.0.0.1:" + itoa(int(port)) + "/health")
	if err != nil {
		t.Fatalf("health 请求失败: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("health 状态码 = %d", resp.StatusCode)
	}

	// initialize
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	resp2, err := http.Post("http://127.0.0.1:"+itoa(int(port))+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("initialize 请求失败: %v", err)
	}
	var out map[string]interface{}
	json.NewDecoder(resp2.Body).Decode(&out)
	resp2.Body.Close()
	if out["result"] == nil {
		t.Errorf("initialize 无 result: %v", out)
	}

	// 停止后端口必须释放
	StopServer()
	time.Sleep(300 * time.Millisecond)
	if resp3, err := http.Get("http://127.0.0.1:" + itoa(int(port)) + "/health"); err == nil {
		resp3.Body.Close()
		t.Errorf("停止服务后端口仍在响应")
	}
	if r, _, _ := IsServerRunning(); r {
		t.Errorf("停止后状态仍为运行中")
	}
}

// 验证：端口被外部程序占用时能自动顺延
func TestPortFallback(t *testing.T) {
	// 先用原始 net.Listen 占住端口，模拟"别的程序占用"
	blocker, err := net.Listen("tcp", "127.0.0.1:17910")
	if err != nil {
		t.Fatalf("占位监听失败: %v", err)
	}
	defer blocker.Close()

	p, err := StartServer(ServerOptions{Port: 17910, Bind: "127.0.0.1", MaxConcurrent: 8})
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	defer StopServer()

	if p == 17910 {
		t.Errorf("端口被外部占用却仍绑定 17910")
	}
	if p != 17911 {
		t.Errorf("期望顺延到 17911, 实际 %d", p)
	}
}

// 验证：重启服务时复用原端口（不应无谓顺延）
func TestRestartSamePort(t *testing.T) {
	p1, err := StartServer(ServerOptions{Port: 17920, Bind: "127.0.0.1", MaxConcurrent: 8})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := StartServer(ServerOptions{Port: 17920, Bind: "127.0.0.1", MaxConcurrent: 8})
	if err != nil {
		t.Fatalf("重启失败: %v", err)
	}
	defer StopServer()
	if p1 != p2 {
		t.Errorf("重启后端口变了: %d -> %d", p1, p2)
	}
}

// 验证：带 UTF-8 BOM 的配置文件能正常读取（Windows 编辑器常见）
func TestConfigWithBOM(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	old := os.Getenv("A2AMCP_CONFIG")
	os.Setenv("A2AMCP_CONFIG", path)
	defer os.Setenv("A2AMCP_CONFIG", old)

	content := `{"schema_version":2,"profile":"dev","mcp_servers":[{"id":"m1","name":"bom-server","url":"http://127.0.0.1:9/mcp","auth":{"type":"none"},"protocol_version":"auto"}],"a2a_agents":[],"openai_configs":[]}`
	// 写入 BOM + 内容
	if err := os.WriteFile(path, append([]byte{0xEF, 0xBB, 0xBF}, []byte(content)...), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, errMsg := LoadConfig()
	if errMsg != "" {
		t.Fatalf("带 BOM 的配置解析失败: %s", errMsg)
	}
	if len(cfg.MCPServers) != 1 {
		t.Fatalf("BOM 配置条目丢失, got %d", len(cfg.MCPServers))
	}
	if cfg.MCPServers[0].Name != "bom-server" {
		t.Errorf("条目内容错误: %+v", cfg.MCPServers[0])
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
