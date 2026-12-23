package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApplyMCPExpectationsFourVerdicts(t *testing.T) {
	base := func() *MCPResult {
		return &MCPResult{
			Connected: true, NegotiatedVersion: "2025-11-25", LatencyMs: 120,
			Tools:     []ToolInfo{{Name: "echo"}, {Name: "ping"}},
			Resources: []ResourceInfo{{URI: "file:///a", Name: "A"}},
			Prompts:   []PromptInfo{{Name: "hello"}},
		}
	}
	exp := &ExpectConfig{
		ProtocolVersion: "2025-11-25", RequiredTools: []string{"echo"}, ForbiddenTools: []string{"rm"},
		MinTools: 2, RequiredResources: []string{"A"}, RequiredPrompts: []string{"hello"}, MaxLatencyMs: 500,
	}
	r := base()
	ApplyMCPExpectations(r, exp)
	if r.Verdict != VerdictPass || len(r.Checks) != 7 {
		t.Fatalf("expected pass 7 checks, got verdict=%s checks=%+v", r.Verdict, r.Checks)
	}
	if ok, warn, fail := ExpectSummary(r.Checks); ok != 7 || warn != 0 || fail != 0 {
		t.Fatalf("summary=%d/%d/%d", ok, warn, fail)
	}
	report := r.FormatReport()
	for _, want := range []string{"判定: ✅ 通过", "断言: 7 条（通过 7 / 警告 0 / 失败 0）", "required_tools", "必需工具 echo 已提供"} {
		if !strings.Contains(report, want) {
			t.Errorf("FormatReport missing %q:\n%s", want, report)
		}
	}

	// 仅耗时超标：警告，不当成失败也不静默通过
	warn := base()
	ApplyMCPExpectations(warn, &ExpectConfig{MaxLatencyMs: 100})
	if warn.Verdict != VerdictWarn || len(warn.Checks) != 1 || warn.Checks[0].Level != CheckWarn {
		t.Fatalf("latency over should warn: %+v", warn)
	}

	// 多类不满足：失败，报告列出具体原因
	bad := base()
	bad.LatencyMs = 900
	ApplyMCPExpectations(bad, &ExpectConfig{
		ProtocolVersion: "2025-03-26", RequiredTools: []string{"missing"}, ForbiddenTools: []string{"echo"},
		MinTools: 5, RequiredResources: []string{"nope"}, RequiredPrompts: []string{"nope"}, MaxLatencyMs: 100,
	})
	if bad.Verdict != VerdictFail {
		t.Fatalf("expected fail, got %s", bad.Verdict)
	}
	ok, w, fail := ExpectSummary(bad.Checks)
	if ok != 0 || w != 1 || fail != 6 {
		t.Fatalf("bad summary ok=%d warn=%d fail=%d checks=%+v", ok, w, fail, bad.Checks)
	}
	br := bad.FormatReport()
	for _, want := range []string{"判定: ❌ 失败", "缺少必需工具 missing", "禁止出现的工具 echo 仍然存在", "工具数量 2 < 期望下限 5", "缺少必需资源 nope", "缺少必需提示模板 nope", "期望协商版本 2025-03-26，实际 2025-11-25"} {
		if !strings.Contains(br, want) {
			t.Errorf("fail report missing %q:\n%s", want, br)
		}
	}

	// 连通但未配置期望：未验证，不误报通过
	unv := base()
	ApplyMCPExpectations(unv, nil)
	if unv.Verdict != VerdictUnverified || len(unv.Checks) != 0 || !strings.Contains(unv.FormatReport(), "判定: ○ 未验证") {
		t.Fatalf("expected unverified: %+v", unv)
	}
	// 未连通无论是否配置期望都失败，并给出连通性失败断言
	down := base()
	down.Connected = false
	ApplyMCPExpectations(down, exp)
	if down.Verdict != VerdictFail || len(down.Checks) != 1 || down.Checks[0].Rule != "connectivity" {
		t.Fatalf("disconnected result wrong: %+v", down)
	}
}

func TestApplyA2AExpectationsFourVerdicts(t *testing.T) {
	base := func() *A2AResult {
		return &A2AResult{
			Connected: true, ProtocolVersion: "0.3.0", LatencyMs: 200,
			Skills:      []SkillInfo{{ID: "echo", Name: "Echo"}},
			MessageSent: true, MessageResponse: "收到，服务可用",
			StreamingSupported: true, StreamingTest: "文本: ok", StreamStates: []string{"working", "completed"},
		}
	}
	exp := &ExpectConfig{
		ProtocolVersion: "0.3.0", RequiredSkills: []string{"echo"}, RequireStreaming: true,
		RequireMessage: true, ResponseContains: "收到", MaxLatencyMs: 500,
	}
	r := base()
	ApplyA2AExpectations(r, exp)
	if r.Verdict != VerdictPass || len(r.Checks) != 6 {
		t.Fatalf("A2A expected pass 6 checks: verdict=%s checks=%+v", r.Verdict, r.Checks)
	}
	report := r.FormatReport()
	for _, want := range []string{"判定: ✅ 通过", "必需技能 echo 已声明", "流式调用成功，状态序列到达 completed", "响应包含期望文本", "断言: 6 条（通过 6 / 警告 0 / 失败 0）"} {
		if !strings.Contains(report, want) {
			t.Errorf("A2A report missing %q:\n%s", want, report)
		}
	}

	// 流式只到 working / 耗时超标均只是警告
	warn := base()
	warn.StreamStates = []string{"submitted", "working"}
	warn.LatencyMs = 1000
	ApplyA2AExpectations(warn, &ExpectConfig{RequireStreaming: true, MaxLatencyMs: 500})
	if warn.Verdict != VerdictWarn || len(warn.Checks) != 2 {
		t.Fatalf("expected A2A warn: %s %+v", warn.Verdict, warn.Checks)
	}
	if ok, w, fail := ExpectSummary(warn.Checks); ok != 0 || w != 2 || fail != 0 {
		t.Fatalf("warn summary=%d/%d/%d", ok, w, fail)
	}

	// 不满足项
	bad := base()
	bad.StreamingSupported = false
	bad.MessageResponse = "抱歉，无法处理"
	ApplyA2AExpectations(bad, &ExpectConfig{RequiredSkills: []string{"missing"}, RequireStreaming: true, ResponseContains: "收到"})
	if bad.Verdict != VerdictFail {
		t.Fatalf("expected fail, got %s", bad.Verdict)
	}
	br := bad.FormatReport()
	for _, want := range []string{"缺少必需技能 missing", "Agent Card 未声明 streaming 能力", "响应不包含", "抱歉，无法处理"} {
		if !strings.Contains(br, want) {
			t.Errorf("A2A fail report missing %q:\n%s", want, br)
		}
	}
	// message/send 失败且要求消息/文本时都失败
	nom := base()
	nom.MessageSent, nom.MessageResponse = false, ""
	ApplyA2AExpectations(nom, &ExpectConfig{RequireMessage: true, ResponseContains: "收到"})
	if nom.Verdict != VerdictFail {
		t.Fatalf("no message should fail: %s", nom.Verdict)
	}
	// 流式明确失败
	sf := base()
	sf.StreamingTest = "失败: EOF"
	ApplyA2AExpectations(sf, &ExpectConfig{RequireStreaming: true})
	if sf.Verdict != VerdictFail || !strings.Contains(sf.FormatReport(), "流式测试失败: EOF") {
		t.Fatalf("streaming failure not failed: %s %+v", sf.Verdict, sf.Checks)
	}
	// 未验证 / 未连通
	u := base()
	ApplyA2AExpectations(u, nil)
	if u.Verdict != VerdictUnverified {
		t.Fatalf("want unverified, got %s", u.Verdict)
	}
	d := base()
	d.Connected = false
	ApplyA2AExpectations(d, exp)
	if d.Verdict != VerdictFail || len(d.Checks) != 1 || d.Checks[0].Rule != "connectivity" {
		t.Fatalf("disconnected A2A wrong: %+v", d)
	}
}

func TestExpectConfigValidationNormalizeAndReportEntry(t *testing.T) {
	if err := ValidateExpectConfig(nil); err != nil {
		t.Fatal(err)
	}
	if err := ValidateExpectConfig(&ExpectConfig{MinTools: -1}); err == nil {
		t.Error("negative min_tools should be rejected")
	}
	if err := ValidateExpectConfig(&ExpectConfig{RequiredTools: []string{" "}}); err == nil {
		t.Error("blank required tool should be rejected")
	}
	if err := ValidateExpectConfig(&ExpectConfig{RequiredResources: []string{""}}); err == nil {
		t.Error("blank required resource should be rejected")
	}
	if got := NormalizeExpectConfig(&ExpectConfig{ProtocolVersion: " 2025-11-25 ", RequiredTools: []string{" echo ", "  "}, ResponseContains: " 收到 "}); got == nil || got.ProtocolVersion != "2025-11-25" || len(got.RequiredTools) != 1 || got.RequiredTools[0] != "echo" || got.ResponseContains != "收到" {
		t.Fatalf("normalize wrong: %+v", got)
	}
	if got := NormalizeExpectConfig(&ExpectConfig{}); got != nil {
		t.Fatalf("empty expect should normalize to nil: %+v", got)
	}
	// 报告条目：警告仍视为整体成功；期望失败转为整体失败并保留检查明细
	mr := &MCPResult{Connected: true, LatencyMs: 50, Tools: []ToolInfo{{Name: "echo"}}}
	ApplyMCPExpectations(mr, &ExpectConfig{MaxLatencyMs: 10})
	warnEntry := MCPReportEntry("m", "http://m", mr)
	if !warnEntry.Connected || warnEntry.Verdict != VerdictWarn || len(warnEntry.Checks) != 1 {
		t.Fatalf("warn entry wrong: %+v", warnEntry)
	}
	ApplyMCPExpectations(mr, &ExpectConfig{RequiredTools: []string{"rm"}})
	failEntry := MCPReportEntry("m", "http://m", mr)
	if failEntry.Connected || failEntry.Verdict != VerdictFail || len(failEntry.Checks) != 1 {
		t.Fatalf("fail entry wrong: %+v", failEntry)
	}
	html := RenderHTML("断言 <报告>", []ReportEntry{warnEntry, failEntry, {Kind: "A2A", Name: "u", Report: "r", Connected: true, Verdict: VerdictUnverified}})
	for _, want := range []string{"⚠️ 警告", "❌ 失败", "○ 未验证", "1 条（通过 0 / 警告 1 / 失败 0）", "期望判定 ⚠️ 警告", "未配置期望"} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML report missing %q", want)
		}
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(`{"required_tools":["echo"],"min_tools":2}`), &out); err != nil {
		t.Fatal(err)
	}
}

func TestExpectationAppIntegrationMCPAndA2A(t *testing.T) {
	// 纯 MCP 协议 Mock：只提供 tools/resources/prompts，不涉及任何大模型。
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		m, err := fixDecodeMCPReq(req)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch m.Method {
		case "initialize":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}, "resources": map[string]interface{}{}, "prompts": map[string]interface{}{}},
				"serverInfo":      map[string]interface{}{"name": "expect-mcp", "version": "1.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{"tools": []map[string]interface{}{{"name": "echo", "description": "echo"}, {"name": "ping", "description": "ping"}}})
		case "resources/list":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{"resources": []map[string]interface{}{{"uri": "file:///a", "name": "A", "description": "res"}}})
		case "prompts/list":
			fixMCPJSONResult(w, m.ID, map[string]interface{}{"prompts": []map[string]interface{}{{"name": "hello", "description": "prompt"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcpSrv.Close()

	// A2A Mock：协议本身已有 message/send 测试；期望校验针对真实返回状态/文本。
	var a2aURL string
	a2aSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/.well-known/agent-card.json" {
			fmt.Fprintf(w, `{"name":"Expect Agent","url":%q,"version":"1.0","protocolVersion":"0.3.0","preferredTransport":"JSONRPC","capabilities":{"streaming":false},"skills":[{"id":"echo","name":"Echo"}]}`, a2aURL)
			return
		}
		if req.URL.Path == "/.well-known/agent.json" {
			http.NotFound(w, req)
			return
		}
		var rpc struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
		}
		json.NewDecoder(req.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		if rpc.Method == "message/send" {
			json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": rpc.ID, "result": map[string]interface{}{"kind": "message", "messageId": "m1", "role": "agent", "parts": []map[string]string{{"kind": "text", "text": "收到，服务可用"}}}})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]interface{}{"code": -32601, "message": "method not found"}})
	}))
	defer a2aSrv.Close()
	a2aURL = a2aSrv.URL

	cfg := defaultConfig()
	cfg.MCPServers = []McpServerConfig{{ID: "m1", Name: "mock-mcp", URL: mcpSrv.URL, ProtocolVersion: "2025-11-25",
		Expect: &ExpectConfig{ProtocolVersion: "2025-11-25", RequiredTools: []string{"echo"}, ForbiddenTools: []string{"rm"}, MinTools: 2, RequiredResources: []string{"file:///a"}, RequiredPrompts: []string{"hello"}, MaxLatencyMs: 5000}}}
	cfg.A2AAgents = []A2AAgentConfig{{ID: "a1", Name: "mock-a2a", URL: a2aSrv.URL,
		Expect: &ExpectConfig{ProtocolVersion: "0.3.0", RequiredSkills: []string{"echo"}, RequireMessage: true, ResponseContains: "收到", MaxLatencyMs: 5000}}}
	setupTempConfig(t, cfg)
	app := NewApp()

	if msg := app.TestMCP(0); msg != "" {
		t.Fatalf("TestMCP msg=%q", msg)
	}
	if v := app.GetVerdict("m1"); v != VerdictPass {
		t.Fatalf("MCP verdict=%q result=%s", v, app.GetResult("m1"))
	}
	if txt := app.GetResult("m1"); !strings.Contains(txt, "判定: ✅ 通过") || !strings.Contains(txt, "断言: 7 条") {
		t.Fatalf("MCP result missing assertion summary:\n%s", txt)
	}
	if msg := app.TestA2A(0); msg != "" {
		t.Fatalf("TestA2A msg=%q", msg)
	}
	if v := app.GetVerdict("a1"); v != VerdictPass {
		t.Fatalf("A2A verdict=%q result=%s", v, app.GetResult("a1"))
	}
	if txt := app.GetResult("a1"); !strings.Contains(txt, "判定: ✅ 通过") || !strings.Contains(txt, "必需技能 echo 已声明") {
		t.Fatalf("A2A result missing assertion summary:\n%s", txt)
	}

	// 修改期望会清旧结果，重新测试得到失败判定；历史与批量入口同样按期望判定统计。
	if msg := app.SetMCPExpectation(0, &ExpectConfig{RequiredTools: []string{"missing"}, ForbiddenTools: []string{"echo"}, MinTools: 5, MaxLatencyMs: 1}); msg != "" {
		t.Fatalf("SetMCPExpectation=%s", msg)
	}
	if app.GetVerdict("m1") != "" || app.GetResult("m1") != "" {
		t.Fatal("old result should be cleared after expectation change")
	}
	if msg := app.TestMCP(0); msg != "" {
		t.Fatalf("TestMCP retest=%q", msg)
	}
	if v := app.GetVerdict("m1"); v != VerdictFail {
		t.Fatalf("MCP retest verdict=%q", v)
	}
	if e, ok := app.entries["m1"]; !ok || e.Connected || e.Verdict != VerdictFail || len(e.Checks) < 2 {
		t.Fatalf("MCP fail entry wrong: %+v", e)
	}
	entries := runAllEntries()
	if len(entries) != 2 {
		t.Fatalf("runAllEntries len=%d", len(entries))
	}
	for _, e := range entries {
		if e.Kind == "MCP" && (e.Connected || e.Verdict != VerdictFail || len(e.Checks) < 2) {
			t.Fatalf("batch MCP entry ignored failing expectation: %+v", e)
		}
	}
	rows := ReadHistory(5)
	if len(rows) < 2 || rows[len(rows)-2].Verdict != VerdictFail || rows[len(rows)-2].Assertions < 2 {
		t.Fatalf("history missing verdict/assertion count: %+v", rows)
	}

	if msg := app.SetMCPExpectation(0, nil); msg != "" {
		t.Fatalf("clear expectation=%s", msg)
	}
	if msg := app.TestMCP(0); msg != "" {
		t.Fatalf("TestMCP unverified=%q", msg)
	}
	if v := app.GetVerdict("m1"); v != VerdictUnverified {
		t.Fatalf("cleared expectation verdict=%q", v)
	}
	if msg := app.SetMCPExpectation(0, &ExpectConfig{MinTools: -1}); msg == "" {
		t.Fatal("invalid expectation should be rejected")
	}
	if msg := app.SetA2AExpectation(0, &ExpectConfig{ResponseContains: "不存在的文本"}); msg != "" {
		t.Fatalf("SetA2AExpectation=%s", msg)
	}
	if msg := app.TestA2A(0); msg != "" {
		t.Fatalf("TestA2A fail=%q", msg)
	}
	if v := app.GetVerdict("a1"); v != VerdictFail {
		t.Fatalf("A2A fail verdict=%q", v)
	}
}
