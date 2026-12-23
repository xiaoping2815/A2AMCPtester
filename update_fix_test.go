package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFixVersionComparison(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
		wantErr         bool
	}{
		{"0.12.1", "0.12.0", true, false},
		{"v0.13.0", "0.12.0", true, false},
		{"1.0.0", "0.99.99", true, false},
		{"0.12.0", "0.12.0", false, false},
		{"0.11.0", "0.12.0", false, false}, // 旧版本不得当成可更新
		{"0.12.0-rc.1", "0.12.0", false, false},
		{"0.12.0", "0.12.0-rc.1", true, false},
		{"0.12.0-rc.2", "0.12.0-rc.1", true, false},
		{"0.12.0-alpha", "0.12.0-alpha.1", false, false},
		{"0.12.0+build.5", "0.12.0+build.4", false, false},
		{"1.0.0-alpha", "1.0.0-alpha.1", false, false},
		{"1.0.0-alpha.beta", "1.0.0-alpha.1", true, false},
		{"0.12", "0.12.0", false, true},
		{"abc", "0.12.0", false, true},
		{"999999999999999999999999.0.0", "0.12.0", false, true},
		{"", "0.12.0", false, true},
	}
	for _, tc := range cases {
		got, err := isNewerVersion(tc.latest, tc.current)
		if (err != nil) != tc.wantErr {
			t.Errorf("isNewerVersion(%q,%q) err=%v wantErr=%v", tc.latest, tc.current, err, tc.wantErr)
			continue
		}
		if err == nil && got != tc.want {
			t.Errorf("isNewerVersion(%q,%q)=%v want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestFixValidateAssetURL(t *testing.T) {
	good := []string{
		"https://github.com/xiaoping2815/A2AMCPtester/releases/download/v0.12.1/a2amcp-tester.exe",
		"https://release-assets.githubusercontent.com/github-production-release-asset/123?sp=r&sig=x",
		"https://objects.githubusercontent.com/abc",
	}
	for _, u := range good {
		if err := validateAssetURL(u); err != nil {
			t.Errorf("validateAssetURL(%q) unexpected error: %v", u, err)
		}
	}
	bad := []string{
		"http://github.com/a.exe",
		"https://evil.com/a.exe",
		"https://github.com.evil.com/a.exe",
		"https://github.com@evil.com/a.exe",
		"https://user:pass@github.com/a.exe",
		"https://github.com:8443/a.exe",
		"file:///C:/Windows/system32/calc.exe",
		"https://notgithubusercontent.com/a.exe",
		"",
	}
	for _, u := range bad {
		if err := validateAssetURL(u); err == nil {
			t.Errorf("validateAssetURL(%q) expected error", u)
		}
	}
}

func TestFixSelectReleaseAsset(t *testing.T) {
	exe := "https://github.com/o/r/releases/download/v1/a2amcp-tester.exe"
	zip := "https://github.com/o/r/releases/download/v1/a2amcp-tester-darwin-arm64.app.zip"
	assets := []ReleaseAsset{
		{Name: "installer-setup.exe", URL: "https://github.com/o/r/releases/download/v1/installer-setup.exe"},
		{Name: "a2amcp-tester-darwin-arm64.app.zip", URL: zip},
		{Name: "a2amcp-tester.exe", URL: exe},
	}
	if a, ok := selectReleaseAsset(assets, "windows"); !ok || a.URL != exe {
		t.Fatalf("windows asset = %+v,%v", a, ok)
	}
	if a, ok := selectReleaseAsset(assets, "darwin"); !ok || a.URL != zip {
		t.Fatalf("darwin asset = %+v,%v", a, ok)
	}
	if _, ok := selectReleaseAsset([]ReleaseAsset{{Name: "a2amcp-tester.exe", URL: "http://github.com/a.exe"}}, "windows"); ok {
		t.Fatal("must not select insecure asset URL")
	}
	if _, ok := selectReleaseAsset(assets, "linux"); ok {
		t.Fatal("linux should not select windows asset")
	}
}

func TestFixCheckUpdateDetailedMock(t *testing.T) {
	assetName := expectedAssetName(runtime.GOOS)
	assetURL := "https://github.com/xiaoping2815/A2AMCPtester/releases/download/v9.9.9/" + assetName
	mode := "new"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "500":
			w.WriteHeader(500)
			w.Write([]byte("boom"))
		case "badjson":
			w.Write([]byte("{not json"))
		case "old":
			json.NewEncoder(w).Encode(ReleaseInfo{TagName: "v0.11.0", Name: "old"})
		case "new-no-asset":
			json.NewEncoder(w).Encode(ReleaseInfo{TagName: "v9.9.9", Name: "new"})
		default:
			assets := []ReleaseAsset{}
			if assetName != "" {
				assets = append(assets, ReleaseAsset{Name: assetName, URL: assetURL})
			}
			json.NewEncoder(w).Encode(ReleaseInfo{TagName: "v9.9.9", Name: "new", Assets: assets})
		}
	}))
	defer srv.Close()
	oldURL := updateAPIURL
	updateAPIURL = srv.URL
	defer func() { updateAPIURL = oldURL }()

	info, err := CheckUpdateDetailed()
	if err != nil {
		t.Fatalf("new version check error: %v", err)
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		if !info.HasUpdate || info.AssetURL != assetURL || info.Latest != "9.9.9" {
			t.Fatalf("unexpected info: %+v", info)
		}
	}

	mode = "old"
	if info, err = CheckUpdateDetailed(); err != nil || info.HasUpdate {
		t.Fatalf("old release must not be an update: %+v err=%v", info, err)
	}
	mode = "new-no-asset"
	if _, err = CheckUpdateDetailed(); err == nil {
		t.Fatal("missing platform asset should return error")
	}
	mode = "500"
	if _, err = CheckUpdateDetailed(); err == nil {
		t.Fatal("HTTP 500 should return error")
	}
	mode = "badjson"
	if _, err = CheckUpdateDetailed(); err == nil {
		t.Fatal("bad JSON should return error")
	}
	srv.Close()
	if _, err = CheckUpdateDetailed(); err == nil {
		t.Fatal("network failure should return error")
	}
	// 兼容包装在失败时只返回 false，不应 panic
	if _, _, ok := CheckUpdate(); ok {
		t.Fatal("CheckUpdate wrapper should report false when server is down")
	}
}

func TestFixValidateBinaryFile(t *testing.T) {
	dir := t.TempDir()
	pe := make([]byte, 0x80)
	pe[0], pe[1] = 'M', 'Z'
	pe[0x3c] = 0x40
	copy(pe[0x40:], []byte{'P', 'E', 0, 0})
	p := filepath.Join(dir, "ok.exe")
	if err := os.WriteFile(p, pe, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateBinaryFile(p, "windows"); err != nil {
		t.Fatalf("valid PE rejected: %v", err)
	}
	pe[0x40] = 'X'
	if err := os.WriteFile(p, pe, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateBinaryFile(p, "windows"); err == nil {
		t.Fatal("corrupted PE signature accepted")
	}
	html := filepath.Join(dir, "index.html")
	os.WriteFile(html, []byte("<html>error</html>"), 0o644)
	if err := validateBinaryFile(html, "windows"); err == nil {
		t.Fatal("HTML accepted as Windows executable")
	}
	if err := validateBinaryFile(html, "darwin"); err == nil {
		t.Fatal("HTML accepted as zip")
	}
	if msg := DownloadAndUpdate("http://github.com/a.exe"); !strings.Contains(msg, "失败") {
		t.Fatalf("insecure asset URL should fail clearly: %q", msg)
	}
}

func TestFixCleanupPaths(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "a2amcp-tester.exe")
	for _, p := range []string{exe, exe + ".old", exe + ".new"} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cleanupPaths(exe, 0, 0)
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Fatalf(".old not cleaned: %v", err)
	}
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatalf(".new not cleaned: %v", err)
	}
	if _, err := os.Stat(exe); err != nil {
		t.Fatalf("cleanup removed running exe: %v", err)
	}
}
