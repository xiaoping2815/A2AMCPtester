package main

import (
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func fixReportConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("A2AMCP_CONFIG", filepath.Join(dir, "config.json"))
	return dir
}

func fixReportTempLeftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("读取目录失败: %v", err)
	}
	var left []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".report-") {
			left = append(left, e.Name())
		}
	}
	return left
}

// TestFixReportDefaultPathUniqueConcurrent 回归：同秒/并发调用 DefaultReportPath 每份唯一。
func TestFixReportDefaultPathUniqueConcurrent(t *testing.T) {
	fixReportConfig(t)
	const n = 512
	paths := make(chan string, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			paths <- DefaultReportPath()
		}()
	}
	close(start)
	wg.Wait()
	close(paths)

	seen := map[string]bool{}
	count := 0
	for p := range paths {
		count++
		if seen[p] {
			t.Errorf("并发生成的报告路径重复: %s", p)
		}
		seen[p] = true
		if filepath.Dir(p) != ReportDir() {
			t.Errorf("路径目录 = %q, want %q", filepath.Dir(p), ReportDir())
		}
		base := filepath.Base(p)
		if !strings.HasPrefix(base, "report-") || !strings.HasSuffix(base, ".html") {
			t.Errorf("路径格式异常: %s", base)
		}
	}
	if count != n {
		t.Fatalf("收到路径数 = %d, want %d", count, n)
	}
	// 同一时刻连续调用也必须唯一。
	for i := 0; i < 64; i++ {
		p := DefaultReportPath()
		if seen[p] {
			t.Fatalf("连续调用生成重复路径: %s", p)
		}
		seen[p] = true
	}
}

// TestFixReportWriteHTMLAtomicEscapingOverwrite 覆盖转义、自动建目录、原子覆盖、
// 失败不留临时文件、MkdirAll 错误向上返回。
func TestFixReportWriteHTMLAtomicEscapingOverwrite(t *testing.T) {
	fixReportConfig(t)
	path := DefaultReportPath()
	title := `报告标题 <b>& "quoted"</b>`
	entries := []ReportEntry{
		{
			Kind: "MCP", Name: `<script>alert("name")</script>`,
			URL: `https://example.com/?a=1&b=<tag>`, Connected: true, LatencyMs: 12,
			Report: `工具报告 <script>alert("report")</script> & "quotes"`,
		},
		{
			Kind: "A2A", Name: `<iframe src=x>`, URL: `http://example.com/"`,
			Connected: false, LatencyMs: 5, Report: `失败 <img src=x onerror=alert(1)> & 'single'`,
		},
	}
	if err := WriteHTML(path, title, entries); err != nil {
		t.Fatalf("WriteHTML 失败: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取报告失败: %v", err)
	}
	content := string(data)
	if !strings.HasPrefix(content, "<!DOCTYPE html>") || !strings.HasSuffix(strings.TrimSpace(content), "</html>") {
		t.Errorf("报告不是完整 HTML")
	}
	if !strings.Contains(content, html.EscapeString(title)) {
		t.Errorf("标题未按 HTML 转义输出")
	}
	for _, raw := range []string{"<script>alert", "<iframe", "<img src=x", "onerror=alert(1)>"} {
		if strings.Contains(content, raw) {
			t.Errorf("报告包含未转义的恶意片段 %q", raw)
		}
	}
	for _, want := range []string{"&lt;script&gt;alert(&#34;name&#34;)&lt;/script&gt;", "&lt;iframe src=x&gt;", "&lt;img src=x onerror=alert(1)&gt;", "&amp; &#34;quotes&#34;"} {
		if !strings.Contains(content, want) {
			t.Errorf("报告缺少转义后的片段 %q", want)
		}
	}
	if left := fixReportTempLeftovers(t, ReportDir()); len(left) != 0 {
		t.Errorf("成功写入后残留临时文件: %v", left)
	}

	// 覆盖已有文件：必须原子替换为全新完整内容。
	title2 := "第二版 <ok>"
	entries2 := []ReportEntry{{Kind: "MCP", Name: "new-name", URL: "http://new.example/", Connected: true, LatencyMs: 1, Report: "new report"}}
	if err := WriteHTML(path, title2, entries2); err != nil {
		t.Fatalf("覆盖 WriteHTML 失败: %v", err)
	}
	data2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取覆盖后的报告失败: %v", err)
	}
	content2 := string(data2)
	if !strings.Contains(content2, html.EscapeString(title2)) || !strings.Contains(content2, "new-name") || !strings.Contains(content2, "new report") {
		t.Errorf("覆盖后的报告未包含新内容")
	}
	if strings.Contains(content2, "alert") || strings.Contains(content2, "iframe") {
		t.Errorf("覆盖后的报告仍含旧内容")
	}
	if !strings.HasPrefix(content2, "<!DOCTYPE html>") || !strings.HasSuffix(strings.TrimSpace(content2), "</html>") {
		t.Errorf("覆盖后报告结构不完整")
	}
	if left := fixReportTempLeftovers(t, ReportDir()); len(left) != 0 {
		t.Errorf("覆盖写入后残留临时文件: %v", left)
	}

	// 失败路径 1：父路径是普通文件 -> MkdirAll 错误必须返回。
	baseDir := filepath.Dir(ReportDir())
	blockFile := filepath.Join(baseDir, "blocker-file")
	if err := os.WriteFile(blockFile, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := WriteHTML(filepath.Join(blockFile, "sub", "report.html"), "t", nil); err == nil {
		t.Errorf("MkdirAll 失败时 WriteHTML 应返回 error")
	}

	// 失败路径 2：目标路径是已有目录 -> Rename 失败，清理临时文件且不破坏目标。
	targetDir := filepath.Join(ReportDir(), "existing-dir")
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := WriteHTML(targetDir, "t", nil); err == nil {
		t.Errorf("Rename 到目录应返回 error")
	}
	if st, err := os.Stat(targetDir); err != nil || !st.IsDir() {
		t.Errorf("失败的覆盖破坏已有目录: %v", err)
	}
	if left := fixReportTempLeftovers(t, ReportDir()); len(left) != 0 {
		t.Errorf("失败写入后残留临时文件: %v", left)
	}
}

// TestFixReportAppendHistoryErrorsAndNegativeLimit 覆盖负/零 limit 不 panic、历史容错跳过坏行、
// 追加后读取字段正确、空批次/目录错误行为。
func TestFixReportAppendHistoryErrorsAndNegativeLimit(t *testing.T) {
	fixReportConfig(t)

	// 文件不存在时负数/零 limit 也不得 panic。
	if rows := ReadHistory(-1); len(rows) != 0 {
		t.Errorf("ReadHistory(-1) = %v, want empty", rows)
	}
	if rows := ReadHistory(0); len(rows) != 0 {
		t.Errorf("ReadHistory(0) = %v, want empty", rows)
	}
	if err := AppendHistory("dev", nil); err != nil {
		t.Errorf("空批次 AppendHistory 应返回 nil: %v", err)
	}
	entries := []ReportEntry{
		{Kind: "MCP", Name: "first", URL: "http://first", Connected: true, LatencyMs: 11},
		{Kind: "A2A", Name: "second", URL: "http://second", Connected: false, LatencyMs: 22},
		{Kind: "MCP", Name: "third", URL: "http://third", Connected: true, LatencyMs: 33},
	}
	if err := AppendHistory("dev", entries); err != nil {
		t.Fatalf("AppendHistory 失败: %v", err)
	}

	if rows := ReadHistory(-5); len(rows) != 0 {
		t.Errorf("ReadHistory(-5) 应返回空，实际 %d 行", len(rows))
	}
	if rows := ReadHistory(0); len(rows) != 0 {
		t.Errorf("ReadHistory(0) 应返回空，实际 %d 行", len(rows))
	}
	rows := ReadHistory(100)
	if len(rows) != 3 {
		t.Fatalf("ReadHistory(100) = %d 行, want 3", len(rows))
	}
	if rows[0].Name != "first" || rows[0].Kind != "MCP" || !rows[0].Connected || rows[0].LatencyMs != 11 || rows[0].Profile != "dev" || rows[0].URL != "http://first" || rows[0].Time == "" {
		t.Errorf("第一行字段异常: %+v", rows[0])
	}
	if rows[1].Name != "second" || rows[1].Connected || rows[1].LatencyMs != 22 {
		t.Errorf("第二行字段异常: %+v", rows[1])
	}
	limited := ReadHistory(2)
	if len(limited) != 2 || limited[0].Name != "second" || limited[1].Name != "third" {
		t.Errorf("ReadHistory(2) = %+v, want second/third", limited)
	}

	// 容错：坏行与空行被跳过，有效行保留。
	f, err := os.OpenFile(HistoryPath(), os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n{this is not json}\n   \n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := AppendHistory("dev", []ReportEntry{{Kind: "MCP", Name: "fourth", URL: "http://fourth", Connected: true}}); err != nil {
		t.Fatalf("坏行存在时追加仍应成功: %v", err)
	}
	rows = ReadHistory(100)
	if len(rows) != 4 {
		t.Fatalf("坏行应被跳过并保留 4 条有效记录，实际 %d: %+v", len(rows), rows)
	}
	names := []string{rows[0].Name, rows[1].Name, rows[2].Name, rows[3].Name}
	if strings.Join(names, ",") != "first,second,third,fourth" {
		t.Errorf("容错读取顺序/内容异常: %v", names)
	}
}

// TestFixReportAppendHistoryConcurrentNoHalfLines 回归：并发追加必须串行化，每行完整且不丢记录。
func TestFixReportAppendHistoryConcurrentNoHalfLines(t *testing.T) {
	fixReportConfig(t)
	const goroutines = 24
	const perBatch = 3
	start := make(chan struct{})
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var batch []ReportEntry
			for e := 0; e < perBatch; e++ {
				batch = append(batch, ReportEntry{
					Kind: "MCP", Name: fmt.Sprintf("g%02d-e%d", g, e),
					URL: fmt.Sprintf("http://example/%d/%d", g, e), Connected: e%2 == 0, LatencyMs: uint64(g*10 + e),
				})
			}
			errCh <- AppendHistory("dev", batch)
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Errorf("并发 AppendHistory 返回错误: %v", err)
		}
	}

	want := goroutines * perBatch
	raw, err := os.ReadFile(HistoryPath())
	if err != nil {
		t.Fatalf("读取历史文件失败: %v", err)
	}
	text := string(raw)
	if !strings.HasSuffix(text, "\n") {
		t.Errorf("历史文件应以完整换行结尾，避免半行")
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) != want {
		t.Fatalf("历史行数 = %d, want %d（可能有交错/丢行）", len(lines), want)
	}
	seen := map[string]bool{}
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			t.Errorf("第 %d 行为空行", i)
			continue
		}
		var row HistoryRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Errorf("第 %d 行不是完整 JSON: %v, line=%q", i, err, line)
			continue
		}
		if row.Profile != "dev" || row.Name == "" || row.Kind != "MCP" || row.Time == "" {
			t.Errorf("第 %d 行字段不完整: %+v", i, row)
		}
		if seen[row.Name] {
			t.Errorf("重复记录: %s", row.Name)
		}
		seen[row.Name] = true
	}
	if len(seen) != want {
		t.Errorf("唯一记录数 = %d, want %d", len(seen), want)
	}
	rows := ReadHistory(want + 10)
	if len(rows) != want {
		t.Errorf("ReadHistory 读取到 %d 行, want %d", len(rows), want)
	}
}

func TestFixReportAppendHistoryReturnsDirError(t *testing.T) {
	dir := fixReportConfig(t)
	// 让 ReportDir() 指向一个普通文件，MkdirAll 必须失败并返回 error。
	if err := os.WriteFile(filepath.Join(dir, "reports"), []byte("block"), 0644); err != nil {
		t.Fatal(err)
	}
	err := AppendHistory("dev", []ReportEntry{{Kind: "MCP", Name: "x", URL: "http://x", Connected: true}})
	if err == nil {
		t.Errorf("历史目录无法创建时 AppendHistory 应返回 error")
	}
	if err := WriteHTML(filepath.Join(dir, "reports", "r.html"), "t", nil); err == nil {
		t.Errorf("报告目录无法创建时 WriteHTML 应返回 error")
	}
}

// TestFixReportRenderHTMLVersionCurrent 回归：头尾版本号统一引用 currentVersion，不得写死旧版本。
func TestFixReportRenderHTMLVersionCurrent(t *testing.T) {
	content := RenderHTML("版本测试", []ReportEntry{{Kind: "MCP", Name: "n", URL: "http://x", Connected: true, Report: "r"}})
	token := "v" + currentVersion
	header := "A2AMCP 测试工具 " + token
	footer := "A2AMCP 协议测试工具 " + token
	if !strings.Contains(content, header) {
		t.Errorf("报告头缺少当前版本 %q", header)
	}
	if !strings.Contains(content, footer) {
		t.Errorf("报告尾缺少当前版本 %q", footer)
	}
	if strings.Count(content, token) < 2 {
		t.Errorf("头尾应至少各出现一次 %q，实际次数 %d", token, strings.Count(content, token))
	}
	for _, old := range []string{"v0.8.7", "v0.7.0"} {
		if old == token {
			continue
		}
		if strings.Contains(content, old) {
			t.Errorf("RenderHTML 仍包含硬编码旧版本号 %s", old)
		}
	}
}

// TestFixReportRenderHTMLEscapesTitleAndFields 直接验证 RenderHTML 对标题和所有条目字段的转义。
func TestFixReportRenderHTMLEscapesTitleAndFields(t *testing.T) {
	title := `<h1 onmouseover="x">T & "Q"</h1>`
	entry := ReportEntry{
		Kind: `<script>kind</script>`, Name: `"><svg onload=alert(1)>`,
		URL: `https://e/?<x>&y="z"`, Connected: true, LatencyMs: 7,
		Report: `<pre>report & "quoted" 'single'</pre>`,
	}
	content := RenderHTML(title, []ReportEntry{entry})
	for _, raw := range []string{title, entry.Kind, entry.Name, entry.Report, `<svg onload=alert(1)>`} {
		if strings.Contains(content, raw) {
			t.Errorf("RenderHTML 未转义原始内容 %q", raw)
		}
	}
	for _, want := range []string{html.EscapeString(title), html.EscapeString(entry.Name), html.EscapeString(entry.Report), "&lt;svg onload=alert(1)&gt;"} {
		if !strings.Contains(content, want) {
			t.Errorf("RenderHTML 缺少转义内容 %q", want)
		}
	}
	empty := RenderHTML("空 <报告>", nil)
	if !strings.Contains(empty, "本轮没有执行任何测试") || !strings.Contains(empty, "空 &lt;报告&gt;") {
		t.Errorf("空报告渲染异常")
	}
}
