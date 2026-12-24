package main

import (
	"fmt"
	"strings"
)

// 断言/期望校验：把旧 Rust 版的四态判定（通过/警告/失败/未验证）回迁到 Go 版。
// 连通性仍由 Connected 表示；Verdict 表示是否满足配置的期望。未配置期望时为 unverified，
// 不再把“只看连通”静默当成满足业务期望。耗时超标只产生警告。

const (
	VerdictPass       = "pass"
	VerdictWarn       = "warn"
	VerdictFail       = "fail"
	VerdictUnverified = "unverified"

	CheckOK   = "ok"
	CheckWarn = "warn"
	CheckFail = "fail"
)

type ExpectConfig struct {
	ProtocolVersion   string   `json:"protocol_version,omitempty"`
	RequiredTools     []string `json:"required_tools,omitempty"`
	ForbiddenTools    []string `json:"forbidden_tools,omitempty"`
	MinTools          int      `json:"min_tools,omitempty"`
	RequiredResources []string `json:"required_resources,omitempty"`
	RequiredPrompts   []string `json:"required_prompts,omitempty"`
	RequiredSkills    []string `json:"required_skills,omitempty"`
	RequireStreaming  bool     `json:"require_streaming,omitempty"`
	RequireMessage    bool     `json:"require_message,omitempty"`
	ResponseContains  string   `json:"response_contains,omitempty"`
	MaxLatencyMs      uint64   `json:"max_latency_ms,omitempty"`
}

type ExpectCheck struct {
	Rule    string `json:"rule"`
	Level   string `json:"level"` // ok / warn / fail
	Message string `json:"message"`
}

func (e *ExpectConfig) Empty() bool {
	if e == nil {
		return true
	}
	return e.ProtocolVersion == "" && len(e.RequiredTools) == 0 && len(e.ForbiddenTools) == 0 &&
		e.MinTools <= 0 && len(e.RequiredResources) == 0 && len(e.RequiredPrompts) == 0 &&
		len(e.RequiredSkills) == 0 && !e.RequireStreaming && !e.RequireMessage &&
		strings.TrimSpace(e.ResponseContains) == "" && e.MaxLatencyMs == 0
}

func ValidateExpectConfig(e *ExpectConfig) error {
	if e == nil {
		return nil
	}
	if e.MinTools < 0 {
		return fmt.Errorf("min_tools 不能为负数")
	}
	lists := map[string][]string{
		"required_tools": e.RequiredTools, "forbidden_tools": e.ForbiddenTools,
		"required_resources": e.RequiredResources, "required_prompts": e.RequiredPrompts,
		"required_skills": e.RequiredSkills,
	}
	for name, list := range lists {
		for i, v := range list {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("%s[%d] 不能为空", name, i)
			}
		}
	}
	return nil
}

// NormalizeExpectConfig 去掉列表项两端空白并清理空值，返回新对象（不改调用方原值）。
func NormalizeExpectConfig(e *ExpectConfig) *ExpectConfig {
	if e == nil {
		return nil
	}
	out := *e
	clean := func(in []string) []string {
		var res []string
		for _, v := range in {
			if s := strings.TrimSpace(v); s != "" {
				res = append(res, s)
			}
		}
		return res
	}
	out.ProtocolVersion = strings.TrimSpace(out.ProtocolVersion)
	out.RequiredTools = clean(out.RequiredTools)
	out.ForbiddenTools = clean(out.ForbiddenTools)
	out.RequiredResources = clean(out.RequiredResources)
	out.RequiredPrompts = clean(out.RequiredPrompts)
	out.RequiredSkills = clean(out.RequiredSkills)
	out.ResponseContains = strings.TrimSpace(out.ResponseContains)
	if out.Empty() {
		return nil
	}
	return &out
}

func VerdictLabel(v string) string {
	switch v {
	case VerdictPass:
		return "通过"
	case VerdictWarn:
		return "警告"
	case VerdictFail:
		return "失败"
	case VerdictUnverified:
		return "未验证"
	}
	return "未测"
}

func VerdictIcon(v string) string {
	switch v {
	case VerdictPass:
		return "✅"
	case VerdictWarn:
		return "⚠️"
	case VerdictFail:
		return "❌"
	case VerdictUnverified:
		return "○"
	}
	return "·"
}

func checkIcon(level string) string {
	switch level {
	case CheckOK:
		return "✅"
	case CheckWarn:
		return "⚠️"
	default:
		return "❌"
	}
}

func ExpectSummary(checks []ExpectCheck) (ok, warn, fail int) {
	for _, c := range checks {
		switch c.Level {
		case CheckOK:
			ok++
		case CheckWarn:
			warn++
		default:
			fail++
		}
	}
	return
}

func computeVerdict(connected bool, checks []ExpectCheck) string {
	if !connected {
		return VerdictFail
	}
	if len(checks) == 0 {
		return VerdictUnverified
	}
	_, warn, fail := ExpectSummary(checks)
	if fail > 0 {
		return VerdictFail
	}
	if warn > 0 {
		return VerdictWarn
	}
	return VerdictPass
}

func addCheck(checks *[]ExpectCheck, rule string, level string, msg string) {
	*checks = append(*checks, ExpectCheck{Rule: rule, Level: level, Message: msg})
}

func applyConnectivityCheck(checks *[]ExpectCheck, connected bool, scope string) {
	if !connected {
		addCheck(checks, "connectivity", CheckFail, scope+"未连通，无法验证期望")
	}
}

func FormatVerdictSection(verdict string, checks []ExpectCheck) string {
	var b strings.Builder
	b.WriteString("\n── 期望校验 ──\n")
	b.WriteString(fmt.Sprintf("判定: %s %s\n", VerdictIcon(verdict), VerdictLabel(verdict)))
	if len(checks) == 0 {
		if verdict == VerdictUnverified {
			b.WriteString("未配置期望：仅完成连通性测试，不视为已验证业务期望。\n")
		}
		return b.String()
	}
	ok, warn, fail := ExpectSummary(checks)
	for _, c := range checks {
		b.WriteString(fmt.Sprintf("  %s [%s] %s\n", checkIcon(c.Level), c.Rule, c.Message))
	}
	b.WriteString(fmt.Sprintf("断言: %d 条（通过 %d / 警告 %d / 失败 %d）\n", len(checks), ok, warn, fail))
	return b.String()
}

// ApplyMCPExpectations 根据 MCP 结果计算断言。无 Expect 且连通时判定为 unverified。
func ApplyMCPExpectations(r *MCPResult, exp *ExpectConfig) {
	if r == nil {
		return
	}
	checks := make([]ExpectCheck, 0)
	applyConnectivityCheck(&checks, r.Connected, "MCP Server")
	if r.Connected {
		hasName := func(list []ToolInfo, target string) bool {
			for _, t := range list {
				if t.Name == target {
					return true
				}
			}
			return false
		}
		if exp != nil {
			if exp.ProtocolVersion != "" {
				if r.NegotiatedVersion == exp.ProtocolVersion {
					addCheck(&checks, "protocol_version", CheckOK, fmt.Sprintf("协商版本 %s 符合期望", r.NegotiatedVersion))
				} else {
					addCheck(&checks, "protocol_version", CheckFail, fmt.Sprintf("期望协商版本 %s，实际 %s", exp.ProtocolVersion, orDash(r.NegotiatedVersion)))
				}
			}
			for _, want := range exp.RequiredTools {
				if hasName(r.Tools, want) {
					addCheck(&checks, "required_tools", CheckOK, fmt.Sprintf("必需工具 %s 已提供", want))
				} else {
					addCheck(&checks, "required_tools", CheckFail, fmt.Sprintf("缺少必需工具 %s", want))
				}
			}
			for _, forbid := range exp.ForbiddenTools {
				if hasName(r.Tools, forbid) {
					addCheck(&checks, "forbidden_tools", CheckFail, fmt.Sprintf("禁止出现的工具 %s 仍然存在", forbid))
				} else {
					addCheck(&checks, "forbidden_tools", CheckOK, fmt.Sprintf("未暴露禁止工具 %s", forbid))
				}
			}
			if exp.MinTools > 0 {
				if len(r.Tools) >= exp.MinTools {
					addCheck(&checks, "min_tools", CheckOK, fmt.Sprintf("工具数量 %d ≥ 期望下限 %d", len(r.Tools), exp.MinTools))
				} else {
					addCheck(&checks, "min_tools", CheckFail, fmt.Sprintf("工具数量 %d < 期望下限 %d", len(r.Tools), exp.MinTools))
				}
			}
			for _, want := range exp.RequiredResources {
				found := false
				for _, res := range r.Resources {
					if res.URI == want || res.Name == want {
						found = true
						break
					}
				}
				if found {
					addCheck(&checks, "required_resources", CheckOK, fmt.Sprintf("必需资源 %s 已提供", want))
				} else {
					addCheck(&checks, "required_resources", CheckFail, fmt.Sprintf("缺少必需资源 %s", want))
				}
			}
			for _, want := range exp.RequiredPrompts {
				found := false
				for _, p := range r.Prompts {
					if p.Name == want {
						found = true
						break
					}
				}
				if found {
					addCheck(&checks, "required_prompts", CheckOK, fmt.Sprintf("必需提示模板 %s 已提供", want))
				} else {
					addCheck(&checks, "required_prompts", CheckFail, fmt.Sprintf("缺少必需提示模板 %s", want))
				}
			}
			if exp.MaxLatencyMs > 0 {
				if r.LatencyMs > exp.MaxLatencyMs {
					addCheck(&checks, "max_latency_ms", CheckWarn, fmt.Sprintf("耗时 %d ms 超过期望上限 %d ms（仅警告）", r.LatencyMs, exp.MaxLatencyMs))
				} else {
					addCheck(&checks, "max_latency_ms", CheckOK, fmt.Sprintf("耗时 %d ms ≤ 期望上限 %d ms", r.LatencyMs, exp.MaxLatencyMs))
				}
			}
		}
	}
	r.Checks = checks
	r.Verdict = computeVerdict(r.Connected, checks)
}

// ApplyA2AExpectations 根据 A2A 测试结果计算断言。
func ApplyA2AExpectations(r *A2AResult, exp *ExpectConfig) {
	if r == nil {
		return
	}
	checks := make([]ExpectCheck, 0)
	applyConnectivityCheck(&checks, r.Connected, "A2A Agent")
	if r.Connected {
		if exp != nil {
			if exp.ProtocolVersion != "" {
				if r.ProtocolVersion == exp.ProtocolVersion {
					addCheck(&checks, "protocol_version", CheckOK, fmt.Sprintf("协议版本 %s 符合期望", r.ProtocolVersion))
				} else {
					addCheck(&checks, "protocol_version", CheckFail, fmt.Sprintf("期望协议版本 %s，实际 %s", exp.ProtocolVersion, orDash(r.ProtocolVersion)))
				}
			}
			for _, want := range exp.RequiredSkills {
				found := false
				for _, s := range r.Skills {
					if s.ID == want || s.Name == want {
						found = true
						break
					}
				}
				if found {
					addCheck(&checks, "required_skills", CheckOK, fmt.Sprintf("必需技能 %s 已声明", want))
				} else {
					addCheck(&checks, "required_skills", CheckFail, fmt.Sprintf("缺少必需技能 %s", want))
				}
			}
			if exp.RequireStreaming {
				switch {
				case !r.StreamingSupported:
					addCheck(&checks, "require_streaming", CheckFail, "Agent Card 未声明 streaming 能力")
				case r.StreamingTest == "":
					addCheck(&checks, "require_streaming", CheckFail, "未执行 message/stream 流式测试")
				case strings.HasPrefix(r.StreamingTest, "失败:"):
					addCheck(&checks, "require_streaming", CheckFail, "流式测试失败: "+strings.TrimSpace(strings.TrimPrefix(r.StreamingTest, "失败:")))
				case len(r.StreamStates) > 0 && a2aStateIsFailure(normalizeA2AState(r.StreamStates[len(r.StreamStates)-1])):
					addCheck(&checks, "require_streaming", CheckFail, fmt.Sprintf("流式任务终态为 %s（失败/取消/拒绝）", r.StreamStates[len(r.StreamStates)-1]))
				case len(r.StreamStates) > 0 && normalizeA2AState(r.StreamStates[len(r.StreamStates)-1]) != "completed":
					addCheck(&checks, "require_streaming", CheckWarn, fmt.Sprintf("流式已建立，但末态为 %s 而非 completed（仅警告）", r.StreamStates[len(r.StreamStates)-1]))
				default:
					if len(r.StreamStates) > 0 {
						addCheck(&checks, "require_streaming", CheckOK, "流式调用成功，状态序列到达 completed")
					} else {
						addCheck(&checks, "require_streaming", CheckOK, "流式调用成功")
					}
				}
			}
			if exp.RequireMessage {
				state := normalizeA2AState(r.TaskState)
				switch {
				case !r.MessageSent:
					addCheck(&checks, "require_message", CheckFail, "message/send 未成功")
				case state != "" && state != "completed":
					if a2aStateIsFailure(state) {
						addCheck(&checks, "require_message", CheckFail, fmt.Sprintf("message/send 返回的任务终态为 %s", r.TaskState))
					} else if a2aStateNeedsExternalAction(state) {
						addCheck(&checks, "require_message", CheckFail, fmt.Sprintf("message/send 返回的任务需要人工处理: %s", r.TaskState))
					} else {
						addCheck(&checks, "require_message", CheckFail, fmt.Sprintf("message/send 返回的任务未完成: %s", r.TaskState))
					}
				default:
					addCheck(&checks, "require_message", CheckOK, "message/send 调用成功")
				}
			}
			if want := strings.TrimSpace(exp.ResponseContains); want != "" {
				switch {
				case !r.MessageSent:
					addCheck(&checks, "response_contains", CheckFail, fmt.Sprintf("期望响应包含 %q，但 message/send 未成功", want))
				case strings.Contains(r.MessageResponse, want):
					addCheck(&checks, "response_contains", CheckOK, fmt.Sprintf("响应包含期望文本 %q", want))
				default:
					addCheck(&checks, "response_contains", CheckFail, fmt.Sprintf("响应不包含 %q；实际响应: %s", want, truncate(orDash(r.MessageResponse), 160)))
				}
			}
			if exp.MaxLatencyMs > 0 {
				if r.LatencyMs > exp.MaxLatencyMs {
					addCheck(&checks, "max_latency_ms", CheckWarn, fmt.Sprintf("耗时 %d ms 超过期望上限 %d ms（仅警告）", r.LatencyMs, exp.MaxLatencyMs))
				} else {
					addCheck(&checks, "max_latency_ms", CheckOK, fmt.Sprintf("耗时 %d ms ≤ 期望上限 %d ms", r.LatencyMs, exp.MaxLatencyMs))
				}
			}
		}
	}
	r.Checks = checks
	r.Verdict = computeVerdict(r.Connected, checks)
}
