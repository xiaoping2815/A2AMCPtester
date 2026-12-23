package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// TestOpenAIRealLive 是显式开启的真实网络冒烟测试，默认跳过。
//
// 开启方式（不要把真实 Key 写入仓库或配置文件）：
//
//	A2AMCP_LIVE_LLM=1
//	A2AMCP_LIVE_LLM_BASE=https://api.example.com/v1
//	A2AMCP_LIVE_LLM_MODEL=your-model
//	A2AMCP_LIVE_LLM_KEY=env 引用的值或直接放进程环境变量
//
// 测试只把 Key 放在进程内存/Authorization 头里，日志只输出模型名、耗时、token 用量与回答；
// A2A 段使用本机 httptest Mock Agent，验证“真实大模型生成 → 真实 HTTP 请求 → A2A message/send”全链路。
func TestOpenAIRealLive(t *testing.T) {
	if os.Getenv("A2AMCP_LIVE_LLM") != "1" {
		t.Skip("需要 A2AMCP_LIVE_LLM=1 才运行真实大模型网络测试")
	}
	base := strings.TrimSpace(os.Getenv("A2AMCP_LIVE_LLM_BASE"))
	modelName := strings.TrimSpace(os.Getenv("A2AMCP_LIVE_LLM_MODEL"))
	key := strings.TrimSpace(os.Getenv("A2AMCP_LIVE_LLM_KEY"))
	if base == "" || modelName == "" || key == "" {
		t.Fatal("需要同时设置 A2AMCP_LIVE_LLM_BASE、A2AMCP_LIVE_LLM_MODEL、A2AMCP_LIVE_LLM_KEY")
	}

	model := OpenAIConfig{
		Name: "live-smoke", BaseURL: base, Model: modelName, APIKey: key,
		Temperature: 0.7, MaxTokens: 0, // 留空使用服务端默认值：带 reasoning 的模型不会被过小的上限截断正文
	}
	// 第一段：独立验证大模型 /chat/completions。
	direct, err := ChatCompletion(model, []ChatMessage{{Role: "user", Content: "请只回复两个字：收到"}})
	if err != nil {
		t.Fatalf("真实大模型调用失败: %v", err)
	}
	if !direct.Success || strings.TrimSpace(direct.Content) == "" {
		t.Fatalf("真实大模型返回空内容: %+v", direct)
	}
	t.Logf("大模型直连成功: model=%s finish_reason=%s latency=%dms tokens(prompt=%d completion=%d reasoning=%d total=%d) content=%q",
		direct.Model, direct.FinishReason, direct.LatencyMs, direct.PromptTokens, direct.CompletionTokens, direct.ReasoningTokens, direct.TotalTokens, direct.Content)

	// 第一段补充：验证真实端点的流式 SSE 输出与增量回调。
	var streamed, streamedReasoning strings.Builder
	deltaCount := 0
	streamRes, err := ChatCompletionStream(context.Background(), model, []ChatMessage{{Role: "user", Content: "请只回复两个字：收到"}}, func(contentDelta, reasoningDelta string) {
		if contentDelta != "" {
			deltaCount++
			streamed.WriteString(contentDelta)
		}
		if reasoningDelta != "" {
			streamedReasoning.WriteString(reasoningDelta)
		}
	})
	if err != nil {
		t.Fatalf("真实大模型流式调用失败: %v", err)
	}
	if !streamRes.Success || strings.TrimSpace(streamRes.Content) == "" || streamed.String() != streamRes.Content {
		t.Fatalf("真实流式结果异常: result=%+v streamed=%q", streamRes, streamed.String())
	}
	t.Logf("大模型流式成功: model=%s finish_reason=%s latency=%dms 正文增量包=%d 正文=%q 推理字符=%d tokens(total=%d reasoning=%d)",
		streamRes.Model, streamRes.FinishReason, streamRes.LatencyMs, deltaCount, streamRes.Content, len([]rune(streamedReasoning.String())), streamRes.TotalTokens, streamRes.ReasoningTokens)

	// 第二段：真实大模型生成 → 本机 Mock A2A Agent 走真实 Agent Card 发现 + message/send。
	var mu sync.Mutex
	var forwarded, authHeader, method, rpcID string
	var received int
	var agentSrv *httptest.Server
	agentSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/agent-card.json":
			fmt.Fprintf(w, `{"name":"Live Smoke Mock Agent","url":%q,"capabilities":{"streaming":false},"skills":[]}`, agentSrv.URL)
		case "/.well-known/agent.json":
			http.NotFound(w, r)
		default:
			var req struct {
				JSONRPC string `json:"jsonrpc"`
				ID      int    `json:"id"`
				Method  string `json:"method"`
				Params  struct {
					Message struct {
						Kind  string                   `json:"kind"`
						Parts []map[string]interface{} `json:"parts"`
					} `json:"message"`
				} `json:"params"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			received++
			authHeader, method, rpcID = r.Header.Get("Authorization"), req.Method, req.JSONRPC
			for _, p := range req.Params.Message.Parts {
				if text, ok := p["text"].(string); ok {
					forwarded += text
				}
			}
			mu.Unlock()
			reply := "LIVE-MOCK-A2A-OK:" + forwarded
			json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]interface{}{"kind": "message", "messageId": "live-reply-1", "role": "agent", "parts": []map[string]string{{"kind": "text", "text": reply}}},
			})
		}
	}))
	defer agentSrv.Close()
	ag := A2AAgentConfig{
		ID: "live-mock-a2a", Name: "Live Mock Agent", URL: agentSrv.URL,
		Auth: AuthConfig{Type: "bearer", Token: "local-mock-agent-token"},
	}
	res := ChatAndSendA2A(model, ag, "请只回复两个字：收到", nil)
	if !res.Success {
		t.Fatalf("真实大模型→A2A 全链路失败: %s (llm=%+v a2a=%+v)", res.Error, res.LLM, res.A2A)
	}
	mu.Lock()
	gotForwarded, gotAuth, gotMethod, gotRPC, gotReceived := forwarded, authHeader, method, rpcID, received
	mu.Unlock()
	if gotReceived != 1 || gotMethod != "message/send" || gotRPC != "2.0" {
		t.Fatalf("本地 A2A Mock 收到的请求不符合预期: received=%d method=%q jsonrpc=%q", gotReceived, gotMethod, gotRPC)
	}
	if gotAuth != "Bearer local-mock-agent-token" {
		t.Fatalf("A2A 同源 Bearer 凭据未正确发送: %q", gotAuth)
	}
	if gotForwarded != strings.TrimSpace(res.LLM.Content) {
		t.Fatalf("A2A 收到的文本不是大模型原文: got=%q llm=%q", gotForwarded, res.LLM.Content)
	}
	if res.A2A.Response != "LIVE-MOCK-A2A-OK:"+strings.TrimSpace(res.LLM.Content) {
		t.Fatalf("A2A 回复未按预期返回: %q", res.A2A.Response)
	}
	report := res.FormatReport()
	if strings.Contains(report, key) || strings.Contains(report, "local-mock-agent-token") {
		t.Fatal("结果报告泄露了密钥")
	}
	t.Logf("真实全链路成功: LLM 生成=%q；A2A Mock 回复=%q；LLM耗时=%dms A2A耗时=%dms 总耗时=%dms",
		res.LLM.Content, res.A2A.Response, res.LLM.LatencyMs, res.A2A.LatencyMs, res.TotalLatencyMs)
}
