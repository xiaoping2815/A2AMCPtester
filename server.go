package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ServerOptions struct {
	Port          uint16 `json:"port"`
	Bind          string `json:"bind"`
	Token         string `json:"token"`
	MaxConcurrent int    `json:"max_concurrent"`
}

const (
	defaultMaxConcurrent  = 8
	maxRequestBodyBytes   = 8 << 20
	serverShutdownTimeout = 3 * time.Second
)

// serverInstance 持有单个 HTTP 服务实例的全部运行状态。
// inFlight 是实例私有的原子计数：旧实例的 handler 结束时只递减自己的计数，
// 不会影响新实例，也不会和 Stop/Start 的全局锁互相等待。
type serverInstance struct {
	srv      *http.Server
	inFlight atomic.Int64
	opts     ServerOptions
	port     uint16
	bind     string
}

type rpcError struct {
	Code    int
	Message string
}

func (e *rpcError) Error() string { return e.Message }

func rpcErrorf(code int, format string, args ...interface{}) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, args...)}
}

const (
	jsonRPCParseError     = -32700
	jsonRPCInvalidRequest = -32600
	jsonRPCMethodNotFound = -32601
	jsonRPCInvalidParams  = -32602
	jsonRPCInternalError  = -32603
)

var (
	// serverMu 只保护当前实例指针 serverInst，绝不跨网络等待或 handler 执行持有。
	serverMu sync.Mutex
	// serverLifeMu 串行化 StartServer/StopServer 的完整生命周期。
	serverLifeMu sync.Mutex
	serverInst   *serverInstance
)

func normalizeServerOptions(opts ServerOptions) (ServerOptions, error) {
	opts.Bind = strings.TrimSpace(opts.Bind)
	if opts.Bind == "" {
		opts.Bind = "127.0.0.1"
	}
	if strings.HasPrefix(opts.Bind, "[") && strings.HasSuffix(opts.Bind, "]") {
		opts.Bind = strings.TrimSuffix(strings.TrimPrefix(opts.Bind, "["), "]")
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = defaultMaxConcurrent
	}
	if !isLoopbackBind(opts.Bind) && opts.Token == "" {
		return opts, fmt.Errorf("拒绝在非回环地址 %q 无鉴权启动：请设置 Token 或改用 127.0.0.1/localhost/::1", opts.Bind)
	}
	return opts, nil
}

func isLoopbackBind(bind string) bool {
	b := strings.TrimSpace(bind)
	if strings.HasPrefix(b, "[") && strings.HasSuffix(b, "]") {
		b = strings.TrimSuffix(strings.TrimPrefix(b, "["), "]")
	}
	if strings.EqualFold(b, "localhost") {
		return true
	}
	ip := net.ParseIP(b)
	return ip != nil && ip.IsLoopback()
}

func StartServer(opts ServerOptions) (uint16, error) {
	opts, err := normalizeServerOptions(opts)
	if err != nil {
		return 0, err
	}

	serverLifeMu.Lock()
	defer serverLifeMu.Unlock()

	// 若之前自己开着服务，先停掉；此时端口是被我们自己释放的，值得等待复用。
	serverMu.Lock()
	old := serverInst
	wasRunning := old != nil
	serverInst = nil
	serverMu.Unlock()
	if old != nil {
		shutdownInstance(old)
	}

	ln, err := listenWithFallback(opts.Bind, opts.Port, 9, wasRunning)
	if err != nil {
		return 0, err
	}
	actualPort := uint16(ln.Addr().(*net.TCPAddr).Port)
	opts.Port = actualPort

	inst := &serverInstance{
		opts: opts,
		port: actualPort,
		bind: opts.Bind,
	}
	inst.srv = &http.Server{Handler: newServerHandler(inst)}

	serverMu.Lock()
	serverInst = inst
	serverMu.Unlock()

	go func() {
		if err := inst.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			// 只有自己仍是当前实例时才清除，避免旧实例退出时误清新实例。
			serverMu.Lock()
			if serverInst == inst {
				serverInst = nil
			}
			serverMu.Unlock()
		}
	}()
	return actualPort, nil
}

// shutdownInstance 在生命周期互斥内调用，但调用时绝不持有 serverMu，
// 也不依赖 handler 的计数锁；超时或错误只影响本次优雅等待，不会重置/错乱计数。
func shutdownInstance(inst *serverInstance) {
	if inst == nil || inst.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
	defer cancel()
	_ = inst.srv.Shutdown(ctx)
}

// listenWithFallback 绑定端口。
// retryPort=true（重启自己的服务）时先在本端口多等一会儿，覆盖 Shutdown 后的 TIME_WAIT；
// retryPort=false（首次启动）时直接顺延，避免端口真被别的程序占用时白等。
func listenWithFallback(bind string, port uint16, maxTries int, retryPort bool) (net.Listener, error) {
	bind = strings.TrimSpace(bind)
	if bind == "" {
		bind = "127.0.0.1"
	}
	if strings.HasPrefix(bind, "[") && strings.HasSuffix(bind, "]") {
		bind = strings.TrimSuffix(strings.TrimPrefix(bind, "["), "]")
	}
	listen := func(p int) (net.Listener, error) {
		return net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(p)))
	}
	var lastErr error
	if retryPort {
		for i := 0; i < 20; i++ {
			ln, err := listen(int(port))
			if err == nil {
				return ln, nil
			}
			lastErr = err
			time.Sleep(50 * time.Millisecond)
		}
	} else {
		ln, err := listen(int(port))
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
		ln, err := listen(p)
		if err == nil {
			return ln, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("绑定 %s:%d 失败（已尝试 %d 个端口）: %v", bind, port, maxTries+1, lastErr)
}

func StopServer() {
	serverLifeMu.Lock()
	defer serverLifeMu.Unlock()

	serverMu.Lock()
	inst := serverInst
	serverInst = nil
	serverMu.Unlock()
	if inst != nil {
		// 先摘除当前实例再等待它排空；等待期间不持有 serverMu，handler 可正常完成并递减自身计数。
		shutdownInstance(inst)
	}
}

func IsServerRunning() (bool, uint16, string) {
	serverMu.Lock()
	defer serverMu.Unlock()
	if serverInst == nil {
		return false, 0, ""
	}
	return true, serverInst.port, serverInst.bind
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONRPCError(w http.ResponseWriter, status int, id interface{}, code int, message string) {
	writeJSON(w, status, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]interface{}{
			"code":    code,
			"message": message,
		},
	})
}

func isAllowedLoopbackHost(hostport string) bool {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return false
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
	}
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func isAllowedOrigin(origin, requestHost string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return strings.EqualFold(u.Host, strings.TrimSpace(requestHost))
}

func requestOriginAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	return isAllowedOrigin(origins[0], r.Host)
}

func newServerHandler(inst *serverInstance) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status": "ok", "server": "a2amcp-tester", "version": currentVersion,
			"port": inst.port, "bind": inst.bind,
		})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		handleMCPRequest(inst, w, r)
	})

	loopback := isLoopbackBind(inst.bind)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if loopback && !isAllowedLoopbackHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "forbidden_host", "message": "Host 不被允许，仅接受 localhost、127.0.0.1 或 ::1",
			})
			return
		}
		if !requestOriginAllowed(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "forbidden_origin", "message": "Origin 不被允许，仅接受与请求 Host 同源的浏览器请求",
			})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func handleMCPRequest(inst *serverInstance, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "本服务只实现请求-响应式 POST /mcp"})
		return
	}

	// 鉴权：常量时间比较，不记录 Token。
	if inst.opts.Token != "" {
		auth := r.Header.Get("Authorization")
		expected := "Bearer " + inst.opts.Token
		if subtle.ConstantTimeCompare([]byte(auth), []byte(expected)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "需要 Authorization: Bearer <token>"})
			return
		}
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{
			"error": "unsupported_media_type", "message": "Content-Type 必须为 application/json",
		})
		return
	}

	// 并发限制：每个实例独立 CAS 计数，超限返回 503。
	limit := int64(inst.opts.MaxConcurrent)
	if limit <= 0 {
		limit = defaultMaxConcurrent
	}
	for {
		cur := inst.inFlight.Load()
		if cur >= limit {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "busy", "message": "并发已满，请稍后重试"})
			return
		}
		if inst.inFlight.CompareAndSwap(cur, cur+1) {
			break
		}
	}
	defer inst.inFlight.Add(-1)

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, jsonRPCParseError, "read error")
		return
	}
	if len(body) > maxRequestBodyBytes {
		writeJSONRPCError(w, http.StatusRequestEntityTooLarge, nil, jsonRPCInvalidRequest, "request too large（上限 8MiB）")
		return
	}

	raw, err := decodeJSONValue(body)
	if err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, jsonRPCParseError, "parse error")
		return
	}
	obj, ok := raw.(map[string]interface{})
	if !ok {
		writeJSONRPCError(w, http.StatusBadRequest, nil, jsonRPCInvalidRequest, "invalid request: JSON-RPC 请求必须是对象")
		return
	}

	idVal, hasID := obj["id"]
	if hasID && !isValidRPCID(idVal) {
		writeJSONRPCError(w, http.StatusBadRequest, nil, jsonRPCInvalidRequest, "invalid request: id 必须是 string、number 或 null")
		return
	}

	methodVal, hasMethod := obj["method"]
	method, methodOK := methodVal.(string)
	if !hasMethod || !methodOK || strings.TrimSpace(method) == "" {
		var errID interface{}
		if hasID {
			errID = idVal
		}
		writeJSONRPCError(w, http.StatusBadRequest, errID, jsonRPCInvalidRequest, "invalid request: method 必须是非空字符串")
		return
	}
	// MCP-Protocol-Version：客户端在后续请求中携带时必须属于服务端支持集合，否则 400。
	requestedVersion := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
	if requestedVersion != "" {
		cfg, _ := LoadConfig()
		versions := DefaultVersions()
		if cfg != nil && len(cfg.ProtocolVersions) > 0 {
			versions = cfg.ProtocolVersions
		}
		supported := false
		for _, v := range versions {
			if v == requestedVersion {
				supported = true
				break
			}
		}
		if !supported {
			var errID interface{}
			if hasID {
				errID = idVal
			}
			writeJSONRPCError(w, http.StatusBadRequest, errID, jsonRPCInvalidRequest, "unsupported MCP-Protocol-Version: "+requestedVersion)
			return
		}
	}

	var params map[string]interface{}
	if rawParams, exists := obj["params"]; exists && rawParams != nil {
		pm, ok := rawParams.(map[string]interface{})
		if !ok {
			if !hasID {
				// 通知（无 id）无论成功失败都不返回响应体。
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				return
			}
			writeJSONRPCError(w, http.StatusOK, idVal, jsonRPCInvalidParams, "invalid params: params 必须是对象")
			return
		}
		params = pm
	}

	if !hasID {
		// 通知：只处理协议通知，不执行 tools/call 等有副作用的请求方法，也不返回响应体。
		switch method {
		case "notifications/initialized", "notifications/cancelled":
			_, _ = dispatch(method, params)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, err := dispatch(method, params)
	if err != nil {
		code := jsonRPCInternalError
		message := err.Error()
		var re *rpcError
		if errors.As(err, &re) {
			code = re.Code
			message = re.Message
		}
		writeJSONRPCError(w, http.StatusOK, idVal, code, message)
		return
	}
	if method == "initialize" {
		if rm, ok := result.(map[string]interface{}); ok {
			if pv, ok := rm["protocolVersion"].(string); ok && pv != "" {
				w.Header().Set("MCP-Protocol-Version", pv)
			}
		}
	} else if requestedVersion != "" {
		w.Header().Set("MCP-Protocol-Version", requestedVersion)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      idVal,
		"result":  result,
	})
}

func decodeJSONValue(body []byte) (interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw interface{}
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("多个 JSON 值")
		}
		return nil, err
	}
	return raw, nil
}

func isValidRPCID(id interface{}) bool {
	switch id.(type) {
	case nil, string, json.Number, float64:
		return true
	default:
		return false
	}
}

func dispatch(method string, params map[string]interface{}) (interface{}, error) {
	switch method {
	case "initialize":
		cfg, _ := LoadConfig()
		versions := DefaultVersions()
		if cfg != nil && len(cfg.ProtocolVersions) > 0 {
			versions = cfg.ProtocolVersions
		}
		if len(versions) == 0 {
			versions = DefaultVersions()
		}
		version := versions[0]
		if params != nil {
			if v, ok := params["protocolVersion"].(string); ok {
				for _, ver := range versions {
					if ver == v {
						version = v
						break
					}
				}
			}
		}
		return map[string]interface{}{
			"protocolVersion": version,
			"capabilities":    map[string]interface{}{"tools": map[string]bool{"listChanged": false}},
			"serverInfo":      map[string]string{"name": "a2amcp-tester", "version": currentVersion},
			"instructions":    "A2AMCP 测试工具内置 MCP Server：可远程触发 MCP / A2A 测试与断言，导出 HTML 报告。",
		}, nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	case "ping":
		return map[string]interface{}{}, nil
	case "tools/list":
		return map[string]interface{}{"tools": toolsSpec()}, nil
	case "tools/call":
		if params == nil {
			return nil, rpcErrorf(jsonRPCInvalidParams, "invalid params: tools/call 缺少 params")
		}
		name, ok := params["name"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, rpcErrorf(jsonRPCInvalidParams, "invalid params: tools/call 的 name 必须是非空字符串")
		}
		args := map[string]interface{}{}
		if rawArgs, exists := params["arguments"]; exists && rawArgs != nil {
			m, ok := rawArgs.(map[string]interface{})
			if !ok {
				return nil, rpcErrorf(jsonRPCInvalidParams, "invalid params: tools/call 的 arguments 必须是对象")
			}
			if m != nil {
				args = m
			}
		}
		text, err := callTool(name, args)
		if err != nil {
			var re *rpcError
			if errors.As(err, &re) {
				return nil, re
			}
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
		return nil, rpcErrorf(jsonRPCMethodNotFound, "未实现的方法: %s", method)
	}
}

func toolsSpec() []map[string]interface{} {
	strProp := map[string]interface{}{"type": "string"}
	objProp := map[string]interface{}{"type": "object"}
	outProp := map[string]interface{}{"type": "string", "description": "仅允许报告目录下文件名或相对子路径"}
	return []map[string]interface{}{
		{"name": "list_targets", "description": "列出配置中的 MCP / A2A 目标", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}},
		{"name": "check_mcp", "description": "测试并断言一个 MCP Server", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"name": strProp, "url": strProp, "token": strProp}}},
		{"name": "check_a2a", "description": "测试并断言一个 A2A Agent", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"name": strProp, "url": strProp, "token": strProp}}},
		{"name": "call_mcp_tool", "description": "试调用 MCP 工具（tools/call）", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"name": strProp, "url": strProp, "tool": strProp, "arguments": objProp}}},
		{"name": "run_all", "description": "批量测试全部目标", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}},
		{"name": "export_report", "description": "批量测试并导出 HTML 报告（out 仅允许报告目录下文件名或相对子路径）", "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"out": outProp}}},
	}
}

func callTool(name string, args map[string]interface{}) (string, error) {
	if err := checkBuiltinToolAllowed(name); err != nil {
		return "", err
	}
	switch name {
	case "list_targets":
		return listTargets(), nil
	case "check_mcp":
		url, auth := resolveMCP(args)
		cfg, _ := LoadConfig()
		versions := DefaultVersions()
		if cfg != nil && len(cfg.ProtocolVersions) > 0 {
			versions = cfg.ProtocolVersions
		}
		r := TestMCP(url, auth, "auto", versions)
		var exp *ExpectConfig
		if cfg != nil {
			for _, s := range cfg.MCPServers {
				if s.URL == url {
					exp = s.Expect
					break
				}
			}
		}
		ApplyMCPExpectations(&r, exp)
		return r.FormatReport(), nil
	case "check_a2a":
		url, auth := resolveA2A(args)
		r := TestA2A(url, auth)
		cfg, _ := LoadConfig()
		var exp *ExpectConfig
		if cfg != nil {
			for _, a := range cfg.A2AAgents {
				if a.URL == url {
					exp = a.Expect
					break
				}
			}
		}
		ApplyA2AExpectations(&r, exp)
		return r.FormatReport(), nil
	case "call_mcp_tool":
		url, auth := resolveMCP(args)
		tool, ok := args["tool"].(string)
		if !ok || strings.TrimSpace(tool) == "" {
			return "", rpcErrorf(jsonRPCInvalidParams, "invalid params: call_mcp_tool 的 tool 必须是非空字符串")
		}
		if strings.TrimSpace(url) == "" {
			return "", rpcErrorf(jsonRPCInvalidParams, "invalid params: call_mcp_tool 需要 name 或 url 指定目标")
		}
		toolArgs := map[string]interface{}{}
		if rawArgs, exists := args["arguments"]; exists && rawArgs != nil {
			m, ok := rawArgs.(map[string]interface{})
			if !ok {
				return "", rpcErrorf(jsonRPCInvalidParams, "invalid params: call_mcp_tool 的 arguments 必须是对象")
			}
			if m != nil {
				toolArgs = m
			}
		}
		return CallTool(url, auth, tool, toolArgs)
	case "run_all":
		return runAllSummary(), nil
	case "export_report":
		out := ""
		if raw, exists := args["out"]; exists && raw != nil {
			s, ok := raw.(string)
			if !ok {
				return "", rpcErrorf(jsonRPCInvalidParams, "invalid params: export_report 的 out 必须是字符串")
			}
			out = s
		}
		path, err := resolveReportPath(out)
		if err != nil {
			return "", rpcErrorf(jsonRPCInvalidParams, "invalid params: %v", err)
		}
		entries := runAllEntries()
		if err := WriteHTML(path, "A2AMCP 批量测试报告", entries); err != nil {
			return "", fmt.Errorf("写入报告失败: %v", err)
		}
		pass := 0
		for _, e := range entries {
			if e.Connected {
				pass++
			}
		}
		return fmt.Sprintf("报告已生成: %s\n共 %d 项，通过 %d", path, len(entries), pass), nil
	default:
		return "", rpcErrorf(jsonRPCInvalidParams, "未知工具: %s", name)
	}
}

// checkBuiltinToolAllowed 对会触发网络测试/外部工具调用/写报告的内置工具执行生产环境保护。
// list_targets 是只读操作，不在此列。生产环境中的测试必须在 GUI 中逐个二次确认，
// 不能通过可能暴露给其他 Agent 的内置 MCP Server 绕过确认。
func checkBuiltinToolAllowed(name string) error {
	switch name {
	case "check_mcp", "check_a2a", "call_mcp_tool", "run_all", "export_report":
	default:
		return nil
	}
	cfg, cfgErr := LoadConfig()
	if cfgErr != "" {
		return rpcErrorf(jsonRPCInternalError, "配置加载失败，拒绝执行内置工具: %s", cfgErr)
	}
	if cfg != nil && cfg.IsProd() {
		return rpcErrorf(-32001, "当前为生产环境（profile=%s），内置 MCP Server 禁止自动执行测试/工具调用；请在 GUI 中手动操作并二次确认", cfg.Profile)
	}
	return nil
}

// resolveReportPath 把 export_report 的 out 限制在 ReportDir() 内。
// 空 out 使用默认报告路径；非空 out 只接受报告目录下的相对路径/文件名。
func resolveReportPath(out string) (string, error) {
	reportDir := ReportDir()
	reportDirAbs, err := filepath.Abs(reportDir)
	if err != nil {
		return "", fmt.Errorf("无法解析报告目录: %v", err)
	}
	if out == "" {
		p := DefaultReportPath()
		pAbs, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("无法解析默认报告路径: %v", err)
		}
		if !pathWithinDir(reportDirAbs, pAbs) {
			return "", fmt.Errorf("默认报告路径不在报告目录内")
		}
		return p, nil
	}
	if strings.ContainsRune(out, 0) {
		return "", fmt.Errorf("out 包含非法字符")
	}
	if isAbsolutePathAnyOS(out) {
		return "", fmt.Errorf("out 必须是报告目录下的相对路径，不能是绝对路径")
	}
	if hasParentTraversal(out) {
		return "", fmt.Errorf("out 不能包含目录穿越（..）")
	}
	cleaned := filepath.Clean(out)
	if cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) || hasParentTraversal(cleaned) {
		return "", fmt.Errorf("out 必须是报告目录下的文件名或相对子路径")
	}
	candidateAbs := filepath.Join(reportDirAbs, cleaned)
	if !pathWithinDir(reportDirAbs, candidateAbs) {
		return "", fmt.Errorf("out 不能超出报告目录")
	}
	// 拒绝路径中任何已存在的符号链接（包括父目录），避免通过链接逃逸出报告目录。
	if hasSymlinkComponent(reportDirAbs, candidateAbs) {
		return "", fmt.Errorf("out 不能指向符号链接或经过符号链接目录")
	}
	return filepath.Join(reportDir, cleaned), nil
}

// hasSymlinkComponent 检查 candidateAbs 相对 baseAbs 的每一级已存在路径是否为符号链接。
func hasSymlinkComponent(baseAbs, candidateAbs string) bool {
	rel, err := filepath.Rel(baseAbs, candidateAbs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	cur := baseAbs
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return false // 更深的路径尚不存在，不可能已是符号链接
			}
			return true // 无法确认时保守拒绝
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func pathWithinDir(dirAbs, candidateAbs string) bool {
	rel, err := filepath.Rel(dirAbs, candidateAbs)
	if err != nil || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	// 在非 Windows 平台上 filepath 只认 '/'，这里把反斜杠前缀也当作越界处理。
	if strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, `..\`) {
		return false
	}
	return true
}

func hasParentTraversal(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

func isAbsolutePathAnyOS(p string) bool {
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return true
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	// Windows 盘符绝对/驱动器相对路径（如 C:\...、C:/...、C:foo）在其他平台也拒绝。
	if len(p) >= 2 && p[1] == ':' {
		c := p[0]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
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
		ApplyMCPExpectations(&r, s.Expect)
		entries = append(entries, MCPReportEntry(s.Name, s.URL, &r))
	}
	for _, a := range cfg.A2AAgents {
		r := TestA2A(a.URL, a.Auth.BearerHeader())
		ApplyA2AExpectations(&r, a.Expect)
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
	pass, warn, fail, unverified := 0, 0, 0, 0
	for _, e := range entries {
		switch EntryVerdict(e) {
		case VerdictPass:
			pass++
		case VerdictWarn:
			warn++
		case VerdictUnverified:
			unverified++
		default:
			fail++
		}
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("批量结果: %d 项（通过 %d / 警告 %d / 失败 %d / 未验证 %d）\n", len(entries), pass, warn, fail, unverified))
	for _, e := range entries {
		v := EntryVerdict(e)
		status := VerdictIcon(v)
		b.WriteString(fmt.Sprintf("[%s] %s %s — %s（%d ms）\n",
			status+" "+VerdictLabel(v), e.Kind, e.Name, e.URL, e.LatencyMs))
	}
	return b.String()
}
