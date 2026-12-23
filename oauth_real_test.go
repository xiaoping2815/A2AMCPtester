package main

import (
	"os"
	"testing"
)

// 真实调用 58pic 的发现链路（不触发授权），验证探测逻辑对生产服务有效
func TestReal58picDiscovery(t *testing.T) {
	if os.Getenv("REAL_TEST") == "" {
		t.Skip("设置 REAL_TEST=1 才执行真实网络测试")
	}
	// 该真实服务使用非回环 http:// 端点；仅此显式测试放行，生产默认仍要求 HTTPS。
	t.Setenv("A2AMCP_ALLOW_INSECURE_OAUTH", "1")
	const urlStr = "http://mcp.58pic.com/mcp"

	needsAuth, metaHint, challenge, err := ProbeAuthRequirement(urlStr)
	if err != nil {
		t.Fatalf("探测失败: %v", err)
	}
	if !needsAuth {
		t.Fatal("应识别为需要鉴权")
	}
	t.Logf("WWW-Authenticate: %s", challenge)
	if metaHint == "" {
		t.Fatal("未解析出 resource_metadata")
	}

	prm, prmURL, err := DiscoverProtectedResource(urlStr, metaHint)
	if err != nil {
		t.Fatalf("资源元数据失败: %v", err)
	}
	t.Logf("PRM: %s", prmURL)
	t.Logf("  resource=%s scopes=%v", prm.Resource, prm.ScopesSupported)
	if len(prm.AuthorizationServers) == 0 {
		t.Fatal("缺少 authorization_servers")
	}

	asm, asmURL, err := DiscoverAuthServer(prm.AuthorizationServers[0])
	if err != nil {
		t.Fatalf("授权服务器元数据失败: %v", err)
	}
	t.Logf("ASM: %s", asmURL)
	t.Logf("  issuer=%s", asm.Issuer)
	t.Logf("  authorize=%s", asm.AuthorizationEndpoint)
	t.Logf("  token=%s", asm.TokenEndpoint)
	t.Logf("  register=%s", asm.RegistrationEndpoint)
	t.Logf("  pkce=%v", asm.CodeChallengeMethodsSupported)

	if asm.RegistrationEndpoint == "" {
		t.Error("该服务未提供 DCR 端点")
	}
	found := false
	for _, m := range asm.CodeChallengeMethodsSupported {
		if m == "S256" {
			found = true
		}
	}
	if !found {
		t.Error("未声明支持 PKCE S256")
	}

	// DCR 注册（会真实创建客户端，验证端点可用）
	reg, err := RegisterClient(asm.RegistrationEndpoint, "http://127.0.0.1:12345/callback",
		joinScopes(prm.ScopesSupported))
	if err != nil {
		t.Fatalf("DCR 失败: %v", err)
	}
	t.Logf("DCR 成功: client_id=%s auth_method=%s", reg.ClientID, reg.TokenEndpointAuthMethod)
}

func joinScopes(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += " "
		}
		out += v
	}
	return out
}
