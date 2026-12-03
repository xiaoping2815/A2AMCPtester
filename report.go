package main

import (
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ─── 数据模型 ───────────────────────────────────────────────────────────

type ReportEntry struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Connected bool   `json:"connected"`
	LatencyMs uint64 `json:"latency_ms"`
	Report    string `json:"report"`
}

func MCPReportEntry(name, url string, r *MCPResult) ReportEntry {
	return ReportEntry{
		Kind: "MCP", Name: name, URL: url,
		Connected: r.Connected, LatencyMs: r.LatencyMs, Report: r.FormatReport(),
	}
}

func A2AReportEntry(name, url string, r *A2AResult) ReportEntry {
	return ReportEntry{
		Kind: "A2A", Name: name, URL: url,
		Connected: r.Connected, LatencyMs: r.LatencyMs, Report: r.FormatReport(),
	}
}

// ─── 路径 ────────────────────────────────────────────────────────────────

func ReportDir() string {
	base := ConfigPath()
	return filepath.Join(filepath.Dir(base), "reports")
}

func DefaultReportPath() string {
	return filepath.Join(ReportDir(), fmt.Sprintf("report-%s.html", time.Now().Format("20060102-150405")))
}

func HistoryPath() string { return filepath.Join(ReportDir(), "history.jsonl") }

// ─── 历史 ────────────────────────────────────────────────────────────────

type HistoryRow struct {
	Time      string `json:"time"`
	Profile   string `json:"profile"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Connected bool   `json:"connected"`
	LatencyMs uint64 `json:"latency_ms"`
}

func AppendHistory(profile string, entries []ReportEntry) {
	if len(entries) == 0 {
		return
	}
	dir := ReportDir()
	os.MkdirAll(dir, 0755)
	f, err := os.OpenFile(HistoryPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	now := time.Now().Format("2006-01-02 15:04:05")
	for _, e := range entries {
		row := HistoryRow{
			Time: now, Profile: profile, Kind: e.Kind, Name: e.Name,
			URL: e.URL, Connected: e.Connected, LatencyMs: e.LatencyMs,
		}
		data, _ := json.Marshal(row)
		f.Write(append(data, '\n'))
	}
}

func ReadHistory(limit int) []HistoryRow {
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
	os.MkdirAll(dir, 0755)
	html := RenderHTML(title, entries)
	return os.WriteFile(path, []byte(html), 0644)
}

func esc(s string) string { return html.EscapeString(s) }

func RenderHTML(title string, entries []ReportEntry) string {
	total := len(entries)
	pass, fail := 0, 0
	for _, e := range entries {
		if e.Connected {
			pass++
		} else {
			fail++
		}
	}

	var rows strings.Builder
	for _, e := range entries {
		status := "✅"
		cls := "ok"
		if !e.Connected {
			status = "❌"
			cls = "bad"
		}
		rows.WriteString(fmt.Sprintf(`<tr><td><span class="badge %s"><span class="badge-dot"></span>%s</span></td><td><b>%s</b></td><td class="url">%s</td><td>%s</td><td class="num">%d ms</td></tr>`+"\n",
			cls, status, esc(e.Kind), esc(e.Name), esc(e.URL), e.LatencyMs))
	}
	if total == 0 {
		rows.WriteString(`<tr><td colspan="5" class="muted">本轮没有执行任何测试</td></tr>` + "\n")
	}

	var details strings.Builder
	for _, e := range entries {
		conn := "连通"
		if !e.Connected {
			conn = "未连通"
		}
		details.WriteString(fmt.Sprintf(`<section class="card"><div class="card-head"><span class="kind">%s</span><h3>%s</h3></div><p class="meta">%s <span class="sep">|</span> 耗时 %d ms <span class="sep">|</span> <span class="url">%s</span></p><pre class="report">%s</pre></section>`+"\n",
			esc(e.Kind), esc(e.Name), conn, e.LatencyMs, esc(e.URL), esc(e.Report)))
	}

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
.kpi.k-ok b{color:var(--ok)}.kpi.k-fail b{color:var(--fail)}.kpi.k-total b{color:var(--pri)}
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
<div class="sub">生成时间 %s ｜ A2AMCP 测试工具 v0.8.7</div>
<div class="cards">
<div class="kpi k-total"><b>%d</b><span>测试项</span></div>
<div class="kpi k-ok"><b>%d</b><span>成功</span></div>
<div class="kpi k-fail"><b>%d</b><span>失败</span></div>
</div>
<div class="tbl-wrap"><table><thead><tr><th>类型</th><th>名称</th><th>地址</th><th>状态</th><th style="text-align:right">耗时</th></tr></thead><tbody>
%s</tbody></table></div>
<h2>明细</h2>
%s
<footer><span>A2AMCP 协议测试工具 v0.7.0</span><span>%s</span></footer>
</body></html>`,
		esc(title),
		esc(title),
		esc(time.Now().Format("2006-01-02 15:04:05")),
		total, pass, fail,
		rows.String(), details.String(), esc(time.Now().Format("2006-01-02 15:04:05")),
	)
}
