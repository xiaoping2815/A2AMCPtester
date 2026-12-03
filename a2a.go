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

var CARD_PATHS = [2]string{"/.well-known/agent-card.json", "/.well-known/agent.json"}

type SkillInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type A2AResult struct {
	Connected          bool        `json:"connected"`
	CardURL            string      `json:"card_url"`
	AgentName          string      `json:"agent_name"`
	AgentDescription   string      `json:"agent_description"`
	AgentVersion       string      `json:"agent_version"`
	AgentURL           string      `json:"agent_url"`
	ProtocolVersion    string      `json:"protocol_version"`
	PreferredTransport  string      `json:"preferred_transport"`
	Capabilities       string      `json:"capabilities"`
	SecuritySchemes    []string    `json:"security_schemes"`
	Skills             []SkillInfo `json:"skills"`
	MessageSent        bool        `json:"message_sent"`
	MessageResponse    string      `json:"message_response"`
	StreamingSupported bool        `json:"streaming_supported"`
	StreamingTest      string      `json:"streaming_test"`
	StreamStates       []string    `json:"stream_states"`
	TaskID             string      `json:"task_id"`
	TaskState          string      `json:"task_state"`
	LatencyMs          uint64      `json:"latency_ms"`
	Log                []string    `json:"log"`
}

func TestA2A(baseURL, authHeader string) A2AResult {
	start := time.Now()
	result := A2AResult{}
	client := &http.Client{Timeout: 30 * time.Second}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		result.Log = append(result.Log, "URL 为空")
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	var card map[string]interface{}
	for _, path := range CARD_PATHS {
		url := base + path
		result.Log = append(result.Log, fmt.Sprintf("尝试获取 Agent Card: %s", url))
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Accept", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  连接失败: %v", err))
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			result.Log = append(result.Log, fmt.Sprintf("  HTTP %d", resp.StatusCode))
			continue
		}
		if err := json.Unmarshal(body, &card); err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  解析失败: %v", err))
			continue
		}
		result.CardURL = url
		result.Log = append(result.Log, "  ✅ Agent Card 解析成功")
		break
	}

	if card == nil {
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	result.Connected = true
	result.AgentName = strOr(card["name"], "未知")
	result.AgentDescription = strOr(card["description"], "")
	result.AgentVersion = strOr(card["version"], "")
	result.ProtocolVersion = strOr(card["protocolVersion"], strOr(card["protocol_version"], ""))
	result.PreferredTransport = strOr(card["preferredTransport"], "")
	result.AgentURL = strOr(card["url"], base)

	// securitySchemes
	if ss, ok := card["securitySchemes"].(map[string]interface{}); ok {
		for k := range ss {
			result.SecuritySchemes = append(result.SecuritySchemes, k)
		}
	}
	if sec, ok := card["security"].([]interface{}); ok {
		for _, item := range sec {
			if m, ok := item.(map[string]interface{}); ok {
				for k := range m {
					found := false
					for _, s := range result.SecuritySchemes {
						if s == k { found = true; break }
					}
					if !found {
						result.SecuritySchemes = append(result.SecuritySchemes, k)
					}
				}
			}
		}
	}

	// capabilities
	var caps []string
	if capObj, ok := card["capabilities"].(map[string]interface{}); ok {
		if b, _ := capObj["streaming"].(bool); b {
			caps = append(caps, "流式")
			result.StreamingSupported = true
		}
		if b, _ := capObj["pushNotifications"].(bool); b {
			caps = append(caps, "推送通知")
		}
		if b, _ := capObj["extendedAgentCard"].(bool); b {
			caps = append(caps, "扩展卡片")
		}
	}
	result.Capabilities = strings.Join(caps, ", ")
	if result.Capabilities == "" {
		result.Capabilities = "基础"
	}

	// skills
	if skills, ok := card["skills"].([]interface{}); ok {
		for _, s := range skills {
			if m, ok := s.(map[string]interface{}); ok {
				result.Skills = append(result.Skills, SkillInfo{
					ID:          strOr(m["id"], ""),
					Name:        strOr(m["name"], ""),
					Description: strOr(m["description"], ""),
				})
			}
		}
	}

	// message/send
	endpoint := strings.TrimRight(result.AgentURL, "/")
	result.Log = append(result.Log, fmt.Sprintf("JSON-RPC 端点: %s", endpoint))
	msg := buildMessage("Hello, please confirm you are available.")
	if err := rpcPost(client, endpoint, authHeader, "message/send", map[string]interface{}{"message": msg}, &result); err == nil {
		result.MessageSent = true
		result.Log = append(result.Log, "  ✅ message/send 成功")
	}

	// message/stream
	if result.StreamingSupported {
		result.Log = append(result.Log, "尝试 message/stream ...")
		text, states, taskID, err := rpcStream(client, endpoint, authHeader, "message/stream", map[string]interface{}{"message": buildMessage("Please respond with a short greeting.")})
		if err != nil {
			result.StreamingTest = fmt.Sprintf("失败: %v", err)
			result.Log = append(result.Log, fmt.Sprintf("  ❌ %s", err))
		} else {
			if text == "" {
				result.StreamingTest = fmt.Sprintf("已建立 SSE，状态序列 %s", strings.Join(states, " → "))
			} else {
				result.StreamingTest = fmt.Sprintf("文本: %s", truncate(text, 200))
			}
			result.StreamStates = states
			if result.TaskID == "" {
				result.TaskID = taskID
			}
			result.Log = append(result.Log, fmt.Sprintf("  ✅ %s", result.StreamingTest))
		}
	}

	result.LatencyMs = uint64(time.Since(start).Milliseconds())
	return result
}

func (r *A2AResult) FormatReport() string {
	var b strings.Builder
	if r.Connected {
		b.WriteString("✅ Agent Card 获取成功\n")
		b.WriteString(fmt.Sprintf("卡片地址: %s\n名称: %s\n", r.CardURL, r.AgentName))
		if r.AgentDescription != "" {
			b.WriteString(fmt.Sprintf("描述: %s\n", truncate(r.AgentDescription, 160)))
		}
		b.WriteString(fmt.Sprintf("版本: %s\n服务地址: %s\n", r.AgentVersion, r.AgentURL))
		if r.ProtocolVersion != "" {
			b.WriteString(fmt.Sprintf("协议版本: %s\n", r.ProtocolVersion))
		}
		if r.PreferredTransport != "" {
			b.WriteString(fmt.Sprintf("传输: %s\n", r.PreferredTransport))
		}
		b.WriteString(fmt.Sprintf("能力: %s\n耗时: %d ms\n", r.Capabilities, r.LatencyMs))
		if len(r.SecuritySchemes) > 0 {
			b.WriteString(fmt.Sprintf("安全声明: %s\n", strings.Join(r.SecuritySchemes, ", ")))
		}
		b.WriteString(fmt.Sprintf("\n🛠️ 技能 (%d):\n", len(r.Skills)))
		for _, s := range r.Skills {
			if s.ID == "" {
				b.WriteString(fmt.Sprintf("  • %s — %s\n", s.Name, truncate(s.Description, 100)))
			} else {
				b.WriteString(fmt.Sprintf("  • %s [%s] — %s\n", s.Name, s.ID, truncate(s.Description, 100)))
			}
		}
		if len(r.Skills) == 0 {
			b.WriteString("  (无)\n")
		}
		b.WriteString("\n💬 message/send: ")
		if r.MessageSent {
			b.WriteString("成功\n")
		} else {
			b.WriteString("未执行或失败\n")
		}
		if r.MessageResponse != "" {
			b.WriteString(fmt.Sprintf("  响应: %s\n", truncate(r.MessageResponse, 400)))
		}
		if r.TaskID != "" {
			b.WriteString(fmt.Sprintf("  Task ID: %s\n", r.TaskID))
			if r.TaskState != "" {
				b.WriteString(fmt.Sprintf("  Task 状态: %s\n", r.TaskState))
			}
		}
		if r.StreamingTest != "" {
			b.WriteString(fmt.Sprintf("\n📡 message/stream: %s\n", r.StreamingTest))
			if len(r.StreamStates) > 0 {
				b.WriteString(fmt.Sprintf("  状态序列: %s\n", strings.Join(r.StreamStates, " → ")))
			}
		}
	} else {
		b.WriteString("❌ Agent Card 获取失败\n")
	}

	if r.Connected {
		b.WriteString("\n结论: ✅ 卡片获取成功\n")
	} else {
		b.WriteString("\n结论: ❌ 卡片获取失败\n")
	}

	if len(r.Log) > 0 {
		b.WriteString("\n── 日志 ──\n")
		for _, l := range r.Log {
			b.WriteString(fmt.Sprintf("  %s\n", l))
		}
	}
	return b.String()
}

// ─── JSON-RPC helpers ───────────────────────────────────────────────────

func rpcPost(client *http.Client, url, authHeader, method string, params map[string]interface{}, result *A2AResult) error {
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ %v", err))
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ HTTP %d: %s", resp.StatusCode, truncate(string(respBody), 200)))
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ 解析失败: %v", err))
		return err
	}
	if errObj, ok := parsed["error"]; ok {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ %v", errObj))
		return fmt.Errorf("%v", errObj)
	}
	resultObj, _ := parsed["result"].(map[string]interface{})
	if resultObj == nil {
		resultObj, _ = parsed["result"].(map[string]interface{})
	}
	// extract text from message/artifacts/task
	result.MessageResponse = collectText(resultObj)
	if t, ok := resultObj["task"].(map[string]interface{}); ok {
		result.TaskID = strOr(t["id"], "")
		if s, ok := t["status"].(map[string]interface{}); ok {
			if st, ok := s["state"].(string); ok {
				result.TaskState = st
			}
		}
	}
	return nil
}

func rpcStream(client *http.Client, url, authHeader, method string, params map[string]interface{}) (string, []string, string, error) {
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var text strings.Builder
	var states []string
	var taskID string
	for _, line := range strings.Split(string(respBody), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(data), &parsed); err != nil {
			continue
		}
		if errObj, ok := parsed["error"]; ok {
			return "", nil, "", fmt.Errorf("%v", errObj)
		}
		resultObj, _ := parsed["result"].(map[string]interface{})
		if resultObj == nil {
			continue
		}
		text.WriteString(collectText(resultObj))
		if t, ok := resultObj["task"].(map[string]interface{}); ok {
			st := ""
			if s, ok := t["status"].(map[string]interface{}); ok {
				if v, ok := s["state"].(string); ok {
					st = v
				}
			}
			if st != "" && (len(states) == 0 || states[len(states)-1] != st) {
				states = append(states, st)
			}
			if taskID == "" {
				taskID = strOr(t["id"], "")
			}
		}
	}
	return text.String(), states, taskID, nil
}

func collectText(v map[string]interface{}) string {
	var texts []string
	// message.parts[].text
	if m, ok := v["message"].(map[string]interface{}); ok {
		collectMessageText(m, &texts)
	}
	// artifacts[].parts[].text
	if arts, ok := v["artifacts"].([]interface{}); ok {
		for _, a := range arts {
			if m, ok := a.(map[string]interface{}); ok {
				collectMessageText(m, &texts)
			}
		}
	}
	// task.message / task.status.message / task.artifacts
	if t, ok := v["task"].(map[string]interface{}); ok {
		if m, ok := t["message"].(map[string]interface{}); ok {
			collectMessageText(m, &texts)
		}
		if s, ok := t["status"].(map[string]interface{}); ok {
			if m, ok := s["message"].(map[string]interface{}); ok {
				collectMessageText(m, &texts)
			}
		}
		if arts, ok := t["artifacts"].([]interface{}); ok {
			for _, a := range arts {
				if m, ok := a.(map[string]interface{}); ok {
					collectMessageText(m, &texts)
				}
			}
		}
	}
	// status.message
	if s, ok := v["status"].(map[string]interface{}); ok {
		if m, ok := s["message"].(map[string]interface{}); ok {
			collectMessageText(m, &texts)
		}
	}
	if len(texts) == 0 {
		if t, ok := v["text"].(string); ok {
			texts = append(texts, t)
		}
	}
	return strings.Join(texts, "")
}

func collectMessageText(v map[string]interface{}, texts *[]string) {
	parts, ok := v["parts"].([]interface{})
	if !ok {
		return
	}
	for _, p := range parts {
		if m, ok := p.(map[string]interface{}); ok {
			if t, ok := m["text"].(string); ok && t != "" {
				*texts = append(*texts, t)
			}
		}
	}
}

func buildMessage(text string) map[string]interface{} {
	return map[string]interface{}{
		"messageId": fmt.Sprintf("msg-%d", time.Now().UnixNano()),
		"role":      "user",
		"parts":     []map[string]string{{"kind": "text", "text": text}},
	}
}

func strOr(v interface{}, def string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return def
}
