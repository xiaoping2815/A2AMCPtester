package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func cliBearer(token string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", nil
	}
	resolved := strings.TrimSpace(ResolveSecret(token))
	if resolved == "" {
		return "", fmt.Errorf("Token 引用 %s 未解析到内容", token)
	}
	return "Bearer " + resolved, nil
}

// runCLIMCP 实现 --cli mcp <url> [--token T] [--version V]。
func runCLIMCP(args []string) int {
	if len(args) < 1 || strings.TrimSpace(args[0]) == "" {
		fmt.Fprintln(os.Stderr, "用法: --cli mcp <url> [--token T] [--version V]")
		return 2
	}
	targetURL, token, version := args[0], "", "auto"
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--token 缺少值")
				return 2
			}
			token = args[i+1]
			i++
		case "--version":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--version 缺少值")
				return 2
			}
			version = args[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", args[i])
			return 2
		}
	}
	authHeader, err := cliBearer(token)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	cfg, _ := LoadConfig()
	r := TestMCP(targetURL, authHeader, version, cfg.ProtocolVersions)
	fmt.Print(r.FormatReport())
	if r.Connected {
		return 0
	}
	return 1
}

// runCLIA2A 实现 --cli a2a <url> [--token T]。
func runCLIA2A(args []string) int {
	if len(args) < 1 || strings.TrimSpace(args[0]) == "" {
		fmt.Fprintln(os.Stderr, "用法: --cli a2a <url> [--token T]")
		return 2
	}
	targetURL, token := args[0], ""
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--token 缺少值")
				return 2
			}
			token = args[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", args[i])
			return 2
		}
	}
	authHeader, err := cliBearer(token)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	r := TestA2A(targetURL, authHeader)
	fmt.Print(r.FormatReport())
	if r.Connected {
		return 0
	}
	return 1
}

// runCLITask 实现 --cli task <a2a_url> <task_id> [--token T] [--cancel] [--json]。
func runCLITask(args []string) int {
	if len(args) < 2 || strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
		fmt.Fprintln(os.Stderr, "用法: --cli task <a2a_url> <task_id> [--token T] [--cancel] [--json]")
		return 2
	}
	targetURL, taskID, token := args[0], args[1], ""
	cancel, jsonOut := false, false
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--token 缺少值")
				return 2
			}
			token = args[i+1]
			i++
		case "--cancel":
			cancel = true
		case "--json":
			jsonOut = true
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", args[i])
			return 2
		}
	}
	authHeader, err := cliBearer(token)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	var res A2ATaskResult
	if cancel {
		res, err = CancelA2ATask(targetURL, authHeader, taskID)
	} else {
		res, err = GetA2ATask(targetURL, authHeader, taskID)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ A2A 任务操作失败: %v\n", err)
		return 1
	}
	if jsonOut {
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
	} else {
		fmt.Print(res.FormatReport())
	}
	return 0
}

// runCLITasks 实现 --cli tasks <a2a_url> [--token T] [--context ID] [--page-size N] [--page-token P] [--json]。
func runCLITasks(args []string) int {
	if len(args) < 1 || strings.TrimSpace(args[0]) == "" {
		fmt.Fprintln(os.Stderr, "用法: --cli tasks <a2a_url> [--token T] [--context ID] [--page-size N] [--page-token P] [--json]")
		return 2
	}
	targetURL, token, contextID, pageToken := args[0], "", "", ""
	pageSize, jsonOut := 0, false
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--token", "--context", "--page-token", "--page-size":
			if i+1 >= len(args) {
				fmt.Fprintf(os.Stderr, "%s 缺少值\n", args[i])
				return 2
			}
			val := args[i+1]
			switch args[i] {
			case "--token":
				token = val
			case "--context":
				contextID = val
			case "--page-token":
				pageToken = val
			case "--page-size":
				n, err := strconv.Atoi(val)
				if err != nil || n <= 0 {
					fmt.Fprintln(os.Stderr, "--page-size 必须是正整数")
					return 2
				}
				pageSize = n
			}
			i++
		case "--json":
			jsonOut = true
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", args[i])
			return 2
		}
	}
	authHeader, err := cliBearer(token)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	res, err := ListA2ATasks(targetURL, authHeader, contextID, pageSize, pageToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ A2A 任务列表查询失败: %v\n", err)
		return 1
	}
	if jsonOut {
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
	} else {
		fmt.Print(res.FormatReport())
	}
	return 0
}

// runCLITool 实现 --cli tool <mcp_url> <tool> [--args JSON] [--token T]。
func runCLITool(args []string) int {
	if len(args) < 2 || strings.TrimSpace(args[0]) == "" || strings.TrimSpace(args[1]) == "" {
		fmt.Fprintln(os.Stderr, "用法: --cli tool <mcp_url> <tool> [--args JSON] [--token T]")
		return 2
	}
	targetURL, toolName, token, argsJSON := args[0], args[1], "", "{}"
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--args":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--args 缺少 JSON 值")
				return 2
			}
			argsJSON = args[i+1]
			i++
		case "--token":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--token 缺少值")
				return 2
			}
			token = args[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", args[i])
			return 2
		}
	}
	authHeader, err := cliBearer(token)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	callArgs := map[string]interface{}{}
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &callArgs); err != nil {
			fmt.Fprintf(os.Stderr, "--args 不是合法 JSON 对象: %v\n", err)
			return 2
		}
		if callArgs == nil {
			callArgs = map[string]interface{}{}
		}
	}
	text, err := CallTool(targetURL, authHeader, toolName, callArgs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ 工具调用失败: %v\n", err)
		return 1
	}
	fmt.Printf("✅ 工具 %s 调用成功:\n%s\n", toolName, text)
	return 0
}

// runCLIHistory 实现 --cli history [--limit N] [--json] [--kind K] [--failed] [--search TEXT] [--clear]。
func runCLIHistory(args []string) int {
	limit, jsonOut, failedOnly, clear := 20, false, false, false
	kind, search, profile := "", "", ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--limit":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--limit 缺少值")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 || n > 100000 {
				fmt.Fprintln(os.Stderr, "--limit 必须是 1-100000 的整数")
				return 2
			}
			limit = n
			i++
		case "--json":
			jsonOut = true
		case "--failed":
			failedOnly = true
		case "--clear":
			clear = true
		case "--kind":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--kind 缺少值")
				return 2
			}
			kind = strings.ToUpper(strings.TrimSpace(args[i+1]))
			i++
		case "--search":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--search 缺少值")
				return 2
			}
			search = strings.ToLower(strings.TrimSpace(args[i+1]))
			i++
		case "--profile":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "--profile 缺少值")
				return 2
			}
			profile = strings.TrimSpace(args[i+1])
			i++
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", args[i])
			return 2
		}
	}
	if clear {
		if err := os.Remove(HistoryPath()); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "清空历史失败: %v\n", err)
			return 1
		}
		fmt.Println("测试历史已清空")
		return 0
	}
	rows := ReadHistory(100000)
	if failedOnly || kind != "" || search != "" || profile != "" {
		filtered := make([]HistoryRow, 0, len(rows))
		for _, r := range rows {
			if failedOnly && r.Connected {
				continue
			}
			if kind != "" && strings.ToUpper(r.Kind) != kind {
				continue
			}
			if profile != "" && r.Profile != profile {
				continue
			}
			if search != "" && !strings.Contains(strings.ToLower(r.Name+" "+r.URL+" "+r.Profile), search) {
				continue
			}
			filtered = append(filtered, r)
		}
		rows = filtered
	}
	if len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	if rows == nil {
		rows = []HistoryRow{}
	}
	if jsonOut {
		data, _ := json.MarshalIndent(rows, "", "  ")
		fmt.Println(string(data))
		return 0
	}
	if len(rows) == 0 {
		fmt.Println("暂无历史记录")
		return 0
	}
	fmt.Printf("%-19s  %-8s  %-6s  %-4s  %-8s  %s\n", "时间", "环境", "类型", "结果", "耗时", "名称 / URL")
	for _, r := range rows {
		result := "❌ 失败"
		if r.Verdict != "" {
			result = VerdictIcon(r.Verdict) + " " + VerdictLabel(r.Verdict)
			if r.Assertions > 0 {
				result += fmt.Sprintf("(%d条)", r.Assertions)
			}
		} else if r.Connected {
			result = "✅ 成功"
		}
		fmt.Printf("%-19s  %-8s  %-6s  %-4s  %-8s  %s — %s\n", r.Time, orDash(r.Profile), r.Kind, result, fmt.Sprintf("%d ms", r.LatencyMs), r.Name, r.URL)
	}
	return 0
}

// runCLIOpenAIFlags 在旧三参数基础上支持 [--stream] [--prompt TEXT]。
func runCLIOpenAIFlags(baseURL, model, apiKey string, flags []string) int {
	stream := false
	prompt := "请用一句简短的话问候用户。"
	for i := 0; i < len(flags); i++ {
		switch flags[i] {
		case "--stream":
			stream = true
		case "--prompt":
			if i+1 >= len(flags) {
				fmt.Fprintln(os.Stderr, "--prompt 缺少值")
				return 2
			}
			prompt = flags[i+1]
			i++
		default:
			fmt.Fprintf(os.Stderr, "未知参数: %s\n", flags[i])
			return 2
		}
	}
	cfg := OpenAIConfig{Name: "cli", BaseURL: baseURL, Model: model, APIKey: apiKey, Temperature: 0.7}
	messages := []ChatMessage{{Role: "user", Content: prompt}}
	if stream {
		fmt.Print("回复: ")
		res, err := ChatCompletionStream(context.Background(), cfg, messages, func(contentDelta, reasoningDelta string) {
			if contentDelta != "" {
				fmt.Print(contentDelta)
			}
		})
		fmt.Println()
		if err != nil {
			fmt.Fprintf(os.Stderr, "❌ 大模型流式调用失败: %v\n", err)
			return 1
		}
		fmt.Printf("✅ 大模型流式调用成功\n模型: %s\nfinish_reason: %s\n耗时: %d ms\ntokens: prompt=%d / completion=%d / reasoning=%d / total=%d\n",
			res.Model, res.FinishReason, res.LatencyMs, res.PromptTokens, res.CompletionTokens, res.ReasoningTokens, res.TotalTokens)
		return 0
	}
	res, err := ChatCompletion(cfg, messages)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ 大模型调用失败: %v\n", err)
		return 1
	}
	fmt.Printf("✅ 大模型调用成功\n模型: %s\nfinish_reason: %s\n耗时: %d ms\ntokens: prompt=%d / completion=%d / reasoning=%d / total=%d\n回复: %s\n",
		res.Model, res.FinishReason, res.LatencyMs, res.PromptTokens, res.CompletionTokens, res.ReasoningTokens, res.TotalTokens, res.Content)
	return 0
}
