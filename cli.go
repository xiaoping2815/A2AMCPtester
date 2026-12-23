package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
		os.Exit(runCLIMCP(args[1:]))
	case "a2a":
		os.Exit(runCLIA2A(args[1:]))
	case "task":
		os.Exit(runCLITask(args[1:]))
	case "tasks":
		os.Exit(runCLITasks(args[1:]))
	case "tool":
		os.Exit(runCLITool(args[1:]))
	case "history":
		os.Exit(runCLIHistory(args[1:]))
	case "openai":
		// --cli openai <base_url> <model> <api_key>，api_key 支持 env:/file: 引用
		if len(args) < 4 || strings.TrimSpace(args[1]) == "" || strings.TrimSpace(args[2]) == "" {
			fmt.Fprintln(os.Stderr, "用法: --cli openai <base_url> <model> <api_key>")
			os.Exit(2)
		}
		os.Exit(runCLIOpenAIFlags(args[1], args[2], args[3], args[4:]))
	case "chat":
		// --cli chat <base_url> <model> <api_key> <a2a_url> <prompt>
		if len(args) < 6 || strings.TrimSpace(args[4]) == "" || strings.TrimSpace(strings.Join(args[5:], " ")) == "" {
			fmt.Fprintln(os.Stderr, "用法: --cli chat <base_url> <model> <api_key> <a2a_url> <prompt>")
			os.Exit(2)
		}
		os.Exit(runCLIChat(args[1], args[2], args[3], args[4], strings.Join(args[5:], " ")))
	case "all", "report":
		os.Exit(runCLIBatchExtra(args[0], args[1:]))
	case "serve":
		runCLIServe(args[1:])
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
		for i := 2; i < len(args); i++ {
			switch args[i] {
			case "--spec":
				if i+1 >= len(args) {
					fmt.Fprintln(os.Stderr, "--spec 缺少规范类型（workbuddy 或 ta）")
					os.Exit(2)
				}
				spec = args[i+1]
				i++
			default:
				fmt.Fprintf(os.Stderr, "未知参数或缺少 --spec 值: %s\n", args[i])
				os.Exit(2)
			}
		}
		switch strings.ToLower(strings.TrimSpace(spec)) {
		case "workbuddy", "ta", "teleagent", "电信":
		default:
			fmt.Fprintf(os.Stderr, "不支持的规范类型 %q，仅支持 workbuddy 或 ta\n", spec)
			os.Exit(2)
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

// runCLIOpenAI 对 OpenAI 兼容端点做一次最小真实调用，不落盘、不打印 API Key。
func runCLIOpenAI(baseURL, model, apiKey string) int {
	cfg := OpenAIConfig{Name: "cli", BaseURL: baseURL, Model: model, APIKey: apiKey, Temperature: 0.7}
	res, err := ChatCompletion(cfg, []ChatMessage{{Role: "user", Content: "请用一句简短的话问候用户。"}})
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ 大模型调用失败: %v\n", err)
		return 1
	}
	fmt.Printf("✅ 大模型调用成功\n模型: %s\nfinish_reason: %s\n耗时: %d ms\ntokens: prompt=%d / completion=%d / reasoning=%d / total=%d\n回复: %s\n",
		res.Model, res.FinishReason, res.LatencyMs, res.PromptTokens, res.CompletionTokens, res.ReasoningTokens, res.TotalTokens, res.Content)
	return 0
}

// runCLIChat 执行 --cli chat：大模型生成回答 → 转发给 A2A Agent → 打印链路结果。
func runCLIChat(baseURL, model, apiKey, a2aURL, prompt string) int {
	cfg := OpenAIConfig{Name: "cli", BaseURL: baseURL, Model: model, APIKey: apiKey, Temperature: 0.7}
	agent := A2AAgentConfig{Name: "cli-target", URL: a2aURL, Auth: AuthConfig{Type: "none"}}
	res := ChatAndSendA2A(cfg, agent, prompt, nil)
	fmt.Print(res.FormatReport())
	if res.Success {
		return 0
	}
	return 1
}

// runCLIBatch 执行 --cli all / report：配置损坏、报告写入失败或任一批量目标失败都返回非0。
func runCLIBatch() {
	cfg, cfgErr := LoadConfig()
	if cfgErr != "" {
		fmt.Fprintln(os.Stderr, "⚠ "+cfgErr)
		os.Exit(1)
	}
	entries := runAllEntries()
	if len(entries) == 0 {
		fmt.Println("配置中没有任何目标")
		fmt.Printf("配置文件: %s\n", ConfigPath())
		if len(cfg.MCPServers) == 0 && len(cfg.A2AAgents) == 0 {
			fmt.Println("提示: 配置已读取成功，但 mcp_servers / a2a_agents 均为空")
		}
		return
	}
	path := DefaultReportPath()
	if err := WriteHTML(path, "A2AMCP 批量测试报告", entries); err != nil {
		fmt.Fprintln(os.Stderr, "报告写入失败:", err)
		os.Exit(1)
	}
	pass, fail := 0, 0
	for _, e := range entries {
		if e.Connected {
			pass++
		} else {
			fail++
			fmt.Fprintf(os.Stderr, "❌ %s %s (%s) 未通过\n", e.Kind, e.Name, e.URL)
		}
	}
	fmt.Printf("批量完成: %d 项（成功 %d / 失败 %d），报告: %s\n", len(entries), pass, fail, path)
	if fail > 0 {
		os.Exit(1)
	}
}

func runCLIServe(args []string) {
	port := 7801
	bind := "127.0.0.1"
	token := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--bind":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--bind 缺少地址")
				os.Exit(2)
			}
			bind = args[i+1]
			i++
		case "--port":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--port 缺少端口号")
				os.Exit(2)
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 0 || n > 65535 {
				fmt.Fprintln(os.Stderr, "--port 必须是 0-65535 的整数")
				os.Exit(2)
			}
			port = n
			i++
		case "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--token 缺少值")
				os.Exit(2)
			}
			token = args[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "--cli serve 未知参数: %s\n", args[i])
			os.Exit(2)
		}
	}
	p, err := StartServer(ServerOptions{Port: uint16(port), Bind: bind, Token: token, MaxConcurrent: 8})
	if err != nil {
		fmt.Fprintln(os.Stderr, "内置 MCP Server 启动失败:", err)
		os.Exit(1)
	}
	fmt.Printf("内置 MCP Server 已启动：http://%s:%d/mcp\n", bind, p)
	if token == "" && (bind == "0.0.0.0" || bind == "::" || bind == "") {
		fmt.Fprintln(os.Stderr, "⚠ 当前监听非回环地址但未设置 Token，请使用 --token 设置访问令牌")
	}
	select {}
}

// runCLIOAuth 命令行版 OAuth：发现 → DCR → 打开浏览器 → 换 token
func runCLIOAuth(args []string) {
	targetURL := args[0]
	savePath := ""
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--save":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--save 缺少配置文件路径")
				os.Exit(2)
			}
			savePath = args[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "未知参数或缺少 --save 值: %s\n", args[i])
			os.Exit(2)
		}
	}

	fmt.Printf("目标: %s\n\n", targetURL)
	flow, err := RunOAuthFlowContext(context.Background(), targetURL, 3*time.Minute, true, func(authURL, redirectURI string) {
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
	if flow == nil || flow.State == nil {
		fmt.Println("\n❌ 授权失败: 未获取到凭据")
		os.Exit(1)
	}

	st := flow.State
	snap := st.Snapshot()
	fmt.Println("\n✅ 授权成功")
	fmt.Printf("  access_token: %s…\n", maskToken(snap.AccessToken))

	// 立即用 token 验证一次 MCP
	fmt.Println("\n验证 MCP 连接…")
	r := TestMCP(targetURL, "Bearer "+snap.AccessToken, "auto", DefaultVersions())
	fmt.Print(r.FormatReport())

	exitCode := 0
	if !r.Connected {
		fmt.Fprintln(os.Stderr, "❌ token 已获取，但 MCP 验证未通过")
		exitCode = 1
	}

	if savePath != "" {
		target := savePath
		if savePath == "-" {
			target = ConfigPath()
		}
		if abs, err := filepath.Abs(target); err == nil {
			target = abs
		}
		var cfg *AppConfig
		var cfgErr string
		if savePath != "-" {
			// 指定路径存在时以该文件为基础读取，避免覆盖它已有的其它条目。
			oldEnv, hadOld := os.LookupEnv("A2AMCP_CONFIG")
			_ = os.Setenv("A2AMCP_CONFIG", target)
			cfg, cfgErr = LoadConfig()
			if hadOld {
				_ = os.Setenv("A2AMCP_CONFIG", oldEnv)
			} else {
				_ = os.Unsetenv("A2AMCP_CONFIG")
			}
		} else {
			cfg, cfgErr = LoadConfig()
		}
		if cfgErr != "" {
			fmt.Fprintln(os.Stderr, "配置解析失败，为避免覆盖原文件，未保存:", cfgErr)
			exitCode = 1
		} else {
			entry := McpServerConfig{
				ID: NewID("mcp"), Name: hostOf(targetURL), URL: targetURL,
				Auth:            AuthConfig{Type: "oauth", OAuth: st, AccessToken: snap.AccessToken, RefreshToken: snap.RefreshToken},
				ProtocolVersion: "auto",
			}
			// 同一 URL 已存在则更新凭据，不重复追加条目。
			updated := false
			for i := range cfg.MCPServers {
				if cfg.MCPServers[i].URL == targetURL {
					cfg.MCPServers[i].Auth = entry.Auth
					if cfg.MCPServers[i].ID == "" {
						cfg.MCPServers[i].ID = entry.ID
					}
					updated = true
					break
				}
			}
			if !updated {
				cfg.MCPServers = append(cfg.MCPServers, entry)
			}
			if dir := filepath.Dir(target); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					fmt.Fprintln(os.Stderr, "保存配置失败:", err)
					exitCode = 1
				} else if err := cfg.SaveTo(target); err != nil {
					fmt.Fprintln(os.Stderr, "保存配置失败:", err)
					exitCode = 1
				} else {
					fmt.Printf("已写入配置: %s\n", target)
				}
			} else if err := cfg.SaveTo(target); err != nil {
				fmt.Fprintln(os.Stderr, "保存配置失败:", err)
				exitCode = 1
			} else {
				fmt.Printf("已写入配置: %s\n", target)
			}
		}
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func maskToken(t string) string {
	if len(t) <= 16 {
		return "****"
	}
	return t[:4] + "…" + t[len(t)-4:]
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
  --cli mcp     <url> [--token T] [--version V]  测试单个 MCP Server
  --cli a2a     <url> [--token T]               测试单个 A2A Agent
  --cli tool    <mcp_url> <tool> [--args JSON] [--token T]  调用 MCP 工具
  --cli task    <a2a_url> <task_id> [--token T] [--cancel] [--json]  查询/取消 A2A 任务
  --cli tasks   <a2a_url> [--token T] [--context ID] [--page-size N] [--page-token P] [--json]
                                 列出 A2A 任务
  --cli history [--limit N] [--json] [--kind MCP|A2A|OpenAI] [--profile NAME] [--failed] [--search TEXT] [--clear]
                                 查看/筛选/清空测试历史（默认最近20条）
  --cli openai  <base_url> <model> <api_key> [--stream] [--prompt TEXT]
                                 调用 OpenAI 兼容 /chat/completions
  --cli chat    <base_url> <model> <api_key> <a2a_url> <prompt>
                                 大模型生成回答并转发给 A2A Agent
                                 （api_key 支持 env:变量名 / file:路径 / 明文）
  --cli oauth   <mcp-url>        执行 OAuth 授权（发现→DCR→PKCE→换 token）
               [--save <path>]   授权成功后写入配置（默认配置文件，- 同默认）
  --cli connector <zip>          校验 Connector 交付包
               [--spec workbuddy|ta]  指定规范，默认 workbuddy
  --cli all|report [--format html|csv|json|junit] [--out path] [--title text]
                                 批量测试并导出报告（有失败项时退出码非0）
  --cli serve [--bind addr] [--port n] [--token t]  常驻 MCP Server（默认仅本机）
`, currentVersion)
}
