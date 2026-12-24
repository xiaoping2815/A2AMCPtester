package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// 大模型 → A2A 对话持久化：每个会话一个 JSON 文件，存放在配置目录的 reports/conversations/ 下。
// 只保存脱敏后的模型/Agent 标签、回答与状态，不保存 API Key、Bearer Token 或 OAuth 凭据。

const maxConversationTitleRunes = 40

// 会话持久化与多轮上下文的大小上限，避免超大 A2A 回复/推理内容撑爆 JSON 与模型上下文。
const (
	maxConversationLLMContentRunes  = 16000
	maxConversationReasoningRunes   = 8000
	maxConversationA2AResponseRunes = 16000
	maxConversationLogEntries       = 50
	maxConversationLogRunes         = 500
	maxHistoryLLMContentRunes       = 8000
	maxHistoryA2AReplyRunes         = 4000
)

// clipRunes 按 Unicode 字符截断并保留原始换行，超限时追加省略号。
func clipRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

var conversationMu sync.Mutex

type ConversationTurn struct {
	ID             string           `json:"id"`
	Time           string           `json:"time"`
	Prompt         string           `json:"prompt"`
	ModelID        string           `json:"model_id"`
	AgentID        string           `json:"agent_id"`
	ModelLabel     string           `json:"model_label"`
	AgentLabel     string           `json:"agent_label"`
	Success        bool             `json:"success"`
	Canceled       bool             `json:"canceled,omitempty"`
	Error          string           `json:"error,omitempty"`
	Stage          string           `json:"stage"`
	LLM            OpenAIChatResult `json:"llm"`
	A2A            A2AMessageResult `json:"a2a"`
	TotalLatencyMs uint64           `json:"total_latency_ms"`
}

type Conversation struct {
	ID         string             `json:"id"`
	Title      string             `json:"title"`
	ModelID    string             `json:"model_id"`
	AgentID    string             `json:"agent_id"`
	ModelLabel string             `json:"model_label"`
	AgentLabel string             `json:"agent_label"`
	CreatedAt  string             `json:"created_at"`
	UpdatedAt  string             `json:"updated_at"`
	Turns      []ConversationTurn `json:"turns"`
}

type ConversationSummary struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	ModelID     string `json:"model_id"`
	AgentID     string `json:"agent_id"`
	ModelLabel  string `json:"model_label"`
	AgentLabel  string `json:"agent_label"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	TurnCount   int    `json:"turn_count"`
	SuccessTurn int    `json:"success_turn"`
	LastSuccess bool   `json:"last_success"`
}

func conversationsDir() string {
	return filepath.Join(ReportDir(), "conversations")
}

func validConversationID(id string) bool {
	if len(id) == 0 || len(id) > 100 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func conversationPath(id string) (string, error) {
	if !validConversationID(id) {
		return "", fmt.Errorf("会话 ID 非法")
	}
	return filepath.Join(conversationsDir(), id+".json"), nil
}

func loadConversationLocked(id string) (*Conversation, error) {
	path, err := conversationPath(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("会话不存在或已被删除")
		}
		return nil, err
	}
	var c Conversation
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("会话记录损坏: %v", err)
	}
	if c.ID != id {
		return nil, fmt.Errorf("会话记录 ID 不一致")
	}
	if c.Turns == nil {
		c.Turns = []ConversationTurn{}
	}
	return &c, nil
}

func writeConversationLocked(c *Conversation) error {
	path, err := conversationPath(c.ID)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建会话目录失败: %w", err)
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".conversation-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func listConversationStore() ([]ConversationSummary, error) {
	conversationMu.Lock()
	defer conversationMu.Unlock()
	entries, err := os.ReadDir(conversationsDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ConversationSummary{}, nil
		}
		return nil, err
	}
	out := make([]ConversationSummary, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		c, err := loadConversationLocked(id)
		if err != nil {
			continue // 跳过损坏/无关文件，不让单个坏会话拖垮整个列表
		}
		s := ConversationSummary{
			ID: c.ID, Title: c.Title, ModelID: c.ModelID, AgentID: c.AgentID,
			ModelLabel: c.ModelLabel, AgentLabel: c.AgentLabel,
			CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, TurnCount: len(c.Turns),
		}
		for _, t := range c.Turns {
			if t.Success {
				s.SuccessTurn++
			}
		}
		if len(c.Turns) > 0 {
			s.LastSuccess = c.Turns[len(c.Turns)-1].Success
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func getConversationStore(id string) (*Conversation, error) {
	conversationMu.Lock()
	defer conversationMu.Unlock()
	return loadConversationLocked(id)
}

func deleteConversationStore(id string) error {
	conversationMu.Lock()
	defer conversationMu.Unlock()
	path, err := conversationPath(id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("会话不存在或已被删除")
		}
		return err
	}
	return nil
}

func renameConversationStore(id, title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", fmt.Errorf("会话标题不能为空")
	}
	if rs := []rune(title); len(rs) > 80 {
		title = string(rs[:80]) + "…"
	}
	conversationMu.Lock()
	defer conversationMu.Unlock()
	c, err := loadConversationLocked(id)
	if err != nil {
		return "", err
	}
	c.Title = title
	c.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := writeConversationLocked(c); err != nil {
		return "", err
	}
	return title, nil
}

// appendConversationTurn 为新会话生成 ID/标题，或把本轮追加到已有会话；绑定到同一模型与 Agent。
func appendConversationTurn(conversationID, modelID, agentID, modelLabel, agentLabel, prompt string, res ChatAndSendResult) (*Conversation, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	conversationMu.Lock()
	defer conversationMu.Unlock()
	var c *Conversation
	if strings.TrimSpace(conversationID) == "" {
		conversationID = NewID("conv")
		c = &Conversation{
			ID: conversationID, ModelID: modelID, AgentID: agentID,
			ModelLabel: modelLabel, AgentLabel: agentLabel,
			CreatedAt: now, UpdatedAt: now, Turns: []ConversationTurn{},
		}
	} else {
		var err error
		c, err = loadConversationLocked(conversationID)
		if err != nil {
			return nil, err
		}
		if c.ModelID != modelID || c.AgentID != agentID {
			return nil, fmt.Errorf("该会话已绑定其它模型或 A2A Agent，请在页面新建对话后重试")
		}
	}
	turn := ConversationTurn{
		ID: NewID("turn"), Time: now, Prompt: prompt,
		ModelID: modelID, AgentID: agentID, ModelLabel: modelLabel, AgentLabel: agentLabel,
		Success: res.Success, Canceled: res.Canceled, Error: res.Error, Stage: res.Stage,
		LLM: res.LLM, A2A: res.A2A, TotalLatencyMs: res.TotalLatencyMs,
	}
	turn.LLM.Content = clipRunes(turn.LLM.Content, maxConversationLLMContentRunes)
	turn.LLM.ReasoningContent = clipRunes(turn.LLM.ReasoningContent, maxConversationReasoningRunes)
	turn.A2A.Response = clipRunes(turn.A2A.Response, maxConversationA2AResponseRunes)
	if len(turn.A2A.Log) > maxConversationLogEntries {
		turn.A2A.Log = append([]string(nil), turn.A2A.Log[:maxConversationLogEntries]...)
	}
	for i := range turn.A2A.Log {
		turn.A2A.Log[i] = clipRunes(turn.A2A.Log[i], maxConversationLogRunes)
	}
	c.Turns = append(c.Turns, turn)
	if len(c.Turns) == 1 {
		c.Title = strings.TrimSpace(truncate(strings.TrimSpace(prompt), maxConversationTitleRunes))
		if c.Title == "" {
			c.Title = "新对话"
		}
	}
	c.UpdatedAt = now
	if err := writeConversationLocked(c); err != nil {
		return nil, err
	}
	// 返回独立副本，调用方不会与存储共享可变切片。
	copied := *c
	copied.Turns = append([]ConversationTurn(nil), c.Turns...)
	return &copied, nil
}

// conversationHistory 把已成功的轮次还原为多轮上下文；除了用户输入与大模型上轮输出，
// 还把 A2A Agent 的真实回复一并提供给模型，形成“用户 ↔ 大模型 ↔ A2A Agent”的双向上下文。
func conversationHistory(c *Conversation) []ChatMessage {
	if c == nil || len(c.Turns) == 0 {
		return nil
	}
	maxTurns := maxOpenAIHistoryTurn / 2
	if maxTurns < 1 {
		maxTurns = 1
	}
	// 先过滤失败/取消/空轮次，再取最近 maxTurns 个成功轮次；避免最近失败把更早的成功上下文挤掉。
	valid := make([]ConversationTurn, 0, len(c.Turns))
	for _, t := range c.Turns {
		if !t.Success || strings.TrimSpace(t.Prompt) == "" || strings.TrimSpace(t.LLM.Content) == "" {
			continue
		}
		valid = append(valid, t)
	}
	if len(valid) > maxTurns {
		valid = valid[len(valid)-maxTurns:]
	}
	history := make([]ChatMessage, 0, len(valid)*2)
	for _, t := range valid {
		history = append(history, ChatMessage{Role: "user", Content: t.Prompt})
		assistant := "【你上一轮发给 A2A Agent 的消息】\n" + clipRunes(strings.TrimSpace(t.LLM.Content), maxHistoryLLMContentRunes)
		if reply := strings.TrimSpace(t.A2A.Response); reply != "" {
			assistant += "\n\n【A2A Agent 的回复】\n" + clipRunes(reply, maxHistoryA2AReplyRunes)
		}
		history = append(history, ChatMessage{Role: "assistant", Content: assistant})
	}
	return history
}

// ─── Wails 绑定 ──────────────────────────────────────────────────────────

func (a *App) ListConversations() []ConversationSummary {
	list, err := listConversationStore()
	if err != nil {
		return []ConversationSummary{}
	}
	return list
}

func (a *App) GetConversation(id string) *Conversation {
	c, err := getConversationStore(id)
	if err != nil {
		return nil
	}
	return c
}

func (a *App) DeleteConversation(id string) string {
	if err := deleteConversationStore(id); err != nil {
		return err.Error()
	}
	return ""
}

func (a *App) RenameConversation(id, title string) string {
	if _, err := renameConversationStore(id, title); err != nil {
		return err.Error()
	}
	return ""
}
