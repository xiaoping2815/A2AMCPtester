package main

// Connector 交付包校验器（多规范）
//
// 支持两套规范，通过 Spec 切换：
//   - WorkBuddy  https://open.workbuddy.cn/docs/connector
//   - TA         TeleAgent Connector 第三方开发者对接规范 v1.0
//
// 公共部分（zip 解析、顶层目录剥离、图标基础校验、安全扫描、评分与报告）
// 在本文件；规范差异（字段命名、必填项、枚举、版本字段）在
// connector_workbuddy.go / connector_ta.go 中实现。
//
// 全部在本地解析，不上传任何文件。

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ─── 结果模型 ──────────────────────────────────────────────────────────────

type IssueLevel string

const (
	LevelError IssueLevel = "error" // 阻断提交
	LevelWarn  IssueLevel = "warn"  // 建议修复
	LevelInfo  IssueLevel = "info"  // 提示
)

type ConnectorIssue struct {
	Level  IssueLevel `json:"level"`
	Rule   string     `json:"rule"`   // 规则编号，如 META-01
	Field  string     `json:"field"`  // 涉及字段/文件
	Msg    string     `json:"msg"`    // 问题描述
	Advice string     `json:"advice"` // 修复建议
}

type ConnectorFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// ConnectorSpec 规范类型
type ConnectorSpec string

const (
	SpecWorkBuddy ConnectorSpec = "workbuddy"
	SpecTA        ConnectorSpec = "ta"
)

func (s ConnectorSpec) Label() string {
	switch s {
	case SpecTA:
		return "TeleAgent（TA）"
	case SpecWorkBuddy:
		return "WorkBuddy"
	default:
		return string(s)
	}
}

// NormalizeSpec 归一化外部传入的规范标识
func NormalizeSpec(s string) ConnectorSpec {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ta", "teleagent", "电信":
		return SpecTA
	default:
		return SpecWorkBuddy
	}
}

type ConnectorReport struct {
	OK       bool             `json:"ok"`
	Spec     ConnectorSpec    `json:"spec"`   // 使用的规范
	Score    int              `json:"score"`  // 0-100
	Scheme   string           `json:"scheme"` // mcp / cli / skill-only / unknown
	Source   string           `json:"source"`
	AppName  string           `json:"app_name"`
	Version  string           `json:"version"`
	Files    []ConnectorFile  `json:"files"`
	Issues   []ConnectorIssue `json:"issues"`
	Summary  string           `json:"summary"`
	ZipPath  string           `json:"zip_path"`
	Warnings int              `json:"warnings"`
	Errors   int              `json:"errors"`
}

// specRules 一套规范的全部差异规则，由各规范文件填充
type specRules struct {
	// 中文字段后缀："_zh"（WorkBuddy）或 "_cn"（TA）
	LocaleSuffix string
	// 版本字段名：minWorkbuddyVersion / minTeleagentVersion
	MinVersionField string
	MaxVersionField string
	// 允许的 type 取值
	AllowedTypes []string
	// 允许的 auth_mode 取值（空字符串代表"省略"）
	AllowedAuthModes []string
	// 是否要求 mcpServers 的 key 必须等于 source
	ServerKeyMustEqualSource bool
	// 是否要求 zip 顶层目录名必须等于 source
	DirMustEqualSource bool
	// 是否禁止未在规范中定义的私有字段
	ForbidUnknownFields bool
	// 特性 → 最低版本（版本兼容检查用）
	FeatureMinVersions map[string]string
	// 阻断性的特性集合（未在此集合的特性仅提示）
	StrictFeatures map[string]bool
	// 规范中文名，用于报告
	DisplayName string
}

func rulesFor(spec ConnectorSpec) *specRules {
	if spec == SpecTA {
		return taRules()
	}
	return workbuddyRules()
}

// ─── 入口 ──────────────────────────────────────────────────────────────────

// ValidateConnectorZip 使用默认规范（WorkBuddy）校验
func ValidateConnectorZip(zipPath string) *ConnectorReport {
	return ValidateConnectorZipWithSpec(zipPath, SpecWorkBuddy)
}

// ValidateConnectorZipWithSpec 按指定规范校验一个 Connector 包（zip）。
func ValidateConnectorZipWithSpec(zipPath string, spec ConnectorSpec) *ConnectorReport {
	rep := &ConnectorReport{ZipPath: zipPath, Scheme: "unknown", Spec: spec}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		rep.add(LevelError, "ZIP-00", zipPath, "无法打开 zip 包", err.Error())
		rep.finish()
		return rep
	}
	defer zr.Close()

	// 收集文件（忽略目录与系统垃圾）
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if strings.HasSuffix(name, "/") {
			continue
		}
		base := path.Base(name)
		if base == ".DS_Store" || strings.HasPrefix(base, "._") {
			continue
		}
		rep.Files = append(rep.Files, ConnectorFile{Path: name, Size: int64(f.UncompressedSize64)})
		files[name] = f
	}
	sort.Slice(rep.Files, func(i, j int) bool { return rep.Files[i].Path < rep.Files[j].Path })

	// 解出根目录前缀：zip 可能带一层顶层目录
	root := detectRoot(files)
	if root != "" {
		// 归一化：去掉顶层目录，统一用小写相对路径索引
		norm := map[string]*zip.File{}
		for p, f := range files {
			rel := strings.TrimPrefix(p, root)
			norm[rel] = f
		}
		files = norm
	}

	// 1. 包结构
	metaRaw := readZipJSON(files, "connector-meta.json", rep)
	if metaRaw == nil {
		rep.finish()
		return rep
	}

	rules := rulesFor(spec)

	// 2. 元信息
	meta := validateConnectorMeta(metaRaw, rep, rules)

	// 3. 方案判定
	hasMCP := files["mcp.json"] != nil
	hasCLI := files["cli.json"] != nil
	if hasMCP && hasCLI {
		rep.add(LevelError, "STRUCT-05", "mcp.json / cli.json",
			"同时存在 mcp.json 与 cli.json",
			"一个 Connector 只能选择一种接入方案，请删除其中一个文件")
	} else if hasMCP {
		rep.Scheme = "mcp"
	} else if hasCLI {
		rep.Scheme = "cli"
	} else {
		// TA 规范允许 type: skill-only（纯 Skill，无 MCP/CLI 配置）
		if meta != nil && stringVal(meta, "type") == "skill-only" {
			rep.Scheme = "skill-only"
		} else {
			rep.add(LevelError, "STRUCT-06", "mcp.json / cli.json",
				"缺少连接配置文件",
				"MCP 方案需提供 mcp.json，CLI 方案需提供 cli.json")
		}
	}

	// 与 type 交叉校验
	if meta != nil {
		declared := stringVal(meta, "type")
		if declared == "" {
			declared = "mcp"
		}
		if rep.Scheme != "unknown" && declared != rep.Scheme {
			rep.add(LevelError, "META-09", "type",
				fmt.Sprintf("type 声明为 %q，但实际提供的是 %s 方案配置", declared, rep.Scheme),
				"确保 type 与 mcp.json / cli.json 一致：CLI 方案必须写 \"cli\"")
		}
	}

	// 3.5 目录名必须等于 source（TA 规范）
	if rules.DirMustEqualSource && root != "" && meta != nil {
		dirName := strings.TrimSuffix(root, "/")
		src := stringVal(meta, "source")
		if src != "" && dirName != src {
			rep.add(LevelError, "STRUCT-07", root,
				fmt.Sprintf("zip 顶层目录名 %q 与 source %q 不一致", dirName, src),
				"规范要求提交目录名必须等于 source（如 "+src+"/）")
		}
	}

	// 4. 方案专项校验
	switch rep.Scheme {
	case "mcp":
		validateMCPConfig(files, rep, meta, rules)
	case "cli":
		validateCLIConfig(files, rep, meta, rules)
	case "skill-only":
		// 纯 Skill 包：仅需 skills/ 下至少一个 SKILL.md
		validateSkills(files, rep, rep.Scheme, rules)
	}

	// 5. 图标
	validateIcon(files, rep)

	// 6. Skill（mcp/cli 方案）
	if rep.Scheme != "skill-only" {
		validateSkills(files, rep, rep.Scheme, rules)
	}

	// 7. 安全扫描
	scanSecrets(files, rep)

	// 8. 版本兼容性
	if meta != nil {
		validateVersionCompat(meta, files, rep, rules)
	}

	// 9. 私有字段检查（TA 规范禁止规范外字段）
	if rules.ForbidUnknownFields && meta != nil {
		validateUnknownFields(meta, rep, spec)
	}

	rep.finish()
	return rep
}

// ─── 辅助 ──────────────────────────────────────────────────────────────────

func (r *ConnectorReport) add(level IssueLevel, rule, field, msg, advice string) {
	r.Issues = append(r.Issues, ConnectorIssue{Level: level, Rule: rule, Field: field, Msg: msg, Advice: advice})
}

func (r *ConnectorReport) finish() {
	r.Errors, r.Warnings = 0, 0
	for _, is := range r.Issues {
		switch is.Level {
		case LevelError:
			r.Errors++
		case LevelWarn:
			r.Warnings++
		}
	}
	// 评分：每项错误 -12，每项警告 -4，最低 0
	score := 100 - r.Errors*12 - r.Warnings*4
	if score < 0 {
		score = 0
	}
	r.Score = score
	r.OK = r.Errors == 0
	if r.OK {
		if r.Warnings == 0 {
			r.Summary = "✅ 全部检查通过，可以提交审核"
		} else {
			r.Summary = fmt.Sprintf("✅ 无阻断性问题，但有 %d 条建议修复", r.Warnings)
		}
	} else {
		r.Summary = fmt.Sprintf("❌ 发现 %d 个阻断性问题，需修复后再提交", r.Errors)
	}
}

func detectRoot(files map[string]*zip.File) string {
	// 若所有文件都在同一个顶层目录下，返回该目录前缀
	var first string
	for p := range files {
		if i := strings.Index(p, "/"); i > 0 {
			top := p[:i+1]
			if first == "" {
				first = top
			} else if first != top {
				return ""
			}
		} else {
			return "" // 有根级文件，不剥离
		}
	}
	return first
}

func readZipFile(files map[string]*zip.File, name string) ([]byte, bool) {
	f, ok := files[name]
	if !ok {
		return nil, false
	}
	rc, err := f.Open()
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 8<<20))
	if err != nil {
		return nil, false
	}
	return b, true
}

func readZipJSON(files map[string]*zip.File, name string, rep *ConnectorReport) map[string]interface{} {
	raw, ok := readZipFile(files, name)
	if !ok {
		rep.add(LevelError, "STRUCT-01", name, "缺少 "+name, "Connector 包根目录必须包含 "+name)
		return nil
	}
	var m map[string]interface{}
	if err := json.Unmarshal(stripBOM(raw), &m); err != nil {
		rep.add(LevelError, "STRUCT-02", name,
			name+" 不是合法 JSON",
			"检查 JSON 语法："+err.Error())
		return nil
	}
	return m
}

func stringVal(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func stringSlice(m map[string]interface{}, key string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func objVal(m map[string]interface{}, key string) map[string]interface{} {
	if m == nil {
		return nil
	}
	if v, ok := m[key].(map[string]interface{}); ok {
		return v
	}
	return nil
}

// ─── 1. connector-meta.json ───────────────────────────────────────────────

var kebabRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var sourceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var semverRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

func validateConnectorMeta(meta map[string]interface{}, rep *ConnectorReport, rules *specRules) map[string]interface{} {
	rep.AppName = stringVal(meta, "name")
	rep.Source = stringVal(meta, "source")
	rep.Version = stringVal(meta, "version")

	// 只校验「字段是否存在且类型为字符串」，内容允许为空
	// （按产品口径：做格式校验，字段内容允许为空）
	stringFields := []struct{ field, desc string }{
		{"name", "显示名称"},
		{"description", "默认描述"},
		{"source", "Connector 唯一标识"},
	}
	// 中文字段名按规范前缀拼接（WorkBuddy: _zh，TA: _cn）
	suffix := rules.LocaleSuffix
	if suffix != "" {
		stringFields = append(stringFields,
			struct{ field, desc string }{"name" + suffix, "中文显示名称"},
			struct{ field, desc string }{"description" + suffix, "中文描述"},
		)
	}
	for _, sf := range stringFields {
		v, exists := meta[sf.field]
		if !exists {
			rep.add(LevelError, "META-01", sf.field, "缺少字段 "+sf.field+"（"+sf.desc+"）",
				"在 connector-meta.json 中补充 "+sf.field+"，内容可为空")
			continue
		}
		if _, ok := v.(string); !ok {
			rep.add(LevelError, "META-01", sf.field,
				"字段 "+sf.field+" 类型应为 string",
				"改为字符串类型")
		}
	}

	// 规范的英文标示字段（WorkBuddy 用 name_en/description_en，TA 用 name/description 本身）
	if rep.Spec == SpecWorkBuddy {
		for _, f := range []string{"name_en", "description_en"} {
			v, exists := meta[f]
			if !exists {
				rep.add(LevelError, "META-01", f, "缺少字段 "+f,
					"在 connector-meta.json 中补充 "+f+"，内容可为空")
				continue
			}
			if _, ok := v.(string); !ok {
				rep.add(LevelError, "META-01", f, "字段 "+f+" 类型应为 string", "改为字符串类型")
			}
		}
	}

	// source 命名规范（仅在非空时校验格式）
	if src := stringVal(meta, "source"); src != "" {
		if !sourceRe.MatchString(src) {
			rep.add(LevelError, "META-02", "source",
				fmt.Sprintf("source %q 不符合命名规范", src),
				"仅允许小写字母、数字、连字符(-)和下划线(_)，且不能以符号开头")
		}
		if len(src) > 64 {
			rep.add(LevelWarn, "META-02", "source", "source 过长（>64 字符）", "建议保持简短，与产品名对应")
		}
	}

	// name 长度（仅在非空时校验）
	if n := stringVal(meta, "name"); n != "" {
		cnt := len([]rune(n))
		if cnt < 2 || cnt > 20 {
			rep.add(LevelWarn, "META-03", "name",
				fmt.Sprintf("name 长度 %d 字符，规范建议 2~20", cnt),
				"调整为 2~20 个字符，简明扼要")
		}
	}

	// description 长度：仅提示，不阻断（内容允许为空）
	descFields := []string{"description"}
	if suffix != "" {
		descFields = append(descFields, "description"+suffix)
	}
	for _, f := range descFields {
		if d := stringVal(meta, f); d != "" {
			cnt := len([]rune(d))
			if cnt < 20 || cnt > 100 {
				rep.add(LevelInfo, "META-04", f,
					fmt.Sprintf("%s 长度 %d 字符，规范建议 20~100", f, cnt),
					"说明核心功能，控制在 20~100 字符")
			}
		}
	}

	// examples：只校验类型（数组）与元素类型（字符串），允许为空数组
	// WorkBuddy 用 examples_zh / examples_en；TA 用 examples / examples_cn
	var exKeys []string
	if rep.Spec == SpecTA {
		exKeys = []string{"examples", "examples_cn"}
	} else {
		exKeys = []string{"examples_zh", "examples_en"}
	}
	for _, key := range exKeys {
		v, exists := meta[key]
		if !exists {
			// TA 规范要求 examples 必填；WorkBuddy 侧降为可选
			if rep.Spec == SpecTA {
				rep.add(LevelError, "META-05", key, "缺少字段 "+key,
					"补充该字段，可为空数组")
			}
			continue
		}
		arr, ok := v.([]interface{})
		if !ok {
			rep.add(LevelError, "META-05", key,
				key+" 类型应为数组",
				"改为字符串数组，如 [\"示例一\", \"示例二\"]")
			continue
		}
		for i, el := range arr {
			if _, ok := el.(string); !ok {
				rep.add(LevelError, "META-05", fmt.Sprintf("%s[%d]", key, i),
					"数组元素类型应为 string", "改为字符串")
			}
		}
		if len(arr) > 5 {
			rep.add(LevelInfo, "META-05", key,
				fmt.Sprintf("%s 有 %d 个示例，规范建议 2~5 个", key, len(arr)),
				"精简到 5 个以内")
		}
	}

	// 多语言字段禁止写成对象（TA 规范明确禁止，会导致老客户端渲染失败）
	if rep.Spec == SpecTA {
		for _, base := range []string{"name", "description", "title", "docLabel"} {
			if v, exists := meta[base]; exists {
				if _, isObj := v.(map[string]interface{}); isObj {
					rep.add(LevelError, "META-10", base,
						"字段 "+base+" 被写成了对象",
						"多语言请用 "+base+"（英文）+ "+base+"_cn（中文）平行字段，禁止对象写法")
				}
			}
		}
	}

	// version 语义化（未填写不报错，允许为空）
	if v := stringVal(meta, "version"); v != "" {
		if !semverRe.MatchString(v) {
			rep.add(LevelWarn, "META-06", "version",
				fmt.Sprintf("version %q 不是语义化版本号", v),
				"使用 x.y.z 格式，如 \"1.0.0\"")
		}
	}

	// auth_mode 取值
	if am := stringVal(meta, "auth_mode"); am != "" {
		allowed := false
		for _, a := range rules.AllowedAuthModes {
			if am == a {
				allowed = true
			}
		}
		if !allowed {
			hint := "仅支持省略（无需认证）、\"server-side\"、\"token\""
			if rep.Spec == SpecTA {
				hint = "仅支持省略（走 MCP 原生 OAuth / 无认证）或 \"token\"；TA 规范不使用 server-side"
			}
			rep.add(LevelError, "META-07", "auth_mode",
				fmt.Sprintf("auth_mode %q 非法", am), hint)
		}
	}

	// type 取值
	if t := stringVal(meta, "type"); t != "" {
		allowed := false
		for _, a := range rules.AllowedTypes {
			if t == a {
				allowed = true
			}
		}
		if !allowed {
			rep.add(LevelError, "META-08", "type",
				fmt.Sprintf("type %q 非法", t),
				"仅支持 "+strings.Join(rules.AllowedTypes, " / "))
		}
	}

	// TA 规范：server_auth 不属于本规范，出现即提示移除
	if rep.Spec == SpecTA {
		if _, exists := meta["server_auth"]; exists {
			rep.add(LevelWarn, "META-11", "server_auth",
				"server_auth 是 WorkBuddy 规范的字段，TA 规范不使用",
				"TA 规范下 OAuth 由客户端内置 OAuth Manager 处理，无需声明 server_auth；如按 TA 提交请移除该字段")
		}
	}

	return meta
}

// ─── 2. mcp.json ──────────────────────────────────────────────────────────

func validateMCPConfig(files map[string]*zip.File, rep *ConnectorReport, meta map[string]interface{}, rules *specRules) {
	raw := readZipJSON(files, "mcp.json", rep)
	if raw == nil {
		return
	}
	servers := objVal(raw, "mcpServers")
	if servers == nil || len(servers) == 0 {
		rep.add(LevelError, "MCP-01", "mcpServers", "mcp.json 缺少 mcpServers 配置",
			"按规范填写 mcpServers，且只能包含一个 Server")
		return
	}
	if len(servers) > 1 {
		names := make([]string, 0, len(servers))
		for k := range servers {
			names = append(names, k)
		}
		sort.Strings(names)
		rep.add(LevelError, "MCP-02", "mcpServers",
			fmt.Sprintf("配置了 %d 个 Server（%s），规范要求只能有一个", len(servers), strings.Join(names, ", ")),
			"系统只读取第一个配置；请拆分为多个 Connector，或删除多余配置")
	}

	for key, v := range servers {
		cfg, ok := v.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "MCP-03", key, "Server 配置不是对象", "检查 mcp.json 结构")
			continue
		}
		// key 命名
		if !kebabRe.MatchString(key) {
			rep.add(LevelWarn, "MCP-04", key,
				fmt.Sprintf("Server key %q 不是 kebab-case", key),
				"建议与 source 一致，使用小写字母和连字符")
		}
		// TA 规范要求 mcpServers 的 key 必须等于 source
		if rules.ServerKeyMustEqualSource && meta != nil {
			if src := stringVal(meta, "source"); src != "" && key != src {
				rep.add(LevelError, "MCP-11", key,
					fmt.Sprintf("Server key %q 与 source %q 不一致", key, src),
					"TA 规范要求 MCP Server key 必须与 source 完全一致")
			}
		}

		typ := stringVal(cfg, "type")
		urlStr := stringVal(cfg, "url")
		cmd := stringVal(cfg, "command")

		// 字段类型校验（存在则必须是 string）
		for _, f := range []string{"type", "url", "command"} {
			if v, exists := cfg[f]; exists {
				if _, ok := v.(string); !ok {
					rep.add(LevelError, "MCP-03", key+"."+f, f+" 类型应为 string", "改为字符串")
				}
			}
		}
		if v, exists := cfg["args"]; exists {
			if _, ok := v.([]interface{}); !ok {
				rep.add(LevelError, "MCP-03", key+".args", "args 类型应为数组", "改为字符串数组")
			}
		}
		if v, exists := cfg["headers"]; exists {
			if _, ok := v.(map[string]interface{}); !ok {
				rep.add(LevelError, "MCP-03", key+".headers", "headers 类型应为对象", "改为键值对对象")
			}
		}
		if v, exists := cfg["env"]; exists {
			if _, ok := v.(map[string]interface{}); !ok {
				rep.add(LevelError, "MCP-03", key+".env", "env 类型应为对象", "改为键值对对象")
			}
		}

		// 传输类型判定：只校验 type 取值与「是否声明」的格式要求
		switch typ {
		case "sse", "streamableHttp":
			// url 键必须存在（内容允许为空）
			if _, exists := cfg["url"]; !exists {
				rep.add(LevelError, "MCP-05", key+".url", typ+" 类型需声明 url 字段",
					"补充 url 字段，内容可为空")
			}
		case "stdio":
			if _, exists := cfg["command"]; !exists {
				rep.add(LevelError, "MCP-06", key+".command", "stdio 类型需声明 command 字段",
					"补充 command 字段，内容可为空")
			}
		case "":
			rep.add(LevelError, "MCP-07", key,
				"缺少 type 字段",
				"显式声明 type：sse / streamableHttp / stdio")
		default:
			rep.add(LevelError, "MCP-07", key+".type",
				fmt.Sprintf("type %q 非法", typ),
				"仅支持 sse / streamableHttp / stdio")
		}

		// URL 协议格式（非空时校验）
		if urlStr != "" {
			if strings.HasPrefix(urlStr, "http://") {
				rep.add(LevelError, "MCP-08", key+".url",
					"远程 MCP 地址使用了 http://",
					"生产环境必须使用 HTTPS（规范安全要求）")
			} else if !strings.Contains(urlStr, "${") &&
				!strings.HasPrefix(urlStr, "https://") {
				rep.add(LevelWarn, "MCP-08", key+".url",
					"URL 既非 HTTPS 也未使用变量占位符",
					"确认是否为本地调试地址；生产环境需 HTTPS")
			}
		}

		// stdio 用 npx/node 时建议声明 runtime（提示）
		if typ == "stdio" && (cmd == "npx" || cmd == "node" || cmd == "npm") && objVal(cfg, "runtime") == nil {
			rep.add(LevelInfo, "MCP-09", key+".runtime",
				"stdio 通过 "+cmd+" 启动但未声明 runtime",
				"声明 \"runtime\": {\"type\":\"node\"} 可让客户端托管 Node 运行时（v5.0.0+）")
		}

		// timeout 类型与范围（提示）
		if v, exists := cfg["timeout"]; exists {
			tv, ok := v.(float64)
			if !ok {
				rep.add(LevelError, "MCP-10", key+".timeout", "timeout 类型应为数字", "改为毫秒数，如 30000")
			} else if tv < 1000 || tv > 300000 {
				rep.add(LevelInfo, "MCP-10", key+".timeout",
					fmt.Sprintf("timeout=%v ms 超出常见范围", tv), "建议 30000 左右")
			}
		}
	}

	// token 模式：占位符与 token-schema 一致性
	if stringVal(meta, "auth_mode") == "token" {
		validateTokenMode(files, rep, raw, rules)
	}

	// server-side 模式：server_auth 校验（仅 WorkBuddy 规范使用该字段）
	if stringVal(meta, "auth_mode") == "server-side" {
		validateServerAuth(meta, rep, raw)
	}
}

// ─── 3. token 模式 ────────────────────────────────────────────────────────

var placeholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func validateTokenMode(files map[string]*zip.File, rep *ConnectorReport, mcpRaw map[string]interface{}, rules *specRules) {
	schema := readZipJSON(files, "token-schema.json", rep)
	if schema == nil {
		return
	}

	// 顶层字段：只校验是否存在与类型，内容允许为空
	for _, f := range []string{"title", "description", "fields"} {
		v, exists := schema[f]
		if !exists {
			rep.add(LevelError, "TOK-01", "token-schema.json."+f,
				"token-schema.json 缺少字段 "+f,
				"按规范补充 title / description / fields，内容可为空")
			continue
		}
		if f == "fields" {
			if _, ok := v.([]interface{}); !ok {
				rep.add(LevelError, "TOK-01", "token-schema.json.fields",
					"fields 类型应为数组", "改为数组，如 [{...}]")
			}
		} else if _, ok := v.(string); !ok {
			rep.add(LevelError, "TOK-01", "token-schema.json."+f,
				f+" 类型应为 string", "改为字符串类型")
		}
	}

	// fields 校验：只检查结构与类型
	keys := map[string]bool{}
	if rawFields, ok := schema["fields"].([]interface{}); ok {
		for i, rf := range rawFields {
			fd, ok := rf.(map[string]interface{})
			if !ok {
				rep.add(LevelError, "TOK-02", fmt.Sprintf("fields[%d]", i),
					"数组元素应为对象", "按规范提供 {\"key\":...} 结构")
				continue
			}
			key := stringVal(fd, "key")
			typ := stringVal(fd, "type")
			where := fmt.Sprintf("fields[%d]", i)

			// key 存在且为字符串；内容允许为空
			if v, exists := fd["key"]; !exists {
				rep.add(LevelError, "TOK-03", where+".key", "字段缺少 key",
					"补充 key，需与 mcp.json 的 ${VAR} 一致")
			} else if _, ok := v.(string); !ok {
				rep.add(LevelError, "TOK-03", where+".key", "key 类型应为 string", "改为字符串")
			} else if key != "" {
				keys[key] = true // 仅非空 key 参与占位符比对
			}

			// label 存在时校验类型
			if v, exists := fd["label"]; exists {
				if _, ok := v.(string); !ok {
					rep.add(LevelWarn, "TOK-03", where+".label", "label 类型应为 string", "改为字符串")
				}
			}

			// type 取值
			if typ != "text" && typ != "password" {
				if typ == "" {
					rep.add(LevelError, "TOK-04", where+".type", "缺少 type 字段",
						"必填，取值 \"text\" 或 \"password\"")
				} else {
					rep.add(LevelError, "TOK-04", where+".type",
						fmt.Sprintf("type %q 非法", typ), "仅支持 \"text\" 或 \"password\"")
				}
			}

			// required 存在时校验类型
			if v, exists := fd["required"]; exists {
				if _, ok := v.(bool); !ok {
					rep.add(LevelWarn, "TOK-05", where+".required", "required 类型应为布尔值", "改为 true / false")
				}
			}

			// 敏感字段应为 password（安全要求，属格式规则）
			if typ == "text" {
				lower := strings.ToLower(key + " " + stringVal(fd, "label"))
				if strings.Contains(lower, "token") || strings.Contains(lower, "secret") ||
					strings.Contains(lower, "password") || strings.Contains(lower, "key") {
					rep.add(LevelError, "TOK-06", where+".type",
						fmt.Sprintf("疑似敏感字段 %q 使用了 text 类型", key),
						"敏感凭证必须使用 \"password\" 类型（规范安全要求）")
				}
			}
		}
	}

	// 跨文件一致性：mcp.json 的 ${VAR} 必须在 fields 中定义
	if mcpRaw != nil {
		if servers := objVal(mcpRaw, "mcpServers"); servers != nil {
			for key, v := range servers {
				cfg, ok := v.(map[string]interface{})
				if !ok {
					continue
				}
				blob, _ := json.Marshal(cfg)
				for _, m := range placeholderRe.FindAllStringSubmatch(string(blob), -1) {
					varName := m[1]
					if !keys[varName] {
						rep.add(LevelError, "TOK-07", key,
							fmt.Sprintf("mcp.json 引用了 ${%s}，但 token-schema.json 的 fields 未定义该 key", varName),
							"在 token-schema.json 补充 key 为 "+varName+" 的字段，或修正占位符名称（区分大小写）")
					}
				}
			}
		}
	}

	// 未被引用的字段（提示）
	if len(keys) > 0 && mcpRaw != nil {
		blob, _ := json.Marshal(mcpRaw)
		used := map[string]bool{}
		for _, m := range placeholderRe.FindAllStringSubmatch(string(blob), -1) {
			used[m[1]] = true
		}
		for k := range keys {
			if !used[k] {
				rep.add(LevelInfo, "TOK-08", "token-schema.json."+k,
					fmt.Sprintf("字段 %q 在 mcp.json 中未被引用", k),
					"确认该字段是否需要注入；赋权后才能被使用")
			}
		}
	}
}

// ─── 4. server_auth ───────────────────────────────────────────────────────

func validateServerAuth(meta map[string]interface{}, rep *ConnectorReport, mcpRaw map[string]interface{}) {
	sa := objVal(meta, "server_auth")
	if sa == nil {
		rep.add(LevelError, "SA-01", "server_auth",
			"auth_mode 为 server-side 但缺少 server_auth 配置",
			"在 connector-meta.json 提供 server_auth 字段")
		return
	}
	authType := stringVal(sa, "auth_type")
	if authType != "mcp_oauth" && authType != "oauth2_code" {
		msg := fmt.Sprintf("auth_type %q 非法", authType)
		if authType == "" {
			msg = "缺少 auth_type 字段"
		}
		rep.add(LevelError, "SA-02", "server_auth.auth_type", msg,
			"动态注册填 \"mcp_oauth\"，预注册填 \"oauth2_code\"")
		return
	}

	data := objVal(sa, "data")
	if data == nil {
		rep.add(LevelError, "SA-03", "server_auth.data", "缺少 data 字段", "按规范填写 data 对象，内容可为空")
		return
	}

	// 禁止填写系统维护字段
	for _, f := range []string{"scope", "owner_id", "status", "capabilities", "version"} {
		if _, ok := data[f]; ok {
			rep.add(LevelWarn, "SA-04", "server_auth.data."+f,
				"不应填写 "+f+"（由 WorkBuddy 侧维护）", "移除该字段")
		}
	}

	if authType == "mcp_oauth" {
		mo := objVal(data, "mcp_oauth")
		if mo == nil {
			rep.add(LevelError, "SA-05", "server_auth.data.mcp_oauth",
				"mcp_oauth 模式缺少 data.mcp_oauth 字段", "补充 mcp_oauth 对象，内容可为空")
			return
		}
		su := stringVal(mo, "server_url")
		if _, exists := mo["server_url"]; !exists {
			rep.add(LevelError, "SA-05", "server_auth.data.mcp_oauth.server_url",
				"缺少 server_url 字段", "补充 server_url 字段，内容可为空")
		} else if strings.HasPrefix(su, "http://") {
			rep.add(LevelError, "SA-06", "server_auth.data.mcp_oauth.server_url",
				"server_url 使用了 http://", "所有 OAuth 端点强制 HTTPS")
		}
		// 与 mcp.json 的 url 一致性
		if mcpRaw != nil {
			if servers := objVal(mcpRaw, "mcpServers"); servers != nil && su != "" {
				for _, v := range servers {
					if cfg, ok := v.(map[string]interface{}); ok {
						if u := stringVal(cfg, "url"); u != "" && !strings.Contains(u, "${") && u != su {
							rep.add(LevelInfo, "SA-07", "server_auth.data.mcp_oauth.server_url",
								fmt.Sprintf("server_url (%s) 与 mcp.json 的 url (%s) 不一致", su, u),
								"通常应保持一致，否则元数据发现可能失败")
						}
					}
				}
			}
		}
		// 不应填写动态注册回写字段
		for _, f := range []string{"client_id", "client_secret", "redirect_uri"} {
			if _, ok := mo[f]; ok {
				rep.add(LevelWarn, "SA-08", "server_auth.data.mcp_oauth."+f,
					"不应填写 "+f+"（由系统动态注册后回写）", "移除该字段")
			}
		}
	} else {
		o2 := objVal(data, "oauth2")
		if o2 == nil {
			rep.add(LevelError, "SA-09", "server_auth.data.oauth2",
				"oauth2_code 模式缺少 data.oauth2 字段", "补充 oauth2 对象，内容可为空")
			return
		}
		// 只校验字段是否声明（内容允许为空）
		for _, f := range []string{"client_id", "client_secret", "auth_url", "token_url"} {
			if _, exists := o2[f]; !exists {
				rep.add(LevelError, "SA-09", "server_auth.data.oauth2."+f,
					"oauth2 缺少字段 "+f, "补充该字段，内容可为空")
			}
		}
		// 端点协议格式（非空时校验）
		for _, f := range []string{"auth_url", "token_url"} {
			if u := stringVal(o2, f); strings.HasPrefix(u, "http://") {
				rep.add(LevelError, "SA-10", "server_auth.data.oauth2."+f,
					f+" 使用了 http://", "授权端点强制 HTTPS")
			}
		}
		// provider_config：预注册必需
		pc := objVal(data, "provider_config")
		if pc == nil {
			rep.add(LevelError, "SA-11", "server_auth.data.provider_config",
				"缺少 provider_config 字段", "预注册模式需提供该对象，内容可为空")
		} else {
			for _, f := range []string{"auth_type", "authorize_url", "token_endpoint"} {
				if _, exists := pc[f]; !exists {
					rep.add(LevelError, "SA-11", "server_auth.data.provider_config."+f,
						"provider_config 缺少字段 "+f, "补充该字段，内容可为空")
				}
			}
			// 枚举取值校验
			if m := stringVal(pc, "token_auth_method"); m != "" && m != "body" && m != "basic_auth" {
				rep.add(LevelError, "SA-12", "server_auth.data.provider_config.token_auth_method",
					fmt.Sprintf("token_auth_method %q 非法", m), "仅支持 \"body\" 或 \"basic_auth\"")
			}
			if m := stringVal(pc, "refresh_auth_method"); m != "" && m != "body" && m != "basic_auth" {
				rep.add(LevelError, "SA-12", "server_auth.data.provider_config.refresh_auth_method",
					fmt.Sprintf("refresh_auth_method %q 非法", m), "仅支持 \"body\" 或 \"basic_auth\"")
			}
		}
	}
}

// ─── 5. cli.json ──────────────────────────────────────────────────────────

var platforms = []string{"darwin", "linux", "win32"}

func validateCLIConfig(files map[string]*zip.File, rep *ConnectorReport, meta map[string]interface{}, rules *specRules) {
	raw := readZipJSON(files, "cli.json", rep)
	if raw == nil {
		return
	}

	// 必须声明 type: cli
	if t := stringVal(meta, "type"); t != "cli" {
		rep.add(LevelError, "CLI-01", "connector-meta.json.type",
			"CLI 方案的 connector-meta.json 必须设置 \"type\": \"cli\"",
			"补充 type 字段")
	}

	// init / status / unAuth 各平台命令
	checkPlatformCommands(raw, "init", "CLI-02", true, rep)
	checkPlatformCommands(raw, "status", "CLI-03", true, rep)
	checkPlatformCommands(raw, "unAuth", "CLI-04", true, rep)

	// auth：可选，可为对象或数组（多步）；只校验结构
	switch a := raw["auth"].(type) {
	case map[string]interface{}:
		for _, p := range platforms {
			v, exists := a[p]
			if !exists {
				rep.add(LevelError, "CLI-05", "auth."+p, "auth 缺少平台字段 "+p,
					"补充该平台字段，内容可为空（无认证需求可省略整个 auth）")
				continue
			}
			if _, ok := v.(string); !ok {
				rep.add(LevelError, "CLI-05", "auth."+p, "auth."+p+" 类型应为 string", "改为字符串")
			}
		}
	case []interface{}:
		if len(a) == 0 {
			rep.add(LevelWarn, "CLI-05", "auth", "auth 数组为空", "移除该字段或补充步骤")
		}
		for i, st := range a {
			step, ok := st.(map[string]interface{})
			if !ok {
				rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d]", i), "数组元素应为对象", "按规范提供命令对象")
				continue
			}
			cmdObj := objVal(step, "command")
			if cmdObj == nil {
				rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d].command", i),
					"多步认证缺少 command", "按规范提供 command 平台命令对象")
				continue
			}
			for _, p := range platforms {
				v, exists := cmdObj[p]
				if !exists {
					rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d].command.%s", i, p),
						"多步认证缺少平台字段 "+p, "补充该平台字段，内容可为空")
					continue
				}
				if _, ok := v.(string); !ok {
					rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d].command.%s", i, p),
						"类型应为 string", "改为字符串")
				}
			}
			// skipIf 存在时校验类型
			if v, exists := step["skipIf"]; exists {
				if _, ok := v.(map[string]interface{}); !ok {
					rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d].skipIf", i),
						"skipIf 类型应为对象", "改为 {darwin,linux,win32} 形式")
				}
			}
		}
		isMulti("cli.authMultiStep", rep)
	case nil:
		// 无 auth：合法（无需认证）
	default:
		rep.add(LevelError, "CLI-05", "auth", "auth 必须是平台命令对象或数组", "检查 cli.json 结构")
	}

	// statusMatch / statusMatchJson 互斥
	sm := stringVal(raw, "statusMatch")
	if raw["statusMatchJson"] != nil {
		if objVal(raw, "statusMatchJson") == nil {
			rep.add(LevelError, "CLI-06", "statusMatchJson", "statusMatchJson 必须是对象",
				"格式如 {\"status\":\"ok\"}")
		}
		if sm != "" {
			rep.add(LevelError, "CLI-06", "statusMatch",
				"statusMatch 与 statusMatchJson 不能同时配置", "二者互斥，保留一个")
		}
		isMulti("cli.statusMatchJson", rep)
	}

	// statusMatch 正则合法性
	if sm != "" {
		if _, err := regexp.Compile(sm); err != nil {
			rep.add(LevelError, "CLI-07", "statusMatch",
				"statusMatch 不是合法正则", err.Error())
		}
	}

	// authQrModal 与 authDeviceFlow 互斥
	if b, ok := raw["authQrModal"].(bool); ok && b {
		if objVal(raw, "authDeviceFlow") != nil {
			rep.add(LevelError, "CLI-08", "authQrModal",
				"authQrModal 与 authDeviceFlow 互斥", "二者只能选一个")
		}
	}

	// authDeviceFlow 校验
	if df := objVal(raw, "authDeviceFlow"); df != nil {
		isMulti("cli.authDeviceFlow", rep)
		uri := stringVal(df, "uriPattern")
		if uri == "" {
			rep.add(LevelError, "CLI-09", "authDeviceFlow.uriPattern",
				"缺少 uriPattern", "提供从 stdout 提取 verification URL 的正则")
		} else if _, err := regexp.Compile(uri); err != nil {
			rep.add(LevelError, "CLI-09", "authDeviceFlow.uriPattern",
				"uriPattern 不是合法正则", err.Error())
		}
		if cp := stringVal(df, "codePattern"); cp != "" {
			if _, err := regexp.Compile(cp); err != nil {
				rep.add(LevelError, "CLI-09", "authDeviceFlow.codePattern",
					"codePattern 不是合法正则", err.Error())
			}
		}
	}

	// runtime 校验
	if rt := objVal(raw, "runtime"); rt != nil {
		isMulti("cli.runtime", rep)
		t := stringVal(rt, "type")
		if t != "node" && t != "python" {
			rep.add(LevelError, "CLI-10", "runtime.type",
				fmt.Sprintf("runtime.type %q 非法", t), "仅支持 \"node\" 或 \"python\"")
		}
		if t == "python" {
			isMulti("cli.python", rep)
		}
	}

	// env 校验（不应硬编码客户端目录）
	if env := objVal(raw, "env"); env != nil {
		isMulti("cli.env", rep)
		for k, v := range env {
			if s, ok := v.(string); ok {
				if strings.Contains(s, ".workbuddy") || strings.Contains(s, ".codebuddy") {
					rep.add(LevelError, "CLI-11", "env."+k,
						"env 中硬编码了 WorkBuddy 客户端目录",
						"客户端目录会随版本调整，请改用 $HOME 拼接 CLI 自己管理的路径")
				}
			}
		}
	}

	// versionCheck 校验（只校验结构）
	if vc := objVal(raw, "versionCheck"); vc != nil {
		isMulti("cli.versionCheck", rep)
		cmd := objVal(vc, "command")
		if cmd == nil {
			rep.add(LevelError, "CLI-12", "versionCheck.command", "缺少 command 字段", "提供 command 对象，内容可为空")
		} else {
			for _, p := range platforms {
				v, exists := cmd[p]
				if !exists {
					rep.add(LevelError, "CLI-12", "versionCheck.command."+p, "缺少平台字段 "+p,
						"补充该字段，内容可为空")
					continue
				}
				if _, ok := v.(string); !ok {
					rep.add(LevelError, "CLI-12", "versionCheck.command."+p, "类型应为 string", "改为字符串")
				}
			}
		}
		if _, exists := vc["minVersion"]; !exists {
			rep.add(LevelError, "CLI-12", "versionCheck.minVersion", "缺少 minVersion 字段",
				"补充该字段，内容可为空")
		}
		if vp := stringVal(vc, "versionPattern"); vp != "" {
			if _, err := regexp.Compile(vp); err != nil {
				rep.add(LevelError, "CLI-12", "versionCheck.versionPattern", "versionPattern 不是合法正则", err.Error())
			}
		}
	}

	// authUrlDomain 域名格式
	if d := stringVal(raw, "authUrlDomain"); d != "" {
		if strings.HasPrefix(d, "http://") || strings.HasPrefix(d, "https://") {
			rep.add(LevelWarn, "CLI-13", "authUrlDomain",
				"authUrlDomain 应只填域名，不含协议",
				"改为如 \"meeting.tencent.com\"")
		}
	}

	// npmRegistry 仅在 node runtime 下生效
	if (stringVal(raw, "npmRegistry") != "" || raw["npmRegistries"] != nil) && objVal(raw, "runtime") == nil {
		isMulti("cli.runtime", rep)
		rep.add(LevelWarn, "CLI-14", "npmRegistry",
			"配置了 npm 镜像但未声明 runtime",
			"npmRegistry / npmRegistries 仅在 runtime.type=\"node\" 时生效")
	}
}

// checkPlatformCommands 校验平台命令字段的结构（不校验命令内容是否为空）
func checkPlatformCommands(cfg map[string]interface{}, field, rule string, required bool, rep *ConnectorReport) {
	obj := objVal(cfg, field)
	if obj == nil {
		if _, exists := cfg[field]; exists {
			rep.add(LevelError, rule, field, field+" 类型应为对象", "改为 {darwin,linux,win32} 形式的对象")
			return
		}
		if required {
			rep.add(LevelError, rule, field, "缺少 "+field+" 字段", "按规范补充，内容可为空")
		}
		return
	}
	// 只校验各平台键存在且为字符串
	for _, p := range platforms {
		v, exists := obj[p]
		if !exists {
			if required {
				rep.add(LevelError, rule, field+"."+p, field+" 缺少平台字段 "+p,
					"补充 "+p+" 字段，内容可为空")
			}
			continue
		}
		if _, ok := v.(string); !ok {
			rep.add(LevelError, rule, field+"."+p, field+"."+p+" 类型应为 string", "改为字符串")
		}
	}
}

// 记录使用的特性，用于版本兼容性检查
var usedFeatures = map[string]bool{}

func isMulti(feature string, rep *ConnectorReport) { usedFeatures[feature] = true }

// ─── 6. 图标 ──────────────────────────────────────────────────────────────

func validateIcon(files map[string]*zip.File, rep *ConnectorReport) {
	var found string
	for _, name := range []string{"icon.svg", "icon.png", "icon.jpg"} {
		if files[name] != nil {
			found = name
			break
		}
	}
	if found == "" {
		rep.add(LevelError, "ICON-01", "icon.svg / icon.png",
			"缺少图标文件", "在包根目录提供 icon.svg 或 icon.png（建议 64×64，透明背景）")
		return
	}
	if found == "icon.svg" {
		raw, ok := readZipFile(files, found)
		if ok {
			if len(raw) < 100 {
				rep.add(LevelWarn, "ICON-02", found, "SVG 内容过小，可能不是有效图标", "确认文件完整")
			}
			if !strings.Contains(string(raw), "<svg") {
				rep.add(LevelError, "ICON-02", found, "文件不含 <svg> 标签", "确认是有效的 SVG 文件")
			}
		}
	} else {
		size := int64(files[found].UncompressedSize64)
		if size < 1024 {
			rep.add(LevelWarn, "ICON-03", found,
				fmt.Sprintf("图片仅 %d 字节，可能分辨率过低", size), "建议使用 64×64 以上的清晰图标")
		}
	}
}

// ─── 7. SKILL.md ──────────────────────────────────────────────────────────

func validateSkills(files map[string]*zip.File, rep *ConnectorReport, scheme string, rules *specRules) {
	var skillPaths []string
	for p := range files {
		if strings.HasPrefix(p, "skills/") && strings.HasSuffix(p, "/SKILL.md") {
			skillPaths = append(skillPaths, p)
		}
	}
	sort.Strings(skillPaths)

	if len(skillPaths) == 0 {
		switch scheme {
		case "cli":
			rep.add(LevelError, "SKILL-01", "skills/",
				"CLI 方案缺少 Skill 文档",
				"CLI 无标准工具描述协议，必须提供 skills/{name}/SKILL.md 指导 AI 使用命令")
		case "skill-only":
			rep.add(LevelError, "SKILL-01", "skills/",
				"skill-only 类型必须提供 Skill 文档",
				"该类型不含 mcp.json / cli.json，全部能力由 skills/{name}/SKILL.md 承载")
		default:
			rep.add(LevelWarn, "SKILL-01", "skills/",
				"未提供 Skill 文档（MCP 方案为可选）",
				"建议编写 skills/{name}/SKILL.md，说明工具用途与参数，便于 AI 理解")
		}
		return
	}

	for _, p := range skillPaths {
		raw, ok := readZipFile(files, p)
		if !ok {
			continue
		}
		content := string(raw)
		// 目录名与文件名规范（TA 允许 skills/SKILL.md 这种无子目录的单 Skill 布局）
		dir := strings.TrimSuffix(strings.TrimPrefix(p, "skills/"), "/SKILL.md")
		isRootSkill := dir == "" || dir == "SKILL.md"
		if strings.Contains(dir, "/") {
			rep.add(LevelWarn, "SKILL-02", p,
				"Skill 应直接位于 skills/{skill-name}/ 下",
				"避免多层嵌套")
		}
		if !isRootSkill && !kebabRe.MatchString(dir) {
			rep.add(LevelWarn, "SKILL-02", p,
				fmt.Sprintf("Skill 目录名 %q 不是 kebab-case", dir),
				"使用小写字母和连字符，如 qq-mail-skill")
		}

		// frontmatter
		meta, err := parseFrontmatter(content)
		if err != nil {
			rep.add(LevelError, "SKILL-03", p,
				"YAML frontmatter 解析失败："+err.Error(),
				"文件需以 --- 开头，包含 name / description")
			continue
		}
		if meta == nil {
			rep.add(LevelError, "SKILL-03", p,
				"缺少 YAML frontmatter",
				"文件开头需写 ---\\nname: xxx\\ndescription: xxx\\n---")
			continue
		}
		name, hasName := meta["name"]
		_, hasDesc := meta["description"]
		// 只校验字段是否存在；内容允许为空
		if !hasName {
			rep.add(LevelError, "SKILL-04", p, "frontmatter 缺少 name 字段", "补充 name 字段，内容可为空")
		} else if strings.TrimSpace(name) != "" && !kebabRe.MatchString(name) {
			rep.add(LevelWarn, "SKILL-04", p,
				fmt.Sprintf("Skill name %q 不是 kebab-case", name), "改为小写字母与连字符")
		}
		if !hasDesc {
			rep.add(LevelError, "SKILL-04", p, "frontmatter 缺少 description 字段", "补充 description 字段，内容可为空")
		}

		// 内容充实度：仅提示
		body := content
		if i := strings.Index(content, "---"); i >= 0 {
			if j := strings.Index(content[i+3:], "---"); j >= 0 {
				body = content[i+3+j+3:]
			}
		}
		if len([]rune(strings.TrimSpace(body))) < 80 {
			rep.add(LevelInfo, "SKILL-05", p,
				"Skill 正文内容较少",
				"建议列出可用工具/命令、参数表格、使用示例与注意事项")
		}
	}
}

// parseFrontmatter 解析 SKILL.md 的 YAML frontmatter（仅需 name/description 等简单键值）
func parseFrontmatter(content string) (map[string]string, error) {
	s := strings.TrimPrefix(content, "\ufeff")
	if !strings.HasPrefix(strings.TrimSpace(s), "---") {
		return nil, nil
	}
	idx := strings.Index(s, "---")
	if idx < 0 {
		return nil, fmt.Errorf("缺少起始 ---")
	}
	rest := s[idx+3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil, fmt.Errorf("缺少结束 ---")
	}
	block := rest[:end]

	out := map[string]string{}
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.Index(line, ":"); i > 0 {
			k := strings.TrimSpace(line[:i])
			v := strings.TrimSpace(line[i+1:])
			v = strings.Trim(v, `"'`)
			out[k] = v
		}
	}
	return out, nil
}

// ─── 8. 安全扫描 ──────────────────────────────────────────────────────────

var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"疑似私钥", regexp.MustCompile(`-----BEGIN (RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----`)},
	{"疑似 AWS Access Key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"疑似 GitHub Token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`)},
	{"疑似 OpenAI Key", regexp.MustCompile(`sk-[A-Za-z0-9]{32,}`)},
	{"疑似 Slack Token", regexp.MustCompile(`xox[baprs]-[0-9A-Za-z-]{10,}`)},
	{"疑似 JWT", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.`)},
}

// 明显的占位符/示例值，不算泄露
var placeholderHints = []string{
	"your_", "your-", "YOUR_", "xxx", "XXX", "<", ">", "${", "example", "EXAMPLE",
	"changeme", "CHANGEME", "placeholder", "test-token", "dummy", "fake", "***",
}

func isPlaceholder(s string) bool {
	low := strings.ToLower(s)
	for _, h := range placeholderHints {
		if strings.Contains(low, strings.ToLower(h)) {
			return true
		}
	}
	return false
}

func scanSecrets(files map[string]*zip.File, rep *ConnectorReport) {
	var names []string
	for p := range files {
		ext := strings.ToLower(path.Ext(p))
		if ext == ".json" || ext == ".md" || ext == ".yaml" || ext == ".yml" || ext == ".svg" {
			names = append(names, p)
		}
	}
	sort.Strings(names)

	for _, p := range names {
		raw, ok := readZipFile(files, p)
		if !ok {
			continue
		}
		content := string(raw)
		for _, sp := range secretPatterns {
			if loc := sp.re.FindString(content); loc != "" {
				if isPlaceholder(loc) {
					continue
				}
				rep.add(LevelError, "SEC-01", p,
					"检测到"+sp.name+"（硬编码凭证）",
					"规范禁止硬编码真实 Token/密钥；请改用 ${VAR} 占位符或 OAuth")
			}
		}
		// 检查明显的高熵长字符串赋值
		for _, m := range longSecretRe.FindAllStringSubmatch(content, -1) {
			val := m[2]
			if isPlaceholder(val) || len(val) < 24 {
				continue
			}
			if hasHighEntropy(val) {
				rep.add(LevelWarn, "SEC-02", p,
					fmt.Sprintf("字段 %s 的值看起来像真实密钥", m[1]),
					"确认是否为示例值；真实凭证不应写入包内")
			}
		}
	}
}

var longSecretRe = regexp.MustCompile(`"([A-Za-z_]*(?:token|key|secret|password|credential)[A-Za-z_]*)"\s*:\s*"([^"]{24,})"`)

func hasHighEntropy(s string) bool {
	if len(s) < 20 {
		return false
	}
	seen := map[rune]bool{}
	for _, r := range s {
		seen[r] = true
	}
	ratio := float64(len(seen)) / float64(len([]rune(s)))
	return ratio > 0.45 && !strings.Contains(s, " ")
}

// ─── 9. 版本兼容性 ────────────────────────────────────────────────────────

func validateVersionCompat(meta map[string]interface{}, files map[string]*zip.File, rep *ConnectorReport, rules *specRules) {
	// 根据实际使用的特性推算所需最低版本。
	// WorkBuddy：规范「版本兼容性」速查表把 name_zh/examples 标为 4.24.0，
	// 但「字段详解」又标为基础字段，二者矛盾；官方示例本身也未声明。因此
	// 对纯文案类特性只做提示，不作为阻断。
	// TA：v3.0.0 起全量支持本规范所有字段，通常无需声明。
	strictFeatures := rules.StrictFeatures
	minVersions := rules.FeatureMinVersions

	need := ""
	needStrict := ""
	features := map[string]bool{}
	for f := range usedFeatures {
		features[f] = true
	}
	// 从配置推断
	if meta != nil {
		switch stringVal(meta, "auth_mode") {
		case "token":
			features["token"] = true
		case "server-side":
			features["server_auth"] = true
		}
		if meta["name_zh"] != nil || meta["name_cn"] != nil {
			features["meta.name_zh"] = true
		}
		if meta["examples_zh"] != nil || meta["examples_cn"] != nil {
			features["meta.examples"] = true
		}
		if meta["name_map"] != nil || meta["description_map"] != nil {
			features["meta.name_map"] = true
		}
		if meta["server_auth"] != nil {
			features["server_auth"] = true
		}
	}

	for f := range features {
		v, ok := minVersions[f]
		if !ok {
			continue
		}
		if v > need {
			need = v
		}
		if strictFeatures[f] && v > needStrict {
			needStrict = v
		}
	}
	usedFeatures = map[string]bool{} // 重置，避免跨次污染

	minField := rules.MinVersionField
	maxField := rules.MaxVersionField
	declared := stringVal(meta, minField)

	// 无阻断性特性时，只对文案类字段给出提示
	if needStrict == "" {
		if declared != "" && !semverRe.MatchString(declared) {
			rep.add(LevelError, "VER-01", minField,
				minField+" 不是语义化版本号", "格式如 \"4.24.0\"")
			return
		}
		if declared == "" && need != "" {
			rep.add(LevelInfo, "VER-05", minField,
				fmt.Sprintf("包内使用了多语言/示例等字段（速查表标注需 v%s+），未声明 %s", need, minField),
				"这些字段在「字段详解」中标注为基础字段，通常可省略；如面向较新客户端可声明 \""+need+"\"")
		}
		return
	}

	if declared == "" {
		// 未声明不阻断（允许留空），仅提示
		rep.add(LevelInfo, "VER-02", minField,
			fmt.Sprintf("使用了需要 v%s+ 的特性，但未声明 %s", needStrict, minField),
			fmt.Sprintf("如面向较新客户端，可在 connector-meta.json 添加 \"%s\": \"%s\"", minField, needStrict))
		return
	}
	if !semverRe.MatchString(declared) {
		rep.add(LevelError, "VER-01", minField,
			minField+" 不是语义化版本号", "格式如 \"4.24.0\"")
		return
	}
	if compareSemver(declared, needStrict) < 0 {
		rep.add(LevelError, "VER-03", minField,
			fmt.Sprintf("声明 %s，但使用的特性要求至少 %s", declared, needStrict),
			fmt.Sprintf("改为 \"%s\" 或更高", needStrict))
	}
	if mv := stringVal(meta, maxField); mv != "" {
		if !semverRe.MatchString(mv) {
			rep.add(LevelWarn, "VER-01", maxField,
				maxField+" 不是语义化版本号", "格式如 \"5.9.9\"")
		} else if compareSemver(mv, declared) < 0 {
			rep.add(LevelError, "VER-04", maxField,
				maxField+" 小于 "+minField, "修正版本区间")
		}
	}
}

func compareSemver(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// ─── 报告格式化 ───────────────────────────────────────────────────────────

// FormatReport 输出易读的文本报告（CLI 与日志用）
func (r *ConnectorReport) FormatReport() string {
	var b strings.Builder
	b.WriteString("════════ Connector 包校验报告 ════════\n")
	b.WriteString(fmt.Sprintf("文件: %s\n", r.ZipPath))
	b.WriteString(fmt.Sprintf("规范: %s\n", r.Spec.Label()))
	b.WriteString(fmt.Sprintf("方案: %s    source: %s    name: %s    version: %s\n",
		schemeLabel(r.Scheme), orDash(r.Source), orDash(r.AppName), orDash(r.Version)))
	b.WriteString(fmt.Sprintf("评分: %d/100    错误: %d    警告: %d\n", r.Score, r.Errors, r.Warnings))
	b.WriteString(fmt.Sprintf("结论: %s\n\n", r.Summary))

	if len(r.Issues) == 0 {
		b.WriteString("未发现问题。\n")
		return b.String()
	}

	order := map[IssueLevel]int{LevelError: 0, LevelWarn: 1, LevelInfo: 2}
	issues := make([]ConnectorIssue, len(r.Issues))
	copy(issues, r.Issues)
	sort.SliceStable(issues, func(i, j int) bool {
		if order[issues[i].Level] != order[issues[j].Level] {
			return order[issues[i].Level] < order[issues[j].Level]
		}
		return issues[i].Rule < issues[j].Rule
	})

	for _, is := range issues {
		icon := "❌"
		if is.Level == LevelWarn {
			icon = "⚠️"
		} else if is.Level == LevelInfo {
			icon = "ℹ️"
		}
		b.WriteString(fmt.Sprintf("%s [%s] %s\n", icon, is.Rule, is.Msg))
		if is.Field != "" {
			b.WriteString(fmt.Sprintf("   位置: %s\n", is.Field))
		}
		if is.Advice != "" {
			b.WriteString(fmt.Sprintf("   建议: %s\n", is.Advice))
		}
	}
	return b.String()
}

func schemeLabel(s string) string {
	switch s {
	case "mcp":
		return "MCP + Skill"
	case "cli":
		return "CLI + Skill"
	case "skill-only":
		return "Skill Only"
	default:
		return "无法判定"
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
