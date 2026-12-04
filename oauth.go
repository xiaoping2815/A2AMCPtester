package main

// MCP OAuth 2.1 客户端实现
//
// 覆盖 MCP 规范附录要求的完整授权链路：
//   1. 探测 401 + WWW-Authenticate: Bearer resource_metadata="..."
//   2. RFC 9728 受保护资源元数据 → 拿到 authorization_servers / scopes
//   3. RFC 8414 授权服务器元数据 → 拿到 authorize/token/register 端点
//   4. RFC 7591 动态客户端注册（DCR）
//   5. RFC 7636 PKCE(S256) 授权码流程 + RFC 8707 resource 参数
//   6. token 交换 + access_token / refresh_token 刷新
//
// 说明：本地回调服务器使用 127.0.0.1 + 随机端口，符合 RFC 8252 原生应用最佳实践。

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ─── 元数据结构 ────────────────────────────────────────────────────────────

// ProtectedResourceMetadata RFC 9728
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ResourceDocumentation  string   `json:"resource_documentation"`
}

// AuthServerMetadata RFC 8414
type AuthServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	RegistrationEndpoint              string   `json:"registration_endpoint"`
	RevocationEndpoint                string   `json:"revocation_endpoint"`
	IntrospectionEndpoint             string   `json:"introspection_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported"`
}

// ClientRegistration RFC 7591 动态注册结果
type ClientRegistration struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at,omitempty"`
	ClientSecretExpiresAt   int64    `json:"client_secret_expires_at,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	ClientName              string   `json:"client_name"`
	Scope                   string   `json:"scope"`
}

// TokenResponse 令牌端点响应
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// OAuthState 一次授权流程的完整状态，存入 AuthConfig 以便复用
type OAuthState struct {
	ResourceServer  string `json:"resource_server"`
	AuthorizationServer string `json:"authorization_server"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint   string `json:"token_endpoint"`
	RegistrationEndpoint string `json:"registration_endpoint"`
	ClientID        string `json:"client_id"`
	ClientSecret    string `json:"client_secret,omitempty"`
	Scopes          string `json:"scopes"`
	AccessToken     string `json:"access_token"`
	RefreshToken    string `json:"refresh_token"`
	ExpiresAt       int64  `json:"expires_at"`
	TokenType       string `json:"token_type"`
	RedirectURI     string `json:"redirect_uri"`
}

// ─── HTTP 辅助 ────────────────────────────────────────────────────────────

func httpClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

func getJSON(rawURL string, out interface{}) error {
	client := httpClient()
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	return json.Unmarshal(body, out)
}

func postJSON(rawURL string, payload interface{}, out interface{}) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	client := httpClient()
	req, err := http.NewRequest("POST", rawURL, strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 500))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// ─── 1. 探测与资源元数据发现 ───────────────────────────────────────────────

// ProbeAuthRequirement 访问资源，解析 401 的 WWW-Authenticate，取 resource_metadata。
// 返回 (是否需鉴权, resource_metadata URL, 原始 challenge, error)
func ProbeAuthRequirement(resourceURL string) (bool, string, string, error) {
	payload := map[string]interface{}{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]interface{}{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]interface{}{},
			"clientInfo":      map[string]string{"name": "a2amcp-tester", "version": currentVersion},
		},
	}
	data, _ := json.Marshal(payload)

	client := httpClient()
	req, err := http.NewRequest("POST", resourceURL, strings.NewReader(string(data)))
	if err != nil {
		return false, "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := client.Do(req)
	if err != nil {
		return false, "", "", err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))

	if resp.StatusCode != 401 && resp.StatusCode != 403 {
		return false, "", "", nil // 无需鉴权（或其它错误，交给上层判断）
	}

	challenge := resp.Header.Get("WWW-Authenticate")
	metaURL := parseResourceMetadata(challenge)
	return true, metaURL, challenge, nil
}

// parseResourceMetadata 从 WWW-Authenticate 头里取 resource_metadata 参数
func parseResourceMetadata(challenge string) string {
	// 形如: Bearer realm="x", resource_metadata="https://...", error="..."
	lower := strings.ToLower(challenge)
	idx := strings.Index(lower, "resource_metadata")
	if idx < 0 {
		return ""
	}
	rest := challenge[idx+len("resource_metadata"):]
	rest = strings.TrimLeft(rest, " \t=")
	if strings.HasPrefix(rest, `"`) {
		if end := strings.Index(rest[1:], `"`); end >= 0 {
			return rest[1 : 1+end]
		}
	}
	return ""
}

// DiscoverProtectedResource 按 RFC 9728 取受保护资源元数据。
// 优先用 401 里给的 URL；否则按规范拼 .well-known。
func DiscoverProtectedResource(resourceURL, hintMetaURL string) (*ProtectedResourceMetadata, string, error) {
	var candidates []string
	if hintMetaURL != "" {
		candidates = append(candidates, hintMetaURL)
	}
	u, err := url.Parse(resourceURL)
	if err != nil {
		return nil, "", fmt.Errorf("资源 URL 非法: %v", err)
	}
	base := u.Scheme + "://" + u.Host
	// 规范：路径型资源用 /.well-known/oauth-protected-resource<path>
	candidates = append(candidates,
		base+"/.well-known/oauth-protected-resource"+u.Path,
		base+"/.well-known/oauth-protected-resource",
	)

	var lastErr error
	for _, c := range candidates {
		var md ProtectedResourceMetadata
		if err := getJSON(c, &md); err != nil {
			lastErr = err
			continue
		}
		if len(md.AuthorizationServers) == 0 {
			lastErr = fmt.Errorf("%s 未返回 authorization_servers", c)
			continue
		}
		return &md, c, nil
	}
	return nil, "", fmt.Errorf("无法获取受保护资源元数据: %v", lastErr)
}

// DiscoverAuthServer 按 RFC 8414 取授权服务器元数据
func DiscoverAuthServer(issuer string) (*AuthServerMetadata, string, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return nil, "", err
	}
	base := u.Scheme + "://" + u.Host
	path := strings.TrimSuffix(u.Path, "/")
	candidates := []string{
		base + "/.well-known/oauth-authorization-server" + path,
		base + "/.well-known/oauth-authorization-server",
		base + path + "/.well-known/openid-configuration",
		base + "/.well-known/openid-configuration",
	}
	var lastErr error
	for _, c := range candidates {
		var md AuthServerMetadata
		if err := getJSON(c, &md); err != nil {
			lastErr = err
			continue
		}
		if md.AuthorizationEndpoint == "" || md.TokenEndpoint == "" {
			lastErr = fmt.Errorf("%s 缺少 authorize/token 端点", c)
			continue
		}
		return &md, c, nil
	}
	return nil, "", fmt.Errorf("无法获取授权服务器元数据: %v", lastErr)
}

// ─── 2. 动态客户端注册 ─────────────────────────────────────────────────────

// RegisterClient RFC 7591 动态注册。redirectURI 必须是本机回环地址。
func RegisterClient(regEndpoint, redirectURI, scope string) (*ClientRegistration, error) {
	if regEndpoint == "" {
		return nil, fmt.Errorf("授权服务器未提供 registration_endpoint，需手工填 client_id")
	}
	payload := map[string]interface{}{
		"client_name":                "a2amcp-tester",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none", // 公共客户端
	}
	if scope != "" {
		payload["scope"] = scope
	}
	var reg ClientRegistration
	if err := postJSON(regEndpoint, payload, &reg); err != nil {
		return nil, fmt.Errorf("DCR 注册失败: %v", err)
	}
	if reg.ClientID == "" {
		return nil, fmt.Errorf("DCR 注册未返回 client_id")
	}
	return &reg, nil
}

// ─── 3. PKCE 工具 ─────────────────────────────────────────────────────────

func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// PKCEPair 生成 code_verifier 与 S256 code_challenge
func PKCEPair() (verifier, challenge string, err error) {
	verifier, err = randomString(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// ─── 4. 授权码流程 ────────────────────────────────────────────────────────

// AuthorizeResult 授权流程结果
type AuthorizeResult struct {
	RedirectURI string
	OpenURL     string // 需要用户打开的授权 URL
	Wait        func() (*TokenResponse, error)
}

// BeginAuthorization 启动本地回调服务器并构造授权 URL。
// 返回的 Wait() 会阻塞直到收到回调或超时。
func BeginAuthorization(meta *AuthServerMetadata, clientID, scope, resource string, timeout time.Duration) (*AuthorizeResult, error) {
	// 本地回环 + 随机端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("无法启动本地回调服务: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	verifier, challenge, err := PKCEPair()
	if err != nil {
		ln.Close()
		return nil, err
	}
	state, err := randomString(16)
	if err != nil {
		ln.Close()
		return nil, err
	}

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	if scope != "" {
		q.Set("scope", scope)
	}
	if resource != "" {
		q.Set("resource", resource) // RFC 8707
	}
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")

	authURL := meta.AuthorizationEndpoint
	if strings.Contains(authURL, "?") {
		authURL += "&" + q.Encode()
	} else {
		authURL += "?" + q.Encode()
	}

	type callbackData struct {
		code string
		err  string
	}
	resultCh := make(chan callbackData, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		qs := r.URL.Query()
		if e := qs.Get("error"); e != "" {
			desc := qs.Get("error_description")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, "<html><body style='font-family:sans-serif;padding:40px'><h2>授权失败</h2><p>%s</p><p>%s</p></body></html>", e, desc)
			select {
			case resultCh <- callbackData{err: e + ": " + desc}:
			default:
			}
			return
		}
		if qs.Get("state") != state {
			w.WriteHeader(400)
			fmt.Fprint(w, "state 校验失败")
			select {
			case resultCh <- callbackData{err: "state 不匹配，可能存在 CSRF"}:
			default:
			}
			return
		}
		code := qs.Get("code")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body style="font-family:-apple-system,'PingFang SC',sans-serif;padding:48px;text-align:center;background:#f8f9fb">
<div style="max-width:420px;margin:0 auto;background:#fff;border-radius:12px;padding:40px;box-shadow:0 1px 3px rgba(0,0,0,.08)">
<div style="font-size:44px">✅</div><h2 style="margin:12px 0 8px">授权成功</h2>
<p style="color:#6b7280;font-size:14px">可以关闭此页面，回到测试工具查看结果。</p></div></body></html>`)
		select {
		case resultCh <- callbackData{code: code}:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)

	var once sync.Once
	return &AuthorizeResult{
		RedirectURI: redirectURI,
		OpenURL:     authURL,
		Wait: func() (*TokenResponse, error) {
			defer once.Do(func() { srv.Close() })

			timer := time.NewTimer(timeout)
			defer timer.Stop()

			var cb callbackData
			select {
			case cb = <-resultCh:
			case <-timer.C:
				return nil, fmt.Errorf("等待授权回调超时（%s）", timeout)
			}
			if cb.err != "" {
				return nil, fmt.Errorf("授权失败: %s", cb.err)
			}
			if cb.code == "" {
				return nil, fmt.Errorf("回调未返回 code")
			}
			return exchangeCode(meta.TokenEndpoint, clientID, "", cb.code, verifier, redirectURI, resource)
		},
	}, nil
}

// exchangeCode 用授权码换取 token
func exchangeCode(tokenEndpoint, clientID, clientSecret, code, verifier, redirectURI, resource string) (*TokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	if resource != "" {
		form.Set("resource", resource)
	}

	req, err := http.NewRequest("POST", tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if clientSecret != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var tr TokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("令牌响应解析失败: %v (%s)", err, truncate(string(body), 300))
	}
	if tr.Error != "" {
		return nil, fmt.Errorf("令牌端点返回错误: %s %s", tr.Error, tr.ErrorDesc)
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("未返回 access_token: %s", truncate(string(body), 300))
	}
	return &tr, nil
}

// RefreshAccessToken 用 refresh_token 换新 token
func RefreshAccessToken(tokenEndpoint, clientID, clientSecret, refreshToken, resource string) (*TokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	if resource != "" {
		form.Set("resource", resource)
	}

	req, err := http.NewRequest("POST", tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if clientSecret != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var tr TokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return nil, fmt.Errorf("刷新响应解析失败: %v", err)
	}
	if tr.Error != "" {
		return nil, fmt.Errorf("刷新失败: %s %s", tr.Error, tr.ErrorDesc)
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("刷新未返回 access_token")
	}
	return &tr, nil
}

// ─── 5. 浏览器打开 ────────────────────────────────────────────────────────

func OpenBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}

// ─── 6. 一站式授权 ────────────────────────────────────────────────────────

// OAuthFlowResult 完整授权结果
type OAuthFlowResult struct {
	State *OAuthState
	Log   []string
}

// RunOAuthFlow 执行：发现 → DCR → 授权 → 换 token。
// onNeedUser 在需要用户打开浏览器时回调（GUI 用来提示，CLI 用来打印）。
func RunOAuthFlow(resourceURL string, timeout time.Duration, autoOpen bool, onNeedUser func(authURL, redirectURI string)) (*OAuthFlowResult, error) {
	res := &OAuthFlowResult{Log: []string{}}
	add := func(s string) { res.Log = append(res.Log, s) }

	isURI := strings.HasPrefix(resourceURL, "http://") || strings.HasPrefix(resourceURL, "https://")
	if !isURI {
		return res, fmt.Errorf("请提供 MCP 端点 URL")
	}

	// 1. 探测
	add("① 探测鉴权要求…")
	needsAuth, metaHint, challenge, err := ProbeAuthRequirement(resourceURL)
	if err != nil {
		add("   探测失败: " + err.Error())
	}
	if challenge != "" {
		add("   WWW-Authenticate: " + truncate(challenge, 160))
	}
	if !needsAuth {
		add("   该端点未返回 401，可能无需鉴权；仍尝试继续发现元数据")
	}

	// 2. 受保护资源元数据
	add("② 获取受保护资源元数据 (RFC 9728)…")
	prm, prmURL, err := DiscoverProtectedResource(resourceURL, metaHint)
	if err != nil {
		return res, err
	}
	add("   " + prmURL)
	add(fmt.Sprintf("   resource=%s  scopes=%v", prm.Resource, prm.ScopesSupported))

	// 3. 授权服务器元数据
	add("③ 获取授权服务器元数据 (RFC 8414)…")
	issuer := prm.AuthorizationServers[0]
	asm, asmURL, err := DiscoverAuthServer(issuer)
	if err != nil {
		return res, err
	}
	add("   " + asmURL)
	add(fmt.Sprintf("   issuer=%s", asm.Issuer))

	// PKCE 支持检查
	if len(asm.CodeChallengeMethodsSupported) > 0 {
		ok := false
		for _, m := range asm.CodeChallengeMethodsSupported {
			if strings.EqualFold(m, "S256") {
				ok = true
			}
		}
		if !ok {
			add("   ⚠ 授权服务器未声明支持 S256（MCP 规范要求必须支持）")
		} else {
			add("   PKCE S256 ✓")
		}
	}

	// scope：优先用资源声明的全部
	scope := strings.Join(prm.ScopesSupported, " ")

	// 4. DCR
	add("④ 动态客户端注册 (RFC 7591)…")
	// 先用临时端口占位拿 redirect 形态；实际端口在 BeginAuthorization 里定
	// 为保证注册的 redirect_uri 与实际一致，这里先起监听再注册
	tmpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return res, err
	}
	tmpPort := tmpLn.Addr().(*net.TCPAddr).Port
	redirectURI := fmt.Sprintf("http://127.0.0.1:%d/callback", tmpPort)
	tmpLn.Close()

	reg, err := RegisterClient(asm.RegistrationEndpoint, redirectURI, scope)
	if err != nil {
		add("   注册失败: " + err.Error())
		return res, err
	}
	add(fmt.Sprintf("   client_id=%s  auth_method=%s", reg.ClientID, reg.TokenEndpointAuthMethod))

	// 5. 授权码 + PKCE
	add("⑤ 生成 PKCE 并等待授权…")
	authRes, err := BeginAuthorization(asm, reg.ClientID, scope, prm.Resource, timeout)
	if err != nil {
		return res, err
	}
	// 起好回调服务后端口可能变了（上一步释放后重新分配），以实际为准
	add("   回调地址: " + authRes.RedirectURI)
	add("   授权 URL 已生成")

	if onNeedUser != nil {
		onNeedUser(authRes.OpenURL, authRes.RedirectURI)
	}
	if autoOpen {
		OpenBrowser(authRes.OpenURL)
	}

	tr, err := authRes.Wait()
	if err != nil {
		add("   授权失败: " + err.Error())
		return res, err
	}
	add(fmt.Sprintf("   取得 access_token（%s，有效期 %ds）", tr.TokenType, tr.ExpiresIn))

	// 组装状态
	st := &OAuthState{
		ResourceServer:        resourceURL,
		AuthorizationServer:   asm.Issuer,
		AuthorizationEndpoint: asm.AuthorizationEndpoint,
		TokenEndpoint:         asm.TokenEndpoint,
		RegistrationEndpoint:  asm.RegistrationEndpoint,
		ClientID:              reg.ClientID,
		ClientSecret:          reg.ClientSecret,
		Scopes:                scope,
		AccessToken:           tr.AccessToken,
		RefreshToken:          tr.RefreshToken,
		TokenType:             tr.TokenType,
		RedirectURI:           authRes.RedirectURI,
	}
	if tr.ExpiresIn > 0 {
		st.ExpiresAt = time.Now().Unix() + tr.ExpiresIn
	}
	res.State = st
	add("⑥ 授权完成")
	return res, nil
}

// EnsureFreshToken 若 token 即将过期（60s 内）则自动刷新
func (s *OAuthState) EnsureFreshToken() (bool, error) {
	if s == nil || s.RefreshToken == "" || s.TokenEndpoint == "" {
		return false, nil
	}
	if s.ExpiresAt == 0 || time.Now().Unix() < s.ExpiresAt-60 {
		return false, nil
	}
	tr, err := RefreshAccessToken(s.TokenEndpoint, s.ClientID, s.ClientSecret, s.RefreshToken, s.ResourceServer)
	if err != nil {
		return false, err
	}
	s.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		s.RefreshToken = tr.RefreshToken
	}
	if tr.ExpiresIn > 0 {
		s.ExpiresAt = time.Now().Unix() + tr.ExpiresIn
	}
	return true, nil
}
