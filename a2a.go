package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var CARD_PATHS = [2]string{"/.well-known/agent-card.json", "/.well-known/agent.json"}

// a2aStreamTimeout 是 message/stream 整条 SSE 读取的总超时（可在测试中通过
// rpcStreamWithTimeout 注入更短的值，无需真实等待 30 秒）。
var a2aStreamTimeout = 30 * time.Second

const (
	maxA2ACardBytes     int64 = 4 << 20  // Agent Card 上限 4 MiB
	maxA2AResponseBytes int64 = 16 << 20 // 普通 JSON / 整个 SSE 响应流上限 16 MiB
	maxA2AEventBytes    int64 = 4 << 20  // 单个 SSE 事件上限 4 MiB
)

type SkillInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type A2AResult struct {
	Connected          bool          `json:"connected"`
	CardURL            string        `json:"card_url"`
	AgentName          string        `json:"agent_name"`
	AgentDescription   string        `json:"agent_description"`
	AgentVersion       string        `json:"agent_version"`
	AgentURL           string        `json:"agent_url"`
	ProtocolVersion    string        `json:"protocol_version"`
	PreferredTransport string        `json:"preferred_transport"`
	Capabilities       string        `json:"capabilities"`
	SecuritySchemes    []string      `json:"security_schemes"`
	Skills             []SkillInfo   `json:"skills"`
	MessageSent        bool          `json:"message_sent"`
	MessageResponse    string        `json:"message_response"`
	StreamingSupported bool          `json:"streaming_supported"`
	StreamingTest      string        `json:"streaming_test"`
	StreamStates       []string      `json:"stream_states"`
	TaskID             string        `json:"task_id"`
	TaskState          string        `json:"task_state"`
	LatencyMs          uint64        `json:"latency_ms"`
	Log                []string      `json:"log"`
	Verdict            string        `json:"verdict,omitempty"`
	Checks             []ExpectCheck `json:"checks,omitempty"`
}

// ─── 同源判定 / 凭据保护 ────────────────────────────────────────────────

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	as, bs := strings.ToLower(strings.TrimSpace(a.Scheme)), strings.ToLower(strings.TrimSpace(b.Scheme))
	if as == "" || as != bs {
		return false
	}
	ah, bh := a.Hostname(), b.Hostname()
	if ah == "" || bh == "" || !strings.EqualFold(ah, bh) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

// sameOriginStrings 解析失败一律视为不同源，避免把凭据发给畸形地址。
func sameOriginStrings(a, b string) bool {
	ua, err := url.Parse(strings.TrimSpace(a))
	if err != nil {
		return false
	}
	ub, err := url.Parse(strings.TrimSpace(b))
	if err != nil {
		return false
	}
	return sameOriginURL(ua, ub)
}

func isHTTPSDowngrade(base, target string) bool {
	ub, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	ut, err := url.Parse(strings.TrimSpace(target))
	if err != nil {
		return false
	}
	return strings.EqualFold(ub.Scheme, "https") && strings.EqualFold(ut.Scheme, "http")
}

// newA2AClient 在跟随重定向时再次检查同源性：跨源或 HTTPS→HTTP 降级时移除 Authorization。
func newA2AClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("重定向次数过多")
			}
			if len(via) > 0 && !sameOriginURL(via[0].URL, req.URL) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

// validateAgentCard 只接受非空 name，且至少存在可识别的 url / capabilities / skills 之一。
func validateAgentCard(card map[string]interface{}) error {
	if card == nil {
		return fmt.Errorf("卡片内容为空（null）")
	}
	name, ok := card["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return fmt.Errorf("缺少非空的 name 字段")
	}
	if u, ok := card["url"].(string); ok && strings.TrimSpace(u) != "" {
		return nil
	}
	if _, ok := card["capabilities"].(map[string]interface{}); ok {
		return nil
	}
	if _, ok := card["skills"].([]interface{}); ok {
		return nil
	}
	return fmt.Errorf("缺少可识别的 url / capabilities / skills 字段")
}

// ─── A2A 标准模型文本 / 元数据提取 ──────────────────────────────────────

func isTerminalA2AState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "completed", "failed", "canceled", "rejected":
		return true
	}
	return false
}

func isTaskLikeA2A(obj map[string]interface{}) bool {
	if _, ok := obj["status"].(map[string]interface{}); !ok {
		return false
	}
	if _, ok := obj["parts"].([]interface{}); ok {
		return false
	}
	if id, ok := obj["id"].(string); ok && id != "" {
		return true
	}
	if _, ok := obj["artifacts"].([]interface{}); ok {
		return true
	}
	return false
}

func isDirectMessageA2A(obj map[string]interface{}) bool {
	kind := strOr(obj["kind"], "")
	if kind == "message" {
		return true
	}
	if kind != "" {
		return false
	}
	if _, ok := obj["parts"].([]interface{}); !ok {
		return false
	}
	if _, ok := obj["task"].(map[string]interface{}); ok {
		return false
	}
	if _, ok := obj["status"].(map[string]interface{}); ok {
		return false
	}
	if _, ok := obj["artifacts"].([]interface{}); ok {
		return false
	}
	_, hasRole := obj["role"].(string)
	_, hasMsgID := obj["messageId"].(string)
	return hasRole || hasMsgID
}

// legacyWrapperMessage 判断旧包裹 {task?, message, artifacts?} 是否以完整 Message 结束。
func legacyWrapperMessage(obj map[string]interface{}, state string) bool {
	if state != "" && !isTerminalA2AState(state) {
		return false
	}
	msg, ok := obj["message"].(map[string]interface{})
	if !ok || msg == nil {
		return false
	}
	parts, ok := msg["parts"].([]interface{})
	if !ok || len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		if pm, ok := p.(map[string]interface{}); ok {
			if _, ok := pm["text"].(string); ok {
				return true
			}
		}
	}
	return false
}

// collectTextSegments 汇总文本片段并去重（同一段文本不会因同时出现在旧包裹的
// message 与 task.status.message 等位置而被重复拼接）。
func collectTextSegments(v map[string]interface{}) []string {
	if v == nil {
		return nil
	}
	texts := make([]string, 0, 4)
	seen := map[string]bool{}
	add := func(t string) {
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		texts = append(texts, t)
	}
	walkParts := func(m map[string]interface{}) {
		if m == nil {
			return
		}
		parts, ok := m["parts"].([]interface{})
		if !ok {
			return
		}
		for _, p := range parts {
			pm, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			if t, ok := pm["text"].(string); ok {
				add(t)
			}
		}
	}
	walkStatusMessage := func(s map[string]interface{}) {
		if s == nil {
			return
		}
		if m, ok := s["message"].(map[string]interface{}); ok {
			walkParts(m)
		}
	}
	walkArtifacts := func(raw interface{}) {
		arts, ok := raw.([]interface{})
		if !ok {
			return
		}
		for _, a := range arts {
			if am, ok := a.(map[string]interface{}); ok {
				walkParts(am)
			}
		}
	}
	var walkTask func(t map[string]interface{})
	walkTask = func(t map[string]interface{}) {
		if t == nil {
			return
		}
		walkParts(t)
		if m, ok := t["message"].(map[string]interface{}); ok {
			walkParts(m)
		}
		if s, ok := t["status"].(map[string]interface{}); ok {
			walkStatusMessage(s)
		}
		walkArtifacts(t["artifacts"])
		if a, ok := t["artifact"].(map[string]interface{}); ok {
			walkParts(a)
		}
	}

	kind := strOr(v["kind"], "")
	if kind == "task" || (kind == "" && isTaskLikeA2A(v)) {
		walkTask(v)
	} else {
		// 旧包裹 result.message
		if m, ok := v["message"].(map[string]interface{}); ok {
			walkParts(m)
		}
		// 顶层 parts：直接 Message / 直接 Artifact
		if kind == "message" || kind == "artifact" || kind == "" {
			walkParts(v)
		}
		// 单数 artifact.parts
		if a, ok := v["artifact"].(map[string]interface{}); ok {
			walkParts(a)
		}
		// 旧包裹 / Task 顶层 artifacts[].parts
		walkArtifacts(v["artifacts"])
		// 旧包裹 result.task
		if t, ok := v["task"].(map[string]interface{}); ok {
			walkTask(t)
		}
		// 顶层 status.message（TaskStatusUpdateEvent / 直接 Task / 旧包裹）
		if s, ok := v["status"].(map[string]interface{}); ok {
			walkStatusMessage(s)
		}
	}
	if len(texts) == 0 {
		if t, ok := v["text"].(string); ok {
			add(t)
		}
	}
	return texts
}

func collectText(v map[string]interface{}) string {
	return strings.Join(collectTextSegments(v), "")
}

// collectMessageText 保留旧辅助函数签名，单数 Message/Artifact 的 parts 提取。
func collectMessageText(v map[string]interface{}, texts *[]string) {
	if v == nil || texts == nil {
		return
	}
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

// extractA2AResultMeta 提取 taskId / status：直接 Task 用 id，直接状态/产物事件用
// 顶层 taskId，旧包裹用 task.id；状态优先取顶层 status.state，其次 task.status.state。
func extractA2AResultMeta(obj map[string]interface{}) (taskID, state string) {
	kind := strOr(obj["kind"], "")
	if kind == "task" || (kind == "" && isTaskLikeA2A(obj)) {
		taskID = strOr(obj["id"], "")
	}
	if taskID == "" {
		if id := strOr(obj["taskId"], ""); id != "" {
			taskID = id
		}
	}
	if taskID == "" {
		if t, ok := obj["task"].(map[string]interface{}); ok {
			taskID = strOr(t["id"], "")
		}
	}
	if taskID == "" {
		if m, ok := obj["message"].(map[string]interface{}); ok {
			taskID = strOr(m["taskId"], "")
		}
	}
	if s, ok := obj["status"].(map[string]interface{}); ok {
		state = strOr(s["state"], "")
	}
	if state == "" {
		if t, ok := obj["task"].(map[string]interface{}); ok {
			if s, ok := t["status"].(map[string]interface{}); ok {
				state = strOr(s["state"], "")
			}
		}
	}
	return taskID, state
}

// ─── 核心测试 ──────────────────────────────────────────────────────────

func TestA2A(baseURL, authHeader string) A2AResult {
	start := time.Now()
	result := A2AResult{}
	client := newA2AClient(30 * time.Second)
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		result.Log = append(result.Log, "URL 为空")
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	var card map[string]interface{}
	for _, path := range CARD_PATHS {
		cardURL := base + path
		result.Log = append(result.Log, fmt.Sprintf("尝试获取 Agent Card: %s", cardURL))
		req, err := http.NewRequest("GET", cardURL, nil)
		if err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  Agent Card 地址无效: %v", err))
			continue
		}
		req.Header.Set("Accept", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  连接失败: %v", err))
			continue
		}
		body, readErr := readLimitedBody(resp.Body, maxA2ACardBytes)
		resp.Body.Close()
		if readErr != nil {
			result.Log = append(result.Log, fmt.Sprintf("  读取 Agent Card 失败: %v", readErr))
			continue
		}
		if resp.StatusCode != 200 {
			result.Log = append(result.Log, fmt.Sprintf("  HTTP %d", resp.StatusCode))
			continue
		}
		var candidate map[string]interface{}
		if err := json.Unmarshal(body, &candidate); err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  解析失败: %v", err))
			continue
		}
		if err := validateAgentCard(candidate); err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  Agent Card 无效，继续尝试下一个路径: %v", err))
			continue
		}
		card = candidate
		result.CardURL = cardURL
		result.Log = append(result.Log, "  ✅ Agent Card 解析成功")
		break
	}

	if card == nil {
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	// 只有验证有效的 Agent Card 才标记 Connected。
	result.Connected = true
	result.AgentName = strOr(card["name"], "未知")
	result.AgentDescription = strOr(card["description"], "")
	result.AgentVersion = strOr(card["version"], "")
	result.ProtocolVersion = strOr(card["protocolVersion"], strOr(card["protocol_version"], ""))
	result.PreferredTransport = strings.TrimSpace(strOr(card["preferredTransport"], ""))
	agentURL := strings.TrimSpace(strOr(card["url"], base))
	if agentURL == "" {
		agentURL = base
	}
	result.AgentURL = agentURL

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
						if s == k {
							found = true
							break
						}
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

	if pv := result.ProtocolVersion; pv != "" && !strings.HasPrefix(pv, "0.3") {
		result.Log = append(result.Log, fmt.Sprintf("提示: Agent Card 协议版本 %s 非 v0.3，部分字段可能不兼容", pv))
	}

	// 非 JSONRPC 传输：卡片获取仍算成功，但跳过 JSON-RPC message 测试。
	if result.PreferredTransport != "" && !strings.EqualFold(result.PreferredTransport, "JSONRPC") {
		result.Log = append(result.Log, fmt.Sprintf("preferredTransport=%s 不是 JSONRPC，跳过 JSON-RPC message/send 与 message/stream 测试", result.PreferredTransport))
		result.LatencyMs = uint64(time.Since(start).Milliseconds())
		return result
	}

	endpoint := strings.TrimRight(result.AgentURL, "/")
	result.Log = append(result.Log, fmt.Sprintf("JSON-RPC 端点: %s", endpoint))

	// 凭据保护：只有端点与配置地址同源才附带 Authorization。
	rpcAuth := ""
	if !sameOriginStrings(base, endpoint) {
		if isHTTPSDowngrade(base, endpoint) {
			result.Log = append(result.Log, fmt.Sprintf("  ⚠️ 安全警告: JSON-RPC 端点 %s 发生 HTTPS→HTTP 降级（跨源），不发送 Authorization", endpoint))
		} else {
			result.Log = append(result.Log, fmt.Sprintf("  ⚠️ 安全警告: JSON-RPC 端点 %s 与配置地址跨源（不同源），不发送 Authorization", endpoint))
		}
	} else {
		rpcAuth = authHeader
	}

	// message/send
	msg := buildMessage("Hello, please confirm you are available.")
	if err := rpcPost(client, endpoint, rpcAuth, "message/send", map[string]interface{}{"message": msg}, &result); err == nil {
		result.MessageSent = true
		result.Log = append(result.Log, "  ✅ message/send 成功")
		// 异步 Task：继续 tasks/get 轮询到终态/人工处理/超时，避免把 working 当最终结果。
		state := normalizeA2AState(result.TaskState)
		if state != "" && !isTerminalA2AState(state) && !a2aStateNeedsExternalAction(state) && result.TaskID != "" {
			pollA2ATaskForTest(client, endpoint, rpcAuth, &result)
		}
	}

	// message/stream
	if result.StreamingSupported {
		result.Log = append(result.Log, "尝试 message/stream ...")
		text, states, taskID, err := rpcStream(client, endpoint, rpcAuth, "message/stream", map[string]interface{}{"message": buildMessage("Please respond with a short greeting.")})
		if err != nil {
			result.StreamingTest = fmt.Sprintf("失败: %v", err)
			result.Log = append(result.Log, fmt.Sprintf("  ❌ %v", err))
		} else {
			lastState := ""
			if len(states) > 0 {
				lastState = normalizeA2AState(states[len(states)-1])
			}
			if a2aStateIsFailure(lastState) {
				result.StreamingTest = fmt.Sprintf("失败: 流式任务终态 %s", states[len(states)-1])
				result.Log = append(result.Log, fmt.Sprintf("  ❌ %s", result.StreamingTest))
			} else if text == "" {
				result.StreamingTest = fmt.Sprintf("已建立 SSE，状态序列 %s", strings.Join(states, " → "))
			} else {
				result.StreamingTest = fmt.Sprintf("文本: %s", truncate(text, 200))
			}
			result.StreamStates = states
			if result.TaskID == "" {
				result.TaskID = taskID
			}
			if len(states) > 0 {
				last := states[len(states)-1]
				if result.TaskState == "" || !isTerminalA2AState(normalizeA2AState(result.TaskState)) {
					result.TaskState = last
				}
			}
			if !a2aStateIsFailure(lastState) {
				result.Log = append(result.Log, fmt.Sprintf("  ✅ %s", result.StreamingTest))
			}
		}
	}

	result.LatencyMs = uint64(time.Since(start).Milliseconds())
	return result
}

// pollA2ATaskForTest 在 A2A 协议测试中轮询异步任务，直到终态、需要人工处理或超时。
// 与对话链路的 sendA2AMessageContext 保持相同语义，但复用 TestA2A 的 client/result。
func pollA2ATaskForTest(client *http.Client, endpoint, rpcAuth string, result *A2AResult) {
	deadline := time.Now().Add(a2aTaskPollTimeout)
	interval := a2aTaskPollInterval
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	polls := 0
	for {
		if time.Now().After(deadline) {
			result.Log = append(result.Log, fmt.Sprintf("  ⚠️ 等待任务 %s 超时（最后状态: %s）", result.TaskID, result.TaskState))
			return
		}
		remaining := time.Until(deadline)
		wait := interval
		if wait > remaining {
			wait = remaining
		}
		if wait > 0 {
			time.Sleep(wait)
		}
		polls++
		var poll A2AResult
		if err := rpcPost(client, endpoint, rpcAuth, "tasks/get", map[string]interface{}{"id": result.TaskID}, &poll); err != nil {
			result.Log = append(result.Log, fmt.Sprintf("  ❌ tasks/get 失败: %v", err))
			return
		}
		if strings.TrimSpace(poll.MessageResponse) != "" {
			result.MessageResponse = strings.TrimSpace(poll.MessageResponse)
		}
		if poll.TaskID != "" {
			result.TaskID = poll.TaskID
		}
		if poll.TaskState != "" {
			result.TaskState = poll.TaskState
		}
		state := normalizeA2AState(result.TaskState)
		if isTerminalA2AState(state) || a2aStateNeedsExternalAction(state) {
			result.Log = append(result.Log, fmt.Sprintf("  tasks/get 轮询 %d 次后到达状态 %s", polls, result.TaskState))
			return
		}
	}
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

// ─── JSON-RPC helpers ───────────────────────────────────────────────────

// parseA2AResponse 严格校验 A2A 的 JSON-RPC 响应：jsonrpc=2.0、id 匹配、
// error 仅非 null 才算错误、result 必须存在且是非 null 对象。
func parseA2AResponse(raw []byte, expectedID int) (map[string]interface{}, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("响应为空")
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("响应解析失败: %w", err)
	}
	if env == nil {
		return nil, fmt.Errorf("响应不是 JSON 对象")
	}
	var version string
	if rawVersion, ok := env["jsonrpc"]; !ok || json.Unmarshal(rawVersion, &version) != nil || version != "2.0" {
		return nil, fmt.Errorf("JSON-RPC 响应缺少有效的 jsonrpc 2.0 字段")
	}
	idRaw, ok := env["id"]
	if !ok || !rpcIDMatches(idRaw, expectedID) {
		return nil, fmt.Errorf("JSON-RPC 响应 id 缺失或不匹配（期望 %d）", expectedID)
	}
	if errRaw, ok := env["error"]; ok && !isJSONNull(errRaw) {
		return nil, fmt.Errorf("服务器返回 JSON-RPC 错误: %s", formatRPCError(errRaw))
	}
	resRaw, ok := env["result"]
	if !ok || isJSONNull(resRaw) {
		return nil, fmt.Errorf("JSON-RPC 响应缺少 result")
	}
	var res map[string]interface{}
	if err := json.Unmarshal(resRaw, &res); err != nil {
		return nil, fmt.Errorf("JSON-RPC result 不是合法对象: %v", err)
	}
	if res == nil {
		return nil, fmt.Errorf("JSON-RPC result 必须是非 null 对象")
	}
	return res, nil
}

// rpcPost 的 authHeader 参数是调用方已经决定好的凭据（仅同源时才应非空）。
func rpcPost(client *http.Client, url, authHeader, method string, params map[string]interface{}, result *A2AResult) error {
	return rpcPostContext(context.Background(), client, url, authHeader, method, params, result)
}

// rpcPostContext 与 rpcPost 相同，但允许调用方通过 ctx 取消请求/轮询等待。
func rpcPostContext(ctx context.Context, client *http.Client, url, authHeader, method string, params map[string]interface{}, result *A2AResult) error {
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ 编码请求失败: %v", err))
		return fmt.Errorf("编码请求失败: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ 无效的 JSON-RPC 端点: %v", err))
		return fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ %v", err))
		return fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := readLimitedBody(resp.Body, maxA2AResponseBytes)
	if err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ 读取响应失败: %v", err))
		return fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode != 200 {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ HTTP %d: %s", resp.StatusCode, truncate(string(respBody), 200)))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	resultObj, err := parseA2AResponse(respBody, 1)
	if err != nil {
		result.Log = append(result.Log, fmt.Sprintf("  ❌ %v", err))
		return err
	}
	result.MessageResponse = collectText(resultObj)
	tid, state := extractA2AResultMeta(resultObj)
	if tid != "" {
		result.TaskID = tid
	}
	if state != "" {
		result.TaskState = state
	}
	return nil
}

func rpcStream(client *http.Client, url, authHeader, method string, params map[string]interface{}) (string, []string, string, error) {
	return rpcStreamWithTimeout(client, url, authHeader, method, params, a2aStreamTimeout)
}

// rpcStreamWithTimeout 用 bufio 增量解析 SSE：空行切事件、多行 data 以 \n 连接。
// 收到终态立即返回并关闭 body；超时/断流/EOF 未终态/无有效事件都返回 error。
// authHeader 同样是调用方已决定好的凭据。
func rpcStreamWithTimeout(client *http.Client, url, authHeader, method string, params map[string]interface{}, timeout time.Duration) (string, []string, string, error) {
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return "", nil, "", fmt.Errorf("编码请求失败: %w", err)
	}
	if timeout <= 0 {
		timeout = a2aStreamTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", nil, "", fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, "", fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		respBody, readErr := readLimitedBody(resp.Body, maxA2AResponseBytes)
		if readErr != nil {
			return "", nil, "", fmt.Errorf("HTTP %d（读取错误响应失败: %v）", resp.StatusCode, readErr)
		}
		return "", nil, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	ct := resp.Header.Get("Content-Type")
	if mediaTypeOf(ct) != "text/event-stream" {
		if strings.TrimSpace(ct) == "" {
			ct = "(空)"
		}
		return "", nil, "", fmt.Errorf("响应 Content-Type 不是 text/event-stream: %q", ct)
	}

	br := bufio.NewReaderSize(io.LimitReader(resp.Body, maxA2AResponseBytes+1), 64*1024)
	var total, eventBytes int64
	var dataLines []string
	var text strings.Builder
	var states []string
	var taskID string
	validEvents := 0
	seenText := map[string]bool{}

	appendText := func(obj map[string]interface{}) {
		for _, seg := range collectTextSegments(obj) {
			if seg == "" || seenText[seg] {
				continue
			}
			seenText[seg] = true
			text.WriteString(seg)
		}
	}

	// dispatch 消费当前事件，返回是否已收到终态事件。
	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			eventBytes = 0
			return false, nil
		}
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		eventBytes = 0
		if strings.TrimSpace(data) == "" || strings.TrimSpace(data) == "[DONE]" {
			return false, nil
		}
		resultObj, err := parseA2AResponse([]byte(data), 1)
		if err != nil {
			return false, err
		}
		validEvents++
		appendText(resultObj)
		tid, state := extractA2AResultMeta(resultObj)
		if tid != "" {
			taskID = tid
		}
		if state != "" && (len(states) == 0 || states[len(states)-1] != state) {
			states = append(states, state)
		}
		kind := strOr(resultObj["kind"], "")
		finalFlag, _ := resultObj["final"].(bool)
		terminal := finalFlag || isTerminalA2AState(state) || kind == "message"
		if !terminal && kind == "" {
			if isDirectMessageA2A(resultObj) || legacyWrapperMessage(resultObj, state) {
				terminal = true
			}
		}
		return terminal, nil
	}

	for {
		chunk, readErr := br.ReadString('\n')
		if len(chunk) > 0 {
			total += int64(len(chunk))
			if total > maxA2AResponseBytes {
				return text.String(), states, taskID, fmt.Errorf("SSE 响应流超过大小上限 %d 字节", maxA2AResponseBytes)
			}
			eventBytes += int64(len(chunk))
			if eventBytes > maxA2AEventBytes {
				return text.String(), states, taskID, fmt.Errorf("SSE 事件超过大小上限 %d 字节", maxA2AEventBytes)
			}
			line := strings.TrimSuffix(chunk, "\n")
			line = strings.TrimSuffix(line, "\r")
			switch {
			case line == "":
				terminal, derr := dispatch()
				if derr != nil {
					return text.String(), states, taskID, derr
				}
				if terminal {
					return text.String(), states, taskID, nil
				}
			case strings.HasPrefix(line, ":"):
				// 注释/心跳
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
				if total > maxA2AResponseBytes {
					return text.String(), states, taskID, fmt.Errorf("SSE 响应流超过大小上限 %d 字节", maxA2AResponseBytes)
				}
				terminal, derr := dispatch()
				if derr != nil {
					return text.String(), states, taskID, derr
				}
				if terminal {
					return text.String(), states, taskID, nil
				}
				if validEvents == 0 {
					return text.String(), states, taskID, fmt.Errorf("SSE 流已结束，未收到任何有效的 A2A 事件")
				}
				return text.String(), states, taskID, fmt.Errorf("SSE 流在终态事件之前中断（EOF），已收到 %d 个事件但未收到终态", validEvents)
			}
			return text.String(), states, taskID, fmt.Errorf("读取 SSE 流失败: %w", readErr)
		}
	}
}

func buildMessage(text string) map[string]interface{} {
	return map[string]interface{}{
		"kind":      "message",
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
