package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// 回归：Windows APPDATA 为空时 ConfigPath 仍返回绝对路径（回退到用户配置/主目录），
// 不再生成相对路径 "./A2AMCP/config.json"；且 ConfigPath 本身不创建文件/目录。
func TestConfigPathFallbackWhenAppDataEmpty(t *testing.T) {
	t.Setenv("A2AMCP_CONFIG", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	p := ConfigPath()
	if !filepath.IsAbs(p) {
		t.Fatalf("APPDATA 为空时 ConfigPath 应返回绝对路径，got %q", p)
	}
	if filepath.Base(p) != "config.json" {
		t.Errorf("ConfigPath 文件名异常: %q", p)
	}
	if !strings.HasPrefix(strings.ToLower(p), strings.ToLower(home)) {
		t.Errorf("APPDATA 为空时应回退到用户目录 %q 下，got %q", home, p)
	}
	if runtime.GOOS == "windows" {
		want := filepath.Join(home, ".config", "a2amcp", "config.json")
		if p != want {
			t.Errorf("Windows APPDATA 为空兜底路径 = %q，期望 %q", p, want)
		}
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("ConfigPath 不应创建配置文件: stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Dir(p)); !os.IsNotExist(err) {
		t.Errorf("ConfigPath 不应创建配置目录: stat err=%v", err)
	}

	if runtime.GOOS == "windows" {
		appdata := filepath.Join(home, "AppData", "Roaming")
		t.Setenv("APPDATA", appdata)
		want := filepath.Join(appdata, "A2AMCP", "config.json")
		if got := ConfigPath(); got != want {
			t.Errorf("APPDATA 正常时 ConfigPath = %q，期望 %q", got, want)
		}
	}

	// A2AMCP_CONFIG 显式覆盖始终优先
	custom := filepath.Join(home, "explicit", "custom.json")
	t.Setenv("A2AMCP_CONFIG", custom)
	if got := ConfigPath(); got != custom {
		t.Errorf("A2AMCP_CONFIG 覆盖无效: got %q want %q", got, custom)
	}
}

// 回归：SaveTo 写自定义路径（不写 ConfigPath），Save 写 ConfigPath；目录 0700/文件 0600（类 Unix）。
func TestSaveToCustomPathAndSaveUsesConfigPath(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env", "config.json")
	t.Setenv("A2AMCP_CONFIG", envPath)

	cfg := defaultConfig()
	cfg.Profile = "custom-profile"
	cfg.MCPServers = []McpServerConfig{{
		ID: "m1", Name: "saved-custom", URL: "https://example.invalid/mcp",
		Auth: AuthConfig{Type: "none"}, ProtocolVersion: "auto",
	}}

	customDir := filepath.Join(dir, "custom", "nested")
	customPath := filepath.Join(customDir, "my-config.json")
	if err := cfg.SaveTo(customPath); err != nil {
		t.Fatalf("SaveTo 自定义路径失败: %v", err)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Errorf("SaveTo 自定义路径不应同时写 A2AMCP_CONFIG: stat err=%v", err)
	}
	data, err := os.ReadFile(customPath)
	if err != nil {
		t.Fatalf("自定义路径文件未生成: %v", err)
	}
	var onDisk AppConfig
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatalf("自定义路径内容不是合法配置 JSON: %v", err)
	}
	if onDisk.Profile != "custom-profile" || len(onDisk.MCPServers) != 1 || onDisk.MCPServers[0].Name != "saved-custom" {
		t.Errorf("自定义路径保存内容异常: %+v", onDisk)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(customPath); err != nil {
			t.Fatal(err)
		} else if fi.Mode().Perm() != 0600 {
			t.Errorf("配置文件权限 = %o，期望 0600", fi.Mode().Perm())
		}
		if di, err := os.Stat(customDir); err != nil {
			t.Fatal(err)
		} else if di.Mode().Perm() != 0700 {
			t.Errorf("配置目录权限 = %o，期望 0700", di.Mode().Perm())
		}
	}

	// Save() == SaveTo(ConfigPath())
	cfg.Profile = "via-save"
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save 失败: %v", err)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("Save 未写入 ConfigPath: %v", err)
	}
	reloaded, errText := LoadConfig()
	if errText != "" {
		t.Fatalf("LoadConfig 失败: %s", errText)
	}
	if reloaded.Profile != "via-save" || len(reloaded.MCPServers) != 1 || reloaded.MCPServers[0].Name != "saved-custom" {
		t.Errorf("Save→LoadConfig 往返异常: %+v", reloaded)
	}

	if err := cfg.SaveTo(""); err == nil {
		t.Error("SaveTo 空路径应返回错误")
	}
	if err := cfg.SaveTo("   "); err == nil {
		t.Error("SaveTo 空白路径应返回错误")
	}
}

// 回归：原子保存失败（注入 rename 失败）不得破坏目标路径上的旧文件，并清理同目录临时文件。
func TestSaveToAtomicFailurePreservesOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	t.Setenv("A2AMCP_CONFIG", path)

	oldCfg := defaultConfig()
	oldCfg.Profile = "old-profile"
	oldCfg.MCPServers = []McpServerConfig{{ID: "old-id", Name: "old-server", URL: "https://old.example/mcp", ProtocolVersion: "auto"}}
	if err := oldCfg.SaveTo(path); err != nil {
		t.Fatalf("保存旧配置失败: %v", err)
	}
	oldBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	newCfg := defaultConfig()
	newCfg.Profile = "new-profile"
	newCfg.MCPServers = []McpServerConfig{{ID: "new-id", Name: "new-server", URL: "https://new.example/mcp", ProtocolVersion: "auto"}}

	configIOMu.Lock()
	previousRename := renameConfigFile
	renameConfigFile = func(oldpath, newpath string) error {
		return errors.New("injected rename failure")
	}
	configIOMu.Unlock()
	defer func() {
		configIOMu.Lock()
		renameConfigFile = previousRename
		configIOMu.Unlock()
	}()

	if err := newCfg.SaveTo(path); err == nil {
		t.Fatal("注入 rename 失败后 SaveTo 应返回错误")
	}
	gotBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("失败后旧文件丢失: %v", err)
	}
	if !bytes.Equal(gotBytes, oldBytes) {
		t.Errorf("rename 失败后旧配置被破坏:\nold=%q\nnew=%q", oldBytes, gotBytes)
	}
	reloaded, errText := LoadConfig()
	if errText != "" {
		t.Fatalf("失败后旧配置无法解析: %s", errText)
	}
	if reloaded.Profile != "old-profile" || len(reloaded.MCPServers) != 1 || reloaded.MCPServers[0].Name != "old-server" {
		t.Errorf("rename 失败后重新加载内容异常: %+v", reloaded)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config.json" {
			t.Errorf("失败后残留临时/多余文件: %s", e.Name())
		}
	}

	// 恢复 rename 后应能正常原子替换（证明测试只注入了单次失败）。
	configIOMu.Lock()
	renameConfigFile = previousRename
	configIOMu.Unlock()
	if err := newCfg.SaveTo(path); err != nil {
		t.Fatalf("恢复后 SaveTo 失败: %v", err)
	}
	reloaded, errText = LoadConfig()
	if errText != "" {
		t.Fatalf("恢复后 LoadConfig 失败: %s", errText)
	}
	if reloaded.Profile != "new-profile" || len(reloaded.MCPServers) != 1 || reloaded.MCPServers[0].Name != "new-server" {
		t.Errorf("恢复后保存内容异常: %+v", reloaded)
	}
}

// 回归：LoadConfig 区分不存在（默认配置 + 空错误文本）与其他错误（默认配置 + 非空错误文本），
// 解析/读取失败绝不修改磁盘上的文件，也不重写损坏内容。
func TestLoadConfigErrorHandling(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", "config.json")
		t.Setenv("A2AMCP_CONFIG", path)
		cfg, errText := LoadConfig()
		if errText != "" {
			t.Errorf("配置不存在时错误文本应为空，got %q", errText)
		}
		if cfg == nil || cfg.SchemaVersion != SchemaVersion || cfg.Profile != "stable" || len(cfg.ProtocolVersions) == 0 {
			t.Errorf("配置不存在时应返回默认配置: %+v", cfg)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("LoadConfig 不应创建配置文件: %v", err)
		}
	})

	t.Run("corrupt_json", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		t.Setenv("A2AMCP_CONFIG", path)
		corrupt := []byte(`{"schema_version":2,"profile":"broken",`)
		if err := os.WriteFile(path, corrupt, 0600); err != nil {
			t.Fatal(err)
		}
		cfg, errText := LoadConfig()
		if errText == "" {
			t.Fatal("损坏配置应返回非空错误文本")
		}
		if !strings.Contains(errText, "解析") {
			t.Errorf("损坏配置错误文本应说明解析失败: %q", errText)
		}
		if cfg == nil || cfg.Profile != "stable" || len(cfg.MCPServers) != 0 {
			t.Errorf("解析失败应返回 defaultConfig: %+v", cfg)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, corrupt) {
			t.Errorf("LoadConfig 不得修改损坏的磁盘文件:\nbefore=%q\nafter =%q", corrupt, after)
		}
	})

	t.Run("unreadable", func(t *testing.T) {
		dir := t.TempDir() // 让配置路径指向目录：读取必然失败且不是 NotExist
		t.Setenv("A2AMCP_CONFIG", dir)
		cfg, errText := LoadConfig()
		if errText == "" {
			t.Fatal("读取失败（路径是目录）应返回非空错误文本")
		}
		if cfg == nil || cfg.Profile != "stable" || cfg.SchemaVersion != SchemaVersion {
			t.Errorf("读取失败应返回 defaultConfig: %+v", cfg)
		}
	})
}

// 回归：并发 SaveTo 同一路径由全局 IO 互斥 + 原子替换保护，最终文件必须是某一次完整保存，
// 不能出现半写/交错 JSON，也不能残留临时文件。
func TestConcurrentSaveToKeepsFileValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	t.Setenv("A2AMCP_CONFIG", path)

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			cfg := defaultConfig()
			cfg.Profile = fmt.Sprintf("worker-%d", i)
			cfg.MCPServers = []McpServerConfig{{
				ID: fmt.Sprintf("id-%d", i), Name: fmt.Sprintf("server-%d", i),
				URL: fmt.Sprintf("http://127.0.0.1:%d/mcp", 20000+i), ProtocolVersion: "auto",
			}}
			errs[i] = cfg.SaveTo(path)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("worker %d SaveTo 失败: %v", i, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var final AppConfig
	if err := json.Unmarshal(data, &final); err != nil {
		t.Fatalf("并发保存后配置不是合法 JSON（出现交错/截断）: %v\n%s", err, data)
	}
	if !strings.HasPrefix(final.Profile, "worker-") || len(final.MCPServers) != 1 {
		t.Fatalf("并发保存后最终内容异常: %+v", final)
	}
	// 同一次保存的 Profile/ID/Name 必须彼此一致（不能是不同 worker 字段的混合体）。
	suffix := strings.TrimPrefix(final.Profile, "worker-")
	if final.MCPServers[0].ID != "id-"+suffix || final.MCPServers[0].Name != "server-"+suffix {
		t.Errorf("最终配置混合了不同保存的内容: %+v", final)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "config.json" {
			t.Errorf("并发保存后残留临时文件: %s", e.Name())
		}
	}
}

// 回归：ValidateURL 使用 net/url 严格校验 scheme/Host/端口/IPv6 括号/空格与控制字符，
// 同时保留常见的合法 http/https URL（含 query/fragment、回环 IPv4/IPv6、编码字符）。
func TestValidateURLHardening(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:8001/mcp",
		"https://host/path?x=1#f",
		"https://example.com",
		"https://example.com/",
		"http://localhost:8080/",
		"http://[::1]:8080/mcp",
		"http://[::1]/mcp",
		"https://example.com/path%20with%20encoded%2Fslash",
		"HTTPS://Example.COM/Path?X=1#F",
		"http://mcp.58pic.com/mcp",
	}
	for _, raw := range valid {
		if err := ValidateURL(raw); err != nil {
			t.Errorf("合法 URL 被误拒 %q: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"example.com/mcp",
		"//example.com/mcp",
		"ftp://example.com/file",
		"file:///C:/Windows/win.ini",
		"javascript:alert(1)",
		"http:foo",
		"http://",
		"https:///path",
		"http:///mcp",
		"http://?x=1",
		"http://:8080/path",
		"http://[::1",
		"http://::1]/mcp",
		"http://example.com:abc/mcp",
		"http://example.com:0/mcp",
		"http://example.com:65536/mcp",
		"http://example.com:99999/mcp",
		"http://example.com:/mcp",
		"http://exa mple.com/mcp",
		" http://example.com/mcp",
		"http://example.com/mcp ",
		"http://example.com/mcp\n",
		"http://example.com/mcp\r\nX-Injected: 1",
		"http://example.com/mcp\t",
		"http://example.com/m\x00cp",
		"http://example.com/mcp\x7f",
		"http://example.com/\u00a0mcp",
		"http://example.com/%zz",
		"http://[::1]:8080/mcp\n",
		"https://user:pass@example.com:443/path?q=a%20b#frag",
		"https://user@example.com/mcp",
	}
	for _, raw := range invalid {
		if err := ValidateURL(raw); err == nil {
			t.Errorf("非法 URL 未被拒绝 %q", raw)
		}
	}
}
