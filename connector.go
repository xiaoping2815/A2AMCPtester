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
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/url"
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

	// features 记录本次校验实际使用的规范特性，仅供版本兼容性检查使用。
	// 每次校验独立持有，避免包级全局状态在并发/提前返回时互相污染。
	features map[string]bool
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
	rep := &ConnectorReport{ZipPath: zipPath, Scheme: "unknown", Spec: spec, features: map[string]bool{}}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		// ErrInsecurePath 时 archive/zip 仍会返回可用的 Reader，必须关闭；
		// 这里继续用我们自己的路径安全校验给出更精确的 STRUCT-08 诊断。
		if zr == nil || !errors.Is(err, zip.ErrInsecurePath) {
			if zr != nil {
				_ = zr.Close()
			}
			rep.add(LevelError, "ZIP-00", zipPath, "无法打开 zip 包", err.Error())
			rep.finish()
			return rep
		}
	}
	if zr == nil {
		rep.add(LevelError, "ZIP-00", zipPath, "无法打开 zip 包", "zip 读取器为空")
		rep.finish()
		return rep
	}
	defer zr.Close()

	// 先做聚合预算、路径安全与重复条目检查，再收集文件。
	files, abort := inspectZipEntries(&zr.Reader, rep)
	sort.Slice(rep.Files, func(i, j int) bool { return rep.Files[i].Path < rep.Files[j].Path })
	if abort {
		rep.finish()
		return rep
	}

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
	if rules.DirMustEqualSource && meta != nil {
		dirName := strings.TrimSuffix(root, "/")
		src := stringVal(meta, "source")
		if src != "" && dirName != src {
			if dirName == "" {
				rep.add(LevelError, "STRUCT-07", "zip 顶层目录",
					fmt.Sprintf("zip 文件直接位于根目录，缺少与 source %q 一致的顶层目录", src),
					"规范要求所有文件置于 "+src+"/ 目录下，且目录名必须等于 source")
			} else {
				rep.add(LevelError, "STRUCT-07", root,
					fmt.Sprintf("zip 顶层目录名 %q 与 source %q 不一致", dirName, src),
					"规范要求提交目录名必须等于 source（如 "+src+"/）")
			}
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

// ─── zip 预算 / 路径安全 / 读取状态 ────────────────────────────────────────

const (
	maxConnectorEntries    = 10000
	maxConnectorTotalBytes = 256 << 20 // 声明解压总大小上限：256 MiB
	maxConnectorFileBytes  = 8 << 20   // 单文件上限：8 MiB
	maxConnectorRatio      = 200.0
	ratioCheckMinBytes     = 1 << 20 // 总解压 > 1 MiB 才检查压缩比，避免误伤小文本包
)

type zipReadStatus int

const (
	zipReadOK zipReadStatus = iota
	zipReadMissing
	zipReadOpenError
	zipReadReadError
	zipReadTooLarge
)

func zipReadErrMessage(status zipReadStatus, err error) string {
	switch status {
	case zipReadMissing:
		return "文件不存在"
	case zipReadOpenError:
		if err != nil {
			return "打开条目失败：" + err.Error()
		}
		return "打开条目失败"
	case zipReadReadError:
		if err != nil {
			return "读取条目失败：" + err.Error()
		}
		return "读取条目失败"
	case zipReadTooLarge:
		return fmt.Sprintf("文件解压后超过单文件上限 %d 字节", maxConnectorFileBytes)
	default:
		return ""
	}
}

// readZipFile 读取单个条目，并区分缺失、打开/读取/CRC 失败与超限。
// 超限使用 LimitReader(max+1) 判断，绝不静默截断后当作成功。
func readZipFile(files map[string]*zip.File, name string) ([]byte, zipReadStatus, error) {
	f, ok := files[name]
	if !ok || f == nil {
		return nil, zipReadMissing, nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil, zipReadOpenError, err
	}
	b, err := io.ReadAll(io.LimitReader(rc, maxConnectorFileBytes+1))
	if err != nil {
		_ = rc.Close()
		return nil, zipReadReadError, err
	}
	if err := rc.Close(); err != nil {
		return nil, zipReadReadError, err
	}
	if int64(len(b)) > maxConnectorFileBytes {
		return nil, zipReadTooLarge, nil
	}
	return b, zipReadOK, nil
}

// inspectZipEntries 在解压任何业务文件前完成声明大小、数量与压缩比预算，
// 同时拒绝路径穿越/绝对路径/盘符/UNC/NUL/歧义路径与重复条目。
// 返回 abort=true 表示预算超限或归档结构不安全，调用方应立即停止后续解压。
func inspectZipEntries(zr *zip.Reader, rep *ConnectorReport) (map[string]*zip.File, bool) {
	if len(zr.File) > maxConnectorEntries {
		rep.add(LevelError, "ZIP-03", "zip",
			fmt.Sprintf("zip 条目数 %d 超过上限 %d", len(zr.File), maxConnectorEntries),
			"删除无关文件，或拆分为多个 Connector 提交")
		return nil, true
	}

	var totalUncomp, totalComp uint64
	for _, f := range zr.File {
		u, c := f.UncompressedSize64, f.CompressedSize64
		if u > maxConnectorFileBytes {
			rep.add(LevelError, "ZIP-03", f.Name,
				fmt.Sprintf("条目解压后声明大小 %d 字节超过单文件上限 %d 字节", u, maxConnectorFileBytes),
				"移除超大文件，图标/文本配置不应超过 8 MiB")
			return nil, true
		}
		if u > maxConnectorTotalBytes || totalUncomp > maxConnectorTotalBytes-u {
			rep.add(LevelError, "ZIP-03", "zip",
				fmt.Sprintf("zip 声明解压总大小超过上限 %d 字节", maxConnectorTotalBytes),
				"移除无关的大文件或拆分为多个 Connector 提交")
			return nil, true
		}
		totalUncomp += u
		if totalComp > ^uint64(0)-c {
			totalComp = ^uint64(0)
		} else {
			totalComp += c
		}
		if totalUncomp > ratioCheckMinBytes &&
			(totalComp == 0 || float64(totalUncomp)/float64(totalComp) > maxConnectorRatio) {
			rep.add(LevelError, "ZIP-03", "zip",
				fmt.Sprintf("zip 压缩比异常（声明解压 %d 字节 / 压缩 %d 字节，超过 %.0f 倍）",
					totalUncomp, totalComp, maxConnectorRatio),
				"确认是否为正常文本包；异常高压缩比可能是 zip bomb")
			return nil, true
		}
	}

	files := map[string]*zip.File{}
	seenExact := map[string]bool{}
	seenFold := map[string]string{}
	for _, f := range zr.File {
		raw := f.Name
		norm, reason := normalizeZipEntryPath(raw)
		if reason != "" {
			rep.add(LevelError, "STRUCT-08", raw,
				"zip 条目路径不安全或存在歧义："+reason,
				"仅使用规范化的相对路径，禁止绝对路径、盘符、UNC、NUL、空路径、点段或重复分隔符")
			continue
		}
		if seenExact[norm] {
			rep.add(LevelError, "STRUCT-08", norm,
				"zip 中存在重复条目："+norm,
				"删除重复文件（重复条目可能导致解压结果取决于工具实现）")
			continue
		}
		seenExact[norm] = true
		fold := strings.ToLower(norm)
		if prev, ok := seenFold[fold]; ok && prev != norm {
			rep.add(LevelError, "STRUCT-08", norm,
				fmt.Sprintf("zip 条目仅大小写不同（%q 与 %q），在大小写不敏感文件系统上会产生覆盖歧义", prev, norm),
				"统一文件/目录名大小写并删除重复条目")
			continue
		}
		seenFold[fold] = norm

		isDir := strings.HasSuffix(norm, "/")
		if !isDir {
			rep.Files = append(rep.Files, ConnectorFile{Path: norm, Size: int64(f.UncompressedSize64)})
		}
		base := path.Base(strings.TrimSuffix(norm, "/"))
		if isDir || base == ".DS_Store" || strings.HasPrefix(base, "._") {
			continue
		}
		files[norm] = f
	}
	return files, false
}

// normalizeZipEntryPath 先按原始条目名做危险检查，再将反斜杠归一为 "/"。
// 普通 Windows 分隔符路径（如 taskflow\mcp.json）可以接受；越界路径一律拒绝。
func normalizeZipEntryPath(raw string) (string, string) {
	if raw == "" {
		return "", "空路径"
	}
	if strings.ContainsRune(raw, 0) {
		return "", "路径包含 NUL 字符"
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
		return "", "绝对路径或 UNC 路径"
	}
	if len(raw) >= 2 && raw[1] == ':' &&
		((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) {
		return "", "包含 Windows 盘符"
	}
	if strings.ContainsRune(raw, ':') {
		return "", "路径包含冒号（盘符或 Windows 备用数据流）"
	}
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "/") {
		return "", "绝对路径或 UNC 路径"
	}
	isDir := strings.HasSuffix(norm, "/")
	trimmed := strings.TrimSuffix(norm, "/")
	if trimmed == "" {
		return "", "空路径"
	}
	for _, seg := range strings.Split(trimmed, "/") {
		switch seg {
		case "":
			return "", "包含空路径段（重复分隔符）"
		case ".":
			return "", "包含 . 路径段"
		case "..":
			return "", "包含 .. 路径穿越段"
		}
		for i := 0; i < len(seg); i++ {
			if seg[i] < 0x20 {
				return "", "路径包含控制字符"
			}
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "", "包含以点或空格结尾的路径段（Windows 会静默改写）"
		}
		base := strings.ToLower(seg)
		if i := strings.IndexByte(base, '.'); i >= 0 {
			base = base[:i]
		}
		switch base {
		case "con", "prn", "aux", "nul", "com1", "com2", "com3", "com4", "com5",
			"com6", "com7", "com8", "com9", "lpt1", "lpt2", "lpt3", "lpt4",
			"lpt5", "lpt6", "lpt7", "lpt8", "lpt9":
			return "", "包含 Windows 保留设备名"
		}
	}
	if isDir {
		return trimmed + "/", ""
	}
	return trimmed, ""
}

func readZipJSON(files map[string]*zip.File, name string, rep *ConnectorReport) map[string]interface{} {
	if files[name] == nil {
		rep.add(LevelError, "STRUCT-01", name, "缺少 "+name, "Connector 包根目录必须包含 "+name)
		return nil
	}
	raw, status, rerr := readZipFile(files, name)
	if status != zipReadOK {
		rep.add(LevelError, "STRUCT-02", name,
			name+" 存在但无法读取："+zipReadErrMessage(status, rerr),
			"确认文件完整未损坏、未加密且不超过大小上限")
		return nil
	}
	raw = stripBOM(raw)
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		rep.add(LevelError, "STRUCT-02", name,
			name+" 不是合法 JSON 对象",
			"检查 JSON 语法："+err.Error())
		return nil
	}
	if m == nil {
		rep.add(LevelError, "STRUCT-02", name,
			name+" 顶层必须为 JSON 对象，不能为 null",
			"顶层使用 {...} 对象写法，不能是 null、数组或标量")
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

	// 这些字段允许省略，但只要存在就必须是字符串；不能把错误类型当作省略。
	for _, f := range []string{"type", "auth_mode", "version"} {
		if v, exists := meta[f]; exists {
			if _, ok := v.(string); !ok {
				rep.add(LevelError, "META-01", f,
					"字段 "+f+" 类型应为 string", "改为字符串类型（内容可为空，但不能是数字/布尔/对象/数组/null）")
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

	return meta
}

// ─── 2. mcp.json ──────────────────────────────────────────────────────────

func validateMCPConfig(files map[string]*zip.File, rep *ConnectorReport, meta map[string]interface{}, rules *specRules) {
	raw := readZipJSON(files, "mcp.json", rep)
	if raw == nil {
		return
	}
	serversRaw, serversExists := raw["mcpServers"]
	if !serversExists {
		rep.add(LevelError, "MCP-01", "mcpServers", "mcp.json 缺少 mcpServers 配置",
			"按规范填写 mcpServers，且只能包含一个 Server")
		return
	}
	servers, serversOK := serversRaw.(map[string]interface{})
	if !serversOK {
		rep.add(LevelError, "MCP-01", "mcpServers",
			"mcpServers 类型应为对象", "改为 {\"server-name\": {...}} 对象结构，不能是数组/null/标量")
		return
	}
	if len(servers) == 0 {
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
			arr, ok := v.([]interface{})
			if !ok {
				rep.add(LevelError, "MCP-03", key+".args", "args 类型应为字符串数组", "改为字符串数组")
			} else {
				for i, el := range arr {
					if _, ok := el.(string); !ok {
						rep.add(LevelError, "MCP-03", fmt.Sprintf("%s.args[%d]", key, i),
							"args 数组元素类型应为 string", "改为字符串")
					}
				}
			}
		}
		if v, exists := cfg["headers"]; exists {
			hm, ok := v.(map[string]interface{})
			if !ok {
				rep.add(LevelError, "MCP-03", key+".headers", "headers 类型应为对象", "改为键值对对象")
			} else {
				hks := make([]string, 0, len(hm))
				for hk := range hm {
					hks = append(hks, hk)
				}
				sort.Strings(hks)
				for _, hk := range hks {
					if _, ok := hm[hk].(string); !ok {
						rep.add(LevelError, "MCP-03", key+".headers."+hk,
							"headers 的值类型应为 string", "改为字符串值")
					}
				}
			}
		}
		if v, exists := cfg["env"]; exists {
			em, ok := v.(map[string]interface{})
			if !ok {
				rep.add(LevelError, "MCP-03", key+".env", "env 类型应为对象", "改为键值对对象")
			} else {
				eks := make([]string, 0, len(em))
				for ek := range em {
					eks = append(eks, ek)
				}
				sort.Strings(eks)
				for _, ek := range eks {
					if _, ok := em[ek].(string); !ok {
						rep.add(LevelError, "MCP-03", key+".env."+ek,
							"env 的值类型应为 string", "改为字符串值")
					}
				}
			}
		}
		if v, exists := cfg["runtime"]; exists {
			rt, ok := v.(map[string]interface{})
			if !ok {
				rep.add(LevelError, "MCP-03", key+".runtime",
					"runtime 类型应为对象", "按规范提供 runtime 对象，如 {\"type\":\"node\"}")
			} else {
				isMulti("mcp.runtime", rep)
				rtRaw, rtExists := rt["type"]
				if !rtExists {
					rep.add(LevelError, "MCP-03", key+".runtime.type",
						"runtime 缺少 type 字段", "填写 runtime.type: \"node\"")
				} else if rtType, ok := rtRaw.(string); !ok {
					rep.add(LevelError, "MCP-03", key+".runtime.type",
						"runtime.type 类型应为 string", "改为字符串 \"node\"")
				} else if rtType != "node" {
					rep.add(LevelError, "MCP-03", key+".runtime.type",
						fmt.Sprintf("runtime.type %q 非法", rtType), "MCP runtime.type 仅支持 \"node\"")
				}
				if rv, rvExists := rt["version"]; rvExists {
					if _, ok := rv.(string); !ok {
						rep.add(LevelError, "MCP-03", key+".runtime.version",
							"runtime.version 类型应为 string", "改为 semver range 字符串，如 \">=18.0.0\"")
					}
				}
			}
		}
		if v, exists := cfg["cwd"]; exists {
			isMulti("mcp.cwd", rep)
			if _, ok := v.(string); !ok {
				rep.add(LevelError, "MCP-03", key+".cwd", "cwd 类型应为 string", "改为字符串路径")
			}
		}
		if v, exists := cfg["disabledTools"]; exists {
			isMulti("mcp.disabledTools", rep)
			arr, ok := v.([]interface{})
			if !ok {
				rep.add(LevelError, "MCP-03", key+".disabledTools",
					"disabledTools 类型应为字符串数组", "改为字符串数组")
			} else {
				for i, el := range arr {
					if _, ok := el.(string); !ok {
						rep.add(LevelError, "MCP-03", fmt.Sprintf("%s.disabledTools[%d]", key, i),
							"disabledTools 数组元素类型应为 string", "改为字符串")
					}
				}
			}
		}
		if v, exists := cfg["npmRegistry"]; exists {
			if _, ok := v.(string); !ok {
				rep.add(LevelError, "MCP-03", key+".npmRegistry", "npmRegistry 类型应为 string",
					"改为 npm 镜像 URL 字符串")
			}
		}
		if v, exists := cfg["npmRegistries"]; exists {
			arr, ok := v.([]interface{})
			if !ok {
				rep.add(LevelError, "MCP-03", key+".npmRegistries",
					"npmRegistries 类型应为字符串数组", "改为字符串数组")
			} else {
				for i, el := range arr {
					if _, ok := el.(string); !ok {
						rep.add(LevelError, "MCP-03", fmt.Sprintf("%s.npmRegistries[%d]", key, i),
							"npmRegistries 数组元素类型应为 string", "改为字符串")
					}
				}
			}
		}
		for _, objField := range []string{"staticEnv", "staticHeaders"} {
			if v, exists := cfg[objField]; exists {
				om, ok := v.(map[string]interface{})
				if !ok {
					rep.add(LevelError, "MCP-03", key+"."+objField,
						objField+" 类型应为字符串键值对对象", "改为 {\"KEY\":\"value\"} 对象")
				} else {
					oks := make([]string, 0, len(om))
					for k := range om {
						oks = append(oks, k)
					}
					sort.Strings(oks)
					for _, okKey := range oks {
						if _, ok := om[okKey].(string); !ok {
							rep.add(LevelError, "MCP-03", key+"."+objField+"."+okKey,
								objField+" 的值类型应为 string", "改为字符串值")
						}
					}
				}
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
			if isHTTPURL(urlStr) {
				rep.add(LevelError, "MCP-08", key+".url",
					"远程 MCP 地址使用了 http://",
					"生产环境必须使用 HTTPS（规范安全要求）")
			} else if !strings.Contains(urlStr, "${") &&
				!isHTTPSURL(urlStr) {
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

			// label 及所有多语言 label 字段（label_cn / label_zh / label_en ...）
			// 存在时必须为字符串，并参与敏感字段判定。
			labelParts := []string{key}
			labelKeys := make([]string, 0, 4)
			for lk := range fd {
				if lk == "label" || strings.HasPrefix(lk, "label_") || strings.HasPrefix(lk, "label-") {
					labelKeys = append(labelKeys, lk)
				}
			}
			sort.Strings(labelKeys)
			for _, lk := range labelKeys {
				if s, ok := fd[lk].(string); ok {
					labelParts = append(labelParts, s)
				} else {
					rep.add(LevelError, "TOK-03", where+"."+lk, lk+" 类型应为 string", "改为字符串")
				}
			}

			// type 取值
			if v, exists := fd["type"]; !exists {
				rep.add(LevelError, "TOK-04", where+".type", "缺少 type 字段",
					"必填，取值 \"text\" 或 \"password\"")
			} else if s, ok := v.(string); !ok {
				rep.add(LevelError, "TOK-04", where+".type", "type 类型应为 string",
					"改为 \"text\" 或 \"password\"")
			} else {
				typ = s
				if typ != "text" && typ != "password" {
					rep.add(LevelError, "TOK-04", where+".type",
						fmt.Sprintf("type %q 非法", typ), "仅支持 \"text\" 或 \"password\"")
				}
			}

			// required 存在时校验类型
			if v, exists := fd["required"]; exists {
				if _, ok := v.(bool); !ok {
					rep.add(LevelError, "TOK-05", where+".required", "required 类型应为布尔值", "改为 true / false")
				}
			}

			// 敏感字段应为 password（安全要求，属格式规则）
			if typ == "text" {
				if tokenFieldLooksSensitive(strings.Join(labelParts, " ")) {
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

// tokenFieldLooksSensitive 覆盖英文 key/label 与中文多语言标签中的敏感词。
func tokenFieldLooksSensitive(s string) bool {
	low := strings.ToLower(s)
	enWords := []string{
		"token", "secret", "password", "passwd", "pwd", "credential",
		"private key", "private_key", "privatekey",
		"access key", "access_key", "accesskey",
		"api key", "api_key", "apikey",
		"auth key", "auth_key", "authkey",
		"signing key", "signing_key", "encryption key", "encryption_key",
		"session key", "session_key", "bearer", "key",
	}
	for _, w := range enWords {
		if strings.Contains(low, w) {
			return true
		}
	}
	for _, w := range []string{
		"令牌", "密钥", "秘钥", "密码", "凭证", "凭据", "私钥",
		"访问码", "口令", "授权码", "鉴权码", "安全码",
	} {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// ─── 4. server_auth ───────────────────────────────────────────────────────

func validateServerAuth(meta map[string]interface{}, rep *ConnectorReport, mcpRaw map[string]interface{}) {
	saRaw, saExists := meta["server_auth"]
	if !saExists {
		rep.add(LevelError, "SA-01", "server_auth",
			"auth_mode 为 server-side 但缺少 server_auth 配置",
			"在 connector-meta.json 提供 server_auth 字段")
		return
	}
	sa, ok := saRaw.(map[string]interface{})
	if !ok {
		rep.add(LevelError, "SA-01", "server_auth",
			"server_auth 类型应为对象", "改为 {\"auth_type\":...,\"data\":{...}} 对象")
		return
	}
	authTypeRaw, authTypeExists := sa["auth_type"]
	if !authTypeExists {
		rep.add(LevelError, "SA-02", "server_auth.auth_type", "缺少 auth_type 字段",
			"动态注册填 \"mcp_oauth\"，预注册填 \"oauth2_code\"")
		return
	}
	authType, ok := authTypeRaw.(string)
	if !ok {
		rep.add(LevelError, "SA-02", "server_auth.auth_type",
			"auth_type 类型应为 string", "动态注册填 \"mcp_oauth\"，预注册填 \"oauth2_code\"")
		return
	}
	if authType != "mcp_oauth" && authType != "oauth2_code" {
		rep.add(LevelError, "SA-02", "server_auth.auth_type",
			fmt.Sprintf("auth_type %q 非法", authType),
			"动态注册填 \"mcp_oauth\"，预注册填 \"oauth2_code\"")
		return
	}

	dataRaw, dataExists := sa["data"]
	if !dataExists {
		rep.add(LevelError, "SA-03", "server_auth.data", "缺少 data 字段", "按规范填写 data 对象，内容可为空")
		return
	}
	data, ok := dataRaw.(map[string]interface{})
	if !ok {
		rep.add(LevelError, "SA-03", "server_auth.data", "data 类型应为对象",
			"按规范填写 data 对象，内容可为空")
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
		moRaw, moExists := data["mcp_oauth"]
		if !moExists {
			rep.add(LevelError, "SA-05", "server_auth.data.mcp_oauth",
				"mcp_oauth 模式缺少 data.mcp_oauth 字段", "补充 mcp_oauth 对象，内容可为空")
			return
		}
		mo, ok := moRaw.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "SA-05", "server_auth.data.mcp_oauth",
				"data.mcp_oauth 类型应为对象", "补充 mcp_oauth 对象，内容可为空")
			return
		}
		suRaw, suExists := mo["server_url"]
		su := ""
		if !suExists {
			rep.add(LevelError, "SA-05", "server_auth.data.mcp_oauth.server_url",
				"缺少 server_url 字段", "补充 server_url 字段，内容可为空")
		} else if s, ok := suRaw.(string); !ok {
			rep.add(LevelError, "SA-05", "server_auth.data.mcp_oauth.server_url",
				"server_url 类型应为 string", "改为字符串，内容可为空")
		} else {
			su = s
			if isHTTPURL(su) {
				rep.add(LevelError, "SA-06", "server_auth.data.mcp_oauth.server_url",
					"server_url 使用了 http://", "所有 OAuth 端点强制 HTTPS")
			}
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
		o2Raw, o2Exists := data["oauth2"]
		if !o2Exists {
			rep.add(LevelError, "SA-09", "server_auth.data.oauth2",
				"oauth2_code 模式缺少 data.oauth2 字段", "补充 oauth2 对象，内容可为空")
			return
		}
		o2, ok := o2Raw.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "SA-09", "server_auth.data.oauth2",
				"data.oauth2 类型应为对象", "补充 oauth2 对象，内容可为空")
			return
		}
		// 只校验字段是否声明（内容允许为空）
		for _, f := range []string{"client_id", "client_secret", "auth_url", "token_url"} {
			v, exists := o2[f]
			if !exists {
				rep.add(LevelError, "SA-09", "server_auth.data.oauth2."+f,
					"oauth2 缺少字段 "+f, "补充该字段，内容可为空")
				continue
			}
			s, ok := v.(string)
			if !ok {
				rep.add(LevelError, "SA-09", "server_auth.data.oauth2."+f,
					f+" 类型应为 string", "改为字符串，内容可为空")
				continue
			}
			if (f == "auth_url" || f == "token_url") && isHTTPURL(s) {
				rep.add(LevelError, "SA-10", "server_auth.data.oauth2."+f,
					f+" 使用了 http://", "授权端点强制 HTTPS")
			}
		}
		// provider_config：预注册必需
		pcRaw, pcExists := data["provider_config"]
		if !pcExists {
			rep.add(LevelError, "SA-11", "server_auth.data.provider_config",
				"缺少 provider_config 字段", "预注册模式需提供该对象，内容可为空")
		} else {
			pc, ok := pcRaw.(map[string]interface{})
			if !ok {
				rep.add(LevelError, "SA-11", "server_auth.data.provider_config",
					"provider_config 类型应为对象", "按规范提供 provider_config 对象")
				return
			}
			for _, f := range []string{"auth_type", "authorize_url", "token_endpoint"} {
				v, exists := pc[f]
				if !exists {
					rep.add(LevelError, "SA-11", "server_auth.data.provider_config."+f,
						"provider_config 缺少字段 "+f, "补充该字段，内容可为空")
					continue
				}
				if _, ok := v.(string); !ok {
					rep.add(LevelError, "SA-11", "server_auth.data.provider_config."+f,
						f+" 类型应为 string", "改为字符串，内容可为空")
				} else if (f == "authorize_url" || f == "token_endpoint") && isHTTPURL(v.(string)) {
					rep.add(LevelError, "SA-10", "server_auth.data.provider_config."+f,
						f+" 使用了 http://", "所有 OAuth 端点强制 HTTPS")
				}
			}
			// 枚举取值校验
			if v, exists := pc["token_auth_method"]; exists {
				if m, ok := v.(string); !ok {
					rep.add(LevelError, "SA-12", "server_auth.data.provider_config.token_auth_method",
						"token_auth_method 类型应为 string", "仅支持 \"body\" 或 \"basic_auth\"")
				} else if m != "" && m != "body" && m != "basic_auth" {
					rep.add(LevelError, "SA-12", "server_auth.data.provider_config.token_auth_method",
						fmt.Sprintf("token_auth_method %q 非法", m), "仅支持 \"body\" 或 \"basic_auth\"")
				}
			}
			if v, exists := pc["refresh_auth_method"]; exists {
				if m, ok := v.(string); !ok {
					rep.add(LevelError, "SA-12", "server_auth.data.provider_config.refresh_auth_method",
						"refresh_auth_method 类型应为 string", "仅支持 \"body\" 或 \"basic_auth\"")
				} else if m != "" && m != "body" && m != "basic_auth" {
					rep.add(LevelError, "SA-12", "server_auth.data.provider_config.refresh_auth_method",
						fmt.Sprintf("refresh_auth_method %q 非法", m), "仅支持 \"body\" 或 \"basic_auth\"")
				}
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
	isMulti("cli.type", rep)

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
	if _, ok := raw["unAuth"].(map[string]interface{}); ok {
		isMulti("cli.unAuth", rep)
	}

	// auth：可选，可为对象或数组（多步）；只校验结构
	if authRaw, authExists := raw["auth"]; authExists {
		switch a := authRaw.(type) {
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
				cmdRaw, cmdExists := step["command"]
				if !cmdExists {
					rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d].command", i),
						"多步认证缺少 command", "按规范提供 command 平台命令对象")
					continue
				}
				cmdObj, ok := cmdRaw.(map[string]interface{})
				if !ok {
					rep.add(LevelError, "CLI-05", fmt.Sprintf("auth[%d].command", i),
						"command 类型应为对象", "按规范提供 {darwin,linux,win32} 平台命令对象")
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
		default:
			rep.add(LevelError, "CLI-05", "auth", "auth 必须是平台命令对象或数组", "检查 cli.json 结构")
		}
	}

	// statusMatch / statusMatchJson 互斥
	sm := ""
	if v, exists := raw["statusMatch"]; exists {
		s, ok := v.(string)
		if !ok {
			rep.add(LevelError, "CLI-07", "statusMatch", "statusMatch 类型应为 string", "改为字符串正则")
		} else {
			sm = s
		}
	}
	if smjRaw, smjExists := raw["statusMatchJson"]; smjExists {
		if _, ok := smjRaw.(map[string]interface{}); !ok {
			rep.add(LevelError, "CLI-06", "statusMatchJson", "statusMatchJson 必须是对象",
				"格式如 {\"status\":\"ok\"}")
		} else {
			isMulti("cli.statusMatchJson", rep)
		}
		if sm != "" {
			rep.add(LevelError, "CLI-06", "statusMatch",
				"statusMatch 与 statusMatchJson 不能同时配置", "二者互斥，保留一个")
		}
	}

	// statusMatch 正则合法性
	if sm != "" {
		if _, err := regexp.Compile(sm); err != nil {
			rep.add(LevelError, "CLI-07", "statusMatch",
				"statusMatch 不是合法正则", err.Error())
		}
	}

	// authQrModal 与 authDeviceFlow 互斥
	_, authDeviceExists := raw["authDeviceFlow"]
	if qrRaw, qrExists := raw["authQrModal"]; qrExists {
		if b, ok := qrRaw.(bool); !ok {
			rep.add(LevelError, "CLI-08", "authQrModal", "authQrModal 类型应为布尔值", "改为 true / false")
		} else {
			isMulti("cli.authQrModal", rep)
			if b && authDeviceExists {
				rep.add(LevelError, "CLI-08", "authQrModal",
					"authQrModal 与 authDeviceFlow 互斥", "二者只能选一个")
			}
		}
	}

	// 可选布尔字段：authSuppressBrowser / authWaitForExit
	for _, f := range []string{"authSuppressBrowser", "authWaitForExit"} {
		if v, exists := raw[f]; exists {
			isMulti("cli."+f, rep)
			if _, ok := v.(bool); !ok {
				rep.add(LevelError, "CLI-15", f, f+" 类型应为布尔值", "改为 true / false")
			}
		}
	}

	// authDeviceFlow 校验
	if dfRaw, exists := raw["authDeviceFlow"]; exists {
		df, ok := dfRaw.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "CLI-09", "authDeviceFlow", "authDeviceFlow 类型应为对象",
				"改为 {\"uriPattern\":...} 对象")
		} else {
			isMulti("cli.authDeviceFlow", rep)
			uriRaw, uriExists := df["uriPattern"]
			if !uriExists {
				rep.add(LevelError, "CLI-09", "authDeviceFlow.uriPattern",
					"缺少 uriPattern", "提供从 stdout 提取 verification URL 的正则")
			} else if uri, ok := uriRaw.(string); !ok {
				rep.add(LevelError, "CLI-09", "authDeviceFlow.uriPattern",
					"uriPattern 类型应为 string", "改为正则字符串")
			} else if uri == "" {
				rep.add(LevelError, "CLI-09", "authDeviceFlow.uriPattern",
					"缺少 uriPattern", "提供从 stdout 提取 verification URL 的正则")
			} else if _, err := regexp.Compile(uri); err != nil {
				rep.add(LevelError, "CLI-09", "authDeviceFlow.uriPattern",
					"uriPattern 不是合法正则", err.Error())
			}
			if cpRaw, cpExists := df["codePattern"]; cpExists {
				if cp, ok := cpRaw.(string); !ok {
					rep.add(LevelError, "CLI-09", "authDeviceFlow.codePattern",
						"codePattern 类型应为 string", "改为正则字符串")
				} else if cp != "" {
					if _, err := regexp.Compile(cp); err != nil {
						rep.add(LevelError, "CLI-09", "authDeviceFlow.codePattern",
							"codePattern 不是合法正则", err.Error())
					}
				}
			}
		}
	}

	// runtime 校验
	if rtRaw, exists := raw["runtime"]; exists {
		rt, ok := rtRaw.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "CLI-10", "runtime", "runtime 类型应为对象",
				"改为 {\"type\":\"node\"} 或 {\"type\":\"python\"}")
		} else {
			isMulti("cli.runtime", rep)
			tRaw, tExists := rt["type"]
			if !tExists {
				rep.add(LevelError, "CLI-10", "runtime.type", "runtime 缺少 type 字段",
					"仅支持 \"node\" 或 \"python\"")
			} else if _, ok := tRaw.(string); !ok {
				rep.add(LevelError, "CLI-10", "runtime.type", "runtime.type 类型应为 string",
					"仅支持 \"node\" 或 \"python\"")
			} else {
				t := tRaw.(string)
				if t != "node" && t != "python" {
					rep.add(LevelError, "CLI-10", "runtime.type",
						fmt.Sprintf("runtime.type %q 非法", t), "仅支持 \"node\" 或 \"python\"")
				} else if t == "python" {
					isMulti("cli.python", rep)
				}
			}
		}
	}

	// env 校验（不应硬编码客户端目录）
	if envRaw, exists := raw["env"]; exists {
		env, ok := envRaw.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "CLI-11", "env", "env 类型应为对象", "改为键值对对象，值为字符串")
		} else {
			isMulti("cli.env", rep)
			eks := make([]string, 0, len(env))
			for k := range env {
				eks = append(eks, k)
			}
			sort.Strings(eks)
			for _, k := range eks {
				s, ok := env[k].(string)
				if !ok {
					rep.add(LevelError, "CLI-11", "env."+k, "env."+k+" 类型应为 string", "改为字符串")
					continue
				}
				if strings.Contains(s, ".workbuddy") || strings.Contains(s, ".codebuddy") {
					rep.add(LevelError, "CLI-11", "env."+k,
						"env 中硬编码了 WorkBuddy 客户端目录",
						"客户端目录会随版本调整，请改用 $HOME 拼接 CLI 自己管理的路径")
				}
			}
		}
	}

	// versionCheck 校验（只校验结构）
	if vcRaw, exists := raw["versionCheck"]; exists {
		vc, ok := vcRaw.(map[string]interface{})
		if !ok {
			rep.add(LevelError, "CLI-12", "versionCheck", "versionCheck 类型应为对象",
				"改为 {\"command\":{...},\"minVersion\":...} 对象")
		} else {
			isMulti("cli.versionCheck", rep)
			cmdRaw, cmdExists := vc["command"]
			if !cmdExists {
				rep.add(LevelError, "CLI-12", "versionCheck.command", "缺少 command 字段",
					"提供 command 对象，内容可为空")
			} else if cmd, ok := cmdRaw.(map[string]interface{}); !ok {
				rep.add(LevelError, "CLI-12", "versionCheck.command", "command 类型应为对象",
					"提供 {darwin,linux,win32} 平台命令对象")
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
			if mvRaw, mvExists := vc["minVersion"]; !mvExists {
				rep.add(LevelError, "CLI-12", "versionCheck.minVersion", "缺少 minVersion 字段",
					"补充该字段，内容可为空")
			} else if _, ok := mvRaw.(string); !ok {
				rep.add(LevelError, "CLI-12", "versionCheck.minVersion", "minVersion 类型应为 string",
					"改为版本字符串，内容可为空")
			}
			if vpRaw, vpExists := vc["versionPattern"]; vpExists {
				if vp, ok := vpRaw.(string); !ok {
					rep.add(LevelError, "CLI-12", "versionCheck.versionPattern",
						"versionPattern 类型应为 string", "改为正则字符串")
				} else if vp != "" {
					if _, err := regexp.Compile(vp); err != nil {
						rep.add(LevelError, "CLI-12", "versionCheck.versionPattern",
							"versionPattern 不是合法正则", err.Error())
					}
				}
			}
		}
	}

	// authUrlDomain 域名格式
	if dRaw, exists := raw["authUrlDomain"]; exists {
		d, ok := dRaw.(string)
		if !ok {
			rep.add(LevelError, "CLI-13", "authUrlDomain", "authUrlDomain 类型应为 string", "改为域名字符串")
		} else if startsHTTPOrHTTPS(d) {
			rep.add(LevelWarn, "CLI-13", "authUrlDomain",
				"authUrlDomain 应只填域名，不含协议",
				"改为如 \"meeting.tencent.com\"")
		}
	}

	// npmRegistry 仅在 node runtime 下生效
	npmConfigured := false
	if v, exists := raw["npmRegistry"]; exists {
		if s, ok := v.(string); !ok {
			rep.add(LevelError, "CLI-14", "npmRegistry", "npmRegistry 类型应为 string", "改为镜像 URL 字符串")
		} else if s != "" {
			npmConfigured = true
		}
	}
	if v, exists := raw["npmRegistries"]; exists && v != nil {
		npmConfigured = true
	}
	if npmConfigured {
		if _, runtimeExists := raw["runtime"]; !runtimeExists {
			rep.add(LevelWarn, "CLI-14", "npmRegistry",
				"配置了 npm 镜像但未声明 runtime",
				"npmRegistry / npmRegistries 仅在 runtime.type=\"node\" 时生效")
		}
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

// 记录本次报告实际使用的特性，用于版本兼容性检查。
// 特性集合挂在 ConnectorReport 上而非包级全局变量，保证并发校验互不污染。
func isMulti(feature string, rep *ConnectorReport) {
	if rep == nil {
		return
	}
	if rep.features == nil {
		rep.features = map[string]bool{}
	}
	rep.features[feature] = true
}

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
		rep.add(LevelError, "ICON-01", "icon.svg / icon.png / icon.jpg",
			"缺少图标文件", "在包根目录提供 icon.svg、icon.png 或 icon.jpg（建议 64×64，透明背景）")
		return
	}
	raw, status, rerr := readZipFile(files, found)
	if status != zipReadOK {
		rule := "ICON-02"
		if found != "icon.svg" {
			rule = "ICON-03"
		}
		rep.add(LevelError, rule, found,
			"图标文件存在但无法读取："+zipReadErrMessage(status, rerr),
			"确认图标文件完整且未损坏")
		return
	}
	if found == "icon.svg" {
		if err := validateSVGIcon(raw); err != nil {
			rep.add(LevelError, "ICON-02", found, "SVG 图标无效："+err.Error(),
				"提供完整合法的 SVG 文件，根元素必须是 <svg>")
			return
		}
		if len(raw) < 100 {
			rep.add(LevelWarn, "ICON-02", found, "SVG 内容过小，可能不是有效图标", "确认文件完整")
		}
		return
	}
	if err := validateRasterIcon(found, raw); err != nil {
		rep.add(LevelError, "ICON-03", found, err.Error(),
			"提供真实、未损坏且扩展名与格式一致的 PNG/JPG 图标")
		return
	}
	if len(raw) < 1024 {
		rep.add(LevelWarn, "ICON-03", found,
			fmt.Sprintf("图片仅 %d 字节，可能分辨率过低", len(raw)), "建议使用 64×64 以上的清晰图标")
	}
}

// validateSVGIcon 用 XML 解析确认根元素确实是 <svg>，注释/文本中的伪 <svg> 不算。
func validateSVGIcon(raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return fmt.Errorf("文件为空")
	}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	root := ""
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("XML 解析失败：%v", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				if root != "" {
					return fmt.Errorf("包含多个根元素")
				}
				root = t.Name.Local
			}
			depth++
		case xml.EndElement:
			if depth > 0 {
				depth--
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace([]byte(t))) > 0 {
				return fmt.Errorf("根元素之外包含文本")
			}
		}
	}
	if depth != 0 {
		return fmt.Errorf("XML 元素未正确闭合")
	}
	if root == "" {
		return fmt.Errorf("未找到 XML 根元素（纯注释或纯文本不是有效 SVG）")
	}
	if root != "svg" {
		return fmt.Errorf("根元素是 <%s>，不是 <svg>", root)
	}
	return nil
}

// validateRasterIcon 验证 PNG/JPG 魔数，并用 image.DecodeConfig 实际解析尺寸。
func validateRasterIcon(name string, raw []byte) error {
	switch name {
	case "icon.png":
		pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
		if len(raw) < len(pngMagic) || !bytes.HasPrefix(raw, pngMagic) {
			return fmt.Errorf("PNG 图标魔数签名无效")
		}
	case "icon.jpg":
		if len(raw) < 3 || raw[0] != 0xFF || raw[1] != 0xD8 || raw[2] != 0xFF {
			return fmt.Errorf("JPG 图标魔数签名无效（应以 FF D8 FF 开头）")
		}
	default:
		return fmt.Errorf("不支持的图标格式 %q", name)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("图标解码失败：%v", err)
	}
	want := "png"
	if name == "icon.jpg" {
		want = "jpeg"
	}
	if format != want {
		return fmt.Errorf("图标实际格式为 %s，与文件名 %s 不一致", format, name)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("图标尺寸非法：%dx%d", cfg.Width, cfg.Height)
	}
	return nil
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
		raw, status, rerr := readZipFile(files, p)
		if status != zipReadOK {
			rep.add(LevelError, "SKILL-03", p,
				"SKILL.md 存在但无法读取："+zipReadErrMessage(status, rerr),
				"确认 SKILL.md 完整且未损坏，大小不超过单文件上限")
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
		body := frontmatterBody(content)
		if len([]rune(strings.TrimSpace(body))) < 80 {
			rep.add(LevelInfo, "SKILL-05", p,
				"Skill 正文内容较少",
				"建议列出可用工具/命令、参数表格、使用示例与注意事项")
		}
	}
}

// parseFrontmatter 解析 SKILL.md 的 YAML frontmatter（仅需 name/description 等顶层简单键值）。
// 规则：首行必须是精确的 "---"；结束行必须是整行精确的 "---"；缩进行属于嵌套结构，
// 不参与顶层键解析；支持 key: value # 注释、基础引号与反转义。
func parseFrontmatter(content string) (map[string]string, error) {
	lines := normalizedFrontmatterLines(content)
	if len(lines) == 0 || lines[0] != "---" {
		return nil, nil
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("缺少整行结束 ---")
	}

	out := map[string]string{}
	for _, line := range lines[1:end] {
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue // 缩进行是嵌套 YAML，不是顶层字段
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") ||
			trimmed == "-" || strings.HasPrefix(trimmed, "- ") {
			continue
		}
		colon := findYAMLColon(line)
		if colon <= 0 {
			continue
		}
		key := parseYAMLScalar(line[:colon])
		if key == "" {
			continue
		}
		out[key] = parseYAMLScalar(line[colon+1:])
	}
	return out, nil
}

func normalizedFrontmatterLines(content string) []string {
	s := strings.TrimPrefix(content, "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

func frontmatterBody(content string) string {
	lines := normalizedFrontmatterLines(content)
	if len(lines) == 0 || lines[0] != "---" {
		return content
	}
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			return strings.Join(lines[i+1:], "\n")
		}
	}
	return content
}

func findYAMLColon(line string) int {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
				continue
			}
			if c == quote {
				if quote == '\'' && i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == ':' {
			return i
		}
	}
	return -1
}

func findClosingQuote(s string, start int, quote byte) int {
	for i := start + 1; i < len(s); i++ {
		if quote == '"' && s[i] == '\\' {
			i++
			continue
		}
		if s[i] == quote {
			if quote == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			return i
		}
	}
	return -1
}

func unescapeBasicDouble(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '"':
				b.WriteByte('"')
			case '\\':
				b.WriteByte('\\')
			case '/':
				b.WriteByte('/')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseYAMLScalar(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	switch v[0] {
	case '"':
		if end := findClosingQuote(v, 0, '"'); end > 0 {
			var out string
			if err := json.Unmarshal([]byte(v[:end+1]), &out); err == nil {
				return out
			}
			return unescapeBasicDouble(v[1:end])
		}
	case '\'':
		if end := findClosingQuote(v, 0, '\''); end > 0 {
			return strings.ReplaceAll(v[1:end], "''", "'")
		}
	}
	return stripYAMLInlineComment(v)
}

// stripYAMLInlineComment 去掉引号外、以空白分隔的 # 行内注释。
func stripYAMLInlineComment(v string) string {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == '"' || c == '\'' {
			if end := findClosingQuote(v, i, c); end > i {
				i = end
				continue
			}
		}
		if c == '#' && (i == 0 || v[i-1] == ' ' || v[i-1] == '\t') {
			return strings.TrimSpace(v[:i])
		}
	}
	return strings.TrimSpace(v)
}

// ─── 8. 安全扫描 ──────────────────────────────────────────────────────────

var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"疑似私钥", regexp.MustCompile(`-----BEGIN (RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----`)},
	{"疑似 AWS Access Key", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"疑似 GitHub Token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`)},
	{"疑似 OpenAI Key", regexp.MustCompile(`sk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{32,}`)},
	{"疑似 Slack Token", regexp.MustCompile(`xox[baprs]-[0-9A-Za-z-]{10,}`)},
	{"疑似 JWT", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.`)},
}

// 明显的占位符/示例值，不算泄露
var placeholderHints = []string{
	"your_", "your-", "xxx", "<", ">", "${", "$", "{{", "}}", "example",
	"changeme", "placeholder", "test-token", "dummy", "fake", "***", "redacted",
	"sample", "process.env", "os.getenv", "getenv", "示例", "请填写", "替换为", "你的",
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

var (
	quotedKVRe = regexp.MustCompile(`"((?:[^"\\\r\n]|\\.)*)"\s*:\s*"((?:[^"\\\r\n]|\\.)*)"`)
	inlineKVRe = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_.-]*)\s*[:=]\s*["']([^"'\r\n]+)["']`)
	lineKVRe   = regexp.MustCompile(`^\s*(?:export\s+|const\s+|let\s+|var\s+|static\s+|final\s+|readonly\s+)?["']?([A-Za-z_][A-Za-z0-9_.-]*)["']?\s*(?::=|[:=])\s*(.*)$`)
	hexSecret  = regexp.MustCompile(`^[0-9a-fA-F]{32,}$`)
	envVarName = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)

	// 保留 longSecretRe 兼容旧规则标识；实际扫描使用结构化键值解析以覆盖
	// camelCase / 大写键、YAML、.env、shell 与脚本中的赋值。
	longSecretRe = regexp.MustCompile(`(?i)"([A-Za-z0-9_.-]*(?:token|key|secret|password|passwd|credential|authorization|bearer)[A-Za-z0-9_.-]*)"\s*:\s*"([^"\r\n]{24,})"`)
)

// scanTextCandidate 返回该条目是否可能是文本凭证载体。
// 常见图片/压缩包/音视频/字体/可执行文件按扩展名跳过，其余文本、脚本、
// 凭证文件（.pem/.key/.env/.sh 等）以及无扩展名文件都进入扫描。
func scanTextCandidate(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico", ".pdf",
		".zip", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar", ".tar",
		".jar", ".war", ".class", ".exe", ".dll", ".so", ".dylib",
		".woff", ".woff2", ".ttf", ".otf", ".eot",
		".mp3", ".mp4", ".mov", ".avi", ".wav", ".ogg", ".flac", ".webm", ".mkv",
		".docx", ".xlsx", ".pptx", ".odt":
		return false
	}
	return true
}

func looksLikeBinary(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	n := len(raw)
	if n > 512 {
		n = 512
	}
	for _, b := range raw[:n] {
		if b == 0 {
			return true
		}
	}
	prefixes := [][]byte{
		{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'},
		{0xFF, 0xD8, 0xFF},
		[]byte("GIF8"),
		[]byte("%PDF-"),
		[]byte("PK\x03\x04"),
		[]byte("\x1f\x8b"),
		[]byte("\x7fELF"),
	}
	for _, p := range prefixes {
		if bytes.HasPrefix(raw, p) {
			return true
		}
	}
	return false
}

func unescapeJSONLike(s string) string {
	var out string
	if err := json.Unmarshal([]byte(`"`+s+`"`), &out); err == nil {
		return out
	}
	return s
}

func parseLineValue(rest string) string {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return ""
	}
	switch rest[0] {
	case '"':
		if end := findClosingQuote(rest, 0, '"'); end > 0 {
			return unescapeJSONLike(rest[1:end])
		}
	case '\'':
		if end := findClosingQuote(rest, 0, '\''); end > 0 {
			return strings.ReplaceAll(rest[1:end], "''", "'")
		}
	}
	rest = stripYAMLInlineComment(rest)
	rest = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), ",;"))
	return rest
}

// credentialKeyLike 识别 token/key/secret/password 等凭证类键名，
// 覆盖 camelCase、PascalCase、SNAKE_CASE 与 kebab-case。
func credentialKeyLike(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = strings.NewReplacer("_", "", "-", "", ".", "", " ", "", "/", "").Replace(norm)
	if norm == "" {
		return false
	}
	for _, ex := range []string{
		"publickey", "primarykey", "foreignkey", "sortkey", "partitionkey",
		"cachekey", "rowkey", "hashkey", "hotkey", "keyboard", "keyword",
		"keyname", "keytype", "keynote", "keyframe", "monkey", "donkey", "turkey",
		"tokenizer",
	} {
		if strings.Contains(norm, ex) {
			return false
		}
	}
	for _, w := range []string{
		"token", "secret", "password", "passwd", "pwd", "credential",
		"authorization", "bearer", "apikey", "accesskey", "privatekey",
		"clientsecret", "encryptionkey", "signingkey", "sessionkey", "key",
	} {
		if strings.Contains(norm, w) {
			return true
		}
	}
	return false
}

// highConfidenceSecretValue 只对高置信的高熵/长十六进制值报告 SEC-02，
// 跳过占位符、URL、路径、环境变量名与短值，降低正常示例误报。
func highConfidenceSecretValue(val string) (string, bool) {
	v := strings.TrimSpace(val)
	if v == "" {
		return "", false
	}
	low := strings.ToLower(v)
	for _, scheme := range []string{"bearer ", "basic ", "token ", "authorization "} {
		if strings.HasPrefix(low, scheme) {
			v = strings.TrimSpace(v[len(scheme):])
			low = strings.ToLower(v)
			break
		}
	}
	v = strings.Trim(v, "\"'`")
	if v == "" || isPlaceholder(v) {
		return "", false
	}
	if len(v) < 24 {
		return "", false
	}
	if strings.ContainsAny(v, " \t\r\n") {
		return "", false
	}
	if strings.Contains(v, "://") || strings.HasPrefix(v, "/") || strings.HasPrefix(v, ".") ||
		strings.HasPrefix(v, "$") || strings.HasPrefix(v, "%") ||
		strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
		return "", false
	}
	if envVarName.MatchString(v) {
		return "", false
	}
	if hexSecret.MatchString(v) {
		return v, true
	}
	if hasHighEntropy(v) {
		return v, true
	}
	return "", false
}

func scanSecrets(files map[string]*zip.File, rep *ConnectorReport) {
	var names []string
	for p := range files {
		if scanTextCandidate(p) {
			names = append(names, p)
		}
	}
	sort.Strings(names)

	for _, p := range names {
		raw, status, rerr := readZipFile(files, p)
		if status == zipReadTooLarge {
			// 聚合预算阶段已给出 ZIP-03 阻断错误，这里不重复刷屏。
			continue
		}
		if status != zipReadOK {
			if status != zipReadMissing {
				rep.add(LevelError, "ZIP-02", p,
					"文件存在但无法读取："+zipReadErrMessage(status, rerr),
					"确认 zip 包未损坏、CRC 正确且条目可读")
			}
			continue
		}
		if looksLikeBinary(raw) {
			continue
		}
		content := string(raw)

		// SEC-01：每种模式遍历全部匹配；占位符只跳过当前这一处匹配，
		// 不会让前面的示例值屏蔽后面的真实凭证。
		knownValues := map[string]bool{}
		for _, sp := range secretPatterns {
			seenLoc := map[string]bool{}
			for _, loc := range sp.re.FindAllString(content, -1) {
				if isPlaceholder(loc) {
					continue
				}
				knownValues[loc] = true
				if seenLoc[loc] {
					continue
				}
				seenLoc[loc] = true
				rep.add(LevelError, "SEC-01", p,
					"检测到"+sp.name+"（硬编码凭证）",
					"规范禁止硬编码真实 Token/密钥；请改用 ${VAR} 占位符或 OAuth")
			}
		}

		// SEC-02：解析 JSON/键值/脚本中的凭证类键，值达到高熵/长十六进制才阻断，
		// 避免把普通示例说明误判为真实密钥。
		reported := map[string]bool{}
		reportCandidate := func(key, val string) {
			if !credentialKeyLike(key) {
				return
			}
			norm, ok := highConfidenceSecretValue(val)
			if !ok {
				return
			}
			for hit := range knownValues {
				if strings.Contains(norm, hit) || strings.Contains(hit, norm) {
					return // 已由 SEC-01 报告，避免重复计数
				}
			}
			dedupe := strings.ToLower(key) + "\x00" + norm
			if reported[dedupe] {
				return
			}
			reported[dedupe] = true
			rep.add(LevelError, "SEC-02", p,
				fmt.Sprintf("字段 %s 的值看起来像真实密钥/凭证（高熵或长十六进制串）", key),
				"真实凭证不应写入包内；请改用 ${VAR} 占位符或示例占位值")
		}

		for _, m := range quotedKVRe.FindAllStringSubmatch(content, -1) {
			reportCandidate(unescapeJSONLike(m[1]), unescapeJSONLike(m[2]))
		}
		for _, m := range inlineKVRe.FindAllStringSubmatch(content, -1) {
			reportCandidate(m[1], m[2])
		}
		for _, line := range strings.Split(content, "\n") {
			line = strings.TrimSuffix(line, "\r")
			m := lineKVRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			reportCandidate(m[1], parseLineValue(m[2]))
		}
	}
}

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
	for f := range rep.features {
		features[f] = true
	}
	// 从配置推断
	if meta != nil {
		switch stringVal(meta, "auth_mode") {
		case "token":
			features["token"] = true
		case "server-side":
			features["server_auth"] = true
			features["server-side"] = true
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
		if need == "" || compareSemver(v, need) > 0 {
			need = v
		}
		if strictFeatures[f] && (needStrict == "" || compareSemver(v, needStrict) > 0) {
			needStrict = v
		}
	}

	minField := rules.MinVersionField
	maxField := rules.MaxVersionField

	// 无论是否存在 strict 特性、是否声明 min，min/max 字段只要出现就必须
	// 校验类型/格式；min、max 均有效时再比较版本区间。
	minPresent := false
	minStr := ""
	minValid := false
	if raw, exists := meta[minField]; exists {
		minPresent = true
		if s, ok := raw.(string); !ok {
			rep.add(LevelError, "VER-01", minField,
				minField+" 类型应为 string", "改为 x.y.z 版本字符串，内容可为空")
		} else {
			minStr = s
			if s != "" {
				if _, err := parseSemver(s); err != nil {
					rep.add(LevelError, "VER-01", minField,
						fmt.Sprintf("%s %q 不是合法语义化版本号：%v", minField, s, err),
						"格式如 \"4.24.0\"，各段为不超过 uint64 上限的非负整数")
				} else {
					minValid = true
				}
			}
		}
	}
	maxStr := ""
	maxValid := false
	if raw, exists := meta[maxField]; exists {
		if s, ok := raw.(string); !ok {
			rep.add(LevelError, "VER-01", maxField,
				maxField+" 类型应为 string", "改为 x.y.z 版本字符串，内容可为空")
		} else {
			maxStr = s
			if s != "" {
				if _, err := parseSemver(s); err != nil {
					rep.add(LevelError, "VER-01", maxField,
						fmt.Sprintf("%s %q 不是合法语义化版本号：%v", maxField, s, err),
						"格式如 \"5.9.9\"，各段为不超过 uint64 上限的非负整数")
				} else {
					maxValid = true
				}
			}
		}
	}
	if minValid && maxValid && compareSemver(minStr, maxStr) > 0 {
		rep.add(LevelError, "VER-04", maxField,
			fmt.Sprintf("%s (%s) 小于 %s (%s)", maxField, maxStr, minField, minStr),
			"修正版本区间，确保 max >= min")
	}

	declared := minStr

	// 无阻断性特性时，只对文案类字段给出提示
	if needStrict == "" {
		if declared == "" && need != "" && !minPresent {
			rep.add(LevelInfo, "VER-05", minField,
				fmt.Sprintf("包内使用了多语言/示例等字段（速查表标注需 v%s+），未声明 %s", need, minField),
				"这些字段在「字段详解」中标注为基础字段，通常可省略；如面向较新客户端可声明 \""+need+"\"")
		}
		return
	}

	if declared == "" {
		if minPresent {
			return // min 字段已存在但类型非法，已报 VER-01
		}
		// 未声明不阻断（允许留空），仅提示
		rep.add(LevelInfo, "VER-02", minField,
			fmt.Sprintf("使用了需要 v%s+ 的特性，但未声明 %s", needStrict, minField),
			fmt.Sprintf("如面向较新客户端，可在 connector-meta.json 添加 \"%s\": \"%s\"", minField, needStrict))
		return
	}
	if !minValid {
		return
	}
	if compareSemver(declared, needStrict) < 0 {
		rep.add(LevelError, "VER-03", minField,
			fmt.Sprintf("声明 %s，但使用的特性要求至少 %s", declared, needStrict),
			fmt.Sprintf("改为 \"%s\" 或更高", needStrict))
	}
}

// parseSemver 严格解析 x.y.z，每段使用 ParseUint 检查溢出。
func parseSemver(s string) ([3]uint64, error) {
	var out [3]uint64
	if !semverRe.MatchString(s) {
		return out, fmt.Errorf("格式应为 x.y.z（仅数字段）")
	}
	parts := strings.Split(s, ".")
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return out, fmt.Errorf("版本段 %q 超出 uint64 范围或非法", p)
		}
		out[i] = n
	}
	return out, nil
}

func compareSemver(a, b string) int {
	pa, errA := parseSemver(a)
	pb, errB := parseSemver(b)
	if errA != nil || errB != nil {
		return 0
	}
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// ─── URL 协议安全判定 ─────────────────────────────────────────────────────

func urlSchemeOf(s string) string {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Scheme)
}

func isHTTPURL(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if strings.HasPrefix(low, "http://") {
		return true
	}
	return urlSchemeOf(s) == "http"
}

func isHTTPSURL(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if strings.HasPrefix(low, "https://") {
		return true
	}
	return urlSchemeOf(s) == "https"
}

func startsHTTPOrHTTPS(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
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
