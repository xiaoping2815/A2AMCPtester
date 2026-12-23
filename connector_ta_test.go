package main

import (
	"strings"
	"testing"
)

const validIconSVGTA = `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64" viewBox="0 0 64 64"><rect width="64" height="64" rx="12" fill="#3b82f6"/><circle cx="32" cy="32" r="14" fill="#fff"/></svg>`

// 完整合规的 TA MCP 包（_cn 后缀、无 server_auth、minTeleagentVersion）
func validTAPackage() map[string]string {
	return map[string]string{
		"taskflow/connector-meta.json": `{
  "name": "TaskFlow",
  "name_cn": "TaskFlow 任务管理",
  "description": "Manage TaskFlow projects, tasks and sprints via MCP",
  "description_cn": "通过 MCP 管理 TaskFlow 的项目、任务与迭代",
  "source": "taskflow",
  "type": "mcp",
  "version": "1.0.0",
  "examples_cn": ["帮我创建一个名为「登录bug修复」的任务", "列出本迭代未完成的任务"],
  "examples": ["Create a task named 'Fix login bug'", "List unfinished tasks in this sprint"],
  "minTeleagentVersion": "3.0.0"
}`,
		"taskflow/mcp.json": `{
  "mcpServers": {
    "taskflow": {
      "type": "streamableHttp",
      "url": "https://mcp.taskflow.example.com/mcp",
      "timeout": 30000
    }
  }
}`,
		"taskflow/icon.svg": validIconSVGTA,
		"taskflow/skills/SKILL.md": `---
name: taskflow
description: Manage TaskFlow projects, tasks and sprints
name_cn: TaskFlow 任务管理
description_cn: 管理 TaskFlow 的项目、任务与迭代
version: 1.0.0
author: TaskFlow Inc.
---

# TaskFlow Skill

## 工具列表

| 工具 | 用途 | 关键参数 |
|------|------|---------|
| create_task | 创建任务 | project_id*, title*, assignee, due_date |
| list_tasks | 列出任务 | project_id*, status(open/done), limit |

## 使用示例

用户：「帮我创建一个明天截止的任务，标题是准备周会」
→ 调用 create_task(title="准备周会", due_date=<明天日期>)

## 错误处理

- TASK_NOT_FOUND：任务已被删除，提示用户确认后重试
`,
	}
}

func TestTAValidMCP(t *testing.T) {
	rep := ValidateConnectorZipWithSpec(buildZip(t, validTAPackage()), SpecTA)
	if rep.Spec != SpecTA {
		t.Errorf("spec = %s", rep.Spec)
	}
	if rep.Scheme != "mcp" {
		t.Errorf("scheme = %s", rep.Scheme)
	}
	if !rep.OK {
		for _, is := range rep.Issues {
			if is.Level == LevelError {
				t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
			}
		}
		t.Fatalf("合规 TA 包不应失败，错误数=%d", rep.Errors)
	}
}

// 同一份 TA 包用 WorkBuddy 规范校验 → 应报缺少 _zh 字段
func TestTAPackageUnderWorkBuddySpec(t *testing.T) {
	rep := ValidateConnectorZipWithSpec(buildZip(t, validTAPackage()), SpecWorkBuddy)
	if rep.OK {
		t.Fatal("TA 包按 WorkBuddy 规范校验应失败（缺 name_zh 等）")
	}
	if !hasRule(rep, "META-01") {
		t.Error("未检出缺少 _zh 字段")
	}
}

// 同一份 WorkBuddy 包用 TA 规范校验 → 应报缺少 _cn 字段
func TestWBPackageUnderTASpec(t *testing.T) {
	rep := ValidateConnectorZipWithSpec(buildZip(t, validMCPPackage()), SpecTA)
	if rep.OK {
		t.Fatal("WorkBuddy 包按 TA 规范校验应失败（缺 name_cn 等）")
	}
	rules := map[string]bool{}
	for _, is := range rep.Issues {
		rules[is.Rule] = true
	}
	// 缺 _cn 字段
	if !rules["META-01"] {
		t.Error("未检出缺少 _cn 字段")
	}
	// server_auth 是 WorkBuddy 专有字段
	if !rules["META-11"] && !rules["META-12"] {
		t.Error("未检出 server_auth 为 WorkBuddy 专有字段")
	}
}

// TA 规范：auth_mode 不允许 server-side
func TestTAAuthModeServerSideRejected(t *testing.T) {
	pkg := validTAPackage()
	pkg["taskflow/connector-meta.json"] = strings.Replace(
		pkg["taskflow/connector-meta.json"],
		`"type": "mcp",`, `"type": "mcp", "auth_mode": "server-side",`, 1)
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !hasRule(rep, "META-07") {
		t.Error("TA 规范下 auth_mode=server-side 应被判非法")
	}
}

// TA 规范：目录名必须等于 source
func TestTADirMustMatchSource(t *testing.T) {
	pkg := map[string]string{}
	for k, v := range validTAPackage() {
		pkg["wrong-dir/"+strings.TrimPrefix(k, "taskflow/")] = v
	}
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !hasRule(rep, "STRUCT-07") {
		t.Error("目录名与 source 不一致应检出 STRUCT-07")
	}
}

// TA 规范：mcpServers key 必须等于 source
func TestTAServerKeyMustMatchSource(t *testing.T) {
	pkg := validTAPackage()
	pkg["taskflow/mcp.json"] = `{
  "mcpServers": {
    "wrong-key": { "type": "streamableHttp", "url": "https://mcp.taskflow.example.com/mcp" }
  }
}`
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !hasRule(rep, "MCP-11") {
		t.Error("Server key 与 source 不一致应检出 MCP-11")
	}
}

// TA 规范：多语言字段禁止写成对象
func TestTAMultilingualObjectRejected(t *testing.T) {
	pkg := validTAPackage()
	pkg["taskflow/connector-meta.json"] = strings.Replace(
		pkg["taskflow/connector-meta.json"],
		`"name": "TaskFlow",`, `"name": {"zh": "任务流", "en": "TaskFlow"},`, 1)
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !hasRule(rep, "META-10") && !hasRule(rep, "META-01") {
		t.Error("多语言对象写法应被检出")
	}
}

// TA 规范：禁止私有字段
func TestTAUnknownFieldRejected(t *testing.T) {
	pkg := validTAPackage()
	pkg["taskflow/connector-meta.json"] = strings.Replace(
		pkg["taskflow/connector-meta.json"],
		`"minTeleagentVersion": "3.0.0"`,
		`"minTeleagentVersion": "3.0.0", "myPrivateField": "x"`, 1)
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !hasRule(rep, "META-13") {
		t.Error("私有字段应被检出 META-13")
	}
	if rep.OK {
		t.Error("TA 未知私有字段应升为阻断错误，OK 必须为 false")
	}
}

// TA 规范：skill-only 类型
func TestTASkillOnly(t *testing.T) {
	pkg := map[string]string{
		"myskill/connector-meta.json": `{
  "name": "MySkill",
  "name_cn": "我的技能",
  "description": "A pure skill connector without MCP or CLI",
  "description_cn": "一个不含 MCP 或 CLI 的纯技能连接器",
  "source": "myskill",
  "type": "skill-only",
  "examples_cn": ["执行技能", "查看结果"],
  "examples": ["run skill", "check result"]
}`,
		"myskill/icon.svg": validIconSVGTA,
		"myskill/skills/SKILL.md": `---
name: myskill
description: A pure skill connector
---

# MySkill

## 能力说明

本技能提供以下能力：
- 能力一：说明
- 能力二：说明

## 使用方式

直接描述需求即可。
`,
	}
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if rep.Scheme != "skill-only" {
		t.Errorf("scheme = %s, 应为 skill-only", rep.Scheme)
	}
	if !rep.OK {
		for _, is := range rep.Issues {
			if is.Level == LevelError {
				t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
			}
		}
		t.Fatalf("合规 skill-only 包不应失败，错误=%d", rep.Errors)
	}
}

// TA 规范：token 模式
func TestTATokenMode(t *testing.T) {
	pkg := map[string]string{
		"tapd-token/connector-meta.json": `{
  "name": "TAPD",
  "name_cn": "TAPD 研发协作",
  "description": "Manage TAPD stories and bugs via MCP",
  "description_cn": "通过 MCP 管理 TAPD 的需求与缺陷",
  "source": "tapd-token",
  "type": "mcp",
  "auth_mode": "token",
  "version": "1.0.0",
  "examples_cn": ["列出我的待办需求", "创建一个缺陷单"],
  "examples": ["List my open stories", "Create a bug"],
  "minTeleagentVersion": "3.0.0"
}`,
		"tapd-token/mcp.json": `{
  "mcpServers": {
    "tapd-token": {
      "type": "streamableHttp",
      "url": "https://api.tapd.cn/mcp",
      "headers": {
        "Authorization": "Bearer ${TAPD_API_TOKEN}",
        "X-Workspace-Id": "${TAPD_WORKSPACE_ID}"
      }
    }
  }
}`,
		"tapd-token/token-schema.json": `{
  "title": "TAPD 连接配置",
  "title_cn": "TAPD MCP 对接配置",
  "description": "Credentials are stored locally only",
  "description_cn": "凭证仅存储在本机 TeleAgent 数据目录",
  "docUrl": "https://open.tapd.cn/document/api/token",
  "fields": [
    { "key": "TAPD_API_TOKEN", "label": "API Token", "label_cn": "API 访问令牌", "type": "password", "required": true },
    { "key": "TAPD_WORKSPACE_ID", "label": "Workspace ID", "label_cn": "项目 ID", "type": "text", "required": true }
  ]
}`,
		"tapd-token/icon.svg": validIconSVGTA,
		"tapd-token/skills/SKILL.md": `---
name: tapd-token
description: Manage TAPD stories and bugs via MCP tools
---

# TAPD Skill

## 工具列表

| 工具 | 用途 | 关键参数 |
|------|------|---------|
| list_stories | 列出需求 | workspace_id*, status |
| create_bug | 创建缺陷 | workspace_id*, title* |

## 注意事项

- 需用户先填写 TAPD API Token 完成连接
- Token 过期后在 TAPD 个人中心重新生成
`,
	}
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !rep.OK {
		for _, is := range rep.Issues {
			if is.Level == LevelError {
				t.Logf("[%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
			}
		}
		t.Fatalf("合规 TA token 包不应失败，错误=%d", rep.Errors)
	}
}

// TA 规范：token 占位符与 schema 不一致
func TestTATokenPlaceholderMismatch(t *testing.T) {
	pkg := map[string]string{
		"svc/connector-meta.json": `{
  "name": "Svc", "name_cn": "服务", "description": "Service connector",
  "description_cn": "服务连接器", "source": "svc", "type": "mcp", "auth_mode": "token",
  "examples_cn": ["a"], "examples": ["a"]
}`,
		"svc/mcp.json":          `{"mcpServers":{"svc":{"type":"streamableHttp","url":"https://api.example.com/mcp","headers":{"Authorization":"Bearer ${NOT_DEFINED}"}}}}`,
		"svc/token-schema.json": `{"title":"配置","description":"说明","fields":[{"key":"OTHER_KEY","label":"Token","type":"password","required":true}]}`,
		"svc/icon.svg":          validIconSVGTA,
		"svc/skills/SKILL.md":   "---\nname: svc\ndescription: test\n---\n\n# Svc\n\n这是一个测试用的技能文档，正文内容足够长以便通过内容检查，包含工具说明与使用方式。",
	}
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !hasRule(rep, "TOK-07") {
		t.Error("占位符与 schema 不一致应检出 TOK-07")
	}
}

// 全字段为空的 TA 包也应通过（格式校验口径）
func TestTAAllFieldsEmpty(t *testing.T) {
	pkg := map[string]string{
		"mysvc/connector-meta.json": `{
  "name": "", "name_cn": "", "description": "", "description_cn": "",
  "source": "", "type": "mcp", "version": "", "examples_cn": [], "examples": []
}`,
		"mysvc/mcp.json":        `{"mcpServers":{"svc":{"type":"streamableHttp","url":""}}}`,
		"mysvc/icon.svg":        validIconSVGTA,
		"mysvc/skills/SKILL.md": "---\nname: s\ndescription:\n---\n\n# S\n",
	}
	rep := ValidateConnectorZipWithSpec(buildZip(t, pkg), SpecTA)
	if !rep.OK {
		for _, is := range rep.Issues {
			if is.Level == LevelError {
				t.Errorf("空内容不应报错: [%s] %s %s: %s", is.Level, is.Rule, is.Field, is.Msg)
			}
		}
		t.Fatalf("TA 全空内容包应通过，错误=%d", rep.Errors)
	}
}

// NormalizeSpec 归一化
func TestNormalizeSpec(t *testing.T) {
	cases := map[string]ConnectorSpec{
		"ta": SpecTA, "TA": SpecTA, "teleagent": SpecTA,
		"workbuddy": SpecWorkBuddy, "": SpecWorkBuddy, "other": SpecWorkBuddy,
	}
	for in, want := range cases {
		if got := NormalizeSpec(in); got != want {
			t.Errorf("NormalizeSpec(%q) = %s, want %s", in, got, want)
		}
	}
}
