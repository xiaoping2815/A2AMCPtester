package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// 验证 WWW-Authenticate 解析（RFC 6750 / RFC 9728）
func TestParseResourceMetadata(t *testing.T) {
	cases := []struct {
		challenge string
		want      string
	}{
		{`Bearer realm="58pic-mcp", resource_metadata="https://mcp.58pic.com/.well-known/oauth-protected-resource", error="invalid_request"`,
			"https://mcp.58pic.com/.well-known/oauth-protected-resource"},
		{`Bearer resource_metadata="https://a.b/c"`, "https://a.b/c"},
		{`Bearer realm="x"`, ""},
		{``, ""},
	}
	for _, c := range cases {
		if got := parseResourceMetadata(c.challenge); got != c.want {
			t.Errorf("parseResourceMetadata(%q) = %q, want %q", c.challenge, got, c.want)
		}
	}
}

// 验证 PKCE 生成符合 RFC 7636（43-128 字符、S256 摘要）
func TestPKCEPair(t *testing.T) {
	v, c, err := PKCEPair()
	if err != nil {
		t.Fatal(err)
	}
	if len(v) < 43 || len(v) > 128 {
		t.Errorf("verifier 长度不合规: %d", len(v))
	}
	if c == "" || strings.ContainsAny(c, "+/=") {
		t.Errorf("challenge 应为 base64url 无填充: %s", c)
	}
	if v == c {
		t.Error("verifier 与 challenge 不应相同")
	}
	v2, c2, _ := PKCEPair()
	if v == v2 || c == c2 {
		t.Error("两次生成的 PKCE 不应相同")
	}
}

// 模拟完整授权服务器，验证发现 → DCR → 授权 → 换 token 全链路
func TestOAuthFlowAgainstMockServer(t *testing.T) {
	var baseURL string
	var tokenIssued int

	mux := http.NewServeMux()

	// MCP 资源端点：无 token 返回 401 + 元数据提示；有正确 token 返回 initialize 结果
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer good-token" {
			w.Header().Set("WWW-Authenticate",
				fmt.Sprintf(`Bearer realm="mock", resource_metadata="%s/.well-known/oauth-protected-resource"`, baseURL))
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]interface{}{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]interface{}{},
				"serverInfo":      map[string]string{"name": "mock", "version": "1.0"},
			},
		})
	})

	// RFC 9728
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"resource":              baseURL,
			"authorization_servers": []string{baseURL},
			"scopes_supported":      []string{"read", "write"},
		})
	})

	// RFC 8414
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                                baseURL,
			"authorization_endpoint":                baseURL + "/oauth/authorize",
			"token_endpoint":                        baseURL + "/oauth/token",
			"registration_endpoint":                 baseURL + "/oauth/register",
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		})
	})

	// RFC 7591 DCR
	mux.HandleFunc("/oauth/register", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		json.NewDecoder(r.Body).Decode(&req)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"client_id":                  "mock-client-1",
			"redirect_uris":              req["redirect_uris"],
			"token_endpoint_auth_method": "none",
			"grant_types":                []string{"authorization_code", "refresh_token"},
		})
	})

	// 授权端点：直接 302 回回调地址（模拟用户已登录并同意）
	mux.HandleFunc("/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		redirect := q.Get("redirect_uri")
		state := q.Get("state")
		loc := fmt.Sprintf("%s?code=auth-code-123&state=%s", redirect, url.QueryEscape(state))
		http.Redirect(w, r, loc, http.StatusFound)
	})

	// 令牌端点
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("grant_type") != "authorization_code" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "unsupported_grant_type"})
			return
		}
		if r.Form.Get("code") != "auth-code-123" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		if r.Form.Get("code_verifier") == "" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_request", "error_description": "missing code_verifier"})
			return
		}
		tokenIssued++
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "good-token",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": "refresh-1",
			"scope":         "read write",
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	baseURL = srv.URL

	// 1. 探测
	needsAuth, metaHint, challenge, err := ProbeAuthRequirement(baseURL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if !needsAuth {
		t.Fatal("应识别为需要鉴权")
	}
	if metaHint == "" {
		t.Fatalf("未从 challenge 解析出 resource_metadata: %s", challenge)
	}

	// 2. 资源元数据
	prm, _, err := DiscoverProtectedResource(baseURL+"/mcp", metaHint)
	if err != nil {
		t.Fatal(err)
	}
	if len(prm.AuthorizationServers) != 1 {
		t.Fatalf("authorization_servers 异常: %+v", prm)
	}
	if len(prm.ScopesSupported) != 2 {
		t.Errorf("scopes 异常: %v", prm.ScopesSupported)
	}

	// 3. 授权服务器元数据
	asm, _, err := DiscoverAuthServer(prm.AuthorizationServers[0])
	if err != nil {
		t.Fatal(err)
	}
	if asm.TokenEndpoint == "" || asm.RegistrationEndpoint == "" {
		t.Fatalf("端点缺失: %+v", asm)
	}

	// 4. DCR
	reg, err := RegisterClient(asm.RegistrationEndpoint, "http://127.0.0.1:9999/callback", "read write")
	if err != nil {
		t.Fatal(err)
	}
	if reg.ClientID != "mock-client-1" {
		t.Errorf("client_id = %s", reg.ClientID)
	}

	// 5. 授权（mock 会自动 302 到回调）
	authRes, err := BeginAuthorization(asm, reg.ClientID, "read write", prm.Resource, 5e9)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟浏览器访问授权端点（跟随重定向打到自己）
	client := &http.Client{}
	resp, err := client.Get(authRes.OpenURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	tr, err := authRes.Wait()
	if err != nil {
		t.Fatalf("换取 token 失败: %v", err)
	}
	if tr.AccessToken != "good-token" {
		t.Errorf("access_token = %s", tr.AccessToken)
	}
	if tr.RefreshToken != "refresh-1" {
		t.Errorf("refresh_token = %s", tr.RefreshToken)
	}
	if tokenIssued != 1 {
		t.Errorf("令牌端点被调用 %d 次，应为 1", tokenIssued)
	}

	// 6. 用 token 真正访问 MCP
	r := TestMCP(baseURL+"/mcp", "Bearer "+tr.AccessToken, "auto", DefaultVersions())
	if !r.Connected {
		t.Errorf("带 token 测试失败: %v", r.Log)
	}
}

// 验证 refresh_token 刷新
func TestRefreshTokenFlow(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" {
			w.WriteHeader(400)
			return
		}
		if r.Form.Get("refresh_token") != "old-refresh" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "new-token",
			"token_type":    "Bearer",
			"expires_in":    7200,
			"refresh_token": "new-refresh",
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tr, err := RefreshAccessToken(srv.URL+"/oauth/token", "cid", "", "old-refresh", "")
	if err != nil {
		t.Fatal(err)
	}
	if tr.AccessToken != "new-token" {
		t.Errorf("access_token = %s", tr.AccessToken)
	}
	if tr.RefreshToken != "new-refresh" {
		t.Errorf("refresh_token = %s", tr.RefreshToken)
	}

	// 错误 refresh_token 应报错
	if _, err := RefreshAccessToken(srv.URL+"/oauth/token", "cid", "", "bad", ""); err == nil {
		t.Error("错误 refresh_token 应返回错误")
	}
}

// 验证 state 不匹配/缺失时拒绝且不会中止合法流程（CSRF 防护 + 防 DoS）
func TestAuthorizationStateMismatch(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "valid-code" {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "token-after-valid-state",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()
	asm := &AuthServerMetadata{
		AuthorizationEndpoint: "http://127.0.0.1:1/never",
		TokenEndpoint:         tokenSrv.URL + "/token",
	}
	authRes, err := BeginAuthorization(asm, "cid", "", "", 2e9)
	if err != nil {
		t.Fatal(err)
	}
	// 1) 错误 state（甚至带 error 参数）只回 400，不得向 Wait 发送错误/成功
	resp, err := http.Get(authRes.RedirectURI + "?code=x&state=WRONG&error=access_denied&error_description=csrf")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("错误 state 应返回 400，实际 %d", resp.StatusCode)
	}
	// 2) 缺失 state 同样只回 400
	resp2, err := http.Get(authRes.RedirectURI + "?code=x")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Errorf("缺失 state 应返回 400，实际 %d", resp2.StatusCode)
	}
	// 3) 合法 state 仍能完成授权，证明前面的伪造回调没有中止流程
	u, err := url.Parse(authRes.OpenURL)
	if err != nil {
		t.Fatal(err)
	}
	state := u.Query().Get("state")
	if state == "" {
		t.Fatal("授权 URL 缺少 state")
	}
	resp3, err := http.Get(authRes.RedirectURI + "?code=valid-code&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	tr, err := authRes.Wait()
	if err != nil {
		t.Fatalf("合法回调不应被伪造 state 中止: %v", err)
	}
	if tr.AccessToken != "token-after-valid-state" {
		t.Errorf("access_token = %q", tr.AccessToken)
	}
}

// 验证 OAuthState 过期刷新逻辑
func TestOAuthStateEnsureFresh(t *testing.T) {
	// 未过期：不应刷新
	s := &OAuthState{AccessToken: "a", ExpiresAt: 9999999999}
	if refreshed, err := s.EnsureFreshToken(); refreshed || err != nil {
		t.Error("未过期不应刷新")
	}

	// 无 refresh_token：静默跳过
	s2 := &OAuthState{AccessToken: "a", ExpiresAt: 1}
	if refreshed, err := s2.EnsureFreshToken(); refreshed || err != nil {
		t.Error("无 refresh_token 应跳过")
	}
}
