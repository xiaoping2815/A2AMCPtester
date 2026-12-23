package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// A2A 任务管理：tasks/get、tasks/cancel、tasks/list。
// 复用与 TestA2A/SendA2AMessage 相同的 Agent Card 发现、同源凭据保护与响应大小限制。

type A2ATaskResult struct {
	AgentName string                 `json:"agent_name"`
	Endpoint  string                 `json:"endpoint"`
	Task      map[string]interface{} `json:"task"`
}

type A2ATaskListResult struct {
	AgentName     string                   `json:"agent_name"`
	Endpoint      string                   `json:"endpoint"`
	Tasks         []map[string]interface{} `json:"tasks"`
	NextPageToken string                   `json:"next_page_token,omitempty"`
}

func discoverA2ARPC(baseURL, authHeader string, timeout time.Duration) (client *http.Client, endpoint, rpcAuth, agentName string, logs []string, err error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, "", "", "", nil, fmt.Errorf("A2A Agent URL 为空")
	}
	client = newA2AClient(timeout)
	var card map[string]interface{}
	for _, p := range CARD_PATHS {
		cardURL := base + p
		req, reqErr := http.NewRequest(http.MethodGet, cardURL, nil)
		if reqErr != nil {
			logs = append(logs, fmt.Sprintf("  %s 地址无效: %v", p, reqErr))
			continue
		}
		req.Header.Set("Accept", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			logs = append(logs, fmt.Sprintf("  %s 连接失败: %v", p, doErr))
			continue
		}
		body, readErr := readLimitedBody(resp.Body, maxA2ACardBytes)
		resp.Body.Close()
		if readErr != nil {
			logs = append(logs, fmt.Sprintf("  %s 读取失败: %v", p, readErr))
			continue
		}
		if resp.StatusCode != http.StatusOK {
			logs = append(logs, fmt.Sprintf("  %s HTTP %d", p, resp.StatusCode))
			continue
		}
		var candidate map[string]interface{}
		if json.Unmarshal(body, &candidate) != nil {
			logs = append(logs, fmt.Sprintf("  %s 不是合法 JSON 对象", p))
			continue
		}
		if vErr := validateAgentCard(candidate); vErr != nil {
			logs = append(logs, fmt.Sprintf("  %s 无效: %v", p, vErr))
			continue
		}
		card = candidate
		logs = append(logs, fmt.Sprintf("  ✅ %s 解析成功", cardURL))
		break
	}
	if card == nil {
		return nil, "", "", "", logs, fmt.Errorf("无法获取有效的 Agent Card")
	}
	agentName = strOr(card["name"], "未知")
	endpoint = strings.TrimSpace(strOr(card["url"], base))
	if endpoint == "" {
		endpoint = base
	}
	endpoint = strings.TrimRight(endpoint, "/")
	if transport := strings.TrimSpace(strOr(card["preferredTransport"], "")); transport != "" && !strings.EqualFold(transport, "JSONRPC") {
		return nil, "", "", "", logs, fmt.Errorf("Agent preferredTransport=%s，当前仅支持 JSONRPC", transport)
	}
	if authHeader != "" && sameOriginStrings(base, endpoint) {
		rpcAuth = authHeader
	} else if authHeader != "" {
		logs = append(logs, "  ⚠️ JSON-RPC 端点与配置地址跨源或降级，不发送 Authorization")
	}
	return client, endpoint, rpcAuth, agentName, logs, nil
}

func a2aRawRPC(ctx context.Context, client *http.Client, endpoint, authHeader, method string, params map[string]interface{}) (map[string]interface{}, error) {
	body, err := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, fmt.Errorf("编码请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := readLimitedBody(resp.Body, maxA2AResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(respBody), 200))
	}
	return parseA2AResponse(respBody, 1)
}

func a2aTaskCall(baseURL, authHeader, method string, params map[string]interface{}) (map[string]interface{}, string, string, error) {
	client, endpoint, rpcAuth, agentName, _, err := discoverA2ARPC(baseURL, authHeader, 30*time.Second)
	if err != nil {
		return nil, agentName, endpoint, err
	}
	result, err := a2aRawRPC(context.Background(), client, endpoint, rpcAuth, method, params)
	if err != nil {
		return nil, agentName, endpoint, err
	}
	return result, agentName, endpoint, nil
}

// GetA2ATask 调用 A2A tasks/get 查询任务状态、回复文本与 artifacts。
func GetA2ATask(baseURL, authHeader, taskID string) (A2ATaskResult, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return A2ATaskResult{}, fmt.Errorf("task_id 不能为空")
	}
	task, agent, endpoint, err := a2aTaskCall(baseURL, authHeader, "tasks/get", map[string]interface{}{"id": taskID, "historyLength": 20})
	return A2ATaskResult{AgentName: agent, Endpoint: endpoint, Task: task}, err
}

// CancelA2ATask 调用 A2A tasks/cancel 请求取消任务。
func CancelA2ATask(baseURL, authHeader, taskID string) (A2ATaskResult, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return A2ATaskResult{}, fmt.Errorf("task_id 不能为空")
	}
	task, agent, endpoint, err := a2aTaskCall(baseURL, authHeader, "tasks/cancel", map[string]interface{}{"id": taskID})
	return A2ATaskResult{AgentName: agent, Endpoint: endpoint, Task: task}, err
}

// ListA2ATasks 调用 A2A tasks/list，可按 contextId 过滤并分页。
func ListA2ATasks(baseURL, authHeader, contextID string, pageSize int, pageToken string) (A2ATaskListResult, error) {
	params := map[string]interface{}{}
	if strings.TrimSpace(contextID) != "" {
		params["contextId"] = strings.TrimSpace(contextID)
	}
	if pageSize > 0 {
		params["pageSize"] = pageSize
	}
	if strings.TrimSpace(pageToken) != "" {
		params["pageToken"] = strings.TrimSpace(pageToken)
	}
	result, agent, endpoint, err := a2aTaskCall(baseURL, authHeader, "tasks/list", params)
	out := A2ATaskListResult{AgentName: agent, Endpoint: endpoint, Tasks: []map[string]interface{}{}}
	if err != nil {
		return out, err
	}
	out.NextPageToken = strOr(result["nextPageToken"], "")
	rawTasks, ok := result["tasks"].([]interface{})
	if !ok {
		if _, has := result["tasks"]; has {
			return out, fmt.Errorf("tasks/list 返回的 tasks 不是数组")
		}
		// 某些实现无任务时省略 tasks 字段，视为空列表。
		return out, nil
	}
	for _, raw := range rawTasks {
		if m, ok := raw.(map[string]interface{}); ok {
			out.Tasks = append(out.Tasks, m)
		}
	}
	return out, nil
}

func taskField(task map[string]interface{}, key string) string {
	if v, ok := task[key].(string); ok {
		return v
	}
	return ""
}

func taskState(task map[string]interface{}) string {
	if st, ok := task["status"].(map[string]interface{}); ok {
		return strOr(st["state"], "")
	}
	return ""
}

func (r A2ATaskResult) FormatReport() string {
	var b strings.Builder
	b.WriteString("A2A 任务查询结果\n")
	b.WriteString(fmt.Sprintf("Agent: %s\n端点: %s\n", orDash(r.AgentName), orDash(r.Endpoint)))
	if r.Task == nil {
		b.WriteString("任务: (无数据)\n")
		return b.String()
	}
	id, state := extractA2AResultMeta(r.Task)
	if id == "" {
		id = taskField(r.Task, "id")
	}
	if state == "" {
		state = taskState(r.Task)
	}
	b.WriteString(fmt.Sprintf("Task ID: %s\nContext ID: %s\n状态: %s\n", orDash(id), orDash(taskField(r.Task, "contextId")), orDash(state)))
	if text := strings.TrimSpace(collectText(r.Task)); text != "" {
		b.WriteString("回复文本:\n" + truncate(text, 4000) + "\n")
	}
	return b.String()
}

func (r A2ATaskListResult) FormatReport() string {
	var b strings.Builder
	b.WriteString("A2A 任务列表\n")
	b.WriteString(fmt.Sprintf("Agent: %s\n端点: %s\n任务数: %d\n", orDash(r.AgentName), orDash(r.Endpoint), len(r.Tasks)))
	for i, t := range r.Tasks {
		id, state := extractA2AResultMeta(t)
		if id == "" {
			id = taskField(t, "id")
		}
		if state == "" {
			state = taskState(t)
		}
		text := strings.TrimSpace(collectText(t))
		line := fmt.Sprintf("%d. %s  state=%s", i+1, orDash(id), orDash(state))
		if text != "" {
			line += "  " + truncate(text, 120)
		}
		b.WriteString(line + "\n")
	}
	if r.NextPageToken != "" {
		b.WriteString("nextPageToken: " + r.NextPageToken + "\n")
	}
	return b.String()
}
