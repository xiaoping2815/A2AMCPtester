package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sort"
	"strings"
	"time"
)

const MCPClientName = "A2AMCP-Tester"
const MCPClientVersion = currentVersion

const (
	maxMCPResponseBytes int64 = 16 << 20 // 16 MiB：非 SSE 响应体 / 整个 SSE 响应流上限
	maxMCPEventBytes    int64 = 16 << 20 // SSE 单个事件上限
)

type ToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type ResourceInfo struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type PromptInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type MCPResult struct {
	Connected          bool           `json:"connected"`
	NegotiatedVersion  string         `json:"negotiated_version"`
	AutoDetected       bool           `json:"auto_detected"`
	ServerName         string         `json:"server_name"`
	ServerVersion      string         `json:"server_version"`
	ServerInstructions string         `json:"server_instructions"`
	Capabilities       []string       `json:"capabilities"`
	Tools              []ToolInfo     `json:"tools"`
	Resources          []ResourceInfo `json:"resources"`
	Prompts            []PromptInfo   `json:"prompts"`
	PageCount          int            `json:"page_count"`
	LatencyMs          uint64         `json:"latency_ms"`
	Log                []string       `json:"log"`
	Verdict            string         `json:"verdict,omitempty"`
	Checks             []ExpectCheck  `json:"checks,omitempty"`
}

func truncate(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// ─── 公共读取 / JSON-RPC 校验辅助 ───────────────────────────────────────

// readLimitedBody 读取至多 max 字节；超过上限或读取失败都返回 error。
func readLimitedBody(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("响应体超过大小上限 %d 字节", max)
	}
	return data, nil
}

func mediaTypeOf(contentType string) string {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return ""
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return strings.ToLower(mt)
	}
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func isJSONNull(raw []byte) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// formatRPCError 把 JSON-RPC error 对象转成可读文本；保留消息与 code。
func formatRPCError(raw []byte) string {
	var obj struct {
		Code    interface{} `json:"code"`
		Message string      `json:"message"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Message != "" {
		if obj.Code != nil {
			return fmt.Sprintf("%s (code %v)", obj.Message, obj.Code)
		}
		return obj.Message
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "null"
	}
	return truncate(s, 300)
}

// rpcIDMatches 只接受数值型 id（响应可写 1 或 1.0），且必须等于请求 id。
func rpcIDMatches(raw json.RawMessage, expected int) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return false
	}
	if n, ok := v.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return i == int64(expected)
		}
		if f, err := n.Float64(); err == nil {
			return f == float64(expected)
		}
	}
	return false
}

// ─── MCP Streamable HTTP 传输 ────────────────────────────────────────────

type mcpHTTPError struct {
	StatusCode int
	Header     http.Header
	Body       string
}

func (e *mcpHTTPError) Error() string {
	if strings.TrimSpace(e.Body) != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, truncate(e.Body, 300))
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

type mcpConn struct {
	client          *http.Client
	url             string
	authHeader      string
	sessionID       string
	protocolVersion string
}

func (c *mcpConn) newRequest(payload []byte) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}
	if c.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	if c.protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocolVersion)
	}
	return req, nil
}

// parseMCPResponse 解析一个 JSON-RPC 消息。
// 返回 matched=true 表示这是 id 匹配的响应；此时若协议字段/error/result 不合法，err 非 nil。
// 非匹配的消息（通知、服务端请求、其他 id 的响应）返回 matched=false, err=nil，供 SSE 继续读取。
func parseMCPResponse(raw []byte, expectedID int) (matched bool, result map[string]interface{}, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, nil, fmt.Errorf("响应为空")
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return false, nil, fmt.Errorf("响应解析失败: %w", err)
	}
	if env == nil {
		return false, nil, fmt.Errorf("响应不是 JSON 对象")
	}
	// 带 method 的是服务端通知/请求，不是本次请求的响应。
	if _, hasMethod := env["method"]; hasMethod {
		return false, nil, nil
	}
	idRaw, hasID := env["id"]
	if !hasID || !rpcIDMatches(idRaw, expectedID) {
		return false, nil, nil
	}
	matched = true
	var version string
	if rawVersion, ok := env["jsonrpc"]; !ok || json.Unmarshal(rawVersion, &version) != nil || version != "2.0" {
		return true, nil, fmt.Errorf("JSON-RPC 响应缺少有效的 jsonrpc 2.0 字段")
	}
	if errRaw, ok := env["error"]; ok && !isJSONNull(errRaw) {
		return true, nil, fmt.Errorf("服务器返回 JSON-RPC 错误: %s", formatRPCError(errRaw))
	}
	resRaw, ok := env["result"]
	if !ok || isJSONNull(resRaw) {
		return true, nil, fmt.Errorf("JSON-RPC 响应缺少 result")
	}
	var res map[string]interface{}
	if err := json.Unmarshal(resRaw, &res); err != nil || res == nil {
		if err != nil {
			return true, nil, fmt.Errorf("JSON-RPC result 不是合法对象: %v", err)
		}
		return true, nil, fmt.Errorf("JSON-RPC result 必须是非 null 对象")
	}
	return true, res, nil
}

// readMCPSSEResponse 用 bufio 增量读取 SSE，找到匹配 id 的响应立刻返回。
// 返回时调用方的 defer 会关闭响应体，不会等待长连接 EOF。
func readMCPSSEResponse(body io.Reader, expectedID int) (map[string]interface{}, error) {
	br := bufio.NewReaderSize(io.LimitReader(body, maxMCPResponseBytes+1), 64*1024)
	var total, eventBytes int64
	var dataLines []string

	dispatch := func() (map[string]interface{}, bool, error) {
		if len(dataLines) == 0 {
			eventBytes = 0
			return nil, false, nil
		}
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		eventBytes = 0
		if strings.TrimSpace(data) == "" || strings.TrimSpace(data) == "[DONE]" {
			return nil, false, nil
		}
		matched, result, err := parseMCPResponse([]byte(data), expectedID)
		if err != nil {
			return nil, false, err
		}
		if matched {
			return result, true, nil
		}
		return nil, false, nil
	}

	for {
		chunk, readErr := br.ReadString('\n')
		if len(chunk) > 0 {
			total += int64(len(chunk))
			if total > maxMCPResponseBytes {
				return nil, fmt.Errorf("SSE 响应流超过大小上限 %d 字节", maxMCPResponseBytes)
			}
			eventBytes += int64(len(chunk))
			if eventBytes > maxMCPEventBytes {
				return nil, fmt.Errorf("SSE 事件超过大小上限 %d 字节", maxMCPEventBytes)
			}
			line := strings.TrimSuffix(chunk, "\n")
			line = strings.TrimSuffix(line, "\r")
			switch {
			case line == "":
				result, matched, derr := dispatch()
				if derr != nil {
					return nil, derr
				}
				if matched {
					return result, nil
				}
			case strings.HasPrefix(line, ":"):
				// SSE 注释/心跳，忽略。
			default:
				field, value := line, ""
				if i := strings.IndexByte(line, ':'); i >= 0 {
					field = line[:i]
					value = line[i+1:]
					if strings.HasPrefix(value, " ") {
						value = value[1:]
					}
				}
				if field == "data" {
					dataLines = append(dataLines, value)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if total > maxMCPResponseBytes {
					return nil, fmt.Errorf("SSE 响应流超过大小上限 %d 字节", maxMCPResponseBytes)
				}
				// 容忍流在最后一个事件后直接 EOF（缺少结尾空行）。
				result, matched, derr := dispatch()
				if derr != nil {
					return nil, derr
				}
				if matched {
					return result, nil
				}
				return nil, fmt.Errorf("SSE 流已结束，但未收到匹配 id=%d 的 JSON-RPC 响应", expectedID)
			}
			return nil, fmt.Errorf("读取 SSE 响应失败: %w", readErr)
		}
	}
}

// doRPC 发送一条带 id 的 JSON-RPC 请求并按 Content-Type 解码 JSON / SSE 响应。
// 返回响应头（用于读取 Mcp-Session-Id）。
func (c *mcpConn) doRPC(payload []byte, expectedID int) (map[string]interface{}, http.Header, error) {
	req, err := c.newRequest(payload)
	if err != nil {
		return nil, nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, readErr := readLimitedBody(resp.Body, maxMCPResponseBytes)
		text := string(body)
		if readErr != nil {
			text = fmt.Sprintf("(读取错误响应失败: %v)", readErr)
		}
		return nil, resp.Header, &mcpHTTPError{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: text}
	}

	mediaType := mediaTypeOf(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		result, err := readMCPSSEResponse(resp.Body, expectedID)
		if err != nil {
			return nil, resp.Header, err
		}
		return result, resp.Header, nil
	}

	body, err := readLimitedBody(resp.Body, maxMCPResponseBytes)
	if err != nil {
		return nil, resp.Header, fmt.Errorf("读取响应失败: %w", err)
	}
	matched, result, err := parseMCPResponse(body, expectedID)
	if err != nil {
		return nil, resp.Header, err
	}
	if !matched {
		return nil, resp.Header, fmt.Errorf("响应缺少匹配的 JSON-RPC id（期望 %d）", expectedID)
	}
	return result, resp.Header, nil
}

// sendInitialized 发送 notifications/initialized，携带会话头与协商版本。
func (c *mcpConn) sendInitialized() error {
	notifBody, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0", "method": "notifications/initialized", "params": map[string]interface{}{},
	})
	if err != nil {
		return fmt.Errorf("编码 initialized 通知失败: %w", err)
	}
	req, err := c.newRequest(notifBody)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("通知请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := readLimitedBody(resp.Body, maxMCPResponseBytes)
		text := string(body)
		if readErr != nil {
			text = fmt.Sprintf("(读取错误响应失败: %v)", readErr)
		}
		return &mcpHTTPError{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: text}
	}
	// 200：部分服务器会回 JSON；SSE 的通知响应没有可匹配 id，读完头即关闭避免阻塞。
	mediaType := mediaTypeOf(resp.Header.Get("Content-Type"))
	if mediaType == "text/event-stream" {
		return nil
	}
	body, err := readLimitedBody(resp.Body, maxMCPResponseBytes)
	if err != nil {
		return fmt.Errorf("读取通知响应失败: %w", err)
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("通知响应无法解析: %w", err)
	}
	if env == nil {
		return fmt.Errorf("通知响应不是 JSON 对象")
	}
	if errRaw, ok := env["error"]; ok && !isJSONNull(errRaw) {
		return fmt.Errorf("通知返回 JSON-RPC 错误: %s", formatRPCError(errRaw))
	}
	return nil
}

// endSession 尽力发送 DELETE 终止会话；失败不影响测试结论，且有较短超时。
func (c *mcpConn) endSession() {
	if c.sessionID == "" || strings.TrimSpace(c.url) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.url, nil)
	if err != nil {
		return
	}
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}
	req.Header.Set("Mcp-Session-Id", c.sessionID)
	if c.protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocolVersion)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
}

// negotiateMCP 按 tryList 依次 initialize，并只接受服务器返回的、
// 非空且属于 supported 的 protocolVersion。成功后就绪的会话/版本写入 conn。
func negotiateMCP(conn *mcpConn, tryList, supported []string, logf func(format string, args ...interface{})) (map[string]interface{}, error) {
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	supportSet := map[string]bool{}
	for _, v := range supported {
		if strings.TrimSpace(v) != "" {
			supportSet[v] = true
		}
	}
	var reasons []string
	attempted := false
	for _, ver := range tryList {
		if strings.TrimSpace(ver) == "" {
			continue
		}
		attempted = true
		logf("尝试协议版本: %s", ver)
		conn.sessionID = ""
		conn.protocolVersion = ""
		initReq := map[string]interface{}{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]interface{}{
				"protocolVersion": ver,
				"capabilities":    map[string]interface{}{},
				"clientInfo":      map[string]string{"name": MCPClientName, "version": MCPClientVersion},
			},
		}
		payload, err := json.Marshal(initReq)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: 编码 initialize 请求失败: %v", ver, err))
			logf("  编码 initialize 请求失败: %v", err)
			continue
		}
		resultObj, header, err := conn.doRPC(payload, 1)
		if err != nil {
			var httpErr *mcpHTTPError
			if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden) {
				// 鉴权失败时不必再试其它协议版本；由调用方输出 OAuth 提示。
				return nil, err
			}
			logf("  %v", err)
			reasons = append(reasons, fmt.Sprintf("%s: %v", ver, err))
			continue
		}
		rawVersion, hasVersion := resultObj["protocolVersion"]
		if !hasVersion {
			logf("协议版本校验失败: 服务器响应缺少 protocolVersion")
			reasons = append(reasons, fmt.Sprintf("%s: 响应缺少 protocolVersion", ver))
			continue
		}
		serverVersion, ok := rawVersion.(string)
		if !ok {
			logf("协议版本校验失败: protocolVersion 不是字符串")
			reasons = append(reasons, fmt.Sprintf("%s: protocolVersion 不是字符串", ver))
			continue
		}
		serverVersion = strings.TrimSpace(serverVersion)
		if serverVersion == "" {
			logf("协议版本校验失败: 服务器返回空的 protocolVersion")
			reasons = append(reasons, fmt.Sprintf("%s: 服务器返回空的 protocolVersion", ver))
			continue
		}
		if !supportSet[serverVersion] {
			logf("协议版本不兼容: 服务器返回 %q，不在客户端支持集合 %v 中", serverVersion, supported)
			reasons = append(reasons, fmt.Sprintf("%s: 服务器返回不支持的协议版本 %q", ver, serverVersion))
			continue
		}
		sessionID := strings.TrimSpace(header.Get("Mcp-Session-Id"))
		conn.sessionID = sessionID
		conn.protocolVersion = serverVersion
		logf("初始化成功（协商版本: %s）", serverVersion)
		return resultObj, nil
	}
	if !attempted {
		logf("没有可尝试的协议版本")
		return nil, fmt.Errorf("没有可尝试的协议版本")
	}
	if len(reasons) > 0 {
		return nil, fmt.Errorf("初始化失败: %s", reasons[len(reasons)-1])
	}
	return nil, fmt.Errorf("初始化失败")
}

func dedupeVersions(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		if strings.TrimSpace(v) == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// ─── 核心测试 ──────────────────────────────────────────────────────────

func TestMCP(url, authHeader, versionPref string, versions []string) MCPResult {
	start := time.Now()
	versionPref = strings.TrimSpace(versionPref)
	auto := versionPref == "" || versionPref == "auto"
	result := MCPResult{AutoDetected: auto}

	if strings.TrimSpace(url) == "" {
		result.Log = append(result.Log, "URL 为空")
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	// 与 A2A 客户端一致：跨源或 HTTPS→HTTP 降级重定向时移除 Authorization。
	client := newA2AClient(30 * time.Second)

	var tryList []string
	var supported []string
	if auto {
		base := versions
		if len(base) == 0 {
			base = DefaultVersions()
		}
		tryList = dedupeVersions(base)
		if len(tryList) == 0 {
			tryList = dedupeVersions(DefaultVersions())
		}
		supported = tryList
	} else {
		tryList = []string{versionPref}
		supported = []string{versionPref}
	}

	conn := &mcpConn{client: client, url: url, authHeader: authHeader}
	logf := func(format string, args ...interface{}) {
		result.Log = append(result.Log, fmt.Sprintf(format, args...))
	}
	resultObj, err := negotiateMCP(conn, tryList, supported, logf)
	if err != nil {
		var httpErr *mcpHTTPError
		if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden) {
			challenge := httpErr.Header.Get("WWW-Authenticate")
			metaURL := parseResourceMetadata(challenge)
			if authHeader == "" {
				if metaURL != "" {
					result.Log = append(result.Log, "❗ 需要 OAuth 授权（HTTP 401）")
					result.Log = append(result.Log, "   resource_metadata: "+metaURL)
					result.Log = append(result.Log, "   该服务是 OAuth 保护的 MCP，请先在界面点「OAuth 授权」完成登录")
				} else {
					result.Log = append(result.Log, "❗ 需要鉴权（HTTP 401），但未提供 resource_metadata")
					result.Log = append(result.Log, "   请在配置中填写 Bearer Token，或尝试 OAuth 授权")
				}
			} else {
				result.Log = append(result.Log, fmt.Sprintf("HTTP %d：凭据被拒绝（token 可能已过期）", httpErr.StatusCode))
				if metaURL != "" {
					result.Log = append(result.Log, "   可重新执行 OAuth 授权刷新凭据")
				}
			}
		} else {
			result.Log = append(result.Log, "初始化失败，未建立有效的 MCP 会话")
		}
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	// 这里协议版本已经由 negotiateMCP 校验通过，才标记连接成功。
	result.Connected = true
	result.NegotiatedVersion = conn.protocolVersion
	if si, ok := resultObj["serverInfo"].(map[string]interface{}); ok {
		if n, ok := si["name"].(string); ok {
			result.ServerName = n
		}
		if v, ok := si["version"].(string); ok {
			result.ServerVersion = v
		}
	}
	if ins, ok := resultObj["instructions"].(string); ok {
		result.ServerInstructions = ins
	}
	if caps, ok := resultObj["capabilities"].(map[string]interface{}); ok {
		for k := range caps {
			result.Capabilities = append(result.Capabilities, k)
		}
		sort.Strings(result.Capabilities)
	}
	defer conn.endSession()

	// notifications/initialized
	if err := conn.sendInitialized(); err != nil {
		result.Log = append(result.Log, fmt.Sprintf("❌ notifications/initialized 失败: %v", err))
		result.Connected = false
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	// 按 capabilities 决定是否拉取；未声明的能力不调用对应 list。
	declared := func(cap string) bool {
		for _, c := range result.Capabilities {
			if c == cap {
				return true
			}
		}
		return false
	}
	hasTools := declared("tools")
	hasResources := declared("resources")
	hasPrompts := declared("prompts")

	failList := func(method string, err error) MCPResult {
		result.Log = append(result.Log, fmt.Sprintf("❌ %s 失败: %v", method, err))
		result.Connected = false
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	if hasTools {
		if err := listAll(conn, "tools/list", 10, "tools", &result); err != nil {
			return failList("tools/list", err)
		}
	} else {
		result.Log = append(result.Log, "服务器未声明 tools 能力，跳过 tools/list")
	}
	if hasResources {
		if err := listAll(conn, "resources/list", 20, "resources", &result); err != nil {
			return failList("resources/list", err)
		}
	}
	if hasPrompts {
		if err := listAll(conn, "prompts/list", 30, "prompts", &result); err != nil {
			return failList("prompts/list", err)
		}
	}

	result.Log = append(result.Log, fmt.Sprintf("汇总: 工具 %d / 资源 %d / 提示 %d / 分页 %d 次",
		len(result.Tools), len(result.Resources), len(result.Prompts), result.PageCount))

	result.LatencyMs = uint64(time.Since(start).Milliseconds())
	return result
}

func listAll(conn *mcpConn, method string, baseID int, key string, result *MCPResult) error {
	var cursor string
	for page := 0; page < 20; page++ {
		params := map[string]interface{}{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		id := baseID + page
		reqBody, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			msg := fmt.Sprintf("%s 请求编码失败: %v", method, err)
			result.Log = append(result.Log, msg)
			return fmt.Errorf("%s", msg)
		}
		resultObj, _, err := conn.doRPC(reqBody, id)
		if err != nil {
			result.Log = append(result.Log, fmt.Sprintf("%s 请求失败: %v", method, err))
			return err
		}
		rawArr, exists := resultObj[key]
		if !exists {
			msg := fmt.Sprintf("%s 响应缺少 %q 数组字段", method, key)
			result.Log = append(result.Log, msg)
			return fmt.Errorf("%s", msg)
		}
		arr, ok := rawArr.([]interface{})
		if !ok {
			msg := fmt.Sprintf("%s 响应的 %q 字段不是数组", method, key)
			result.Log = append(result.Log, msg)
			return fmt.Errorf("%s", msg)
		}
		for _, item := range arr {
			m, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			desc, _ := m["description"].(string)
			switch method {
			case "tools/list":
				result.Tools = append(result.Tools, ToolInfo{Name: name, Description: desc})
			case "resources/list":
				uri, _ := m["uri"].(string)
				result.Resources = append(result.Resources, ResourceInfo{URI: uri, Name: name, Description: desc})
			default:
				result.Prompts = append(result.Prompts, PromptInfo{Name: name, Description: desc})
			}
		}
		result.PageCount++

		if c, ok := resultObj["nextCursor"].(string); ok && c != "" {
			cursor = c
		} else {
			return nil
		}
	}
	result.Log = append(result.Log, fmt.Sprintf("%s 超过 20 页，已停止翻页", method))
	return nil
}

// ─── 试调用工具 ──────────────────────────────────────────────────────────

func extractToolResult(resultObj map[string]interface{}) (string, error) {
	var texts []string
	if content, ok := resultObj["content"].([]interface{}); ok {
		for _, item := range content {
			if m, ok := item.(map[string]interface{}); ok {
				if t, ok := m["text"].(string); ok && t != "" {
					texts = append(texts, t)
				}
			}
		}
	}
	if isErr, _ := resultObj["isError"].(bool); isErr {
		msg := strings.Join(texts, "\n")
		if msg == "" {
			if raw, err := json.Marshal(resultObj); err == nil {
				msg = string(raw)
			} else {
				msg = fmt.Sprintf("%v", resultObj)
			}
		}
		return "", fmt.Errorf("工具调用返回错误（isError=true）: %s", msg)
	}
	if len(texts) > 0 {
		return strings.Join(texts, "\n"), nil
	}
	raw, err := json.Marshal(resultObj)
	if err != nil {
		return "", fmt.Errorf("工具结果序列化失败: %w", err)
	}
	return string(raw), nil
}

func CallTool(url, authHeader, tool string, args map[string]interface{}) (string, error) {
	if strings.TrimSpace(url) == "" {
		return "", fmt.Errorf("URL 为空")
	}
	if strings.TrimSpace(tool) == "" {
		return "", fmt.Errorf("工具名不能为空")
	}
	client := newA2AClient(60 * time.Second)
	conn := &mcpConn{client: client, url: url, authHeader: authHeader}

	// 必须先 initialize（自动版本回退）并发送 initialized 通知，再 tools/call。
	versions := dedupeVersions(DefaultVersions())
	_, err := negotiateMCP(conn, versions, versions, nil)
	if err != nil {
		return "", fmt.Errorf("MCP 初始化失败: %w", err)
	}
	defer conn.endSession()

	if err := conn.sendInitialized(); err != nil {
		return "", fmt.Errorf("发送 initialized 通知失败: %w", err)
	}

	reqBody, err := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0", "id": 999, "method": "tools/call",
		"params": map[string]interface{}{"name": tool, "arguments": args},
	})
	if err != nil {
		return "", fmt.Errorf("编码 tools/call 请求失败: %w", err)
	}
	resultObj, _, err := conn.doRPC(reqBody, 999)
	if err != nil {
		return "", fmt.Errorf("tools/call 失败: %w", err)
	}
	return extractToolResult(resultObj)
}

func (r *MCPResult) FormatReport() string {
	var b strings.Builder
	if r.Connected {
		det := "自动识别"
		if !r.AutoDetected {
			det = "手动指定"
		}
		b.WriteString(fmt.Sprintf("✅ 连接成功\n协议版本: %s (%s)\n服务器: %s %s\n耗时: %d ms\n",
			r.NegotiatedVersion, det, r.ServerName, r.ServerVersion, r.LatencyMs))
		if r.ServerInstructions != "" {
			b.WriteString(fmt.Sprintf("说明: %s\n", truncate(r.ServerInstructions, 200)))
		}
		if len(r.Capabilities) > 0 {
			b.WriteString(fmt.Sprintf("声明能力: %s\n", strings.Join(r.Capabilities, ", ")))
		}
		b.WriteString(fmt.Sprintf("\n📋 工具 (%d):\n", len(r.Tools)))
		for _, t := range r.Tools {
			b.WriteString(fmt.Sprintf("  • %s — %s\n", t.Name, truncate(t.Description, 120)))
		}
		if len(r.Tools) == 0 {
			b.WriteString("  (无)\n")
		}
		b.WriteString(fmt.Sprintf("\n📚 资源 (%d):\n", len(r.Resources)))
		for _, res := range r.Resources {
			label := res.URI
			if res.Name != "" {
				label = fmt.Sprintf("%s (%s)", res.Name, res.URI)
			}
			b.WriteString(fmt.Sprintf("  • %s — %s\n", label, truncate(res.Description, 120)))
		}
		if len(r.Resources) == 0 {
			b.WriteString("  (无)\n")
		}
		b.WriteString(fmt.Sprintf("\n📝 提示 (%d):\n", len(r.Prompts)))
		for _, p := range r.Prompts {
			b.WriteString(fmt.Sprintf("  • %s — %s\n", p.Name, truncate(p.Description, 120)))
		}
		if len(r.Prompts) == 0 {
			b.WriteString("  (无)\n")
		}
	} else {
		b.WriteString("❌ 连接失败\n")
	}

	if r.Connected {
		b.WriteString("\n结论: ✅ 连接成功\n")
	} else {
		b.WriteString("\n结论: ❌ 连接失败\n")
	}
	if r.Verdict != "" {
		b.WriteString(FormatVerdictSection(r.Verdict, r.Checks))
	}

	if len(r.Log) > 0 {
		b.WriteString("\n── 日志 ──\n")
		for _, l := range r.Log {
			b.WriteString(fmt.Sprintf("  %s\n", l))
		}
	}
	return b.String()
}
