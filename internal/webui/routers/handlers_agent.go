package webuiapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"

	"MaiGo/internal/agent"
	chatsession "MaiGo/internal/chat/session"
)

// AgentControlService 外接 ACP Agent 的可注入控制面，便于 main 接线与测试替身
type AgentControlService interface {
	Status() agent.Status
	Snapshot(chatID *string) map[string]any
	Control(ctx context.Context, operation string) (agent.Status, error)
	Enqueue(text string, images []string, kind string, replyTo string) (agent.HistoryRecord, error)
	EnqueueScoped(text string, images []string, kind, replyTo, scopeKey string) (agent.HistoryRecord, error)
	CancelTask(taskID, scopeKey, callerChatID string) (map[string]any, error)
	ResetSession(scopeKey, callerChatID string) (map[string]any, error)
	RespondPermission(requestID, decision, optionID string) (map[string]any, error)
	SetSessionMode(scopeKey, modeID string) (map[string]any, error)
	SetSessionConfig(scopeKey, configID string, value any) (map[string]any, error)
	ResolveChatName(chatID string) string
	Agent() *agent.Agent
}

// pythonAgentStatus 对齐 Python agent.service.status() 的字段与空值语义
func pythonAgentStatus(status agent.Status) map[string]any {
	var sessionID any
	if status.ExternalSessionID != "" {
		sessionID = status.ExternalSessionID
	}
	return map[string]any{
		"enabled":             status.Enabled,
		"name":                status.Name,
		"agent_id":            status.AgentID,
		"backend":             "acp",
		"external_session_id": sessionID,
		"paused":              status.Paused,
		"error":               status.Error,
		"agent_state":         status.AgentState,
	}
}

// disabledAgentStatus 对齐 Agent 未启动时 AgentService.status() 的形状
func disabledAgentStatus() map[string]any {
	return map[string]any{
		"enabled": false, "name": "麦麦的 Agent", "agent_id": "__maibot_agent__", "backend": "acp",
		"external_session_id": nil, "paused": false, "error": "", "agent_state": "stopped",
		"session_scope": "per_chat", "permission_policy": "full_access", "max_concurrent_turns": 1,
		"acp_turn_timeout": 600, "acp_approval_timeout": 1800, "active_turns_count": 0,
		"total_queued_count": 0, "legacy_shared_session_present": false,
		"active_tasks": []map[string]any{}, "queued_tasks": []map[string]any{},
		"recent_tasks": []map[string]any{}, "sessions": []map[string]any{}, "pending_permissions": []map[string]any{},
	}
}

func (d Deps) handleAgentStatus(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusOK, disabledAgentStatus())
		return
	}
	writeJSON(w, http.StatusOK, d.ACPAgent.Snapshot(nil))
}

func (d Deps) handleAgentControl(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	var request struct {
		Operation string `json:"operation"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "operation 只接受 pause/resume")
		return
	}
	operation := strings.TrimSpace(request.Operation)
	if operation != "pause" && operation != "resume" {
		writeValidationError(w, "operation 只接受 pause/resume")
		return
	}
	status, err := d.ACPAgent.Control(r.Context(), operation)
	if err != nil {
		if errors.Is(err, agent.ErrDisabled) {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = status
	writeJSON(w, http.StatusOK, d.ACPAgent.Snapshot(nil))
}

// agentHistoryEvents 把历史记录转换为前端事件索引，对齐 Python history.events
func agentHistoryEvents(records []agent.HistoryRecord, after int) []map[string]any {
	if after < 0 {
		after = 0
	}
	if after > len(records) {
		after = len(records)
	}
	events := make([]map[string]any, 0, len(records)-after)
	for index, record := range records[after:] {
		event := map[string]any{
			"index": after + index,
			"id":    record.ID,
			"time":  record.Time,
			"kind":  record.Kind,
			"items": record.Items,
		}
		if record.ScopeKey != "" {
			event["scope_key"] = record.ScopeKey
		}
		if record.ChatID != "" {
			event["chat_id"] = record.ChatID
		}
		if record.ReplyTo != "" {
			event["reply_to"] = record.ReplyTo
		}
		events = append(events, event)
	}
	return events
}

// decorateAgentEventChatNames 对齐 agent.py._decorate_event_chat_names
func decorateAgentEventChatNames(service AgentControlService, events []map[string]any) {
	for _, event := range events {
		chatID := stringValueAny(event["chat_id"])
		if chatID == "" {
			chatID = stringValueAny(event["reply_to"])
		}
		scopeKey := stringValueAny(event["scope_key"])
		lookupID := chatID
		if lookupID == "" && scopeKey != "" && scopeKey != agent.SharedScopeKey && scopeKey != agent.DirectScopeKey {
			lookupID = scopeKey
		}
		if lookupID == "" {
			continue
		}
		if name := service.ResolveChatName(lookupID); name != "" {
			event["chat_name"] = name
		}
	}
}

func stringValueAny(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func (d Deps) handleAgentEvents(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	after := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeValidationError(w, "after 不能为负数")
			return
		}
		after = parsed
	}
	clientGeneration := strings.TrimSpace(r.URL.Query().Get("generation"))
	if d.ACPAgent == nil {
		snapshot := disabledAgentStatus()
		snapshot["events"] = []map[string]any{}
		snapshot["queued"] = []map[string]any{}
		snapshot["state"] = "disabled"
		snapshot["pending"] = false
		snapshot["history_generation"] = ""
		snapshot["history_base_index"] = 0
		snapshot["history_next_index"] = 0
		snapshot["history_reset"] = false
		writeJSON(w, http.StatusOK, snapshot)
		return
	}
	agentInstance := d.ACPAgent.Agent()
	status := d.ACPAgent.Status()
	if agentInstance == nil {
		snapshot := d.ACPAgent.Snapshot(nil)
		snapshot["events"] = []map[string]any{}
		snapshot["queued"] = []map[string]any{}
		snapshot["state"] = "disabled"
		snapshot["error"] = status.Error
		snapshot["pending"] = false
		snapshot["history_generation"] = ""
		snapshot["history_base_index"] = 0
		snapshot["history_next_index"] = 0
		snapshot["history_reset"] = false
		writeJSON(w, http.StatusOK, snapshot)
		return
	}
	// 先拍队列再拍历史，避免出队并发窗口漏事件
	inboxRecords := agentInstance.InboxSnapshot()
	events, generation, baseIndex, nextIndex, historyReset, err := agentInstance.History().SnapshotEvents(after, clientGeneration)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "读取 Agent 历史失败: "+err.Error())
		return
	}
	snapshot := d.ACPAgent.Snapshot(nil)
	state := agentInstance.State()
	if status.Paused {
		state = "paused"
	}
	queued := make([]map[string]any, 0, len(inboxRecords))
	for _, record := range inboxRecords {
		resolvedScope := agentInstance.ResolveRecordScope(record)
		chatID := strings.TrimSpace(record.ChatID)
		if chatID == "" {
			chatID = strings.TrimSpace(record.ReplyTo)
		}
		item := map[string]any{
			"index": -1, "id": record.ID, "time": record.Time, "kind": record.Kind,
			"reply_to": record.ReplyTo, "chat_id": chatID, "scope_key": resolvedScope, "items": record.Items,
		}
		lookupID := chatID
		if lookupID == "" && resolvedScope != "" && resolvedScope != agent.SharedScopeKey && resolvedScope != agent.DirectScopeKey {
			lookupID = resolvedScope
		}
		if lookupID != "" {
			if name := d.ACPAgent.ResolveChatName(lookupID); name != "" {
				item["chat_name"] = name
			}
		}
		queued = append(queued, item)
	}
	decorateAgentEventChatNames(d.ACPAgent, events)
	snapshot["events"] = events
	snapshot["queued"] = queued
	snapshot["state"] = state
	snapshot["error"] = status.Error
	snapshot["pending"] = agentInstance.HasPending()
	snapshot["history_generation"] = generation
	snapshot["history_base_index"] = baseIndex
	snapshot["history_next_index"] = nextIndex
	snapshot["history_reset"] = historyReset
	writeJSON(w, http.StatusOK, snapshot)
}

func (d Deps) handleAgentMessage(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	var request struct {
		Text        string `json:"text"`
		ScopeKey    string `json:"scope_key"`
		ReplyToChat bool   `json:"reply_to_chat"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "消息不能为空")
		return
	}
	text := strings.TrimSpace(request.Text)
	if text == "" {
		writeValidationError(w, "消息不能为空")
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动"})
		return
	}
	scopeKey := strings.TrimSpace(request.ScopeKey)
	targetScope := ""
	replyTo := ""
	chatName := ""
	if scopeKey != "" && scopeKey != agent.SharedScopeKey && scopeKey != agent.DirectScopeKey {
		if !d.agentChatSessionExists(r.Context(), scopeKey) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "目标聊天流不存在或尚未加载。"})
			return
		}
		targetScope = scopeKey
		chatName = d.ACPAgent.ResolveChatName(targetScope)
		if request.ReplyToChat {
			replyTo = scopeKey
		}
	}
	if replyTo != "" {
		targetLabel := chatName
		if targetLabel == "" {
			targetLabel = replyTo
		}
		text = fmt.Sprintf("[传话 WebUI，目标聊天 %s，回复目标 %s]\n%s\n操作者在 WebUI 开启了回传：请通过 agent_talk 向目标 %s 回复结果。",
			targetLabel, replyTo, text, replyTo)
	}
	record, err := d.ACPAgent.EnqueueScoped(text, nil, "user", replyTo, targetScope)
	if err != nil {
		if errors.Is(err, agent.ErrDisabled) {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动"})
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resolvedScope := record.ScopeKey
	if resolvedScope == "" {
		resolvedScope = targetScope
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":            record.ID,
		"backend":       "acp",
		"scope_key":     resolvedScope,
		"chat_id":       replyTo,
		"chat_name":     chatName,
		"reply_to_chat": replyTo != "",
	})
}

// agentChatSessionExists 对齐 chat_manager.sessions 的存在性校验
func (d Deps) agentChatSessionExists(ctx context.Context, sessionID string) bool {
	if d.Memory == nil {
		return false
	}
	record, err := chatsession.NewManager(d.Memory.GetDB()).GetExistingBySessionID(ctx, sessionID)
	return err == nil && record != nil
}

func writeAgentOperationError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, agent.ErrDisabled) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	if errors.Is(err, agent.ErrPermissionDenied) {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": trimWrappedAgentError(err.Error())})
		return
	}
	if errors.Is(err, agent.ErrInvalidOperation) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": trimWrappedAgentError(err.Error())})
		return
	}
	var writeTimeout *agent.WriteTimeoutError
	if errors.As(err, &writeTimeout) {
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"detail": err.Error()})
		return
	}
	message := err.Error()
	switch {
	case strings.Contains(message, "超时"):
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"detail": message})
	case strings.Contains(message, "不存在"), strings.Contains(message, "尚未"), strings.Contains(message, "不能"),
		strings.Contains(message, "只能"), strings.Contains(message, "找不到"), strings.Contains(message, "不是"):
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": message})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]any{"detail": message})
	}
}

func trimWrappedAgentError(message string) string {
	for _, prefix := range []string{
		agent.ErrPermissionDenied.Error() + ": ",
		agent.ErrInvalidOperation.Error() + ": ",
	} {
		if strings.HasPrefix(message, prefix) {
			return strings.TrimPrefix(message, prefix)
		}
	}
	return message
}

func (d Deps) handleAgentCancel(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	var request struct {
		TaskID   string `json:"task_id"`
		ScopeKey string `json:"scope_key"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "请求体必须是 JSON 对象")
		return
	}
	result, err := d.ACPAgent.CancelTask(strings.TrimSpace(request.TaskID), strings.TrimSpace(request.ScopeKey), "")
	if err != nil {
		writeAgentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (d Deps) handleAgentSessionReset(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	var request struct {
		ScopeKey string `json:"scope_key"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "请求体必须是 JSON 对象")
		return
	}
	result, err := d.ACPAgent.ResetSession(strings.TrimSpace(request.ScopeKey), "")
	if err != nil {
		writeAgentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (d Deps) handleAgentPermissionRespond(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	var request struct {
		RequestID string `json:"request_id"`
		Decision  string `json:"decision"`
		OptionID  string `json:"option_id"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "请求体必须是 JSON 对象")
		return
	}
	requestID := strings.TrimSpace(request.RequestID)
	if requestID == "" {
		writeValidationError(w, "request_id 不能为空")
		return
	}
	decision := strings.TrimSpace(request.Decision)
	switch decision {
	case "allow_once", "allow_always", "reject_once", "reject_always":
	default:
		writeValidationError(w, "decision 必须是 allow_once/allow_always/reject_once/reject_always")
		return
	}
	result, err := d.ACPAgent.RespondPermission(requestID, decision, request.OptionID)
	if err != nil {
		writeAgentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (d Deps) handleAgentSessionMode(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	var request struct {
		ScopeKey string `json:"scope_key"`
		ModeID   string `json:"mode_id"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "请求体必须是 JSON 对象")
		return
	}
	if strings.TrimSpace(request.ModeID) == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": "mode_id 不能为空"})
		return
	}
	result, err := d.ACPAgent.SetSessionMode(strings.TrimSpace(request.ScopeKey), strings.TrimSpace(request.ModeID))
	if err != nil {
		writeAgentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (d Deps) handleAgentSessionConfig(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.ACPAgent == nil {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "Agent 未启动，请先启用 agent.enabled。"})
		return
	}
	var request struct {
		ScopeKey string `json:"scope_key"`
		ConfigID string `json:"config_id"`
		Value    any    `json:"value"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "请求体必须是 JSON 对象")
		return
	}
	configID := strings.TrimSpace(request.ConfigID)
	if configID == "" {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": "config_id 不能为空"})
		return
	}
	switch request.Value.(type) {
	case string, bool:
	default:
		writeValidationError(w, "value 必须是字符串或布尔值")
		return
	}
	result, err := d.ACPAgent.SetSessionConfig(strings.TrimSpace(request.ScopeKey), configID, request.Value)
	if err != nil {
		writeAgentOperationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
