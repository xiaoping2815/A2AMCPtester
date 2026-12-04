package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	githubRepo     = "xiaoping2815/A2AMCPtester"
	githubAPI      = "https://api.github.com/repos/" + githubRepo + "/releases/latest"
	currentVersion = "0.10.0"
)

// ─── 更新检查 ─────────────────────────────────────────────────────────────

type ReleaseInfo struct {
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Body    string `json:"body"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func CheckUpdate() (string, string, bool) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(githubAPI)
	if err != nil {
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", false
	}
	var release ReleaseInfo
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", "", false
	}

	latest := strings.TrimPrefix(release.TagName, "v")
	if latest == currentVersion {
		return currentVersion, currentVersion, false
	}

	// 找到当前平台的产物
	assetURL := ""
	for _, a := range release.Assets {
		if isAssetForPlatform(a.Name) {
			assetURL = a.URL
			break
		}
	}
	if assetURL == "" {
		return latest, release.Name, false
	}

	return latest, assetURL, true
}

func isAssetForPlatform(name string) bool {
	goos := runtime.GOOS
	if goos == "windows" {
		return strings.HasSuffix(name, ".exe")
	}
	if goos == "darwin" {
		return strings.Contains(name, "darwin") || strings.HasSuffix(name, ".app.zip")
	}
	return name == "a2amcp-tester" || strings.Contains(name, "linux")
}

// ─── 下载并更新 ────────────────────────────────────────────────────────────

func DownloadAndUpdate(assetURL string) string {
	// macOS 的程序在 .app 包内，无法像 Windows 那样自替换，改为下载到「下载」目录
	if runtime.GOOS == "darwin" {
		return downloadForManualInstall(assetURL)
	}
	return downloadAndReplace(assetURL)
}

func downloadForManualInstall(assetURL string) string {
	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Get(assetURL)
	if err != nil {
		return fmt.Sprintf("下载失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Sprintf("下载失败: HTTP %d", resp.StatusCode)
	}

	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Downloads")
	if _, err := os.Stat(dir); err != nil {
		dir = os.TempDir()
	}
	name := "a2amcp-tester-darwin-arm64.app.zip"
	dst := filepath.Join(dir, name)

	f, err := os.Create(dst)
	if err != nil {
		return fmt.Sprintf("写入失败: %v", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return fmt.Sprintf("下载失败: %v", err)
	}
	f.Close()

	return fmt.Sprintf("已下载到 %s\n请解压后将 a2amcp-tester.app 拖入「应用程序」覆盖旧版本", dst)
}

func downloadAndReplace(assetURL string) string {
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(assetURL)
	if err != nil {
		return fmt.Sprintf("下载失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Sprintf("下载失败: HTTP %d", resp.StatusCode)
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Sprintf("获取自身路径失败: %v", err)
	}
	exePath, _ = filepath.Abs(exePath)

	// 写到临时文件
	tmpPath := exePath + ".new"
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Sprintf("写入临时文件失败: %v", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(tmpPath)
		return fmt.Sprintf("写入失败: %v", err)
	}
	f.Close()

	// Windows 不能直接覆盖正在运行的 exe，先备份再替换
	backupPath := exePath + ".old"
	os.Remove(backupPath)
	if err := os.Rename(exePath, backupPath); err != nil {
		return fmt.Sprintf("备份当前文件失败: %v", err)
	}
	if err := os.Rename(tmpPath, exePath); err != nil {
		os.Rename(backupPath, exePath) // 回滚
		return fmt.Sprintf("替换失败: %v", err)
	}

	// 重启
	return restartApp()
}

func restartApp() string {
	exePath, _ := os.Executable()
	exePath, _ = filepath.Abs(exePath)

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command(exePath)
	} else {
		cmd = exec.Command(exePath)
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return fmt.Sprintf("重启失败: %v", err)
	}
	return "更新完成，正在重启…"
}
