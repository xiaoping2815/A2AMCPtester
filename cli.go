package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func runCLI(args []string) {
	if len(args) == 0 {
		printUsage()
		os.Exit(2)
	}

	switch args[0] {
	case "mcp":
		if len(args) < 2 { printUsage(); os.Exit(2) }
		cfg, _ := LoadConfig()
		r := TestMCP(args[1], "", "auto", cfg.ProtocolVersions)
		fmt.Print(r.FormatReport())
		if r.Connected { os.Exit(0) } else { os.Exit(1) }
	case "a2a":
		if len(args) < 2 { printUsage(); os.Exit(2) }
		r := TestA2A(args[1], "")
		fmt.Print(r.FormatReport())
		if r.Connected { os.Exit(0) } else { os.Exit(1) }
	case "all":
		cfg, cfgErr := LoadConfig()
		if cfgErr != "" {
			fmt.Fprintln(os.Stderr, "⚠ "+cfgErr)
		}
		entries := runAllEntries()
		if len(entries) == 0 {
			fmt.Println("配置中没有任何目标")
			fmt.Printf("配置文件: %s\n", ConfigPath())
			if cfgErr == "" && len(cfg.MCPServers) == 0 && len(cfg.A2AAgents) == 0 {
				fmt.Println("提示: 配置已读取成功，但 mcp_servers / a2a_agents 均为空")
			}
			os.Exit(0)
		}
		path := DefaultReportPath()
		WriteHTML(path, "A2AMCP 批量测试报告", entries)
		fmt.Printf("批量完成: %d 项，报告: %s\n", len(entries), path)
	case "report":
		entries := runAllEntries()
		path := DefaultReportPath()
		WriteHTML(path, "A2AMCP 批量测试报告", entries)
		fmt.Printf("报告已生成: %s\n", path)
	case "serve":
		StartServer(ServerOptions{Port: 7801, Bind: "127.0.0.1", MaxConcurrent: 8})
		fmt.Println("内置 MCP Server 已启动：http://127.0.0.1:7801/mcp")
		select {}
	case "oauth":
		// --cli oauth <mcp-url> [--save <config.json>]
		if len(args) < 2 {
			fmt.Println("用法: --cli oauth <mcp-url> [--save <config.json>]")
			os.Exit(2)
		}
		runCLIOAuth(args[1:])
	case "connector":
		// --cli connector <connector.zip> [--spec workbuddy|ta]
		if len(args) < 2 {
			fmt.Println("用法: --cli connector <connector.zip> [--spec workbuddy|ta]")
			fmt.Println("  --spec  规范类型，默认 workbuddy")
			os.Exit(2)
		}
		zipPath := args[1]
		spec := "workbuddy"
		for i := 2; i < len(args)-1; i++ {
			if args[i] == "--spec" {
				spec = args[i+1]
			}
		}
		rep := ValidateConnectorZipWithSpec(zipPath, NormalizeSpec(spec))
		fmt.Print(rep.FormatReport())
		if !rep.OK {
			os.Exit(1)
		}
	default:
		printUsage()
		os.Exit(2)
	}
}

// runCLIOAuth 命令行版 OAuth：发现 → DCR → 打开浏览器 → 换 token
func runCLIOAuth(args []string) {
	targetURL := args[0]
	savePath := ""
	for i := 1; i < len(args)-1; i++ {
		if args[i] == "--save" {
			savePath = args[i+1]
		}
	}

	fmt.Printf("目标: %s\n\n", targetURL)
	flow, err := RunOAuthFlow(targetURL, 3*time.Minute, true, func(authURL, redirectURI string) {
		fmt.Println("──────────────────────────────────────────────")
		fmt.Println("请在浏览器完成登录授权（已尝试自动打开）：")
		fmt.Println()
		fmt.Println(authURL)
		fmt.Println()
		fmt.Printf("回调地址: %s\n", redirectURI)
		fmt.Println("──────────────────────────────────────────────")
		fmt.Println("等待授权回调…")
	})
	if flow != nil {
		for _, l := range flow.Log {
			fmt.Println(l)
		}
	}
	if err != nil {
		fmt.Println("\n❌ 授权失败:", err)
		os.Exit(1)
	}

	st := flow.State
	fmt.Println("\n✅ 授权成功")
	fmt.Printf("  access_token: %s…\n", maskToken(st.AccessToken))

	// 立即用 token 验证一次 MCP
	fmt.Println("\n验证 MCP 连接…")
	r := TestMCP(targetURL, "Bearer "+st.AccessToken, "auto", DefaultVersions())
	fmt.Print(r.FormatReport())

	if savePath != "" {
		cfg, _ := LoadConfig()
		cfg.MCPServers = append(cfg.MCPServers, McpServerConfig{
			ID: NewID("mcp"), Name: hostOf(targetURL), URL: targetURL,
			Auth: AuthConfig{Type: "oauth", OAuth: st, AccessToken: st.AccessToken, RefreshToken: st.RefreshToken},
			ProtocolVersion: "auto",
		})
		PathPtr := ConfigPath()
		if savePath != "-" {
			PathPtr = savePath
		}
		_ = PathPtr
		if err := cfg.Save(); err != nil {
			fmt.Println("保存配置失败:", err)
		} else {
			fmt.Printf("已写入配置: %s\n", ConfigPath())
		}
	}
}

func maskToken(t string) string {
	if len(t) <= 12 {
		return "****"
	}
	return t[:8] + "…" + t[len(t)-4:]
}

func hostOf(rawURL string) string {
	s := rawURL
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "https://")
	if i := strings.IndexAny(s, "/"); i > 0 {
		s = s[:i]
	}
	return s
}

func printUsage() {
	fmt.Printf(`A2A/MCP 协议测试工具 v%s
CLI:
  --cli mcp     <url>            测试单个 MCP Server
  --cli a2a     <url>            测试单个 A2A Agent
  --cli oauth   <mcp-url>        执行 OAuth 授权（发现→DCR→PKCE→换 token）
               [--save <path>]   授权成功后写入配置
  --cli connector <zip>          校验 Connector 交付包
               [--spec workbuddy|ta]  指定规范，默认 workbuddy
  --cli all                      批量测试并导出报告
  --cli report                   批量测试并导出报告
  --cli serve                    常驻 MCP Server
`, currentVersion)
}
