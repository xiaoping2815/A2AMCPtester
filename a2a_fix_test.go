package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func fixEncodeJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func fixSSEStart(w http.ResponseWriter, contentType string) http.Flusher {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	if fl != nil {
		fl.Flush()
	}
	return fl
}

func fixWriteSSE(w http.ResponseWriter, fl http.Flusher, data string) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if fl != nil {
		fl.Flush()
	}
}

func fixA2AEnvelope(result interface{}) string {
	return fixEncodeJSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": result})
}

func fixA2AMessage(text string) map[string]interface{} {
	return map[string]interface{}{
		"kind": "message", "messageId": "agent-msg-1", "role": "agent",
		"parts": []interface{}{map[string]interface{}{"kind": "text", "text": text}},
	}
}

// TestFixA2AInvalidURLNoPanic 回归：TestA2A/rpcPost/rpcStream 遇到畸形 URL 不得 panic，必须返回失败/error。
func TestFixA2AInvalidURLNoPanic(t *testing.T) {
	badURLs := []string{"http://[::1", "http://[::1]:bad", "://missing-scheme", "http://%41", "http://exa mple.com"}
	for _, bad := range badURLs {
		bad := bad
		t.Run(bad, func(t *testing.T) {
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("TestA2A 发生 panic: %v", p)
					}
				}()
				r := TestA2A(bad, "Bearer secret")
				if r.Connected {
					t.Errorf("非法 URL 不应 Connected: %+v", r)
				}
				if len(r.Log) == 0 {
					t.Errorf("非法 URL 应记录日志")
				}
			}()
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("rpcPost 发生 panic: %v", p)
					}
				}()
				res := &A2AResult{}
				if err := rpcPost(http.DefaultClient, bad, "", "message/send", map[string]interface{}{}, res); err == nil {
					t.Errorf("rpcPost 非法 URL 应返回 error")
				}
				if len(res.Log) == 0 {
					t.Errorf("rpcPost 非法 URL 应记录日志")
				}
			}()
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("rpcStream 发生 panic: %v", p)
					}
				}()
				if _, _, _, err := rpcStreamWithTimeout(http.DefaultClient, bad, "", "message/stream", map[string]interface{}{}, 200*time.Millisecond); err == nil {
					t.Errorf("rpcStream 非法 URL 应返回 error")
				}
			}()
		})
	}
}

// TestFixA2AMaliciousBadCardURLNoPanic 回归：卡片有效但声明的 JSON-RPC 端点非法，不得 panic。
func TestFixA2AMaliciousBadCardURLNoPanic(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
				"name": "Bad Endpoint Agent", "url": "http://[::1", "protocolVersion": "0.3.0",
				"capabilities": map[string]interface{}{"streaming": true}, "skills": []interface{}{},
			}))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("TestA2A 坏卡片端点发生 panic: %v", p)
			}
		}()
		r := TestA2A(srv.URL, "Bearer secret")
		if !r.Connected {
			t.Errorf("Agent Card 本身有效，Connected 应为 true: %v", r.Log)
		}
		if r.MessageSent {
			t.Errorf("坏端点不应 MessageSent=true")
		}
		if r.StreamingTest == "" || !strings.HasPrefix(r.StreamingTest, "失败") {
			t.Errorf("坏端点流式测试应失败: %q", r.StreamingTest)
		}
		joined := strings.Join(r.Log, "\n")
		if !strings.Contains(joined, "无效") && !strings.Contains(joined, "构造请求失败") {
			t.Errorf("日志应说明端点无效: %s", joined)
		}
	}()
}

// TestFixA2AAgentCardValidation 回归：200 的 null、{}、缺少非空 name、缺少可识别字段都不是有效卡片，
// 必须记录原因并继续尝试第二个 well-known 路径。
func TestFixA2AAgentCardValidation(t *testing.T) {
	variants := []struct {
		name   string
		status int
		body   string
	}{
		{name: "null", body: "null"},
		{name: "empty_object", body: "{}"},
		{name: "missing_name", body: `{"url":"http://example.com","capabilities":{}}`},
		{name: "blank_name", body: `{"name":"   ","url":"http://example.com"}`},
		{name: "non_string_name", body: `{"name":123,"url":"http://example.com"}`},
		{name: "only_name", body: `{"name":"Only Name","description":"no endpoint info"}`},
		{name: "blank_url_no_caps", body: `{"name":"No Recognizable","url":"   ","capabilities":null,"skills":null}`},
		{name: "malformed", body: `{not json`},
		{name: "empty_body", body: ``},
		{name: "array", body: `[]`},
		{name: "http_404", status: 404, body: "not found"},
	}
	for _, v := range variants {
		v := v
		t.Run(v.name, func(t *testing.T) {
			var srv *httptest.Server
			var mu sync.Mutex
			secondHits, postHits := 0, 0
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/.well-known/agent-card.json":
					if v.status != 0 {
						w.WriteHeader(v.status)
					} else {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
					}
					_, _ = fmt.Fprint(w, v.body)
				case r.Method == http.MethodGet && r.URL.Path == "/.well-known/agent.json":
					mu.Lock()
					secondHits++
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
						"name": "Recovered Agent", "description": "valid fallback", "version": "1.0",
						"url": srv.URL, "protocolVersion": "0.3.0",
						"capabilities": map[string]interface{}{}, "skills": []interface{}{},
					}))
				case r.Method == http.MethodPost:
					mu.Lock()
					postHits++
					mu.Unlock()
					var req struct {
						ID     interface{} `json:"id"`
						Method string      `json:"method"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
						"jsonrpc": "2.0", "id": req.ID, "result": fixA2AMessage("ok"),
					}))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			r := TestA2A(srv.URL, "")
			if !r.Connected {
				t.Fatalf("第一路径无效后应继续并在第二路径成功: %v", r.Log)
			}
			if !strings.HasSuffix(r.CardURL, "/.well-known/agent.json") {
				t.Errorf("CardURL = %q, 应回退到 agent.json", r.CardURL)
			}
			if r.AgentName != "Recovered Agent" || r.AgentURL != srv.URL {
				t.Errorf("有效卡片字段异常: name=%q url=%q", r.AgentName, r.AgentURL)
			}
			if !r.MessageSent || r.MessageResponse != "ok" {
				t.Errorf("有效卡片后的 message/send 应成功: sent=%v resp=%q", r.MessageSent, r.MessageResponse)
			}
			mu.Lock()
			sh, ph := secondHits, postHits
			mu.Unlock()
			if sh != 1 || ph != 1 {
				t.Errorf("secondHits=%d postHits=%d, want 1/1", sh, ph)
			}
			joined := strings.Join(r.Log, "\n")
			if !strings.Contains(joined, "agent-card.json") || !strings.Contains(joined, "agent.json") {
				t.Errorf("应记录尝试过两个路径: %s", joined)
			}
			if !strings.Contains(joined, "无效") && !strings.Contains(joined, "解析失败") && !strings.Contains(joined, "HTTP 404") && !strings.Contains(joined, "读取") {
				t.Errorf("应记录第一路径无效原因: %s", joined)
			}
		})
	}
}

func TestFixA2ACardAllInvalidAndValidFirstPathBreaks(t *testing.T) {
	t.Run("all_invalid", func(t *testing.T) {
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{}`)
		}))
		defer srv.Close()
		r := TestA2A(srv.URL, "")
		if r.Connected {
			t.Fatalf("全部路径返回空对象不应 Connected: %+v", r)
		}
		if r.CardURL != "" || r.AgentName != "" {
			t.Errorf("无效卡片不应填充 CardURL/AgentName: %+v", r)
		}
		if !strings.Contains(r.FormatReport(), "获取失败") {
			t.Errorf("报告应显示卡片获取失败")
		}
		mu.Lock()
		defer mu.Unlock()
		if hits != 2 {
			t.Errorf("应尝试两个 well-known 路径，实际 %d 次", hits)
		}
	})

	t.Run("valid_first_path_breaks", func(t *testing.T) {
		var mu sync.Mutex
		secondHits, postHits := 0, 0
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				if r.URL.Path == "/.well-known/agent.json" {
					mu.Lock()
					secondHits++
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
					"name": "First Path Agent", "url": srv.URL, "capabilities": map[string]interface{}{}, "skills": []interface{}{},
				}))
				return
			}
			mu.Lock()
			postHits++
			mu.Unlock()
			var req struct {
				ID interface{} `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
				"jsonrpc": "2.0", "id": req.ID, "result": fixA2AMessage("from first"),
			}))
		}))
		defer srv.Close()
		r := TestA2A(srv.URL, "")
		if !r.Connected || !strings.HasSuffix(r.CardURL, "/.well-known/agent-card.json") {
			t.Fatalf("第一路径有效应直接采用: %+v", r)
		}
		if !r.MessageSent || r.MessageResponse != "from first" {
			t.Errorf("message/send 应成功: sent=%v resp=%q", r.MessageSent, r.MessageResponse)
		}
		mu.Lock()
		defer mu.Unlock()
		if secondHits != 0 {
			t.Errorf("第一路径有效后不应再请求 agent.json，实际 %d 次", secondHits)
		}
		if postHits != 1 {
			t.Errorf("postHits=%d, want 1", postHits)
		}
	})
}

// TestFixA2APreferredTransportUnsupported 回归：非空且非 JSONRPC 的 preferredTransport
// 卡片仍获取成功，但跳过 JSON-RPC message/send 与 message/stream 并记录说明。
func TestFixA2APreferredTransportUnsupported(t *testing.T) {
	for _, transport := range []string{"GRPC", "HTTP+JSON", "WebSocket"} {
		transport := transport
		t.Run(transport, func(t *testing.T) {
			var mu sync.Mutex
			postCalls := 0
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
						"name": "Transport Agent", "url": srv.URL, "preferredTransport": transport,
						"protocolVersion": "0.3.0", "capabilities": map[string]interface{}{"streaming": true}, "skills": []interface{}{},
					}))
					return
				}
				mu.Lock()
				postCalls++
				mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()

			r := TestA2A(srv.URL, "Bearer secret")
			if !r.Connected {
				t.Fatalf("卡片获取仍应成功: %v", r.Log)
			}
			if r.PreferredTransport != transport {
				t.Errorf("PreferredTransport = %q, want %q", r.PreferredTransport, transport)
			}
			if r.MessageSent {
				t.Errorf("不支持的传输不应 MessageSent=true")
			}
			if r.StreamingTest != "" || r.StreamStates != nil {
				t.Errorf("不支持的传输应跳过流式测试: test=%q states=%v", r.StreamingTest, r.StreamStates)
			}
			mu.Lock()
			calls := postCalls
			mu.Unlock()
			if calls != 0 {
				t.Errorf("不支持的传输不应发起 JSON-RPC POST，实际 %d 次", calls)
			}
			joined := strings.Join(r.Log, "\n")
			if !strings.Contains(joined, "跳过") || !strings.Contains(joined, transport) {
				t.Errorf("日志应说明跳过原因: %s", joined)
			}
		})
	}
}

func TestFixA2ABuildMessageAndOrigins(t *testing.T) {
	msg := buildMessage("hello")
	if msg["kind"] != "message" {
		t.Errorf("buildMessage kind = %v, want message", msg["kind"])
	}
	if msg["role"] != "user" || msg["messageId"] == "" {
		t.Errorf("buildMessage 字段异常: %#v", msg)
	}
	parts, _ := msg["parts"].([]map[string]string)
	if len(parts) != 1 || parts[0]["kind"] != "text" || parts[0]["text"] != "hello" {
		t.Errorf("buildMessage parts 异常: %#v", msg["parts"])
	}

	originCases := []struct {
		base, target string
		same         bool
	}{
		{"http://example.com/a", "http://example.com/b", true},
		{"http://Example.COM:80/a", "http://example.com/b", true},
		{"http://example.com", "http://example.com:80/rpc", true},
		{"https://example.com/a", "https://example.com:443/rpc", true},
		{"http://example.com:8080", "http://example.com:8081", false},
		{"https://example.com", "http://example.com", false},
		{"http://example.com", "https://example.com", false},
		{"http://example.com", "http://evil.example.com", false},
		{"http://127.0.0.1:9000", "http://127.0.0.1:9001", false},
		{"http://[::1]:9000", "http://[::1]:9000/rpc", true},
		{"http://[::1]:9000", "http://[::1]:9001/rpc", false},
		{"http://[::1", "http://[::1", false},
		{"http://example.com", "", false},
	}
	for _, c := range originCases {
		if got := sameOriginStrings(c.base, c.target); got != c.same {
			t.Errorf("sameOriginStrings(%q, %q) = %v, want %v", c.base, c.target, got, c.same)
		}
	}
	if !isHTTPSDowngrade("https://example.com/a", "http://example.com/rpc") {
		t.Errorf("HTTPS→HTTP 应识别为降级")
	}
	if isHTTPSDowngrade("http://example.com", "https://example.com") || isHTTPSDowngrade("https://example.com", "https://example.com") {
		t.Errorf("非 HTTPS→HTTP 不应判降级")
	}
}

func TestFixA2ACredentialsSameOriginOnly(t *testing.T) {
	var mu sync.Mutex
	var auths []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Method+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
				"name": "Same Origin Agent", "url": srv.URL + "/rpc", "protocolVersion": "0.3.0",
				"capabilities": map[string]interface{}{}, "skills": []interface{}{},
			}))
			return
		}
		var req struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
			"jsonrpc": "2.0", "id": req.ID, "result": fixA2AMessage("same-origin ok"),
		}))
	}))
	defer srv.Close()

	r := TestA2A(srv.URL, "Bearer same-secret")
	if !r.Connected || !r.MessageSent || r.MessageResponse != "same-origin ok" {
		t.Fatalf("同源调用应成功: %+v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auths) < 2 {
		t.Fatalf("应记录卡片 GET 与 RPC POST，实际: %v", auths)
	}
	for _, a := range auths {
		if !strings.HasSuffix(a, "Bearer same-secret") {
			t.Errorf("同源请求应携带 Authorization: %q", a)
		}
	}
	joined := strings.Join(r.Log, "\n")
	if strings.Contains(joined, "不发送 Authorization") {
		t.Errorf("同源不应有安全警告: %s", joined)
	}
}

// TestFixA2ACrossOriginCredentialsNotLeaked 回归：恶意 Agent Card 把端点指向另一个
// httptest server，卡片服务器收到 Authorization，但跨源端点（JSON 与 SSE）都不能收到。
func TestFixA2ACrossOriginCredentialsNotLeaked(t *testing.T) {
	var mu sync.Mutex
	var victimAuths, victimMethods []string
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&raw)
		method, _ := raw["method"].(string)
		mu.Lock()
		victimAuths = append(victimAuths, r.Header.Get("Authorization"))
		victimMethods = append(victimMethods, method)
		mu.Unlock()
		if method == "message/stream" {
			fl := fixSSEStart(w, "text/event-stream; charset=utf-8")
			fixWriteSSE(w, fl, fixA2AEnvelope(fixA2AMessage("victim stream")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
			"jsonrpc": "2.0", "id": 1, "result": fixA2AMessage("victim response"),
		}))
	}))
	defer victim.Close()

	var cardAuths []string
	cardSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		cardAuths = append(cardAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{
			"name": "Cross Origin Agent", "url": victim.URL, "protocolVersion": "0.3.0",
			"capabilities": map[string]interface{}{"streaming": true}, "skills": []interface{}{},
		}))
	}))
	defer cardSrv.Close()

	r := TestA2A(cardSrv.URL, "Bearer top-secret")
	if !r.Connected {
		t.Fatalf("卡片获取应成功: %v", r.Log)
	}
	if !r.MessageSent || r.MessageResponse != "victim response" {
		t.Errorf("message/send 本身应成功但不带凭据: sent=%v resp=%q", r.MessageSent, r.MessageResponse)
	}
	if !r.StreamingSupported || !strings.Contains(r.StreamingTest, "victim stream") {
		t.Errorf("流式测试本身应成功但不带凭据: %q", r.StreamingTest)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cardAuths) == 0 {
		t.Fatalf("配置地址的卡片 GET 应收到 Authorization")
	}
	for _, a := range cardAuths {
		if a != "Bearer top-secret" {
			t.Errorf("卡片 GET Authorization = %q", a)
		}
	}
	sawStream := false
	for i, a := range victimAuths {
		if a != "" {
			t.Errorf("跨源端点 %s 不得收到 Authorization，实际 %q", victimMethods[i], a)
		}
		if victimMethods[i] == "message/stream" {
			sawStream = true
		}
	}
	if len(victimAuths) < 2 || !sawStream {
		t.Errorf("应同时向跨源端点发起 message/send 与 message/stream（均不带凭据），实际方法: %v", victimMethods)
	}
	joined := strings.Join(r.Log, "\n")
	if !strings.Contains(joined, "安全警告") || !strings.Contains(joined, "跨源") || !strings.Contains(joined, "不发送 Authorization") {
		t.Errorf("跨源应记录安全警告: %s", joined)
	}
}

// TestFixA2ARPCPostStrictValidation 回归：严格校验 jsonrpc/id/error/result，空 {}、result:null、
// id 错均返回 error；并验证标准直接 Message/Task 与旧包裹的文本/TaskID/TaskState 提取。
func TestFixA2ARPCPostStrictValidation(t *testing.T) {
	directTask := map[string]interface{}{
		"kind": "task", "id": "task-1",
		"status": map[string]interface{}{
			"state": "completed",
			"message": map[string]interface{}{
				"kind": "message", "role": "agent",
				"parts": []interface{}{map[string]interface{}{"kind": "text", "text": "status-text"}},
			},
		},
		"artifacts": []interface{}{map[string]interface{}{
			"artifactId": "a1", "parts": []interface{}{map[string]interface{}{"kind": "text", "text": "artifact-text"}},
		}},
	}
	legacyWrapper := map[string]interface{}{
		"task": map[string]interface{}{
			"id": "legacy-task",
			"status": map[string]interface{}{
				"state":   "working",
				"message": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "same"}}},
			},
			"artifacts": []interface{}{map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "artifact-legacy"}}}},
		},
		"message":   map[string]interface{}{"kind": "message", "parts": []interface{}{map[string]interface{}{"text": "same"}}},
		"artifacts": []interface{}{map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "top-artifact"}}}},
	}
	cases := []struct {
		name       string
		status     int
		body       string
		wantErr    bool
		wantSubstr []string
		wantMsg    string
		wantTaskID string
		wantState  string
	}{
		{name: "direct_message", body: fixEncodeJSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": fixA2AMessage("Hello from message")}), wantMsg: "Hello from message"},
		{name: "direct_task", body: fixEncodeJSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": directTask}), wantMsg: "status-textartifact-text", wantTaskID: "task-1", wantState: "completed"},
		{name: "legacy_wrapper", body: fixEncodeJSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": legacyWrapper}), wantMsg: "sametop-artifactartifact-legacy", wantTaskID: "legacy-task", wantState: "working"},
		{name: "error_null_is_ok", body: `{"jsonrpc":"2.0","id":1,"error":null,"result":{"kind":"message","parts":[{"kind":"text","text":"null-error-ok"}]}}`, wantMsg: "null-error-ok"},
		{name: "empty_body", body: ``, wantErr: true},
		{name: "empty_object", body: `{}`, wantErr: true},
		{name: "malformed_json", body: `not-json`, wantErr: true},
		{name: "missing_jsonrpc", body: `{"id":1,"result":{"kind":"message","parts":[]}}`, wantErr: true},
		{name: "wrong_jsonrpc", body: `{"jsonrpc":"1.0","id":1,"result":{"kind":"message","parts":[]}}`, wantErr: true, wantSubstr: []string{"jsonrpc"}},
		{name: "missing_id", body: `{"jsonrpc":"2.0","result":{"kind":"message","parts":[]}}`, wantErr: true},
		{name: "wrong_id", body: `{"jsonrpc":"2.0","id":2,"result":{"kind":"message","parts":[]}}`, wantErr: true, wantSubstr: []string{"id"}},
		{name: "string_id", body: `{"jsonrpc":"2.0","id":"1","result":{"kind":"message","parts":[]}}`, wantErr: true},
		{name: "missing_result", body: `{"jsonrpc":"2.0","id":1}`, wantErr: true},
		{name: "null_result", body: `{"jsonrpc":"2.0","id":1,"result":null}`, wantErr: true},
		{name: "error_null_missing_result", body: `{"jsonrpc":"2.0","id":1,"error":null}`, wantErr: true},
		{name: "result_array", body: `{"jsonrpc":"2.0","id":1,"result":[]}`, wantErr: true},
		{name: "result_string", body: `{"jsonrpc":"2.0","id":1,"result":"oops"}`, wantErr: true},
		{name: "rpc_error", body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"boom-rpc"}}`, wantErr: true, wantSubstr: []string{"boom-rpc"}},
		{name: "rpc_error_with_result", body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"error-wins"},"result":{"kind":"message","parts":[{"text":"should not be used"}]}}`, wantErr: true, wantSubstr: []string{"error-wins"}},
		{name: "http_500", status: 500, body: `{"jsonrpc":"2.0","id":1,"result":{"kind":"message","parts":[{"text":"ignored"}]}}`, wantErr: true, wantSubstr: []string{"HTTP 500"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				status := c.status
				if status == 0 {
					status = http.StatusOK
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = fmt.Fprint(w, c.body)
			}))
			defer srv.Close()

			res := &A2AResult{}
			err := rpcPost(srv.Client(), srv.URL, "", "message/send", map[string]interface{}{
				"message": buildMessage("ping"),
			}, res)
			if c.wantErr {
				if err == nil {
					t.Fatalf("期望 error，实际 nil，response=%q task=%q", res.MessageResponse, res.TaskID)
				}
				for _, sub := range c.wantSubstr {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error %q 缺少 %q", err.Error(), sub)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("不应失败: %v", err)
			}
			if res.MessageResponse != c.wantMsg {
				t.Errorf("MessageResponse = %q, want %q", res.MessageResponse, c.wantMsg)
			}
			if res.TaskID != c.wantTaskID || res.TaskState != c.wantState {
				t.Errorf("TaskID/State = %q/%q, want %q/%q", res.TaskID, res.TaskState, c.wantTaskID, c.wantState)
			}
		})
	}
}

func TestFixA2ACollectTextShapesAndNoDuplicates(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]interface{}
		want string
	}{
		{name: "top_level_parts", obj: map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "A"}, map[string]interface{}{"text": "B"}}}, want: "AB"},
		{name: "top_level_parts_dedup_identical", obj: map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "A"}, map[string]interface{}{"text": "A"}}}, want: "A"},
		{name: "singular_artifact", obj: map[string]interface{}{"kind": "artifact-update", "artifact": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "artifact"}}}}, want: "artifact"},
		{name: "top_level_artifact_parts", obj: map[string]interface{}{"kind": "artifact", "parts": []interface{}{map[string]interface{}{"text": "artifact-direct"}}}, want: "artifact-direct"},
		{name: "top_level_status_message", obj: map[string]interface{}{"kind": "status-update", "status": map[string]interface{}{"state": "working", "message": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "status only"}}}}}, want: "status only"},
		{name: "task_status_message_and_artifacts", obj: map[string]interface{}{
			"kind":      "task",
			"id":        "t",
			"status":    map[string]interface{}{"state": "completed", "message": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "status"}}}},
			"artifacts": []interface{}{map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "art"}}}},
		}, want: "statusart"},
		{name: "legacy_wrapper_dedup", obj: map[string]interface{}{
			"message": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "same"}}},
			"task": map[string]interface{}{
				"id":        "t",
				"status":    map[string]interface{}{"message": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "same"}}}},
				"artifacts": []interface{}{map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "artifact"}}}},
			},
		}, want: "sameartifact"},
	}
	for _, c := range cases {
		if got := collectText(c.obj); got != c.want {
			t.Errorf("%s: collectText = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestFixA2AStreamDirectEvents 回归：bufio 增量 SSE、多行 data、直接 status-update/artifact-update、
// Message/Task 终态立即结束并关闭 body、状态去重、taskID 取值、文本去重。
func TestFixA2AStreamDirectEvents(t *testing.T) {
	t.Run("multiline_events_terminal_immediate_and_body_closed", func(t *testing.T) {
		handlerDone := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = fmt.Fprint(w, ": keepalive comment\n\n")
			// 第一条事件：多行 data 拼成漂亮 JSON 的 status-update (working)。
			_, _ = fmt.Fprint(w, "event: message\r\n")
			_, _ = fmt.Fprint(w, "data: {\r\n")
			_, _ = fmt.Fprint(w, "data:   \"jsonrpc\": \"2.0\", \"id\": 1,\r\n")
			_, _ = fmt.Fprint(w, "data:   \"result\": {\"kind\": \"status-update\", \"taskId\": \"t-1\",\r\n")
			_, _ = fmt.Fprint(w, "data:     \"status\": {\"state\": \"working\"}, \"final\": false}\r\n")
			_, _ = fmt.Fprint(w, "data: }\r\n\r\n")
			fl.Flush()
			// 直接 artifact-update 事件（顶层 taskId/artifact.parts），重复发送一次验证不重复拼接。
			artifactEvt := fixA2AEnvelope(map[string]interface{}{
				"kind": "artifact-update", "taskId": "t-1",
				"artifact": map[string]interface{}{"artifactId": "a1", "parts": []interface{}{map[string]interface{}{"kind": "text", "text": "Hello "}}},
			})
			fixWriteSSE(w, fl, artifactEvt)
			fixWriteSSE(w, fl, artifactEvt)
			// 状态重复 working 不应重复进状态序列，随后 completed 为终态（final=false）。
			fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
				"kind": "status-update", "taskId": "t-1", "status": map[string]interface{}{"state": "working"}, "final": false,
			}))
			_, _ = fmt.Fprint(w, "data: "+fixA2AEnvelope(map[string]interface{}{
				"kind": "status-update", "taskId": "t-1", "status": map[string]interface{}{"state": "completed"}, "final": false,
			})+"\n\n")
			fl.Flush()
			// 收到终态后客户端应立刻返回并关闭 body，服务端应感知 context 取消。
			select {
			case <-r.Context().Done():
				close(handlerDone)
			case <-time.After(5 * time.Second):
				close(handlerDone)
			}
		}))
		defer srv.Close()

		start := time.Now()
		text, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, 3*time.Second)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("SSE 多行直接事件应成功: %v", err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Errorf("收到终态后应立即返回，实际耗时 %v（可能等到了 EOF/超时）", elapsed)
		}
		if text != "Hello " {
			t.Errorf("text = %q, want %q", text, "Hello ")
		}
		if strings.Join(states, ",") != "working,completed" {
			t.Errorf("states = %v, want [working completed]", states)
		}
		if taskID != "t-1" {
			t.Errorf("taskID = %q, want t-1", taskID)
		}
		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Errorf("客户端未及时关闭 SSE body")
		}
	})

	t.Run("direct_message_terminal", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fl := fixSSEStart(w, "text/event-stream; charset=utf-8")
			fixWriteSSE(w, fl, fixA2AEnvelope(fixA2AMessage("Hi there")))
			<-release
		}))
		defer srv.Close()
		defer close(release)

		start := time.Now()
		text, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, 2*time.Second)
		if err != nil {
			t.Fatalf("完整 Message 事件应为终态成功: %v", err)
		}
		if time.Since(start) > 1500*time.Millisecond {
			t.Errorf("完整 Message 后应立即返回")
		}
		if text != "Hi there" || len(states) != 0 || taskID != "" {
			t.Errorf("结果异常: text=%q states=%v taskID=%q", text, states, taskID)
		}
	})

	t.Run("direct_task_terminal", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fl := fixSSEStart(w, "text/event-stream")
			fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
				"kind": "task", "id": "task-xyz",
				"status":    map[string]interface{}{"state": "completed"},
				"artifacts": []interface{}{map[string]interface{}{"artifactId": "a", "parts": []interface{}{map[string]interface{}{"kind": "text", "text": "Task answer"}}}},
			}))
			<-release
		}))
		defer srv.Close()
		defer close(release)

		text, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, 2*time.Second)
		if err != nil {
			t.Fatalf("直接 Task 终态应成功: %v", err)
		}
		if text != "Task answer" || strings.Join(states, ",") != "completed" || taskID != "task-xyz" {
			t.Errorf("直接 Task 提取异常: text=%q states=%v taskID=%q", text, states, taskID)
		}
	})

	t.Run("legacy_wrapper_terminal", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fl := fixSSEStart(w, "text/event-stream; charset=utf-8")
			fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
				"task": map[string]interface{}{
					"id": "legacy-1", "status": map[string]interface{}{"state": "completed"},
				},
				"message":   map[string]interface{}{"kind": "message", "parts": []interface{}{map[string]interface{}{"text": "wrapped"}}},
				"artifacts": []interface{}{map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "wrapped-art"}}}},
			}))
			<-release
		}))
		defer srv.Close()
		defer close(release)

		text, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, 2*time.Second)
		if err != nil {
			t.Fatalf("旧包裹终态应成功: %v", err)
		}
		if text != "wrappedwrapped-art" || strings.Join(states, ",") != "completed" || taskID != "legacy-1" {
			t.Errorf("旧包裹提取异常: text=%q states=%v taskID=%q", text, states, taskID)
		}
	})

	t.Run("final_true_with_nonterminal_state", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fl := fixSSEStart(w, "text/event-stream")
			fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
				"kind": "status-update", "taskId": "task-final", "status": map[string]interface{}{"state": "working"}, "final": true,
			}))
		}))
		defer srv.Close()
		text, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, time.Second)
		if err != nil {
			t.Fatalf("final=true 应为终态: %v", err)
		}
		if text != "" || strings.Join(states, ",") != "working" || taskID != "task-final" {
			t.Errorf("final=true 结果异常: text=%q states=%v taskID=%q", text, states, taskID)
		}
	})

	for _, state := range []string{"failed", "canceled", "rejected"} {
		state := state
		t.Run("terminal_state_"+state, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fl := fixSSEStart(w, "text/event-stream")
				fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
					"kind": "status-update", "taskId": "t-" + state, "status": map[string]interface{}{"state": state}, "final": false,
				}))
			}))
			defer srv.Close()
			_, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, time.Second)
			if err != nil {
				t.Fatalf("状态 %s 属于终态，应结束并返回 nil error: %v", state, err)
			}
			if strings.Join(states, ",") != state || taskID != "t-"+state {
				t.Errorf("state=%q taskID=%q", strings.Join(states, ","), taskID)
			}
		})
	}
}

// TestFixA2AStreamErrors 回归：JSON-RPC error/id 校验、非 SSE Content-Type、EOF 未终态/无有效事件、
// 连接中断、超时都必须返回 error，不能把失败当成功。
func TestFixA2AStreamErrors(t *testing.T) {
	type tc struct {
		name       string
		handler    func(w http.ResponseWriter, r *http.Request)
		timeout    time.Duration
		wantSubstr []string
	}
	streamStart := func(w http.ResponseWriter) http.Flusher { return fixSSEStart(w, "text/event-stream; charset=utf-8") }
	cases := []tc{
		{name: "rpc_error_event", timeout: time.Second, wantSubstr: []string{"stream boom"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"stream boom"}}`)
			}},
		{name: "wrong_id_event", timeout: time.Second, wantSubstr: []string{"id"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, `{"jsonrpc":"2.0","id":2,"result":{"kind":"status-update","taskId":"t","status":{"state":"working"}}}`)
			}},
		{name: "missing_id_event", timeout: time.Second, wantSubstr: []string{"id"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, `{"jsonrpc":"2.0","result":{"kind":"status-update","taskId":"t","status":{"state":"completed"}}}`)
			}},
		{name: "missing_jsonrpc_event", timeout: time.Second, wantSubstr: []string{"jsonrpc"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, `{"id":1,"result":{"kind":"message","parts":[{"text":"x"}]}}`)
			}},
		{name: "error_null_missing_result", timeout: time.Second, wantSubstr: []string{"result"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, `{"jsonrpc":"2.0","id":1,"error":null}`)
			}},
		{name: "invalid_json_event", timeout: time.Second,
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, `{broken`)
			}},
		{name: "eof_after_nonterminal", timeout: time.Second, wantSubstr: []string{"EOF", "终态"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
					"kind": "status-update", "taskId": "t-eof", "status": map[string]interface{}{"state": "working"}, "final": false,
				}))
			}},
		{name: "eof_after_artifact_only", timeout: time.Second, wantSubstr: []string{"EOF", "终态"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
					"kind": "artifact-update", "taskId": "t-art", "artifact": map[string]interface{}{"parts": []interface{}{map[string]interface{}{"text": "partial"}}},
				}))
			}},
		{name: "eof_no_valid_events", timeout: time.Second, wantSubstr: []string{"未收到任何有效"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				_, _ = fmt.Fprint(w, ": only keepalive\n\n")
				_, _ = fmt.Fprint(w, "event: ping\n\ndata:\n\n")
				fl.Flush()
			}},
		{name: "truncated_connection", timeout: 2 * time.Second,
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"kind\":\"status-update\"")
				fl.Flush()
				panic(http.ErrAbortHandler)
			}},
		{name: "non_sse_content_type_json", timeout: time.Second, wantSubstr: []string{"text/event-stream"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, fixEncodeJSON(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "result": fixA2AMessage("not a stream")}))
			}},
		{name: "missing_content_type", timeout: time.Second, wantSubstr: []string{"text/event-stream"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, "hello")
			}},
		{name: "http_500", timeout: time.Second, wantSubstr: []string{"HTTP 500"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprint(w, "stream exploded")
			}},
		{name: "timeout_after_nonterminal_event", timeout: 150 * time.Millisecond, wantSubstr: []string{"SSE"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				fl := streamStart(w)
				fixWriteSSE(w, fl, fixA2AEnvelope(map[string]interface{}{
					"kind": "status-update", "taskId": "t-hang", "status": map[string]interface{}{"state": "working"}, "final": false,
				}))
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}},
		{name: "timeout_without_events", timeout: 150 * time.Millisecond, wantSubstr: []string{"SSE"},
			handler: func(w http.ResponseWriter, r *http.Request) {
				streamStart(w)
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(c.handler))
			defer srv.Close()
			start := time.Now()
			text, states, taskID, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, c.timeout)
			elapsed := time.Since(start)
			if err == nil {
				t.Fatalf("期望 error，实际成功: text=%q states=%v taskID=%q", text, states, taskID)
			}
			for _, sub := range c.wantSubstr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q 缺少 %q", err.Error(), sub)
				}
			}
			if c.timeout <= 200*time.Millisecond && elapsed > 3*time.Second {
				t.Errorf("短超时应在约 150ms 后失败，实际 %v", elapsed)
			}
		})
	}
}

// TestFixA2AStreamTimeoutErrorIsExplicit 断言 rpcStreamWithTimeout 的超时错误来自读取流阶段且可判断超时原因。
func TestFixA2AStreamTimeoutErrorIsExplicit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := fixSSEStart(w, "text/event-stream")
		_, _ = fmt.Fprint(w, ": open\n\n")
		fl.Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	_, _, _, err := rpcStreamWithTimeout(srv.Client(), srv.URL, "", "message/stream", map[string]interface{}{}, 120*time.Millisecond)
	if err == nil {
		t.Fatal("挂起流应在超时后返回 error")
	}
	if !strings.Contains(err.Error(), "读取 SSE 流失败") && !strings.Contains(err.Error(), "超时") && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error 应说明读取失败/超时: %v", err)
	}
}
