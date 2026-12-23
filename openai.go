package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// “大模型 → A2A 对话”：先调用 OpenAI 兼容的 /chat/completions 生成回答，
// 再把模型回答作为 A2A message/send 的消息转发给 Agent，并等待/轮询任务结果。

const (
	maxOpenAIChatBytes int64 = 8 << 20 // 大模型响应体上限 8 MiB
	openAIChatTimeout        = 120 * time.Second
)

// 以下变量供测试注入较短超时/间隔。
var (
	a2aMessageTimeout    = 120 * time.Second
	a2aTaskPollInterval  = 500 * time.Millisecond
	a2aTaskPollTimeout   = 90 * time.Second
	maxOpenAIHistoryTurn = 40
)

// ChatMessage 兼容 OpenAI messages 的角色/内容结构。
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// OpenAIChatResult 是一次大模型调用的结构化结果（不包含任何凭据）。
type OpenAIChatResult struct {
	Success          bool   `json:"success"`
	Content          string `json:"content"`
	Model            string `json:"model"`
	FinishReason     string `json:"finish_reason"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	ReasoningTokens  int    `json:"reasoning_tokens"`
	TotalTokens      int    `json:"total_tokens"`
	LatencyMs        uint64 `json:"latency_ms"`
	Error            string `json:"error,omitempty"`
}

// A2AMessageResult 是一次 A2A message/send（及可能的 tasks/get 轮询）的结构化结果。
type A2AMessageResult struct {
	Success   bool     `json:"success"`
	AgentName string   `json:"agent_name"`
	Endpoint  string   `json:"endpoint"`
	Response  string   `json:"response"`
	TaskID    string   `json:"task_id"`
	TaskState string   `json:"task_state"`
	LatencyMs uint64   `json:"latency_ms"`
	Log       []string `json:"log"`
	Error     string   `json:"error,omitempty"`
}

// ChatAndSendResult 是“大模型生成 → 转发 A2A”的完整结构化结果，供 GUI / 报告使用。
type ChatAndSendResult struct {
	Success        bool             `json:"success"`
	Stage          string           `json:"stage"` // done / llm / a2a
	Error          string           `json:"error,omitempty"`
	Prompt         string           `json:"prompt"`
	LLM            OpenAIChatResult `json:"llm"`
	A2A            A2AMessageResult `json:"a2a"`
	TotalLatencyMs uint64           `json:"total_latency_ms"`
}

// ─── OpenAI 兼容 /chat/completions ─────────────────────────────────────────

// resolveChatEndpoint 把 Base URL 规范化为 .../chat/completions。
// 允许 http://127.0.0.1 等本地 OpenAI 兼容服务，但拒绝非 http(s)、带 userinfo/query/fragment 的地址。
func resolveChatEndpoint(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", fmt.Errorf("Base URL 为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("Base URL 非法: %v", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("Base URL 必须以 http:// 或 https:// 开头")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("Base URL 缺少主机名")
	}
	if u.User != nil {
		return "", fmt.Errorf("Base URL 不允许携带用户名/密码")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("Base URL 不能包含查询参数或片段")
	}
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(strings.ToLower(p), "/chat/completions") {
		p += "/chat/completions"
	}
	u.Path = p
	u.RawPath = ""
	return u.String(), nil
}

// newOpenAIHTTPClient 禁止跨源重定向，避免把 API Key 带到其它主机或 HTTPS→HTTP 降级。
func newOpenAIHTTPClient(endpoint string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("重定向次数过多")
			}
			if len(via) > 0 && !sameOriginURL(via[0].URL, req.URL) {
				return fmt.Errorf("拒绝跨源重定向，避免泄露 API Key")
			}
			return nil
		},
	}
}

type openAIErrorObject struct {
	Message string      `json:"message"`
	Type    string      `json:"type"`
	Code    interface{} `json:"code"`
}

func parseOpenAIErrorMessage(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isJSONNull(trimmed) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj openAIErrorObject
	if json.Unmarshal(trimmed, &obj) == nil && strings.TrimSpace(obj.Message) != "" {
		if obj.Code != nil {
			return fmt.Sprintf("%s (code %v)", strings.TrimSpace(obj.Message), obj.Code)
		}
		return strings.TrimSpace(obj.Message)
	}
	return truncate(string(trimmed), 300)
}

func redactSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "***")
}

// ChatCompletion 调用 OpenAI 兼容的 chat/completions（非流式）。
// cfg.APIKey 支持明文、env:变量名、file:路径；环境变量/文件引用解析为空时直接报错，避免误发无鉴权请求。
func ChatCompletion(cfg OpenAIConfig, messages []ChatMessage) (OpenAIChatResult, error) {
	start := time.Now()
	var res OpenAIChatResult
	fail := func(err error) (OpenAIChatResult, error) {
		if err != nil {
			res.Error = err.Error()
		}
		res.LatencyMs = uint64(time.Since(start).Milliseconds())
		return res, err
	}

	endpoint, err := resolveChatEndpoint(cfg.BaseURL)
	if err != nil {
		return fail(err)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return fail(fmt.Errorf("模型名不能为空"))
	}
	if len(messages) == 0 {
		return fail(fmt.Errorf("消息列表不能为空"))
	}
	norm := make([]ChatMessage, 0, len(messages))
	for i, m := range messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system", "developer", "user", "assistant":
		default:
			return fail(fmt.Errorf("messages[%d] 的 role 非法: %q", i, m.Role))
		}
		norm = append(norm, ChatMessage{Role: role, Content: m.Content})
	}
	temp := float64(cfg.Temperature)
	if math.IsNaN(temp) || math.IsInf(temp, 0) || temp < 0 || temp > 2 {
		return fail(fmt.Errorf("temperature 必须在 0~2 之间"))
	}

	keyRef := strings.TrimSpace(cfg.APIKey)
	key := ""
	if keyRef != "" {
		key = strings.TrimSpace(ResolveSecret(keyRef))
		if key == "" {
			if strings.HasPrefix(keyRef, "env:") || strings.HasPrefix(keyRef, "file:") {
				return fail(fmt.Errorf("API Key 引用 %s 未解析到内容，请检查环境变量或密钥文件", keyRef))
			}
		}
	}

	payload := map[string]interface{}{
		"model":       model,
		"messages":    norm,
		"temperature": cfg.Temperature,
		"stream":      false,
	}
	if cfg.MaxTokens > 0 {
		payload["max_tokens"] = cfg.MaxTokens
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fail(fmt.Errorf("编码请求失败: %w", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), openAIChatTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fail(fmt.Errorf("构造请求失败: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "a2amcp-tester/"+currentVersion)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := newOpenAIHTTPClient(endpoint, openAIChatTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return fail(fmt.Errorf("请求大模型接口失败: %s", redactSecret(err.Error(), key)))
	}
	defer resp.Body.Close()
	respBody, readErr := readLimitedBody(resp.Body, maxOpenAIChatBytes)
	if readErr != nil {
		return fail(fmt.Errorf("读取大模型响应失败: %s", redactSecret(readErr.Error(), key)))
	}
	if resp.StatusCode != http.StatusOK {
		msg := ""
		var env struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(respBody, &env) == nil && len(env.Error) > 0 {
			msg = parseOpenAIErrorMessage(env.Error)
		}
		if msg == "" {
			msg = parseOpenAIErrorMessage(respBody)
		}
		if msg == "" {
			msg = "服务端未返回错误详情"
		}
		return fail(fmt.Errorf("大模型接口返回 HTTP %d: %s", resp.StatusCode, redactSecret(truncate(msg, 500), key)))
	}

	var parsed struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			Index        int    `json:"index"`
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens            int `json:"prompt_tokens"`
			CompletionTokens        int `json:"completion_tokens"`
			TotalTokens             int `json:"total_tokens"`
			CompletionTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fail(fmt.Errorf("大模型响应不是合法 JSON: %s", redactSecret(truncate(string(respBody), 200), key)))
	}
	if msg := parseOpenAIErrorMessage(parsed.Error); msg != "" {
		return fail(fmt.Errorf("大模型返回错误: %s", redactSecret(truncate(msg, 500), key)))
	}
	if len(parsed.Choices) == 0 {
		return fail(fmt.Errorf("大模型响应缺少 choices"))
	}
	choice := parsed.Choices[0]
	content := choice.Message.Content
	if strings.TrimSpace(content) == "" {
		reason := strings.TrimSpace(choice.FinishReason)
		if reason == "length" && parsed.Usage.CompletionTokensDetails.ReasoningTokens > 0 {
			return fail(fmt.Errorf("模型未返回正文：finish_reason=length，completion_tokens=%d 中有 %d 个 reasoning_tokens，请增大 max_tokens（如 512 或更高）或留空使用服务端默认值", parsed.Usage.CompletionTokens, parsed.Usage.CompletionTokensDetails.ReasoningTokens))
		}
		if reason == "" {
			reason = "未知"
		}
		return fail(fmt.Errorf("模型返回了空内容（finish_reason=%s）", reason))
	}
	res.Success = true
	res.Content = content
	res.Model = strings.TrimSpace(parsed.Model)
	if res.Model == "" {
		res.Model = model
	}
	res.FinishReason = strings.TrimSpace(choice.FinishReason)
	res.PromptTokens = parsed.Usage.PromptTokens
	res.CompletionTokens = parsed.Usage.CompletionTokens
	res.ReasoningTokens = parsed.Usage.CompletionTokensDetails.ReasoningTokens
	res.TotalTokens = parsed.Usage.TotalTokens
	res.LatencyMs = uint64(time.Since(start).Milliseconds())
	return res, nil
}

// ─── A2A message/send（支持异步任务轮询） ───────────────────────────────────

func normalizeA2AState(state string) string {
	s := strings.ToLower(strings.TrimSpace(state))
	return strings.TrimPrefix(s, "task_state_")
}

func a2aStateIsFailure(state string) bool {
	switch normalizeA2AState(state) {
	case "failed", "canceled", "cancelled", "rejected":
		return true
	}
	return false
}

func a2aStateNeedsExternalAction(state string) bool {
	switch normalizeA2AState(state) {
	case "input-required", "auth-required":
		return true
	}
	return false
}

// SendA2AMessage 发现 Agent Card、带上同源保护后的凭据发送 message/send；
// 若返回 submitted/working 等异步 Task 且带 task id，则按 tasks/get 轮询到终态。
func SendA2AMessage(baseURL, authHeader, text string) (A2AMessageResult, error) {
	start := time.Now()
	res := A2AMessageResult{Log: []string{}}
	fail := func(err error) (A2AMessageResult, error) {
		if err != nil {
			res.Error = err.Error()
		}
		res.LatencyMs = uint64(time.Since(start).Milliseconds())
		return res, err
	}
	if strings.TrimSpace(text) == "" {
		return fail(fmt.Errorf("发送给 A2A Agent 的消息内容为空"))
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return fail(fmt.Errorf("A2A Agent URL 为空"))
	}
	client := newA2AClient(a2aMessageTimeout)
	res.Log = append(res.Log, fmt.Sprintf("发现 Agent Card: %s", base))

	var card map[string]interface{}
	var cardLogs []string
	for _, p := range CARD_PATHS {
		cardURL := base + p
		req, err := http.NewRequest(http.MethodGet, cardURL, nil)
		if err != nil {
			cardLogs = append(cardLogs, fmt.Sprintf("  Agent Card 地址无效: %v", err))
			continue
		}
		req.Header.Set("Accept", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			cardLogs = append(cardLogs, fmt.Sprintf("  %s 连接失败: %v", p, err))
			continue
		}
		body, readErr := readLimitedBody(resp.Body, maxA2ACardBytes)
		resp.Body.Close()
		if readErr != nil {
			cardLogs = append(cardLogs, fmt.Sprintf("  %s 读取失败: %v", p, readErr))
			continue
		}
		if resp.StatusCode != http.StatusOK {
			cardLogs = append(cardLogs, fmt.Sprintf("  %s HTTP %d", p, resp.StatusCode))
			continue
		}
		var candidate map[string]interface{}
		if err := json.Unmarshal(body, &candidate); err != nil {
			cardLogs = append(cardLogs, fmt.Sprintf("  %s 解析失败: %v", p, err))
			continue
		}
		if err := validateAgentCard(candidate); err != nil {
			cardLogs = append(cardLogs, fmt.Sprintf("  %s 无效: %v", p, err))
			continue
		}
		card = candidate
		cardLogs = append(cardLogs, fmt.Sprintf("  ✅ %s 解析成功", cardURL))
		break
	}
	res.Log = append(res.Log, cardLogs...)
	if card == nil {
		return fail(fmt.Errorf("无法获取有效的 Agent Card"))
	}
	res.AgentName = strOr(card["name"], "未知")
	endpoint := strings.TrimSpace(strOr(card["url"], base))
	if endpoint == "" {
		endpoint = base
	}
	endpoint = strings.TrimRight(endpoint, "/")
	res.Endpoint = endpoint
	if transport := strings.TrimSpace(strOr(card["preferredTransport"], "")); transport != "" && !strings.EqualFold(transport, "JSONRPC") {
		return fail(fmt.Errorf("Agent preferredTransport=%s，当前仅支持 JSONRPC", transport))
	}
	rpcAuth := ""
	if authHeader != "" {
		if sameOriginStrings(base, endpoint) {
			rpcAuth = authHeader
		} else {
			res.Log = append(res.Log, "  ⚠️ Agent Card 声明的 JSON-RPC 端点与配置地址跨源或降级，不发送 Authorization")
		}
	}

	var a2aRes A2AResult
	res.Log = append(res.Log, fmt.Sprintf("发送 message/send 到 %s（转发大模型生成的 %d 字符回答）", endpoint, len([]rune(text))))
	if err := rpcPost(client, endpoint, rpcAuth, "message/send", map[string]interface{}{"message": buildMessage(text)}, &a2aRes); err != nil {
		res.Log = append(res.Log, "  ❌ "+err.Error())
		return fail(fmt.Errorf("message/send 失败: %v", err))
	}
	res.Log = append(res.Log, a2aRes.Log...)
	res.Response = strings.TrimSpace(a2aRes.MessageResponse)
	res.TaskID = a2aRes.TaskID
	res.TaskState = a2aRes.TaskState

	state := normalizeA2AState(res.TaskState)
	if state == "" {
		// 直接 Message 响应，或旧包裹且无任务状态。
		res.Success = true
		return fail(nil)
	}
	if state == "completed" {
		res.Success = true
		return fail(nil)
	}
	if a2aStateIsFailure(state) {
		return fail(fmt.Errorf("A2A 任务失败: state=%s%s", res.TaskState, formatA2AReplySuffix(res.Response)))
	}
	if a2aStateNeedsExternalAction(state) {
		return fail(fmt.Errorf("A2A 任务需要人工处理: state=%s%s", res.TaskState, formatA2AReplySuffix(res.Response)))
	}
	if res.TaskID == "" {
		return fail(fmt.Errorf("A2A 返回非终态 %s 但缺少 task id，无法继续查询", res.TaskState))
	}

	// 异步 Task：轮询 tasks/get，直到终态/需要人工处理/超时。
	deadline := time.Now().Add(a2aTaskPollTimeout)
	pollInterval := a2aTaskPollInterval
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}
	polls := 0
	for {
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("等待 A2A 任务 %s 超时（最后状态: %s）", res.TaskID, res.TaskState))
		}
		remaining := time.Until(deadline)
		wait := pollInterval
		if wait > remaining {
			wait = remaining
		}
		if wait > 0 {
			time.Sleep(wait)
		}
		polls++
		if polls == 1 || polls%10 == 0 {
			res.Log = append(res.Log, fmt.Sprintf("轮询 tasks/get（第 %d 次，当前状态 %s）", polls, res.TaskState))
		}
		var poll A2AResult
		if err := rpcPost(client, endpoint, rpcAuth, "tasks/get", map[string]interface{}{"id": res.TaskID}, &poll); err != nil {
			res.Log = append(res.Log, "  ❌ tasks/get: "+err.Error())
			return fail(fmt.Errorf("查询 A2A 任务 %s 失败: %v", res.TaskID, err))
		}
		if strings.TrimSpace(poll.MessageResponse) != "" {
			res.Response = strings.TrimSpace(poll.MessageResponse)
		}
		if poll.TaskState != "" {
			res.TaskState = poll.TaskState
		}
		state = normalizeA2AState(res.TaskState)
		switch {
		case state == "completed":
			res.Log = append(res.Log, fmt.Sprintf("任务 %s 已完成（轮询 %d 次）", res.TaskID, polls))
			res.Success = true
			return fail(nil)
		case a2aStateIsFailure(state):
			return fail(fmt.Errorf("A2A 任务失败: state=%s%s", res.TaskState, formatA2AReplySuffix(res.Response)))
		case a2aStateNeedsExternalAction(state):
			return fail(fmt.Errorf("A2A 任务需要人工处理: state=%s%s", res.TaskState, formatA2AReplySuffix(res.Response)))
		}
	}
}

func formatA2AReplySuffix(reply string) string {
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return ""
	}
	return "；回复: " + truncate(reply, 200)
}

// normalizeChatHistory 只保留 user/assistant 的历史轮次，并限制数量，避免把任意角色注入 system。
func normalizeChatHistory(history []ChatMessage) []ChatMessage {
	if len(history) == 0 {
		return nil
	}
	if len(history) > maxOpenAIHistoryTurn {
		history = history[len(history)-maxOpenAIHistoryTurn:]
	}
	out := make([]ChatMessage, 0, len(history))
	for _, m := range history {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		out = append(out, ChatMessage{Role: role, Content: m.Content})
	}
	return out
}

// ChatAndSendA2A 执行完整链路：可选 system_prompt + 历史 + 用户输入 → 大模型 → A2A Agent。
func ChatAndSendA2A(model OpenAIConfig, agent A2AAgentConfig, prompt string, history []ChatMessage) ChatAndSendResult {
	start := time.Now()
	res := ChatAndSendResult{Prompt: prompt, Stage: "llm"}
	finish := func() ChatAndSendResult {
		res.TotalLatencyMs = uint64(time.Since(start).Milliseconds())
		return res
	}
	if strings.TrimSpace(prompt) == "" {
		res.Error = "请输入要发送的内容"
		return finish()
	}
	messages := make([]ChatMessage, 0, len(history)+2)
	if sp := strings.TrimSpace(model.SystemPrompt); sp != "" {
		messages = append(messages, ChatMessage{Role: "system", Content: sp})
	}
	messages = append(messages, normalizeChatHistory(history)...)
	messages = append(messages, ChatMessage{Role: "user", Content: prompt})

	llmRes, err := ChatCompletion(model, messages)
	res.LLM = llmRes
	if err != nil {
		res.Error = "大模型调用失败: " + err.Error()
		return finish()
	}
	res.Stage = "a2a"
	authHeader := agent.Auth.BearerHeader()
	a2aRes, err := SendA2AMessage(agent.URL, authHeader, strings.TrimSpace(llmRes.Content))
	res.A2A = a2aRes
	if err != nil {
		res.Error = "大模型已生成回答，但转发到 A2A Agent 失败: " + err.Error()
		return finish()
	}
	res.Success = true
	res.Stage = "done"
	return finish()
}

// FormatReport 生成可放入 HTML 报告/CLI 文本的结构化结果描述。
func (r ChatAndSendResult) FormatReport() string {
	var b strings.Builder
	if r.Success {
		b.WriteString("✅ 大模型 → A2A 对话成功\n")
	} else {
		b.WriteString("❌ 大模型 → A2A 对话失败\n")
	}
	b.WriteString(fmt.Sprintf("用户输入: %s\n", truncate(r.Prompt, 300)))
	if r.LLM.Success {
		b.WriteString(fmt.Sprintf("大模型: %s（finish_reason=%s，耗时 %d ms，tokens prompt=%d / completion=%d / reasoning=%d / total=%d）\n",
			r.LLM.Model, r.LLM.FinishReason, r.LLM.LatencyMs, r.LLM.PromptTokens, r.LLM.CompletionTokens, r.LLM.ReasoningTokens, r.LLM.TotalTokens))
		b.WriteString("── 大模型生成内容 ──\n" + truncate(r.LLM.Content, 4000) + "\n")
	} else if r.LLM.Error != "" {
		b.WriteString("大模型调用失败: " + truncate(r.LLM.Error, 500) + "\n")
	}
	if r.A2A.Endpoint != "" || r.A2A.AgentName != "" {
		b.WriteString(fmt.Sprintf("A2A Agent: %s（%s，耗时 %d ms）\n", r.A2A.AgentName, r.A2A.Endpoint, r.A2A.LatencyMs))
		if r.A2A.TaskID != "" || r.A2A.TaskState != "" {
			b.WriteString(fmt.Sprintf("Task: %s / %s\n", r.A2A.TaskID, r.A2A.TaskState))
		}
		if r.A2A.Response != "" {
			b.WriteString("── A2A Agent 回复 ──\n" + truncate(r.A2A.Response, 4000) + "\n")
		}
	}
	if r.Error != "" {
		b.WriteString("错误: " + truncate(r.Error, 800) + "\n")
	}
	b.WriteString(fmt.Sprintf("总耗时: %d ms\n", r.TotalLatencyMs))
	return b.String()
}
