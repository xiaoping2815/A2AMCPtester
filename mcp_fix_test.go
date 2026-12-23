package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fixMCPReq struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      interface{}            `json:"id"`
	Method  string                 `json:"method"`
	Params  map[string]interface{} `json:"params"`
}

func fixDecodeMCPReq(r *http.Request) (fixMCPReq, error) {
	var req fixMCPReq
	if r.Body == nil {
		return req, fmt.Errorf("nil body")
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	return req, err
}

func fixMCPJSONResult(w http.ResponseWriter, id interface{}, result map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result})
}

// TestFixMCPSSEInitializeSessionAndLists 回归：initialize/list/prompts 用多行 data 的 SSE
// 返回且服务端保持连接不关闭；客户端必须立即识别匹配响应，并在后续请求带上会话与版本头。
func TestFixMCPSSEInitializeSessionAndLists(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var methods []string
	record := func(m string) {
		mu.Lock()
		methods = append(methods, m)
		mu.Unlock()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer life-token" {
			t.Errorf("请求缺少 Authorization: %q", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			record("DELETE")
			if r.Header.Get("Mcp-Session-Id") != "sess-life" {
				t.Errorf("DELETE 缺少会话头: %q", r.Header.Get("Mcp-Session-Id"))
			}
			if r.Header.Get("MCP-Protocol-Version") != "2025-03-26" {
				t.Errorf("DELETE 缺少协议版本头: %q", r.Header.Get("MCP-Protocol-Version"))
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("非预期方法: %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		req, err := fixDecodeMCPReq(r)
		if err != nil {
			t.Errorf("请求 JSON 解码失败: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		record(req.Method)
		switch req.Method {
		case "initialize":
			if r.Header.Get("Mcp-Session-Id") != "" {
				t.Errorf("initialize 不应携带 Mcp-Session-Id: %q", r.Header.Get("Mcp-Session-Id"))
			}
			if r.Header.Get("MCP-Protocol-Version") != "" {
				t.Errorf("initialize 不应携带 MCP-Protocol-Version: %q", r.Header.Get("MCP-Protocol-Version"))
			}
			w.Header().Set("Mcp-Session-Id", "sess-life")
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			// 注释、空行、event 字段以及跨多行 data 的漂亮 JSON。
			_, _ = fmt.Fprint(w, ": keep-alive comment\r\n\r\n")
			_, _ = fmt.Fprint(w, "event: message\r\n")
			_, _ = fmt.Fprint(w, "data: {\r\n")
			_, _ = fmt.Fprint(w, "data:   \"jsonrpc\": \"2.0\", \"id\": 1,\r\n")
			_, _ = fmt.Fprint(w, "data:   \"result\": {\r\n")
			_, _ = fmt.Fprint(w, "data:     \"protocolVersion\": \"2025-03-26\",\r\n")
			_, _ = fmt.Fprint(w, "data:     \"capabilities\": {\"tools\": {}, \"resources\": {}, \"prompts\": {}},\r\n")
			_, _ = fmt.Fprint(w, "data:     \"serverInfo\": {\"name\": \"fix-sse\", \"version\": \"1.2.3\"},\r\n")
			_, _ = fmt.Fprint(w, "data:     \"instructions\": \"Be nice\"\r\n")
			_, _ = fmt.Fprint(w, "data:   }\r\n")
			_, _ = fmt.Fprint(w, "data: }\r\n\r\n")
			fl.Flush()
			<-release
		case "notifications/initialized":
			if _, hasID := reqMapID(req); hasID {
				t.Errorf("initialized 通知不应带 id: %#v", req.ID)
			}
			if r.Header.Get("Mcp-Session-Id") != "sess-life" {
				t.Errorf("initialized 缺少会话头: %q", r.Header.Get("Mcp-Session-Id"))
			}
			if r.Header.Get("MCP-Protocol-Version") != "2025-03-26" {
				t.Errorf("initialized 缺少协商版本头: %q", r.Header.Get("MCP-Protocol-Version"))
			}
			// 200 + JSON 的通知响应也应正常解码并接受。
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `{"jsonrpc":"2.0","id":null,"result":{}}`)
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "sess-life" {
				t.Errorf("tools/list 缺少会话头: %q", r.Header.Get("Mcp-Session-Id"))
			}
			if r.Header.Get("MCP-Protocol-Version") != "2025-03-26" {
				t.Errorf("tools/list 缺少协商版本头: %q", r.Header.Get("MCP-Protocol-Version"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			page, _ := req.Params["cursor"].(string)
			switch fmt.Sprint(req.ID) {
			case "10":
				if page != "" {
					t.Errorf("第一页不应有 cursor: %q", page)
				}
				_, _ = fmt.Fprint(w, ": heartbeat\n\n")
				_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":10,\"result\":{\"tools\":[{\"name\":\"echo\",\"description\":\"Echo tool\"}],\"nextCursor\":\"page-2\"}}\n\n")
			case "11":
				if page != "page-2" {
					t.Errorf("第二页 cursor = %q", page)
				}
				_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":11,\"result\":{\"tools\":[{\"name\":\"sum\",\"description\":\"Sum tool\"}]}}\n\n")
			default:
				t.Errorf("tools/list 非预期 id: %v", req.ID)
				_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%v,\"error\":{\"code\":-32600,\"message\":\"bad id\"}}\n\n", req.ID)
			}
			fl.Flush()
			<-release
		case "resources/list":
			if r.Header.Get("Mcp-Session-Id") != "sess-life" || r.Header.Get("MCP-Protocol-Version") != "2025-03-26" {
				t.Errorf("resources/list 缺少会话/版本头")
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jsonrpc": "2.0", "id": 20,
				"result": map[string]interface{}{"resources": []interface{}{
					map[string]interface{}{"uri": "file:///a.txt", "name": "a", "description": "resource a"},
				}},
			})
		case "prompts/list":
			if r.Header.Get("Mcp-Session-Id") != "sess-life" || r.Header.Get("MCP-Protocol-Version") != "2025-03-26" {
				t.Errorf("prompts/list 缺少会话/版本头")
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":30,\"result\":{\"prompts\":[]}}\n\n")
			fl.Flush()
			<-release
		default:
			t.Errorf("非预期 MCP 方法: %s", req.Method)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer close(release)

	start := time.Now()
	result := TestMCP(srv.URL, "Bearer life-token", "auto", []string{"2025-03-26"})
	elapsed := time.Since(start)
	if !result.Connected {
		t.Fatalf("SSE initialize 应成功，日志: %v", result.Log)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("匹配到 SSE 响应后应立即返回，实际耗时 %v", elapsed)
	}
	if result.NegotiatedVersion != "2025-03-26" {
		t.Errorf("NegotiatedVersion = %q", result.NegotiatedVersion)
	}
	if result.ServerName != "fix-sse" || result.ServerVersion != "1.2.3" || result.ServerInstructions != "Be nice" {
		t.Errorf("server info/instructions 异常: %+v", result)
	}
	if len(result.Tools) != 2 || result.Tools[0].Name != "echo" || result.Tools[1].Name != "sum" {
		t.Errorf("tools 分页解析异常: %+v", result.Tools)
	}
	if len(result.Resources) != 1 || result.Resources[0].URI != "file:///a.txt" {
		t.Errorf("resources 解析异常: %+v", result.Resources)
	}
	if len(result.Prompts) != 0 {
		t.Errorf("prompts 应为空: %+v", result.Prompts)
	}
	if result.PageCount != 4 {
		t.Errorf("PageCount = %d, want 4", result.PageCount)
	}

	mu.Lock()
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	var seq []string
	for _, m := range gotMethods {
		if m != http.MethodDelete {
			seq = append(seq, m)
		}
	}
	wantSeq := []string{"initialize", "notifications/initialized", "tools/list", "tools/list", "resources/list", "prompts/list"}
	if strings.Join(seq, ",") != strings.Join(wantSeq, ",") {
		t.Errorf("方法顺序 = %v, want %v", seq, wantSeq)
	}
}

func reqMapID(req fixMCPReq) (interface{}, bool) {
	// json.Unmarshal 到 interface{} 时缺失字段为 nil；显式 null 也会是 nil，初始化请求 id 非 nil。
	if req.ID == nil {
		return nil, false
	}
	return req.ID, true
}

// TestFixMCPCallToolInitializesWithFallback 回归：CallTool 必须先 initialize（版本回退）
// + initialized 通知，再携带会话/协议头调用 tools/call；SSE 中的进度通知应跳过，读取到匹配响应立即返回。
func TestFixMCPCallToolInitializesWithFallback(t *testing.T) {
	versions := dedupeVersions(DefaultVersions())
	if len(versions) == 0 {
		t.Fatal("DefaultVersions 为空")
	}
	accepted := versions[len(versions)-1]
	release := make(chan struct{})
	var mu sync.Mutex
	var attempted []string
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer call-token" {
			t.Errorf("CallTool 请求缺少 Authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodDelete {
			mu.Lock()
			methods = append(methods, "DELETE")
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		req, err := fixDecodeMCPReq(r)
		if err != nil {
			t.Errorf("请求解码失败: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		methods = append(methods, req.Method)
		mu.Unlock()
		switch req.Method {
		case "initialize":
			ver, _ := req.Params["protocolVersion"].(string)
			mu.Lock()
			attempted = append(attempted, ver)
			mu.Unlock()
			if r.Header.Get("Mcp-Session-Id") != "" || r.Header.Get("MCP-Protocol-Version") != "" {
				t.Errorf("initialize 不应带会话/版本头")
			}
			if ver != accepted {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jsonrpc": "2.0", "id": 1,
					"error": map[string]interface{}{"code": -32602, "message": "Unsupported protocol version: " + ver},
				})
				return
			}
			w.Header().Set("Mcp-Session-Id", "sess-call")
			fixMCPJSONResult(w, 1, map[string]interface{}{
				"protocolVersion": accepted,
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
				"serverInfo":      map[string]string{"name": "call-server", "version": "9.9"},
			})
		case "notifications/initialized":
			if _, hasID := reqMapID(req); hasID {
				t.Errorf("initialized 通知不应带 id")
			}
			if r.Header.Get("Mcp-Session-Id") != "sess-call" || r.Header.Get("MCP-Protocol-Version") != accepted {
				t.Errorf("initialized 会话/版本头错误: session=%q version=%q", r.Header.Get("Mcp-Session-Id"), r.Header.Get("MCP-Protocol-Version"))
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") != "sess-call" || r.Header.Get("MCP-Protocol-Version") != accepted {
				t.Errorf("tools/call 会话/版本头错误: session=%q version=%q", r.Header.Get("Mcp-Session-Id"), r.Header.Get("MCP-Protocol-Version"))
			}
			if fmt.Sprint(req.ID) != "999" {
				t.Errorf("tools/call id = %v, want 999", req.ID)
			}
			if req.Params["name"] != "echo" {
				t.Errorf("tools/call name = %v", req.Params["name"])
			}
			args, _ := req.Params["arguments"].(map[string]interface{})
			if args["text"] != "hi" {
				t.Errorf("tools/call arguments = %#v", req.Params["arguments"])
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			_, _ = fmt.Fprint(w, ": stream open\n\n")
			// 进度通知（无 id）与日志通知应被忽略。
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n")
			_, _ = fmt.Fprint(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"level\":\"info\",\"data\":\"working\"}}\n\n")
			// 多行 data 的最终响应，带 error:null。
			_, _ = fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":999,\r\n")
			_, _ = fmt.Fprint(w, "data:  \"error\":null,\r\n")
			_, _ = fmt.Fprint(w, "data:  \"result\":{\"content\":[{\"type\":\"text\",\"text\":\"tool says hi\"},{\"type\":\"text\",\"text\":\"second line\"}],\"isError\":false}}\r\n\r\n")
			fl.Flush()
			<-release
		default:
			t.Errorf("非预期方法: %s", req.Method)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	defer close(release)

	start := time.Now()
	text, err := CallTool(srv.URL, "Bearer call-token", "echo", map[string]interface{}{"text": "hi"})
	if err != nil {
		t.Fatalf("CallTool 失败: %v", err)
	}
	if text != "tool says hi\nsecond line" {
		t.Errorf("CallTool text = %q", text)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("CallTool 未在匹配 SSE 响应后立即返回")
	}
	mu.Lock()
	gotAttempts := append([]string(nil), attempted...)
	gotMethods := append([]string(nil), methods...)
	mu.Unlock()
	if len(gotAttempts) != len(versions) {
		t.Errorf("initialize 尝试版本 = %v, want %v", gotAttempts, versions)
	}
	for i, v := range versions {
		if i < len(gotAttempts) && gotAttempts[i] != v {
			t.Errorf("初始化回退顺序 = %v, want %v", gotAttempts, versions)
			break
		}
	}
	var seq []string
	for _, m := range gotMethods {
		if m != "DELETE" {
			seq = append(seq, m)
		}
	}
	want := []string{"initialize"}
	for i := 0; i < len(versions)-1; i++ {
		want = append(want, "initialize")
	}
	want = append(want, "notifications/initialized", "tools/call")
	if strings.Join(seq, ",") != strings.Join(want, ",") {
		t.Errorf("CallTool 请求顺序 = %v, want %v", seq, want)
	}
}

func fixMCPEvent(data string) string {
	return "data: " + data + "\n\n"
}

// TestFixMCPCallToolResultValidation 覆盖 CallTool 的严格 JSON-RPC/result 校验、
// isError、结构化内容回退以及 JSON/SSE 两种响应解码。
func TestFixMCPCallToolResultValidation(t *testing.T) {
	type tc struct {
		name       string
		ctype      string
		status     int
		body       string
		wantErr    bool
		wantText   string
		wantSubstr []string
	}
	validText := `{"jsonrpc":"2.0","id":999,"result":{"content":[{"type":"text","text":"hello"}],"isError":false}}`
	cases := []tc{
		{name: "text_json", ctype: "application/json", status: 200, body: validText, wantText: "hello"},
		{name: "error_null_then_result", ctype: "application/json", status: 200, wantText: "ok",
			body: `{"jsonrpc":"2.0","id":999,"error":null,"result":{"content":[{"type":"text","text":"ok"}]}}`},
		{name: "structured_without_text", ctype: "application/json", status: 200,
			body:       `{"jsonrpc":"2.0","id":999,"result":{"content":[{"type":"image","mimeType":"image/png","data":"AAAA"}],"structuredContent":{"value":42}}}`,
			wantSubstr: []string{`"structuredContent"`, `"image/png"`, `"value":42`}},
		{name: "is_error_true", ctype: "application/json", status: 200, wantErr: true, wantSubstr: []string{"boom", "isError"},
			body: `{"jsonrpc":"2.0","id":999,"result":{"isError":true,"content":[{"type":"text","text":"boom"}]}}`},
		{name: "sse_text", ctype: "text/event-stream; charset=utf-8", status: 200, wantText: "from sse",
			body: ": hi\n\n" + fixMCPEvent(`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`) + fixMCPEvent(`{"jsonrpc":"2.0","id":999,"result":{"content":[{"type":"text","text":"from sse"}]}}`) + ": trailing stream still open\n\n"},
		{name: "sse_is_error_true", ctype: "text/event-stream", status: 200, wantErr: true, wantSubstr: []string{"sse boom", "isError"},
			body: fixMCPEvent(`{"jsonrpc":"2.0","id":999,"result":{"isError":true,"content":[{"type":"text","text":"sse boom"}]}}`)},
		{name: "sse_error_object", ctype: "text/event-stream", status: 200, wantErr: true, wantSubstr: []string{"sse rpc error"},
			body: fixMCPEvent(`{"jsonrpc":"2.0","id":999,"error":{"code":-32000,"message":"sse rpc error"}}`)},
		{name: "sse_malformed_json", ctype: "text/event-stream", status: 200, wantErr: true, body: "data: {broken\n\n"},
		{name: "sse_wrong_id_eof", ctype: "text/event-stream", status: 200, wantErr: true, body: fixMCPEvent(`{"jsonrpc":"2.0","id":123,"result":{"content":[{"type":"text","text":"wrong"}]}}`)},
		{name: "missing_result", ctype: "application/json", status: 200, wantErr: true, body: `{"jsonrpc":"2.0","id":999}`},
		{name: "null_result", ctype: "application/json", status: 200, wantErr: true, body: `{"jsonrpc":"2.0","id":999,"result":null}`},
		{name: "result_not_object", ctype: "application/json", status: 200, wantErr: true, body: `{"jsonrpc":"2.0","id":999,"result":[1,2]}`},
		{name: "wrong_id", ctype: "application/json", status: 200, wantErr: true, body: `{"jsonrpc":"2.0","id":777,"result":{"content":[{"type":"text","text":"wrong"}]}}`},
		{name: "string_id", ctype: "application/json", status: 200, wantErr: true, body: `{"jsonrpc":"2.0","id":"999","result":{"content":[{"type":"text","text":"wrong"}]}}`},
		{name: "missing_jsonrpc", ctype: "application/json", status: 200, wantErr: true, body: `{"id":999,"result":{"content":[{"type":"text","text":"wrong"}]}}`},
		{name: "rpc_error", ctype: "application/json", status: 200, wantErr: true, wantSubstr: []string{"tool failed"},
			body: `{"jsonrpc":"2.0","id":999,"error":{"code":-32000,"message":"tool failed"}}`},
		{name: "empty_response", ctype: "application/json", status: 200, wantErr: true, body: ""},
		{name: "http_500", ctype: "application/json", status: 500, wantErr: true, wantSubstr: []string{"HTTP 500"},
			body: `{"jsonrpc":"2.0","id":999,"result":{"content":[{"type":"text","text":"should not succeed"}]}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req, err := fixDecodeMCPReq(r)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch req.Method {
				case "initialize":
					ver, _ := req.Params["protocolVersion"].(string)
					fixMCPJSONResult(w, 1, map[string]interface{}{
						"protocolVersion": ver,
						"capabilities":    map[string]interface{}{},
						"serverInfo":      map[string]string{"name": "stub", "version": "1"},
					})
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/call":
					if c.ctype != "" {
						w.Header().Set("Content-Type", c.ctype)
					}
					status := c.status
					if status == 0 {
						status = 200
					}
					w.WriteHeader(status)
					if c.body != "" {
						_, _ = fmt.Fprint(w, c.body)
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			text, err := CallTool(srv.URL, "", "echo", map[string]interface{}{})
			if c.wantErr {
				if err == nil {
					t.Fatalf("期望 error，实际成功 text=%q", text)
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
			if c.wantText != "" && text != c.wantText {
				t.Errorf("text = %q, want %q", text, c.wantText)
			}
			for _, sub := range c.wantSubstr {
				if !strings.Contains(text, sub) {
					t.Errorf("text %q 缺少 %q", text, sub)
				}
			}
		})
	}
}

// TestFixMCPInvalidURLNoPanic 回归：畸形 URL 不得 panic；TestMCP/CallTool 应失败返回。
func TestFixMCPInvalidURLNoPanic(t *testing.T) {
	badURLs := []string{"http://[::1", "http://[::1]:bad", "://missing-scheme", "http://%41", "http://exa mple.com/mcp"}
	for _, bad := range badURLs {
		bad := bad
		t.Run(bad, func(t *testing.T) {
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("TestMCP 发生 panic: %v", p)
					}
				}()
				r := TestMCP(bad, "", "auto", []string{"2025-11-25"})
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
						t.Fatalf("CallTool 发生 panic: %v", p)
					}
				}()
				text, err := CallTool(bad, "", "echo", map[string]interface{}{})
				if err == nil {
					t.Errorf("非法 URL 的 CallTool 应返回 error，实际 text=%q", text)
				}
			}()
		})
	}
}

// TestFixMCPProtocolVersionValidation 回归：只有非空且属于客户端支持集合的 protocolVersion
// 才能 Connected；缺失、空串、null、非字符串、任意旧版本、错误响应都失败。
func TestFixMCPProtocolVersionValidation(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantLog  string
		wantFail bool
	}{
		{name: "missing", body: `{"jsonrpc":"2.0","id":1,"result":{"capabilities":{}}}`, wantLog: "protocolVersion", wantFail: true},
		{name: "empty", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"","capabilities":{}}}`, wantLog: "protocolVersion", wantFail: true},
		{name: "blank", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"   ","capabilities":{}}}`, wantLog: "protocolVersion", wantFail: true},
		{name: "null", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":null,"capabilities":{}}}`, wantLog: "protocolVersion", wantFail: true},
		{name: "number", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":20251125,"capabilities":{}}}`, wantLog: "protocolVersion", wantFail: true},
		{name: "old_unsupported", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{}}}`, wantLog: "不兼容", wantFail: true},
		{name: "rpc_error", body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Unsupported protocol version"}}`, wantLog: "Unsupported protocol version", wantFail: true},
		{name: "missing_result", body: `{"jsonrpc":"2.0","id":1}`, wantLog: "result", wantFail: true},
		{name: "null_result", body: `{"jsonrpc":"2.0","id":1,"result":null}`, wantLog: "result", wantFail: true},
		{name: "wrong_jsonrpc", body: `{"jsonrpc":"1.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, wantLog: "jsonrpc", wantFail: true},
		{name: "wrong_id", body: `{"jsonrpc":"2.0","id":2,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, wantLog: "id", wantFail: true},
		{name: "malformed_json", body: `{"jsonrpc":"2.0","id":1,"result":`, wantLog: "解析", wantFail: true},
		{name: "valid", body: `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`, wantFail: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req, err := fixDecodeMCPReq(r)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if req.Method == "notifications/initialized" {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, c.body)
			}))
			defer srv.Close()

			r := TestMCP(srv.URL, "", "auto", []string{"2025-11-25"})
			if c.wantFail {
				if r.Connected {
					t.Fatalf("非法初始化响应不应 Connected: %+v", r)
				}
				if strings.Contains(r.FormatReport(), "结论: ✅") {
					t.Errorf("失败报告不应显示成功")
				}
			} else if !r.Connected || r.NegotiatedVersion != "2025-11-25" {
				t.Fatalf("合法响应应成功: %+v", r)
			}
			if c.wantLog != "" {
				joined := strings.Join(r.Log, "\n")
				if !strings.Contains(joined, c.wantLog) {
					t.Errorf("日志缺少 %q: %s", c.wantLog, joined)
				}
			}
		})
	}
}

// TestFixMCPAutoVersionFallback 回归：自动模式尝试多个版本；服务器回不支持版本时继续下一个，
// 服务器返回的支持集合内版本作为协商版本，后续请求正确带会话头与协商版本头。
func TestFixMCPAutoVersionFallback(t *testing.T) {
	versions := []string{"2099-01-01", "2025-11-25"}
	var mu sync.Mutex
	var requested []string
	var initSessions, initProtocols []string
	var listSession, listProtocol string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := fixDecodeMCPReq(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			ver, _ := req.Params["protocolVersion"].(string)
			mu.Lock()
			requested = append(requested, ver)
			initSessions = append(initSessions, r.Header.Get("Mcp-Session-Id"))
			initProtocols = append(initProtocols, r.Header.Get("MCP-Protocol-Version"))
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", "sess-fallback")
			returned := "1999-12-31" // 第一个请求的版本不在客户端支持集合
			if ver == "2025-11-25" {
				returned = "2025-11-25"
			}
			fixMCPJSONResult(w, 1, map[string]interface{}{
				"protocolVersion": returned,
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
				"serverInfo":      map[string]string{"name": "fallback", "version": "1"},
			})
		case "notifications/initialized":
			if r.Header.Get("Mcp-Session-Id") != "sess-fallback" || r.Header.Get("MCP-Protocol-Version") != "2025-11-25" {
				t.Errorf("initialized 头错误: session=%q proto=%q", r.Header.Get("Mcp-Session-Id"), r.Header.Get("MCP-Protocol-Version"))
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			mu.Lock()
			listSession = r.Header.Get("Mcp-Session-Id")
			listProtocol = r.Header.Get("MCP-Protocol-Version")
			mu.Unlock()
			fixMCPJSONResult(w, req.ID, map[string]interface{}{"tools": []interface{}{map[string]interface{}{"name": "echo"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := TestMCP(srv.URL, "", "auto", versions)
	if !r.Connected {
		t.Fatalf("自动回退应成功，日志: %v", r.Log)
	}
	if r.NegotiatedVersion != "2025-11-25" {
		t.Errorf("NegotiatedVersion = %q, want 2025-11-25", r.NegotiatedVersion)
	}
	if !r.AutoDetected {
		t.Errorf("AutoDetected 应为 true")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requested) != 2 || requested[0] != "2099-01-01" || requested[1] != "2025-11-25" {
		t.Errorf("尝试版本顺序 = %v", requested)
	}
	for i := range requested {
		if initSessions[i] != "" || initProtocols[i] != "" {
			t.Errorf("initialize 不应携带会话/版本头: session=%q protocol=%q", initSessions[i], initProtocols[i])
		}
	}
	if listSession != "sess-fallback" || listProtocol != "2025-11-25" {
		t.Errorf("tools/list 头 = session %q protocol %q", listSession, listProtocol)
	}
	if !strings.Contains(strings.Join(r.Log, "\n"), "不兼容") {
		t.Errorf("应记录版本不兼容原因: %v", r.Log)
	}
}

func TestFixMCPManualVersionMustMatchReturnedVersion(t *testing.T) {
	var mu sync.Mutex
	initCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := fixDecodeMCPReq(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Method == "initialize" {
			mu.Lock()
			initCalls++
			mu.Unlock()
			// 即使该版本出现在配置 versions 中，手动指定的也是 2099-01-01，不属于明确支持集合。
			fixMCPJSONResult(w, 1, map[string]interface{}{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]interface{}{},
			})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	r := TestMCP(srv.URL, "", "2099-01-01", []string{"2099-01-01", "2025-11-25"})
	if r.Connected {
		t.Fatalf("手动指定版本返回其他版本应判不兼容失败: %+v", r)
	}
	if r.AutoDetected {
		t.Errorf("手动指定时 AutoDetected 应为 false")
	}
	if !strings.Contains(strings.Join(r.Log, "\n"), "不兼容") {
		t.Errorf("应记录不兼容: %v", r.Log)
	}
	mu.Lock()
	defer mu.Unlock()
	if initCalls != 1 {
		t.Errorf("手动指定只应尝试一次 initialize，实际 %d", initCalls)
	}
}

// TestFixMCPListAllFailures 回归：列表请求的非 200、解析失败、JSON-RPC error、缺 result、
// 声明能力对应数组缺失/类型不对都必须使整个 TestMCP 失败，不能显示成功。
func TestFixMCPListAllFailures(t *testing.T) {
	type tc struct {
		name        string
		capKey      string
		method      string
		id          int
		key         string
		status      int
		body        string
		wantConnect bool
		wantLog     string
	}
	cases := []tc{
		{name: "tools_http_500", capKey: "tools", method: "tools/list", id: 10, key: "tools", status: 500, body: `{"error":"list down"}`, wantLog: "tools/list"},
		{name: "tools_invalid_json", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `not json`, wantLog: "tools/list"},
		{name: "tools_rpc_error", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"error":{"code":-32603,"message":"list exploded"}}`, wantLog: "list exploded"},
		{name: "tools_missing_result", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"error":null}`, wantLog: "result"},
		{name: "tools_null_result", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"result":null}`, wantLog: "result"},
		{name: "tools_missing_array", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"result":{"nextCursor":"x"}}`, wantLog: "缺少"},
		{name: "tools_wrong_array_type", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"result":{"tools":{"name":"echo"}}}`, wantLog: "不是数组"},
		{name: "tools_null_array", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"result":{"tools":null}}`, wantLog: "不是数组"},
		{name: "tools_ok_error_null", capKey: "tools", method: "tools/list", id: 10, key: "tools", body: `{"jsonrpc":"2.0","id":10,"error":null,"result":{"tools":[{"name":"echo","description":"ok"}]}}`, wantConnect: true},
		{name: "resources_missing_array", capKey: "resources", method: "resources/list", id: 20, key: "resources", body: `{"jsonrpc":"2.0","id":20,"result":{}}`, wantLog: "resources/list"},
		{name: "resources_wrong_type", capKey: "resources", method: "resources/list", id: 20, key: "resources", body: `{"jsonrpc":"2.0","id":20,"result":{"resources":"nope"}}`, wantLog: "不是数组"},
		{name: "prompts_missing_array", capKey: "prompts", method: "prompts/list", id: 30, key: "prompts", body: `{"jsonrpc":"2.0","id":30,"result":{"prompts":true}}`, wantLog: "prompts/list"},
		{name: "prompts_ok", capKey: "prompts", method: "prompts/list", id: 30, key: "prompts", body: `{"jsonrpc":"2.0","id":30,"result":{"prompts":[{"name":"p","description":"d"}]}}`, wantConnect: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var listCalled int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req, err := fixDecodeMCPReq(r)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch req.Method {
				case "initialize":
					fixMCPJSONResult(w, 1, map[string]interface{}{
						"protocolVersion": "2025-11-25",
						"capabilities":    map[string]interface{}{c.capKey: map[string]interface{}{}},
						"serverInfo":      map[string]string{"name": "list-server", "version": "1"},
					})
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case c.method:
					listCalled++
					status := c.status
					if status == 0 {
						status = 200
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, c.body)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			r := TestMCP(srv.URL, "", "auto", []string{"2025-11-25"})
			if listCalled != 1 {
				t.Errorf("%s 调用次数 = %d, want 1", c.method, listCalled)
			}
			if c.wantConnect {
				if !r.Connected {
					t.Fatalf("应成功，日志: %v", r.Log)
				}
				return
			}
			if r.Connected {
				t.Fatalf("列表失败时 Connected 必须为 false: %+v", r)
			}
			joined := strings.Join(r.Log, "\n")
			if c.wantLog != "" && !strings.Contains(joined, c.wantLog) {
				t.Errorf("日志缺少 %q: %s", c.wantLog, joined)
			}
			report := r.FormatReport()
			if strings.Contains(report, "结论: ✅") || strings.Contains(report, "✅ 连接成功") {
				t.Errorf("失败报告不应显示成功: %s", report)
			}
		})
	}
}

func TestFixMCPUndeclaredCapabilitiesSkipped(t *testing.T) {
	var toolsCalls, resourcesCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := fixDecodeMCPReq(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "initialize":
			fixMCPJSONResult(w, 1, map[string]interface{}{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]interface{}{"resources": map[string]interface{}{}},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			toolsCalls++
			w.WriteHeader(http.StatusInternalServerError)
		case "prompts/list":
			t.Errorf("未声明 prompts 却调用了 prompts/list")
			w.WriteHeader(http.StatusInternalServerError)
		case "resources/list":
			resourcesCalls++
			fixMCPJSONResult(w, req.ID, map[string]interface{}{"resources": []interface{}{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := TestMCP(srv.URL, "", "auto", []string{"2025-11-25"})
	if !r.Connected {
		t.Fatalf("未声明的能力应跳过而不失败: %v", r.Log)
	}
	if toolsCalls != 0 || resourcesCalls != 1 {
		t.Errorf("toolsCalls=%d resourcesCalls=%d, want 0/1", toolsCalls, resourcesCalls)
	}
}

// TestFixMCPResponseLimits 直接校验上限/读取错误辅助函数，避免在单测里分配超大内存。
func TestFixMCPResponseLimits(t *testing.T) {
	got, err := readLimitedBody(strings.NewReader("12345"), 5)
	if err != nil || string(got) != "12345" {
		t.Fatalf("恰好等于上限应成功: %q, %v", got, err)
	}
	if _, err := readLimitedBody(strings.NewReader("123456"), 5); err == nil {
		t.Errorf("超过上限应返回错误")
	}
	if _, err := readLimitedBody(errReader{}, 5); err == nil {
		t.Errorf("底层读取错误应返回错误")
	}
	// maxMCPResponseBytes 常量至少是 16MiB（本任务约定）。
	if maxMCPResponseBytes < 16<<20 {
		t.Errorf("maxMCPResponseBytes = %d, want >= 16MiB", maxMCPResponseBytes)
	}
	if MCPClientVersion != currentVersion {
		t.Errorf("MCPClientVersion=%q 应引用 currentVersion=%q", MCPClientVersion, currentVersion)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
