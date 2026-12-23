package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// oauthMock 模拟 RFC 9728/8414/7591 + 授权码 + 刷新令牌的完整 mock 授权服务器。
// 不访问外网，全部走 httptest 的 127.0.0.1 回环 http（受允许）。
type oauthMock struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex

	prmResource      string // 空则返回 {base}/mcp
	prmEmptyResource bool   // 为 true 时 PRM 明确返回空 resource

	// DCR 响应配置
	regClientID     string
	regClientSecret string
	regAuthMethod   string

	// DCR/授权/换码观测值
	regRequestedAuthMethod string
	regRedirectURI         string
	authRedirectURI        string
	authResource           string
	authClientID           string
	tokenCalls             int
	tokenRedirectURI       string
	tokenResource          string
	tokenBasic             bool
	tokenBasicUser         string
	tokenBasicPass         string
	tokenCode              string

	tokenExpiresIn   int64
	tokenOmitExpires bool

	// 初次换码返回的令牌
	accessToken  string
	refreshToken string

	// 刷新令牌配置/观测值
	expectedRefresh    string
	refreshAccess      string
	refreshRotated     string
	refreshExpiresIn   int64
	refreshOmitExpires bool
	refreshCalls       int
	refreshResource    string
	refreshBasic       bool
	refreshUser        string
	refreshPass        string
}

func newOAuthMock(t *testing.T) *oauthMock {
	t.Helper()
	m := &oauthMock{
		t:                t,
		regClientID:      "mock-client-secret",
		regClientSecret:  "s3cr3t-value",
		regAuthMethod:    "client_secret_basic",
		accessToken:      "good-token",
		refreshToken:     "refresh-1",
		expectedRefresh:  "refresh-1",
		refreshAccess:    "new-access-token",
		refreshRotated:   "new-refresh-token",
		refreshExpiresIn: 7200,
		tokenExpiresIn:   3600,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *oauthMock) writeJSONError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

func (m *oauthMock) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	base := m.srv.URL

	switch r.URL.Path {
	case "/mcp":
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="mock", resource_metadata="%s/.well-known/oauth-protected-resource"`, base))
		w.WriteHeader(http.StatusUnauthorized)

	case "/.well-known/oauth-protected-resource":
		resource := m.prmResource
		if resource == "" && !m.prmEmptyResource {
			resource = base + "/mcp"
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"resource":              resource,
			"authorization_servers": []string{base},
			"scopes_supported":      []string{"read", "write"},
		})

	case "/.well-known/oauth-authorization-server":
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                                base,
			"authorization_endpoint":                base + "/oauth/authorize",
			"token_endpoint":                        base + "/oauth/token",
			"registration_endpoint":                 base + "/oauth/register",
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none", "client_secret_basic"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		})

	case "/oauth/register":
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if uris, ok := req["redirect_uris"].([]interface{}); ok && len(uris) > 0 {
			if s, ok := uris[0].(string); ok {
				m.regRedirectURI = s
			}
		}
		if s, ok := req["token_endpoint_auth_method"].(string); ok {
			m.regRequestedAuthMethod = s
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		resp := map[string]interface{}{
			"client_id":                  m.regClientID,
			"redirect_uris":              req["redirect_uris"],
			"token_endpoint_auth_method": m.regAuthMethod,
			"grant_types":                []string{"authorization_code", "refresh_token"},
		}
		if m.regClientSecret != "" {
			resp["client_secret"] = m.regClientSecret
		}
		_ = json.NewEncoder(w).Encode(resp)

	case "/oauth/authorize":
		q := r.URL.Query()
		m.authRedirectURI = q.Get("redirect_uri")
		m.authResource = q.Get("resource")
		m.authClientID = q.Get("client_id")
		if m.authRedirectURI == "" {
			http.Error(w, "missing redirect_uri", http.StatusBadRequest)
			return
		}
		sep := "?"
		if strings.Contains(m.authRedirectURI, "?") {
			sep = "&"
		}
		loc := fmt.Sprintf("%s%scode=auth-code-123&state=%s", m.authRedirectURI, sep, url.QueryEscape(q.Get("state")))
		http.Redirect(w, r, loc, http.StatusFound)

	case "/oauth/token":
		if err := r.ParseForm(); err != nil {
			m.writeJSONError(w, http.StatusBadRequest, "invalid_request", "bad form")
			return
		}
		user, pass, hasBasic := r.BasicAuth()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			m.tokenCalls++
			m.tokenRedirectURI = r.Form.Get("redirect_uri")
			m.tokenResource = r.Form.Get("resource")
			m.tokenCode = r.Form.Get("code")
			m.tokenBasic = hasBasic
			m.tokenBasicUser, m.tokenBasicPass = user, pass
			if r.Form.Get("code") != "auth-code-123" {
				m.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "bad code")
				return
			}
			if r.Form.Get("code_verifier") == "" {
				m.writeJSONError(w, http.StatusBadRequest, "invalid_request", "missing code_verifier")
				return
			}
			if m.regRedirectURI != "" && (m.tokenRedirectURI != m.regRedirectURI || m.tokenRedirectURI != m.authRedirectURI) {
				m.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
				return
			}
			if m.regClientSecret != "" && !strings.EqualFold(m.regAuthMethod, "none") {
				if !hasBasic || user != m.regClientID || pass != m.regClientSecret {
					m.writeJSONError(w, http.StatusUnauthorized, "invalid_client", "client_secret_basic required")
					return
				}
			}
			resp := map[string]interface{}{
				"access_token": m.accessToken,
				"token_type":   "Bearer",
			}
			if m.refreshToken != "" {
				resp["refresh_token"] = m.refreshToken
			}
			if !m.tokenOmitExpires {
				resp["expires_in"] = m.tokenExpiresIn
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)

		case "refresh_token":
			m.refreshCalls++
			m.refreshResource = r.Form.Get("resource")
			m.refreshBasic = hasBasic
			m.refreshUser, m.refreshPass = user, pass
			if r.Form.Get("refresh_token") != m.expectedRefresh {
				m.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "refresh token already used or invalid")
				return
			}
			if m.regClientSecret != "" && !strings.EqualFold(m.regAuthMethod, "none") {
				if !hasBasic || user != m.regClientID || pass != m.regClientSecret {
					m.writeJSONError(w, http.StatusUnauthorized, "invalid_client", "client_secret_basic required")
					return
				}
			}
			resp := map[string]interface{}{
				"access_token": m.refreshAccess,
				"token_type":   "Bearer",
			}
			if m.refreshRotated != "" {
				resp["refresh_token"] = m.refreshRotated
				m.expectedRefresh = m.refreshRotated
			}
			if !m.refreshOmitExpires {
				resp["expires_in"] = m.refreshExpiresIn
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)

		default:
			m.writeJSONError(w, http.StatusBadRequest, "unsupported_grant_type", "")
		}

	default:
		http.NotFound(w, r)
	}
}

func redirectURIInfo(t *testing.T, raw string) (port string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("redirect_uri 非法 %q: %v", raw, err)
	}
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path != "/callback" {
		t.Errorf("redirect_uri 应为本地回环回调 %q", raw)
	}
	if u.Port() == "" {
		t.Errorf("redirect_uri 缺少端口: %q", raw)
	}
	return u.Port()
}

func driveOAuthAuthorization(t *testing.T, authURL string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(authURL)
	if err != nil {
		t.Errorf("模拟浏览器访问授权端点失败: %v", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("授权完成后回调页状态码 = %d，期望 200", resp.StatusCode)
	}
}

func runMockFlow(t *testing.T, m *oauthMock) (*OAuthFlowResult, string) {
	t.Helper()
	var seenRedirect string
	flow, err := RunOAuthFlow(m.srv.URL+"/mcp", 5*time.Second, false, func(authURL, redirectURI string) {
		seenRedirect = redirectURI
		driveOAuthAuthorization(t, authURL)
	})
	if err != nil {
		t.Fatalf("RunOAuthFlow 失败: %v", err)
	}
	if flow == nil || flow.State == nil {
		t.Fatal("RunOAuthFlow 未返回 OAuthState")
	}
	if seenRedirect == "" {
		t.Error("onNeedUser 未收到 redirectURI")
	}
	return flow, seenRedirect
}

// 回归：DCR 注册、授权 URL、实际回调 listener、换码 redirect_uri 必须是同一个端口；
// DCR 返回 client_secret 时换码与刷新都要带 client_secret_basic；刷新使用规范 resource。
func TestRunOAuthFlowSameListenerAndClientSecret(t *testing.T) {
	m := newOAuthMock(t)
	canonical := m.srv.URL + "/canonical-resource"
	m.prmResource = canonical

	flow, seenRedirect := runMockFlow(t, m)
	st := flow.State

	m.mu.Lock()
	regRedirect := m.regRedirectURI
	authRedirect := m.authRedirectURI
	tokenRedirect := m.tokenRedirectURI
	authResource := m.authResource
	tokenResource := m.tokenResource
	authClientID := m.authClientID
	regRequestedMethod := m.regRequestedAuthMethod
	tokenBasic := m.tokenBasic
	tokenUser, tokenPass := m.tokenBasicUser, m.tokenBasicPass
	tokenCalls := m.tokenCalls
	m.mu.Unlock()

	if regRedirect == "" || authRedirect == "" || tokenRedirect == "" {
		t.Fatalf("缺少观测值: reg=%q auth=%q token=%q", regRedirect, authRedirect, tokenRedirect)
	}
	regPort := redirectURIInfo(t, regRedirect)
	authPort := redirectURIInfo(t, authRedirect)
	tokenPort := redirectURIInfo(t, tokenRedirect)
	seenPort := redirectURIInfo(t, seenRedirect)
	if regPort != authPort || authPort != tokenPort || regPort != seenPort {
		t.Fatalf("DCR/授权/换码回调端口不一致: reg=%s auth=%s token=%s seen=%s", regPort, authPort, tokenPort, seenPort)
	}
	if seenRedirect != regRedirect || tokenRedirect != regRedirect || st.RedirectURI != regRedirect {
		t.Errorf("redirect_uri 不一致: reg=%q seen=%q token=%q state=%q", regRedirect, seenRedirect, tokenRedirect, st.RedirectURI)
	}
	if regRequestedMethod != "none" {
		t.Errorf("DCR 请求的 token_endpoint_auth_method = %q，期望 none", regRequestedMethod)
	}
	if !tokenBasic || tokenUser != "mock-client-secret" || tokenPass != "s3cr3t-value" {
		t.Errorf("换码未使用 client_secret_basic: basic=%v user=%q pass=%q", tokenBasic, tokenUser, tokenPass)
	}
	if tokenCalls != 1 {
		t.Errorf("换码请求次数 = %d，期望 1", tokenCalls)
	}
	if authClientID != "mock-client-secret" {
		t.Errorf("授权 URL client_id = %q", authClientID)
	}
	if authResource != canonical {
		t.Errorf("授权 URL resource = %q，期望规范 resource %q", authResource, canonical)
	}
	if tokenResource != canonical {
		t.Errorf("换码 resource = %q，期望 %q", tokenResource, canonical)
	}
	if st.ResourceServer != canonical {
		t.Errorf("State.ResourceServer = %q，期望换码使用的规范 resource %q", st.ResourceServer, canonical)
	}
	if st.ClientSecret != "s3cr3t-value" {
		t.Errorf("State.ClientSecret 未保存 DCR 返回的 secret: %q", st.ClientSecret)
	}
	if st.TokenEndpoint != m.srv.URL+"/oauth/token" || st.ClientID != "mock-client-secret" {
		t.Errorf("State token/client 信息异常: %+v", st.Snapshot())
	}
	if st.AccessToken != "good-token" || st.RefreshToken != "refresh-1" {
		t.Errorf("State 令牌异常: access=%q refresh=%q", st.AccessToken, st.RefreshToken)
	}
	now := time.Now().Unix()
	if st.ExpiresAt < now+3590 || st.ExpiresAt > now+3610 {
		t.Errorf("State.ExpiresAt = %d，期望约 now+3600", st.ExpiresAt)
	}

	// 刷新路径：原样使用规范 resource，并保持 client_secret_basic。
	refreshed, err := st.ForceRefresh()
	if err != nil || !refreshed {
		t.Fatalf("ForceRefresh 失败: refreshed=%v err=%v", refreshed, err)
	}
	m.mu.Lock()
	refreshCalls := m.refreshCalls
	refreshResource := m.refreshResource
	refreshBasic := m.refreshBasic
	refreshUser, refreshPass := m.refreshUser, m.refreshPass
	m.mu.Unlock()
	if refreshCalls != 1 {
		t.Errorf("刷新请求次数 = %d，期望 1", refreshCalls)
	}
	if refreshResource != canonical {
		t.Errorf("刷新 resource = %q，期望与换码一致的 %q", refreshResource, canonical)
	}
	if !refreshBasic || refreshUser != "mock-client-secret" || refreshPass != "s3cr3t-value" {
		t.Errorf("刷新未使用 client_secret_basic: basic=%v user=%q pass=%q", refreshBasic, refreshUser, refreshPass)
	}
	snap := st.Snapshot()
	if snap.AccessToken != "new-access-token" || snap.RefreshToken != "new-refresh-token" {
		t.Errorf("刷新后轮换结果未应用: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
	now = time.Now().Unix()
	if snap.ExpiresAt < now+7190 || snap.ExpiresAt > now+7210 {
		t.Errorf("刷新后 ExpiresAt = %d，期望约 now+7200", snap.ExpiresAt)
	}
}

// 回归：PRM 未声明 resource 时回退到用户填写的 resourceURL；auth_method=none 时
// 即使 DCR 响应意外带 client_secret 也绝不发送 secret（换码/刷新一致），且状态不保存该 secret。
func TestRunOAuthFlowPublicClientAndResourceFallback(t *testing.T) {
	fallbackMock := newOAuthMock(t)
	fallbackMock.regAuthMethod = "none"
	fallbackMock.regClientSecret = "should-not-be-used"
	fallbackMock.prmEmptyResource = true // PRM 明确返回空 resource，应回退到 resourceURL

	resourceURL := fallbackMock.srv.URL + "/mcp"
	var seenRedirect string
	flow, err := RunOAuthFlow(resourceURL, 5*time.Second, false, func(authURL, redirectURI string) {
		seenRedirect = redirectURI
		driveOAuthAuthorization(t, authURL)
	})
	if err != nil {
		t.Fatalf("RunOAuthFlow 失败: %v", err)
	}
	st := flow.State
	if st.ResourceServer != resourceURL {
		t.Errorf("PRM resource 为空时应回退 resourceURL，got %q want %q", st.ResourceServer, resourceURL)
	}
	if st.ClientSecret != "" {
		t.Errorf("auth_method=none 时不应保存 client_secret，got %q", st.ClientSecret)
	}
	if st.RedirectURI != seenRedirect {
		t.Errorf("State.RedirectURI = %q，期望 %q", st.RedirectURI, seenRedirect)
	}
	fallbackMock.mu.Lock()
	regRedirect := fallbackMock.regRedirectURI
	authRedirect := fallbackMock.authRedirectURI
	authResource := fallbackMock.authResource
	tokenRedirect := fallbackMock.tokenRedirectURI
	tokenResource := fallbackMock.tokenResource
	tokenBasic := fallbackMock.tokenBasic
	tokenUser, tokenPass := fallbackMock.tokenBasicUser, fallbackMock.tokenBasicPass
	authClientID := fallbackMock.authClientID
	fallbackMock.mu.Unlock()
	if redirectURIInfo(t, regRedirect) != redirectURIInfo(t, authRedirect) || redirectURIInfo(t, regRedirect) != redirectURIInfo(t, tokenRedirect) {
		t.Errorf("公开客户端场景回调端口不一致: reg=%q auth=%q token=%q", regRedirect, authRedirect, tokenRedirect)
	}
	if tokenBasic || tokenUser != "" || tokenPass != "" {
		t.Errorf("auth_method=none 时换码不应发送 client_secret_basic: basic=%v user=%q pass=%q", tokenBasic, tokenUser, tokenPass)
	}
	if authResource != resourceURL || tokenResource != resourceURL {
		t.Errorf("回退 resource 不一致: auth=%q token=%q want=%q", authResource, tokenResource, resourceURL)
	}
	if authClientID != fallbackMock.regClientID {
		t.Errorf("授权 client_id = %q", authClientID)
	}

	refreshed, err := st.ForceRefresh()
	if err != nil || !refreshed {
		t.Fatalf("ForceRefresh 失败: refreshed=%v err=%v", refreshed, err)
	}
	fallbackMock.mu.Lock()
	refreshBasic := fallbackMock.refreshBasic
	refreshUser, refreshPass := fallbackMock.refreshUser, fallbackMock.refreshPass
	refreshResource := fallbackMock.refreshResource
	refreshCalls := fallbackMock.refreshCalls
	fallbackMock.mu.Unlock()
	if refreshCalls != 1 {
		t.Errorf("刷新次数 = %d，期望 1", refreshCalls)
	}
	if refreshBasic || refreshUser != "" || refreshPass != "" {
		t.Errorf("auth_method=none 时刷新不应发送 client_secret_basic: basic=%v user=%q pass=%q", refreshBasic, refreshUser, refreshPass)
	}
	if refreshResource != resourceURL {
		t.Errorf("刷新 resource = %q，期望回退值原样使用 %q", refreshResource, resourceURL)
	}
}

func newExpiredStateForMock(m *oauthMock, resource string) *OAuthState {
	m.mu.Lock()
	refreshToken := m.expectedRefresh
	m.mu.Unlock()
	return &OAuthState{
		ResourceServer: resource,
		TokenEndpoint:  m.srv.URL + "/oauth/token",
		ClientID:       m.regClientID,
		ClientSecret:   m.regClientSecret,
		AccessToken:    "stale-access",
		RefreshToken:   refreshToken,
		TokenType:      "Bearer",
		ExpiresAt:      time.Now().Unix() - 5,
	}
}

// 回归：expires_in 缺失或为 0 时初次授权/刷新都采用保守默认 TTL（1 小时），
// 不会因 ExpiresAt 留在过去而每次请求都刷新，也不会停在 0 永不刷新。
func TestMissingExpiresInUsesDefaultTTL(t *testing.T) {
	for _, tc := range []struct {
		name string
		omit bool
		zero bool
	}{
		{name: "missing", omit: true},
		{name: "zero", omit: false, zero: true},
	} {
		t.Run("authorization_"+tc.name, func(t *testing.T) {
			m := newOAuthMock(t)
			m.tokenOmitExpires = tc.omit
			if tc.zero {
				m.tokenExpiresIn = 0
			}
			before := time.Now().Unix()
			flow, _ := runMockFlow(t, m)
			after := time.Now().Unix()
			exp := flow.State.ExpiresAt
			if exp < before+defaultOAuthTokenTTLSeconds || exp > after+defaultOAuthTokenTTLSeconds {
				t.Fatalf("初次授权 expires_in %s 时 ExpiresAt=%d，期望约 now+%d", tc.name, exp, defaultOAuthTokenTTLSeconds)
			}
			// 默认 TTL 下不应立刻触发自动刷新。
			refreshed, err := flow.State.EnsureFreshToken()
			if err != nil || refreshed {
				t.Errorf("刚授权后不应立即刷新: refreshed=%v err=%v", refreshed, err)
			}
		})

		t.Run("refresh_"+tc.name, func(t *testing.T) {
			m := newOAuthMock(t)
			m.refreshOmitExpires = tc.omit
			if tc.zero {
				m.refreshExpiresIn = 0
			}
			canonical := m.srv.URL + "/canonical-resource"
			s := newExpiredStateForMock(m, canonical)
			before := time.Now().Unix()
			refreshed, err := s.EnsureFreshToken()
			after := time.Now().Unix()
			if err != nil || !refreshed {
				t.Fatalf("EnsureFreshToken 失败: refreshed=%v err=%v", refreshed, err)
			}
			snap := s.Snapshot()
			if snap.AccessToken != "new-access-token" || snap.RefreshToken != "new-refresh-token" {
				t.Errorf("刷新令牌未更新: %+v", snap)
			}
			if snap.ExpiresAt < before+defaultOAuthTokenTTLSeconds || snap.ExpiresAt > after+defaultOAuthTokenTTLSeconds {
				t.Fatalf("刷新响应 expires_in %s 时 ExpiresAt=%d，期望约 now+%d", tc.name, snap.ExpiresAt, defaultOAuthTokenTTLSeconds)
			}
			// 第二次不应再刷新（否则就是刷新风暴）。
			again, err := s.EnsureFreshToken()
			if err != nil || again {
				t.Errorf("默认 TTL 内不应再次刷新: refreshed=%v err=%v", again, err)
			}
			m.mu.Lock()
			calls := m.refreshCalls
			resource := m.refreshResource
			m.mu.Unlock()
			if calls != 1 {
				t.Errorf("刷新请求次数 = %d，期望 1", calls)
			}
			if resource != canonical {
				t.Errorf("刷新 resource = %q，期望 %q", resource, canonical)
			}
		})
	}
}

// 回归：回调页反射型 XSS；state 必须先行校验，错误分支不得被无 state 请求触发；
// 所有回调响应带 nosniff/CSP；合法 error 回调与合法成功回调都能结束 Wait。
func TestCallbackXSSEscapingAndHeaders(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "ok-code" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "after-xss-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	defer tokenSrv.Close()
	meta := &AuthServerMetadata{
		AuthorizationEndpoint: "http://127.0.0.1:1/never",
		TokenEndpoint:         tokenSrv.URL + "/token",
	}
	payload := `<script>alert("xss")</script><img src=x onerror=alert(1)>`

	assertDefensiveHeaders := func(t *testing.T, h http.Header) {
		t.Helper()
		if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q，期望 nosniff", got)
		}
		csp := h.Get("Content-Security-Policy")
		if csp == "" || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src 'unsafe-inline'") {
			t.Errorf("CSP 不安全或缺失: %q", csp)
		}
		if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("Content-Type = %q", ct)
		}
	}

	// ── 合法 state + 授权服务器 error：输入必须 HTML 转义，且 Wait 以错误结束 ──
	auth1, err := BeginAuthorization(meta, "cid", "", "", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	u1, err := url.Parse(auth1.OpenURL)
	if err != nil {
		t.Fatal(err)
	}
	state1 := u1.Query().Get("state")
	if state1 == "" {
		t.Fatal("授权 URL 缺少 state")
	}
	cb1 := auth1.RedirectURI + "?state=" + url.QueryEscape(state1) +
		"&error=" + url.QueryEscape(payload) + "&error_description=" + url.QueryEscape("</p>"+payload)
	resp1, err := http.Get(cb1)
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	assertDefensiveHeaders(t, resp1.Header)
	if strings.Contains(string(body1), "<script>") || strings.Contains(string(body1), "<img") {
		t.Errorf("回调错误页存在未转义的反射 XSS: %s", body1)
	}
	if !strings.Contains(string(body1), "&lt;script&gt;") {
		t.Errorf("错误页未包含转义后的 error 文本: %s", body1)
	}
	if strings.Contains(string(body1), state1) {
		t.Errorf("回调页不应回显 state: %s", body1)
	}
	if _, err := auth1.Wait(); err == nil {
		t.Error("合法 state 的 error 回调应使 Wait 返回错误")
	} else if !strings.Contains(err.Error(), "authorization") && !strings.Contains(err.Error(), "授权失败") {
		t.Errorf("error 回调的 Wait 错误不明确: %v", err)
	}

	// ── 错误/缺失 state + error：只回 400，不反射输入、不结束合法 Wait ──
	auth2, err := BeginAuthorization(meta, "cid", "", "", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, qs := range []string{
		"?state=WRONG&error=" + url.QueryEscape(payload) + "&error_description=" + url.QueryEscape(payload),
		"?error=" + url.QueryEscape(payload),
		"?code=x",
	} {
		resp, err := http.Get(auth2.RedirectURI + qs)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assertDefensiveHeaders(t, resp.Header)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("state 非法的回调 %s 状态码 = %d，期望 400", qs, resp.StatusCode)
		}
		if strings.Contains(string(body), "<script>") || strings.Contains(string(body), payload) {
			t.Errorf("state 非法响应反射了输入: %s", body)
		}
	}

	// 伪造回调之后，合法 state 的成功回调仍能完成 Wait。
	u2, err := url.Parse(auth2.OpenURL)
	if err != nil {
		t.Fatal(err)
	}
	state2 := u2.Query().Get("state")
	respOK, err := http.Get(auth2.RedirectURI + "?code=ok-code&state=" + url.QueryEscape(state2))
	if err != nil {
		t.Fatal(err)
	}
	bodyOK, _ := io.ReadAll(respOK.Body)
	respOK.Body.Close()
	assertDefensiveHeaders(t, respOK.Header)
	if respOK.StatusCode != http.StatusOK {
		t.Errorf("成功回调状态码 = %d，期望 200", respOK.StatusCode)
	}
	if !strings.Contains(string(bodyOK), "授权成功") {
		t.Errorf("成功页内容异常: %s", bodyOK)
	}
	tr, err := auth2.Wait()
	if err != nil {
		t.Fatalf("合法成功回调应完成 Wait: %v", err)
	}
	if tr.AccessToken != "after-xss-token" {
		t.Errorf("access_token = %q", tr.AccessToken)
	}
}

// 回归：EnsureFreshToken 并发安全，多个 goroutine 同时发现过期时只刷新一次，
// 轮换后的 refresh_token 不会因并发双花而失效。
func TestEnsureFreshTokenConcurrentSingleRefresh(t *testing.T) {
	m := newOAuthMock(t)
	canonical := m.srv.URL + "/canonical-resource"
	s := newExpiredStateForMock(m, canonical)

	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][2]interface{}, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			refreshed, err := s.EnsureFreshToken()
			results[i] = [2]interface{}{refreshed, err}
		}(i)
	}
	close(start)
	wg.Wait()

	refreshedCount, errCount := 0, 0
	for i, r := range results {
		if r[1] != nil {
			errCount++
			t.Errorf("worker %d 刷新报错: %v", i, r[1])
		}
		if r[0] == true {
			refreshedCount++
		}
	}
	if errCount != 0 {
		t.Fatalf("并发刷新出现 %d 个错误", errCount)
	}
	if refreshedCount != 1 {
		t.Errorf("并发刷新成功次数 = %d，期望恰为 1", refreshedCount)
	}
	m.mu.Lock()
	calls := m.refreshCalls
	m.mu.Unlock()
	if calls != 1 {
		t.Errorf("令牌端点收到 %d 次刷新请求，期望 1", calls)
	}
	snap := s.Snapshot()
	if snap.AccessToken != "new-access-token" || snap.RefreshToken != "new-refresh-token" {
		t.Errorf("并发刷新后令牌异常: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
}

// ForceRefresh 忽略当前未过期的 ExpiresAt 强制刷新，并应用轮换后的令牌；无 refresh_token 明确报错。
func TestForceRefreshIgnoresExpiryAndRotates(t *testing.T) {
	m := newOAuthMock(t)
	canonical := m.srv.URL + "/canonical-resource"
	m.mu.Lock()
	refreshToken := m.expectedRefresh
	m.mu.Unlock()
	s := &OAuthState{
		ResourceServer: canonical,
		TokenEndpoint:  m.srv.URL + "/oauth/token",
		ClientID:       m.regClientID,
		ClientSecret:   m.regClientSecret,
		AccessToken:    "still-fresh-access",
		RefreshToken:   refreshToken,
		ExpiresAt:      time.Now().Unix() + 3600,
	}
	refreshed, err := s.ForceRefresh()
	if err != nil || !refreshed {
		t.Fatalf("未过期时 ForceRefresh 仍应强制刷新: refreshed=%v err=%v", refreshed, err)
	}
	snap := s.Snapshot()
	if snap.AccessToken != "new-access-token" || snap.RefreshToken != "new-refresh-token" {
		t.Errorf("ForceRefresh 未应用新令牌: %+v", snap)
	}
	m.mu.Lock()
	calls := m.refreshCalls
	m.mu.Unlock()
	if calls != 1 {
		t.Errorf("ForceRefresh 请求次数 = %d，期望 1", calls)
	}

	none := &OAuthState{TokenEndpoint: m.srv.URL + "/oauth/token"}
	if ok, err := none.ForceRefresh(); ok || err == nil || !strings.Contains(err.Error(), "refresh_token") {
		t.Errorf("无 refresh_token 应返回明确错误: ok=%v err=%v", ok, err)
	}
}

// ApplyTokenResponse：错误响应不修改状态；RefreshToken 为空时保留旧值；ExpiresAt 总是重算。
func TestApplyTokenResponseSemantics(t *testing.T) {
	s := &OAuthState{AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Unix() - 100, TokenType: "Bearer"}
	if err := s.ApplyTokenResponse(&TokenResponse{Error: "invalid_grant", ErrorDesc: "boom"}); err == nil {
		t.Error("带 error 的响应应返回错误")
	}
	if err := s.ApplyTokenResponse(&TokenResponse{}); err == nil {
		t.Error("缺少 access_token 的响应应返回错误")
	}
	if snap := s.Snapshot(); snap.AccessToken != "old-access" || snap.RefreshToken != "old-refresh" || snap.ExpiresAt != s.ExpiresAt {
		t.Errorf("失败响应不应修改状态: %+v", snap)
	}

	before := time.Now().Unix()
	if err := s.ApplyTokenResponse(&TokenResponse{AccessToken: "new-access", TokenType: "Bearer"}); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot()
	if snap.AccessToken != "new-access" {
		t.Errorf("AccessToken 未更新: %q", snap.AccessToken)
	}
	if snap.RefreshToken != "old-refresh" {
		t.Errorf("响应未返回 refresh_token 时应保留旧值: %q", snap.RefreshToken)
	}
	if snap.ExpiresAt < before+defaultOAuthTokenTTLSeconds || snap.ExpiresAt > time.Now().Unix()+defaultOAuthTokenTTLSeconds {
		t.Errorf("缺失 expires_in 时 ApplyTokenResponse 应使用默认 TTL: %d", snap.ExpiresAt)
	}

	if err := s.ApplyTokenResponse(&TokenResponse{AccessToken: "newer-access", RefreshToken: "rotated-refresh", ExpiresIn: 120}); err != nil {
		t.Fatal(err)
	}
	snap = s.Snapshot()
	if snap.AccessToken != "newer-access" || snap.RefreshToken != "rotated-refresh" {
		t.Errorf("轮换未应用: %+v", snap)
	}
	now := time.Now().Unix()
	if snap.ExpiresAt < now+110 || snap.ExpiresAt > now+130 {
		t.Errorf("显式 expires_in 未生效: %d", snap.ExpiresAt)
	}
}

// 回归：BearerHeader 自动刷新拿到轮换令牌后，原子写回临时 A2AMCP_CONFIG 中对应 MCP 条目
// （含 OAuth 字段、顶层 Auth.AccessToken/Auth.RefreshToken），并发调用只刷新一次；
// 磁盘上 ResourceServer 相同但 ClientID 不同的条目不应被误改。
func TestBearerHeaderAutoRefreshPersistsToDisk(t *testing.T) {
	dir := t.TempDir()
	cfgPath := dir + "/config.json"
	t.Setenv("A2AMCP_CONFIG", cfgPath)

	m := newOAuthMock(t)
	canonical := m.srv.URL + "/canonical-resource"
	m.mu.Lock()
	m.expectedRefresh = "old-refresh" // 与下面初始状态中保存的 refresh_token 对应
	m.mu.Unlock()

	initial := defaultConfig()
	initial.MCPServers = []McpServerConfig{
		{
			ID: "mcp-target", Name: "target", URL: m.srv.URL + "/mcp",
			Auth: AuthConfig{
				Type: "oauth",
				OAuth: &OAuthState{
					ResourceServer: canonical,
					TokenEndpoint:  m.srv.URL + "/oauth/token",
					ClientID:       m.regClientID,
					ClientSecret:   m.regClientSecret,
					AccessToken:    "stale-access",
					RefreshToken:   "old-refresh",
					TokenType:      "Bearer",
					ExpiresAt:      time.Now().Unix() - 30,
				},
				AccessToken:  "stale-access",
				RefreshToken: "old-refresh",
			},
			ProtocolVersion: "auto",
		},
		{
			ID: "mcp-decoy", Name: "decoy", URL: "http://127.0.0.1:1/mcp",
			Auth: AuthConfig{
				Type: "oauth",
				OAuth: &OAuthState{
					ResourceServer: canonical,
					TokenEndpoint:  m.srv.URL + "/oauth/token",
					ClientID:       "other-client",
					ClientSecret:   "other-secret",
					AccessToken:    "decoy-access",
					RefreshToken:   "decoy-refresh",
					ExpiresAt:      time.Now().Unix() + 3600,
				},
				AccessToken:  "decoy-access",
				RefreshToken: "decoy-refresh",
			},
			ProtocolVersion: "auto",
		},
	}
	if err := initial.Save(); err != nil {
		t.Fatalf("保存初始配置失败: %v", err)
	}
	originalBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 模拟配置使用方：重新从磁盘加载（OAuthState 是指针，BearerHeader 会原地刷新它）。
	loaded, errText := LoadConfig()
	if errText != "" {
		t.Fatalf("LoadConfig 失败: %s", errText)
	}
	target := &loaded.MCPServers[0].Auth

	const workers = 16
	headers := make([]string, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			headers[i] = target.BearerHeader()
		}(i)
	}
	close(start)
	wg.Wait()
	for i, h := range headers {
		if h != "Bearer new-access-token" {
			t.Errorf("worker %d BearerHeader = %q，期望刷新后的 Bearer new-access-token", i, h)
		}
	}
	m.mu.Lock()
	refreshCalls := m.refreshCalls
	refreshResource := m.refreshResource
	refreshBasic := m.refreshBasic
	refreshUser, refreshPass := m.refreshUser, m.refreshPass
	m.mu.Unlock()
	if refreshCalls != 1 {
		t.Errorf("并发 BearerHeader 触发 %d 次刷新，期望 1（只刷新一次并持久化）", refreshCalls)
	}
	if refreshResource != canonical {
		t.Errorf("自动刷新 resource = %q，期望规范 resource %q", refreshResource, canonical)
	}
	if !refreshBasic || refreshUser != m.regClientID || refreshPass != m.regClientSecret {
		t.Errorf("自动刷新未使用 client_secret_basic: basic=%v user=%q pass=%q", refreshBasic, refreshUser, refreshPass)
	}

	// 内存状态（含顶层 Auth 字段）
	memSnap := target.OAuth.Snapshot()
	now := time.Now().Unix()
	if memSnap.AccessToken != "new-access-token" || memSnap.RefreshToken != "new-refresh-token" {
		t.Errorf("内存 OAuthState 未更新: %+v", memSnap)
	}
	if memSnap.ExpiresAt < now+7190 || memSnap.ExpiresAt > now+7210 {
		t.Errorf("内存 ExpiresAt = %d，期望约 now+7200", memSnap.ExpiresAt)
	}
	if target.AccessToken != "new-access-token" || target.RefreshToken != "new-refresh-token" {
		t.Errorf("内存顶层 Auth 令牌未同步: access=%q refresh=%q", target.AccessToken, target.RefreshToken)
	}

	// 磁盘配置（重新 LoadConfig 读取，确认真的持久化）
	reloaded, errText := LoadConfig()
	if errText != "" {
		t.Fatalf("重新 LoadConfig 失败: %s", errText)
	}
	if len(reloaded.MCPServers) != 2 {
		t.Fatalf("重新加载条目数 = %d，期望 2", len(reloaded.MCPServers))
	}
	diskAuth := reloaded.MCPServers[0].Auth
	if diskAuth.OAuth == nil {
		t.Fatal("磁盘配置丢失 OAuth 状态")
	}
	diskSnap := diskAuth.OAuth.Snapshot()
	if diskSnap.AccessToken != "new-access-token" {
		t.Errorf("磁盘 OAuth.AccessToken = %q，期望 new-access-token", diskSnap.AccessToken)
	}
	if diskSnap.RefreshToken != "new-refresh-token" {
		t.Errorf("磁盘 OAuth.RefreshToken = %q，期望轮换后的 new-refresh-token", diskSnap.RefreshToken)
	}
	if diskSnap.ExpiresAt < now+7190 || diskSnap.ExpiresAt > now+7210 {
		t.Errorf("磁盘 OAuth.ExpiresAt = %d，期望约 now+7200", diskSnap.ExpiresAt)
	}
	if diskAuth.AccessToken != "new-access-token" || diskAuth.RefreshToken != "new-refresh-token" {
		t.Errorf("磁盘顶层 Auth 令牌未同步: access=%q refresh=%q", diskAuth.AccessToken, diskAuth.RefreshToken)
	}
	if reloaded.MCPServers[0].Name != "target" || reloaded.MCPServers[0].ID != "mcp-target" {
		t.Errorf("持久化改写了条目的其他字段: %+v", reloaded.MCPServers[0])
	}
	// 诱饵条目（ResourceServer 相同、ClientID 不同）必须保持原样
	decoy := reloaded.MCPServers[1].Auth
	if decoy.OAuth == nil || decoy.OAuth.AccessToken != "decoy-access" || decoy.OAuth.RefreshToken != "decoy-refresh" {
		t.Errorf("ClientID 不匹配的条目被误改: %+v", decoy.OAuth)
	}
	if decoy.AccessToken != "decoy-access" || decoy.RefreshToken != "decoy-refresh" {
		t.Errorf("ClientID 不匹配条目的顶层 Auth 被误改: access=%q refresh=%q", decoy.AccessToken, decoy.RefreshToken)
	}
	if len(originalBytes) == 0 {
		t.Error("初始配置内容为空，测试无意义")
	}
}

// 回归：自动刷新写回遇到路径为空/文件不存在/配置损坏/找不到条目时静默跳过，不创建或覆盖文件。
func TestPersistRefreshedOAuthSkipsUnsafeTargets(t *testing.T) {
	t.Run("empty_path", func(t *testing.T) {
		snap := OAuthSnapshot{AccessToken: "a", RefreshToken: "r", ExpiresAt: 123}
		persistRefreshedOAuth("", snap) // 不应 panic 或写任何东西
	})

	t.Run("missing_file_not_created", func(t *testing.T) {
		path := t.TempDir() + "/not-exist/config.json"
		t.Setenv("A2AMCP_CONFIG", path)
		m := newOAuthMock(t)
		s := newExpiredStateForMock(m, m.srv.URL+"/canonical-resource")
		if refreshed, err := s.EnsureFreshToken(); err != nil || !refreshed {
			t.Fatalf("EnsureFreshToken 失败: %v", err)
		}
		// 模拟 BearerHeader 成功刷新后的持久化调用；文件不存在必须跳过且不创建。
		persistRefreshedOAuth(ConfigPath(), s.Snapshot())
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("配置文件不存在时不应被自动刷新创建: err=%v", err)
		}
	})

	t.Run("corrupt_config_not_overwritten", func(t *testing.T) {
		path := t.TempDir() + "/config.json"
		t.Setenv("A2AMCP_CONFIG", path)
		corrupt := []byte("{ this is not valid json ][ \x00")
		if err := os.WriteFile(path, corrupt, 0600); err != nil {
			t.Fatal(err)
		}
		m := newOAuthMock(t)
		s := newExpiredStateForMock(m, m.srv.URL+"/canonical-resource")
		if refreshed, err := s.EnsureFreshToken(); err != nil || !refreshed {
			t.Fatalf("EnsureFreshToken 失败: %v", err)
		}
		persistRefreshedOAuth(ConfigPath(), s.Snapshot())
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(corrupt) {
			t.Errorf("损坏配置被覆盖/改写:\nbefore=%q\nafter =%q", corrupt, got)
		}
	})

	t.Run("entry_not_found", func(t *testing.T) {
		path := t.TempDir() + "/config.json"
		t.Setenv("A2AMCP_CONFIG", path)
		cfg := defaultConfig()
		cfg.MCPServers = []McpServerConfig{{
			ID: "other", Name: "other", URL: "http://127.0.0.1:1/mcp",
			Auth: AuthConfig{Type: "oauth", OAuth: &OAuthState{
				ResourceServer: "https://other.example/resource",
				ClientID:       "other-client",
				AccessToken:    "keep-access", RefreshToken: "keep-refresh", ExpiresAt: 42,
			}, AccessToken: "keep-access", RefreshToken: "keep-refresh"},
		}}
		if err := cfg.Save(); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(path)
		m := newOAuthMock(t)
		s := newExpiredStateForMock(m, m.srv.URL+"/canonical-resource")
		if refreshed, err := s.EnsureFreshToken(); err != nil || !refreshed {
			t.Fatalf("EnsureFreshToken 失败: %v", err)
		}
		persistRefreshedOAuth(ConfigPath(), s.Snapshot())
		after, _ := os.ReadFile(path)
		if string(before) != string(after) {
			t.Errorf("找不到对应 MCP 条目时磁盘配置不应被改写")
		}
		reloaded, errText := LoadConfig()
		if errText != "" {
			t.Fatal(errText)
		}
		if reloaded.MCPServers[0].Auth.OAuth.AccessToken != "keep-access" {
			t.Errorf("不相关条目被误改: %+v", reloaded.MCPServers[0].Auth.OAuth.Snapshot())
		}
	})
}

// 回归：取消授权流程必须尽快返回明确错误、关闭回调 listener/HTTP server，并释放端口。
func TestRunOAuthFlowContextCancel(t *testing.T) {
	m := newOAuthMock(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := RunOAuthFlowContext(ctx, m.srv.URL+"/mcp", 30*time.Second, false, func(authURL, redirectURI string) {
			waiting <- redirectURI
		})
		done <- err
	}()
	var redirect string
	select {
	case redirect = <-waiting:
	case err := <-done:
		t.Fatalf("流程在等待回调前就结束: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("授权流程未进入等待用户阶段")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后应返回错误")
		}
		if !strings.Contains(err.Error(), "取消") && !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Errorf("取消错误不明确: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("取消后 RunOAuthFlowContext 未及时返回")
	}
	// 取消后 listener/server 必须关闭：回调端口不再接受连接。
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 500 * time.Millisecond}
	if resp, err := client.Get("http://" + u.Host + "/callback?state=x"); err == nil {
		resp.Body.Close()
		t.Error("取消后回调 listener 仍在响应")
	}
	// 同一个上下文已经取消：再次调用应立即失败而不是继续注册。
	if _, err := RunOAuthFlowContext(ctx, m.srv.URL+"/mcp", 5*time.Second, false, nil); err == nil {
		t.Error("已取消的 context 应直接返回错误")
	}
}

// 回归：取消也能中断 HTTP 发现阶段（请求带 context），而不是只能中断等待回调。
func TestRunOAuthFlowContextCancelDuringDiscovery(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		// 正常路径下 r.Context() 会随客户端取消而结束；release 仅用于避免测试失败时
		// httptest.Server.Close 被阻塞的 handler 卡住。
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := RunOAuthFlowContext(ctx, srv.URL+"/mcp", 30*time.Second, false, nil)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("发现请求尚未开始流程就结束: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("发现阶段的请求未到达 mock 服务器")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("发现阶段取消后应返回错误")
		}
		if !strings.Contains(err.Error(), "取消") && !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Errorf("发现阶段取消错误不明确: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("取消后 HTTP 发现阶段未及时中止")
	}
}

// 回归：发现阶段也必须遵守 HTTPS 策略、issuer 必须与请求一致，且重定向不能跳到危险 scheme。
func TestOAuthDiscoverySecurityHardening(t *testing.T) {
	t.Setenv(insecureOAuthEnv, "")

	var baseURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"issuer":                 baseURL,
				"authorization_endpoint": baseURL + "/authorize",
				"token_endpoint":         baseURL + "/token",
			})
		case "/redirect":
			http.Redirect(w, r, "file:///C:/Windows/win.ini", http.StatusFound)
		case "/redirect-http":
			http.Redirect(w, r, "http://example.invalid/metadata", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	baseURL = srv.URL

	// 始终返回不匹配 issuer 的授权服务器（所有 well-known 候选路径都返回同一错误元数据）。
	var evilBase string
	badIssuerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                 "https://evil.example",
			"authorization_endpoint": evilBase + "/authorize",
			"token_endpoint":         evilBase + "/token",
		})
	}))
	defer badIssuerSrv.Close()
	evilBase = badIssuerSrv.URL

	// issuer 与请求一致，但授权端点使用危险 scheme。
	var schemeBase string
	badSchemeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                 schemeBase,
			"authorization_endpoint": "javascript:alert(1)",
			"token_endpoint":         schemeBase + "/token",
		})
	}))
	defer badSchemeSrv.Close()
	schemeBase = badSchemeSrv.URL

	// 默认拒绝非回环 http://
	if err := validateOAuthURL("http://auth.example.com/authorize", "authorization_endpoint"); err == nil {
		t.Error("默认应拒绝非回环 http 授权端点")
	}
	if err := validateOAuthURL("javascript:alert(1)", "authorization_endpoint"); err == nil {
		t.Error("应拒绝 javascript: scheme")
	}
	for _, ok := range []string{"https://auth.example.com/authorize", "http://127.0.0.1:8080/authorize", "http://localhost:8080/authorize", "http://[::1]:8080/authorize"} {
		if err := validateOAuthURL(ok, "authorization_endpoint"); err != nil {
			t.Errorf("应允许 %s: %v", ok, err)
		}
	}
	// 显式环境变量放行非回环 http
	t.Setenv(insecureOAuthEnv, "1")
	if err := validateOAuthURL("http://auth.example.com/authorize", "authorization_endpoint"); err != nil {
		t.Errorf("显式放行后应允许非回环 http: %v", err)
	}
	t.Setenv(insecureOAuthEnv, "")

	// 回环 http mock 正常发现
	md, _, err := DiscoverAuthServer(srv.URL)
	if err != nil {
		t.Fatalf("回环 http mock 发现失败: %v", err)
	}
	if md.Issuer != srv.URL {
		t.Errorf("issuer = %q，期望 %q", md.Issuer, srv.URL)
	}
	// issuer 规范化：末尾斜杠/大小写 host 等价
	if _, _, err := DiscoverAuthServer(srv.URL + "/"); err != nil {
		t.Errorf("issuer 末尾斜杠规范化后应可发现: %v", err)
	}

	// 返回的 issuer 不匹配必须拒绝
	if _, _, err := DiscoverAuthServer(badIssuerSrv.URL); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Errorf("issuer 不匹配应被拒绝，实际 err=%v", err)
	}
	// 元数据中的授权端点 scheme 非 http/https 必须拒绝
	if _, _, err := DiscoverAuthServer(badSchemeSrv.URL); err == nil || !strings.Contains(err.Error(), "authorization_endpoint") {
		t.Errorf("危险 scheme 的 authorization_endpoint 应被拒绝，实际 err=%v", err)
	}
	// getJSON 不跟随到 file:// 或非回环 http://
	var out map[string]interface{}
	if err := getJSON(srv.URL+"/redirect", &out); err == nil {
		t.Error("getJSON 不应跟随重定向到 file://")
	}
	if err := getJSON(srv.URL+"/redirect-http", &out); err == nil {
		t.Error("getJSON 不应跟随重定向到非回环 http://")
	}
	// postJSON 同样受 CheckRedirect 约束
	if err := postJSON(srv.URL+"/redirect-http", map[string]string{"a": "b"}, &out); err == nil {
		t.Error("postJSON 不应跟随重定向到非回环 http://")
	}
	// 交换/刷新入口也必须拒绝非回环 http 令牌端点
	if _, err := exchangeCode("http://token.example.com/token", "cid", "", "code", "verifier", "http://127.0.0.1:1/callback", ""); err == nil {
		t.Error("exchangeCode 应拒绝非回环 http token_endpoint")
	}
	if _, err := RefreshAccessToken("http://token.example.com/token", "cid", "", "refresh", ""); err == nil {
		t.Error("RefreshAccessToken 应拒绝非回环 http token_endpoint")
	}
}
