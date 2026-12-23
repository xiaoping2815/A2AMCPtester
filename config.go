package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

const SchemaVersion = 2

var idSeq uint64

// NewID 用时间戳+自增序列生成 ID，避免重启后序号归零造成的 ID 重复
func NewID(prefix string) string {
	n := atomic.AddUint64(&idSeq, 1)
	return fmt.Sprintf("%s-%x%x", prefix, time.Now().UnixNano(), n)
}

// ─── AuthConfig ─────────────────────────────────────────────────────────

// AuthConfig 鉴权信息。type 取值：none / bearer / oauth
// oauth 时由 OAuthState 承载完整授权上下文（发现结果、client、token）。
type AuthConfig struct {
	Type          string `json:"type"`
	Token         string `json:"token,omitempty"`
	ClientID      string `json:"client_id,omitempty"`
	ClientSecret  string `json:"client_secret,omitempty"`
	AuthURL       string `json:"auth_url,omitempty"`
	TokenURL      string `json:"token_url,omitempty"`
	Scope         string `json:"scope,omitempty"`
	RedirectPort  uint16 `json:"redirect_port,omitempty"`
	AccessToken   string `json:"access_token,omitempty"`
	RefreshToken  string `json:"refresh_token,omitempty"`
	OAuth         *OAuthState `json:"oauth,omitempty"`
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
		if a.OAuth != nil && a.OAuth.AccessToken != "" {
			if a.OAuth.ExpiresAt > 0 && time.Now().Unix() >= a.OAuth.ExpiresAt {
				return "OAuth(已过期)"
			}
			return "OAuth ✓"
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
			// 过期前自动刷新；刷新失败则退回已有 token（由服务端最终判定）
			if _, err := a.OAuth.EnsureFreshToken(); err == nil || a.OAuth.AccessToken != "" {
				t = a.OAuth.AccessToken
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
		if err == nil {
			line := strings.SplitN(string(data), "\n", 2)[0]
			return strings.TrimSpace(line)
		}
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
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	URL             string    `json:"url"`
	Auth            AuthConfig `json:"auth"`
	ProtocolVersion string    `json:"protocol_version"`
}

type A2AAgentConfig struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	URL    string     `json:"url"`
	Auth   AuthConfig `json:"auth"`
}

type OpenAIConfig struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	APIKey      string `json:"api_key"`
	Model       string `json:"model"`
	Temperature float32 `json:"temperature"`
	MaxTokens   uint32  `json:"max_tokens"`
	SystemPrompt string `json:"system_prompt"`
}

type AppConfig struct {
	SchemaVersion   uint32           `json:"schema_version"`
	Profile         string           `json:"profile"`
	ToolVersion     string           `json:"tool_version"`
	ProtocolVersions []string        `json:"protocol_versions"`
	MCPServers      []McpServerConfig `json:"mcp_servers"`
	A2AAgents       []A2AAgentConfig  `json:"a2a_agents"`
	OpenAICfgs      []OpenAIConfig   `json:"openai_configs"`
}

func DefaultVersions() []string {
	return []string{"2026-07-28", "2025-11-25"}
}

func ConfigPath() string {
	if p := os.Getenv("A2AMCP_CONFIG"); p != "" {
		return p
	}
	// 优先：用户数据目录（Mac: ~/Library/Application Support/A2AMCP/）
	if home, err := os.UserHomeDir(); err == nil {
		switch runtime.GOOS {
		case "darwin":
			dir := filepath.Join(home, "Library", "Application Support", "A2AMCP")
			os.MkdirAll(dir, 0755)
			return filepath.Join(dir, "config.json")
		case "windows":
			dir := filepath.Join(os.Getenv("APPDATA"), "A2AMCP")
			os.MkdirAll(dir, 0755)
			return filepath.Join(dir, "config.json")
		default: // linux
			dir := filepath.Join(home, ".config", "a2amcp")
			os.MkdirAll(dir, 0755)
			return filepath.Join(dir, "config.json")
		}
	}
	// 兜底：exe 同目录
	exe, _ := os.Executable()
	return filepath.Join(filepath.Dir(exe), "config.json")
}

// stripBOM 去掉 UTF-8 BOM；Windows 记事本/PowerShell 保存的 JSON 常带 BOM，
// 而 encoding/json 会因其直接报错，导致配置被当成空文件。
func stripBOM(b []byte) []byte {
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

func LoadConfig() (*AppConfig, string) {
	path := ConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return defaultConfig(), ""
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
		SchemaVersion:   SchemaVersion,
		Profile:         "stable",
		ToolVersion:     currentVersion,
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
	for i := range c.A2AAgents {
		if c.A2AAgents[i].ID == "" {
			c.A2AAgents[i].ID = NewID("a2a")
		}
	}
	for i := range c.OpenAICfgs {
		if c.OpenAICfgs[i].ID == "" {
			c.OpenAICfgs[i].ID = NewID("ai")
		}
	}
}

func (c *AppConfig) Save() error {
	path := ConfigPath()
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func (c *AppConfig) IsProd() bool {
	p := strings.ToLower(c.Profile)
	return strings.Contains(p, "prod") || strings.Contains(p, "生产")
}

func ValidateURL(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Errorf("URL 不能为空")
	}
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return fmt.Errorf("URL 必须以 http:// 或 https:// 开头")
	}
	if strings.Contains(s, " ") {
		return fmt.Errorf("URL 不能包含空格")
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
