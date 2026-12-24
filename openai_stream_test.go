package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestChatCompletionStreamSSE(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)
		if r.Header.Get("Authorization") != "Bearer stream-secret" {
			t.Errorf("bad auth: %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fl, _ := w.(http.Flusher)
		chunks := []string{
			`data: {"model":"stream-model","choices":[{"delta":{"role":"assistant","reasoning_content":"思考"}}]}`,
			": keep-alive comment",
			`data: {"choices":[{"delta":{"reasoning_content":"中"}}]}`,
			`data: {"choices":[{"delta":{"content":"你好"}}]}`,
			"data: {\"choices\":[{\"delta\":\n" + `data: {"content":"，世界"}}]}`,
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12,"completion_tokens_details":{"reasoning_tokens":2}}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "%s\n\n", c)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()
	cfg := OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "mock-stream", APIKey: "stream-secret", Temperature: 0.2, MaxTokens: 256}
	var contentDeltas, reasoningDeltas []string
	res, err := ChatCompletionStream(context.Background(), cfg, []ChatMessage{{Role: "user", Content: "hi"}}, func(c, r string) {
		if c != "" {
			contentDeltas = append(contentDeltas, c)
		}
		if r != "" {
			reasoningDeltas = append(reasoningDeltas, r)
		}
	})
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	if !res.Success || res.Content != "你好，世界" || res.ReasoningContent != "思考中" || res.Model != "stream-model" || res.FinishReason != "stop" {
		t.Fatalf("unexpected stream result: %+v", res)
	}
	if res.PromptTokens != 7 || res.CompletionTokens != 5 || res.ReasoningTokens != 2 || res.TotalTokens != 12 {
		t.Fatalf("unexpected usage: %+v", res)
	}
	if strings.Join(contentDeltas, "|") != "你好|，世界" || strings.Join(reasoningDeltas, "|") != "思考|中" {
		t.Fatalf("deltas not streamed incrementally: content=%v reasoning=%v", contentDeltas, reasoningDeltas)
	}
	if gotBody["stream"] != true || gotBody["model"] != "mock-stream" || gotBody["max_tokens"] != float64(256) {
		t.Fatalf("request not stream:true: %#v", gotBody)
	}
}

func TestChatCompletionStreamFallbacksAndErrors(t *testing.T) {
	t.Run("json fallback when server ignores stream", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"model":"json-model","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"普通JSON回答","reasoning_content":"内部推理"}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
		}))
		defer srv.Close()
		var gotC, gotR string
		res, err := ChatCompletionStream(context.Background(), OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: .5}, []ChatMessage{{Role: "user", Content: "hi"}}, func(c, r string) { gotC += c; gotR += r })
		if err != nil || !res.Success || res.Content != "普通JSON回答" || res.ReasoningContent != "内部推理" || gotC != res.Content || gotR != res.ReasoningContent {
			t.Fatalf("res=%+v err=%v callbacks c=%q r=%q", res, err, gotC, gotR)
		}
	})
	t.Run("error chunk", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"rate limit exceeded\",\"code\":429}}\n\n")
		}))
		defer srv.Close()
		if _, err := ChatCompletionStream(context.Background(), OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: .5}, []ChatMessage{{Role: "user", Content: "hi"}}, nil); err == nil || !strings.Contains(err.Error(), "rate limit exceeded") {
			t.Fatalf("expected error chunk, got %v", err)
		}
	})
	t.Run("reasoning only no content", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"只想不说\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}],\"usage\":{\"completion_tokens\":32,\"completion_tokens_details\":{\"reasoning_tokens\":32}}}\n\n")
		}))
		defer srv.Close()
		res, err := ChatCompletionStream(context.Background(), OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: .5}, []ChatMessage{{Role: "user", Content: "hi"}}, nil)
		if err == nil || !strings.Contains(err.Error(), "推理内容") || res.Content != "" || res.ReasoningContent != "只想不说" {
			t.Fatalf("res=%+v err=%v", res, err)
		}
	})
	t.Run("http error redacts key", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(401)
			fmt.Fprintf(w, `{"error":{"message":"bad key %s"}}`, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		}))
		defer srv.Close()
		_, err := ChatCompletionStream(context.Background(), OpenAIConfig{BaseURL: srv.URL, Model: "m", APIKey: "sk-stream-secret", Temperature: .5}, []ChatMessage{{Role: "user", Content: "hi"}}, nil)
		if err == nil || strings.Contains(err.Error(), "sk-stream-secret") || !strings.Contains(err.Error(), "***") {
			t.Fatalf("key not redacted: %v", err)
		}
	})
}

func TestChatCompletionStreamCancel(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"部分输出\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got strings.Builder
	done := make(chan struct{})
	var res OpenAIChatResult
	var err error
	go func() {
		res, err = ChatCompletionStream(ctx, OpenAIConfig{BaseURL: srv.URL, Model: "m", Temperature: .5}, []ChatMessage{{Role: "user", Content: "hi"}}, func(c, r string) {
			got.WriteString(c)
			if strings.Contains(got.String(), "部分输出") {
				cancel()
			}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream cancel did not return promptly")
	}
	if err == nil || !strings.Contains(err.Error(), "取消") || res.Success || res.Content != "部分输出" {
		t.Fatalf("cancel result res=%+v err=%v", res, err)
	}
}

func TestSendA2AMessageContextCancelDuringPolling(t *testing.T) {
	oldInterval, oldTimeout := a2aTaskPollInterval, a2aTaskPollTimeout
	a2aTaskPollInterval = 5 * time.Millisecond
	a2aTaskPollTimeout = 5 * time.Second
	defer func() { a2aTaskPollInterval, a2aTaskPollTimeout = oldInterval, oldTimeout }()
	var srv *httptest.Server
	pollStarted := make(chan struct{}, 1)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/agent-card.json" {
			fmt.Fprintf(w, `{"name":"Slow Async","url":%q,"capabilities":{},"skills":[]}`, srv.URL)
			return
		}
		if r.URL.Path == "/.well-known/agent.json" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "message/send" {
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": map[string]interface{}{"kind": "task", "id": "slow-task", "status": map[string]interface{}{"state": "working"}}})
			return
		}
		select {
		case pollStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var res A2AMessageResult
	var err error
	go func() {
		res, err = sendA2AMessageContext(ctx, srv.URL, "", "hello")
		close(done)
	}()
	select {
	case <-pollStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("tasks/get polling did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("A2A polling cancel did not return promptly")
	}
	if err == nil || !strings.Contains(err.Error(), "取消") || res.Success {
		t.Fatalf("cancel polling res=%+v err=%v", res, err)
	}
}

func TestConversationPersistenceAndBidirectionalContext(t *testing.T) {
	var mu sync.Mutex
	var llmRequests []map[string]interface{}
	llmCall := 0
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		llmRequests = append(llmRequests, body)
		llmCall++
		n := llmCall
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		answer := fmt.Sprintf("第%d轮模型回答", n)
		for _, part := range []string{answer[:len("第1轮")], answer[len("第1轮"):]} {
			fmt.Fprintf(w, "data: {\"model\":\"mock-stream\",\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", part)
			if fl != nil {
				fl.Flush()
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}\n\n")
	}))
	defer llm.Close()

	var a2aMu sync.Mutex
	var forwarded []string
	a2aCall := 0
	var agentSrv *httptest.Server
	agentSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/agent-card.json" {
			fmt.Fprintf(w, `{"name":"Persist Mock Agent","url":%q,"capabilities":{},"skills":[]}`, agentSrv.URL)
			return
		}
		if r.URL.Path == "/.well-known/agent.json" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer agent-secret-conv" {
			t.Errorf("A2A auth missing/wrong: %q", r.Header.Get("Authorization"))
		}
		var req struct {
			ID     int `json:"id"`
			Params struct {
				Message struct {
					Parts []map[string]interface{} `json:"parts"`
				} `json:"message"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		text := ""
		for _, p := range req.Params.Message.Parts {
			if s, ok := p["text"].(string); ok {
				text += s
			}
		}
		a2aMu.Lock()
		forwarded = append(forwarded, text)
		a2aCall++
		n := a2aCall
		a2aMu.Unlock()
		reply := fmt.Sprintf("第%d轮Agent回复", n)
		json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": map[string]interface{}{"kind": "message", "messageId": fmt.Sprintf("m%d", n), "role": "agent", "parts": []map[string]string{{"kind": "text", "text": reply}}}})
	}))
	defer agentSrv.Close()

	cfg := defaultConfig()
	cfg.OpenAICfgs = []OpenAIConfig{{ID: "ai-one", Name: "Stream LLM", BaseURL: llm.URL + "/v1", APIKey: "llm-secret-conv", Model: "mock-stream", Temperature: 0.7, SystemPrompt: "系统提示"}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a2a-one", Name: "Persist Agent", URL: agentSrv.URL, Auth: AuthConfig{Type: "bearer", Token: "agent-secret-conv"}}}
	setupTempConfig(t, cfg)
	app := NewApp()
	if list := app.ListConversations(); len(list) != 0 {
		t.Fatalf("expected no conversations initially: %+v", list)
	}
	res1 := app.ChatWithA2AStream("req-1", "", "ai-one", "a2a-one", "第一轮问题")
	if !res1.Success || !res1.Persisted || res1.ConversationID == "" || res1.LLM.Content != "第1轮模型回答" || res1.A2A.Response != "第1轮Agent回复" {
		t.Fatalf("first streamed turn failed: %+v", res1)
	}
	convID := res1.ConversationID
	list := app.ListConversations()
	if len(list) != 1 || list[0].ID != convID || list[0].Title != "第一轮问题" || list[0].TurnCount != 1 || list[0].SuccessTurn != 1 || !list[0].LastSuccess {
		t.Fatalf("unexpected conversation list after first turn: %+v", list)
	}
	// 模拟重启：新 App 实例从磁盘读取
	app2 := NewApp()
	conv, err := getConversationStore(convID)
	if err != nil || conv == nil || len(conv.Turns) != 1 || conv.Turns[0].Prompt != "第一轮问题" || conv.Turns[0].LLM.Content != "第1轮模型回答" || conv.Turns[0].A2A.Response != "第1轮Agent回复" {
		t.Fatalf("persisted conversation wrong: %+v err=%v", conv, err)
	}
	if got := app2.GetConversation(convID); got == nil || len(got.Turns) != 1 {
		t.Fatalf("new App instance cannot load conversation: %+v", got)
	}

	res2 := app.ChatWithA2AStream("req-2", convID, "ai-one", "a2a-one", "第二轮问题")
	if !res2.Success || !res2.Persisted || res2.ConversationID != convID || res2.LLM.Content != "第2轮模型回答" || res2.A2A.Response != "第2轮Agent回复" {
		t.Fatalf("second streamed turn failed: %+v", res2)
	}
	list = app.ListConversations()
	if len(list) != 1 || list[0].TurnCount != 2 || list[0].SuccessTurn != 2 {
		t.Fatalf("conversation not appended: %+v", list)
	}
	// 第二轮发给大模型的 messages 必须包含第一轮用户输入、大模型输出以及 A2A Agent 回复
	mu.Lock()
	if len(llmRequests) != 2 {
		t.Fatalf("expected 2 LLM requests, got %d", len(llmRequests))
	}
	secondReq := llmRequests[1]
	mu.Unlock()
	msgs, _ := secondReq["messages"].([]interface{})
	if len(msgs) != 4 {
		t.Fatalf("expected system+user+assistant+user = 4 messages, got %#v", secondReq["messages"])
	}
	roles := []string{"system", "user", "assistant", "user"}
	for i, raw := range msgs {
		m := raw.(map[string]interface{})
		if m["role"] != roles[i] {
			t.Errorf("msg[%d] role=%v want %s", i, m["role"], roles[i])
		}
	}
	assistantCtx, _ := msgs[2].(map[string]interface{})["content"].(string)
	if !strings.Contains(assistantCtx, "第1轮模型回答") || !strings.Contains(assistantCtx, "第1轮Agent回复") {
		t.Fatalf("bidirectional context missing LLM output or A2A reply: %q", assistantCtx)
	}
	if secondReq["stream"] != true {
		t.Fatalf("second request should be streaming: %#v", secondReq)
	}
	a2aMu.Lock()
	if len(forwarded) != 2 || forwarded[0] != "第1轮模型回答" || forwarded[1] != "第2轮模型回答" {
		t.Fatalf("A2A forwarded texts wrong: %v", forwarded)
	}
	a2aMu.Unlock()

	// 会话文件不包含任何密钥
	convPath := filepath.Join(conversationsDir(), convID+".json")
	raw, err := os.ReadFile(convPath)
	if err != nil {
		t.Fatalf("conversation file missing: %v", err)
	}
	if strings.Contains(string(raw), "llm-secret-conv") || strings.Contains(string(raw), "agent-secret-conv") {
		t.Fatal("conversation file leaked credentials")
	}
	if !strings.Contains(string(raw), "第1轮Agent回复") || !strings.Contains(string(raw), "第2轮模型回答") {
		t.Fatal("conversation file missing turns")
	}

	// 绑定校验：同一会话不能切换模型/Agent
	cfg.OpenAICfgs = append(cfg.OpenAICfgs, OpenAIConfig{ID: "ai-two", Name: "Other LLM", BaseURL: llm.URL + "/v1", APIKey: "llm-secret-conv", Model: "mock-stream", Temperature: 0.7})
	if err := cfg.SaveTo(ConfigPath()); err != nil {
		t.Fatal(err)
	}
	app = NewApp()
	if bad := app.ChatWithA2AStream("req-bad", convID, "ai-two", "a2a-one", "换模型"); bad.Success || bad.Stage != "input" || !strings.Contains(bad.Error, "已绑定其它模型") {
		t.Fatalf("conversation model binding not enforced: %+v", bad)
	}

	// 重命名、删除、非法 ID
	if msg := app.RenameConversation(convID, "重命名后的会话"); msg != "" {
		t.Fatalf("rename failed: %s", msg)
	}
	if c := app.GetConversation(convID); c == nil || c.Title != "重命名后的会话" {
		t.Fatalf("rename not persisted: %+v", c)
	}
	if msg := app.RenameConversation(convID, "   "); msg == "" {
		t.Fatal("empty rename should fail")
	}
	if app.GetConversation("../evil") != nil || app.DeleteConversation("../evil") == "" {
		t.Fatal("invalid conversation id should be rejected")
	}
	if msg := app.DeleteConversation(convID); msg != "" {
		t.Fatalf("delete failed: %s", msg)
	}
	if len(app.ListConversations()) != 0 || app.GetConversation(convID) != nil {
		t.Fatal("conversation still present after delete")
	}
	if msg := app.DeleteConversation(convID); msg == "" {
		t.Fatal("deleting missing conversation should return error")
	}
}

func TestAppChatWithA2AStreamCancel(t *testing.T) {
	started := make(chan struct{})
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"取消前已输出\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer llm.Close()
	agent := newMockA2AServer(t, "", "不会发送", "不会到达", nil)
	cfg := defaultConfig()
	cfg.OpenAICfgs = []OpenAIConfig{{ID: "ai-c", Name: "Cancel LLM", BaseURL: llm.URL + "/v1", APIKey: "k", Model: "m", Temperature: .5}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a2a-c", Name: "Cancel Agent", URL: agent.URL}}
	setupTempConfig(t, cfg)
	app := NewApp()
	done := make(chan ChatAndSendResult, 1)
	go func() { done <- app.ChatWithA2AStream("req-cancel", "", "ai-c", "a2a-c", "请回答") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("LLM stream did not start")
	}
	// 等首个增量事件被后端读取并写入部分内容
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		app.chatMu.Lock()
		_, active := app.chatCancels["req-cancel"]
		app.chatMu.Unlock()
		if active {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if msg := app.CancelChat("req-cancel"); msg != "已请求取消" {
		t.Fatalf("CancelChat = %q", msg)
	}
	var res ChatAndSendResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ChatWithA2AStream did not stop after cancel")
	}
	if !res.Canceled || res.Success || res.LLM.Success || !res.Persisted || !strings.Contains(res.Error, "取消") {
		t.Fatalf("unexpected canceled result: %+v", res)
	}
	if !strings.Contains(res.LLM.Content, "取消前已输出") {
		t.Fatalf("partial streamed content not preserved: %+v", res.LLM)
	}
	if res.ConversationID == "" {
		t.Fatal("canceled turn should still be recorded in conversation")
	}
	list := app.ListConversations()
	if len(list) != 1 || list[0].LastSuccess || list[0].TurnCount != 1 {
		t.Fatalf("canceled turn persistence wrong: %+v", list)
	}
	if msg := app.CancelChat("req-cancel"); msg != "没有正在进行的对话请求" {
		t.Fatalf("second cancel = %q", msg)
	}
}

func TestConversationHistoryLimitsAndFiltering(t *testing.T) {
	c := &Conversation{Turns: []ConversationTurn{
		{Prompt: "失败轮", Success: false, LLM: OpenAIChatResult{Content: "不应进入上下文"}},
		{Prompt: "成功轮", Success: true, LLM: OpenAIChatResult{Content: "模型输出"}, A2A: A2AMessageResult{Response: "Agent回复"}},
		{Prompt: "无回复轮", Success: true, LLM: OpenAIChatResult{Content: "仅模型输出"}},
	}}
	h := conversationHistory(c)
	if len(h) != 4 {
		t.Fatalf("expected 2 successful turns -> 4 messages, got %d: %+v", len(h), h)
	}
	if h[0].Role != "user" || h[0].Content != "成功轮" || h[1].Role != "assistant" || !strings.Contains(h[1].Content, "模型输出") || !strings.Contains(h[1].Content, "Agent回复") {
		t.Fatalf("first history pair wrong: %+v", h[:2])
	}
	if strings.Contains(h[1].Content, "不应进入上下文") {
		t.Fatal("failed turn leaked into history")
	}
	if h[3].Content != "【你上一轮发给 A2A Agent 的消息】\n仅模型输出" {
		t.Fatalf("turn without A2A reply wrong: %q", h[3].Content)
	}
	if conversationHistory(nil) != nil {
		t.Fatal("nil conversation should have no history")
	}
}
