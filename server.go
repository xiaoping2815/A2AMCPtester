package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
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
	inFlight      int
)

func StartServer(opts ServerOptions) (uint16, error) {
	serverMu.Lock()
	defer serverMu.Unlock()
	StopServer()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "ok", "server": "a2amcp-tester", "version": "0.7.0",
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

		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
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

	addr := fmt.Sprintf("%s:%d", opts.Bind, opts.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// 端口被占用，尝试 +1~+9
		for i := 1; i <= 9; i++ {
			p := opts.Port + uint16(i)
			ln, err = net.Listen("tcp", fmt.Sprintf("%s:%d", opts.Bind, p))
			if err == nil {
					opts.Port = p
					break
				}
			}
			if err != nil {
				return 0, fmt.Errorf("绑定 %s:%d 失败: %v", opts.Bind, opts.Port, err)
			}
		}

	serverOptions = opts
	serverPort = opts.Port
	serverBind = opts.Bind
	serverRunning = true

	go http.Serve(ln, mux)
	return opts.Port, nil
}

func StopServer() {
	serverRunning = false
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
