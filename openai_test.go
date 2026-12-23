package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResolveChatEndpoint(t *testing.T) {
	good := map[string]string{
		"https://api.example.com/provider/v1":         "https://api.example.com/provider/v1/chat/completions",
		"https://api.openai.com/v1/":                  "https://api.openai.com/v1/chat/completions",
		"https://api.openai.com/v1/chat/completions":  "https://api.openai.com/v1/chat/completions",
		" http://127.0.0.1:8000/v1 ":                  "http://127.0.0.1:8000/v1/chat/completions",
		"http://localhost:11434/v1":                   "http://localhost:11434/v1/chat/completions",
		"https://host.example/base":                   "https://host.example/base/chat/completions",
		"HTTPS://API.EXAMPLE.COM/v1":                  "https://API.EXAMPLE.COM/v1/chat/completions",
		"https://api.openai.com/v1/chat/completions/": "https://api.openai.com/v1/chat/completions",
	}
	for in, want := range good {
		got, err := resolveChatEndpoint(in)
		if err != nil || got != want {
			t.Errorf("resolveChatEndpoint(%q) = %q,%v want %q", in, got, err, want)
		}
	}
	bad := []string{"", "   ", "ftp://host/v1", "api.openai.com/v1", "https://user:pass@host/v1", "https://host/v1?x=1", "https://host/v1#frag", "http:///v1", "://bad"}
	for _, in := range bad {
		if got, err := resolveChatEndpoint(in); err == nil {
			t.Errorf("resolveChatEndpoint(%q) expected error, got %q", in, got)
		}
	}
}

func TestOpenAIChatCompletionMock(t *testing.T) {
	var mu sync.Mutex
	var lastBody map[string]interface{}
	var lastAuth, lastPath, lastMethod, lastCT string
	mode := "ok"
	hits := 0
	var redirectTarget string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		lastBody = nil
		lastPath, lastMethod, lastCT = r.URL.Path, r.Method, r.Header.Get("Content-Type")
		lastAuth = r.Header.Get("Authorization")
		m := mode
		mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &lastBody)
		w.Header().Set("Content-Type", "application/json")
		switch m {
		case "ok":
			fmt.Fprintf(w, `{"id":"gen_1","model":"mock-model-1","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"你好，我是大模型"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30,"completion_tokens_details":{"reasoning_tokens":12}}}`)
		case "echo401":
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":{"message":"invalid api key: %s","type":"auth_error","code":"invalid_api_key"}}`, strings.TrimPrefix(lastAuth, "Bearer "))
		case "error200":
			fmt.Fprint(w, `{"error":{"message":"quota exceeded","code":"insufficient_quota"}}`)
		case "reasoning_empty":
			fmt.Fprint(w, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":36,"completion_tokens":32,"total_tokens":68,"completion_tokens_details":{"reasoning_tokens":32}}}`)
		case "empty_stop":
			fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"   "}}],"usage":{}}`)
		case "no_choices":
			fmt.Fprint(w, `{"id":"x","choices":[],"usage":{}}`)
		case "badjson":
			fmt.Fprint(w, `<html>gateway error</html>`)
		case "redirect":
			http.Redirect(w, r, redirectTarget, http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("cross-origin target must not receive request, auth=%q", r.Header.Get("Authorization"))
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"leak"}}]}`)
	}))
	defer other.Close()
	redirectTarget = other.URL + "/v1/chat/completions"

	t.Setenv("A2AMCP_TEST_OPENAI_KEY", "sk-test-secret-123456")
	base := OpenAIConfig{Name: "mock", BaseURL: srv.URL + "/v1", APIKey: "env:A2AMCP_TEST_OPENAI_KEY", Model: "mock-model", Temperature: 0.3, MaxTokens: 512}

	res, err := ChatCompletion(base, []ChatMessage{{Role: "system", Content: "be brief"}, {Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatalf("ChatCompletion success path: %v", err)
	}
	if !res.Success || res.Content != "你好，我是大模型" || res.Model != "mock-model-1" || res.FinishReason != "stop" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.PromptTokens != 10 || res.CompletionTokens != 20 || res.ReasoningTokens != 12 || res.TotalTokens != 30 {
		t.Fatalf("unexpected usage: %+v", res)
	}
	mu.Lock()
	if lastMethod != http.MethodPost || lastPath != "/v1/chat/completions" || !strings.HasPrefix(lastCT, "application/json") {
		t.Errorf("unexpected request %s %s content-type=%q", lastMethod, lastPath, lastCT)
	}
	checkBody := lastBody
	mu.Unlock()
	if lastAuth != "Bearer sk-test-secret-123456" {
		t.Fatalf("Authorization not resolved from env: %q", lastAuth)
	}
	if checkBody["model"] != "mock-model" || checkBody["stream"] != false || checkBody["max_tokens"] != float64(512) || checkBody["temperature"] != 0.3 {
		t.Fatalf("unexpected request body: %#v", checkBody)
	}
	msgs, _ := checkBody["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("messages not sent: %#v", checkBody["messages"])
	}

	// max_tokens=0 时不应发送该字段；API Key 直接为明文/文件引用也应工作。
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key.txt")
	if err := os.WriteFile(keyFile, []byte("file-secret-key\nsecond-line"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgNoMax := base
	cfgNoMax.MaxTokens = 0
	cfgNoMax.APIKey = "file:" + keyFile
	if _, err := ChatCompletion(cfgNoMax, []ChatMessage{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatalf("file key call: %v", err)
	}
	mu.Lock()
	bodyNoMax := lastBody
	authFile := lastAuth
	mu.Unlock()
	if _, exists := bodyNoMax["max_tokens"]; exists {
		t.Fatalf("max_tokens=0 should be omitted, body=%#v", bodyNoMax)
	}
	if authFile != "Bearer file-secret-key" {
		t.Fatalf("file: key not resolved correctly: %q", authFile)
	}

	// 空 API Key 允许调用本地无鉴权服务，不应发送 Authorization。
	cfgNoKey := base
	cfgNoKey.APIKey = ""
	if _, err := ChatCompletion(cfgNoKey, []ChatMessage{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatalf("no-key local call: %v", err)
	}
	mu.Lock()
	if lastAuth != "" {
		t.Errorf("empty API key should not send Authorization, got %q", lastAuth)
	}
	mu.Unlock()

	// 引用但解析为空应明确报错并且不发请求。
	before := hits
	cfgMissing := base
	cfgMissing.APIKey = "env:A2AMCP_TEST_MISSING_KEY_9f8f"
	if _, err := ChatCompletion(cfgMissing, []ChatMessage{{Role: "user", Content: "hi"}}); err == nil || !strings.Contains(err.Error(), "未解析到内容") {
		t.Fatalf("missing env key error = %v", err)
	}
	if hits != before {
		t.Fatal("missing env key should fail before HTTP request")
	}

	// HTTP 401：解析错误信息，同时确保即使服务端回显 Key 也会被脱敏。
	mu.Lock()
	mode = "echo401"
	mu.Unlock()
	secretCfg := base
	secretCfg.APIKey = "sk-super-secret-should-not-leak"
	_, err = ChatCompletion(secretCfg, []ChatMessage{{Role: "user", Content: "hi"}})
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("401 error = %v", err)
	}
	if strings.Contains(err.Error(), "sk-super-secret-should-not-leak") {
		t.Fatalf("API key leaked in error: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Fatalf("echoed key should be redacted: %v", err)
	}

	mu.Lock()
	mode = "error200"
	mu.Unlock()
	if _, err := ChatCompletion(base, []ChatMessage{{Role: "user", Content: "hi"}}); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("top-level error not detected: %v", err)
	}

	mu.Lock()
	mode = "reasoning_empty"
	mu.Unlock()
	_, err = ChatCompletion(base, []ChatMessage{{Role: "user", Content: "hi"}})
	if err == nil || !strings.Contains(err.Error(), "reasoning_tokens") || !strings.Contains(err.Error(), "max_tokens") {
		t.Fatalf("reasoning-only empty content should be explained: %v", err)
	}

	for _, m := range []string{"empty_stop", "no_choices", "badjson"} {
		mu.Lock()
		mode = m
		mu.Unlock()
		if _, err := ChatCompletion(base, []ChatMessage{{Role: "user", Content: "hi"}}); err == nil {
			t.Errorf("mode %s should fail", m)
		}
	}

	// 跨源重定向必须被拒绝，不能把 API Key 带到其它主机。
	mu.Lock()
	mode = "redirect"
	mu.Unlock()
	redirCfg := base
	redirCfg.APIKey = "sk-redirect-secret"
	if _, err := ChatCompletion(redirCfg, []ChatMessage{{Role: "user", Content: "hi"}}); err == nil || !strings.Contains(err.Error(), "重定向") {
		t.Fatalf("cross-origin redirect should fail: %v", err)
	}
	if strings.Contains(fmt.Sprint(err), "sk-redirect-secret") {
		t.Fatal("API key leaked in redirect error")
	}

	// 输入校验不触发网络请求。
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	badCalls := []struct {
		cfg  OpenAIConfig
		msgs []ChatMessage
	}{
		{OpenAIConfig{BaseURL: srv.URL, Model: "", Temperature: .5}, []ChatMessage{{"user", "hi"}}},
		{OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: .5}, nil},
		{OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: .5}, []ChatMessage{{"system", "x"}, {"tool", "evil"}}},
		{OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: -0.1}, []ChatMessage{{"user", "hi"}}},
		{OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: 2.1}, []ChatMessage{{"user", "hi"}}},
		{OpenAIConfig{BaseURL: "ftp://x", Model: "m", Temperature: .5}, []ChatMessage{{"user", "hi"}}},
	}
	countBefore := hits
	for i, bc := range badCalls {
		if _, err := ChatCompletion(bc.cfg, bc.msgs); err == nil {
			t.Errorf("bad call %d should fail", i)
		}
	}
	if hits != countBefore {
		t.Fatalf("invalid inputs should not reach server: added %d hits", hits-countBefore)
	}
}

func newMockA2AServer(t *testing.T, wantAuth, wantText, reply string, onCall func()) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/agent-card.json":
			if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"name":"Mock Agent","description":"local mock","url":%q,"version":"1.0.0","protocolVersion":"0.3.0","preferredTransport":"JSONRPC","capabilities":{"streaming":false},"skills":[]}`, srv.URL)
		case "/.well-known/agent.json":
			http.NotFound(w, r)
		default:
			if r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			if wantAuth != "" && r.Header.Get("Authorization") != wantAuth {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "error": map[string]interface{}{"code": -32001, "message": "unauthorized"}})
				return
			}
			var req map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if onCall != nil {
				onCall()
			}
			if req["method"] != "message/send" {
				t.Errorf("unexpected A2A method %v", req["method"])
			}
			params, _ := req["params"].(map[string]interface{})
			msg, _ := params["message"].(map[string]interface{})
			if msg["kind"] != "message" {
				t.Errorf("message kind missing: %#v", msg)
			}
			parts, _ := msg["parts"].([]interface{})
			gotText := ""
			if len(parts) > 0 {
				if p, ok := parts[0].(map[string]interface{}); ok {
					gotText, _ = p["text"].(string)
				}
			}
			if gotText != wantText {
				t.Errorf("A2A forwarded text = %q want %q", gotText, wantText)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": 1,
				"result": map[string]interface{}{"kind": "message", "messageId": "reply-1", "role": "agent", "parts": []map[string]string{{"kind": "text", "text": reply}}},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestChatAndSendA2AFullChain(t *testing.T) {
	var gotLLMRequest map[string]interface{}
	var llmHits int
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmHits++
		if r.URL.Path != "/provider/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer llm-secret-key" {
			t.Errorf("unexpected LLM request path=%s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		json.NewDecoder(r.Body).Decode(&gotLLMRequest)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"deepseek-test-model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"这是大模型生成的回答"}}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`)
	}))
	defer llm.Close()
	a2aCalls := 0
	agent := newMockA2AServer(t, "Bearer agent-token", "这是大模型生成的回答", "Mock Agent 已收到并回复", func() { a2aCalls++ })
	model := OpenAIConfig{ID: "ai-1", Name: "mock-llm", BaseURL: llm.URL + "/provider/v1", APIKey: "llm-secret-key", Model: "deepseek-test-model", Temperature: 0.7, MaxTokens: 0, SystemPrompt: "sys prompt"}
	ag := A2AAgentConfig{ID: "a2a-1", Name: "mock-agent", URL: agent.URL, Auth: AuthConfig{Type: "bearer", Token: "agent-token"}}
	history := []ChatMessage{{Role: "system", Content: "history 中试图注入的 system 必须被忽略"}, {Role: "user", Content: "上一轮问题"}, {Role: "assistant", Content: "上一轮回答"}}
	res := ChatAndSendA2A(model, ag, "这一轮问题", history)
	if !res.Success || res.Stage != "done" || res.Error != "" {
		t.Fatalf("full chain failed: %+v", res)
	}
	if res.LLM.Content != "这是大模型生成的回答" || res.LLM.Model != "deepseek-test-model" || res.LLM.TotalTokens != 20 {
		t.Fatalf("unexpected LLM result: %+v", res.LLM)
	}
	if res.A2A.Response != "Mock Agent 已收到并回复" || res.A2A.AgentName != "Mock Agent" || res.A2A.Endpoint != agent.URL || !res.A2A.Success {
		t.Fatalf("unexpected A2A result: %+v", res.A2A)
	}
	if a2aCalls != 1 || llmHits != 1 {
		t.Fatalf("expected one LLM and one A2A call, got llm=%d a2a=%d", llmHits, a2aCalls)
	}
	msgs, _ := gotLLMRequest["messages"].([]interface{})
	if len(msgs) != 4 {
		t.Fatalf("expected system + 2 history + user = 4 messages, got %#v", gotLLMRequest["messages"])
	}
	wantRoles := []string{"system", "user", "assistant", "user"}
	for i, raw := range msgs {
		m := raw.(map[string]interface{})
		if m["role"] != wantRoles[i] {
			t.Errorf("message[%d] role=%v want %s", i, m["role"], wantRoles[i])
		}
	}
	if msgs[0].(map[string]interface{})["content"] != "sys prompt" {
		t.Errorf("system prompt not first: %#v", msgs[0])
	}
	if _, hasMax := gotLLMRequest["max_tokens"]; hasMax {
		t.Errorf("max_tokens=0 should be omitted: %#v", gotLLMRequest)
	}
	report := res.FormatReport()
	if !strings.Contains(report, "大模型 → A2A 对话成功") || !strings.Contains(report, "这是大模型生成的回答") || !strings.Contains(report, "Mock Agent 已收到并回复") {
		t.Fatalf("report missing content: %s", report)
	}
	if strings.Contains(report, "llm-secret-key") || strings.Contains(report, "agent-token") {
		t.Fatalf("report leaked credentials: %s", report)
	}
}

func TestChatAndSendA2APartialFailures(t *testing.T) {
	badLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, `{"error":{"message":"upstream overloaded"}}`)
	}))
	defer badLLM.Close()
	a2aHits := 0
	agentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a2aHits++ }))
	defer agentSrv.Close()
	model := OpenAIConfig{BaseURL: badLLM.URL, APIKey: "k", Model: "m", Temperature: .5}
	agent := A2AAgentConfig{Name: "a", URL: agentSrv.URL}
	res := ChatAndSendA2A(model, agent, "hello", nil)
	if res.Success || res.Stage != "llm" || !strings.Contains(res.Error, "大模型调用失败") || res.LLM.Success {
		t.Fatalf("LLM failure result wrong: %+v", res)
	}
	if a2aHits != 0 {
		t.Fatal("A2A must not be called when LLM fails")
	}

	goodLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"模型回答即使 A2A 失败也要保留展示"}}]}`)
	}))
	defer goodLLM.Close()
	badAgent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer badAgent.Close()
	model = OpenAIConfig{BaseURL: goodLLM.URL, APIKey: "k", Model: "m", Temperature: .5}
	agent = A2AAgentConfig{Name: "bad-agent", URL: badAgent.URL}
	res = ChatAndSendA2A(model, agent, "hello", nil)
	if res.Success || res.Stage != "a2a" || !res.LLM.Success || res.LLM.Content == "" {
		t.Fatalf("A2A failure should keep LLM content: %+v", res)
	}
	if !strings.Contains(res.Error, "大模型已生成回答") || res.A2A.Error == "" {
		t.Fatalf("A2A failure error wrong: %+v", res)
	}
	if res.A2A.Success {
		t.Fatalf("A2A marked successful: %+v", res.A2A)
	}
}

func TestSendA2AMessageTaskPolling(t *testing.T) {
	oldInterval, oldTimeout := a2aTaskPollInterval, a2aTaskPollTimeout
	a2aTaskPollInterval = 5 * time.Millisecond
	a2aTaskPollTimeout = 2 * time.Second
	defer func() { a2aTaskPollInterval, a2aTaskPollTimeout = oldInterval, oldTimeout }()

	setup := func(t *testing.T, sendState string, pollStates []string, finalReply string) (*httptest.Server, *int) {
		t.Helper()
		var srv *httptest.Server
		var mu sync.Mutex
		pollIdx := 0
		polls := 0
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/agent-card.json" {
				fmt.Fprintf(w, `{"name":"Async Agent","url":%q,"capabilities":{},"skills":[]}`, srv.URL)
				return
			}
			if r.URL.Path == "/.well-known/agent.json" {
				http.NotFound(w, r)
				return
			}
			var req struct {
				ID     int                    `json:"id"`
				Method string                 `json:"method"`
				Params map[string]interface{} `json:"params"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "message/send":
				json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": map[string]interface{}{"kind": "task", "id": "task-1", "status": map[string]interface{}{"state": sendState}}})
			case "tasks/get":
				if req.Params["id"] != "task-1" {
					t.Errorf("tasks/get id = %v", req.Params["id"])
				}
				mu.Lock()
				polls++
				i := pollIdx
				if i >= len(pollStates) {
					i = len(pollStates) - 1
				}
				state := pollStates[i]
				pollIdx++
				mu.Unlock()
				status := map[string]interface{}{"state": state}
				result := map[string]interface{}{"kind": "task", "id": "task-1", "status": status}
				if isTerminalA2AState(state) && finalReply != "" {
					result["artifacts"] = []map[string]interface{}{{"artifactId": "a1", "parts": []map[string]string{{"kind": "text", "text": finalReply}}}}
				}
				json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": result})
			default:
				t.Errorf("unexpected method %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)
		return srv, &polls
	}

	t.Run("working then completed", func(t *testing.T) {
		srv, polls := setup(t, "working", []string{"working", "completed"}, "异步任务的最终回复")
		res, err := SendA2AMessage(srv.URL, "", "hello async")
		if err != nil {
			t.Fatalf("unexpected error: %v; result=%+v", err, res)
		}
		if !res.Success || res.TaskID != "task-1" || normalizeA2AState(res.TaskState) != "completed" || res.Response != "异步任务的最终回复" {
			t.Fatalf("unexpected async result: %+v", res)
		}
		if *polls != 2 {
			t.Fatalf("expected 2 polls, got %d", *polls)
		}
		if res.Error != "" {
			t.Fatalf("unexpected error field: %s", res.Error)
		}
	})
	t.Run("submitted then completed directly", func(t *testing.T) {
		srv, polls := setup(t, "submitted", []string{"completed"}, "ok")
		res, err := SendA2AMessage(srv.URL, "", "hello")
		if err != nil || !res.Success || *polls != 1 || res.Response != "ok" {
			t.Fatalf("res=%+v err=%v polls=%d", res, err, *polls)
		}
	})
	t.Run("failed task", func(t *testing.T) {
		srv, _ := setup(t, "working", []string{"failed"}, "内部错误")
		res, err := SendA2AMessage(srv.URL, "", "hello")
		if err == nil || res.Success || !strings.Contains(err.Error(), "A2A 任务失败") || !strings.Contains(err.Error(), "failed") {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("input required not polled", func(t *testing.T) {
		srv, polls := setup(t, "input-required", []string{"completed"}, "ok")
		res, err := SendA2AMessage(srv.URL, "", "hello")
		if err == nil || res.Success || !strings.Contains(err.Error(), "人工处理") || *polls != 0 {
			t.Fatalf("res=%+v err=%v polls=%d", res, err, *polls)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		a2aTaskPollTimeout = 25 * time.Millisecond
		defer func() { a2aTaskPollTimeout = 2 * time.Second }()
		srv, polls := setup(t, "working", []string{"working"}, "")
		res, err := SendA2AMessage(srv.URL, "", "hello timeout")
		if err == nil || res.Success || !strings.Contains(err.Error(), "超时") {
			t.Fatalf("res=%+v err=%v polls=%d", res, err, *polls)
		}
	})
	t.Run("completed task in message/send response no poll", func(t *testing.T) {
		srv, polls := setup(t, "completed", []string{"completed"}, "done immediately")
		// message/send path only returns status no artifacts; response may be empty but success with TaskState completed.
		res, err := SendA2AMessage(srv.URL, "", "hello")
		if err != nil || !res.Success || *polls != 0 || normalizeA2AState(res.TaskState) != "completed" {
			t.Fatalf("res=%+v err=%v polls=%d", res, err, *polls)
		}
	})
	t.Run("empty message and bad card", func(t *testing.T) {
		if _, err := SendA2AMessage("http://127.0.0.1:1", "", "   "); err == nil {
			t.Fatal("empty text should fail before network")
		}
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
		defer bad.Close()
		if res, err := SendA2AMessage(bad.URL, "", "hello"); err == nil || res.Success {
			t.Fatalf("invalid card should fail: %+v", res)
		}
	})
}

func TestAppChatWithA2ABindingAndReporting(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"model":"mock","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"绑定层模型回答"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`)
	}))
	defer llm.Close()
	agent := newMockA2AServer(t, "Bearer a2a-bearer-secret", "绑定层模型回答", "绑定层 Agent 回复", nil)
	cfg := defaultConfig()
	cfg.Profile = "stable"
	cfg.OpenAICfgs = []OpenAIConfig{{ID: "ai-one", Name: "Mock LLM", BaseURL: llm.URL + "/v1", APIKey: "llm-bind-secret", Model: "mock", Temperature: 0.7}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a2a-one", Name: "Mock A2A", URL: agent.URL, Auth: AuthConfig{Type: "bearer", Token: "a2a-bearer-secret"}}}
	setupTempConfig(t, cfg)
	app := NewApp()
	res := app.ChatWithA2A("ai-one", "a2a-one", "你好绑定层", "[]")
	if !res.Success || res.Stage != "done" || res.LLM.Content != "绑定层模型回答" || res.A2A.Response != "绑定层 Agent 回复" {
		t.Fatalf("binding result wrong: %+v", res)
	}
	if res.TotalLatencyMs > 60000 {
		t.Fatalf("unexpected latency: %d", res.TotalLatencyMs)
	}
	reportPath := app.ExportReport("OpenAI")
	if !strings.Contains(reportPath, "报告已生成") {
		t.Fatalf("OpenAI export should include chat result: %s", reportPath)
	}
	reportFile := strings.TrimPrefix(reportPath, "报告已生成: ")
	data, err := os.ReadFile(reportFile)
	if err != nil {
		t.Fatalf("read exported report: %v", err)
	}
	html := string(data)
	if !strings.Contains(html, "绑定层模型回答") || !strings.Contains(html, "绑定层 Agent 回复") || !strings.Contains(html, "大模型 → A2A 对话成功") {
		t.Fatalf("exported HTML missing conversation content")
	}
	if strings.Contains(html, "llm-bind-secret") || strings.Contains(html, "a2a-bearer-secret") {
		t.Fatal("exported report leaked a secret")
	}
	hist := app.GetHistory(10)
	found := false
	for _, h := range hist {
		if h.Kind == "OpenAI" && h.Connected {
			found = true
		}
	}
	if !found {
		t.Fatalf("history missing OpenAI row: %+v", hist)
	}

	// 无效 ID / 非法历史 JSON 返回结构化错误而不是 panic
	if bad := app.ChatWithA2A("missing", "a2a-one", "x", "[]"); bad.Success || bad.Stage != "input" || !strings.Contains(bad.Error, "模型配置不存在") {
		t.Fatalf("missing model result: %+v", bad)
	}
	if bad := app.ChatWithA2A("ai-one", "missing", "x", "[]"); bad.Success || bad.Stage != "input" || !strings.Contains(bad.Error, "A2A Agent 不存在") {
		t.Fatalf("missing agent result: %+v", bad)
	}
	if bad := app.ChatWithA2A("ai-one", "a2a-one", "x", "{not json"); bad.Success || bad.Stage != "input" || !strings.Contains(bad.Error, "不是合法 JSON") {
		t.Fatalf("bad history result: %+v", bad)
	}
	if bad := app.ChatWithA2A("ai-one", "a2a-one", "   ", "[]"); bad.Success || bad.Stage != "input" {
		t.Fatalf("empty prompt result: %+v", bad)
	}
}
