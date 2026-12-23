package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ─── 测试辅助 ──────────────────────────────────────────────────────────────

type fixHTTPResult struct {
	status int
	header http.Header
	body   []byte
	err    error
}

func fixDoRequest(t *testing.T, method, target string, body io.Reader, headers map[string]string) fixHTTPResult {
	t.Helper()
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatalf("构造 HTTP 请求失败: %v", err)
	}
	for k, v := range headers {
		if v == "" {
			continue
		}
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fixHTTPResult{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return fixHTTPResult{status: resp.StatusCode, header: resp.Header.Clone(), err: err}
	}
	return fixHTTPResult{status: resp.StatusCode, header: resp.Header.Clone(), body: b}
}

// fixPostRaw 默认带 application/json；headers 中把 Content-Type 设为空可模拟缺失。
func fixPostRaw(t *testing.T, base, body string, headers map[string]string) fixHTTPResult {
	t.Helper()
	h := map[string]string{}
	for k, v := range headers {
		h[k] = v
	}
	hasCT := false
	for k := range h {
		if strings.EqualFold(k, "Content-Type") {
			hasCT = true
			break
		}
	}
	if !hasCT {
		h["Content-Type"] = "application/json"
	}
	return fixDoRequest(t, http.MethodPost, base+"/mcp", strings.NewReader(body), h)
}

func fixMustOK(t *testing.T, r fixHTTPResult) fixHTTPResult {
	t.Helper()
	if r.err != nil {
		t.Fatalf("HTTP 请求失败: %v", r.err)
	}
	return r
}

func fixDecodeMap(t *testing.T, body []byte) map[string]interface{} {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var m map[string]interface{}
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("响应不是 JSON 对象: %v; body=%q", err, string(body))
	}
	return m
}

func fixAssertJSONContentType(t *testing.T, ct string) {
	t.Helper()
	mt := strings.TrimSpace(strings.SplitN(ct, ";", 2)[0])
	if !strings.EqualFold(mt, "application/json") {
		t.Errorf("Content-Type = %q，期望 application/json", ct)
	}
}

// fixDecodeRPCError 严格检查 error.code 是 JSON number（不是字符串），并返回其值与 message。
func fixDecodeRPCError(t *testing.T, body []byte) (int, string) {
	t.Helper()
	m := fixDecodeMap(t, body)
	errVal, ok := m["error"].(map[string]interface{})
	if !ok {
		t.Fatalf("响应缺少 error 对象: %s", string(body))
	}
	num, ok := errVal["code"].(json.Number)
	if !ok {
		t.Fatalf("error.code 应为 JSON number，实际 %T (%v); body=%s", errVal["code"], errVal["code"], string(body))
	}
	code, err := strconv.Atoi(num.String())
	if err != nil {
		t.Fatalf("error.code 不是整数: %q", num.String())
	}
	msg, _ := errVal["message"].(string)
	return code, msg
}

func fixCurrentInstance() *serverInstance {
	serverMu.Lock()
	defer serverMu.Unlock()
	return serverInst
}

func fixWaitFor(t *testing.T, cond func() bool, timeout time.Duration, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%v）: %s", timeout, msg)
}

func fixAssertNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Errorf("不应创建文件/目录: %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("检查路径 %s 失败: %v", path, err)
	}
}

func fixAssertRPCErrorIs(t *testing.T, err error, wantCode int) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %d，实际 err=nil", wantCode)
	}
	var re *rpcError
	if !errors.As(err, &re) {
		t.Fatalf("期望 *rpcError(%d)，实际 %T: %v", wantCode, err, err)
	}
	if re.Code != wantCode {
		t.Fatalf("错误码 = %d，期望 %d（%v）", re.Code, wantCode, err)
	}
}

// fixSlowRequest 发送一个只写了部分请求体的 POST /mcp，使服务端 handler 真实处于 in-flight。
type fixSlowRequest struct {
	pw     *io.PipeWriter
	result <-chan fixHTTPResult
}

func fixStartSlowPost(t *testing.T, base, initial string) *fixSlowRequest {
	t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, base+"/mcp", pr)
	if err != nil {
		t.Fatalf("构造慢请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	ch := make(chan fixHTTPResult, 1)
	client := &http.Client{Timeout: 30 * time.Second}
	go func() {
		resp, err := client.Do(req)
		if err != nil {
			ch <- fixHTTPResult{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		ch <- fixHTTPResult{status: resp.StatusCode, header: resp.Header.Clone(), body: b, err: err}
	}()

	wrote := make(chan error, 1)
	go func() {
		_, err := pw.Write([]byte(initial))
		wrote <- err
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("写入慢请求初始片段失败: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = pw.CloseWithError(io.ErrClosedPipe)
		t.Fatal("写入慢请求初始片段超时")
	}
	return &fixSlowRequest{pw: pw, result: ch}
}

func (s *fixSlowRequest) sendRest(t *testing.T, rest string) {
	t.Helper()
	if rest != "" {
		done := make(chan error, 1)
		go func() {
			_, err := s.pw.Write([]byte(rest))
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("写入慢请求剩余片段失败: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("写入慢请求剩余片段超时")
		}
	}
	_ = s.pw.Close()
}

func (s *fixSlowRequest) wait(t *testing.T) fixHTTPResult {
	t.Helper()
	select {
	case r := <-s.result:
		if r.err != nil {
			t.Fatalf("等待慢请求响应失败: %v", r.err)
		}
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("等待慢请求响应超时")
		return fixHTTPResult{}
	}
}

type fixFailingReader struct{}

func (fixFailingReader) Read([]byte) (int, error) {
	return 0, errors.New("simulated read failure")
}

// ─── 1. 生命周期 / 实例独立计数 / 并发限制 ─────────────────────────────────

func TestServerFixLifecycleSlowRequestAndNewInstanceCapacity(t *testing.T) {
	t.Setenv("A2AMCP_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	StopServer()
	t.Cleanup(StopServer)

	p1, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("启动旧实例失败: %v", err)
	}
	base1 := fmt.Sprintf("http://127.0.0.1:%d", p1)
	oldInst := fixCurrentInstance()
	if oldInst == nil {
		t.Fatal("启动后没有当前实例")
	}
	if oldInst.opts.MaxConcurrent != 1 {
		t.Fatalf("实例 MaxConcurrent = %d，期望 1", oldInst.opts.MaxConcurrent)
	}

	// 慢请求占用旧实例唯一的并发额度。
	slowOld := fixStartSlowPost(t, base1, `{"jsonrpc":"2.0","id":"slow-old","method":"ping"`)
	fixWaitFor(t, func() bool { return oldInst.inFlight.Load() == 1 }, 3*time.Second, "旧实例未把慢请求计入 in-flight")

	busy1 := fixMustOK(t, fixPostRaw(t, base1, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil))
	if busy1.status != http.StatusServiceUnavailable {
		t.Fatalf("旧实例超限状态码 = %d，期望 503", busy1.status)
	}

	// 在慢请求未完成时 Stop：不能在 handler defer 抢锁上反转，也不能立即返回。
	stopDone := make(chan struct{})
	go func() {
		StopServer()
		close(stopDone)
	}()
	fixWaitFor(t, func() bool {
		running, _, _ := IsServerRunning()
		return !running
	}, 2*time.Second, "StopServer 未摘除当前实例")
	select {
	case <-stopDone:
		t.Fatal("StopServer 在仍有未完成请求时提前返回")
	case <-time.After(80 * time.Millisecond):
	}

	finishAt := time.Now()
	slowOld.sendRest(t, `}`)
	oldRes := slowOld.wait(t)
	if oldRes.status != http.StatusOK {
		t.Errorf("旧慢请求完成后状态码 = %d，期望 200", oldRes.status)
	}
	oldMap := fixDecodeMap(t, oldRes.body)
	if oldMap["id"] != "slow-old" {
		t.Errorf("旧慢请求响应 id = %v，期望 slow-old", oldMap["id"])
	}
	if _, ok := oldMap["result"].(map[string]interface{}); !ok {
		t.Errorf("旧慢请求响应缺少 result: %s", string(oldRes.body))
	}

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("StopServer 在慢请求完成后仍阻塞（锁反转/计数锁被全局锁占用）")
	}
	if elapsed := time.Since(finishAt); elapsed >= 2*time.Second {
		t.Errorf("请求完成后 StopServer 才恢复，耗时 %v，应远快于原 3s 超时", elapsed)
	}
	if got := oldInst.inFlight.Load(); got != 0 {
		t.Errorf("旧实例请求完成后 inFlight = %d，期望 0", got)
	}

	// 新实例从 0 开始，旧实例的计数/指针不再影响它。
	p2, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("启动新实例失败: %v", err)
	}
	base2 := fmt.Sprintf("http://127.0.0.1:%d", p2)
	newInst := fixCurrentInstance()
	if newInst == nil || newInst == oldInst {
		t.Fatal("重启后当前实例未替换为新实例")
	}
	if got := newInst.inFlight.Load(); got != 0 {
		t.Errorf("新实例初始 inFlight = %d，期望 0", got)
	}
	if running, port, bind := IsServerRunning(); !running || port != p2 || bind != "127.0.0.1" {
		t.Errorf("IsServerRunning = (%v,%d,%q)，期望 (true,%d,%q)", running, port, bind, p2, "127.0.0.1")
	}

	// 新实例上限仍准确为 1：一个慢请求 + 第二个请求 503。
	slowNew := fixStartSlowPost(t, base2, `{"jsonrpc":"2.0","id":"slow-new","method":"ping"`)
	fixWaitFor(t, func() bool { return newInst.inFlight.Load() == 1 }, 3*time.Second, "新实例未计入慢请求")
	busy2 := fixMustOK(t, fixPostRaw(t, base2, `{"jsonrpc":"2.0","id":3,"method":"ping"}`, nil))
	if busy2.status != http.StatusServiceUnavailable {
		t.Fatalf("新实例超限状态码 = %d，期望 503", busy2.status)
	}
	slowNew.sendRest(t, `}`)
	newRes := slowNew.wait(t)
	if newRes.status != http.StatusOK {
		t.Errorf("新慢请求完成后状态码 = %d，期望 200", newRes.status)
	}
	fixWaitFor(t, func() bool { return newInst.inFlight.Load() == 0 }, 2*time.Second, "新实例慢请求完成后计数未归零")
	if got := oldInst.inFlight.Load(); got != 0 {
		t.Errorf("旧实例计数被新实例影响，got %d", got)
	}

	// 额度恢复后新实例仍可正常接受请求。
	after := fixMustOK(t, fixPostRaw(t, base2, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, nil))
	if after.status != http.StatusOK {
		t.Fatalf("新实例计数恢复后 ping 状态码 = %d，期望 200", after.status)
	}
	afterMap := fixDecodeMap(t, after.body)
	if _, ok := afterMap["result"].(map[string]interface{}); !ok {
		t.Errorf("恢复后的 ping 响应缺少 result: %s", string(after.body))
	}
	fixWaitFor(t, func() bool { return newInst.inFlight.Load() == 0 }, 2*time.Second, "新实例最终计数未归零")
}

func TestServerFixStopTimeoutKeepsCountsIsolated(t *testing.T) {
	t.Setenv("A2AMCP_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	StopServer()
	t.Cleanup(StopServer)

	p1, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("启动旧实例失败: %v", err)
	}
	base1 := fmt.Sprintf("http://127.0.0.1:%d", p1)
	oldInst := fixCurrentInstance()
	if oldInst == nil {
		t.Fatal("启动后没有当前实例")
	}

	// 该请求故意一直不结束，让 Stop 的优雅等待达到超时；超时后旧 handler 仍会完成。
	slowOld := fixStartSlowPost(t, base1, `{"jsonrpc":"2.0","id":"late-old","method":"ping"`)
	fixWaitFor(t, func() bool { return oldInst.inFlight.Load() == 1 }, 3*time.Second, "旧实例未计入慢请求")

	stopElapsed := make(chan time.Duration, 1)
	go func() {
		begin := time.Now()
		StopServer()
		stopElapsed <- time.Since(begin)
	}()
	select {
	case d := <-stopElapsed:
		if d > 6*time.Second {
			t.Errorf("StopServer 超时等待异常过长: %v", d)
		}
		if d < 2*time.Second {
			t.Errorf("StopServer 未等待在途请求即返回: %v", d)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("StopServer 等待超时后仍未返回")
	}
	if got := oldInst.inFlight.Load(); got != 1 {
		t.Fatalf("Stop 超时返回后旧 handler 应仍在执行且计数为 1，实际 %d", got)
	}

	// 旧请求仍悬着时启动新实例，新实例必须能独立工作。
	p2, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", MaxConcurrent: 1})
	if err != nil {
		t.Fatalf("旧请求未完成时启动新实例失败: %v", err)
	}
	base2 := fmt.Sprintf("http://127.0.0.1:%d", p2)
	newInst := fixCurrentInstance()
	if newInst == nil || newInst == oldInst {
		t.Fatal("新实例未成为当前实例")
	}
	if got := newInst.inFlight.Load(); got != 0 {
		t.Fatalf("新实例初始 inFlight = %d，期望 0", got)
	}

	slowNew := fixStartSlowPost(t, base2, `{"jsonrpc":"2.0","id":"slow-new","method":"ping"`)
	fixWaitFor(t, func() bool { return newInst.inFlight.Load() == 1 }, 3*time.Second, "新实例未计入自身慢请求")
	busyBefore := fixMustOK(t, fixPostRaw(t, base2, `{"jsonrpc":"2.0","id":10,"method":"ping"}`, nil))
	if busyBefore.status != http.StatusServiceUnavailable {
		t.Fatalf("新实例超限状态码 = %d，期望 503", busyBefore.status)
	}

	// 旧请求现在才完成：它只能递减旧实例自己的计数。
	slowOld.sendRest(t, `}`)
	oldRes := slowOld.wait(t)
	if oldRes.status != http.StatusOK {
		t.Errorf("超时后迟到的旧请求状态码 = %d，期望 200（连接不应被错误破坏）", oldRes.status)
	}
	fixWaitFor(t, func() bool { return oldInst.inFlight.Load() == 0 }, 2*time.Second, "旧实例迟到请求完成后计数未归零")
	if got := newInst.inFlight.Load(); got != 1 {
		t.Fatalf("旧实例请求完成影响了新实例计数: 新实例 inFlight = %d，期望仍为 1", got)
	}
	busyAfter := fixMustOK(t, fixPostRaw(t, base2, `{"jsonrpc":"2.0","id":11,"method":"ping"}`, nil))
	if busyAfter.status != http.StatusServiceUnavailable {
		t.Fatalf("旧实例完成后新实例上限被突破，状态码 = %d，期望 503", busyAfter.status)
	}

	slowNew.sendRest(t, `}`)
	newRes := slowNew.wait(t)
	if newRes.status != http.StatusOK {
		t.Errorf("新实例慢请求完成状态码 = %d，期望 200", newRes.status)
	}
	fixWaitFor(t, func() bool { return newInst.inFlight.Load() == 0 }, 2*time.Second, "新实例最终计数未归零")
	if got := oldInst.inFlight.Load(); got != 0 {
		t.Errorf("旧实例最终计数 = %d，期望 0（不能为负或残留）", got)
	}
	after := fixMustOK(t, fixPostRaw(t, base2, `{"jsonrpc":"2.0","id":12,"method":"ping"}`, nil))
	if after.status != http.StatusOK {
		t.Fatalf("新实例恢复后 ping 状态码 = %d，期望 200", after.status)
	}
}

func TestServerFixConcurrentStartStop(t *testing.T) {
	t.Setenv("A2AMCP_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	StopServer()
	t.Cleanup(StopServer)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				if _, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", MaxConcurrent: 2}); err != nil {
					t.Errorf("并发 StartServer #%d 失败: %v", i, err)
				}
			} else {
				StopServer()
			}
		}(i)
	}
	wg.Wait()
	StopServer()
	if running, _, _ := IsServerRunning(); running {
		t.Error("并发 Start/Stop 全部结束后仍报告运行中")
	}
}

// ─── 2. /mcp 安全、Host/Origin/Content-Type/鉴权 ─────────────────────────────

func TestServerFixSecurity(t *testing.T) {
	t.Setenv("A2AMCP_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	StopServer()
	t.Cleanup(StopServer)

	// 非回环 bind 且未设置 Token：StartServer 必须直接拒绝，不能监听。
	for _, bind := range []string{"0.0.0.0", "::", "192.168.1.10", "example.com"} {
		if _, err := StartServer(ServerOptions{Port: 0, Bind: bind}); err == nil {
			StopServer()
			t.Errorf("非回环 bind=%q 且无 Token 不应启动成功", bind)
		}
		if running, _, _ := IsServerRunning(); running {
			t.Errorf("bind=%q 被拒绝后不应留下运行中的服务", bind)
		}
	}

	// 空 Bind 默认 127.0.0.1；MaxConcurrent<=0 默认 8；非回环带 Token 允许。
	norm, err := normalizeServerOptions(ServerOptions{})
	if err != nil {
		t.Fatalf("默认选项不应报错: %v", err)
	}
	if norm.Bind != "127.0.0.1" || norm.MaxConcurrent != 8 {
		t.Errorf("默认选项 = %+v，期望 bind=127.0.0.1 max=8", norm)
	}
	norm2, err := normalizeServerOptions(ServerOptions{Bind: "0.0.0.0", Token: "configured-token", MaxConcurrent: -3})
	if err != nil {
		t.Fatalf("非回环带 Token 应允许: %v", err)
	}
	if norm2.MaxConcurrent != 8 {
		t.Errorf("负 MaxConcurrent 默认值 = %d，期望 8", norm2.MaxConcurrent)
	}

	const token = "unit-test-token-7c1e-DO-NOT-LEAK"
	port, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", Token: token, MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("启动带 Token 服务失败: %v", err)
	}
	portStr := strconv.Itoa(int(port))
	base := "http://127.0.0.1:" + portStr
	auth := map[string]string{"Authorization": "Bearer " + token}
	reportDir := ReportDir()
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	// /health：Content-Type 与实例数据。
	health := fixMustOK(t, fixDoRequest(t, http.MethodGet, base+"/health", nil, nil))
	if health.status != http.StatusOK {
		t.Fatalf("/health 状态码 = %d，期望 200", health.status)
	}
	fixAssertJSONContentType(t, health.header.Get("Content-Type"))
	hm := fixDecodeMap(t, health.body)
	if hm["server"] != "a2amcp-tester" || hm["status"] != "ok" {
		t.Errorf("/health 内容异常: %s", string(health.body))
	}
	if hm["version"] != currentVersion {
		t.Errorf("/health version = %v，期望 %s", hm["version"], currentVersion)
	}
	if fmt.Sprint(hm["port"]) != portStr {
		t.Errorf("/health port = %v，期望 %s", hm["port"], portStr)
	}
	if hm["bind"] != "127.0.0.1" {
		t.Errorf("/health bind = %v，期望 127.0.0.1", hm["bind"])
	}

	// 鉴权：缺失/错误 Token 均 401；正确 Token 才 200。
	noAuth := fixMustOK(t, fixPostRaw(t, base, ping, nil))
	if noAuth.status != http.StatusUnauthorized {
		t.Errorf("无 Authorization 状态码 = %d，期望 401", noAuth.status)
	}
	fixAssertJSONContentType(t, noAuth.header.Get("Content-Type"))
	badAuth := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{"Authorization": "Bearer wrong-token"}))
	if badAuth.status != http.StatusUnauthorized {
		t.Errorf("错误 Authorization 状态码 = %d，期望 401", badAuth.status)
	}
	goodAuth := fixMustOK(t, fixPostRaw(t, base, ping, auth))
	if goodAuth.status != http.StatusOK {
		t.Fatalf("正确 Authorization 状态码 = %d，期望 200: %s", goodAuth.status, string(goodAuth.body))
	}
	fixAssertJSONContentType(t, goodAuth.header.Get("Content-Type"))

	// initialize 的 serverInfo.version 来自 currentVersion；协议版本来自配置/默认值。
	initBody := `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25"}}`
	initRes := fixMustOK(t, fixPostRaw(t, base, initBody, auth))
	if initRes.status != http.StatusOK {
		t.Fatalf("initialize 状态码 = %d，期望 200: %s", initRes.status, string(initRes.body))
	}
	initMap := fixDecodeMap(t, initRes.body)
	initResult, ok := initMap["result"].(map[string]interface{})
	if !ok {
		t.Fatalf("initialize 缺少 result: %s", string(initRes.body))
	}
	info, ok := initResult["serverInfo"].(map[string]interface{})
	if !ok {
		t.Fatalf("initialize 缺少 serverInfo: %s", string(initRes.body))
	}
	if info["version"] != currentVersion {
		t.Errorf("initialize serverInfo.version = %v，期望 %s", info["version"], currentVersion)
	}
	if initResult["protocolVersion"] != "2025-11-25" {
		t.Errorf("initialize protocolVersion = %v，期望协商到 2025-11-25", initResult["protocolVersion"])
	}

	// Host 校验（回环绑定）：恶意 Host 403 且不执行工具。
	evilHostArgs := `{"jsonrpc":"2.0","id":"evil-host","method":"tools/call","params":{"name":"export_report","arguments":{"out":"evil-host-report.html"}}}`
	evilHostHeaders := map[string]string{
		"Authorization": "Bearer " + token,
		"Host":          "evil.example",
	}
	evilHost := fixMustOK(t, fixPostRaw(t, base, evilHostArgs, evilHostHeaders))
	if evilHost.status != http.StatusForbidden {
		t.Errorf("恶意 Host 状态码 = %d，期望 403: %s", evilHost.status, string(evilHost.body))
	}
	fixAssertJSONContentType(t, evilHost.header.Get("Content-Type"))
	fixAssertNotExist(t, filepath.Join(reportDir, "evil-host-report.html"))

	healthEvilHost := fixMustOK(t, fixDoRequest(t, http.MethodGet, base+"/health", nil, map[string]string{"Host": "evil.example"}))
	if healthEvilHost.status != http.StatusForbidden {
		t.Errorf("/health 恶意 Host 状态码 = %d，期望 403", healthEvilHost.status)
	}

	// 允许的 Host：localhost:<port>、127.0.0.1:<port>、[::1]:<port>。
	for _, allowedHost := range []string{"localhost:" + portStr, "127.0.0.1:" + portStr, "[::1]:" + portStr} {
		r := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{
			"Authorization": "Bearer " + token,
			"Host":          allowedHost,
		}))
		if r.status != http.StatusOK {
			t.Errorf("Host=%q 状态码 = %d，期望 200: %s", allowedHost, r.status, string(r.body))
		}
	}

	// Origin：缺失允许（非浏览器客户端）；同源 http/https 允许；其他 403 且不执行工具。
	sameOriginHTTP := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{
		"Authorization": "Bearer " + token,
		"Origin":        "http://127.0.0.1:" + portStr,
	}))
	if sameOriginHTTP.status != http.StatusOK {
		t.Errorf("http 同源 Origin 状态码 = %d，期望 200: %s", sameOriginHTTP.status, string(sameOriginHTTP.body))
	}
	sameOriginHTTPS := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{
		"Authorization": "Bearer " + token,
		"Origin":        "https://127.0.0.1:" + portStr,
	}))
	if sameOriginHTTPS.status != http.StatusOK {
		t.Errorf("https 同源 Origin 状态码 = %d，期望 200: %s", sameOriginHTTPS.status, string(sameOriginHTTPS.body))
	}
	sameLocalhost := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{
		"Authorization": "Bearer " + token,
		"Host":          "localhost:" + portStr,
		"Origin":        "http://localhost:" + portStr,
	}))
	if sameLocalhost.status != http.StatusOK {
		t.Errorf("localhost 同源 Origin 状态码 = %d，期望 200: %s", sameLocalhost.status, string(sameLocalhost.body))
	}

	otherPort := int(port) + 1
	if otherPort > 65535 {
		otherPort = int(port) - 1
	}
	badOrigins := []string{
		"http://evil.example",
		"https://evil.example",
		"null",
		"http://127.0.0.1:" + strconv.Itoa(otherPort),
		"http://localhost:" + portStr, // 与请求 Host 127.0.0.1 不同源
		"ftp://127.0.0.1:" + portStr,
		"not a url",
	}
	for i, origin := range badOrigins {
		outName := fmt.Sprintf("evil-origin-%d.html", i)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"evil-origin","method":"tools/call","params":{"name":"export_report","arguments":{"out":%q}}}`, outName)
		r := fixMustOK(t, fixPostRaw(t, base, body, map[string]string{
			"Authorization": "Bearer " + token,
			"Origin":        origin,
		}))
		if r.status != http.StatusForbidden {
			t.Errorf("Origin=%q 状态码 = %d，期望 403: %s", origin, r.status, string(r.body))
		}
		fixAssertJSONContentType(t, r.header.Get("Content-Type"))
		fixAssertNotExist(t, filepath.Join(reportDir, outName))
	}

	// Content-Type：仅 POST application/json（允许 charset/参数）；text/plain 等 415。
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "application/json-patch+json", "multipart/form-data; boundary=x"} {
		outName := "evil-ct-" + strings.NewReplacer("/", "_", "+", "_", ";", "_", " ", "_", "=", "_").Replace(ct) + ".html"
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"evil-ct","method":"tools/call","params":{"name":"export_report","arguments":{"out":%q}}}`, outName)
		r := fixMustOK(t, fixPostRaw(t, base, body, map[string]string{
			"Authorization": "Bearer " + token,
			"Content-Type":  ct,
		}))
		if r.status != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type=%q 状态码 = %d，期望 415: %s", ct, r.status, string(r.body))
		}
		fixAssertJSONContentType(t, r.header.Get("Content-Type"))
		fixAssertNotExist(t, filepath.Join(reportDir, outName))
	}
	missingCT := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "",
	}))
	if missingCT.status != http.StatusUnsupportedMediaType {
		t.Errorf("缺失 Content-Type 状态码 = %d，期望 415", missingCT.status)
	}
	for _, ct := range []string{"application/json; charset=utf-8", "application/json;charset=UTF-8", "Application/JSON; Charset=utf-8"} {
		r := fixMustOK(t, fixPostRaw(t, base, ping, map[string]string{
			"Authorization": "Bearer " + token,
			"Content-Type":  ct,
		}))
		if r.status != http.StatusOK {
			t.Errorf("Content-Type=%q 状态码 = %d，期望 200: %s", ct, r.status, string(r.body))
		}
		fixAssertJSONContentType(t, r.header.Get("Content-Type"))
	}

	// 非 POST 仍 405。
	getMCP := fixMustOK(t, fixDoRequest(t, http.MethodGet, base+"/mcp", nil, auth))
	if getMCP.status != http.StatusMethodNotAllowed {
		t.Errorf("GET /mcp 状态码 = %d，期望 405", getMCP.status)
	}
	fixAssertJSONContentType(t, getMCP.header.Get("Content-Type"))
	if allow := getMCP.header.Get("Allow"); allow != "POST" {
		t.Errorf("GET /mcp Allow = %q，期望 POST", allow)
	}
}

// ─── 3. JSON-RPC 健壮性 / 导出报告 ──────────────────────────────────────────

func TestServerFixJSONRPCProtocol(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("A2AMCP_CONFIG", configPath)
	StopServer()
	t.Cleanup(StopServer)

	port, err := StartServer(ServerOptions{Port: 0, Bind: "127.0.0.1", MaxConcurrent: 2})
	if err != nil {
		t.Fatalf("启动服务失败: %v", err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)

	// 解析错误 / 非 object 请求：错误码必须是 JSON number。
	badBodies := []struct {
		name   string
		body   string
		status int
		code   int
	}{
		{"malformed", `{"jsonrpc":`, http.StatusBadRequest, jsonRPCParseError},
		{"empty", ``, http.StatusBadRequest, jsonRPCParseError},
		{"trailing", `{"jsonrpc":"2.0","id":1,"method":"ping"} trailing`, http.StatusBadRequest, jsonRPCParseError},
		{"array", `[]`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"null", `null`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"number", `42`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"string", `"hello"`, http.StatusBadRequest, jsonRPCInvalidRequest},
		{"bool", `true`, http.StatusBadRequest, jsonRPCInvalidRequest},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			r := fixMustOK(t, fixPostRaw(t, base, tc.body, nil))
			if r.status != tc.status {
				t.Errorf("状态码 = %d，期望 %d: %s", r.status, tc.status, string(r.body))
			}
			fixAssertJSONContentType(t, r.header.Get("Content-Type"))
			code, msg := fixDecodeRPCError(t, r.body)
			if code != tc.code {
				t.Errorf("error.code = %d，期望 %d: %s", code, tc.code, string(r.body))
			}
			if msg == "" {
				t.Errorf("error.message 不应为空: %s", string(r.body))
			}
			m := fixDecodeMap(t, r.body)
			if id, ok := m["id"]; !ok || id != nil {
				t.Errorf("解析/非法请求错误 id 应为 null: %v", m["id"])
			}
		})
	}

	// 未知方法：-32601，id 原样回传。
	unknown := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":7,"method":"no/such/method"}`, nil))
	if unknown.status != http.StatusOK {
		t.Errorf("未知方法状态码 = %d，期望 200", unknown.status)
	}
	if code, _ := fixDecodeRPCError(t, unknown.body); code != jsonRPCMethodNotFound {
		t.Errorf("未知方法 error.code = %d，期望 %d", code, jsonRPCMethodNotFound)
	}
	if um := fixDecodeMap(t, unknown.body); fmt.Sprint(um["id"]) != "7" {
		t.Errorf("未知方法响应 id = %v，期望 7", um["id"])
	}

	// id 可以是 string / number / null；大整数不应丢精度；null id 不等于通知。
	strID := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":"abc","method":"ping"}`, nil))
	if strID.status != http.StatusOK {
		t.Errorf("string id ping 状态码 = %d", strID.status)
	}
	if m := fixDecodeMap(t, strID.body); m["id"] != "abc" {
		t.Errorf("string id 响应 = %v，期望 abc", m["id"])
	}
	bigID := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, nil))
	if !bytes.Contains(bigID.body, []byte("9007199254740993")) {
		t.Errorf("大整数 id 未原样保留: %s", string(bigID.body))
	}
	nullID := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":null,"method":"ping"}`, nil))
	if nullID.status != http.StatusOK {
		t.Errorf("null id ping 状态码 = %d，期望 200", nullID.status)
	}
	nm := fixDecodeMap(t, nullID.body)
	if _, present := nm["id"]; !present || nm["id"] != nil {
		t.Errorf("null id 响应应含 id:null，实际 %s", string(nullID.body))
	}
	if _, ok := nm["result"].(map[string]interface{}); !ok {
		t.Errorf("null id ping 响应缺少 result: %s", string(nullID.body))
	}
	boolID := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":true,"method":"ping"}`, nil))
	if code, _ := fixDecodeRPCError(t, boolID.body); code != jsonRPCInvalidRequest {
		t.Errorf("非法 id 类型 error.code = %d，期望 %d", code, jsonRPCInvalidRequest)
	}

	// 缺少 method / method 非字符串：-32600。
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":8}`,
		`{"jsonrpc":"2.0","id":8,"method":123}`,
		`{"jsonrpc":"2.0","id":8,"method":""}`,
	} {
		r := fixMustOK(t, fixPostRaw(t, base, body, nil))
		if code, _ := fixDecodeRPCError(t, r.body); code != jsonRPCInvalidRequest {
			t.Errorf("非法 method 请求 %s: error.code = %d，期望 %d", body, code, jsonRPCInvalidRequest)
		}
	}

	// 通知：无 id，不返回 result/error 响应体，202。
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"no/such/notification"}`,
		`{"jsonrpc":"2.0","method":"tools/call","params":[]}`,
	} {
		r := fixMustOK(t, fixPostRaw(t, base, body, nil))
		if r.status != http.StatusAccepted {
			t.Errorf("通知 %s 状态码 = %d，期望 202", body, r.status)
		}
		if len(r.body) != 0 {
			t.Errorf("通知 %s 不应返回响应体，实际 %q", body, string(r.body))
		}
	}

	// tools/call 参数安全：缺失/类型错误返回 -32602，不得 panic。
	invalidParamsBodies := []string{
		`{"jsonrpc":"2.0","id":"p1","method":"tools/call"}`,
		`{"jsonrpc":"2.0","id":"p2","method":"tools/call","params":{}}`,
		`{"jsonrpc":"2.0","id":"p3","method":"tools/call","params":{"name":123}}`,
		`{"jsonrpc":"2.0","id":"p4","method":"tools/call","params":{"name":"call_mcp_tool","arguments":"oops"}}`,
		`{"jsonrpc":"2.0","id":"p5","method":"tools/call","params":{"name":"call_mcp_tool","arguments":[]}}`,
		`{"jsonrpc":"2.0","id":"p6","method":"tools/call","params":{"name":"call_mcp_tool","arguments":{"tool":"echo","url":"http://127.0.0.1:1/mcp","arguments":"oops"}}}`,
		`{"jsonrpc":"2.0","id":"p7","method":"tools/call","params":{"name":"call_mcp_tool","arguments":{"tool":123,"url":"http://127.0.0.1:1/mcp"}}}`,
		`{"jsonrpc":"2.0","id":"p8","method":"tools/call","params":[]}`,
	}
	for _, body := range invalidParamsBodies {
		r := fixMustOK(t, fixPostRaw(t, base, body, nil))
		if r.status != http.StatusOK {
			t.Errorf("tools/call 参数错误状态码 = %d，期望 200: %s", r.status, string(r.body))
		}
		fixAssertJSONContentType(t, r.header.Get("Content-Type"))
		code, msg := fixDecodeRPCError(t, r.body)
		if code != jsonRPCInvalidParams {
			t.Errorf("tools/call 参数错误 %s: error.code = %d，期望 %d（%s）", body, code, jsonRPCInvalidParams, msg)
		}
		if msg == "" {
			t.Errorf("tools/call 参数错误 message 为空: %s", string(r.body))
		}
	}

	// 直接调用 dispatch / callTool 也不得因单值断言 panic。
	directCases := []struct {
		name   string
		method string
		params map[string]interface{}
	}{
		{"nil params", "tools/call", nil},
		{"missing name", "tools/call", map[string]interface{}{}},
		{"nonstring name", "tools/call", map[string]interface{}{"name": 99}},
		{"nonobject arguments", "tools/call", map[string]interface{}{"name": "call_mcp_tool", "arguments": "bad"}},
		{"nested nonobject arguments", "tools/call", map[string]interface{}{
			"name":      "call_mcp_tool",
			"arguments": map[string]interface{}{"tool": "echo", "url": "http://127.0.0.1:1/mcp", "arguments": 12},
		}},
	}
	for _, tc := range directCases {
		_, err := dispatch(tc.method, tc.params)
		fixAssertRPCErrorIs(t, err, jsonRPCInvalidParams)
	}
	if _, err := callTool("call_mcp_tool", map[string]interface{}{"arguments": "bad"}); err == nil {
		t.Error("callTool 非对象 arguments 应返回错误")
	} else {
		fixAssertRPCErrorIs(t, err, jsonRPCInvalidParams)
	}
	if _, err := callTool("call_mcp_tool", map[string]interface{}{"tool": "echo", "url": "http://127.0.0.1:1/mcp", "arguments": []interface{}{1}}); err == nil {
		t.Error("callTool 数组 arguments 应返回错误")
	} else {
		fixAssertRPCErrorIs(t, err, jsonRPCInvalidParams)
	}

	// tools/list 与 export_report 描述。
	listRes := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":"list-1","method":"tools/list"}`, nil))
	if listRes.status != http.StatusOK {
		t.Fatalf("tools/list 状态码 = %d，期望 200", listRes.status)
	}
	fixAssertJSONContentType(t, listRes.header.Get("Content-Type"))
	lm := fixDecodeMap(t, listRes.body)
	lr, ok := lm["result"].(map[string]interface{})
	if !ok {
		t.Fatalf("tools/list 缺少 result: %s", string(listRes.body))
	}
	tools, ok := lr["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		t.Fatalf("tools/list 缺少 tools 数组: %s", string(listRes.body))
	}
	foundExport := false
	for _, item := range tools {
		tm, _ := item.(map[string]interface{})
		if tm["name"] == "export_report" {
			foundExport = true
			desc, _ := tm["description"].(string)
			if !strings.Contains(desc, "仅允许报告目录") {
				t.Errorf("export_report 描述未说明目录限制: %q", desc)
			}
		}
	}
	if !foundExport {
		t.Error("tools/list 缺少 export_report")
	}

	// 超过 8MiB 的请求体：413 JSON-RPC error（code 仍为 number）。
	prefix := `{"jsonrpc":"2.0","id":"big","method":"ping","params":{"pad":"`
	suffix := `"}}`
	padLen := (8 << 20) - len(prefix) - len(suffix) + 1
	var huge bytes.Buffer
	huge.Grow(len(prefix) + padLen + len(suffix))
	huge.WriteString(prefix)
	huge.Write(bytes.Repeat([]byte("a"), padLen))
	huge.WriteString(suffix)
	bigRes := fixMustOK(t, fixDoRequest(t, http.MethodPost, base+"/mcp", &huge, map[string]string{"Content-Type": "application/json"}))
	if bigRes.status != http.StatusRequestEntityTooLarge {
		t.Errorf("超大请求体状态码 = %d，期望 413: %s", bigRes.status, string(bigRes.body))
	}
	fixAssertJSONContentType(t, bigRes.header.Get("Content-Type"))
	if code, _ := fixDecodeRPCError(t, bigRes.body); code != jsonRPCInvalidRequest {
		t.Errorf("超大请求体 error.code = %d，期望 %d", code, jsonRPCInvalidRequest)
	}

	// 协议版本空配置回退 DefaultVersions，不 panic；HTTP initialize 的版本来自 currentVersion。
	if err := os.WriteFile(configPath, []byte(`{"schema_version":2,"profile":"stable","protocol_versions":[]}`), 0644); err != nil {
		t.Fatalf("写入临时配置失败: %v", err)
	}
	initRes := fixMustOK(t, fixPostRaw(t, base, `{"jsonrpc":"2.0","id":"init-empty","method":"initialize","params":{}}`, nil))
	if initRes.status != http.StatusOK {
		t.Fatalf("空协议版本 initialize 状态码 = %d: %s", initRes.status, string(initRes.body))
	}
	im := fixDecodeMap(t, initRes.body)
	ir, ok := im["result"].(map[string]interface{})
	if !ok {
		t.Fatalf("initialize 缺少 result: %s", string(initRes.body))
	}
	if ir["protocolVersion"] != DefaultVersions()[0] {
		t.Errorf("空 ProtocolVersions 回退协议版本 = %v，期望 %s", ir["protocolVersion"], DefaultVersions()[0])
	}
	info, _ := ir["serverInfo"].(map[string]interface{})
	if info["version"] != currentVersion {
		t.Errorf("initialize serverInfo.version = %v，期望 %s", info["version"], currentVersion)
	}
	// 直接 dispatch（params=nil）也不得 panic。
	if _, err := dispatch("initialize", nil); err != nil {
		t.Errorf("dispatch initialize nil params 失败: %v", err)
	}
}

func TestServerFixHandlerReadError(t *testing.T) {
	inst := &serverInstance{
		opts: ServerOptions{MaxConcurrent: 0}, // handler 内部也应对 <=0 回退默认 8
		port: 12345,
		bind: "127.0.0.1",
	}
	h := newServerHandler(inst)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:12345/mcp", fixFailingReader{})
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("读取请求体失败状态码 = %d，期望 400: %s", rec.Code, rec.Body.String())
	}
	fixAssertJSONContentType(t, rec.Header().Get("Content-Type"))
	code, msg := fixDecodeRPCError(t, rec.Body.Bytes())
	if code != jsonRPCParseError {
		t.Errorf("读取请求体失败 error.code = %d，期望 %d", code, jsonRPCParseError)
	}
	if msg == "" {
		t.Error("读取请求体失败 error.message 为空")
	}
	if got := inst.inFlight.Load(); got != 0 {
		t.Errorf("读错误返回后 inFlight = %d，期望 0", got)
	}
}

func TestServerFixCallToolArgumentsHandling(t *testing.T) {
	t.Setenv("A2AMCP_CONFIG", filepath.Join(t.TempDir(), "config.json"))

	var mu sync.Mutex
	calls := 0
	var gotTool string
	var gotArgs interface{}
	var gotArgsPresent bool
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		method, _ := req["method"].(string)
		params, _ := req["params"].(map[string]interface{})
		if method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if method == "tools/call" {
			mu.Lock()
			calls++
			gotTool, _ = params["name"].(string)
			gotArgs, gotArgsPresent = params["arguments"]
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		var result map[string]interface{}
		switch method {
		case "initialize":
			result = map[string]interface{}{
				"protocolVersion": params["protocolVersion"],
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
				"serverInfo":      map[string]string{"name": "fake-mcp", "version": "1.0.0"},
			}
		case "tools/call":
			result = map[string]interface{}{
				"content": []map[string]string{{"type": "text", "text": "fake tool ok"}},
				"isError": false,
			}
		default:
			result = map[string]interface{}{}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      req["id"],
			"result":  result,
		})
	}))
	defer fake.Close()

	for _, tc := range []struct {
		name      string
		arguments interface{}
		include   bool
	}{
		{"missing", nil, false},
		{"null", nil, true},
		{"empty object", map[string]interface{}{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]interface{}{"url": fake.URL, "tool": "echo"}
			if tc.include {
				args["arguments"] = tc.arguments
			}
			text, err := callTool("call_mcp_tool", args)
			if err != nil {
				t.Fatalf("call_mcp_tool(%s) 失败: %v", tc.name, err)
			}
			if text != "fake tool ok" {
				t.Errorf("返回文本 = %q，期望 fake tool ok", text)
			}
			mu.Lock()
			tool := gotTool
			got := gotArgs
			present := gotArgsPresent
			mu.Unlock()
			if tool != "echo" {
				t.Errorf("上游收到 tool = %q，期望 echo", tool)
			}
			if !present {
				t.Errorf("上游 arguments 缺失，期望空对象")
			}
			m, ok := got.(map[string]interface{})
			if !ok {
				t.Fatalf("上游 arguments 类型 = %T，期望对象", got)
			}
			if len(m) != 0 {
				t.Errorf("上游 arguments = %v，期望空对象", m)
			}
		})
	}

	// 通过 dispatch / tools/call 走同样路径：缺失 arguments（外层与内层）均视为空 map。
	mu.Lock()
	calls = 0
	mu.Unlock()
	res, err := dispatch("tools/call", map[string]interface{}{
		"name":      "call_mcp_tool",
		"arguments": map[string]interface{}{"url": fake.URL, "tool": "echo"},
	})
	if err != nil {
		t.Fatalf("dispatch call_mcp_tool 缺失 arguments 失败: %v", err)
	}
	rm, ok := res.(map[string]interface{})
	if !ok {
		t.Fatalf("dispatch 返回类型异常: %T", res)
	}
	if isErr, _ := rm["isError"].(bool); isErr {
		t.Errorf("dispatch call_mcp_tool 意外 isError: %v", res)
	}
	mu.Lock()
	count := calls
	mu.Unlock()
	if count != 1 {
		t.Errorf("上游调用次数 = %d，期望 1", count)
	}

	// 普通工具（list_targets）无 arguments 也可调用。
	listRes, err := dispatch("tools/call", map[string]interface{}{"name": "list_targets"})
	if err != nil {
		t.Fatalf("list_targets 无 arguments 失败: %v", err)
	}
	if lm, ok := listRes.(map[string]interface{}); !ok {
		t.Fatalf("list_targets 返回类型异常: %T", listRes)
	} else if isErr, _ := lm["isError"].(bool); isErr {
		t.Errorf("list_targets 意外 isError: %v", lm)
	}

	// 上游 MCP 业务错误仍以 isError 结果返回（不是 JSON-RPC 错误）。
	badMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":999,"error":{"code":-32000,"message":"upstream failed"}}`))
	}))
	defer badMCP.Close()
	res, err = dispatch("tools/call", map[string]interface{}{
		"name":      "call_mcp_tool",
		"arguments": map[string]interface{}{"url": badMCP.URL, "tool": "echo"},
	})
	if err != nil {
		t.Fatalf("上游业务错误应返回 isError 结果而非 JSON-RPC 错误: %v", err)
	}
	bm, _ := res.(map[string]interface{})
	if isErr, _ := bm["isError"].(bool); !isErr {
		t.Errorf("上游业务错误应设置 isError=true: %v", res)
	}
}

func TestServerFixExportReportPathAndWriteErrors(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("A2AMCP_CONFIG", configPath)
	reportDir := ReportDir()
	parentDir := filepath.Dir(reportDir)

	// 绝对路径样本使用本次测试唯一名字，避免与真实文件巧合冲突。
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	escapedOSAbs := filepath.Join(t.TempDir(), "fix-abs-evil-"+stamp+".html")
	escapedTmpAbs := "/tmp/a2amcp-fix-abs-evil-" + stamp + ".html"
	escapedWinAbs := `C:\a2amcp-fix-abs-evil-` + stamp + `.html`
	escapedWinFwdAbs := "C:/a2amcp-fix-abs-evil-" + stamp + ".html"

	badOuts := []struct {
		name    string
		out     string
		escaped string
	}{
		{"parent traversal", "../evil-" + stamp + ".html", filepath.Join(parentDir, "evil-"+stamp+".html")},
		{"nested traversal", "sub/../../evil2-" + stamp + ".html", filepath.Join(parentDir, "evil2-"+stamp+".html")},
		{"windows traversal", `..\evil3-` + stamp + `.html`, filepath.Join(parentDir, "evil3-"+stamp+".html")},
		{"bare parent", "..", ""},
		{"current dir", ".", ""},
		{"os absolute", escapedOSAbs, escapedOSAbs},
		{"tmp absolute", escapedTmpAbs, escapedTmpAbs},
		{"windows absolute", escapedWinAbs, escapedWinAbs},
		{"windows forward absolute", escapedWinFwdAbs, escapedWinFwdAbs},
		{"windows drive relative", `C:evil-` + stamp + `.html`, ""},
		{"nul byte", "bad\x00name.html", ""},
	}
	for _, tc := range badOuts {
		t.Run(tc.name, func(t *testing.T) {
			text, err := callTool("export_report", map[string]interface{}{"out": tc.out})
			if err == nil {
				t.Fatalf("非法 out=%q 应被拒绝，实际成功: %s", tc.out, text)
			}
			if strings.Contains(text, "报告已生成") || strings.Contains(err.Error(), "报告已生成") {
				t.Errorf("非法 out 不应声称报告已生成: text=%q err=%v", text, err)
			}
			fixAssertRPCErrorIs(t, err, jsonRPCInvalidParams)
			if tc.escaped != "" {
				fixAssertNotExist(t, tc.escaped)
			}
		})
	}

	// dispatch 同样拒绝越界路径，且不生成文件。
	_, err := dispatch("tools/call", map[string]interface{}{
		"name":      "export_report",
		"arguments": map[string]interface{}{"out": "../dispatch-evil-" + stamp + ".html"},
	})
	fixAssertRPCErrorIs(t, err, jsonRPCInvalidParams)
	fixAssertNotExist(t, filepath.Join(parentDir, "dispatch-evil-"+stamp+".html"))

	// 合法文件名：写入 ReportDir()。
	text, err := callTool("export_report", map[string]interface{}{"out": "ok.html"})
	if err != nil {
		t.Fatalf("合法文件名导出失败: %v", err)
	}
	if !strings.Contains(text, "报告已生成") {
		t.Errorf("合法导出返回信息异常: %q", text)
	}
	okPath := filepath.Join(reportDir, "ok.html")
	okData, err := os.ReadFile(okPath)
	if err != nil {
		t.Fatalf("合法报告文件未生成 %s: %v", okPath, err)
	}
	if !bytes.Contains(okData, []byte("<html")) {
		t.Errorf("生成的报告不是 HTML: %.100q", okData)
	}

	// 合法相对子路径：也限制在 ReportDir() 内并自动创建子目录。
	text, err = callTool("export_report", map[string]interface{}{"out": "sub/dir/nested.html"})
	if err != nil {
		t.Fatalf("合法相对子路径导出失败: %v", err)
	}
	if !strings.Contains(text, "报告已生成") {
		t.Errorf("合法子路径导出返回信息异常: %q", text)
	}
	if _, err := os.Stat(filepath.Join(reportDir, "sub", "dir", "nested.html")); err != nil {
		t.Errorf("相对子路径报告未生成: %v", err)
	}

	// 空 out（含 args=nil）走 DefaultReportPath()。
	if text, err = callTool("export_report", nil); err != nil {
		t.Fatalf("空 out 默认导出失败: %v", err)
	}
	if !strings.Contains(text, "报告已生成") {
		t.Errorf("默认导出返回信息异常: %q", text)
	}
	defaults, err := filepath.Glob(filepath.Join(reportDir, "report-*.html"))
	if err != nil || len(defaults) == 0 {
		t.Errorf("默认报告路径未在报告目录生成: err=%v files=%v", err, defaults)
	}

	// WriteHTML 失败（目标为已存在目录）必须返回错误，不得声称成功。
	failDir := filepath.Join(reportDir, "fail-dir")
	if err := os.MkdirAll(failDir, 0755); err != nil {
		t.Fatalf("创建失败目录夹具失败: %v", err)
	}
	text, err = callTool("export_report", map[string]interface{}{"out": "fail-dir"})
	if err == nil {
		t.Fatalf("写入目录应失败，却返回成功: %q", text)
	}
	if strings.Contains(text, "报告已生成") || strings.Contains(err.Error(), "报告已生成") {
		t.Errorf("WriteHTML 失败时仍声称报告已生成: text=%q err=%v", text, err)
	}
	if !strings.Contains(err.Error(), "写入报告失败") {
		t.Errorf("WriteHTML 失败错误信息未透出: %v", err)
	}

	// dispatch 层：WriteHTML 失败返回 isError 结果，不再声称“报告已生成”。
	res, derr := dispatch("tools/call", map[string]interface{}{
		"name":      "export_report",
		"arguments": map[string]interface{}{"out": "fail-dir"},
	})
	if derr != nil {
		t.Fatalf("WriteHTML 普通失败应包装为 isError 工具结果，实际 JSON-RPC err=%v", derr)
	}
	rm, ok := res.(map[string]interface{})
	if !ok {
		t.Fatalf("dispatch 返回类型异常: %T", res)
	}
	if isErr, _ := rm["isError"].(bool); !isErr {
		t.Errorf("WriteHTML 失败应设置 isError=true: %v", res)
	}
	contentText := ""
	switch cs := rm["content"].(type) {
	case []map[string]string:
		for _, c := range cs {
			contentText += c["text"]
		}
	case []interface{}:
		for _, c := range cs {
			if m, ok := c.(map[string]interface{}); ok {
				if s, ok := m["text"].(string); ok {
					contentText += s
				}
			}
		}
	}
	if strings.Contains(contentText, "报告已生成") {
		t.Errorf("失败结果仍包含“报告已生成”: %q", contentText)
	}
	if !strings.Contains(contentText, "写入报告失败") {
		t.Errorf("失败结果未包含写入错误信息: %q", contentText)
	}

	// toolsSpec 的导出工具说明应提示目录限制。
	found := false
	for _, tool := range toolsSpec() {
		if tool["name"] == "export_report" {
			found = true
			desc, _ := tool["description"].(string)
			if !strings.Contains(desc, "仅允许报告目录") {
				t.Errorf("toolsSpec export_report 描述缺少目录限制说明: %q", desc)
			}
		}
	}
	if !found {
		t.Error("toolsSpec 缺少 export_report")
	}
}
