package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

type fixZipEntry struct {
	Name  string
	Body  string
	Store bool
}

func buildZipEntries(t *testing.T, entries []fixZipEntry) string {
	t.Helper()
	zipPath := filepath.Join(t.TempDir(), "connector.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		method := uint16(zip.Deflate)
		if e.Store {
			method = zip.Store
		}
		hdr := &zip.FileHeader{Name: e.Name, Method: method}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip entry %q: %v", e.Name, err)
		}
		if _, err := w.Write([]byte(e.Body)); err != nil {
			t.Fatalf("write zip entry %q: %v", e.Name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return zipPath
}

func packageEntries(pkg map[string]string) []fixZipEntry {
	names := make([]string, 0, len(pkg))
	for k := range pkg {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]fixZipEntry, 0, len(names))
	for _, k := range names {
		out = append(out, fixZipEntry{Name: k, Body: pkg[k]})
	}
	return out
}

func storePackageEntries(pkg map[string]string) []fixZipEntry {
	out := packageEntries(pkg)
	for i := range out {
		out[i].Store = true
	}
	return out
}

func mutateJSONMap(t *testing.T, raw string, fn func(map[string]interface{})) string {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal fixture JSON: %v", err)
	}
	fn(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal fixture JSON: %v", err)
	}
	return string(out)
}

func hasErrorRule(rep *ConnectorReport, rule string) bool {
	for _, is := range rep.Issues {
		if is.Level == LevelError && is.Rule == rule {
			return true
		}
	}
	return false
}

func countRule(rep *ConnectorReport, rule string) int {
	n := 0
	for _, is := range rep.Issues {
		if is.Rule == rule {
			n++
		}
	}
	return n
}

func hasErrorForField(rep *ConnectorReport, field string) bool {
	for _, is := range rep.Issues {
		if is.Level == LevelError && is.Field == field {
			return true
		}
	}
	return false
}

func dumpIssues(t *testing.T, rep *ConnectorReport) {
	t.Helper()
	for _, is := range rep.Issues {
		t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
	}
}

func requireErrorRule(t *testing.T, rep *ConnectorReport, rule string) {
	t.Helper()
	if rep.OK || rep.Score >= 100 {
		dumpIssues(t, rep)
		t.Errorf("应判定失败且 Score<100，实际 OK=%v Score=%d", rep.OK, rep.Score)
	}
	if !hasErrorRule(rep, rule) {
		dumpIssues(t, rep)
		t.Errorf("应检出阻断性规则 %s", rule)
	}
}

func validCLIPackage() map[string]string {
	return map[string]string{
		"connector-meta.json": `{
  "name":"腾讯会议","name_zh":"腾讯会议","name_en":"Tencent Meeting",
  "description":"通过自然语言管理腾讯会议：创建会议、查看日程、邀请参会人、取消会议。",
  "description_zh":"通过自然语言管理腾讯会议：创建会议、查看日程、邀请参会人、取消会议。",
  "description_en":"Manage Tencent Meeting: create meetings, view schedules, invite attendees.",
  "source":"tmeet","type":"cli","version":"1.0.0",
  "examples_zh":["帮我创建明天下午 3 点的项目评审会议","查看我今天的会议安排"],
  "examples_en":["Create a project review meeting for 3 PM tomorrow","Show my schedule today"]
}`,
		"cli.json": `{
  "init":{"darwin":"npm install -g tmeet","linux":"npm install -g tmeet","win32":"npm install -g tmeet"},
  "auth":{"darwin":"tmeet auth login","linux":"tmeet auth login","win32":"tmeet.cmd auth login"},
  "unAuth":{"darwin":"tmeet auth logout","linux":"tmeet auth logout","win32":"tmeet.cmd auth logout"},
  "status":{"darwin":"tmeet auth status","linux":"tmeet auth status","win32":"tmeet.cmd auth status"},
  "statusMatch":"Logged in as",
  "authUrlDomain":"meeting.tencent.com"
}`,
		"icon.svg": validIconSVG,
		"skills/tmeet-skill/SKILL.md": `---
name: tmeet-skill
description: 腾讯会议操作技能 - 通过 tmeet CLI 创建、查询、管理会议
---

# 腾讯会议 Skill

所有操作通过 tmeet 命令行工具执行。

## 可用命令

# 查看即将开始的会议列表
tmeet meeting list

# 创建会议（duration 单位为分钟）
tmeet meeting create --subject "周报评审" --start "2026-04-11 15:00" --duration 60

# 取消会议
tmeet meeting cancel --meeting-id <meeting_id>

## 使用说明

- tmeet CLI 已通过连接器安装和认证
- 所有命令通过 Bash 工具执行
`,
	}
}

// ─── A. JSON null / 非对象 / 坏 JSON ──────────────────────────────────────

func TestFixJSONNullAndNonObjectRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"null", "null"}, {"array", "[]"}, {"number", "123"}, {"string", `"x"`}, {"broken", "{"},
	} {
		t.Run("meta-"+tc.name, func(t *testing.T) {
			pkg := validMCPPackage()
			pkg["connector-meta.json"] = tc.value
			rep := ValidateConnectorZip(buildZip(t, pkg))
			requireErrorRule(t, rep, "STRUCT-02")
			if hasRule(rep, "STRUCT-01") {
				dumpIssues(t, rep)
				t.Error("meta 文件存在但非法/为 null 时不应误报缺少文件 STRUCT-01")
			}
			if n := countRule(rep, "STRUCT-02"); n != 1 {
				t.Errorf("坏 JSON 应只报一条 STRUCT-02，实际 %d", n)
			}
		})
	}

	for _, tc := range []struct {
		name string
		file string
		base func() map[string]string
	}{
		{"mcp-null", "mcp.json", validMCPPackage},
		{"cli-null", "cli.json", validCLIPackage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := tc.base()
			pkg[tc.file] = "null"
			rep := ValidateConnectorZip(buildZip(t, pkg))
			requireErrorRule(t, rep, "STRUCT-02")
			if hasRule(rep, "STRUCT-01") {
				dumpIssues(t, rep)
				t.Errorf("%s 存在但为 null 时不应误报缺少", tc.file)
			}
		})
	}

	t.Run("mcp-array", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = "[]"
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "STRUCT-02")
		if hasRule(rep, "STRUCT-01") {
			t.Error("数组不是对象，但文件存在，不应报缺少")
		}
	})

	t.Run("token-schema-null", func(t *testing.T) {
		pkg := validTokenPackage(t)
		pkg["token-schema.json"] = "null"
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "STRUCT-02")
		if hasRule(rep, "TOK-07") {
			dumpIssues(t, rep)
			t.Error("token-schema 为 null 应报 STRUCT-02，不应继续误报占位符/缺少")
		}
	})
}

// ─── B. 重复条目 / Windows 反斜杠 ─────────────────────────────────────────

func TestFixDuplicateZipEntriesRejected(t *testing.T) {
	t.Run("exact-duplicate", func(t *testing.T) {
		entries := packageEntries(validMCPPackage())
		entries = append(entries, fixZipEntry{Name: "mcp.json", Body: `{"mcpServers":{}}`})
		rep := ValidateConnectorZip(buildZipEntries(t, entries))
		requireErrorRule(t, rep, "STRUCT-08")
	})
	t.Run("backslash-duplicate", func(t *testing.T) {
		entries := packageEntries(validMCPPackage())
		entries = append(entries, fixZipEntry{Name: `skills\taskflow-skill\SKILL.md`, Body: "duplicate"})
		rep := ValidateConnectorZip(buildZipEntries(t, entries))
		requireErrorRule(t, rep, "STRUCT-08")
	})
	t.Run("casefold-duplicate", func(t *testing.T) {
		entries := packageEntries(validMCPPackage())
		entries = append(entries, fixZipEntry{Name: "MCP.json", Body: `{"mcpServers":{}}`})
		rep := ValidateConnectorZip(buildZipEntries(t, entries))
		requireErrorRule(t, rep, "STRUCT-08")
	})
}

func TestFixWindowsBackslashPathsAccepted(t *testing.T) {
	pkg := map[string]string{}
	for k, v := range validMCPPackage() {
		pkg[strings.ReplaceAll(k, "/", `\`)] = v
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !rep.OK {
		dumpIssues(t, rep)
		t.Fatal("普通反斜杠分隔的 Windows 路径应被规范化后接受")
	}
}

// ─── C. zip 预算 / 压缩比 / 条目数 ────────────────────────────────────────

func TestFixZipBombBudgets(t *testing.T) {
	t.Run("single-file-over-8MiB", func(t *testing.T) {
		entries := packageEntries(validMCPPackage())
		entries = append(entries, fixZipEntry{Name: "big.txt", Body: strings.Repeat("A", maxConnectorFileBytes+1)})
		rep := ValidateConnectorZip(buildZipEntries(t, entries))
		requireErrorRule(t, rep, "ZIP-03")
	})
	t.Run("compression-ratio", func(t *testing.T) {
		entries := []fixZipEntry{
			{Name: "bomb.txt", Body: strings.Repeat("A", 2<<20)},
		}
		rep := ValidateConnectorZip(buildZipEntries(t, entries))
		requireErrorRule(t, rep, "ZIP-03")
	})
	t.Run("too-many-entries", func(t *testing.T) {
		entries := make([]fixZipEntry, 0, maxConnectorEntries+1)
		for i := 0; i < maxConnectorEntries+1; i++ {
			entries = append(entries, fixZipEntry{Name: fmt.Sprintf("f%05d.txt", i)})
		}
		rep := ValidateConnectorZip(buildZipEntries(t, entries))
		requireErrorRule(t, rep, "ZIP-03")
	})
}

// ─── D. 路径穿越 / 绝对路径 / 盘符 / UNC / NUL / 空路径 ───────────────────

func TestFixUnsafeZipPathsRejected(t *testing.T) {
	badNames := []string{
		"../evil.txt",
		`..\evil.txt`,
		"a/../../evil.txt",
		`a\..\evil.txt`,
		`a\..\..\evil.txt`,
		"/abs.txt",
		`\abs.txt`,
		"//server/share/evil.txt",
		`\\server\share\evil.txt`,
		`C:\evil.txt`,
		"C:/evil.txt",
		"c:evil.txt",
		"nul\x00byte.txt",
		"",
		"./dot.txt",
		"a/./b.txt",
		"a//b.txt",
		"a/..",
		`a\..`,
		"CON",
		"dir/NUL.txt",
		"trailing./file.txt",
		"space /file.txt",
	}
	for i, bad := range badNames {
		bad := bad
		t.Run(fmt.Sprintf("%02d-%q", i, bad), func(t *testing.T) {
			entries := packageEntries(validMCPPackage())
			entries = append(entries, fixZipEntry{Name: bad, Body: "evil"})
			rep := ValidateConnectorZip(buildZipEntries(t, entries))
			requireErrorRule(t, rep, "STRUCT-08")
		})
	}
}

// ─── E. TA 根目录必须等于 source ─────────────────────────────────────────

func TestFixTARootlessFilesRejected(t *testing.T) {
	pkg := map[string]string{}
	for k, v := range validTAPackage() {
		pkg[strings.TrimPrefix(k, "taskflow/")] = v
	}
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	requireErrorRule(t, rep, "STRUCT-07")
}

// ─── F. 字段类型校验 ──────────────────────────────────────────────────────

func TestFixMetaTypeValidation(t *testing.T) {
	for _, tc := range []struct {
		field string
		val   interface{}
	}{
		{"type", 123},
		{"auth_mode", true},
		{"version", []interface{}{"1.0.0"}},
		{"name", 123},
		{"source", []interface{}{}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			pkg := validMCPPackage()
			pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
				m[tc.field] = tc.val
			})
			rep := ValidateConnectorZip(buildZip(t, pkg))
			requireErrorRule(t, rep, "META-01")
		})
	}
}

func TestFixMCPTypeValidation(t *testing.T) {
	cases := []struct {
		name string
		rule string
		fn   func(map[string]interface{})
	}{
		{"runtime-string", "MCP-03", func(c map[string]interface{}) { c["runtime"] = "node" }},
		{"runtime-type-number", "MCP-03", func(c map[string]interface{}) { c["runtime"] = map[string]interface{}{"type": 123} }},
		{"runtime-type-bad", "MCP-03", func(c map[string]interface{}) { c["runtime"] = map[string]interface{}{"type": "ruby"} }},
		{"env-string", "MCP-03", func(c map[string]interface{}) { c["env"] = "X=1" }},
		{"env-value-number", "MCP-03", func(c map[string]interface{}) { c["env"] = map[string]interface{}{"X": 123} }},
		{"headers-array", "MCP-03", func(c map[string]interface{}) { c["headers"] = []interface{}{} }},
		{"headers-value-number", "MCP-03", func(c map[string]interface{}) { c["headers"] = map[string]interface{}{"X-Test": 123} }},
		{"args-string", "MCP-03", func(c map[string]interface{}) { c["args"] = "bad" }},
		{"args-element-number", "MCP-03", func(c map[string]interface{}) { c["args"] = []interface{}{"ok", 5} }},
		{"disabledTools-string", "MCP-03", func(c map[string]interface{}) { c["disabledTools"] = "x" }},
		{"disabledTools-element-number", "MCP-03", func(c map[string]interface{}) { c["disabledTools"] = []interface{}{"ok", 2} }},
		{"cwd-number", "MCP-03", func(c map[string]interface{}) { c["cwd"] = 5 }},
		{"timeout-string", "MCP-10", func(c map[string]interface{}) { c["timeout"] = "30000" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := validMCPPackage()
			pkg["mcp.json"] = mutateJSONMap(t, pkg["mcp.json"], func(m map[string]interface{}) {
				servers := m["mcpServers"].(map[string]interface{})
				cfg := servers["taskflow"].(map[string]interface{})
				tc.fn(cfg)
			})
			rep := ValidateConnectorZip(buildZip(t, pkg))
			requireErrorRule(t, rep, tc.rule)
		})
	}

	t.Run("mcpServers-array", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = `{"mcpServers":[]}`
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "MCP-01")
	})
	t.Run("mcpServers-null", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = `{"mcpServers":null}`
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "MCP-01")
	})
}

func TestFixCLITypeValidation(t *testing.T) {
	validCmd := func() map[string]interface{} {
		return map[string]interface{}{"darwin": "x", "linux": "x", "win32": "x"}
	}
	cases := []struct {
		name string
		rule string
		fn   func(map[string]interface{})
	}{
		{"runtime-string", "CLI-10", func(m map[string]interface{}) { m["runtime"] = "node" }},
		{"runtime-type-number", "CLI-10", func(m map[string]interface{}) {
			m["runtime"] = map[string]interface{}{"type": 123}
		}},
		{"runtime-type-bad", "CLI-10", func(m map[string]interface{}) {
			m["runtime"] = map[string]interface{}{"type": "ruby"}
		}},
		{"env-array", "CLI-11", func(m map[string]interface{}) { m["env"] = []interface{}{} }},
		{"env-value-number", "CLI-11", func(m map[string]interface{}) {
			m["env"] = map[string]interface{}{"A": 1}
		}},
		{"authDeviceFlow-string", "CLI-09", func(m map[string]interface{}) { m["authDeviceFlow"] = "x" }},
		{"authDeviceFlow-uri-number", "CLI-09", func(m map[string]interface{}) {
			m["authDeviceFlow"] = map[string]interface{}{"uriPattern": 123}
		}},
		{"authDeviceFlow-code-number", "CLI-09", func(m map[string]interface{}) {
			m["authDeviceFlow"] = map[string]interface{}{"uriPattern": "x", "codePattern": 5}
		}},
		{"versionCheck-array", "CLI-12", func(m map[string]interface{}) { m["versionCheck"] = []interface{}{} }},
		{"versionCheck-command-array", "CLI-12", func(m map[string]interface{}) {
			m["versionCheck"] = map[string]interface{}{"command": []interface{}{}, "minVersion": "1"}
		}},
		{"versionCheck-minVersion-number", "CLI-12", func(m map[string]interface{}) {
			m["versionCheck"] = map[string]interface{}{"command": validCmd(), "minVersion": 5}
		}},
		{"versionCheck-versionPattern-number", "CLI-12", func(m map[string]interface{}) {
			m["versionCheck"] = map[string]interface{}{
				"command": validCmd(), "minVersion": "1", "versionPattern": 5,
			}
		}},
		{"statusMatch-number", "CLI-07", func(m map[string]interface{}) { m["statusMatch"] = 123 }},
		{"statusMatchJson-string", "CLI-06", func(m map[string]interface{}) { m["statusMatchJson"] = "x" }},
		{"authQrModal-string", "CLI-08", func(m map[string]interface{}) { m["authQrModal"] = "yes" }},
		{"auth-string", "CLI-05", func(m map[string]interface{}) { m["auth"] = "x" }},
		{"auth-null", "CLI-05", func(m map[string]interface{}) { m["auth"] = nil }},
		{"authSuppressBrowser-string", "CLI-15", func(m map[string]interface{}) { m["authSuppressBrowser"] = "yes" }},
		{"authWaitForExit-number", "CLI-15", func(m map[string]interface{}) { m["authWaitForExit"] = 1 }},
		{"authUrlDomain-number", "CLI-13", func(m map[string]interface{}) { m["authUrlDomain"] = 123 }},
		{"npmRegistry-number", "CLI-14", func(m map[string]interface{}) { m["npmRegistry"] = 123 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := validCLIPackage()
			pkg["cli.json"] = mutateJSONMap(t, pkg["cli.json"], tc.fn)
			rep := ValidateConnectorZip(buildZip(t, pkg))
			requireErrorRule(t, rep, tc.rule)
		})
	}

	t.Run("qrModal-deviceFlow-conflict", func(t *testing.T) {
		pkg := validCLIPackage()
		pkg["cli.json"] = mutateJSONMap(t, pkg["cli.json"], func(m map[string]interface{}) {
			m["authQrModal"] = true
			m["authDeviceFlow"] = map[string]interface{}{"uriPattern": "x"}
		})
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "CLI-08")
	})
}

func validOAuth2MCPPackage(t *testing.T) map[string]string {
	t.Helper()
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
		m["server_auth"] = map[string]interface{}{
			"auth_type": "oauth2_code",
			"data": map[string]interface{}{
				"oauth2": map[string]interface{}{
					"client_id":     "demo-client",
					"client_secret": "demo-secret",
					"auth_url":      "https://auth.taskflow.io/authorize",
					"token_url":     "https://auth.taskflow.io/token",
				},
				"provider_config": map[string]interface{}{
					"auth_type":           "oauth2",
					"authorize_url":       "https://auth.taskflow.io/authorize",
					"token_endpoint":      "https://auth.taskflow.io/token",
					"token_auth_method":   "body",
					"refresh_auth_method": "body",
				},
			},
		}
	})
	return pkg
}

func TestFixServerAuthTypesAndHTTPS(t *testing.T) {
	base := validOAuth2MCPPackage(t)
	if rep := ValidateConnectorZip(buildZip(t, base)); !rep.OK {
		dumpIssues(t, rep)
		t.Fatal("基准 oauth2_code 包应通过")
	}

	mutateOAuth2 := func(t *testing.T, fn func(sa map[string]interface{})) map[string]string {
		t.Helper()
		pkg := validOAuth2MCPPackage(t)
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			sa := m["server_auth"].(map[string]interface{})
			fn(sa)
		})
		return pkg
	}
	t.Run("server_auth-string", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			m["server_auth"] = "bad"
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-01")
	})
	t.Run("auth_type-number", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) { sa["auth_type"] = 123 })
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-02")
	})
	t.Run("data-array", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) { sa["data"] = []interface{}{} })
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-03")
	})
	t.Run("oauth2-client_id-number", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			o2 := sa["data"].(map[string]interface{})["oauth2"].(map[string]interface{})
			o2["client_id"] = 123
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-09")
	})
	t.Run("oauth2-auth_url-number", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			o2 := sa["data"].(map[string]interface{})["oauth2"].(map[string]interface{})
			o2["auth_url"] = 123
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-09")
	})
	t.Run("provider_config-array", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			sa["data"].(map[string]interface{})["provider_config"] = []interface{}{}
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-11")
	})
	t.Run("provider-authorize_url-number", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			pc := sa["data"].(map[string]interface{})["provider_config"].(map[string]interface{})
			pc["authorize_url"] = 123
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-11")
	})
	t.Run("provider-token_auth_method-number", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			pc := sa["data"].(map[string]interface{})["provider_config"].(map[string]interface{})
			pc["token_auth_method"] = 123
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-12")
	})
	t.Run("provider-refresh_auth_method-number", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			pc := sa["data"].(map[string]interface{})["provider_config"].(map[string]interface{})
			pc["refresh_auth_method"] = 123
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-12")
	})
	t.Run("oauth2-token_url-uppercase-http", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			o2 := sa["data"].(map[string]interface{})["oauth2"].(map[string]interface{})
			o2["token_url"] = "HTTP://auth.taskflow.io/token"
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-10")
	})
	t.Run("provider-token_endpoint-uppercase-http", func(t *testing.T) {
		pkg := mutateOAuth2(t, func(sa map[string]interface{}) {
			pc := sa["data"].(map[string]interface{})["provider_config"].(map[string]interface{})
			pc["token_endpoint"] = "HTTP://auth.taskflow.io/token"
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-10")
	})
	t.Run("mcp_oauth-server_url-uppercase-http", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			mo := m["server_auth"].(map[string]interface{})["data"].(map[string]interface{})["mcp_oauth"].(map[string]interface{})
			mo["server_url"] = "HTTP://mcp.taskflow.io/mcp"
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-06")
	})
	t.Run("mcp_oauth-server_url-number", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			mo := m["server_auth"].(map[string]interface{})["data"].(map[string]interface{})["mcp_oauth"].(map[string]interface{})
			mo["server_url"] = 123
		})
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "SA-05")
	})

	t.Run("mcp-url-uppercase-http", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = strings.Replace(pkg["mcp.json"], "https://mcp.taskflow.io/mcp", "HTTP://mcp.taskflow.io/mcp", 1)
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "MCP-08")
	})
	t.Run("mcp-url-uppercase-https-accepted", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = strings.Replace(pkg["mcp.json"], "https://mcp.taskflow.io/mcp", "HTTPS://mcp.taskflow.io/mcp", 1)
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("大写 HTTPS:// 应视为安全协议")
		}
	})
	t.Run("cli-authUrlDomain-uppercase-http-warns", func(t *testing.T) {
		pkg := validCLIPackage()
		pkg["cli.json"] = mutateJSONMap(t, pkg["cli.json"], func(m map[string]interface{}) {
			m["authUrlDomain"] = "HTTP://meeting.tencent.com"
		})
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !hasRule(rep, "CLI-13") {
			dumpIssues(t, rep)
			t.Error("大写 HTTP:// 的 authUrlDomain 应触发 CLI-13 提示")
		}
	})
}

// ─── G/H. 特性登记、版本区间与竞态隔离 ───────────────────────────────────

func TestFixFeatureVersionRegistration(t *testing.T) {
	t.Run("mcp.runtime-strict", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = `{"mcpServers":{"taskflow":{"type":"stdio","command":"npx","runtime":{"type":"node"}}}}`
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "VER-03")
	})
	t.Run("mcp.runtime-with-5.0.0-passes", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = `{"mcpServers":{"taskflow":{"type":"stdio","command":"npx","runtime":{"type":"node"}}}}`
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			m["minWorkbuddyVersion"] = "5.0.0"
		})
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("声明 5.0.0 且仅使用 mcp.runtime 的包应通过")
		}
	})
	t.Run("cli.authSuppressBrowser-strict", func(t *testing.T) {
		pkg := validCLIPackage()
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			m["minWorkbuddyVersion"] = "4.22.0"
		})
		pkg["cli.json"] = mutateJSONMap(t, pkg["cli.json"], func(m map[string]interface{}) {
			m["authSuppressBrowser"] = true
		})
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "VER-03")
	})
	t.Run("cli.authQrModal-info", func(t *testing.T) {
		pkg := validCLIPackage()
		pkg["cli.json"] = mutateJSONMap(t, pkg["cli.json"], func(m map[string]interface{}) {
			m["authQrModal"] = true
		})
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("仅使用提示级版本特性时不应阻断")
		}
		if !hasRule(rep, "VER-05") {
			dumpIssues(t, rep)
			t.Error("未声明 min 但使用了 authQrModal，应登记特性并给出 VER-05 提示")
		}
	})
	t.Run("cli.python-strict", func(t *testing.T) {
		pkg := validCLIPackage()
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			m["minWorkbuddyVersion"] = "4.24.0"
		})
		pkg["cli.json"] = mutateJSONMap(t, pkg["cli.json"], func(m map[string]interface{}) {
			m["runtime"] = map[string]interface{}{"type": "python"}
		})
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "VER-03")
	})
}

func TestFixVersionFeaturesConcurrentIsolation(t *testing.T) {
	cleanPkg := validMCPPackage()
	cleanZip := buildZip(t, cleanPkg)
	if rep := ValidateConnectorZip(cleanZip); !rep.OK {
		dumpIssues(t, rep)
		t.Fatal("clean 基准包应通过")
	}

	strictPkg := validCLIPackage()
	strictPkg["connector-meta.json"] = mutateJSONMap(t, strictPkg["connector-meta.json"], func(m map[string]interface{}) {
		m["minWorkbuddyVersion"] = "4.24.0"
	})
	strictPkg["cli.json"] = mutateJSONMap(t, strictPkg["cli.json"], func(m map[string]interface{}) {
		m["runtime"] = map[string]interface{}{"type": "python"}
	})
	strictZip := buildZip(t, strictPkg)
	if rep := ValidateConnectorZip(strictZip); !hasRule(rep, "VER-03") {
		dumpIssues(t, rep)
		t.Fatal("strict 基准包应稳定报 VER-03")
	}

	var wg sync.WaitGroup
	errCh := make(chan string, 64)
	for g := 0; g < 8; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if g%2 == 0 {
					rep := ValidateConnectorZip(cleanZip)
					if !rep.OK || hasRule(rep, "VER-03") {
						select {
						case errCh <- fmt.Sprintf("clean 被并发污染: OK=%v issues=%+v", rep.OK, rep.Issues):
						default:
						}
						return
					}
				} else {
					rep := ValidateConnectorZip(strictZip)
					if rep.OK || !hasRule(rep, "VER-03") {
						select {
						case errCh <- fmt.Sprintf("strict 结果异常: OK=%v issues=%+v", rep.OK, rep.Issues):
						default:
						}
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Error(msg)
	}
}

func TestFixVersionMaxAndOverflow(t *testing.T) {
	setTAMeta := func(t *testing.T, field string, val interface{}) map[string]string {
		t.Helper()
		pkg := validTAPackage()
		pkg["taskflow/connector-meta.json"] = mutateJSONMap(t, pkg["taskflow/connector-meta.json"], func(m map[string]interface{}) {
			m[field] = val
		})
		return pkg
	}

	t.Run("TA-max-less-than-min", func(t *testing.T) {
		pkg := setTAMeta(t, "maxTeleagentVersion", "2.0.0")
		requireErrorRule(t, ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA), "VER-04")
	})
	t.Run("TA-max-nonstring", func(t *testing.T) {
		pkg := setTAMeta(t, "maxTeleagentVersion", 123)
		requireErrorRule(t, ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA), "VER-01")
	})
	t.Run("TA-max-garbage", func(t *testing.T) {
		pkg := setTAMeta(t, "maxTeleagentVersion", "not-a-version")
		requireErrorRule(t, ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA), "VER-01")
	})
	t.Run("TA-max-overflow", func(t *testing.T) {
		pkg := setTAMeta(t, "maxTeleagentVersion", "999999999999999999999999999999.0.0")
		requireErrorRule(t, ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA), "VER-01")
	})
	t.Run("TA-min-overflow", func(t *testing.T) {
		pkg := setTAMeta(t, "minTeleagentVersion", "18446744073709551616.0.0")
		requireErrorRule(t, ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA), "VER-01")
	})
	t.Run("TA-max-valid", func(t *testing.T) {
		pkg := setTAMeta(t, "maxTeleagentVersion", "4.0.0")
		rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
		if !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("TA max >= min 且格式合法应通过")
		}
	})

	wbNoStrict := func(t *testing.T, min, max interface{}, includeMax bool) map[string]string {
		t.Helper()
		pkg := validMCPPackage()
		pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
			delete(m, "auth_mode")
			delete(m, "server_auth")
			if min != nil {
				m["minWorkbuddyVersion"] = min
			}
			if includeMax {
				m["maxWorkbuddyVersion"] = max
			}
		})
		return pkg
	}
	t.Run("WB-no-strict-max-less-than-min", func(t *testing.T) {
		pkg := wbNoStrict(t, "4.24.0", "4.20.0", true)
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "VER-04")
	})
	t.Run("WB-no-strict-max-garbage", func(t *testing.T) {
		pkg := wbNoStrict(t, "4.24.0", "garbage", true)
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "VER-01")
	})
	t.Run("WB-no-strict-max-nonstring", func(t *testing.T) {
		pkg := wbNoStrict(t, "4.24.0", 123, true)
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "VER-01")
	})
	t.Run("WB-no-strict-max-valid", func(t *testing.T) {
		pkg := wbNoStrict(t, "4.24.0", "5.0.0", true)
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("WB 无 strict 特性且 max >= min 应通过")
		}
	})
	if _, err := parseSemver("18446744073709551616.0.0"); err == nil {
		t.Error("超出 uint64 的版本段必须解析失败")
	}
}

// ─── K. token 敏感字段多语言 ──────────────────────────────────────────────

func validTokenPackage(t *testing.T) map[string]string {
	t.Helper()
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
		m["auth_mode"] = "token"
		delete(m, "server_auth")
	})
	pkg["mcp.json"] = `{
  "mcpServers": {
    "taskflow": {
      "type": "streamableHttp",
      "url": "https://mcp.taskflow.io/mcp",
      "headers": {"Authorization": "Bearer ${ACCESS_TOKEN}"}
    }
  }
}`
	pkg["token-schema.json"] = `{
  "title": "配置",
  "description": "说明",
  "fields": [
    {"key":"ACCESS_TOKEN","label":"Access Token","type":"password","required":true}
  ]
}`
	return pkg
}

func TestFixTokenSensitiveLocalized(t *testing.T) {
	isTokenPkg := validTokenPackage(t)
	if rep := ValidateConnectorZip(buildZip(t, isTokenPkg)); !rep.OK {
		dumpIssues(t, rep)
		t.Fatal("基准 token 包应通过")
	}

	cases := []struct {
		name   string
		key    string
		field  map[string]interface{}
		want   string
		isRule bool
	}{
		{
			name: "label_cn-访问令牌", key: "TAPD_ACCESS",
			field: map[string]interface{}{
				"key": "TAPD_ACCESS", "label": "Access Code", "label_cn": "访问令牌", "type": "text", "required": true,
			},
			want: "TOK-06", isRule: true,
		},
		{
			name: "label_zh-访问码", key: "NEUTRAL_FIELD",
			field: map[string]interface{}{
				"key": "NEUTRAL_FIELD", "label": "Field", "label_zh": "访问码", "type": "text", "required": true,
			},
			want: "TOK-06", isRule: true,
		},
		{
			name: "label-credential", key: "NEUTRAL_FIELD",
			field: map[string]interface{}{
				"key": "NEUTRAL_FIELD", "label": "API Credential", "type": "text", "required": true,
			},
			want: "TOK-06", isRule: true,
		},
		{
			name: "label_cn-密码", key: "NEUTRAL_FIELD",
			field: map[string]interface{}{
				"key": "NEUTRAL_FIELD", "label": "Pin", "label_cn": "登录密码", "type": "text", "required": true,
			},
			want: "TOK-06", isRule: true,
		},
		{
			name: "label_cn-type-error", key: "NEUTRAL_FIELD",
			field: map[string]interface{}{
				"key": "NEUTRAL_FIELD", "label": "Field", "label_cn": 123, "type": "text", "required": true,
			},
			want: "TOK-03", isRule: true,
		},
		{
			name: "non-sensitive-text-ok", key: "WORKSPACE_ID",
			field: map[string]interface{}{
				"key": "WORKSPACE_ID", "label": "Workspace ID", "label_cn": "项目 ID", "type": "text", "required": true,
			},
			want: "TOK-06", isRule: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := validMCPPackage()
			pkg["connector-meta.json"] = mutateJSONMap(t, pkg["connector-meta.json"], func(m map[string]interface{}) {
				m["auth_mode"] = "token"
				delete(m, "server_auth")
			})
			pkg["mcp.json"] = fmt.Sprintf(`{"mcpServers":{"taskflow":{"type":"streamableHttp","url":"https://mcp.taskflow.io/mcp","headers":{"Authorization":"Bearer ${%s}"}}}}`, tc.key)
			schema, _ := json.Marshal(map[string]interface{}{
				"title": "配置", "description": "说明",
				"fields": []interface{}{tc.field},
			})
			pkg["token-schema.json"] = string(schema)
			rep := ValidateConnectorZip(buildZip(t, pkg))
			if tc.isRule {
				requireErrorRule(t, rep, tc.want)
			} else {
				if hasRule(rep, tc.want) || !rep.OK {
					dumpIssues(t, rep)
					t.Fatalf("非敏感 text 字段不应触发 %s 或阻断", tc.want)
				}
			}
		})
	}
}

// ─── L. 安全扫描：多匹配、结构化高熵、扩展名 ─────────────────────────────

func TestFixSecurityScanningAllMatches(t *testing.T) {
	realToken := "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	placeholderToken := "sk-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

	t.Run("placeholder-does-not-mask-real", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["notes.txt"] = "sample: " + placeholderToken + "\nreal: " + realToken + "\n"
		rep := ValidateConnectorZip(buildZip(t, pkg))
		requireErrorRule(t, rep, "SEC-01")
	})
	t.Run("placeholder-only-not-reported", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["notes.txt"] = "sample: " + placeholderToken + "\nexample: sk-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n"
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if hasRule(rep, "SEC-01") || hasRule(rep, "SEC-02") || !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("占位符/示例 Token 不应报硬编码凭证")
		}
	})
}

func TestFixSecurityScanningStructuredAndExtensions(t *testing.T) {
	secret := "aB3dE6gH9jK2mN5pQ8sT1vW4xY7zC0fI"
	hexSecretVal := "0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		file string
		body string
		rule string
	}{
		{
			name: "json-uppercase-key", file: "config.json",
			body: `{"API_KEY": "` + secret + `"}`,
			rule: "SEC-02",
		},
		{
			name: "yaml-camelCase-key", file: "config.yaml",
			body: "apiKey: " + secret + "\n",
			rule: "SEC-02",
		},
		{
			name: "authorization-bearer", file: "headers.txt",
			body: "Authorization: Bearer " + secret + "\n",
			rule: "SEC-02",
		},
		{
			name: "env-hex-long", file: "config/.env",
			body: "SERVICE_TOKEN=" + hexSecretVal + "\n",
			rule: "SEC-02",
		},
		{
			name: "shell-export", file: "scripts/setup.sh",
			body: "#!/bin/sh\nexport API_KEY=\"" + secret + "\"\n",
			rule: "SEC-02",
		},
		{
			name: "pem-private-key", file: "certs/server.pem",
			body: "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----\n",
			rule: "SEC-01",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := validMCPPackage()
			pkg[tc.file] = tc.body
			rep := ValidateConnectorZip(buildZip(t, pkg))
			requireErrorRule(t, rep, tc.rule)
		})
	}

	t.Run("placeholder-and-url-not-false-positive", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["config.json"] = `{"API_KEY":"${API_KEY}","token_url":"https://auth.example.com/oauth/token/very/long/path","accessToken":"your_access_token_placeholder_value"}`
		pkg[".env"] = "API_KEY=${API_KEY}\nPASSWORD=your_password_placeholder\n"
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if hasRule(rep, "SEC-01") || hasRule(rep, "SEC-02") || !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("占位符、URL、示例值不应触发硬编码凭证")
		}
	})
	t.Run("binary-magic-skipped", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["assets/blob.dat"] = "\x89PNG\r\n\x1a\n\x00sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if hasRule(rep, "SEC-01") || hasRule(rep, "SEC-02") || !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("二进制魔数文件应跳过文本密钥扫描")
		}
	})
}

// ─── M. frontmatter 解析 ─────────────────────────────────────────────────

func TestFixFrontmatterParser(t *testing.T) {
	content := "---\r\n" +
		"name: taskflow-skill # 行内注释\r\n" +
		`description: "desc # kept \"q\"" # tail` + "\r\n" +
		"metadata:\r\n" +
		"  name: nested-fake!\r\n" +
		"  description: nested fake\r\n" +
		"tags:\r\n" +
		"  - name: list-fake\r\n" +
		"\"quoted_key\": 'single ''quoted'' value' # c\r\n" +
		"'colon:key': \"a\\nb\" # c\r\n" +
		"---\r\n" +
		"body\r\n"
	meta, err := parseFrontmatter(content)
	if err != nil {
		t.Fatalf("parseFrontmatter error: %v", err)
	}
	if meta == nil {
		t.Fatal("应解析出 frontmatter")
	}
	if meta["name"] != "taskflow-skill" {
		t.Errorf("name = %q, want taskflow-skill", meta["name"])
	}
	if meta["description"] != `desc # kept "q"` {
		t.Errorf("description = %q", meta["description"])
	}
	if meta["quoted_key"] != "single 'quoted' value" {
		t.Errorf("quoted_key = %q", meta["quoted_key"])
	}
	if meta["colon:key"] != "a\nb" {
		t.Errorf("colon:key = %q", meta["colon:key"])
	}
	for k, v := range meta {
		if v == "nested-fake!" || v == "nested fake" || v == "list-fake" {
			t.Errorf("嵌套/列表项不应覆盖顶层字段 %q=%q", k, v)
		}
	}
	if got := strings.TrimSpace(frontmatterBody(content)); got != "body" {
		t.Errorf("body = %q, want body", got)
	}

	noFM := []string{
		"# comment\n---\nname: bad\n---\n",
		" ---\nname: bad\n---\n",
		"--- extra\nname: x\n---\n",
		"\n---\nname: x\n---\n",
	}
	for i, in := range noFM {
		m, err := parseFrontmatter(in)
		if m != nil || err != nil {
			t.Errorf("case %d 不应识别为 frontmatter: meta=%v err=%v", i, m, err)
		}
	}
	for i, in := range []string{
		"---\nname: x\n--- extra\n",
		"---\nname: x\n",
	} {
		if _, err := parseFrontmatter(in); err == nil {
			t.Errorf("case %d 缺少整行结束 --- 应报错", i)
		}
	}
	m, err := parseFrontmatter("\ufeff---\r\nname: x\r\n---\r\n")
	if err != nil || m["name"] != "x" {
		t.Errorf("BOM+CRLF 解析失败: meta=%v err=%v", m, err)
	}
	m, err = parseFrontmatter("---\nname: foo#bar\ndescription: C# language\n---\n")
	if err != nil || m["name"] != "foo#bar" || m["description"] != "C# language" {
		t.Errorf("非空白前的 # 应保留: meta=%v err=%v", m, err)
	}
}

func TestFixFrontmatterNestedNotTopLevel(t *testing.T) {
	t.Run("nested-name-does-not-satisfy", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["skills/taskflow-skill/SKILL.md"] = "---\n" +
			"metadata:\n" +
			"  name: nested-fake\n" +
			"  description: nested fake\n" +
			"---\n\n# Skill\n\n" + strings.Repeat("这是一个足够长的 Skill 正文说明，用于通过内容充实度检查。", 4)
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !hasErrorRule(rep, "SKILL-04") || rep.OK {
			dumpIssues(t, rep)
			t.Fatal("只有嵌套 name/description 时应报缺少顶层字段")
		}
	})
	t.Run("inline-comment-and-quoted-name-valid", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["skills/taskflow-skill/SKILL.md"] = "---\n" +
			"name: taskflow-skill # 注释\n" +
			"\"description\": \"desc # kept\" # 注释\n" +
			"---\n\n# TaskFlow Skill\n\n" +
			strings.Repeat("这是一个足够长的 Skill 正文说明，包含工具使用方法与注意事项。", 4)
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK || hasRule(rep, "SKILL-04") {
			dumpIssues(t, rep)
			t.Fatal("行内注释/引号解析后合法 name 不应误报 SKILL-04")
		}
	})
}

// ─── N. 图标真实格式校验 ─────────────────────────────────────────────────

func makeValidPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 3), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeValidJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 3), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFixIconValidation(t *testing.T) {
	t.Run("valid-png", func(t *testing.T) {
		pkg := validMCPPackage()
		delete(pkg, "icon.svg")
		pkg["icon.png"] = string(makeValidPNG(t))
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK || hasErrorRule(rep, "ICON-03") {
			dumpIssues(t, rep)
			t.Fatal("合法 PNG 图标不应阻断")
		}
	})
	t.Run("valid-jpg", func(t *testing.T) {
		pkg := validMCPPackage()
		delete(pkg, "icon.svg")
		pkg["icon.jpg"] = string(makeValidJPEG(t))
		rep := ValidateConnectorZip(buildZip(t, pkg))
		if !rep.OK || hasErrorRule(rep, "ICON-03") {
			dumpIssues(t, rep)
			t.Fatal("合法 JPG 图标不应阻断")
		}
	})
	t.Run("fake-png-text", func(t *testing.T) {
		pkg := validMCPPackage()
		delete(pkg, "icon.svg")
		pkg["icon.png"] = strings.Repeat("<svg></svg>", 20)
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "ICON-03")
	})
	t.Run("png-magic-only-invalid", func(t *testing.T) {
		pkg := validMCPPackage()
		delete(pkg, "icon.svg")
		pkg["icon.png"] = "\x89PNG\r\n\x1a\nnot-real-image-data"
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "ICON-03")
	})
	t.Run("fake-jpg", func(t *testing.T) {
		pkg := validMCPPackage()
		delete(pkg, "icon.svg")
		pkg["icon.jpg"] = "this is not a jpeg"
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "ICON-03")
	})
	t.Run("svg-comment-only", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["icon.svg"] = "<!-- " + strings.Repeat("padding ", 20) + "<svg xmlns=\"http://www.w3.org/2000/svg\"></svg> -->"
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "ICON-02")
	})
	t.Run("svg-wrong-root", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["icon.svg"] = "<html><svg xmlns=\"http://www.w3.org/2000/svg\">" + strings.Repeat("<rect/>", 20) + "</svg></html>"
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "ICON-02")
	})
	t.Run("svg-malformed", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["icon.svg"] = "<svg><rect></svg>"
		requireErrorRule(t, ValidateConnectorZip(buildZip(t, pkg)), "ICON-02")
	})
}

// ─── O. 读取失败 / CRC 损坏 / 截断 zip ───────────────────────────────────

func corruptZipMarker(t *testing.T, zipPath, old, replacement string) {
	t.Helper()
	if len(old) != len(replacement) {
		t.Fatalf("marker replacement 必须等长: %d != %d", len(old), len(replacement))
	}
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(raw, []byte(old))
	if idx < 0 {
		t.Fatalf("在 zip 中未找到 marker %q", old)
	}
	copy(raw[idx:idx+len(old)], []byte(replacement))
	if err := os.WriteFile(zipPath, raw, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestFixReadErrorsBlock(t *testing.T) {
	t.Run("mcp-corrupt-crc", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["mcp.json"] = mutateJSONMap(t, pkg["mcp.json"], func(m map[string]interface{}) {
			servers := m["mcpServers"].(map[string]interface{})
			cfg := servers["taskflow"].(map[string]interface{})
			cfg["_crcMarker"] = "MCP_CRC_MARKER_12345"
		})
		zipPath := buildZipEntries(t, storePackageEntries(pkg))
		if rep := ValidateConnectorZip(zipPath); !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("损坏前基准包应通过")
		}
		corruptZipMarker(t, zipPath, "MCP_CRC_MARKER_12345", "MCP_CRC_MARKER_99999")
		rep := ValidateConnectorZip(zipPath)
		requireErrorRule(t, rep, "STRUCT-02")
		if hasRule(rep, "STRUCT-01") {
			dumpIssues(t, rep)
			t.Error("mcp.json 存在但读取失败不应误报缺少 STRUCT-01")
		}
		if !hasErrorForField(rep, "mcp.json") {
			dumpIssues(t, rep)
			t.Error("应针对 mcp.json 报阻断读取错误")
		}
	})
	t.Run("skill-corrupt-crc", func(t *testing.T) {
		pkg := validMCPPackage()
		skillPath := "skills/taskflow-skill/SKILL.md"
		pkg[skillPath] = strings.Replace(pkg[skillPath], "# TaskFlow Skill", "# TaskFlow Skill\n\nSKILL_CRC_MARKER_12345", 1)
		zipPath := buildZipEntries(t, storePackageEntries(pkg))
		if rep := ValidateConnectorZip(zipPath); !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("损坏前基准包应通过")
		}
		corruptZipMarker(t, zipPath, "SKILL_CRC_MARKER_12345", "SKILL_CRC_MARKER_99999")
		rep := ValidateConnectorZip(zipPath)
		if rep.OK || !hasErrorForField(rep, skillPath) {
			dumpIssues(t, rep)
			t.Fatal("SKILL.md 存在但读取失败必须报阻断，不能 continue 假通过")
		}
	})
	t.Run("icon-corrupt-crc", func(t *testing.T) {
		pkg := validMCPPackage()
		pkg["icon.svg"] = strings.Replace(validIconSVG, "<rect", "<!-- ICON_CRC_MARKER_12345 --><rect", 1)
		zipPath := buildZipEntries(t, storePackageEntries(pkg))
		if rep := ValidateConnectorZip(zipPath); !rep.OK {
			dumpIssues(t, rep)
			t.Fatal("损坏前基准包应通过")
		}
		corruptZipMarker(t, zipPath, "ICON_CRC_MARKER_12345", "ICON_CRC_MARKER_99999")
		rep := ValidateConnectorZip(zipPath)
		if rep.OK || !hasErrorForField(rep, "icon.svg") {
			dumpIssues(t, rep)
			t.Fatal("icon.svg 存在但读取失败必须报阻断")
		}
	})
	t.Run("truncated-zip", func(t *testing.T) {
		zipPath := buildZip(t, validMCPPackage())
		raw, err := os.ReadFile(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(zipPath, raw[:len(raw)/2], 0644); err != nil {
			t.Fatal(err)
		}
		rep := ValidateConnectorZip(zipPath)
		requireErrorRule(t, rep, "ZIP-00")
	})
}
