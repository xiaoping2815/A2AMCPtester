package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBugfixResolveSecretMissingFile(t *testing.T) {
	missing := "file:" + filepath.Join(t.TempDir(), "missing.txt")
	if got := ResolveSecret(missing); got != "" {
		t.Fatalf("missing file secret must resolve empty, got %q", got)
	}
	if got := ResolveSecret("env:A2AMCP_DEFINITELY_MISSING_ENV"); got != "" {
		t.Fatalf("missing env secret must resolve empty, got %q", got)
	}
	if got := ResolveSecret("plain-token"); got != "plain-token" {
		t.Fatalf("plaintext secret changed: %q", got)
	}
	keyFile := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(keyFile, []byte("\uFEFF  secret-value \r\nsecond-line"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveSecret("file:" + keyFile); got != "secret-value" {
		t.Fatalf("file secret = %q", got)
	}
	if h := (&AuthConfig{Type: "bearer", Token: missing}).BearerHeader(); h != "" {
		t.Fatalf("missing file bearer must not send literal path: %q", h)
	}
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	_, err := ChatCompletion(OpenAIConfig{BaseURL: srv.URL, Model: "m", APIKey: missing, Temperature: 0.5}, []ChatMessage{{Role: "user", Content: "hi"}})
	if err == nil || !strings.Contains(err.Error(), "未解析到内容") || hits != 0 {
		t.Fatalf("missing file API key should fail before request: err=%v hits=%d", err, hits)
	}
}

func TestBugfixConversationHistoryKeepsOldSuccesses(t *testing.T) {
	c := &Conversation{}
	for i := 0; i < 25; i++ {
		c.Turns = append(c.Turns, ConversationTurn{Prompt: fmt.Sprintf("old-%d", i), Success: true, LLM: OpenAIChatResult{Content: "ok"}})
	}
	for i := 0; i < 20; i++ {
		c.Turns = append(c.Turns, ConversationTurn{Prompt: "recent-fail", Success: false})
	}
	h := conversationHistory(c)
	if len(h) != 40 {
		t.Fatalf("expected 20 successful turns -> 40 messages, got %d", len(h))
	}
	if h[0].Content != "old-5" || h[len(h)-2].Content != "old-24" {
		t.Fatalf("wrong retained turns: first=%q last=%q", h[0].Content, h[len(h)-2].Content)
	}
}

func TestBugfixConversationClipping(t *testing.T) {
	setupTempConfig(t, nil)
	huge := strings.Repeat("大", 50000)
	res := ChatAndSendResult{
		Success: true, Prompt: "p",
		LLM: OpenAIChatResult{Success: true, Content: huge, ReasoningContent: huge},
		A2A: A2AMessageResult{Success: true, Response: huge, Log: make([]string, 80)},
	}
	for i := range res.A2A.Log {
		res.A2A.Log[i] = huge
	}
	c, err := appendConversationTurn("", "m", "a", "M", "A", "p", res)
	if err != nil {
		t.Fatal(err)
	}
	turn := c.Turns[0]
	if len([]rune(turn.LLM.Content)) > maxConversationLLMContentRunes+1 || len([]rune(turn.LLM.ReasoningContent)) > maxConversationReasoningRunes+1 || len([]rune(turn.A2A.Response)) > maxConversationA2AResponseRunes+1 {
		t.Fatalf("stored fields not clipped: llm=%d reasoning=%d a2a=%d", len([]rune(turn.LLM.Content)), len([]rune(turn.LLM.ReasoningContent)), len([]rune(turn.A2A.Response)))
	}
	if len(turn.A2A.Log) != maxConversationLogEntries || len([]rune(turn.A2A.Log[0])) > maxConversationLogRunes+1 {
		t.Fatalf("stored log not clipped: entries=%d first=%d", len(turn.A2A.Log), len([]rune(turn.A2A.Log[0])))
	}
	raw, err := os.ReadFile(filepath.Join(conversationsDir(), c.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 500000 || strings.Contains(string(raw), huge) {
		t.Fatalf("conversation file still huge: %d bytes", len(raw))
	}
	h := conversationHistory(c)
	if len(h) != 2 {
		t.Fatalf("history len=%d", len(h))
	}
	if len([]rune(h[1].Content)) > maxHistoryLLMContentRunes+maxHistoryA2AReplyRunes+100 {
		t.Fatalf("history context not clipped: %d runes", len([]rune(h[1].Content)))
	}
}

func TestBugfixReportExpectationFailureNotDisconnected(t *testing.T) {
	mr := &MCPResult{Connected: true, LatencyMs: 10, Tools: []ToolInfo{{Name: "echo"}}}
	ApplyMCPExpectations(mr, &ExpectConfig{RequiredTools: []string{"missing"}})
	entry := MCPReportEntry("m", "http://m", mr)
	if !entry.Reachable || entry.Connected || entry.Verdict != VerdictFail {
		t.Fatalf("entry flags wrong: %+v", entry)
	}
	html := RenderHTML("t", []ReportEntry{entry})
	if strings.Contains(html, "未连通") {
		t.Fatal("expectation failure must not be reported as disconnected")
	}
	if !strings.Contains(html, "期望判定 ❌ 失败") {
		t.Fatal("HTML missing expectation failure label")
	}
	path := filepath.Join(t.TempDir(), "r.xml")
	if err := WriteJUnitReport(path, "t", []ReportEntry{entry}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	xmlText := string(raw)
	if strings.Contains(xmlText, `message="连接成功"`) || !strings.Contains(xmlText, "缺少必需工具 missing") {
		t.Fatalf("JUnit failure message wrong:\n%s", xmlText)
	}
}

func newAsyncA2AServer(t *testing.T, finalState string) (*httptest.Server, *int32) {
	t.Helper()
	var polls int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/agent-card.json" {
			fmt.Fprintf(w, `{"name":"Async Agent","url":%q,"protocolVersion":"0.3.0","capabilities":{},"skills":[]}`, srv.URL)
			return
		}
		if r.URL.Path == "/.well-known/agent.json" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "message/send":
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": map[string]interface{}{"kind": "task", "id": "t1", "status": map[string]interface{}{"state": "working"}}})
		case "tasks/get":
			atomic.AddInt32(&polls, 1)
			status := map[string]interface{}{"state": finalState}
			if finalState == "completed" {
				status["message"] = map[string]interface{}{"kind": "message", "role": "agent", "parts": []map[string]string{{"kind": "text", "text": "最终回复"}}}
			}
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": map[string]interface{}{"kind": "task", "id": "t1", "status": status}})
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "error": map[string]interface{}{"code": -32601, "message": "method not found"}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &polls
}

func TestBugfixA2AStreamFailureAndAsyncPolling(t *testing.T) {
	oldInterval, oldTimeout := a2aTaskPollInterval, a2aTaskPollTimeout
	a2aTaskPollInterval, a2aTaskPollTimeout = 5*time.Millisecond, 2*time.Second
	defer func() { a2aTaskPollInterval, a2aTaskPollTimeout = oldInterval, oldTimeout }()

	// 流式末态 failed/canceled/rejected 必须判失败，而不是仅警告。
	for _, state := range []string{"failed", "canceled", "rejected"} {
		ar := &A2AResult{Connected: true, StreamingSupported: true, StreamingTest: "已建立 SSE，状态序列 working → " + state, StreamStates: []string{"working", state}}
		ApplyA2AExpectations(ar, &ExpectConfig{RequireStreaming: true})
		if ar.Verdict != VerdictFail {
			t.Fatalf("stream ending %s should fail, got %s checks=%+v", state, ar.Verdict, ar.Checks)
		}
	}

	// 异步任务：TestA2A 应轮询 tasks/get 到 completed 并拿到最终回复。
	srv, polls := newAsyncA2AServer(t, "completed")
	r := TestA2A(srv.URL, "")
	if !r.MessageSent || r.TaskState != "completed" || r.MessageResponse != "最终回复" || atomic.LoadInt32(polls) == 0 {
		t.Fatalf("async polling result wrong: sent=%v state=%q resp=%q polls=%d log=%v", r.MessageSent, r.TaskState, r.MessageResponse, atomic.LoadInt32(polls), r.Log)
	}
	ApplyA2AExpectations(&r, &ExpectConfig{RequireMessage: true, ResponseContains: "最终回复"})
	if r.Verdict != VerdictPass {
		t.Fatalf("async completed should pass expectations: %s %+v", r.Verdict, r.Checks)
	}

	// 异步任务失败：require_message 必须失败。
	badSrv, _ := newAsyncA2AServer(t, "failed")
	bad := TestA2A(badSrv.URL, "")
	if bad.TaskState != "failed" {
		t.Fatalf("failed task state=%q", bad.TaskState)
	}
	ApplyA2AExpectations(&bad, &ExpectConfig{RequireMessage: true})
	if bad.Verdict != VerdictFail {
		t.Fatalf("failed async task should fail require_message: %s %+v", bad.Verdict, bad.Checks)
	}
}

func TestBugfixChatInputErrorNotPersisted(t *testing.T) {
	cfg := defaultConfig()
	cfg.OpenAICfgs = []OpenAIConfig{{ID: "ai", Name: "M", BaseURL: "http://127.0.0.1:1/v1", Model: "m", Temperature: 0.5}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a2a", Name: "A", URL: "http://127.0.0.1:1"}}
	setupTempConfig(t, cfg)
	app := NewApp()
	res := app.ChatWithA2AStream("r1", "", "missing", "a2a", "hi")
	if res.Persisted || res.ConversationID != "" || res.Stage != "input" {
		t.Fatalf("input error should not be persisted: %+v", res)
	}
	if len(app.ListConversations()) != 0 {
		t.Fatal("input error created a conversation")
	}
	conv, err := appendConversationTurn("", "ai", "a2a", "M", "A", "first", ChatAndSendResult{Success: true, LLM: OpenAIChatResult{Success: true, Content: "ok"}, A2A: A2AMessageResult{Success: true, Response: "r"}})
	if err != nil {
		t.Fatal(err)
	}
	res2 := app.ChatWithA2AStream("r2", conv.ID, "missing", "a2a", "second")
	if res2.Persisted || res2.ConversationID != "" {
		t.Fatalf("existing conversation input error should not be persisted: %+v", res2)
	}
	got, err := getConversationStore(conv.ID)
	if err != nil || len(got.Turns) != 1 {
		t.Fatalf("conversation changed by input error: %+v err=%v", got, err)
	}
}

func TestBugfixChatCancelDuplicateRequestID(t *testing.T) {
	started := make(chan struct{}, 2)
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"部分\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer llm.Close()
	cfg := defaultConfig()
	cfg.OpenAICfgs = []OpenAIConfig{{ID: "ai", Name: "M", BaseURL: llm.URL + "/v1", Model: "m", Temperature: 0.5}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a2a", Name: "A", URL: "http://127.0.0.1:1"}}
	setupTempConfig(t, cfg)
	app := NewApp()
	done1 := make(chan ChatAndSendResult, 1)
	go func() { done1 <- app.ChatWithA2AStream("same", "", "ai", "a2a", "first") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not start")
	}
	done2 := make(chan ChatAndSendResult, 1)
	go func() { done2 <- app.ChatWithA2AStream("same", "", "ai", "a2a", "second") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("second request did not start")
	}
	select {
	case r1 := <-done1:
		if !r1.Canceled {
			t.Fatalf("first request should be canceled by duplicate requestID: %+v", r1)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not stop")
	}
	if msg := app.CancelChat("same"); msg != "已请求取消" {
		t.Fatalf("new request lost cancel handle: %q", msg)
	}
	select {
	case r2 := <-done2:
		if !r2.Canceled {
			t.Fatalf("second request should be canceled: %+v", r2)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second request did not stop")
	}
}

func TestBugfixExpectationChangeResetsProdArmed(t *testing.T) {
	cfg := defaultConfig()
	cfg.Profile = "prod"
	cfg.MCPServers = []McpServerConfig{{ID: "m1", Name: "m", URL: "http://127.0.0.1:1/mcp"}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a1", Name: "a", URL: "http://127.0.0.1:1"}}
	setupTempConfig(t, cfg)
	app := NewApp()
	app.prodArmed = "mcp-0-m1-http://127.0.0.1:1/mcp"
	if msg := app.SetMCPExpectation(0, &ExpectConfig{RequiredTools: []string{"echo"}}); msg != "" {
		t.Fatalf("SetMCPExpectation=%s", msg)
	}
	if app.prodArmed != "" {
		t.Fatal("MCP prodArmed not reset after expectation change")
	}
	app.prodArmed = "a2a-0-a1-http://127.0.0.1:1"
	if msg := app.SetA2AExpectation(0, &ExpectConfig{RequireMessage: true}); msg != "" {
		t.Fatalf("SetA2AExpectation=%s", msg)
	}
	if app.prodArmed != "" {
		t.Fatal("A2A prodArmed not reset after expectation change")
	}
}

func TestBugfixMCPRedirectStripsAuth(t *testing.T) {
	var mu sync.Mutex
	var gotAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()
	_ = TestMCP(redirector.URL, "Bearer secret", "auto", DefaultVersions())
	mu.Lock()
	auth := gotAuth
	mu.Unlock()
	if auth != "" {
		t.Fatalf("Authorization leaked across cross-origin redirect: %q", auth)
	}
}

func TestBugfixOAuthCrossOriginRedirectRejected(t *testing.T) {
	var hits int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"x"}`)
	}))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	var out map[string]interface{}
	err := postJSON(src.URL+"/token", map[string]string{"client_secret": "secret"}, &out)
	if err == nil || !strings.Contains(err.Error(), "跨源") || atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("cross-origin OAuth redirect should be rejected before target: err=%v hits=%d", err, atomic.LoadInt32(&hits))
	}
}

func TestBugfixServerNotificationAndProtocolHeader(t *testing.T) {
	setupTempConfig(t, nil)
	inst := &serverInstance{opts: ServerOptions{MaxConcurrent: 8}, port: 0, bind: "127.0.0.1"}
	handler := newServerHandler(inst)

	// 无 id 的 tools/call 通知不得执行 export_report 等副作用。
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7801/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"export_report","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("notification status=%d", rec.Code)
	}
	entries, _ := os.ReadDir(ReportDir())
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "report-") {
			t.Fatalf("notification executed export_report and wrote %s", e.Name())
		}
	}

	// MCP-Protocol-Version：未知版本 400；支持版本回显。
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7801/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "1999-01-01")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unsupported MCP-Protocol-Version") {
		t.Fatalf("unknown protocol version should 400: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7801/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("MCP-Protocol-Version") != "2025-11-25" {
		t.Fatalf("supported protocol version should echo header: code=%d header=%q body=%s", rec.Code, rec.Header().Get("MCP-Protocol-Version"), rec.Body.String())
	}
}

func TestBugfixResolveReportPathParentSymlink(t *testing.T) {
	setupTempConfig(t, nil)
	reportDir := ReportDir()
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(reportDir, "sub")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := resolveReportPath("sub/report.html"); err == nil {
		t.Fatal("parent symlink escape should be rejected")
	}
}

func newBugfixMCPMock(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, err := fixDecodeMCPReq(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch m.Method {
		case "initialize":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}, "resources": map[string]interface{}{}, "prompts": map[string]interface{}{}},
				"serverInfo":      map[string]interface{}{"name": "bugfix-mcp", "version": "1.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{"tools": []map[string]interface{}{{"name": "echo", "description": "echo"}}})
		case "resources/list":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{"resources": []interface{}{}})
		case "prompts/list":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{"prompts": []interface{}{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBugfixCallToolCheckMCPAppliesExpectation(t *testing.T) {
	mock := newBugfixMCPMock(t)
	cfg := defaultConfig()
	cfg.ProtocolVersions = []string{"2025-11-25"}
	cfg.MCPServers = []McpServerConfig{{ID: "m1", Name: "mock", URL: mock.URL, Expect: &ExpectConfig{RequiredTools: []string{"missing"}}}}
	setupTempConfig(t, cfg)
	text, err := callTool("check_mcp", map[string]interface{}{"url": mock.URL})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "判定: ❌ 失败") || !strings.Contains(text, "缺少必需工具 missing") || !strings.Contains(text, "2025-11-25") {
		t.Fatalf("check_mcp did not apply configured expectation/version:\n%s", text)
	}
}

func TestBugfixUnverifiedBatchSemantics(t *testing.T) {
	entry := ReportEntry{Kind: "MCP", Name: "u", URL: "http://u", Connected: true, Verdict: VerdictUnverified}
	jsonPath := filepath.Join(t.TempDir(), "r.json")
	if err := WriteJSONReport(jsonPath, "t", []ReportEntry{entry}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(jsonPath)
	var parsed struct {
		Passed     int `json:"passed"`
		Warnings   int `json:"warnings"`
		Failed     int `json:"failed"`
		Unverified int `json:"unverified"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Passed != 0 || parsed.Unverified != 1 || parsed.Failed != 0 {
		t.Fatalf("JSON summary wrong: %+v", parsed)
	}
	xmlPath := filepath.Join(t.TempDir(), "r.xml")
	if err := WriteJUnitReport(xmlPath, "t", []ReportEntry{entry}); err != nil {
		t.Fatal(err)
	}
	xmlRaw, _ := os.ReadFile(xmlPath)
	if !strings.Contains(string(xmlRaw), `skipped="1"`) || !strings.Contains(string(xmlRaw), "<skipped") {
		t.Fatalf("JUnit unverified should be skipped:\n%s", xmlRaw)
	}

	mock := newBugfixMCPMock(t)
	cfg := defaultConfig()
	cfg.MCPServers = []McpServerConfig{{ID: "m1", Name: "mock", URL: mock.URL}}
	setupTempConfig(t, cfg)
	summary := runAllSummary()
	if !strings.Contains(summary, "未验证 1") || strings.Contains(summary, "成功") {
		t.Fatalf("runAllSummary still treats unverified as success:\n%s", summary)
	}
	outPath := filepath.Join(t.TempDir(), "batch.json")
	if code := runCLIBatchExtra("report", []string{"--format", "json", "--out", outPath}); code != 1 {
		t.Fatalf("batch with unverified target should exit 1, got %d", code)
	}
}

func TestBugfixUpdatePlatformAndBinaryValidation(t *testing.T) {
	if err := updatePlatformSupported("darwin", "amd64"); err == nil {
		t.Fatal("Intel Mac should not be offered arm64 update")
	}
	if err := updatePlatformSupported("darwin", "arm64"); err != nil {
		t.Fatalf("arm64 mac should be supported: %v", err)
	}
	if err := updatePlatformSupported("windows", "amd64"); err != nil {
		t.Fatalf("windows amd64 should be supported: %v", err)
	}
	if err := updatePlatformSupported("windows", "arm64"); err == nil {
		t.Fatal("windows arm64 has no published asset")
	}

	dir := t.TempDir()
	// valid zip containing .app binary
	zipPath := filepath.Join(dir, "ok.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("a2amcp-tester.app/Contents/MacOS/a2amcp-tester")
	w.Write([]byte("binary"))
	zw.Close()
	os.WriteFile(zipPath, buf.Bytes(), 0o644)
	if err := validateBinaryFile(zipPath, "darwin"); err != nil {
		t.Fatalf("valid app zip rejected: %v", err)
	}
	// zip without app binary
	badZip := filepath.Join(dir, "bad.zip")
	buf.Reset()
	zw = zip.NewWriter(&buf)
	w, _ = zw.Create("readme.txt")
	w.Write([]byte("hi"))
	zw.Close()
	os.WriteFile(badZip, buf.Bytes(), 0o644)
	if err := validateBinaryFile(badZip, "darwin"); err == nil {
		t.Fatal("zip without app binary accepted")
	}
	// PE header beyond first 4096 bytes: valid accepted, corrupted rejected.
	pe := make([]byte, 0x2100)
	pe[0], pe[1] = 'M', 'Z'
	pe[0x3c], pe[0x3d] = 0x00, 0x20 // e_lfanew = 0x2000
	copy(pe[0x2000:], []byte{'P', 'E', 0, 0})
	pePath := filepath.Join(dir, "far.exe")
	os.WriteFile(pePath, pe, 0o644)
	if err := validateBinaryFile(pePath, "windows"); err != nil {
		t.Fatalf("valid far PE rejected: %v", err)
	}
	pe[0x2000] = 'X'
	os.WriteFile(pePath, pe, 0o644)
	if err := validateBinaryFile(pePath, "windows"); err == nil {
		t.Fatal("corrupted far PE accepted")
	}
}

func TestBugfixMigrateDeduplicatesIDs(t *testing.T) {
	cfg := &AppConfig{
		MCPServers: []McpServerConfig{{ID: "dup"}, {ID: "dup"}, {ID: ""}},
		A2AAgents:  []A2AAgentConfig{{ID: "dup"}, {ID: "dup"}, {ID: ""}},
		OpenAICfgs: []OpenAIConfig{{ID: "dup"}, {ID: "dup"}, {ID: ""}},
	}
	cfg.migrate()
	check := func(name string, ids []string) {
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || seen[id] {
				t.Fatalf("%s IDs not unique/nonempty: %v", name, ids)
			}
			seen[id] = true
		}
	}
	check("MCP", []string{cfg.MCPServers[0].ID, cfg.MCPServers[1].ID, cfg.MCPServers[2].ID})
	check("A2A", []string{cfg.A2AAgents[0].ID, cfg.A2AAgents[1].ID, cfg.A2AAgents[2].ID})
	check("OpenAI", []string{cfg.OpenAICfgs[0].ID, cfg.OpenAICfgs[1].ID, cfg.OpenAICfgs[2].ID})
}

func TestBugfixUpdateDigestVerification(t *testing.T) {
	dir := t.TempDir()
	data := []byte("hello update payload")
	p := filepath.Join(dir, "asset.bin")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if err := verifyDownloadedFile(p, digest, int64(len(data))); err != nil {
		t.Fatalf("valid digest/size rejected: %v", err)
	}
	if err := verifyDownloadedFile(p, "sha256:"+strings.Repeat("0", 64), int64(len(data))); err == nil {
		t.Fatal("wrong digest accepted")
	}
	if err := verifyDownloadedFile(p, digest, int64(len(data)+1)); err == nil {
		t.Fatal("wrong size accepted")
	}
	if err := verifyDownloadedFile(p, "md5:abc", 0); err == nil {
		t.Fatal("unsupported digest format accepted")
	}
	if err := verifyDownloadedFile(p, "", 0); err != nil {
		t.Fatalf("empty digest/size should be skipped for old API: %v", err)
	}

	assetName := expectedAssetName(runtime.GOOS)
	if assetName == "" {
		t.Skip("current platform has no update asset")
	}
	assetURL := "https://github.com/xiaoping2815/A2AMCPtester/releases/download/v9.9.9/" + assetName
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ReleaseInfo{TagName: "v9.9.9", Name: "new", Assets: []ReleaseAsset{{Name: assetName, URL: assetURL, Size: int64(len(data)), Digest: digest}}})
	}))
	defer srv.Close()
	oldURL := updateAPIURL
	updateAPIURL = srv.URL
	defer func() { updateAPIURL = oldURL }()
	info, err := CheckUpdateDetailed()
	if err != nil {
		t.Fatal(err)
	}
	if !info.HasUpdate || info.AssetDigest != digest || info.AssetSize != int64(len(data)) {
		t.Fatalf("update info missing digest/size: %+v", info)
	}
}
