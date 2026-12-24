package main

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ─── 数据模型 ───────────────────────────────────────────────────────────

type ReportEntry struct {
	Kind      string        `json:"kind"`
	Name      string        `json:"name"`
	URL       string        `json:"url"`
	Connected bool          `json:"connected"`
	Reachable bool          `json:"reachable,omitempty"`
	LatencyMs uint64        `json:"latency_ms"`
	Report    string        `json:"report"`
	Verdict   string        `json:"verdict,omitempty"`
	Checks    []ExpectCheck `json:"checks,omitempty"`
}

// EntryVerdict 返回条目的有效判定；旧条目没有 Verdict 时按 Connected 回退为 pass/fail。
func EntryVerdict(e ReportEntry) string {
	if e.Verdict != "" {
		return e.Verdict
	}
	if e.Connected {
		return VerdictPass
	}
	return VerdictFail
}

func MCPReportEntry(name, url string, r *MCPResult) ReportEntry {
	e := ReportEntry{
		Kind: "MCP", Name: name, URL: url,
		Connected: r.Connected, Reachable: r.Connected, LatencyMs: r.LatencyMs, Report: r.FormatReport(),
		Verdict: r.Verdict, Checks: r.Checks,
	}
	if r.Verdict == VerdictFail {
		e.Connected = false
	}
	return e
}

func A2AReportEntry(name, url string, r *A2AResult) ReportEntry {
	e := ReportEntry{
		Kind: "A2A", Name: name, URL: url,
		Connected: r.Connected, Reachable: r.Connected, LatencyMs: r.LatencyMs, Report: r.FormatReport(),
		Verdict: r.Verdict, Checks: r.Checks,
	}
	if r.Verdict == VerdictFail {
		e.Connected = false
	}
	return e
}

// ─── 路径 ────────────────────────────────────────────────────────────────

func ReportDir() string {
	base := ConfigPath()
	return filepath.Join(filepath.Dir(base), "reports")
}

func DefaultReportPath() string {
	seq := atomic.AddUint64(&reportPathSeq, 1)
	stamp := time.Now().Format("20060102-150405.000000000")
	return filepath.Join(ReportDir(), fmt.Sprintf("report-%s-%d.html", stamp, seq))
}

var reportPathSeq uint64

func HistoryPath() string { return filepath.Join(ReportDir(), "history.jsonl") }

// ─── 历史 ────────────────────────────────────────────────────────────────

type HistoryRow struct {
	Time       string `json:"time"`
	Profile    string `json:"profile"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Connected  bool   `json:"connected"`
	LatencyMs  uint64 `json:"latency_ms"`
	Verdict    string `json:"verdict,omitempty"`
	Assertions int    `json:"assertions,omitempty"`
}

// historyMu 串行化进程内的历史追加/读取，保证并发追加不会交错写坏行。
var historyMu sync.Mutex

// AppendHistory 把本轮条目整批一次写入历史文件；返回写入/同步/关闭错误。
// 旧调用方忽略返回值仍可正常编译。
func AppendHistory(profile string, entries []ReportEntry) error {
	if len(entries) == 0 {
		return nil
	}
	dir := ReportDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建历史目录失败: %w", err)
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	var buf []byte
	for _, e := range entries {
		row := HistoryRow{
			Time: now, Profile: profile, Kind: e.Kind, Name: e.Name,
			URL: e.URL, Connected: e.Connected, LatencyMs: e.LatencyMs,
			Verdict: e.Verdict, Assertions: len(e.Checks),
		}
		data, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("序列化历史记录失败: %w", err)
		}
		buf = append(buf, data...)
		buf = append(buf, '\n')
	}

	historyMu.Lock()
	defer historyMu.Unlock()

	f, err := os.OpenFile(HistoryPath(), os.O_CREATE|os.O_APPEND|os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("打开历史文件失败: %w", err)
	}
	origSize := int64(0)
	if st, statErr := f.Stat(); statErr == nil {
		origSize = st.Size()
	}
	// 一次完整 Write 写入整批完整行；短写/失败时尽量回滚到写入前长度，避免留下半行。
	n, werr := f.Write(buf)
	if werr == nil && n != len(buf) {
		werr = io.ErrShortWrite
	}
	if werr != nil {
		_ = f.Truncate(origSize)
		_ = f.Sync()
		_ = f.Close()
		return fmt.Errorf("追加历史失败: %w", werr)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("同步历史文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭历史文件失败: %w", err)
	}
	return nil
}

func ReadHistory(limit int) []HistoryRow {
	if limit <= 0 {
		return nil
	}
	historyMu.Lock()
	defer historyMu.Unlock()
	data, err := os.ReadFile(HistoryPath())
	if err != nil {
		return nil
	}
	var rows []HistoryRow
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row HistoryRow
		if err := json.Unmarshal([]byte(line), &row); err == nil {
			rows = append(rows, row)
		}
	}
	if len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	return rows
}

// ─── HTML 报告 ──────────────────────────────────────────────────────────

func WriteHTML(path, title string, entries []ReportEntry) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建报告目录失败: %w", err)
	}
	content := []byte(RenderHTML(title, entries))
	tmp, err := os.CreateTemp(dir, ".report-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时报告文件失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if n, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("写入临时报告失败: %w", err)
	} else if n != len(content) {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("写入临时报告失败: %w", io.ErrShortWrite)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("同步临时报告失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("关闭临时报告失败: %w", err)
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		cleanup()
		return fmt.Errorf("设置报告权限失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("替换报告文件失败: %w", err)
	}
	return nil
}

func esc(s string) string { return html.EscapeString(s) }

func RenderHTML(title string, entries []ReportEntry) string {
	total := len(entries)
	pass, fail, warn, unverified := 0, 0, 0, 0
	for _, e := range entries {
		switch e.Verdict {
		case VerdictPass:
			pass++
		case VerdictWarn:
			warn++
		case VerdictFail:
			fail++
		case VerdictUnverified:
			unverified++
		default:
			if e.Connected {
				pass++
			} else {
				fail++
			}
		}
	}

	var rows strings.Builder
	for _, e := range entries {
		status := "✅ 通过"
		cls := "ok"
		switch {
		case e.Verdict == VerdictWarn:
			status, cls = "⚠️ 警告", "warn"
		case e.Verdict == VerdictFail:
			status, cls = "❌ 失败", "bad"
		case e.Verdict == VerdictUnverified:
			status, cls = "○ 未验证", "muted"
		case e.Verdict == "" && !e.Connected:
			status = "❌ 失败"
			cls = "bad"
		}
		assertText := "—"
		if len(e.Checks) > 0 {
			okN, warnN, failN := ExpectSummary(e.Checks)
			assertText = fmt.Sprintf("%d 条（通过 %d / 警告 %d / 失败 %d）", len(e.Checks), okN, warnN, failN)
		} else if e.Verdict == VerdictUnverified {
			assertText = "未配置期望"
		}
		rows.WriteString(fmt.Sprintf(`<tr><td><span class="badge %s"><span class="badge-dot"></span>%s</span></td><td><b>%s</b></td><td class="url">%s</td><td>%s</td><td>%s</td><td class="num">%d ms</td></tr>`+"\n",
			cls, status, esc(e.Kind), esc(e.Name), esc(e.URL), esc(assertText), e.LatencyMs))
	}
	if total == 0 {
		rows.WriteString(`<tr><td colspan="6" class="muted">本轮没有执行任何测试</td></tr>` + "\n")
	}

	var details strings.Builder
	for _, e := range entries {
		conn := "连通"
		reachable := e.Connected
		if e.Verdict != "" {
			reachable = e.Reachable
		}
		if !reachable {
			conn = "未连通"
		}
		vLabel := ""
		if e.Verdict != "" {
			vLabel = fmt.Sprintf(` <span class="sep">|</span> 期望判定 %s %s`, VerdictIcon(e.Verdict), esc(VerdictLabel(e.Verdict)))
		}
		details.WriteString(fmt.Sprintf(`<section class="card"><div class="card-head"><span class="kind">%s</span><h3>%s</h3></div><p class="meta">%s%s <span class="sep">|</span> 耗时 %d ms <span class="sep">|</span> <span class="url">%s</span></p><pre class="report">%s</pre></section>`+"\n",
			esc(e.Kind), esc(e.Name), conn, vLabel, e.LatencyMs, esc(e.URL), esc(e.Report)))
	}

	version := esc("v" + currentVersion)
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>%s</title>
<style>
:root{--bg:#f8f9fb;--surface:#fff;--border:#e2e6ed;--bl:#eef1f6;--text:#1a1f2e;--t2:#59616e;--t3:#8b95a5;--pri:#3b82f6;--pri-soft:#eff6ff;--ok:#10b981;--ok-soft:#ecfdf5;--ok-line:#a7f3d0;--fail:#ef4444;--fail-soft:#fef2f2;--fail-line:#fecaca;--muted-soft:#f3f4f6;--muted-line:#d1d5db;--radius:12px;--radius-sm:8px;--mono:"JetBrains Mono","Fira Code",ui-monospace,Consolas,monospace}
*{box-sizing:border-box;margin:0}
body{background:var(--bg);color:var(--text);font:14px/1.65 -apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;padding:28px clamp(16px,4vw,56px);max-width:1200px;margin:0 auto}
h1{font-size:24px;font-weight:700;letter-spacing:-.3px;margin:0 0 4px}
h2{font-size:16px;font-weight:700;margin:28px 0 12px;padding-bottom:8px;border-bottom:2px solid var(--bl)}
.sub{color:var(--t3);font-size:13px;margin-bottom:24px}
.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(140px,1fr));gap:12px;margin-bottom:24px}
.kpi{background:var(--surface);border:1px solid var(--border);border-radius:var(--radius);padding:16px 18px;box-shadow:0 1px 3px rgba(0,0,0,.06),0 1px 2px rgba(0,0,0,.04)}
.kpi b{display:block;font-size:28px;font-weight:700;letter-spacing:-.5px;line-height:1.2;margin-bottom:2px}
.kpi span{color:var(--t3);font-size:12px;font-weight:500;text-transform:uppercase;letter-spacing:.4px}
.kpi.k-ok b{color:var(--ok)}.kpi.k-fail b{color:var(--fail)}.kpi.k-total b{color:var(--pri)}.kpi.k-warn b{color:#d97706}.kpi.k-unverified b{color:var(--t3)}
.tbl-wrap{background:var(--surface);border:1px solid var(--border);border-radius:var(--radius);overflow:hidden;box-shadow:0 1px 3px rgba(0,0,0,.06),0 1px 2px rgba(0,0,0,.04);margin-bottom:24px;overflow-x:auto}
table{width:100%%;border-collapse:collapse}
th,td{padding:10px 14px;text-align:left;border-bottom:1px solid var(--bl);vertical-align:middle}
th{background:var(--muted-soft);color:var(--t2);font-weight:600;font-size:12px;text-transform:uppercase;letter-spacing:.5px}
tr:last-child td{border-bottom:none}
tbody tr:hover{background:var(--pri-soft)}
td{font-size:13px}
.url{color:var(--t3);font-family:var(--mono);font-size:12px;word-break:break-all}
.num{font-family:var(--mono);font-size:13px;text-align:right}
.badge{display:inline-flex;align-items:center;gap:4px;padding:2px 10px;border-radius:999px;font-size:12px;font-weight:600;line-height:1.5;white-space:nowrap}
.badge.ok{background:var(--ok-soft);color:#047857;border:1px solid var(--ok-line)}
.badge.bad{background:var(--fail-soft);color:#dc2626;border:1px solid var(--fail-line)}
.badge.muted{background:var(--muted-soft);color:var(--t3);border:1px solid var(--muted-line)}
.badge-dot{width:6px;height:6px;border-radius:50%%;flex-shrink:0}
.badge.ok .badge-dot{background:var(--ok)}.badge.bad .badge-dot{background:var(--fail)}.badge.muted .badge-dot{background:var(--t3)}
.badge.warn{background:#fffbeb;color:#b45309;border:1px solid #fde68a}.badge.warn .badge-dot{background:#f59e0b}
.card{background:var(--surface);border:1px solid var(--border);border-radius:var(--radius);padding:18px 20px;margin-bottom:14px;box-shadow:0 1px 3px rgba(0,0,0,.06),0 1px 2px rgba(0,0,0,.04)}
.card-head{display:flex;align-items:center;gap:10px;margin-bottom:4px;flex-wrap:wrap}
.card-head h3{font-size:15px;font-weight:700}
.card-head .kind{color:var(--pri);font-size:12px;font-weight:600;background:var(--pri-soft);padding:2px 8px;border-radius:6px}
.meta{color:var(--t3);font-size:12px;margin:2px 0 12px;display:flex;align-items:center;gap:8px;flex-wrap:wrap}
.meta .url{font-family:var(--mono);font-size:12px}
.meta .sep{color:var(--border)}
pre.report{background:#fafbfc;border:1px solid var(--bl);border-radius:var(--radius-sm);padding:14px 16px;white-space:pre-wrap;word-break:break-word;font:12.5px/1.7 var(--mono);color:#374151;margin:0 0 14px;max-height:400px;overflow-y:auto}
.muted{color:var(--t3)}
footer{color:var(--t3);font-size:12px;margin-top:28px;padding-top:16px;border-top:1px solid var(--bl);display:flex;justify-content:space-between;align-items:center}
@media print{body{padding:16px}.kpi,.card,.tbl-wrap{box-shadow:none;border:1px solid #ddd}pre.report{max-height:none}}
</style></head><body>
<h1>%s</h1>
<div class="sub">生成时间 %s ｜ A2AMCP 测试工具 %s</div>
<div class="cards">
<div class="kpi k-total"><b>%d</b><span>测试项</span></div>
<div class="kpi k-ok"><b>%d</b><span>通过</span></div>
<div class="kpi k-warn"><b>%d</b><span>警告</span></div>
<div class="kpi k-fail"><b>%d</b><span>失败</span></div>
<div class="kpi k-unverified"><b>%d</b><span>未验证</span></div>
</div>
<div class="tbl-wrap"><table><thead><tr><th>类型</th><th>名称</th><th>地址</th><th>状态</th><th>断言</th><th style="text-align:right">耗时</th></tr></thead><tbody>
%s</tbody></table></div>
<h2>明细</h2>
%s
<footer><span>A2AMCP 协议测试工具 %s</span><span>%s</span></footer>
</body></html>`,
		esc(title),
		esc(title),
		esc(time.Now().Format("2006-01-02 15:04:05")),
		version,
		total, pass, warn, fail, unverified,
		rows.String(), details.String(), version, esc(time.Now().Format("2006-01-02 15:04:05")),
	)
}
