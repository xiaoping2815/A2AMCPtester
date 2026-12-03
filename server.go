package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ServerOptions struct {
	Port         uint16 `json:"port"`
	Bind         string `json:"bind"`
	Token        string `json:"token"`
	MaxConcurrent int   `json:"max_concurrent"`
}

var (
	serverRunning  bool
	serverPort     uint16
	serverBind    string
	serverOptions ServerOptions
	serverMu      sync.Mutex
	serverInst     *http.Server
	inFlight      int
)

func StartServer(opts ServerOptions) (uint16, error) {
	serverMu.Lock()
	defer serverMu.Unlock()
	// 若之前自己开着服务，先关掉；此时端口是被我们自己释放的，值得等待复用
	wasRunning := serverInst != nil
	stopServerLocked()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ok", "server": "a2amcp-tester", "version": currentVersion,
			"port": serverPort, "bind": serverBind,
		})
	})

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]string{"error": "本服务只实现请求-响应式 POST /mcp"})
			return
		}

		// 鉴权
		if opts.Token != "" {
			auth := r.Header.Get("Authorization")
			expected := "Bearer " + opts.Token
			if auth != expected {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized", "message": "需要 Authorization: Bearer <token>"})
				return
			}
		}

		// 并发限制
		serverMu.Lock()
		if inFlight >= opts.MaxConcurrent {
			serverMu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "busy", "message": "并发已满，请稍后重试"})
			return
		}
		inFlight++
		serverMu.Unlock()
		defer func() {
			serverMu.Lock()
			inFlight--
			serverMu.Unlock()
		}()

		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": nil, "error": map[string]string{"code": "-32700", "message": "read error"}})
			return
		}
		var req map[string]interface{}
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": nil, "error": map[string]string{"code": "-32700", "message": "parse error"}})
			return
		}

		id := req["id"]
		method, _ := req["method"].(string)
		params, _ := req["params"].(map[string]interface{})

		result, err := dispatch(method, params)
		if err != nil {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": -32601, "message": err.Error()}})
			return
		}

		if id == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result})
	})

	ln, err := listenWithFallback(opts.Bind, opts.Port, 9, wasRunning)
	if err != nil {
		return 0, err
	}
	opts.Port = uint16(ln.Addr().(*net.TCPAddr).Port)

	serverOptions = opts
	serverPort = opts.Port
	serverBind = opts.Bind
	serverRunning = true
	serverInst = &http.Server{Handler: mux}

	go func(s *http.Server) {
		if err := s.Serve(ln); err != nil && err != http.ErrServerClosed {
			serverMu.Lock()
			serverRunning = false
			serverMu.Unlock()
		}
	}(serverInst)
	return opts.Port, nil
}

// listenWithFallback 绑定端口。
// retryPort=true（重启自己的服务）时先在本端口多等一会儿，覆盖 Shutdown 后的 TIME_WAIT；
// retryPort=false（首次启动）时直接顺延，避免端口真被别的程序占用时白等。
func listenWithFallback(bind string, port uint16, maxTries int, retryPort bool) (net.Listener, error) {
	var lastErr error
	if retryPort {
		for i := 0; i < 20; i++ {
			ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", bind, port))
			if err == nil {
				return ln, nil
			}
			lastErr = err
			time.Sleep(50 * time.Millisecond)
		}
	} else {
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", bind, port))
		if err == nil {
			return ln, nil
		}
		lastErr = err
	}
	// 向后顺延
	for i := 1; i <= maxTries; i++ {
		p := int(port) + i
		if p > 65535 {
			break
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", bind, p))
		if err == nil {
			return ln, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("绑定 %s:%d 失败（已尝试 %d 个端口）: %v", bind, port, maxTries+1, lastErr)
}

func StopServer() {
	serverMu.Lock()
	defer serverMu.Unlock()
	stopServerLocked()
}

// stopServerLocked 真正关闭监听端口；调用方需持有 serverMu
func stopServerLocked() {
	if serverInst != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = serverInst.Shutdown(ctx)
		serverInst = nil
	}
	serverRunning = false
	inFlight = 0
}

func IsServerRunning() (bool, uint16, string) {
	serverMu.Lock()
	defer serverMu.Unlock()
	return serverRunning, serverPort, serverBind
}

func dispatch(method string, params map[string]interface{}) (interface{}, error) {
	switch method {
	case "initialize":
		cfg, _ := LoadConfig()
		versions := cfg.ProtocolVersions
		version := versions[0]
		if v, ok := params["protocolVersion"].(string); ok {
			for _, ver := range versions {
				if ver == v {
					version = v
					break
				}
			}
		}
		return map[string]interface{}{
			"protocolVersion": version,
			"capabilities":   map[string]interface{}{"tools": map[string]bool{"listChanged": false}},
			"serverInfo":     map[string]string{"name": "a2amcp-tester", "version": "0.7.0"},
			"instructions":   "A2AMCP 测试工具内置 MCP Server：可远程触发 MCP / A2A 测试与断言，导出 HTML 报告。",
		}, nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	case "ping":
		return map[string]interface{}{}, nil
	case "tools/list":
		return map[string]interface{}{"tools": toolsSpec()}, nil
	case "tools/call":
		name, _ := params["name"].(string)
		args, _ := params["arguments"].(map[string]interface{})
		if args == nil {
			args = map[string]interface{}{}
		}
		text, err := callTool(name, args)
		if err != nil {
			return map[string]interface{}{
				"content": []map[string]string{{"type": "text", "text": fmt.Sprintf("❌ %v", err)}},
				"isError": true,
			}, nil
		}
		return map[string]interface{}{
			"content": []map[string]string{{"type": "text", "text": text}},
			"isError": false,
		}, nil
	default:
		return nil, fmt.Errorf("未实现的方法: %s", method)
	}
}

func toolsSpec() []map[string]interface{} {
	strProp := map[string]interface{}{"type": "string"}
	objProp := map[string]interface{}{"type": "object"}
	return []map[string]interface{}{
		{"name": "list_targets", "description": "列出配置中的 MCP / A2A 目标", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}},
		{"name": "check_mcp", "description": "测试并断言一个 MCP Server", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"name": strProp, "url": strProp, "token": strProp}}},
		{"name": "check_a2a", "description": "测试并断言一个 A2A Agent", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"name": strProp, "url": strProp, "token": strProp}}},
		{"name": "call_mcp_tool", "description": "试调用 MCP 工具（tools/call）", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"name": strProp, "url": strProp, "tool": strProp, "arguments": objProp}}},
		{"name": "run_all", "description": "批量测试全部目标", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}},
		{"name": "export_report", "description": "批量测试并导出 HTML 报告", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"out": strProp}}},
	}
}

func callTool(name string, args map[string]interface{}) (string, error) {
	switch name {
	case "list_targets":
		return listTargets(), nil
	case "check_mcp":
		url, auth := resolveMCP(args)
		r := TestMCP(url, auth, "auto", DefaultVersions())
		return r.FormatReport(), nil
	case "check_a2a":
		url, auth := resolveA2A(args)
		r := TestA2A(url, auth)
		return r.FormatReport(), nil
	case "call_mcp_tool":
		url, auth := resolveMCP(args)
		tool, _ := args["tool"].(string)
		return CallTool(url, auth, tool, args["arguments"].(map[string]interface{}))
	case "run_all":
		return runAllSummary(), nil
	case "export_report":
		entries := runAllEntries()
		path := DefaultReportPath()
		if out, ok := args["out"].(string); ok && out != "" {
			path = out
		}
		WriteHTML(path, "A2AMCP 批量测试报告", entries)
		pass := 0
		for _, e := range entries {
			if e.Connected {
				pass++
			}
		}
		return fmt.Sprintf("报告已生成: %s\n共 %d 项，通过 %d", path, len(entries), pass), nil
	default:
		return "", fmt.Errorf("未知工具: %s", name)
	}
}

func resolveMCP(args map[string]interface{}) (string, string) {
	cfg, _ := LoadConfig()
	name, _ := args["name"].(string)
	urlArg, _ := args["url"].(string)
	tokenArg, _ := args["token"].(string)

	var url string
	for _, s := range cfg.MCPServers {
		if name != "" && s.Name == name {
			url = s.URL
			break
		}
	}
	if url == "" && urlArg != "" {
		url = urlArg
	}
	auth := ""
	if tokenArg != "" {
		auth = "Bearer " + tokenArg
	} else {
		for _, s := range cfg.MCPServers {
			if s.URL == url {
				auth = s.Auth.BearerHeader()
				break
			}
		}
	}
	return url, auth
}

func resolveA2A(args map[string]interface{}) (string, string) {
	cfg, _ := LoadConfig()
	name, _ := args["name"].(string)
	urlArg, _ := args["url"].(string)
	tokenArg, _ := args["token"].(string)

	var url string
	for _, a := range cfg.A2AAgents {
		if name != "" && a.Name == name {
			url = a.URL
			break
		}
	}
	if url == "" && urlArg != "" {
		url = urlArg
	}
	auth := ""
	if tokenArg != "" {
		auth = "Bearer " + tokenArg
	} else {
		for _, a := range cfg.A2AAgents {
			if a.URL == url {
				auth = a.Auth.BearerHeader()
				break
			}
		}
	}
	return url, auth
}

func listTargets() string {
	cfg, _ := LoadConfig()
	var b strings.Builder
	b.WriteString(fmt.Sprintf("配置: %s\n环境: %s\n\n", ConfigPath(), cfg.Profile))
	b.WriteString("【MCP Server】\n")
	for _, s := range cfg.MCPServers {
		b.WriteString(fmt.Sprintf("  • %s — %s [%s] [v%s]\n", s.Name, s.URL, s.Auth.Label(), orAuto(s.ProtocolVersion)))
	}
	b.WriteString("\n【A2A Agent】\n")
	for _, a := range cfg.A2AAgents {
		b.WriteString(fmt.Sprintf("  • %s — %s [%s]\n", a.Name, a.URL, a.Auth.Label()))
	}
	return b.String()
}

func orAuto(v string) string {
	if v == "" {
		return "auto"
	}
	return v
}

func runAllEntries() []ReportEntry {
	cfg, _ := LoadConfig()
	var entries []ReportEntry
	for _, s := range cfg.MCPServers {
		r := TestMCP(s.URL, s.Auth.BearerHeader(), s.ProtocolVersion, cfg.ProtocolVersions)
		entries = append(entries, MCPReportEntry(s.Name, s.URL, &r))
	}
	for _, a := range cfg.A2AAgents {
		r := TestA2A(a.URL, a.Auth.BearerHeader())
		entries = append(entries, A2AReportEntry(a.Name, a.URL, &r))
	}
	AppendHistory(cfg.Profile, entries)
	return entries
}

func runAllSummary() string {
	entries := runAllEntries()
	if len(entries) == 0 {
		return "配置中没有任何测试目标"
	}
	pass, fail := 0, 0
	for _, e := range entries {
		if e.Connected {
			pass++
		} else {
			fail++
		}
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("批量结果: %d 项（成功 %d / 失败 %d）\n", len(entries), pass, fail))
	for _, e := range entries {
		status := "✅"
		if !e.Connected { status = "❌" }
		b.WriteString(fmt.Sprintf("[%s] %s %s — %s（%d ms）\n",
			status, e.Kind, e.Name, e.URL, e.LatencyMs))
	}
	return b.String()
}
