package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	githubRepo     = "xiaoping2815/A2AMCPtester"
	githubAPI      = "https://api.github.com/repos/" + githubRepo + "/releases/latest"
	currentVersion = "0.18.2"

	maxUpdateBytes   = 200 << 20 // 200 MiB，防止错误响应/恶意响应写爆磁盘
	maxReleaseBytes  = 2 << 20   // GitHub Release API 响应上限
	maxReleaseChecks = 10
)

// updateAPIURL 可在测试中替换为 httptest 地址。
var updateAPIURL = githubAPI

// ─── 更新检查 ─────────────────────────────────────────────────────────────

type ReleaseAsset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
	// GitHub Release API 会为上传资产提供 "sha256:<hex>" 摘要；旧版本/企业实例可能为空。
	Digest string `json:"digest"`
}

type ReleaseInfo struct {
	TagName string         `json:"tag_name"`
	Name    string         `json:"name"`
	Body    string         `json:"body"`
	Assets  []ReleaseAsset `json:"assets"`
}

// UpdateInfo 是结构化检查结果，供 GUI 区分“已是最新”“发现新版本”“检查失败”。
type UpdateInfo struct {
	Latest      string
	Name        string
	AssetURL    string
	AssetName   string
	AssetSize   int64
	AssetDigest string
	HasUpdate   bool
}

// ─── 语义化版本比较 ───────────────────────────────────────────────────────

type semVersion struct {
	major, minor, patch uint64
	pre                 []string
}

func parseSemVersion(raw string) (semVersion, error) {
	var v semVersion
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		// build metadata 不参与优先级比较
		if i == len(s)-1 {
			return v, fmt.Errorf("非法版本号 %q", raw)
		}
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre := s[i+1:]
		if pre == "" {
			return v, fmt.Errorf("非法版本号 %q", raw)
		}
		for _, id := range strings.Split(pre, ".") {
			if id == "" {
				return v, fmt.Errorf("非法版本号 %q", raw)
			}
			for _, r := range id {
				if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-') {
					return v, fmt.Errorf("非法版本号 %q", raw)
				}
			}
			v.pre = append(v.pre, id)
		}
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("非法版本号 %q", raw)
	}
	nums := make([]uint64, 3)
	for i, p := range parts {
		if p == "" {
			return v, fmt.Errorf("非法版本号 %q", raw)
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return v, fmt.Errorf("非法版本号 %q", raw)
			}
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return v, fmt.Errorf("非法版本号 %q", raw)
		}
		nums[i] = n
	}
	v.major, v.minor, v.patch = nums[0], nums[1], nums[2]
	return v, nil
}

// compareSemVersion 返回 -1 / 0 / 1，遵循 SemVer 2.0 的预发布优先级规则。
func compareSemVersion(a, b semVersion) int {
	as := []uint64{a.major, a.minor, a.patch}
	bs := []uint64{b.major, b.minor, b.patch}
	for i := 0; i < 3; i++ {
		if as[i] < bs[i] {
			return -1
		}
		if as[i] > bs[i] {
			return 1
		}
	}
	if len(a.pre) == 0 && len(b.pre) == 0 {
		return 0
	}
	if len(a.pre) == 0 { // 正式版高于同版本预发布
		return 1
	}
	if len(b.pre) == 0 {
		return -1
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		x, y := a.pre[i], b.pre[i]
		if x == y {
			continue
		}
		xn, xerr := strconv.ParseUint(x, 10, 64)
		yn, yerr := strconv.ParseUint(y, 10, 64)
		switch {
		case xerr == nil && yerr == nil:
			if xn < yn {
				return -1
			}
			return 1
		case xerr == nil:
			return -1 // 数字标识符优先级低于字母数字标识符
		case yerr == nil:
			return 1
		default:
			if x < y {
				return -1
			}
			return 1
		}
	}
	if len(a.pre) < len(b.pre) {
		return -1
	}
	if len(a.pre) > len(b.pre) {
		return 1
	}
	return 0
}

// isNewerVersion 仅当 latest 严格高于 current 时返回 true；非法版本号返回 error。
func isNewerVersion(latest, current string) (bool, error) {
	lv, err := parseSemVersion(latest)
	if err != nil {
		return false, err
	}
	cv, err := parseSemVersion(current)
	if err != nil {
		return false, fmt.Errorf("当前版本号非法: %v", err)
	}
	return compareSemVersion(lv, cv) > 0, nil
}

// ─── 资产选择与 URL 校验 ──────────────────────────────────────────────────

func expectedAssetName(goos string) string {
	switch goos {
	case "windows":
		return "a2amcp-tester.exe"
	case "darwin":
		return "a2amcp-tester-darwin-arm64.app.zip"
	default:
		return ""
	}
}

// updatePlatformSupported 当前发布产物只有 Windows amd64 与 macOS arm64。
// Intel Mac 不能下载 arm64 包冒充可用更新，应明确提示手动处理。
func updatePlatformSupported(goos, goarch string) error {
	switch goos {
	case "windows":
		if goarch != "amd64" {
			return fmt.Errorf("当前仅提供 Windows amd64 更新包，当前架构 %s 不支持自动更新", goarch)
		}
	case "darwin":
		if goarch != "arm64" {
			return fmt.Errorf("当前仅提供 macOS Apple Silicon (arm64) 更新包，Intel Mac (%s) 请前往 GitHub Releases 手动下载或自行构建", goarch)
		}
	default:
		return fmt.Errorf("当前平台(%s)不支持自动更新", goos)
	}
	return nil
}

func validateAssetURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("更新地址非法: %v", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("更新地址必须使用 HTTPS")
	}
	if u.User != nil {
		return fmt.Errorf("更新地址不允许携带用户信息")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("更新地址缺少主机名")
	}
	if p := u.Port(); p != "" && p != "443" {
		return fmt.Errorf("更新地址端口不受信任: %s", p)
	}
	trusted := host == "github.com" || host == "githubusercontent.com" || strings.HasSuffix(host, ".githubusercontent.com")
	if !trusted {
		return fmt.Errorf("不受信任的更新主机: %s", host)
	}
	return nil
}

// selectReleaseAsset 只选择当前平台官方发布所需的那类产物，不盲取第一个文件。
func selectReleaseAsset(assets []ReleaseAsset, goos string) (ReleaseAsset, bool) {
	desired := expectedAssetName(goos)
	if desired == "" {
		return ReleaseAsset{}, false
	}
	usable := func(a ReleaseAsset) bool {
		return a.Name != "" && validateAssetURL(a.URL) == nil
	}
	for _, a := range assets {
		if strings.EqualFold(a.Name, desired) && usable(a) {
			return a, true
		}
	}
	for _, a := range assets {
		if !usable(a) {
			continue
		}
		name := strings.ToLower(a.Name)
		switch goos {
		case "windows":
			// 只接受主程序 exe，排除安装器/便携包/校验文件等。
			if strings.HasPrefix(name, "a2amcp-tester") && strings.HasSuffix(name, ".exe") && !strings.Contains(name, "installer") && !strings.Contains(name, "setup") && !strings.Contains(name, "portable") {
				return a, true
			}
		case "darwin":
			if strings.HasPrefix(name, "a2amcp-tester") && strings.HasSuffix(name, ".zip") && strings.Contains(name, "darwin") && strings.Contains(name, "arm64") {
				return a, true
			}
		}
	}
	return ReleaseAsset{}, false
}

// CheckUpdateDetailed 检查最新 Release。网络/解析/版本/资产错误都会返回 error，
// 不会再把失败误报成“已是最新版本”。
func CheckUpdateDetailed() (UpdateInfo, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(updateAPIURL)
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: GitHub API 返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseBytes+1))
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: 读取响应: %v", err)
	}
	if len(body) > maxReleaseBytes {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: 响应过大")
	}
	var release ReleaseInfo
	if err := json.Unmarshal(body, &release); err != nil {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: 解析响应: %v", err)
	}
	tag := strings.TrimSpace(release.TagName)
	latest := strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V")
	if latest == "" {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: 最新版本缺少 tag_name")
	}
	newer, err := isNewerVersion(latest, currentVersion)
	if err != nil {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: %v", err)
	}
	name := strings.TrimSpace(release.Name)
	if name == "" {
		name = latest
	}
	info := UpdateInfo{Latest: latest, Name: name}
	if !newer {
		return info, nil
	}
	if err := updatePlatformSupported(runtime.GOOS, runtime.GOARCH); err != nil {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: %v", err)
	}
	asset, ok := selectReleaseAsset(release.Assets, runtime.GOOS)
	if !ok {
		return UpdateInfo{}, fmt.Errorf("检查更新失败: 版本 %s 没有适用于当前平台(%s)的发布产物", latest, runtime.GOOS)
	}
	info.HasUpdate = true
	info.AssetURL = asset.URL
	info.AssetName = asset.Name
	info.AssetSize = asset.Size
	info.AssetDigest = asset.Digest
	return info, nil
}

// CheckUpdate 为旧调用方保留的兼容包装。网络错误/无产物返回 hasUpdate=false；
// GUI 应优先使用 CheckUpdateDetailed 区分错误与已是最新。
func CheckUpdate() (latest, assetURL string, hasUpdate bool) {
	info, err := CheckUpdateDetailed()
	if err != nil || !info.HasUpdate {
		return currentVersion, currentVersion, false
	}
	return info.Latest, info.AssetURL, true
}

// ─── 下载与校验 ───────────────────────────────────────────────────────────

func newUpdateHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxReleaseChecks {
				return fmt.Errorf("重定向次数过多")
			}
			if err := validateAssetURL(req.URL.String()); err != nil {
				return fmt.Errorf("拒绝不安全的更新重定向: %v", err)
			}
			return nil
		},
	}
}

// downloadToFile 将 HTTPS 更新文件下载到 dst，限制总字节数并校验响应完整性。
func downloadToFile(client *http.Client, assetURL, dst string, mode os.FileMode) (int64, error) {
	if err := validateAssetURL(assetURL); err != nil {
		return 0, err
	}
	resp, err := client.Get(assetURL)
	if err != nil {
		return 0, fmt.Errorf("下载失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return 0, fmt.Errorf("写入失败: %v", err)
	}
	written, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxUpdateBytes+1))
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		os.Remove(dst)
		return 0, fmt.Errorf("下载失败: %v", copyErr)
	}
	if written > maxUpdateBytes {
		os.Remove(dst)
		return 0, fmt.Errorf("下载失败: 文件超过大小上限 %d MiB", maxUpdateBytes>>20)
	}
	if syncErr != nil {
		os.Remove(dst)
		return 0, fmt.Errorf("写入失败: %v", syncErr)
	}
	if closeErr != nil {
		os.Remove(dst)
		return 0, fmt.Errorf("写入失败: %v", closeErr)
	}
	if written == 0 {
		os.Remove(dst)
		return 0, fmt.Errorf("下载失败: 空响应")
	}
	return written, nil
}

// validateBinaryFile 在执行替换前检查文件魔数，防止把错误页/损坏响应当可执行文件。
func validateBinaryFile(path, goos string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 4096)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return err
	}
	head = head[:n]
	switch goos {
	case "windows":
		if len(head) < 2 || head[0] != 'M' || head[1] != 'Z' {
			return fmt.Errorf("下载内容不是有效的 Windows 可执行文件 (MZ)")
		}
		if len(head) < 0x40 {
			return fmt.Errorf("下载内容不是有效的 PE 可执行文件（缺少 DOS 头）")
		}
		off := int(head[0x3c]) | int(head[0x3d])<<8 | int(head[0x3e])<<16 | int(head[0x3f])<<24
		if off < 0x40 {
			return fmt.Errorf("下载内容不是有效的 PE 可执行文件（e_lfanew 非法）")
		}
		var sig [4]byte
		if _, err := f.ReadAt(sig[:], int64(off)); err != nil || !bytes.Equal(sig[:], []byte{'P', 'E', 0, 0}) {
			return fmt.Errorf("下载内容不是有效的 PE 可执行文件")
		}
	case "darwin":
		if len(head) < 4 || !(head[0] == 0x50 && head[1] == 0x4b && (head[2] == 0x03 || head[2] == 0x05 || head[2] == 0x07)) {
			return fmt.Errorf("下载内容不是有效的 zip 压缩包")
		}
		zr, err := zip.OpenReader(path)
		if err != nil {
			return fmt.Errorf("下载内容不是有效的 zip 压缩包: %v", err)
		}
		defer zr.Close()
		foundApp := false
		for _, zf := range zr.File {
			name := strings.TrimPrefix(zf.Name, "./")
			if strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
				continue
			}
			if strings.HasSuffix(name, ".app/Contents/MacOS/a2amcp-tester") {
				foundApp = true
				break
			}
		}
		if !foundApp {
			return fmt.Errorf("下载的 zip 中未找到 a2amcp-tester.app/Contents/MacOS/a2amcp-tester")
		}
	default:
		return fmt.Errorf("当前平台不支持自动更新校验")
	}
	return nil
}

// DownloadAndUpdate 下载并应用更新（兼容旧调用：不校验摘要/大小）。
// 仅 Windows 自替换、macOS 下载到「下载」目录供手动安装。
func DownloadAndUpdate(assetURL string) string {
	return downloadAndUpdate(assetURL, "", 0)
}

// DownloadAndUpdateVerified 使用 Release API 提供的 size 与 sha256 digest 校验下载内容后再应用。
func DownloadAndUpdateVerified(assetURL, digest string, size int64) string {
	return downloadAndUpdate(assetURL, digest, size)
}

func downloadAndUpdate(assetURL, digest string, size int64) string {
	if err := validateAssetURL(assetURL); err != nil {
		return "更新失败: " + err.Error()
	}
	switch runtime.GOOS {
	case "darwin":
		if err := updatePlatformSupported(runtime.GOOS, runtime.GOARCH); err != nil {
			return "更新失败: " + err.Error()
		}
		return downloadForManualInstall(assetURL, digest, size)
	case "windows":
		if err := updatePlatformSupported(runtime.GOOS, runtime.GOARCH); err != nil {
			return "更新失败: " + err.Error()
		}
		return downloadAndReplace(assetURL, digest, size)
	default:
		return "当前平台不支持自动更新，请前往 GitHub Releases 手动下载"
	}
}

// verifyDownloadedFile 校验下载文件大小与 GitHub 提供的 sha256 digest；空值表示旧 API 未提供，跳过对应校验。
func verifyDownloadedFile(path, digest string, size int64) error {
	if size > 0 {
		st, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("读取下载文件信息失败: %v", err)
		}
		if st.Size() != size {
			return fmt.Errorf("下载文件大小不匹配: 期望 %d 字节，实际 %d 字节", size, st.Size())
		}
	}
	digest = strings.ToLower(strings.TrimSpace(digest))
	if digest == "" {
		return nil
	}
	parts := strings.SplitN(digest, ":", 2)
	if len(parts) != 2 || parts[0] != "sha256" || len(parts[1]) != 64 {
		return fmt.Errorf("不支持的更新摘要格式: %q", digest)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("打开下载文件失败: %v", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("计算下载文件摘要失败: %v", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != parts[1] {
		return fmt.Errorf("下载文件 SHA256 校验失败: 期望 %s，实际 %s", parts[1], got)
	}
	return nil
}

func downloadForManualInstall(assetURL, digest string, size int64) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = ""
	}
	dir := filepath.Join(home, "Downloads")
	if home == "" {
		dir = os.TempDir()
	} else if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		dir = os.TempDir()
	}
	name := "a2amcp-tester-darwin-arm64.app.zip"
	dst := filepath.Join(dir, name)

	tmp, err := os.CreateTemp(dir, ".a2amcp-update-*.tmp")
	if err != nil {
		return fmt.Sprintf("写入失败: %v", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Sprintf("写入失败: %v", err)
	}
	defer os.Remove(tmpPath)

	client := newUpdateHTTPClient(10 * time.Minute)
	if _, err := downloadToFile(client, assetURL, tmpPath, 0o644); err != nil {
		return err.Error()
	}
	if err := validateBinaryFile(tmpPath, "darwin"); err != nil {
		return "下载失败: " + err.Error()
	}
	if err := verifyDownloadedFile(tmpPath, digest, size); err != nil {
		return "下载失败: " + err.Error()
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Sprintf("写入失败: %v", err)
	}
	return fmt.Sprintf("已下载到 %s\n请解压后将 a2amcp-tester.app 拖入「应用程序」覆盖旧版本", dst)
}

func downloadAndReplace(assetURL, digest string, size int64) string {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Sprintf("获取自身路径失败: %v", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return fmt.Sprintf("获取自身路径失败: %v", err)
	}
	// 解析符号链接，避免替换链接本身而不是真实程序。
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}

	tmpPath := exePath + ".new"
	_ = os.Remove(tmpPath) // 清理上次失败遗留；若被占用会在下面创建/替换时明确报错
	client := newUpdateHTTPClient(5 * time.Minute)
	if _, err := downloadToFile(client, assetURL, tmpPath, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		if os.IsPermission(err) {
			return fmt.Sprintf("写入临时文件失败（安装目录不可写，请使用便携版或以有权限方式运行）: %v", err)
		}
		return err.Error()
	}
	defer os.Remove(tmpPath) // 成功 rename 后此路径已不存在；失败时清理
	if err := validateBinaryFile(tmpPath, "windows"); err != nil {
		return "下载失败: " + err.Error()
	}
	if err := verifyDownloadedFile(tmpPath, digest, size); err != nil {
		return "下载失败: " + err.Error()
	}

	// Windows 不能直接覆盖正在运行的 exe，先备份再替换。
	backupPath := exePath + ".old"
	if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
		return fmt.Sprintf("清理旧备份失败（旧进程可能仍占用 %s）: %v", backupPath, err)
	}
	if err := os.Rename(exePath, backupPath); err != nil {
		return fmt.Sprintf("备份当前文件失败: %v", err)
	}
	if err := os.Rename(tmpPath, exePath); err != nil {
		rollbackErr := os.Rename(backupPath, exePath)
		if rollbackErr != nil {
			return fmt.Sprintf("替换失败: %v；回滚也失败: %v（备份位于 %s）", err, rollbackErr, backupPath)
		}
		return fmt.Sprintf("替换失败，已恢复原程序: %v", err)
	}

	// 重启；启动失败则回滚到旧版本。
	if msg := restartApp(); strings.HasPrefix(msg, "更新完成") {
		return msg
	} else {
		_ = os.Remove(exePath)
		if rbErr := os.Rename(backupPath, exePath); rbErr != nil {
			return fmt.Sprintf("%s；且回滚失败: %v（备份位于 %s）", msg, rbErr, backupPath)
		}
		return msg + "，已回滚到原版本"
	}
}

func restartApp() string {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Sprintf("重启失败: %v", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return fmt.Sprintf("重启失败: %v", err)
	}
	cmd := exec.Command(exePath)
	cmd.Dir = filepath.Dir(exePath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("重启失败: %v", err)
	}
	return "更新完成，正在重启…"
}

// cleanupPaths 清理旧备份和遗留临时文件。Windows 下旧进程可能尚未退出，
// 因此对 .old 做有限次重试；.new 在启动时一定不是正在运行的程序，可直接删。
func cleanupPaths(exePath string, retries int, delay time.Duration) {
	old := exePath + ".old"
	_ = os.Remove(exePath + ".new")
	for i := 0; i <= retries; i++ {
		err := os.Remove(old)
		if err == nil || os.IsNotExist(err) {
			return
		}
		if i == retries {
			return
		}
		time.Sleep(delay)
	}
}

// CleanupOldBinary 在应用启动时清理上次自动更新遗留的备份/临时文件。
func CleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	// 先尝试同步清理；旧进程刚退出时可能还锁着 .old，交给后台有限重试。
	old := exe + ".old"
	_ = os.Remove(exe + ".new")
	if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
		go cleanupPaths(exe, 20, 500*time.Millisecond)
	}
}
