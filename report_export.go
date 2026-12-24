package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// 报告多格式导出：CSV（Excel）、JUnit XML（CI）、JSON（自动化）。HTML 仍由 WriteHTML 生成。

func writeReportFile(path string, data []byte) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("输出路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建报告目录失败: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("写入报告失败: %w", err)
	}
	return nil
}

// WriteCSVReport 导出 UTF-8 BOM 的 CSV，字段自动转义逗号/引号/换行。
func WriteCSVReport(path string, entries []ReportEntry) error {
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"kind", "name", "url", "connected", "latency_ms", "report"}); err != nil {
		return err
	}
	for _, e := range entries {
		if err := w.Write([]string{e.Kind, e.Name, e.URL, strconv.FormatBool(e.Connected), strconv.FormatUint(e.LatencyMs, 10), e.Report}); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return writeReportFile(path, buf.Bytes())
}

type junitTestSuites struct {
	XMLName  xml.Name         `xml:"testsuites"`
	Name     string           `xml:"name,attr"`
	Tests    int              `xml:"tests,attr"`
	Failures int              `xml:"failures,attr"`
	Skipped  int              `xml:"skipped,attr,omitempty"`
	Time     string           `xml:"time,attr"`
	Suites   []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	Name      string          `xml:"name,attr"`
	Tests     int             `xml:"tests,attr"`
	Failures  int             `xml:"failures,attr"`
	Skipped   int             `xml:"skipped,attr,omitempty"`
	Time      string          `xml:"time,attr"`
	Timestamp string          `xml:"timestamp,attr"`
	Cases     []junitTestCase `xml:"testcase"`
}

type junitTestCase struct {
	ClassName string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	Time      string        `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure,omitempty"`
	Skipped   *struct{}     `xml:"skipped,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Body    string `xml:",chardata"`
}

// WriteJUnitReport 导出 JUnit XML，按 Kind 分组为 testsuite，失败项包含完整报告文本。
func WriteJUnitReport(path, title string, entries []ReportEntry) error {
	if strings.TrimSpace(title) == "" {
		title = "A2AMCP 批量测试报告"
	}
	order := []string{}
	groups := map[string][]ReportEntry{}
	total, failures, skipped := 0, 0, 0
	var totalMs uint64
	for _, e := range entries {
		kind := strings.TrimSpace(e.Kind)
		if kind == "" {
			kind = "Other"
		}
		if _, ok := groups[kind]; !ok {
			order = append(order, kind)
		}
		groups[kind] = append(groups[kind], e)
		total++
		totalMs += e.LatencyMs
		switch EntryVerdict(e) {
		case VerdictFail:
			failures++
		case VerdictUnverified:
			skipped++
		}
	}
	root := junitTestSuites{Name: title, Tests: total, Failures: failures, Skipped: skipped, Time: junitSeconds(totalMs)}
	now := time.Now().Format(time.RFC3339)
	for _, kind := range order {
		list := groups[kind]
		suite := junitTestSuite{Name: title + " / " + kind, Tests: len(list), Timestamp: now}
		var kindMs uint64
		for i, e := range list {
			kindMs += e.LatencyMs
			name := strings.TrimSpace(e.Name)
			if name == "" {
				name = fmt.Sprintf("%s #%d", kind, i+1)
			}
			tc := junitTestCase{ClassName: kind, Name: name + " (" + e.URL + ")", Time: junitSeconds(e.LatencyMs)}
			switch EntryVerdict(e) {
			case VerdictFail:
				suite.Failures++
				tc.Failure = &junitFailure{Message: junitFailureMessage(e), Type: "failure", Body: e.Report}
			case VerdictUnverified:
				suite.Skipped++
				tc.Skipped = &struct{}{}
			}
			suite.Cases = append(suite.Cases, tc)
		}
		suite.Time = junitSeconds(kindMs)
		root.Suites = append(root.Suites, suite)
	}
	data, err := xml.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	data = append([]byte(xml.Header), data...)
	return writeReportFile(path, data)
}

func junitSeconds(ms uint64) string {
	return strconv.FormatFloat(float64(ms)/1000.0, 'f', 3, 64)
}

func firstNonEmptyLine(text, fallback string) string {
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(strings.TrimLeft(line, "✅❌⚠️⚪ "))
		if s != "" {
			if rs := []rune(s); len(rs) > 200 {
				return string(rs[:200]) + "…"
			}
			return s
		}
	}
	return fallback
}

// junitFailureMessage 优先使用失败断言的具体原因，避免把报告首行“连接成功”误当失败信息。
func junitFailureMessage(e ReportEntry) string {
	for _, c := range e.Checks {
		if c.Level == CheckFail {
			return c.Message
		}
	}
	return firstNonEmptyLine(e.Report, "连接/测试失败")
}

// WriteJSONReport 导出结构化 JSON 报告（含汇总与完整条目）。
func WriteJSONReport(path, title string, entries []ReportEntry) error {
	if strings.TrimSpace(title) == "" {
		title = "A2AMCP 批量测试报告"
	}
	passed, warnings, unverified := 0, 0, 0
	for _, e := range entries {
		switch EntryVerdict(e) {
		case VerdictPass:
			passed++
		case VerdictWarn:
			warnings++
		case VerdictUnverified:
			unverified++
		}
	}
	payload := struct {
		Title       string        `json:"title"`
		GeneratedAt string        `json:"generated_at"`
		Total       int           `json:"total"`
		Passed      int           `json:"passed"`
		Warnings    int           `json:"warnings"`
		Failed      int           `json:"failed"`
		Unverified  int           `json:"unverified"`
		Entries     []ReportEntry `json:"entries"`
	}{Title: title, GeneratedAt: time.Now().Format(time.RFC3339), Total: len(entries), Passed: passed, Warnings: warnings, Failed: len(entries) - passed - warnings - unverified, Unverified: unverified, Entries: entries}
	if payload.Entries == nil {
		payload.Entries = []ReportEntry{}
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return writeReportFile(path, append(data, '\n'))
}

func DefaultReportPathForFormat(format string) string {
	seq := atomic.AddUint64(&reportPathSeq, 1)
	stamp := time.Now().Format("20060102-150405.000000000")
	ext := map[string]string{"html": ".html", "csv": ".csv", "json": ".json", "junit": ".xml"}[format]
	if ext == "" {
		ext = ".html"
	}
	return filepath.Join(ReportDir(), fmt.Sprintf("report-%s-%d%s", stamp, seq, ext))
}

// runCLIBatchExtra 支持 --cli report/all [--format html|csv|json|junit] [--out path] [--title text]。
func runCLIBatchExtra(mode string, args []string) int {
	format, outPath, title := "html", "", "A2AMCP 批量测试报告"
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--format":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--format 缺少值（html/csv/json/junit）")
				return 2
			}
			format = strings.ToLower(strings.TrimSpace(args[i+1]))
			i++
		case "--out":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--out 缺少路径")
				return 2
			}
			outPath = args[i+1]
			i++
		case "--title":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--title 缺少值")
				return 2
			}
			title = args[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "--cli %s 未知参数: %s\n", mode, args[i])
			return 2
		}
	}
	switch format {
	case "html", "csv", "json", "junit":
	default:
		fmt.Fprintf(os.Stderr, "不支持的格式 %q，仅支持 html/csv/json/junit\n", format)
		return 2
	}
	cfg, cfgErr := LoadConfig()
	if cfgErr != "" {
		fmt.Fprintln(os.Stderr, "⚠ "+cfgErr)
		return 1
	}
	entries := runAllEntries()
	if len(entries) == 0 {
		fmt.Println("配置中没有任何目标")
		fmt.Printf("配置文件: %s\n", ConfigPath())
		if len(cfg.MCPServers) == 0 && len(cfg.A2AAgents) == 0 {
			fmt.Println("提示: 配置已读取成功，但 mcp_servers / a2a_agents 均为空")
		}
		return 0
	}
	if strings.TrimSpace(outPath) == "" {
		if format == "html" {
			outPath = DefaultReportPath()
		} else {
			outPath = DefaultReportPathForFormat(format)
		}
	}
	var err error
	switch format {
	case "html":
		err = WriteHTML(outPath, title, entries)
	case "csv":
		err = WriteCSVReport(outPath, entries)
	case "json":
		err = WriteJSONReport(outPath, title, entries)
	case "junit":
		err = WriteJUnitReport(outPath, title, entries)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "报告写入失败:", err)
		return 1
	}
	pass, warn, fail, unverified := 0, 0, 0, 0
	for _, e := range entries {
		switch EntryVerdict(e) {
		case VerdictPass:
			pass++
		case VerdictWarn:
			warn++
		case VerdictUnverified:
			unverified++
		default:
			fail++
			fmt.Fprintf(os.Stderr, "❌ %s %s (%s) 未通过\n", e.Kind, e.Name, e.URL)
		}
	}
	fmt.Printf("批量完成: %d 项（通过 %d / 警告 %d / 失败 %d / 未验证 %d），报告(%s): %s\n", len(entries), pass, warn, fail, unverified, format, outPath)
	if fail > 0 || unverified > 0 {
		return 1
	}
	return 0
}
