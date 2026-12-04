package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const MCPClientName = "A2AMCP-Tester"
const MCPClientVersion = "0.7.0"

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
	Connected        bool     `json:"connected"`
	NegotiatedVersion string   `json:"negotiated_version"`
	AutoDetected     bool     `json:"auto_detected"`
	ServerName       string   `json:"server_name"`
	ServerVersion   string   `json:"server_version"`
	ServerInstructions string `json:"server_instructions"`
	Capabilities    []string `json:"capabilities"`
	Tools           []ToolInfo `json:"tools"`
	Resources       []ResourceInfo `json:"resources"`
	Prompts         []PromptInfo `json:"prompts"`
	PageCount       int      `json:"page_count"`
	LatencyMs       uint64   `json:"latency_ms"`
	Log             []string `json:"log"`
}

func truncate(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// ─── 核心测试 ──────────────────────────────────────────────────────────

func TestMCP(url, authHeader, versionPref string, versions []string) MCPResult {
	start := time.Now()
	result := MCPResult{AutoDetected: versionPref == "auto"}

	if strings.TrimSpace(url) == "" {
		result.Log = append(result.Log, "URL 为空")
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	client := &http.Client{Timeout: 30 * time.Second}

	var tryList []string
	if versionPref == "" || versionPref == "auto" {
		if len(versions) == 0 {
			tryList = DefaultVersions()
		} else {
			tryList = versions
		}
	} else {
		tryList = []string{versionPref}
	}
	// dedup
	seen := map[string]bool{}
	var deduped []string
	for _, v := range tryList {
		if !seen[v] {
			seen[v] = true
			deduped = append(deduped, v)
		}
	}
	tryList = deduped

	for _, ver := range tryList {
		result.Log = append(result.Log, fmt.Sprintf("尝试协议版本: %s", ver))
		initReq := map[string]interface{}{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]interface{}{
				"protocolVersion": ver,
				"capabilities":   map[string]interface{}{},
				"clientInfo":      map[string]string{"name": MCPClientName, "version": MCPClientVersion},
			},
		}
		body, _ := json.Marshal(initReq)
		req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}

		resp, err := client.Do(req)
		if err != nil {
			result.Log = append(result.Log, fmt.Sprintf("连接失败: %v", err))
			continue
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != 200 {
			if resp.StatusCode == 401 || resp.StatusCode == 403 {
				challenge := resp.Header.Get("WWW-Authenticate")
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
					result.Log = append(result.Log, fmt.Sprintf("HTTP %d：凭据被拒绝（token 可能已过期）", resp.StatusCode))
					if metaURL != "" {
						result.Log = append(result.Log, "   可重新执行 OAuth 授权刷新凭据")
					}
				}
				// 鉴权失败时不必再试其它协议版本，避免日志重复
				break
			}
			result.Log = append(result.Log, fmt.Sprintf("HTTP %d（该版本不被接受或鉴权失败）", resp.StatusCode))
			continue
		}

		var parsed map[string]interface{}
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			result.Log = append(result.Log, "响应解析失败（既非 JSON 也非 SSE）")
			continue
		}
		if errObj, ok := parsed["error"]; ok {
			result.Log = append(result.Log, fmt.Sprintf("服务器返回错误: %v", errObj))
			continue
		}
		resultObj, ok := parsed["result"].(map[string]interface{})
		if !ok {
			result.Log = append(result.Log, "响应中没有 result 字段")
			continue
		}

		result.Connected = true
		result.NegotiatedVersion = ver
		if v, ok := resultObj["protocolVersion"].(string); ok {
			result.NegotiatedVersion = v
		}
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
		}
		result.Log = append(result.Log, fmt.Sprintf("初始化成功（协商版本: %s）", result.NegotiatedVersion))
		break
	}

	if !result.Connected {
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	// notifications/initialized
	notifBody, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "method": "notifications/initialized", "params": map[string]interface{}{}})
	notifReq, _ := http.NewRequest("POST", url, bytes.NewReader(notifBody))
	notifReq.Header.Set("Content-Type", "application/json")
	notifReq.Header.Set("Accept", "application/json, text/event-stream")
	if authHeader != "" {
		notifReq.Header.Set("Authorization", authHeader)
	}
	if resp, err := client.Do(notifReq); err == nil {
		resp.Body.Close()
	}

	// 按 capabilities 决定是否拉取
	declared := func(cap string) bool {
		for _, c := range result.Capabilities {
			if c == cap {
				return true
			}
		}
		return false
	}
	hasTools := declared("tools") || len(result.Capabilities) == 0
	hasResources := declared("resources")
	hasPrompts := declared("prompts")

	if hasTools {
		listAll(client, url, authHeader, "tools/list", 10, "tools", &result)
	} else {
		result.Log = append(result.Log, "服务器未声明 tools 能力，跳过 tools/list")
	}
	if hasResources {
		listAll(client, url, authHeader, "resources/list", 20, "resources", &result)
	}
	if hasPrompts {
		listAll(client, url, authHeader, "prompts/list", 30, "prompts", &result)
	}

	result.Log = append(result.Log, fmt.Sprintf("汇总: 工具 %d / 资源 %d / 提示 %d / 分页 %d 次",
		len(result.Tools), len(result.Resources), len(result.Prompts), result.PageCount))

	result.LatencyMs = uint64(time.Since(start).Milliseconds())
	return result
}

func listAll(client *http.Client, url, authHeader, method string, baseID int, key string, result *MCPResult) {
	var cursor string
	for page := 0; page < 20; page++ {
		params := map[string]interface{}{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		reqBody, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": baseID + page, "method": method, "params": params})
		req, _ := http.NewRequest("POST", url, bytes.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			result.Log = append(result.Log, fmt.Sprintf("%s 请求失败: %v", method, err))
			return
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			result.Log = append(result.Log, fmt.Sprintf("%s 返回 HTTP %d", method, resp.StatusCode))
			return
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			result.Log = append(result.Log, fmt.Sprintf("%s 响应无法解析", method))
			return
		}
		if errObj, ok := parsed["error"]; ok {
			result.Log = append(result.Log, fmt.Sprintf("%s 返回错误: %v", method, errObj))
			return
		}
		resultObj, ok := parsed["result"].(map[string]interface{})
		if !ok {
			result.Log = append(result.Log, fmt.Sprintf("%s 无 result", method))
			return
		}
		if arr, ok := resultObj[key].([]interface{}); ok {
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
		}
		result.PageCount++

		if c, ok := resultObj["nextCursor"].(string); ok && c != "" {
			cursor = c
		} else {
			return
		}
	}
	result.Log = append(result.Log, fmt.Sprintf("%s 超过 20 页，已停止翻页", method))
}

// ─── 试调用工具 ──────────────────────────────────────────────────────────

func CallTool(url, authHeader, tool string, args map[string]interface{}) (string, error) {
	if strings.TrimSpace(url) == "" {
		return "", fmt.Errorf("URL 为空")
	}
	if strings.TrimSpace(tool) == "" {
		return "", fmt.Errorf("工具名不能为空")
	}
	client := &http.Client{Timeout: 60 * time.Second}
	reqBody, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0", "id": 999, "method": "tools/call",
		"params": map[string]interface{}{"name": tool, "arguments": args},
	})
	req, _ := http.NewRequest("POST", url, bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("响应无法解析: %s", truncate(string(body), 200))
	}
	if errObj, ok := parsed["error"]; ok {
		return "", fmt.Errorf("工具返回错误: %v", errObj)
	}
	resultObj, _ := parsed["result"].(map[string]interface{})
	if resultObj == nil {
		resultObj, _ = parsed["result"].(map[string]interface{})
	}
	// extract content[].text
	var texts []string
	if content, ok := resultObj["content"].([]interface{}); ok {
		for _, item := range content {
			if m, ok := item.(map[string]interface{}); ok {
				if t, ok := m["text"].(string); ok {
					texts = append(texts, t)
				}
			}
		}
	}
	if len(texts) > 0 {
		return strings.Join(texts, "\n"), nil
	}
	return string(body), nil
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

	if len(r.Log) > 0 {
		b.WriteString("\n── 日志 ──\n")
		for _, l := range r.Log {
			b.WriteString(fmt.Sprintf("  %s\n", l))
		}
	}
	return b.String()
}
