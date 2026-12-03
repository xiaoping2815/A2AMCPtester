package main

import (
	"fmt"
	"os"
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
	default:
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Println(`A2A/MCP 协议测试工具 v0.7.0
CLI:
  --cli mcp     <url>
  --cli a2a     <url>
  --cli all              批量测试并导出报告
  --cli report           批量测试并导出报告
  --cli serve            常驻 MCP Server`)
}
