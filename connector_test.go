package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildZip 用给定文件内容构造临时 zip
func buildZip(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "connector.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return zipPath
}

const validIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64" viewBox="0 0 64 64"><rect width="64" height="64" rx="12" fill="#3b82f6"/><circle cx="32" cy="32" r="14" fill="#fff"/></svg>`

// 完整合规的 MCP + OAuth(server-side) 包
func validMCPPackage() map[string]string {
	return map[string]string{
		"connector-meta.json": `{
  "name": "TaskFlow",
  "name_zh": "TaskFlow",
  "name_en": "TaskFlow",
  "description": "用自然语言管理你的任务：创建、查询、更新任务并生成进度报告。",
  "description_zh": "用自然语言管理你的任务：创建、查询、更新任务并生成进度报告。",
  "description_en": "Manage your tasks with natural language: create, query, update tasks.",
  "source": "taskflow",
  "type": "mcp",
  "auth_mode": "server-side",
  "version": "1.0.0",
  "examples_zh": ["创建一个下周一截止的高优先级任务", "查看本周所有进行中的任务"],
  "examples_en": ["Create a high-priority task due next Monday", "Show all my in-progress tasks this week"],
  "minWorkbuddyVersion": "4.24.0",
  "server_auth": {
    "auth_type": "mcp_oauth",
    "data": {
      "mcp_oauth": {
        "server_url": "https://mcp.taskflow.io/mcp",
        "scopes": "taskflow.read taskflow.write"
      }
    }
  }
}`,
		"mcp.json": `{
  "mcpServers": {
    "taskflow": {
      "type": "streamableHttp",
      "url": "https://mcp.taskflow.io/mcp",
      "timeout": 30000
    }
  }
}`,
		"icon.svg": validIconSVG,
		"skills/taskflow-skill/SKILL.md": `---
name: taskflow-skill
description: TaskFlow 任务管理技能 - 创建、查询和更新任务
version: 1.0.0
---

# TaskFlow Skill

## 可用工具

### create_task - 创建任务

创建一条新任务。

| 参数     | 类型   | 必填 | 说明             |
| -------- | ------ | :--: | ---------------- |
| title    | string |  是  | 任务标题         |
| due_date | string |  -   | 截止日期 ISO8601 |

### list_tasks - 查询任务

列出符合条件的任务列表。

## 注意事项

- 需用户完成 OAuth 授权后使用
- token 过期时会自动刷新，若刷新失败需重新授权
`,
	}
}

func TestConnectorValidMCP(t *testing.T) {
	z := buildZip(t, validMCPPackage())
	rep := ValidateConnectorZip(z)

	if rep.Scheme != "mcp" {
		t.Errorf("方案判定错误: %s", rep.Scheme)
	}
	if rep.Source != "taskflow" {
		t.Errorf("source = %s", rep.Source)
	}
	if !rep.OK {
		for _, is := range rep.Issues {
			t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
		}
		t.Fatalf("合规包不应有阻断性问题，错误数=%d", rep.Errors)
	}
	if rep.Score < 90 {
		t.Errorf("合规包评分过低: %d", rep.Score)
	}
}

// 缺少必填元信息字段（字段缺失才报错）
func TestConnectorMissingMetaFields(t *testing.T) {
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = `{"name":"X","source":"x","type":"cli"}`
	rep := ValidateConnectorZip(buildZip(t, pkg))

	if rep.OK {
		t.Fatal("缺字段应判定失败")
	}
	rules := map[string]bool{}
	for _, is := range rep.Issues {
		rules[is.Rule] = true
	}
	// META-01: 缺 name_en/description/description_zh/description_en
	// META-09: type 声明 cli 但实际是 mcp.json
	for _, want := range []string{"META-01", "META-09"} {
		if !rules[want] {
			t.Errorf("未检出规则 %s", want)
		}
	}
	// examples 非必填，不应报错
	if rules["META-05"] {
		t.Error("examples 非必填，不应报 META-05")
	}
}

// 核心口径：所有字段内容均为空，只要结构正确就应通过
func TestConnectorAllFieldsEmpty(t *testing.T) {
	pkg := map[string]string{
		"connector-meta.json": `{
  "name": "",
  "name_zh": "",
  "name_en": "",
  "description": "",
  "description_zh": "",
  "description_en": "",
  "source": "",
  "type": "mcp",
  "version": "",
  "examples_zh": [],
  "examples_en": []
}`,
		"mcp.json": `{
  "mcpServers": {
    "svc": { "type": "streamableHttp", "url": "" }
  }
}`,
		"icon.svg": validIconSVG,
		"skills/s-skill/SKILL.md": `---
name: s-skill
description:
---

# Skill
`,
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !rep.OK {
		for _, is := range rep.Issues {
			if is.Level == LevelError {
				t.Errorf("空内容不应报错: [%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
			}
		}
		t.Fatalf("全空内容的结构合法包应通过，错误数=%d", rep.Errors)
	}
}

// 字段存在但类型错误 → 应报错
func TestConnectorWrongFieldTypes(t *testing.T) {
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = `{
  "name": 123,
  "name_en": [],
  "description": {},
  "description_zh": "",
  "description_en": "",
  "source": "taskflow",
  "type": "mcp"
}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "META-01") {
		t.Error("字段类型错误应检出 META-01")
	}
}

// source 命名不合规
func TestConnectorBadSourceName(t *testing.T) {
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = strings.Replace(
		pkg["connector-meta.json"], `"source": "taskflow"`, `"source": "Task_Flow!"`, 1)
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "META-02") {
		t.Error("未检出 source 命名问题")
	}
}

// 同时提供 mcp.json 与 cli.json
func TestConnectorBothConfigs(t *testing.T) {
	pkg := validMCPPackage()
	pkg["cli.json"] = `{"init":{"darwin":"x","linux":"x","win32":"x"},"status":{"darwin":"x","linux":"x","win32":"x"},"unAuth":{"darwin":"x","linux":"x","win32":"x"}}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "STRUCT-05") {
		t.Error("未检出方案冲突")
	}
}

// 多个 MCP Server
func TestConnectorMultipleServers(t *testing.T) {
	pkg := validMCPPackage()
	pkg["mcp.json"] = `{"mcpServers":{"a":{"type":"streamableHttp","url":"https://a.com/mcp"},"b":{"type":"streamableHttp","url":"https://b.com/mcp"}}}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "MCP-02") {
		t.Error("未检出多 Server 配置")
	}
}

// HTTP 明文地址
func TestConnectorHTTPURL(t *testing.T) {
	pkg := validMCPPackage()
	pkg["mcp.json"] = `{"mcpServers":{"taskflow":{"type":"streamableHttp","url":"http://mcp.taskflow.io/mcp"}}}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "MCP-08") {
		t.Error("未检出 HTTP 明文地址")
	}
}

// server-side 缺少 server_auth
func TestConnectorMissingServerAuth(t *testing.T) {
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = `{
  "name":"TaskFlow","name_zh":"TaskFlow","name_en":"TaskFlow",
  "description":"用自然语言管理你的任务，支持创建、查询与更新任务。",
  "description_zh":"用自然语言管理你的任务，支持创建、查询与更新任务。",
  "description_en":"Manage your tasks with natural language: create, query, update.",
  "source":"taskflow","type":"mcp","auth_mode":"server-side","version":"1.0.0",
  "examples_zh":["a","b"],"examples_en":["a","b"]
}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "SA-01") {
		t.Error("未检出缺少 server_auth")
	}
}

// token 模式：占位符与 token-schema 不一致
func TestConnectorTokenPlaceholderMismatch(t *testing.T) {
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = `{
  "name":"MyAPI","name_zh":"MyAPI","name_en":"MyAPI",
  "description":"调用 MyAPI 服务的各类接口能力，支持查询和写入数据。",
  "description_zh":"调用 MyAPI 服务的各类接口能力，支持查询和写入数据。",
  "description_en":"Call MyAPI service endpoints for querying and writing data.",
  "source":"my-api","type":"mcp","auth_mode":"token","version":"1.0.0",
  "examples_zh":["查询我的数据","写入一条记录"],"examples_en":["query my data","write a record"],
  "minWorkbuddyVersion":"4.24.0"
}`
	pkg["mcp.json"] = `{"mcpServers":{"my-api":{"type":"streamableHttp","url":"https://api.example.com/mcp","headers":{"Authorization":"Bearer ${API_KEY}"}}}}`
	pkg["token-schema.json"] = `{
  "title":"服务对接配置","description":"凭证仅存储在本机。",
  "fields":[{"key":"WRONG_KEY","label":"Access Token","type":"password","required":true}]
}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "TOK-07") {
		t.Error("未检出占位符与 schema 不一致")
	}
}

// token 模式：敏感字段误用 text
func TestConnectorTokenSensitiveFieldType(t *testing.T) {
	pkg := validMCPPackage()
	pkg["connector-meta.json"] = `{
  "name":"MyAPI","name_zh":"MyAPI","name_en":"MyAPI",
  "description":"调用 MyAPI 服务的各类接口能力，支持查询和写入数据。",
  "description_zh":"调用 MyAPI 服务的各类接口能力，支持查询和写入数据。",
  "description_en":"Call MyAPI service endpoints for querying and writing data.",
  "source":"my-api","type":"mcp","auth_mode":"token","version":"1.0.0",
  "examples_zh":["查询我的数据","写入一条记录"],"examples_en":["query my data","write a record"],
  "minWorkbuddyVersion":"4.24.0"
}`
	pkg["mcp.json"] = `{"mcpServers":{"my-api":{"type":"streamableHttp","url":"https://api.example.com/mcp","headers":{"Authorization":"Bearer ${API_KEY}"}}}}`
	pkg["token-schema.json"] = `{"title":"配置","description":"说明","fields":[{"key":"API_KEY","label":"Access Token","type":"text","required":true}]}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "TOK-06") {
		t.Error("未检出敏感字段使用 text 类型")
	}
}

// 硬编码密钥
func TestConnectorHardcodedSecret(t *testing.T) {
	pkg := validMCPPackage()
	pkg["mcp.json"] = `{
  "mcpServers": {
    "taskflow": {
      "type": "streamableHttp",
      "url": "https://mcp.taskflow.io/mcp",
      "headers": {"Authorization": "Bearer sk-abcdefghijklmnopqrstuvwxyz0123456789"}
    }
  }
}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "SEC-01") && !hasRule(rep, "SEC-02") {
		t.Error("未检出硬编码密钥")
	}
}

// 占位符形式不应误报
func TestConnectorPlaceholderNotSecret(t *testing.T) {
	pkg := validMCPPackage()
	pkg["mcp.json"] = `{
  "mcpServers": {
    "taskflow": {
      "type": "streamableHttp",
      "url": "https://mcp.taskflow.io/mcp",
      "headers": {"Authorization": "Bearer ${ACCESS_TOKEN}"}
    }
  }
}`
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if hasRule(rep, "SEC-01") || hasRule(rep, "SEC-02") {
		t.Error("占位符被误判为硬编码密钥")
	}
}

// CLI 方案完整合规
func TestConnectorValidCLI(t *testing.T) {
	pkg := map[string]string{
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
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if rep.Scheme != "cli" {
		t.Errorf("方案判定错误: %s", rep.Scheme)
	}
	if !rep.OK {
		for _, is := range rep.Issues {
			t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
		}
		t.Fatalf("合规 CLI 包不应有阻断性问题，错误数=%d", rep.Errors)
	}
}

// CLI 缺少 cli.json 的 status 命令
func TestConnectorCLIMissingStatus(t *testing.T) {
	pkg := validMCPPackage()
	// 清空为纯 CLI 包：不能残留 mcp.json 与 skills
	for k := range pkg {
		delete(pkg, k)
	}
	pkg["connector-meta.json"] = `{
  "name":"测试CLI","name_zh":"测试CLI","name_en":"TestCLI",
  "description":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_zh":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_en":"A test CLI connector supporting install, auth and status.",
  "source":"test-cli","type":"cli","version":"1.0.0",
  "examples_zh":["执行测试命令","查询当前状态"],"examples_en":["run test command","check status"]
}`
	pkg["cli.json"] = `{"init":{"darwin":"install x","linux":"install x","win32":"install x"},"unAuth":{"darwin":"x","linux":"x","win32":"x"}}`
	pkg["icon.svg"] = validIconSVG
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "CLI-03") {
		t.Error("未检出缺少 status")
	}
	if !hasRule(rep, "SKILL-01") {
		t.Error("未检出 CLI 缺 Skill")
	}
}

// CLI type 未声明为 cli
func TestConnectorCLITypeMismatch(t *testing.T) {
	pkg := map[string]string{
		"connector-meta.json": `{
  "name":"测试CLI","name_zh":"测试CLI","name_en":"TestCLI",
  "description":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_zh":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_en":"A test CLI connector supporting install, auth and status.",
  "source":"test-cli","version":"1.0.0",
  "examples_zh":["执行测试命令","查询当前状态"],"examples_en":["run test command","check status"]
}`,
		"cli.json": `{
  "init":{"darwin":"a","linux":"a","win32":"a"},
  "status":{"darwin":"a","linux":"a","win32":"a"},
  "unAuth":{"darwin":"a","linux":"a","win32":"a"}
}`,
		"icon.svg":                     validIconSVG,
		"skills/test-skill/SKILL.md":   "---\nname: test-skill\ndescription: test 技能用于验证\n---\n\n# Test\n\n这是一个用于测试的 Skill 文档，包含足够长度的正文内容以便通过内容充实度检查。",
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "CLI-01") {
		t.Error("未检出 type 必须为 cli")
	}
	if rep.OK {
		t.Error("应判定失败（type 未声明 cli）")
	}
}

// zip 带一层顶层目录
func TestConnectorNestedRootDir(t *testing.T) {
	inner := validMCPPackage()
	pkg := map[string]string{}
	for k, v := range inner {
		pkg["my-connector/"+k] = v
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if rep.Scheme != "mcp" {
		t.Errorf("顶层目录未被正确剥离，scheme=%s", rep.Scheme)
	}
	if !rep.OK {
		for _, is := range rep.Issues {
			t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
		}
		t.Error("带顶层目录的合规包不应失败")
	}
}

// SKILL.md frontmatter 缺失
func TestConnectorSkillNoFrontmatter(t *testing.T) {
	pkg := validMCPPackage()
	pkg["skills/taskflow-skill/SKILL.md"] = "# 没有 frontmatter\n\n内容"
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "SKILL-03") {
		t.Error("未检出 frontmatter 缺失")
	}
}

// 图标缺失
func TestConnectorMissingIcon(t *testing.T) {
	pkg := validMCPPackage()
	delete(pkg, "icon.svg")
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "ICON-01") {
		t.Error("未检出图标缺失")
	}
}

// 版本兼容性：用到 5.0.0 特性却只声明 4.24.0
func TestConnectorVersionCompat(t *testing.T) {
	pkg := map[string]string{
		"connector-meta.json": `{
  "name":"测试CLI","name_zh":"测试CLI","name_en":"TestCLI",
  "description":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_zh":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_en":"A test CLI connector supporting install, auth and status.",
  "source":"test-cli","type":"cli","version":"1.0.0","minWorkbuddyVersion":"4.24.0",
  "examples_zh":["执行测试命令","查询当前状态"],"examples_en":["run test command","check status"]
}`,
		"cli.json": `{
  "init":{"darwin":"a","linux":"a","win32":"a"},
  "status":{"darwin":"a","linux":"a","win32":"a"},
  "unAuth":{"darwin":"a","linux":"a","win32":"a"},
  "runtime":{"type":"python"},
  "authDeviceFlow":{"uriPattern":"(https?://[^\\s]*/device[^\\s]*)"}
}`,
		"icon.svg":                   validIconSVG,
		"skills/test-skill/SKILL.md": "---\nname: test-skill\ndescription: test 技能用于验证版本兼容性检查\n---\n\n# Test\n\n这是一个用于测试的 Skill 文档，包含足够长度的正文内容以便通过内容充实度检查，确保不会被误判。",
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "VER-03") {
		t.Error("未检出 minWorkbuddyVersion 低于特性要求")
	}
}

// CLI 硬编码 WorkBuddy 目录
func TestConnectorCLIHardcodedDir(t *testing.T) {
	pkg := map[string]string{
		"connector-meta.json": `{
  "name":"测试CLI","name_zh":"测试CLI","name_en":"TestCLI",
  "description":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_zh":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_en":"A test CLI connector supporting install, auth and status.",
  "source":"test-cli","type":"cli","version":"1.0.0",
  "examples_zh":["执行测试命令","查询当前状态"],"examples_en":["run test command","check status"]
}`,
		"cli.json": `{
  "init":{"darwin":"a","linux":"a","win32":"a"},
  "status":{"darwin":"a","linux":"a","win32":"a"},
  "unAuth":{"darwin":"a","linux":"a","win32":"a"},
  "env":{"CONFIG_DIR":"/Users/x/Library/Application Support/.workbuddy/cli"}
}`,
		"icon.svg":                   validIconSVG,
		"skills/test-skill/SKILL.md": "---\nname: test-skill\ndescription: 测试技能用于验证硬编码目录检测\n---\n\n# Test\n\n这是一个用于测试的 Skill 文档，包含足够长度的正文内容以便通过内容充实度检查。",
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "CLI-11") {
		t.Error("未检出 env 硬编码客户端目录")
	}
}

// auth 与 statusMatch 互斥校验
func TestConnectorStatusMatchConflict(t *testing.T) {
	pkg := map[string]string{
		"connector-meta.json": `{
  "name":"测试CLI","name_zh":"测试CLI","name_en":"TestCLI",
  "description":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_zh":"测试用命令行连接器，支持安装、认证与状态查询能力。",
  "description_en":"A test CLI connector supporting install, auth and status.",
  "source":"test-cli","type":"cli","version":"1.0.0","minWorkbuddyVersion":"4.24.0",
  "examples_zh":["执行测试命令","查询当前状态"],"examples_en":["run test command","check status"]
}`,
		"cli.json": `{
  "init":{"darwin":"a","linux":"a","win32":"a"},
  "status":{"darwin":"a","linux":"a","win32":"a"},
  "unAuth":{"darwin":"a","linux":"a","win32":"a"},
  "statusMatch":"Logged in",
  "statusMatchJson":{"status":"ok"}
}`,
		"icon.svg":                   validIconSVG,
		"skills/test-skill/SKILL.md": "---\nname: test-skill\ndescription: 测试技能用于验证互斥字段检查\n---\n\n# Test\n\n这是一个用于测试的 Skill 文档，包含足够长度的正文内容以便通过内容充实度检查。",
	}
	rep := ValidateConnectorZip(buildZip(t, pkg))
	if !hasRule(rep, "CLI-06") {
		t.Error("未检出 statusMatch 与 statusMatchJson 互斥冲突")
	}
}

// 非法 zip
func TestConnectorInvalidZip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.zip")
	os.WriteFile(p, []byte("not a zip"), 0644)
	rep := ValidateConnectorZip(p)
	if rep.OK || !hasRule(rep, "ZIP-00") {
		t.Error("非法 zip 应报错")
	}
}

func hasRule(rep *ConnectorReport, rule string) bool {
	for _, is := range rep.Issues {
		if is.Rule == rule {
			return true
		}
	}
	return false
}
