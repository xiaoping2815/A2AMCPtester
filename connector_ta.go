package main

// TeleAgent（TA）规范规则定义
// 依据《TeleAgent Connector 第三方开发者对接规范》v1.0（2026-10-12）
//
// 与 WorkBuddy 的主要差异：
//   - 中文字段后缀为 _cn（WorkBuddy 为 _zh），且原字段填英文
//   - auth_mode 仅「省略」或 "token"，不使用 server-side 与 server_auth
//   - 版本字段为 minTeleagentVersion / maxTeleagentVersion
//   - type 支持 "skill-only"（纯 Skill 包）
//   - 提交目录名、mcpServers key 必须等于 source
//   - 禁止规范外的私有字段
//   - v3.0.0 起全量支持本规范，通常无需声明最低版本

import "strings"

func taRules() *specRules {
	return &specRules{
		DisplayName:     "TeleAgent（TA）",
		LocaleSuffix:    "_cn",
		MinVersionField: "minTeleagentVersion",
		MaxVersionField: "maxTeleagentVersion",
		AllowedTypes:    []string{"mcp", "cli", "skill-only"},
		// TA 规范：省略表示走 MCP 原生 OAuth / 无认证；token 为用户自填
		AllowedAuthModes:         []string{"token"},
		ServerKeyMustEqualSource: true,
		DirMustEqualSource:       true,
		ForbidUnknownFields:      true,
		// TA v3.0.0 起全量支持本规范所有字段，因此没有增量特性表；
		// 仅在客户端低于 3.0.0 时才需要声明，这里保持为空以避免误报。
		FeatureMinVersions: map[string]string{},
		StrictFeatures:     map[string]bool{},
	}
}

// taMetaKnownFields TA 规范 connector-meta.json 的合法字段集合
// 依据规范 2.3 字段详解表
var taMetaKnownFields = map[string]bool{
	"name":                  true,
	"name_cn":               true,
	"description":           true,
	"description_cn":        true,
	"source":                true,
	"type":                  true,
	"auth_mode":             true,
	"version":               true,
	"examples_cn":           true,
	"examples":              true,
	"name_map":              true,
	"description_map":       true,
	"minTeleagentVersion":   true,
	"maxTeleagentVersion":   true,
}

// validateUnknownFields TA 规范禁止规范外的私有字段（2.1 规则 8）
func validateUnknownFields(meta map[string]interface{}, rep *ConnectorReport, spec ConnectorSpec) {
	var known map[string]bool
	switch spec {
	case SpecTA:
		known = taMetaKnownFields
	default:
		return
	}
	var unknown []string
	for k := range meta {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return
	}
	// 提示 WorkBuddy 专有字段误用
	var wbOnly []string
	for _, k := range unknown {
		if strings.HasPrefix(k, "minWorkbuddy") || strings.HasPrefix(k, "maxWorkbuddy") ||
			k == "server_auth" || k == "name_zh" || k == "description_zh" ||
			k == "examples_zh" || k == "name_en" || k == "description_en" {
			wbOnly = append(wbOnly, k)
		}
	}
	if len(wbOnly) > 0 {
		rep.add(LevelError, "META-12", "connector-meta.json",
			"检测到 WorkBuddy 规范字段: "+strings.Join(wbOnly, ", "),
			"TA 规范使用 _cn 后缀与 minTeleagentVersion；"+
				"如需按 TA 提交，请改为 name_cn/description_cn/examples_cn 并移除 server_auth")
	}
	var others []string
	for _, k := range unknown {
		isWB := false
		for _, w := range wbOnly {
			if k == w {
				isWB = true
			}
		}
		if !isWB {
			others = append(others, k)
		}
	}
	if len(others) > 0 {
		rep.add(LevelWarn, "META-13", "connector-meta.json",
			"包含规范外的私有字段: "+strings.Join(others, ", "),
			"TA 规范要求提交物不得出现未定义的字段，未知字段会在校验阶段要求移除")
	}
}
