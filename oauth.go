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
// OAuth 元数据/授权/令牌端点默认要求 HTTPS；仅回环地址的 http:// 用于本地测试，
// 非回环 http:// 需通过环境变量 A2AMCP_ALLOW_INSECURE_OAUTH=1 显式放行。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// defaultOAuthTokenTTLSeconds 令牌端点未返回 expires_in（或返回 <=0）时使用的保守 TTL。
	// 避免 ExpiresAt 停留在过去导致每次请求都刷新，或停留在 0 导致永远不刷新。
	defaultOAuthTokenTTLSeconds int64 = 3600
	// oauthRefreshSkewSeconds 提前刷新的时间窗口。
	oauthRefreshSkewSeconds int64 = 60
	// insecureOAuthEnv 显式放行非回环 http:// OAuth 端点的环境变量（仅供本地/测试）。
	insecureOAuthEnv = "A2AMCP_ALLOW_INSECURE_OAUTH"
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

// OAuthState 一次授权流程的完整状态，存入 AuthConfig 以便复用。
// 字段名/JSON 结构与旧版本保持兼容；mu 仅用于进程内并发保护，不参与序列化。
// 注意：OAuthState 含未导出互斥锁，不要按值复制，请始终使用 *OAuthState 或 Snapshot()。
type OAuthState struct {
	ResourceServer        string `json:"resource_server"`
	AuthorizationServer   string `json:"authorization_server"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RegistrationEndpoint  string `json:"registration_endpoint"`
	ClientID              string `json:"client_id"`
	ClientSecret          string `json:"client_secret,omitempty"`
	Scopes                string `json:"scopes"`
	AccessToken           string `json:"access_token"`
	RefreshToken          string `json:"refresh_token"`
	ExpiresAt             int64  `json:"expires_at"`
	TokenType             string `json:"token_type"`
	RedirectURI           string `json:"redirect_uri"`

	mu sync.Mutex `json:"-"`
}

// OAuthSnapshot OAuthState 的一致只读快照（用于状态展示/发起刷新等，不直接暴露内部锁）。
type OAuthSnapshot struct {
	ResourceServer        string
	AuthorizationServer   string
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string
	ClientID              string
	ClientSecret          string
	Scopes                string
	AccessToken           string
	RefreshToken          string
	ExpiresAt             int64
	TokenType             string
	RedirectURI           string
}

// oauthStateAlias 去掉 OAuthState 的方法集，供 MarshalJSON 避免递归。
type oauthStateAlias OAuthState

// MarshalJSON 在持锁状态下逐字段取出快照后序列化，避免 Save 与自动刷新竞态。
func (s *OAuthState) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	s.mu.Lock()
	wire := oauthStateAlias{
		ResourceServer:        s.ResourceServer,
		AuthorizationServer:   s.AuthorizationServer,
		AuthorizationEndpoint: s.AuthorizationEndpoint,
		TokenEndpoint:         s.TokenEndpoint,
		RegistrationEndpoint:  s.RegistrationEndpoint,
		ClientID:              s.ClientID,
		ClientSecret:          s.ClientSecret,
		Scopes:                s.Scopes,
		AccessToken:           s.AccessToken,
		RefreshToken:          s.RefreshToken,
		ExpiresAt:             s.ExpiresAt,
		TokenType:             s.TokenType,
		RedirectURI:           s.RedirectURI,
	}
	s.mu.Unlock()
	return json.Marshal(&wire)
}

// Snapshot 返回当前 OAuth 状态的一致副本。
func (s *OAuthState) Snapshot() OAuthSnapshot {
	if s == nil {
		return OAuthSnapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return OAuthSnapshot{
		ResourceServer:        s.ResourceServer,
		AuthorizationServer:   s.AuthorizationServer,
		AuthorizationEndpoint: s.AuthorizationEndpoint,
		TokenEndpoint:         s.TokenEndpoint,
		RegistrationEndpoint:  s.RegistrationEndpoint,
		ClientID:              s.ClientID,
		ClientSecret:          s.ClientSecret,
		Scopes:                s.Scopes,
		AccessToken:           s.AccessToken,
		RefreshToken:          s.RefreshToken,
		ExpiresAt:             s.ExpiresAt,
		TokenType:             s.TokenType,
		RedirectURI:           s.RedirectURI,
	}
}

// ─── HTTP 辅助与安全策略 ──────────────────────────────────────────────────

func insecureOAuthAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(insecureOAuthEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// isLoopbackOAuthHost 仅接受明确列出的本地回环主机名，用于允许本地 http 测试。
func isLoopbackOAuthHost(host string) bool {
	switch strings.ToLower(strings.TrimSuffix(host, ".")) {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// validateOAuthURL 默认要求 HTTPS；回环 http 允许用于本地测试；非回环 http 必须
// 通过 A2AMCP_ALLOW_INSECURE_OAUTH=1 显式放行。其它 scheme（file/data/ftp 等）一律拒绝。
func validateOAuthURL(rawURL, what string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return fmt.Errorf("%s为空", what)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("%s非法: %v", what, err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%s缺少主机名: %s", what, rawURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackOAuthHost(u.Hostname()) || insecureOAuthAllowed() {
			return nil
		}
		return fmt.Errorf("%s必须使用 HTTPS（非回环 http 仅可通过环境变量 %s=1 显式放行）: %s", what, insecureOAuthEnv, rawURL)
	default:
		return fmt.Errorf("%s仅允许 https（本地测试允许回环 http）: %s", what, rawURL)
	}
}

// normalizeIssuer 规范化 RFC 8414 issuer 用于比较：scheme/host 小写、去默认端口、去末尾斜杠。
// issuer 不允许携带 query/fragment。
func normalizeIssuer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("issuer 为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("issuer 非法: %v", err)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return "", fmt.Errorf("issuer 不能包含 query/fragment: %s", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("issuer scheme 非法: %s", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("issuer 缺少主机名: %s", raw)
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostPart := host
	if strings.Contains(host, ":") {
		hostPart = "[" + host + "]"
	}
	if port != "" {
		hostPart += ":" + port
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	return scheme + "://" + hostPart + path, nil
}

func httpClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("重定向次数过多")
			}
			if err := validateOAuthURL(req.URL.String(), "OAuth 重定向目标"); err != nil {
				return err
			}
			// 元数据/令牌/注册请求可能携带授权码或 client_secret，只允许同源重定向。
			if len(via) > 0 && !sameOriginURL(via[0].URL, req.URL) {
				return fmt.Errorf("拒绝跨源 OAuth 重定向，避免泄露授权码或客户端凭据")
			}
			return nil
		},
	}
}

func getJSON(rawURL string, out interface{}) error {
	return getJSONContext(context.Background(), rawURL, out)
}

func getJSONContext(ctx context.Context, rawURL string, out interface{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateOAuthURL(rawURL, "OAuth 元数据端点"); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient().Do(req)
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
	return postJSONContext(context.Background(), rawURL, payload, out)
}

func postJSONContext(ctx context.Context, rawURL string, payload interface{}, out interface{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateOAuthURL(rawURL, "OAuth 端点"); err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient().Do(req)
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
	return probeAuthRequirementContext(context.Background(), resourceURL)
}

func probeAuthRequirementContext(ctx context.Context, resourceURL string) (bool, string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	payload := map[string]interface{}{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]interface{}{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]interface{}{},
			"clientInfo":      map[string]string{"name": "a2amcp-tester", "version": currentVersion},
		},
	}
	data, _ := json.Marshal(payload)

	client := httpClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resourceURL, strings.NewReader(string(data)))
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
	return discoverProtectedResourceContext(context.Background(), resourceURL, hintMetaURL)
}

func discoverProtectedResourceContext(ctx context.Context, resourceURL, hintMetaURL string) (*ProtectedResourceMetadata, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
		if err := getJSONContext(ctx, c, &md); err != nil {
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
	return discoverAuthServerContext(context.Background(), issuer)
}

func discoverAuthServerContext(ctx context.Context, issuer string) (*AuthServerMetadata, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateOAuthURL(issuer, "授权服务器 issuer"); err != nil {
		return nil, "", err
	}
	requestedIssuer, err := normalizeIssuer(issuer)
	if err != nil {
		return nil, "", err
	}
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
		if err := getJSONContext(ctx, c, &md); err != nil {
			lastErr = err
			continue
		}
		if md.AuthorizationEndpoint == "" || md.TokenEndpoint == "" {
			lastErr = fmt.Errorf("%s 缺少 authorize/token 端点", c)
			continue
		}
		// RFC 8414：返回的 issuer 必须与请求的 issuer 一致（规范化后比较）。
		if md.Issuer == "" {
			md.Issuer = issuer
		} else {
			gotIssuer, err := normalizeIssuer(md.Issuer)
			if err != nil {
				lastErr = fmt.Errorf("%s 返回的 issuer 非法: %v", c, err)
				continue
			}
			if gotIssuer != requestedIssuer {
				lastErr = fmt.Errorf("%s 返回的 issuer 不匹配: got %q want %q", c, md.Issuer, issuer)
				continue
			}
		}
		if err := validateOAuthURL(md.AuthorizationEndpoint, "authorization_endpoint"); err != nil {
			lastErr = err
			continue
		}
		if err := validateOAuthURL(md.TokenEndpoint, "token_endpoint"); err != nil {
			lastErr = err
			continue
		}
		if md.RegistrationEndpoint != "" {
			if err := validateOAuthURL(md.RegistrationEndpoint, "registration_endpoint"); err != nil {
				lastErr = err
				continue
			}
		}
		if md.RevocationEndpoint != "" {
			if err := validateOAuthURL(md.RevocationEndpoint, "revocation_endpoint"); err != nil {
				lastErr = err
				continue
			}
		}
		if md.IntrospectionEndpoint != "" {
			if err := validateOAuthURL(md.IntrospectionEndpoint, "introspection_endpoint"); err != nil {
				lastErr = err
				continue
			}
		}
		return &md, c, nil
	}
	return nil, "", fmt.Errorf("无法获取授权服务器元数据: %v", lastErr)
}

// ─── 2. 动态客户端注册 ─────────────────────────────────────────────────────

// RegisterClient RFC 7591 动态注册。redirectURI 必须是本机回环地址。
func RegisterClient(regEndpoint, redirectURI, scope string) (*ClientRegistration, error) {
	return registerClientContext(context.Background(), regEndpoint, redirectURI, scope)
}

func registerClientContext(ctx context.Context, regEndpoint, redirectURI, scope string) (*ClientRegistration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if regEndpoint == "" {
		return nil, fmt.Errorf("授权服务器未提供 registration_endpoint，需手工填 client_id")
	}
	payload := map[string]interface{}{
		"client_name":                "a2amcp-tester",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none", // 公共客户端；若服务器仍签发 secret，则按返回的 auth method 使用 basic
	}
	if scope != "" {
		payload["scope"] = scope
	}
	var reg ClientRegistration
	if err := postJSONContext(ctx, regEndpoint, payload, &reg); err != nil {
		return nil, fmt.Errorf("DCR 注册失败: %v", err)
	}
	if reg.ClientID == "" {
		return nil, fmt.Errorf("DCR 注册未返回 client_id")
	}
	return &reg, nil
}

// effectiveClientSecret 根据 DCR 返回的 token_endpoint_auth_method 决定是否携带 client_secret：
// 返回 none 时不发送 secret（即使响应里意外带了字段）；返回其它方法且确有 secret 时使用
// client_secret_basic（HTTP Basic）。未显式声明方法但签发了 secret 时，RFC 7591 默认按
// client_secret_basic 处理。
func effectiveClientSecret(reg *ClientRegistration) string {
	if reg == nil || reg.ClientSecret == "" {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(reg.TokenEndpointAuthMethod), "none") {
		return ""
	}
	return reg.ClientSecret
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

const (
	callbackCSP = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

	callbackStateErrorHTML = `<html><body style="font-family:sans-serif;padding:40px"><h2>state 校验失败</h2><p>回调缺少有效的 state，请回到应用重新发起授权。</p></body></html>`

	callbackErrorHTML = `<html><body style="font-family:sans-serif;padding:40px"><h2>授权失败</h2><p>%s</p><p>%s</p></body></html>`

	callbackSuccessHTML = `<html><body style="font-family:-apple-system,'PingFang SC',sans-serif;padding:48px;text-align:center;background:#f8f9fb">
<div style="max-width:420px;margin:0 auto;background:#fff;border-radius:12px;padding:40px;box-shadow:0 1px 3px rgba(0,0,0,.08)">
<div style="font-size:44px">✅</div><h2 style="margin:12px 0 8px">授权成功</h2>
<p style="color:#6b7280;font-size:14px">可以关闭此页面，回到测试工具查看结果。</p></div></body></html>`
)

// setCallbackHeaders 为所有回调响应设置禁止脚本执行/嗅探的防御性响应头。
func setCallbackHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", callbackCSP)
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
}

// callbackRedirectURI 由已绑定的回调 listener 推导 redirect_uri，保证 DCR、授权 URL 与换码一致。
func callbackRedirectURI(ln net.Listener) (string, error) {
	if ln == nil || ln.Addr() == nil {
		return "", fmt.Errorf("回调 listener 未就绪")
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return "", fmt.Errorf("无法确定回调端口: %v", ln.Addr())
	}
	return fmt.Sprintf("http://127.0.0.1:%d/callback", addr.Port), nil
}

// BeginAuthorization 启动本地回调服务器并构造授权 URL。
// 返回的 Wait() 会阻塞直到收到回调或超时。
// 保留旧签名以兼容测试；不携带 client_secret（等价于公开客户端）。
func BeginAuthorization(meta *AuthServerMetadata, clientID, scope, resource string, timeout time.Duration) (*AuthorizeResult, error) {
	return beginAuthorization(context.Background(), meta, clientID, "", scope, resource, timeout, nil)
}

// beginAuthorization 是授权流程的内部实现。
// 若 ln != nil，则复用调用方已创建并持有的回环 listener（用于先占端口完成 DCR），
// 本函数接管其生命周期：出错或 Wait 结束时负责关闭。
func beginAuthorization(ctx context.Context, meta *AuthServerMetadata, clientID, clientSecret, scope, resource string, timeout time.Duration, ln net.Listener) (*AuthorizeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if meta == nil {
		if ln != nil {
			ln.Close()
		}
		return nil, fmt.Errorf("授权服务器元数据为空")
	}
	if err := validateOAuthURL(meta.AuthorizationEndpoint, "authorization_endpoint"); err != nil {
		if ln != nil {
			ln.Close()
		}
		return nil, err
	}
	if err := validateOAuthURL(meta.TokenEndpoint, "token_endpoint"); err != nil {
		if ln != nil {
			ln.Close()
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		if ln != nil {
			ln.Close()
		}
		return nil, fmt.Errorf("授权已取消: %w", err)
	}
	// 本地回环 + 随机端口；若调用方已持有 listener 则复用同一端口。
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("无法启动本地回调服务: %v", err)
		}
	}
	fail := func(err error) (*AuthorizeResult, error) {
		ln.Close()
		return nil, err
	}
	redirectURI, err := callbackRedirectURI(ln)
	if err != nil {
		return fail(err)
	}

	verifier, challenge, err := PKCEPair()
	if err != nil {
		return fail(err)
	}
	state, err := randomString(16)
	if err != nil {
		return fail(err)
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
		setCallbackHeaders(w)
		qs := r.URL.Query()

		// 1) 先做恒定时间 state 校验，再处理 error/code。
		// state 缺失或不匹配时只回 400，不向 resultCh 发送任何内容，
		// 防止无 state 的伪造请求中止合法授权流程（DoS）。
		gotState := qs.Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, callbackStateErrorHTML)
			return
		}

		// 2) state 合法后才处理授权服务器返回的 error，且所有外部输入都做 HTML 转义。
		if e := qs.Get("error"); e != "" {
			desc := qs.Get("error_description")
			fmt.Fprintf(w, callbackErrorHTML, html.EscapeString(e), html.EscapeString(desc))
			select {
			case resultCh <- callbackData{err: e + ": " + desc}:
			default:
			}
			return
		}

		code := qs.Get("code")
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			msg := "回调未返回 code"
			fmt.Fprintf(w, callbackErrorHTML, html.EscapeString(msg), "")
			select {
			case resultCh <- callbackData{err: msg}:
			default:
			}
			return
		}
		fmt.Fprint(w, callbackSuccessHTML)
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

			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("授权已取消: %w", err)
			}
			var cb callbackData
			select {
			case cb = <-resultCh:
			case <-timer.C:
				return nil, fmt.Errorf("等待授权回调超时（%s）", timeout)
			case <-ctx.Done():
				return nil, fmt.Errorf("授权已取消: %w", ctx.Err())
			}
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("授权已取消: %w", err)
			}
			if cb.err != "" {
				return nil, fmt.Errorf("授权失败: %s", cb.err)
			}
			if cb.code == "" {
				return nil, fmt.Errorf("回调未返回 code")
			}
			return exchangeCodeContext(ctx, meta.TokenEndpoint, clientID, clientSecret, cb.code, verifier, redirectURI, resource)
		},
	}, nil
}

// exchangeCode 用授权码换取 token（保留原签名，供测试/兼容使用）。
func exchangeCode(tokenEndpoint, clientID, clientSecret, code, verifier, redirectURI, resource string) (*TokenResponse, error) {
	return exchangeCodeContext(context.Background(), tokenEndpoint, clientID, clientSecret, code, verifier, redirectURI, resource)
}

func exchangeCodeContext(ctx context.Context, tokenEndpoint, clientID, clientSecret, code, verifier, redirectURI, resource string) (*TokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateOAuthURL(tokenEndpoint, "token_endpoint"); err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	if resource != "" {
		form.Set("resource", resource)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// 只有存在有效 secret（服务器未声明 none）时才使用 client_secret_basic。
	if clientSecret != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, fmt.Errorf("读取令牌响应失败: %v", readErr)
	}

	var tr TokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("令牌端点 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
		}
		return nil, fmt.Errorf("令牌响应解析失败: %v (%s)", err, truncate(string(body), 300))
	}
	if tr.Error != "" {
		return nil, fmt.Errorf("令牌端点返回错误: %s %s", tr.Error, tr.ErrorDesc)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("令牌端点 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("未返回 access_token: %s", truncate(string(body), 300))
	}
	return &tr, nil
}

// RefreshAccessToken 用 refresh_token 换新 token
func RefreshAccessToken(tokenEndpoint, clientID, clientSecret, refreshToken, resource string) (*TokenResponse, error) {
	return refreshAccessTokenContext(context.Background(), tokenEndpoint, clientID, clientSecret, refreshToken, resource)
}

func refreshAccessTokenContext(ctx context.Context, tokenEndpoint, clientID, clientSecret, refreshToken, resource string) (*TokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateOAuthURL(tokenEndpoint, "token_endpoint"); err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	if resource != "" {
		form.Set("resource", resource)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// 与换码路径保持一致：有 secret 才使用 client_secret_basic；none 时不发送。
	if clientSecret != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, fmt.Errorf("读取刷新响应失败: %v", readErr)
	}

	var tr TokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("刷新端点 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
		}
		return nil, fmt.Errorf("刷新响应解析失败: %v", err)
	}
	if tr.Error != "" {
		return nil, fmt.Errorf("刷新失败: %s %s", tr.Error, tr.ErrorDesc)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("刷新端点 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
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
	return RunOAuthFlowContext(context.Background(), resourceURL, timeout, autoOpen, onNeedUser)
}

// RunOAuthFlowContext 与 RunOAuthFlow 相同，但支持通过 ctx 取消整个流程
// （包括 HTTP 发现、DCR 阶段，以及等待回调/换码阶段）。取消时会关闭回调 listener。
func RunOAuthFlowContext(ctx context.Context, resourceURL string, timeout time.Duration, autoOpen bool, onNeedUser func(authURL, redirectURI string)) (*OAuthFlowResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := &OAuthFlowResult{Log: []string{}}
	add := func(s string) { res.Log = append(res.Log, s) }
	cancelledErr := func() error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("授权已取消: %w", err)
		}
		return nil
	}

	isURI := strings.HasPrefix(resourceURL, "http://") || strings.HasPrefix(resourceURL, "https://")
	if !isURI {
		return res, fmt.Errorf("请提供 MCP 端点 URL")
	}
	if err := cancelledErr(); err != nil {
		return res, err
	}

	// 1. 探测
	add("① 探测鉴权要求…")
	needsAuth, metaHint, challenge, err := probeAuthRequirementContext(ctx, resourceURL)
	if err != nil {
		add("   探测失败: " + err.Error())
		if cerr := cancelledErr(); cerr != nil {
			return res, cerr
		}
	}
	if challenge != "" {
		add("   WWW-Authenticate: " + truncate(challenge, 160))
	}
	if !needsAuth {
		add("   该端点未返回 401，可能无需鉴权；仍尝试继续发现元数据")
	}
	if err := cancelledErr(); err != nil {
		return res, err
	}

	// 2. 受保护资源元数据
	add("② 获取受保护资源元数据 (RFC 9728)…")
	prm, prmURL, err := discoverProtectedResourceContext(ctx, resourceURL, metaHint)
	if err != nil {
		if cerr := cancelledErr(); cerr != nil {
			return res, cerr
		}
		return res, err
	}
	add("   " + prmURL)
	add(fmt.Sprintf("   resource=%s  scopes=%v", prm.Resource, prm.ScopesSupported))

	// 实际用于授权 URL / 换码 / 后续刷新的规范 resource：
	// PRM 声明了 resource 就用 PRM.Resource，否则退回用户填写的 MCP URL。
	canonicalResource := prm.Resource
	if canonicalResource == "" {
		canonicalResource = resourceURL
	}

	// 3. 授权服务器元数据
	add("③ 获取授权服务器元数据 (RFC 8414)…")
	issuer := prm.AuthorizationServers[0]
	asm, asmURL, err := discoverAuthServerContext(ctx, issuer)
	if err != nil {
		if cerr := cancelledErr(); cerr != nil {
			return res, cerr
		}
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
	if err := cancelledErr(); err != nil {
		return res, err
	}

	// 4. DCR：先创建并持有回调 listener，整个 DCR → 授权 URL → 换码都用同一个端口。
	add("④ 动态客户端注册 (RFC 7591)…")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return res, fmt.Errorf("无法启动本地回调服务: %v", err)
	}
	listenerOwned := true
	defer func() {
		if listenerOwned {
			ln.Close()
		}
	}()
	redirectURI, err := callbackRedirectURI(ln)
	if err != nil {
		return res, err
	}

	reg, err := registerClientContext(ctx, asm.RegistrationEndpoint, redirectURI, scope)
	if err != nil {
		add("   注册失败: " + err.Error())
		if cerr := cancelledErr(); cerr != nil {
			return res, cerr
		}
		return res, err
	}
	clientSecret := effectiveClientSecret(reg)
	add(fmt.Sprintf("   client_id=%s  auth_method=%s", reg.ClientID, reg.TokenEndpointAuthMethod))

	// 5. 授权码 + PKCE（复用已注册的 listener / redirectURI，并传入 DCR 得到的 clientSecret）
	add("⑤ 生成 PKCE 并等待授权…")
	authRes, err := beginAuthorization(ctx, asm, reg.ClientID, clientSecret, scope, canonicalResource, timeout, ln)
	// listener 已交由 beginAuthorization 管理（失败时其内部已关闭）。
	listenerOwned = false
	if err != nil {
		if cerr := cancelledErr(); cerr != nil {
			return res, cerr
		}
		return res, err
	}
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
		if cerr := cancelledErr(); cerr != nil {
			return res, cerr
		}
		return res, err
	}
	add(fmt.Sprintf("   取得 access_token（%s，有效期 %ds）", tr.TokenType, tr.ExpiresIn))

	// 组装状态：ResourceServer 保存实际换码使用的规范 resource，刷新时原样使用。
	st := &OAuthState{
		ResourceServer:        canonicalResource,
		AuthorizationServer:   asm.Issuer,
		AuthorizationEndpoint: asm.AuthorizationEndpoint,
		TokenEndpoint:         asm.TokenEndpoint,
		RegistrationEndpoint:  asm.RegistrationEndpoint,
		ClientID:              reg.ClientID,
		ClientSecret:          clientSecret,
		Scopes:                scope,
		AccessToken:           tr.AccessToken,
		RefreshToken:          tr.RefreshToken,
		TokenType:             tr.TokenType,
		RedirectURI:           authRes.RedirectURI,
	}
	// expires_in 缺失/<=0 时使用保守默认 TTL，避免 ExpiresAt=0 永远不刷新。
	st.ExpiresAt = tokenExpiresAt(tr, time.Now())
	res.State = st
	add("⑥ 授权完成")
	return res, nil
}

// tokenExpiresAt 计算令牌过期时间戳；expires_in 缺失或 <=0 时使用默认 TTL。
func tokenExpiresAt(tr *TokenResponse, now time.Time) int64 {
	ttl := defaultOAuthTokenTTLSeconds
	if tr != nil && tr.ExpiresIn > 0 {
		ttl = tr.ExpiresIn
	}
	return now.Unix() + ttl
}

// applyTokenResponseLocked 在已持有 s.mu 时应用令牌响应（初次/刷新共用）。
// 始终重新计算 ExpiresAt：缺失 expires_in 时采用默认 TTL，而不是保留旧的过期时间戳。
func (s *OAuthState) applyTokenResponseLocked(tr *TokenResponse) error {
	if s == nil {
		return fmt.Errorf("OAuth 状态为空")
	}
	if tr == nil {
		return fmt.Errorf("令牌响应为空")
	}
	if tr.Error != "" {
		return fmt.Errorf("令牌端点返回错误: %s %s", tr.Error, tr.ErrorDesc)
	}
	if tr.AccessToken == "" {
		return fmt.Errorf("令牌响应缺少 access_token")
	}
	s.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		s.RefreshToken = tr.RefreshToken
	}
	if tr.TokenType != "" {
		s.TokenType = tr.TokenType
	}
	s.ExpiresAt = tokenExpiresAt(tr, time.Now())
	return nil
}

// ApplyTokenResponse 安全地应用一次令牌响应（如手动刷新结果）：
// 更新 AccessToken / RefreshToken（响应非空才轮换）/ TokenType / ExpiresAt。
// 返回 error 时不修改任何字段。
func (s *OAuthState) ApplyTokenResponse(tr *TokenResponse) error {
	if s == nil {
		return fmt.Errorf("OAuth 状态为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyTokenResponseLocked(tr)
}

// EnsureFreshToken 若 token 即将过期（60s 内）则自动刷新。
// 整个检查+刷新过程持有 s.mu，保证并发调用只触发一次刷新，避免轮换 refresh_token 被并发双花。
func (s *OAuthState) EnsureFreshToken() (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.RefreshToken == "" || s.TokenEndpoint == "" {
		return false, nil
	}
	// ExpiresAt==0 表示旧版本/手工配置留下的未知过期时间：有 refresh_token 时主动刷新一次，
	// 应用响应后会写入新的 ExpiresAt（缺失 expires_in 则用默认 TTL），避免永远不自动刷新。
	if s.ExpiresAt != 0 && time.Now().Unix() < s.ExpiresAt-oauthRefreshSkewSeconds {
		return false, nil
	}
	tr, err := RefreshAccessToken(s.TokenEndpoint, s.ClientID, s.ClientSecret, s.RefreshToken, s.ResourceServer)
	if err != nil {
		return false, err
	}
	if err := s.applyTokenResponseLocked(tr); err != nil {
		return false, err
	}
	return true, nil
}

// ForceRefresh 忽略当前过期时间，强制使用当前 refresh_token 刷新一次并应用结果。
// 内部持锁，与 EnsureFreshToken 串行，避免并发双花轮换 refresh_token。
// refresh_token 为空或缺少 token_endpoint 时返回明确错误；成功返回 (true, nil)。
func (s *OAuthState) ForceRefresh() (bool, error) {
	if s == nil {
		return false, fmt.Errorf("OAuth 状态为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.RefreshToken == "" {
		return false, fmt.Errorf("没有 refresh_token，需重新授权")
	}
	if s.TokenEndpoint == "" {
		return false, fmt.Errorf("缺少 token_endpoint，无法刷新")
	}
	tr, err := RefreshAccessToken(s.TokenEndpoint, s.ClientID, s.ClientSecret, s.RefreshToken, s.ResourceServer)
	if err != nil {
		return false, err
	}
	if err := s.applyTokenResponseLocked(tr); err != nil {
		return false, err
	}
	return true, nil
}
