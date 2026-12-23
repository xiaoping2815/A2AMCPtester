package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func newMockTaskServer(t *testing.T, wantAuth string) (*httptest.Server, *map[string]interface{}) {
	t.Helper()
	var mu sync.Mutex
	lastListParams := map[string]interface{}{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/agent-card.json" {
			if r.Header.Get("Authorization") != wantAuth {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"name":"Task Mock Agent","url":%q,"capabilities":{},"skills":[]}`, srv.URL)
			return
		}
		if r.URL.Path == "/.well-known/agent.json" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != wantAuth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     int                    `json:"id"`
			Method string                 `json:"method"`
			Params map[string]interface{} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		reply := func(result interface{}) {
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "tasks/get":
			if req.Params["id"] != "t1" {
				json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "error": map[string]interface{}{"code": -32001, "message": "task not found"}})
				return
			}
			reply(map[string]interface{}{"kind": "task", "id": "t1", "contextId": "ctx-1", "status": map[string]interface{}{"state": "completed", "message": map[string]interface{}{"kind": "message", "role": "agent", "parts": []map[string]string{{"kind": "text", "text": "任务完成回复"}}}}})
		case "tasks/cancel":
			reply(map[string]interface{}{"kind": "task", "id": req.Params["id"], "contextId": "ctx-1", "status": map[string]interface{}{"state": "canceled"}})
		case "tasks/list":
			mu.Lock()
			lastListParams = req.Params
			mu.Unlock()
			reply(map[string]interface{}{"tasks": []map[string]interface{}{
				{"kind": "task", "id": "t1", "status": map[string]interface{}{"state": "completed"}, "artifacts": []map[string]interface{}{{"parts": []map[string]string{{"kind": "text", "text": "第一任务"}}}}},
				{"kind": "task", "id": "t2", "status": map[string]interface{}{"state": "working"}},
			}, "nextPageToken": "next-page"})
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "error": map[string]interface{}{"code": -32601, "message": "method not found"}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &lastListParams
}

func TestA2ATaskGetCancelList(t *testing.T) {
	srv, lastListParams := newMockTaskServer(t, "Bearer task-token")
	auth := "Bearer task-token"
	res, err := GetA2ATask(srv.URL, auth, "t1")
	if err != nil {
		t.Fatalf("GetA2ATask: %v", err)
	}
	if res.AgentName != "Task Mock Agent" || res.Endpoint != srv.URL {
		t.Fatalf("agent info wrong: %+v", res)
	}
	id, state := extractA2AResultMeta(res.Task)
	if id != "t1" || state != "completed" || !strings.Contains(collectText(res.Task), "任务完成回复") {
		t.Fatalf("task parse wrong: %+v", res.Task)
	}
	report := res.FormatReport()
	for _, want := range []string{"Task Mock Agent", "t1", "ctx-1", "completed", "任务完成回复"} {
		if !strings.Contains(report, want) {
			t.Errorf("FormatReport missing %q:\n%s", want, report)
		}
	}
	if _, err := GetA2ATask(srv.URL, auth, "missing"); err == nil || !strings.Contains(err.Error(), "task not found") {
		t.Fatalf("missing task should surface JSON-RPC error: %v", err)
	}
	if _, err := GetA2ATask(srv.URL, auth, "   "); err == nil {
		t.Fatal("empty task id should fail")
	}
	if _, err := GetA2ATask(srv.URL, "Bearer wrong", "t1"); err == nil {
		t.Fatal("wrong token should fail")
	}

	canceled, err := CancelA2ATask(srv.URL, auth, "t1")
	if err != nil {
		t.Fatalf("CancelA2ATask: %v", err)
	}
	if _, state := extractA2AResultMeta(canceled.Task); state != "canceled" {
		t.Fatalf("cancel state wrong: %+v", canceled.Task)
	}

	list, err := ListA2ATasks(srv.URL, auth, "ctx-1", 2, "prev-page")
	if err != nil {
		t.Fatalf("ListA2ATasks: %v", err)
	}
	if len(list.Tasks) != 2 || list.NextPageToken != "next-page" || list.AgentName != "Task Mock Agent" {
		t.Fatalf("list result wrong: %+v", list)
	}
	params := *lastListParams
	if params["contextId"] != "ctx-1" || params["pageSize"] != float64(2) || params["pageToken"] != "prev-page" {
		t.Fatalf("tasks/list params wrong: %#v", params)
	}
	lr := list.FormatReport()
	if !strings.Contains(lr, "t1") || !strings.Contains(lr, "t2") || !strings.Contains(lr, "next-page") || !strings.Contains(lr, "第一任务") {
		t.Fatalf("list report wrong:\n%s", lr)
	}
}

func TestCLIExtraArgumentValidationAndHistory(t *testing.T) {
	if code := runCLIMCP(nil); code != 2 {
		t.Errorf("runCLIMCP(nil)=%d", code)
	}
	if code := runCLIMCP([]string{"http://x", "--token"}); code != 2 {
		t.Errorf("runCLIMCP missing token value=%d", code)
	}
	if code := runCLIMCP([]string{"http://x", "--bad"}); code != 2 {
		t.Errorf("runCLIMCP unknown flag=%d", code)
	}
	if code := runCLIA2A(nil); code != 2 {
		t.Errorf("runCLIA2A(nil)=%d", code)
	}
	if code := runCLITask([]string{"http://x"}); code != 2 {
		t.Errorf("runCLITask missing id=%d", code)
	}
	if code := runCLITasks(nil); code != 2 {
		t.Errorf("runCLITasks(nil)=%d", code)
	}
	if code := runCLITasks([]string{"http://x", "--page-size", "0"}); code != 2 {
		t.Errorf("runCLITasks bad page size=%d", code)
	}
	if code := runCLITool([]string{"http://x", "tool", "--args", "{bad"}); code != 2 {
		t.Errorf("runCLITool bad args=%d", code)
	}
	if code := runCLIHistory([]string{"--limit", "-1"}); code != 2 {
		t.Errorf("runCLIHistory bad limit=%d", code)
	}
	if code := runCLIOpenAIFlags("http://x", "m", "k", []string{"--unknown"}); code != 2 {
		t.Errorf("runCLIOpenAIFlags unknown flag=%d", code)
	}
	if code := runCLIOpenAIFlags("http://x", "m", "k", []string{"--prompt"}); code != 2 {
		t.Errorf("runCLIOpenAIFlags missing prompt=%d", code)
	}
	// 使用真实 Mock 任务服务器验证 CLI 包装函数返回码
	srv, _ := newMockTaskServer(t, "Bearer task-token")
	if code := runCLITask([]string{srv.URL, "t1", "--token", "task-token", "--json"}); code != 0 {
		t.Errorf("runCLITask success code=%d", code)
	}
	if code := runCLITasks([]string{srv.URL, "--token", "task-token", "--context", "ctx-1", "--json"}); code != 0 {
		t.Errorf("runCLITasks success code=%d", code)
	}
	if code := runCLITask([]string{srv.URL, "missing", "--token", "task-token"}); code != 1 {
		t.Errorf("runCLITask missing task code=%d", code)
	}
	// 历史命令使用临时配置目录，避免读取真实用户历史
	setupTempConfig(t, nil)
	if code := runCLIHistory([]string{"--limit", "5", "--json"}); code != 0 {
		t.Errorf("runCLIHistory empty code=%d", code)
	}
	_ = AppendHistory("stable", []ReportEntry{{Kind: "MCP", Name: "demo", URL: "http://127.0.0.1:1/mcp", Connected: true, LatencyMs: 12}})
	if code := runCLIHistory([]string{"--limit", "5"}); code != 0 {
		t.Errorf("runCLIHistory rows code=%d", code)
	}
	if rows := ReadHistory(5); len(rows) != 1 || rows[0].Name != "demo" {
		t.Fatalf("history not written: %+v", rows)
	}
}

func TestHistoryFiltersAndClear(t *testing.T) {
	setupTempConfig(t, nil)
	entries := []ReportEntry{
		{Kind: "MCP", Name: "alpha tool", URL: "http://alpha", Connected: true, LatencyMs: 1},
		{Kind: "A2A", Name: "broken agent", URL: "http://beta", Connected: false, LatencyMs: 2},
		{Kind: "OpenAI", Name: "chat model", URL: "http://gamma", Connected: true, LatencyMs: 3},
	}
	if err := AppendHistory("stable", entries); err != nil {
		t.Fatal(err)
	}
	if code := runCLIHistory([]string{"--limit", "10", "--kind", "a2a", "--json"}); code != 0 {
		t.Fatalf("kind filter code=%d", code)
	}
	if code := runCLIHistory([]string{"--failed", "--json"}); code != 0 {
		t.Fatalf("failed filter code=%d", code)
	}
	if code := runCLIHistory([]string{"--search", "GAMMA", "--json"}); code != 0 {
		t.Fatalf("search filter code=%d", code)
	}
	if code := runCLIHistory([]string{"--kind"}); code != 2 {
		t.Fatalf("missing kind value code=%d", code)
	}
	if code := runCLIHistory([]string{"--search"}); code != 2 {
		t.Fatalf("missing search value code=%d", code)
	}
	if code := runCLIHistory([]string{"--clear"}); code != 0 {
		t.Fatalf("clear code=%d", code)
	}
	if rows := ReadHistory(10); len(rows) != 0 {
		t.Fatalf("history not cleared: %+v", rows)
	}
	if code := runCLIHistory([]string{"--clear"}); code != 0 {
		t.Fatalf("clear missing file code=%d", code)
	}
}
