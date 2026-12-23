package main

import (
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReportExportFormats(t *testing.T) {
	dir := t.TempDir()
	entries := []ReportEntry{
		{Kind: "MCP", Name: `demo, "quoted"`, URL: "http://127.0.0.1:1/mcp", Connected: true, LatencyMs: 12, Report: "✅ 成功\n第二行"},
		{Kind: "A2A", Name: "bad<agent>&", URL: "http://127.0.0.1:2", Connected: false, LatencyMs: 1500, Report: "❌ 连接失败\n详细原因"},
	}
	t.Run("csv quotes and bom", func(t *testing.T) {
		path := filepath.Join(dir, "r.csv")
		if err := WriteCSVReport(path, entries); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		if len(raw) < 3 || raw[0] != 0xEF || raw[1] != 0xBB || raw[2] != 0xBF {
			t.Fatal("CSV missing UTF-8 BOM")
		}
		rows, err := csv.NewReader(strings.NewReader(string(raw[3:]))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 3 || len(rows[0]) != 6 || rows[1][1] != `demo, "quoted"` || rows[1][3] != "true" || rows[2][3] != "false" || rows[2][4] != "1500" || !strings.Contains(rows[1][5], "第二行") {
			t.Fatalf("CSV content wrong: %#v", rows)
		}
	})
	t.Run("junit", func(t *testing.T) {
		path := filepath.Join(dir, "r.xml")
		if err := WriteJUnitReport(path, "My <Suite> & Report", entries); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		text := string(raw)
		if !strings.HasPrefix(text, xml.Header) || !strings.Contains(text, "<testsuites") {
			t.Fatalf("not JUnit XML: %s", text[:minInt(len(text), 80)])
		}
		var parsed struct {
			Name     string `xml:"name,attr"`
			Tests    int    `xml:"tests,attr"`
			Failures int    `xml:"failures,attr"`
			Suites   []struct {
				Name     string `xml:"name,attr"`
				Tests    int    `xml:"tests,attr"`
				Failures int    `xml:"failures,attr"`
				Cases    []struct {
					Name    string `xml:"name,attr"`
					Failure *struct {
						Message string `xml:"message,attr"`
						Body    string `xml:",chardata"`
					} `xml:"failure"`
				} `xml:"testcase"`
			} `xml:"testsuite"`
		}
		if err := xml.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("JUnit not well-formed: %v", err)
		}
		if parsed.Tests != 2 || parsed.Failures != 1 || len(parsed.Suites) != 2 {
			t.Fatalf("JUnit summary wrong: %+v", parsed)
		}
		if parsed.Suites[0].Failures != 0 || parsed.Suites[1].Failures != 1 || parsed.Suites[1].Cases[0].Failure == nil || !strings.Contains(parsed.Suites[1].Cases[0].Failure.Body, "详细原因") {
			t.Fatalf("JUnit failure detail wrong: %+v", parsed.Suites)
		}
	})
	t.Run("json", func(t *testing.T) {
		path := filepath.Join(dir, "r.json")
		if err := WriteJSONReport(path, "JSON标题", entries); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(path)
		var parsed struct {
			Title   string        `json:"title"`
			Total   int           `json:"total"`
			Passed  int           `json:"passed"`
			Failed  int           `json:"failed"`
			Entries []ReportEntry `json:"entries"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.Title != "JSON标题" || parsed.Total != 2 || parsed.Passed != 1 || parsed.Failed != 1 || len(parsed.Entries) != 2 || parsed.Entries[1].Kind != "A2A" {
			t.Fatalf("JSON report wrong: %+v", parsed)
		}
	})
}

func TestReportCLIFormatValidation(t *testing.T) {
	setupTempConfig(t, nil)
	if code := runCLIBatchExtra("report", []string{"--format", "pdf"}); code != 2 {
		t.Fatalf("unsupported format code=%d", code)
	}
	if code := runCLIBatchExtra("report", []string{"--format"}); code != 2 {
		t.Fatalf("missing format value code=%d", code)
	}
	if code := runCLIBatchExtra("report", []string{"--out"}); code != 2 {
		t.Fatalf("missing out value code=%d", code)
	}
	if code := runCLIBatchExtra("report", []string{"--bad"}); code != 2 {
		t.Fatalf("unknown flag code=%d", code)
	}
	for _, f := range []string{"html", "csv", "json", "junit"} {
		path := filepath.Join(t.TempDir(), "out."+f)
		if code := runCLIBatchExtra("report", []string{"--format", f, "--out", path}); code != 0 {
			t.Errorf("empty config format %s code=%d", f, code)
		}
	}
	if ext := filepath.Ext(DefaultReportPathForFormat("junit")); ext != ".xml" {
		t.Errorf("junit extension=%s", ext)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
