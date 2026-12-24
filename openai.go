package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	ReasoningContent string `json:"reasoning_content,omitempty"`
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
	Canceled       bool             `json:"canceled,omitempty"`
	Error          string           `json:"error,omitempty"`
	Prompt         string           `json:"prompt"`
	LLM            OpenAIChatResult `json:"llm"`
	A2A            A2AMessageResult `json:"a2a"`
	TotalLatencyMs uint64           `json:"total_latency_ms"`
	ConversationID string           `json:"conversation_id,omitempty"`
	Persisted      bool             `json:"persisted,omitempty"`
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

// ─── OpenAI 兼容流式 /chat/completions（SSE，可取消） ───────────────────────

type openAIStreamChunk struct {
	Model   string          `json:"model"`
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
		} `json:"delta"`
		// 少数兼容网关在流式末包以 message 而不是 delta 返回完整文本。
		Message struct {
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

// ChatCompletionStream 以 stream:true 请求 OpenAI 兼容接口，并按 delta 实时回调：
// onDelta(content增量, reasoning增量)。ctx 取消会中断正在读取的 HTTP 流。
// 若兼容端点忽略 stream 参数直接返回普通 JSON，会自动回退按非流式响应解析。
func ChatCompletionStream(ctx context.Context, cfg OpenAIConfig, messages []ChatMessage, onDelta func(contentDelta, reasoningDelta string)) (OpenAIChatResult, error) {
	start := time.Now()
	var res OpenAIChatResult
	fail := func(err error) (OpenAIChatResult, error) {
		if err != nil {
			res.Error = err.Error()
		}
		res.LatencyMs = uint64(time.Since(start).Milliseconds())
		return res, err
	}
	if ctx == nil {
		ctx = context.Background()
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
		if key == "" && (strings.HasPrefix(keyRef, "env:") || strings.HasPrefix(keyRef, "file:")) {
			return fail(fmt.Errorf("API Key 引用 %s 未解析到内容，请检查环境变量或密钥文件", keyRef))
		}
	}
	payload := map[string]interface{}{
		"model": model, "messages": norm, "temperature": cfg.Temperature, "stream": true,
	}
	if cfg.MaxTokens > 0 {
		payload["max_tokens"] = cfg.MaxTokens
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fail(fmt.Errorf("编码请求失败: %w", err))
	}
	reqCtx, cancel := context.WithTimeout(ctx, openAIChatTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fail(fmt.Errorf("构造请求失败: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("User-Agent", "a2amcp-tester/"+currentVersion)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := newOpenAIHTTPClient(endpoint, openAIChatTimeout)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fail(fmt.Errorf("请求已取消"))
		}
		return fail(fmt.Errorf("请求大模型接口失败: %s", redactSecret(err.Error(), key)))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := readLimitedBody(resp.Body, maxOpenAIChatBytes)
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

	// 某些兼容服务忽略 stream:true，直接返回普通 JSON。
	if mediaTypeOf(resp.Header.Get("Content-Type")) == "application/json" {
		respBody, readErr := readLimitedBody(resp.Body, maxOpenAIChatBytes)
		if readErr != nil {
			return fail(fmt.Errorf("读取大模型响应失败: %s", redactSecret(readErr.Error(), key)))
		}
		var parsed struct {
			Model   string          `json:"model"`
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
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
		ch := parsed.Choices[0]
		if strings.TrimSpace(ch.Message.Content) == "" {
			return fail(fmt.Errorf("模型返回了空内容（finish_reason=%s）", ch.FinishReason))
		}
		if onDelta != nil {
			if ch.Message.ReasoningContent != "" {
				onDelta("", ch.Message.ReasoningContent)
			}
			onDelta(ch.Message.Content, "")
		}
		res.Success = true
		res.Content = ch.Message.Content
		res.ReasoningContent = ch.Message.ReasoningContent
		res.Model = strings.TrimSpace(parsed.Model)
		if res.Model == "" {
			res.Model = model
		}
		res.FinishReason = strings.TrimSpace(ch.FinishReason)
		res.PromptTokens = parsed.Usage.PromptTokens
		res.CompletionTokens = parsed.Usage.CompletionTokens
		res.ReasoningTokens = parsed.Usage.CompletionTokensDetails.ReasoningTokens
		res.TotalTokens = parsed.Usage.TotalTokens
		res.LatencyMs = uint64(time.Since(start).Milliseconds())
		return res, nil
	}

	br := bufio.NewReaderSize(io.LimitReader(resp.Body, maxOpenAIChatBytes+1), 64*1024)
	var total int64
	var dataLines []string
	var content, reasoning strings.Builder
	var finishReason, respModel string
	var usagePrompt, usageCompletion, usageReasoning, usageTotal int
	done := false
	dispatch := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		trimmed := strings.TrimSpace(data)
		if trimmed == "" || trimmed == "[DONE]" {
			if trimmed == "[DONE]" {
				done = true
			}
			return nil
		}
		var chunk openAIStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("流式响应块不是合法 JSON: %s", redactSecret(truncate(trimmed, 160), key))
		}
		if msg := parseOpenAIErrorMessage(chunk.Error); msg != "" {
			return fmt.Errorf("大模型返回错误: %s", redactSecret(truncate(msg, 500), key))
		}
		if chunk.Model != "" {
			respModel = chunk.Model
		}
		if chunk.Usage.PromptTokens > 0 || chunk.Usage.TotalTokens > 0 || chunk.Usage.CompletionTokens > 0 {
			usagePrompt, usageCompletion, usageTotal = chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens, chunk.Usage.TotalTokens
			usageReasoning = chunk.Usage.CompletionTokensDetails.ReasoningTokens
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		ch := chunk.Choices[0]
		// 某些网关把完整内容放在 message 中而非 delta。
		if ch.Delta.Content == "" && len(chunk.Choices) > 0 && ch.Message.Content != "" {
			// 仅在之前未收到正文时使用，避免重复累积。
			if content.Len() == 0 {
				content.WriteString(ch.Message.Content)
				if onDelta != nil {
					onDelta(ch.Message.Content, "")
				}
			}
		}
		if ch.Delta.Content != "" {
			content.WriteString(ch.Delta.Content)
			if onDelta != nil {
				onDelta(ch.Delta.Content, "")
			}
		}
		r := ch.Delta.ReasoningContent
		if r == "" {
			r = ch.Delta.Reasoning
		}
		if r != "" {
			reasoning.WriteString(r)
			if onDelta != nil {
				onDelta("", r)
			}
		}
		if fr := strings.TrimSpace(ch.FinishReason); fr != "" {
			finishReason = fr
			done = true
		}
		return nil
	}

	for !done {
		line, readErr := br.ReadString('\n')
		if len(line) > 0 {
			total += int64(len(line))
			if total > maxOpenAIChatBytes {
				res.Content, res.ReasoningContent = content.String(), reasoning.String()
				return fail(fmt.Errorf("流式响应超过大小上限 %d 字节", maxOpenAIChatBytes))
			}
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			switch {
			case line == "":
				if derr := dispatch(); derr != nil {
					res.Content, res.ReasoningContent = content.String(), reasoning.String()
					return fail(derr)
				}
			case strings.HasPrefix(line, ":"):
				// SSE 注释/心跳
			default:
				field, value := line, ""
				if i := strings.IndexByte(line, ':'); i >= 0 {
					field, value = line[:i], line[i+1:]
					value = strings.TrimPrefix(value, " ")
				}
				if field == "data" {
					dataLines = append(dataLines, value)
				}
			}
		}
		if readErr != nil {
			if ctx.Err() != nil {
				res.Content, res.ReasoningContent = content.String(), reasoning.String()
				res.Model = respModel
				return fail(fmt.Errorf("请求已取消"))
			}
			if readErr != io.EOF {
				res.Content, res.ReasoningContent = content.String(), reasoning.String()
				return fail(fmt.Errorf("读取大模型流式响应失败: %s", redactSecret(readErr.Error(), key)))
			}
			// EOF：处理最后一个未以空行结束的事件。
			if derr := dispatch(); derr != nil {
				res.Content, res.ReasoningContent = content.String(), reasoning.String()
				return fail(derr)
			}
			break
		}
	}

	res.Content = content.String()
	res.ReasoningContent = reasoning.String()
	if respModel != "" {
		res.Model = respModel
	} else {
		res.Model = model
	}
	res.FinishReason = finishReason
	res.PromptTokens, res.CompletionTokens, res.ReasoningTokens, res.TotalTokens = usagePrompt, usageCompletion, usageReasoning, usageTotal
	if strings.TrimSpace(res.Content) == "" {
		if res.ReasoningContent != "" {
			return fail(fmt.Errorf("模型只返回了推理内容，没有返回正文（finish_reason=%s）；请增大 max_tokens 或留空使用服务端默认值", finishReason))
		}
		if finishReason == "length" && usageReasoning > 0 {
			return fail(fmt.Errorf("模型未返回正文：finish_reason=length，completion_tokens=%d 中有 %d 个 reasoning_tokens，请增大 max_tokens（如 512 或更高）或留空使用服务端默认值", usageCompletion, usageReasoning))
		}
		return fail(fmt.Errorf("模型流式响应未返回正文内容（finish_reason=%s）", finishReason))
	}
	res.Success = true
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
	return sendA2AMessageContext(context.Background(), baseURL, authHeader, text)
}

// sendA2AMessageContext 是可取消版本；ctx 取消时立即中断 HTTP 请求和轮询等待。
func sendA2AMessageContext(ctx context.Context, baseURL, authHeader, text string) (A2AMessageResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, nil)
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
			if ctx.Err() != nil {
				return fail(fmt.Errorf("已取消 A2A Agent Card 发现"))
			}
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
	if err := rpcPostContext(ctx, client, endpoint, rpcAuth, "message/send", map[string]interface{}{"message": buildMessage(text)}, &a2aRes); err != nil {
		if ctx.Err() != nil {
			return fail(fmt.Errorf("已取消等待 A2A message/send 响应"))
		}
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
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return fail(fmt.Errorf("已取消等待 A2A 任务 %s", res.TaskID))
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return fail(fmt.Errorf("已取消等待 A2A 任务 %s", res.TaskID))
		}
		polls++
		if polls == 1 || polls%10 == 0 {
			res.Log = append(res.Log, fmt.Sprintf("轮询 tasks/get（第 %d 次，当前状态 %s）", polls, res.TaskState))
		}
		var poll A2AResult
		if err := rpcPostContext(ctx, client, endpoint, rpcAuth, "tasks/get", map[string]interface{}{"id": res.TaskID}, &poll); err != nil {
			if ctx.Err() != nil {
				return fail(fmt.Errorf("已取消等待 A2A 任务 %s", res.TaskID))
			}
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
	return chatAndSendA2A(context.Background(), model, agent, prompt, history, false, nil)
}

// chatAndSendA2A 是完整链路内部实现：stream=true 时使用 SSE 实时回调 onDelta，ctx 可随时取消。
func chatAndSendA2A(ctx context.Context, model OpenAIConfig, agent A2AAgentConfig, prompt string, history []ChatMessage, stream bool, onDelta func(contentDelta, reasoningDelta string)) ChatAndSendResult {
	start := time.Now()
	res := ChatAndSendResult{Prompt: prompt, Stage: "llm"}
	if ctx == nil {
		ctx = context.Background()
	}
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

	var llmRes OpenAIChatResult
	var err error
	if stream {
		llmRes, err = ChatCompletionStream(ctx, model, messages, onDelta)
	} else {
		llmRes, err = ChatCompletion(model, messages)
	}
	res.LLM = llmRes
	if err != nil {
		if ctx.Err() != nil {
			res.Canceled = true
		}
		res.Error = "大模型调用失败: " + err.Error()
		return finish()
	}
	res.Stage = "a2a"
	if ctx.Err() != nil {
		res.Canceled = true
		res.Error = "大模型已生成回答，但对话已取消，未转发给 A2A Agent"
		return finish()
	}
	authHeader := agent.Auth.BearerHeader()
	a2aRes, err := sendA2AMessageContext(ctx, agent.URL, authHeader, strings.TrimSpace(llmRes.Content))
	res.A2A = a2aRes
	if err != nil {
		if ctx.Err() != nil {
			res.Canceled = true
		}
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
	if r.Canceled {
		b.WriteString("⚪ 大模型 → A2A 对话已取消\n")
	} else if r.Success {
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
