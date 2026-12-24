package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const SchemaVersion = 2

var idSeq uint64

// configIOMu 串行化进程内所有配置文件读写（LoadConfig / SaveTo / 自动刷新写回），
// 避免并发保存互相覆盖或损坏。锁顺序约定：需要同时持有时先 configIOMu，再 OAuthState.mu；
// 任何已经持有 OAuthState.mu 的代码都不要再去获取 configIOMu（BearerHeader 在
// EnsureFreshToken 返回、OAuthState 锁释放后才调用持久化 helper）。
var configIOMu sync.Mutex

// renameConfigFile 供原子保存使用；独立成变量便于测试注入替换失败（生产环境始终是 os.Rename）。
var renameConfigFile = os.Rename

// NewID 用时间戳+自增序列生成 ID，避免重启后序号归零造成的 ID 重复
func NewID(prefix string) string {
	n := atomic.AddUint64(&idSeq, 1)
	return fmt.Sprintf("%s-%x%x", prefix, time.Now().UnixNano(), n)
}

// ─── AuthConfig ─────────────────────────────────────────────────────────

// AuthConfig 鉴权信息。type 取值：none / bearer / oauth
// oauth 时由 OAuthState 承载完整授权上下文（发现结果、client、token）。
type AuthConfig struct {
	Type         string      `json:"type"`
	Token        string      `json:"token,omitempty"`
	ClientID     string      `json:"client_id,omitempty"`
	ClientSecret string      `json:"client_secret,omitempty"`
	AuthURL      string      `json:"auth_url,omitempty"`
	TokenURL     string      `json:"token_url,omitempty"`
	Scope        string      `json:"scope,omitempty"`
	RedirectPort uint16      `json:"redirect_port,omitempty"`
	AccessToken  string      `json:"access_token,omitempty"`
	RefreshToken string      `json:"refresh_token,omitempty"`
	OAuth        *OAuthState `json:"oauth,omitempty"`
}

func (a *AuthConfig) Kind() string { return a.Type }
func (a *AuthConfig) Label() string {
	switch a.Type {
	case "bearer":
		if a.Token == "" {
			return "Bearer(空)"
		}
		return "Bearer"
	case "oauth":
		if a.OAuth != nil {
			snap := a.OAuth.Snapshot()
			if snap.AccessToken != "" {
				if snap.ExpiresAt > 0 && time.Now().Unix() >= snap.ExpiresAt {
					return "OAuth(已过期)"
				}
				return "OAuth ✓"
			}
		}
		if a.AccessToken != "" {
			return "OAuth ✓"
		}
		return "OAuth(未授权)"
	default:
		return "无鉴权"
	}
}

func (a *AuthConfig) BearerHeader() string {
	var t string
	switch a.Type {
	case "bearer":
		t = ResolveSecret(a.Token)
	case "oauth":
		if a.OAuth != nil {
			// 过期前自动刷新（内部持锁并串行化）；刷新失败则退回已有 token（由服务端最终判定）。
			refreshed, err := a.OAuth.EnsureFreshToken()
			snap := a.OAuth.Snapshot()
			if err == nil || snap.AccessToken != "" {
				t = snap.AccessToken
			}
			if refreshed && err == nil {
				// 同步内存顶层字段，并把刷新结果持久化到磁盘配置的对应 MCP 条目。
				// 自动刷新只改内存的话，进程重启或下次 LoadConfig 后令牌就丢了。
				a.AccessToken = snap.AccessToken
				a.RefreshToken = snap.RefreshToken
				// 此时 EnsureFreshToken 已释放 OAuthState.mu，不会与 Save 形成锁环路。
				persistRefreshedOAuth(ConfigPath(), snap)
			}
		}
		if t == "" {
			t = ResolveSecret(a.AccessToken)
		}
	}
	if t == "" {
		return ""
	}
	return "Bearer " + t
}

func ResolveSecret(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "env:") {
		return os.Getenv(strings.TrimPrefix(v, "env:"))
	}
	if strings.HasPrefix(v, "file:") {
		data, err := os.ReadFile(strings.TrimPrefix(v, "file:"))
		if err != nil {
			// 文件缺失/不可读时返回空串，绝不能把 "file:路径" 字面量当密钥发送。
			return ""
		}
		line := strings.SplitN(string(data), "\n", 2)[0]
		return strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))
	}
	return v
}

func MaskSecret(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "env:") || strings.HasPrefix(v, "file:") {
		return v
	}
	if len(v) <= 6 {
		return "****"
	}
	return v[:3] + "****"
}

// ─── Config ─────────────────────────────────────────────────────────────

type McpServerConfig struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	URL             string        `json:"url"`
	Auth            AuthConfig    `json:"auth"`
	ProtocolVersion string        `json:"protocol_version"`
	Expect          *ExpectConfig `json:"expect,omitempty"`
}

type A2AAgentConfig struct {
	ID     string        `json:"id"`
	Name   string        `json:"name"`
	URL    string        `json:"url"`
	Auth   AuthConfig    `json:"auth"`
	Expect *ExpectConfig `json:"expect,omitempty"`
}

type OpenAIConfig struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	BaseURL      string  `json:"base_url"`
	APIKey       string  `json:"api_key"`
	Model        string  `json:"model"`
	Temperature  float32 `json:"temperature"`
	MaxTokens    uint32  `json:"max_tokens"`
	SystemPrompt string  `json:"system_prompt"`
}

type AppConfig struct {
	SchemaVersion    uint32            `json:"schema_version"`
	Profile          string            `json:"profile"`
	ToolVersion      string            `json:"tool_version"`
	ProtocolVersions []string          `json:"protocol_versions"`
	MCPServers       []McpServerConfig `json:"mcp_servers"`
	A2AAgents        []A2AAgentConfig  `json:"a2a_agents"`
	OpenAICfgs       []OpenAIConfig    `json:"openai_configs"`
}

func DefaultVersions() []string {
	return []string{"2026-07-28", "2025-11-25"}
}

// configDir 返回配置目录的绝对路径；Windows 下 APPDATA 为空/非绝对路径时依次回退到
// os.UserConfigDir、用户主目录 .config/a2amcp。无法确定时返回空串，由 ConfigPath 兜底。
func configDir() string {
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
			return filepath.Join(home, "Library", "Application Support", "A2AMCP")
		}
	case "windows":
		if appdata := strings.TrimSpace(os.Getenv("APPDATA")); appdata != "" && filepath.IsAbs(appdata) {
			return filepath.Join(appdata, "A2AMCP")
		}
		if uc, err := os.UserConfigDir(); err == nil && uc != "" && filepath.IsAbs(uc) {
			return filepath.Join(uc, "A2AMCP")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
			return filepath.Join(home, ".config", "a2amcp")
		}
	default: // linux / 其它类 Unix
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			return filepath.Join(xdg, "a2amcp")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
			return filepath.Join(home, ".config", "a2amcp")
		}
	}
	// 跨平台兜底
	if uc, err := os.UserConfigDir(); err == nil && uc != "" && filepath.IsAbs(uc) {
		return filepath.Join(uc, "a2amcp")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
		return filepath.Join(home, ".config", "a2amcp")
	}
	return ""
}

// ConfigPath 返回配置文件路径。优先 A2AMCP_CONFIG；否则使用用户配置目录。
// 只计算路径，不创建目录/文件（不会修改磁盘）；目录由 SaveTo 按 0700 创建。
// 无论环境变量如何，都保证返回绝对路径（Windows APPDATA 为空时也不会生成相对路径）。
func ConfigPath() string {
	if p := os.Getenv("A2AMCP_CONFIG"); p != "" {
		return p
	}
	if dir := configDir(); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	// 兜底：可执行文件同目录（os.Executable 通常返回绝对路径）
	if exe, err := os.Executable(); err == nil && filepath.IsAbs(exe) {
		return filepath.Join(filepath.Dir(exe), "config.json")
	}
	// 最后的兜底：系统临时目录下的 a2amcp 子目录，仍保证是绝对路径。
	if tmp := os.TempDir(); tmp != "" && filepath.IsAbs(tmp) {
		return filepath.Join(tmp, "a2amcp", "config.json")
	}
	if wd, err := os.Getwd(); err == nil && filepath.IsAbs(wd) {
		return filepath.Join(wd, "config.json")
	}
	// 理论上不可达；仍返回带根目录的路径，避免相对路径写到当前工作目录。
	return filepath.Join(string(filepath.Separator), "a2amcp", "config.json")
}

// stripBOM 去掉 UTF-8 BOM；Windows 记事本/PowerShell 保存的 JSON 常带 BOM，
// 而 encoding/json 会因其直接报错，导致配置被当成空文件。
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

// LoadConfig 读取配置。读取/解析失败时返回 defaultConfig() 与非空错误文本，
// 且绝不修改磁盘上的配置文件；配置文件不存在视为首次运行，返回默认配置和空错误文本。
// 注意：内部使用已持有 configIOMu 的 loadConfigLocked，避免重入全局锁。
func LoadConfig() (*AppConfig, string) {
	configIOMu.Lock()
	defer configIOMu.Unlock()
	return loadConfigLocked(ConfigPath())
}

func loadConfigLocked(path string) (*AppConfig, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return defaultConfig(), ""
		}
		return defaultConfig(), fmt.Sprintf("配置读取失败（%s）：%s", path, err)
	}
	var cfg AppConfig
	if err := json.Unmarshal(stripBOM(data), &cfg); err != nil {
		return defaultConfig(), fmt.Sprintf("配置解析失败（%s）：%s", path, err)
	}
	cfg.migrate()
	return &cfg, ""
}

func defaultConfig() *AppConfig {
	return &AppConfig{
		SchemaVersion:    SchemaVersion,
		Profile:          "stable",
		ToolVersion:      currentVersion,
		ProtocolVersions: DefaultVersions(),
	}
}

func (c *AppConfig) migrate() {
	if c.SchemaVersion < SchemaVersion {
		c.SchemaVersion = SchemaVersion
	}
	if c.Profile == "" {
		c.Profile = "stable"
	}
	if c.ToolVersion == "" {
		c.ToolVersion = currentVersion
	}
	if len(c.ProtocolVersions) == 0 {
		c.ProtocolVersions = DefaultVersions()
	}
	for i := range c.MCPServers {
		if c.MCPServers[i].ID == "" {
			c.MCPServers[i].ID = NewID("mcp")
		}
	}
	seenMCP := map[string]bool{}
	for i := range c.MCPServers {
		if seenMCP[c.MCPServers[i].ID] {
			c.MCPServers[i].ID = NewID("mcp")
		}
		seenMCP[c.MCPServers[i].ID] = true
	}
	for i := range c.A2AAgents {
		if c.A2AAgents[i].ID == "" {
			c.A2AAgents[i].ID = NewID("a2a")
		}
	}
	seenA2A := map[string]bool{}
	for i := range c.A2AAgents {
		if seenA2A[c.A2AAgents[i].ID] {
			c.A2AAgents[i].ID = NewID("a2a")
		}
		seenA2A[c.A2AAgents[i].ID] = true
	}
	for i := range c.OpenAICfgs {
		if c.OpenAICfgs[i].ID == "" {
			c.OpenAICfgs[i].ID = NewID("ai")
		}
	}
	seenAI := map[string]bool{}
	for i := range c.OpenAICfgs {
		if seenAI[c.OpenAICfgs[i].ID] {
			c.OpenAICfgs[i].ID = NewID("ai")
		}
		seenAI[c.OpenAICfgs[i].ID] = true
	}
}

// Save 把配置原子写入 ConfigPath()。
func (c *AppConfig) Save() error {
	return c.SaveTo(ConfigPath())
}

// SaveTo 把配置原子写入指定路径（CLI 的 --save 等使用）。
// 同一目录临时文件（0600）→ Write → Sync → Close → Rename；任一步失败都会清理临时文件，
// 且不会破坏目标路径上已有的旧配置。目录不存在时按 0700 创建。
func (c *AppConfig) SaveTo(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("配置保存路径为空")
	}
	configIOMu.Lock()
	defer configIOMu.Unlock()
	return writeConfigFileAtomic(c, path)
}

// writeConfigFileAtomic 原子写配置；调用方必须已持有 configIOMu（或为独占磁盘对象的内部流程）。
func writeConfigFileAtomic(c *AppConfig, path string) error {
	if c == nil {
		return fmt.Errorf("配置为空")
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("创建配置目录失败: %w", err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".a2amcp-config-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置文件失败: %w", err)
	}
	tmpName := tmp.Name()
	closed := false
	cleanup := func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0600); err != nil {
		cleanup()
		return fmt.Errorf("设置临时配置文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("写入临时配置文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("同步临时配置文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		_ = os.Remove(tmpName)
		return fmt.Errorf("关闭临时配置文件失败: %w", err)
	}
	closed = true
	if err := renameConfigFile(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	return nil
}

// matchOAuthServerForPersist 在磁盘配置中查找与刷新后 OAuth 状态对应的 MCP Server。
// 以 OAuth.ResourceServer 和 ClientID 组合打分匹配：两者都满足最优先，仅一个满足次之；
// 最高分并列（无法唯一确定）或都不匹配时返回 -1，宁可不写也不覆盖错误条目。
func (c *AppConfig) matchOAuthServerForPersist(snap OAuthSnapshot) int {
	if snap.ResourceServer == "" && snap.ClientID == "" {
		return -1
	}
	best, bestScore := -1, 0
	tie := false
	for i := range c.MCPServers {
		st := c.MCPServers[i].Auth.OAuth
		if st == nil {
			continue
		}
		score := 0
		if snap.ResourceServer != "" && st.ResourceServer == snap.ResourceServer {
			score += 2
		}
		if snap.ClientID != "" && st.ClientID == snap.ClientID {
			score++
		}
		if score == 0 {
			continue
		}
		if score > bestScore {
			best, bestScore, tie = i, score, false
		} else if score == bestScore {
			tie = true
		}
	}
	if best < 0 || tie {
		return -1
	}
	return best
}

// persistRefreshedOAuth 把自动刷新后的令牌字段写回磁盘配置中对应的 MCP Server，
// 同时同步顶层 Auth.AccessToken/Auth.RefreshToken。
// 这是尽力而为的内部 helper：路径为空、文件不存在/不可读、配置无法解析、找不到唯一对应条目，
// 或原子保存失败时都静默跳过，绝不覆盖/损坏磁盘上的配置。
func persistRefreshedOAuth(path string, snap OAuthSnapshot) {
	if strings.TrimSpace(path) == "" {
		return
	}
	configIOMu.Lock()
	defer configIOMu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var disk AppConfig
	if err := json.Unmarshal(stripBOM(raw), &disk); err != nil {
		return // 配置损坏时保持原样，不重写
	}
	idx := disk.matchOAuthServerForPersist(snap)
	if idx < 0 {
		return
	}
	auth := &disk.MCPServers[idx].Auth
	if auth.OAuth == nil {
		return
	}
	auth.OAuth.AccessToken = snap.AccessToken
	auth.OAuth.RefreshToken = snap.RefreshToken
	auth.OAuth.ExpiresAt = snap.ExpiresAt
	auth.OAuth.TokenType = snap.TokenType
	auth.AccessToken = snap.AccessToken
	auth.RefreshToken = snap.RefreshToken
	// 原子替换；失败时 writeConfigFileAtomic 清理临时文件，磁盘保留旧配置。
	_ = writeConfigFileAtomic(&disk, path)
}

func (c *AppConfig) IsProd() bool {
	p := strings.ToLower(c.Profile)
	return strings.Contains(p, "prod") || strings.Contains(p, "生产")
}

func ValidateURL(s string) error {
	if s == "" {
		return fmt.Errorf("URL 不能为空")
	}
	// 先按原始字符串拒绝任何字面空格/控制字符（包含首尾、URL 中间的 tab/换行/NUL 等）。
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("URL 不能包含空格或控制字符")
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		// url.Parse 会拒绝非法端口（如 :abc）、未闭合/非法的 IPv6 方括号（如 http://[::1）、
		// 非法百分号转义、主机中的非法字符等。
		return fmt.Errorf("URL 格式非法: %v", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("URL 必须以 http:// 或 https:// 开头")
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("URL 缺少合法的主机名")
	}
	if u.User != nil {
		return fmt.Errorf("URL 不允许携带用户名/密码，请改用鉴权配置或 env:/file: 凭据引用")
	}
	// 端口必须为 1-65535 的数字；url.Parse 已拒绝非数字端口，这里补充范围与空端口校验。
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("URL 端口非法: 端口为空")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("URL 端口非法: %s", p)
		}
	}
	return nil
}

func ParsePort(s string, def uint16) (uint16, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return def, nil
	}
	var p uint16
	_, err := fmt.Sscanf(s, "%d", &p)
	if err != nil || p == 0 {
		return 0, fmt.Errorf("端口非法: %s", s)
	}
	return p, nil
}
