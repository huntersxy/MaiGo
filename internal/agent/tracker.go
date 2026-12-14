package agent

// 独立 Agent 的任务与会话追踪，对齐 MaiBot src/agent/tracker.py。

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	SharedScopeKey = "__shared__"
	DirectScopeKey = "__direct__"
	maxRecentTasks = 100

	summaryMaxChars     = 120
	thoughtLineMaxChars = 240
	maxConfigOptions    = 16
	maxOptionChoices    = 64
	maxOptionTextLen    = 256
	maxOptionDescLen    = 1024
	maxPermissionPaths  = 32
)

var (
	relayHeaderRe  = regexp.MustCompile(`^\[传话 [^\n\]]+\]\s*\n?`)
	planCheckboxRe = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s*\[([ xX~/-])\]\s*(.+?)\s*$`)
	planBulletRe   = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(.+?)\s*$`)
)

// TaskStatus 任务状态
type TaskStatus string

const (
	TaskQueued    TaskStatus = "queued"
	TaskRunning   TaskStatus = "running"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskCancelled TaskStatus = "cancelled"
	TaskTimedOut  TaskStatus = "timed_out"
)

// ScopeState 会话聚合状态（对齐 upstream ScopeActivityState: idle | thinking | tool）
type ScopeState string

const (
	ScopeIdle     ScopeState = "idle"
	ScopeThinking ScopeState = "thinking"
	ScopeTool     ScopeState = "tool"
)

// AgentTaskRecord 单条任务追踪
type AgentTaskRecord struct {
	TaskID            string
	ScopeKey          string
	ChatID            string
	Summary           string
	Status            TaskStatus
	CreatedAt         float64
	StartedAt         *float64
	FinishedAt        *float64
	ExternalSessionID string
	ActiveTool        string
	LastTool          string
	ToolCallsCount    int
	seenToolCallIDs   map[string]struct{}
	Error             string
}

// PendingPermissionRecord 一条待审批权限请求
type PendingPermissionRecord struct {
	RequestID       string
	ScopeKey        string
	ChatID          string
	SessionID       string
	ToolCallID      string
	ToolKind        string
	Title           string
	Detail          string
	ChangedPaths    []string
	PathsUnknown    bool
	WithinWorkspace *bool
	Options         []map[string]any
	CreatedAt       float64
}

// ScopeRuntimeState 单会话追踪
type ScopeRuntimeState struct {
	ScopeKey          string
	ChatID            string
	ExternalSessionID string
	State             ScopeState
	ActiveTaskIDs     []string
	StartedAt         *float64
	LastActivityAt    float64
	ActiveTool        string
	activeTools       map[string]string
	LastTool          string
	Plan              []map[string]any
	plansByID         map[string][]map[string]any
	planOrder         []string
	LastThought       string
	thoughtTail       string
	Usage             map[string]int
	Modes             map[string]any
	ConfigOptions     []map[string]any
	StopReason        string
	LastError         string
}

// AgentTaskTracker 任务、会话与权限追踪
type AgentTaskTracker struct {
	mu          sync.Mutex
	tasks       map[string]*AgentTaskRecord
	recentIDs   []string
	scopes      map[string]*ScopeRuntimeState
	permissions map[string]*PendingPermissionRecord
}

// NewAgentTaskTracker 创建追踪器
func NewAgentTaskTracker() *AgentTaskTracker {
	return &AgentTaskTracker{
		tasks:       map[string]*AgentTaskRecord{},
		scopes:      map[string]*ScopeRuntimeState{},
		permissions: map[string]*PendingPermissionRecord{},
	}
}

func nowSeconds() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func (t *AgentTaskTracker) ensureScopeLocked(scopeKey, chatID string) *ScopeRuntimeState {
	scope := t.scopes[scopeKey]
	if scope == nil {
		resolvedChat := chatID
		if resolvedChat == "" && scopeKey != SharedScopeKey && scopeKey != DirectScopeKey {
			resolvedChat = scopeKey
		}
		scope = &ScopeRuntimeState{
			ScopeKey:       scopeKey,
			ChatID:         resolvedChat,
			State:          ScopeIdle,
			LastActivityAt: nowSeconds(),
			activeTools:    map[string]string{},
			plansByID:      map[string][]map[string]any{},
		}
		t.scopes[scopeKey] = scope
	} else {
		if chatID != "" && scope.ChatID == "" {
			scope.ChatID = chatID
		}
		if scope.activeTools == nil {
			scope.activeTools = map[string]string{}
		}
		if scope.plansByID == nil {
			scope.plansByID = map[string][]map[string]any{}
		}
	}
	return scope
}

// RegisterQueued 登记排队任务
func (t *AgentTaskTracker) RegisterQueued(taskID, scopeKey, chatID, text string) {
	if t == nil || taskID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tasks[taskID] = &AgentTaskRecord{
		TaskID: taskID, ScopeKey: scopeKey, ChatID: chatID,
		Summary: summarizeRequestText(text), Status: TaskQueued, CreatedAt: nowSeconds(),
		seenToolCallIDs: map[string]struct{}{},
	}
	t.ensureScopeLocked(scopeKey, chatID)
}

// MarkRunning 标记批次开始
func (t *AgentTaskTracker) MarkRunning(scopeKey, chatID string, taskIDs []string, sessionID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := nowSeconds()
	scope := t.ensureScopeLocked(scopeKey, chatID)
	scope.State = ScopeThinking
	scope.ExternalSessionID = sessionID
	scope.ActiveTaskIDs = append([]string(nil), taskIDs...)
	scope.StartedAt = &now
	scope.LastActivityAt = now
	scope.ActiveTool = ""
	scope.activeTools = map[string]string{}
	scope.Plan = nil
	scope.plansByID = map[string][]map[string]any{}
	scope.planOrder = nil
	scope.LastThought = ""
	scope.thoughtTail = ""
	scope.Usage = nil
	scope.LastError = ""
	for _, taskID := range taskIDs {
		task := t.tasks[taskID]
		if task == nil {
			task = &AgentTaskRecord{
				TaskID: taskID, ScopeKey: scopeKey, ChatID: chatID,
				CreatedAt: now, seenToolCallIDs: map[string]struct{}{},
			}
			t.tasks[taskID] = task
		}
		task.Status = TaskRunning
		task.StartedAt = &now
		task.ExternalSessionID = sessionID
		task.ActiveTool = ""
	}
}

// MarkFinished 标记批次结束
func (t *AgentTaskTracker) MarkFinished(scopeKey string, taskIDs []string, status TaskStatus, stopReason, errText string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := nowSeconds()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.State = ScopeIdle
	scope.ActiveTaskIDs = nil
	scope.ActiveTool = ""
	scope.activeTools = map[string]string{}
	scope.LastThought = ""
	scope.thoughtTail = ""
	scope.StopReason = stopReason
	scope.LastError = errText
	scope.LastActivityAt = now
	for _, taskID := range taskIDs {
		task := t.tasks[taskID]
		if task == nil {
			continue
		}
		task.Status = status
		task.FinishedAt = &now
		task.ActiveTool = ""
		if errText != "" {
			task.Error = errText
		}
		t.pushRecentLocked(taskID)
	}
	t.pushRecentLocked("")
}

func (t *AgentTaskTracker) pushRecentLocked(taskID string) {
	if taskID != "" {
		already := false
		for _, existing := range t.recentIDs {
			if existing == taskID {
				already = true
				break
			}
		}
		if !already {
			t.recentIDs = append(t.recentIDs, taskID)
		}
	}
	for len(t.recentIDs) > maxRecentTasks {
		evicted := t.recentIDs[0]
		t.recentIDs = t.recentIDs[1:]
		if task := t.tasks[evicted]; task != nil && task.Status != TaskQueued && task.Status != TaskRunning {
			delete(t.tasks, evicted)
		}
	}
}

// MarkQueuedCancelled 标记排队任务已取消
func (t *AgentTaskTracker) MarkQueuedCancelled(taskID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if task := t.tasks[taskID]; task != nil {
		now := nowSeconds()
		task.Status = TaskCancelled
		task.FinishedAt = &now
		t.pushRecentLocked(taskID)
	}
}

// FindTask 查找任务
func (t *AgentTaskTracker) FindTask(taskID string) *AgentTaskRecord {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	task := t.tasks[taskID]
	if task == nil {
		return nil
	}
	copied := *task
	return &copied
}

// NoteActivity 更新会话活动
func (t *AgentTaskTracker) NoteActivity(scopeKey string, chatID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, chatID)
	scope.LastActivityAt = nowSeconds()
	if scope.State == ScopeIdle && len(scope.ActiveTaskIDs) > 0 {
		scope.State = ScopeThinking
	}
}

// NoteThought 累积思考文本并提取最新非空行（最多 240 字符）
func (t *AgentTaskTracker) NoteThought(scopeKey, thought string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.LastActivityAt = nowSeconds()
	if len(scope.activeTools) == 0 {
		scope.State = ScopeThinking
	}
	if thought == "" {
		return
	}
	tail := scope.thoughtTail + thought
	runes := []rune(tail)
	if len(runes) > 1024 {
		tail = string(runes[len(runes)-1024:])
	}
	scope.thoughtTail = tail
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			scope.LastThought = truncateRunes(line, thoughtLineMaxChars)
			break
		}
	}
}

// NoteToolUpdate 记录工具状态，支持并发工具与 callID 去重
func (t *AgentTaskTracker) NoteToolUpdate(scopeKey, title, status, callID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.LastActivityAt = nowSeconds()
	displayTitle := strings.TrimSpace(title)
	if displayTitle == "" {
		displayTitle = strings.TrimSpace(callID)
	}
	if displayTitle != "" {
		scope.LastTool = displayTitle
	}
	toolKey := strings.TrimSpace(callID)
	if toolKey == "" {
		toolKey = displayTitle
	}
	isActive := status == "pending" || status == "in_progress"
	if isActive {
		if toolKey != "" {
			scope.activeTools[toolKey] = displayTitle
		}
		scope.ActiveTool = displayTitle
		scope.State = ScopeTool
	} else {
		if toolKey != "" {
			delete(scope.activeTools, toolKey)
		}
		if len(scope.activeTools) > 0 {
			scope.State = ScopeTool
			// 选择剩余活跃工具之一作为展示
			for _, name := range scope.activeTools {
				scope.ActiveTool = name
				break
			}
		} else {
			scope.ActiveTool = ""
			scope.State = ScopeThinking
		}
	}
	for _, task := range t.tasks {
		if task.ScopeKey != scopeKey || task.Status != TaskRunning {
			continue
		}
		if task.seenToolCallIDs == nil {
			task.seenToolCallIDs = map[string]struct{}{}
		}
		if callID != "" {
			if _, seen := task.seenToolCallIDs[callID]; !seen {
				task.seenToolCallIDs[callID] = struct{}{}
				task.ToolCallsCount++
			}
		} else {
			task.ToolCallsCount++
		}
		if displayTitle != "" {
			task.LastTool = displayTitle
		}
		task.ActiveTool = scope.ActiveTool
	}
}

// UpdateSession 记录外部会话 ID 与状态
func (t *AgentTaskTracker) UpdateSession(scopeKey, chatID, sessionID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, chatID)
	scope.ExternalSessionID = sessionID
	if len(scope.ActiveTaskIDs) == 0 {
		scope.State = ScopeIdle
	}
	scope.LastActivityAt = nowSeconds()
}

// SetSessionModes 归一化并更新会话模式
func (t *AgentTaskTracker) SetSessionModes(scopeKey string, rawModes map[string]any) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.Modes = normalizeSessionModes(rawModes)
}

// SetSessionConfigOptions 归一化并全量替换会话配置选项
func (t *AgentTaskTracker) SetSessionConfigOptions(scopeKey string, rawOptions []map[string]any) []map[string]any {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	normalized := normalizeConfigOptions(rawOptions)
	scope.ConfigOptions = normalized
	return cloneMapSlice(normalized)
}

// UpdateModes 兼容同时更新 modes 与 configOptions（按规范化口径）
func (t *AgentTaskTracker) UpdateModes(scopeKey string, rawModes map[string]any, rawConfigOptions []map[string]any) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	if rawModes != nil {
		scope.Modes = normalizeSessionModes(rawModes)
	}
	if rawConfigOptions != nil {
		scope.ConfigOptions = normalizeConfigOptions(rawConfigOptions)
	}
}

// SessionConfigOptions 返回当前归一化后的配置选项副本
func (t *AgentTaskTracker) SessionConfigOptions(scopeKey string) []map[string]any {
	if t == nil {
		return []map[string]any{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil || len(scope.ConfigOptions) == 0 {
		return []map[string]any{}
	}
	return cloneMapSlice(scope.ConfigOptions)
}

// ClearSessionControls 清空会话模式与配置选项
func (t *AgentTaskTracker) ClearSessionControls(scopeKey string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if scope := t.scopes[scopeKey]; scope != nil {
		scope.Modes = nil
		scope.ConfigOptions = nil
	}
}

// UpdateCurrentMode 更新当前模式 ID
func (t *AgentTaskTracker) UpdateCurrentMode(scopeKey, modeID string) {
	if t == nil {
		return
	}
	cleaned := strings.TrimSpace(modeID)
	if cleaned == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	if scope.Modes == nil {
		scope.Modes = map[string]any{
			"current_mode_id": cleaned,
			"available_modes": []map[string]any{},
		}
		return
	}
	scope.Modes["current_mode_id"] = cleaned
}

// UpdatePlan 归一化、按 planId 合并并去重；返回是否有实质变化及合并后条目
func (t *AgentTaskTracker) UpdatePlan(scopeKey, planID string, rawEntries []any) ([]map[string]any, bool) {
	return t.applyPlanEntries(scopeKey, planID, normalizePlanEntries(rawEntries))
}

// UpdatePlanMarkdown 解析 markdown 计划文本并更新；返回是否有实质变化及合并后条目
func (t *AgentTaskTracker) UpdatePlanMarkdown(scopeKey, planID, markdown string) ([]map[string]any, bool) {
	return t.applyPlanEntries(scopeKey, planID, parsePlanMarkdown(markdown))
}

func (t *AgentTaskTracker) applyPlanEntries(scopeKey, planID string, normalized []map[string]any) ([]map[string]any, bool) {
	if t == nil {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	key := strings.TrimSpace(planID)
	if key == "" {
		key = "__default__"
	}
	if len(normalized) == 0 {
		if _, exists := scope.plansByID[key]; !exists && len(scope.Plan) == 0 {
			return nil, false
		}
		delete(scope.plansByID, key)
		scope.planOrder = removeStringFromSlice(scope.planOrder, key)
	} else {
		if _, exists := scope.plansByID[key]; !exists {
			scope.planOrder = append(scope.planOrder, key)
		}
		scope.plansByID[key] = normalized
	}
	merged := mergePlansByOrder(scope.planOrder, scope.plansByID)
	if planEntriesEqual(scope.Plan, merged) {
		return cloneMapSlice(merged), false
	}
	scope.Plan = merged
	scope.LastActivityAt = nowSeconds()
	return cloneMapSlice(merged), true
}

// ClearPlan 移除指定 planId（空字符串表示清空全部计划），返回是否有变化
func (t *AgentTaskTracker) ClearPlan(scopeKey, planID string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.scopes[scopeKey]
	if scope == nil {
		return false
	}
	key := strings.TrimSpace(planID)
	if key == "" {
		if len(scope.Plan) == 0 && len(scope.plansByID) == 0 {
			return false
		}
		scope.Plan = nil
		scope.plansByID = map[string][]map[string]any{}
		scope.planOrder = nil
		scope.LastActivityAt = nowSeconds()
		return true
	}
	if _, exists := scope.plansByID[key]; !exists {
		return false
	}
	delete(scope.plansByID, key)
	scope.planOrder = removeStringFromSlice(scope.planOrder, key)
	merged := mergePlansByOrder(scope.planOrder, scope.plansByID)
	changed := !planEntriesEqual(scope.Plan, merged)
	scope.Plan = merged
	if changed {
		scope.LastActivityAt = nowSeconds()
	}
	return changed
}

// NoteUsage 归一化并记录 usage
func (t *AgentTaskTracker) NoteUsage(scopeKey string, rawUsage map[string]any) {
	if t == nil {
		return
	}
	normalized := normalizeUsagePayload(rawUsage)
	if len(normalized) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, "")
	scope.Usage = normalized
}

// AddPendingPermission 登记待审批（归一化 options 并截断 changed_paths 到 32 项）
func (t *AgentTaskTracker) AddPendingPermission(record PendingPermissionRecord) {
	if t == nil || record.RequestID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	copied := record
	copied.CreatedAt = nowSeconds()
	if len(record.ChangedPaths) > maxPermissionPaths {
		copied.ChangedPaths = append([]string(nil), record.ChangedPaths[:maxPermissionPaths]...)
	} else {
		copied.ChangedPaths = append([]string(nil), record.ChangedPaths...)
	}
	copied.Options = normalizePermissionOptions(record.Options)
	t.permissions[record.RequestID] = &copied
	t.ensureScopeLocked(record.ScopeKey, record.ChatID)
}

// RemovePendingPermission 移除待审批
func (t *AgentTaskTracker) RemovePendingPermission(requestID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.permissions, requestID)
}

// ClearScope 重置单个聊天流会话时清空绑定、待审批权限与计划状态
func (t *AgentTaskTracker) ClearScope(scopeKey string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.scopes, scopeKey)
	for id, permission := range t.permissions {
		if permission.ScopeKey == scopeKey {
			delete(t.permissions, id)
		}
	}
	t.mu.Unlock()
}

// ClearScopePermissions 清理会话的待审批记录，返回 request_id
func (t *AgentTaskTracker) ClearScopePermissions(scopeKey string) []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	removed := make([]string, 0)
	for id, permission := range t.permissions {
		if permission.ScopeKey == scopeKey {
			delete(t.permissions, id)
			removed = append(removed, id)
		}
	}
	return removed
}

// HasPendingPermissions 会话是否有待审批
func (t *AgentTaskTracker) HasPendingPermissions(scopeKey string) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, permission := range t.permissions {
		if permission.ScopeKey == scopeKey {
			return true
		}
	}
	return false
}

// NextPendingPermissionTitle 返回指定会话内另一条待审批请求的标题（用于审批提醒回退）
func (t *AgentTaskTracker) NextPendingPermissionTitle(scopeKey string) string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var best *PendingPermissionRecord
	for _, p := range t.permissions {
		if p.ScopeKey != scopeKey {
			continue
		}
		if best == nil || p.CreatedAt < best.CreatedAt {
			best = p
		}
	}
	if best == nil {
		return ""
	}
	return best.Title
}

// PendingPermissionScopes 返回有等待审批的会话
func (t *AgentTaskTracker) PendingPermissionScopes() map[string]struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]struct{}{}
	for _, permission := range t.permissions {
		out[permission.ScopeKey] = struct{}{}
	}
	return out
}

// AggregateState 聚合所有会话状态（tool > thinking > idle）
func (t *AgentTaskTracker) AggregateState() ScopeState {
	t.mu.Lock()
	defer t.mu.Unlock()
	state := ScopeIdle
	for _, scope := range t.scopes {
		switch scope.State {
		case ScopeTool:
			return ScopeTool
		case ScopeThinking:
			state = ScopeThinking
		}
	}
	return state
}

// Snapshot 生成 WebUI 快照
func (t *AgentTaskTracker) Snapshot(inbox []HistoryRecord, scopeResolver func(string) string, chatNameResolver func(string) string, chatID *string, usesPerChat bool) map[string]any {
	now := nowSeconds()
	isScoped := chatID != nil
	queuedPerScope := map[string]int{}
	queuedTasks := make([]map[string]any, 0)
	ownQueuePos := 0
	for position, record := range inbox {
		origin := strings.TrimSpace(record.ReplyTo)
		scopeKey := resolveRecordScope(record, scopeResolver, usesPerChat)
		queuedPerScope[scopeKey]++
		if isScoped && origin != *chatID {
			continue
		}
		ownQueuePos++
		queuePos := position + 1
		if isScoped {
			queuePos = ownQueuePos
		}
		task := t.taskSnapshot(record.ID, origin, scopeKey, summaryFromRecord(record), now, chatNameResolver, &queuePos, isScoped)
		queuedTasks = append(queuedTasks, task)
	}

	activeTasks := make([]map[string]any, 0)
	recentTasks := make([]map[string]any, 0)
	t.mu.Lock()
	for _, task := range t.tasks {
		if task.Status != TaskRunning {
			continue
		}
		if isScoped && task.ChatID != *chatID {
			continue
		}
		activeTasks = append(activeTasks, taskToMap(task, now, chatNameResolver, nil, isScoped))
	}
	sort.Slice(activeTasks, func(i, j int) bool {
		return floatValue(activeTasks[i]["started_at"]) < floatValue(activeTasks[j]["started_at"])
	})
	for index := len(t.recentIDs) - 1; index >= 0; index-- {
		task := t.tasks[t.recentIDs[index]]
		if task == nil || task.Status == TaskQueued || task.Status == TaskRunning {
			continue
		}
		if isScoped && task.ChatID != *chatID {
			continue
		}
		recentTasks = append(recentTasks, taskToMap(task, now, chatNameResolver, nil, isScoped))
		if len(recentTasks) >= 10 {
			break
		}
	}
	sessions := make([]map[string]any, 0)
	for scopeKey, scope := range t.scopes {
		if isScoped {
			if scopeKey == SharedScopeKey {
				continue
			}
			targetScope := scopeResolver(*chatID)
			if scopeKey != targetScope && scope.ChatID != *chatID {
				continue
			}
		}
		sessions = append(sessions, scopeToMap(scope, now, chatNameResolver, queuedPerScope[scopeKey]))
	}
	sort.Slice(sessions, func(i, j int) bool {
		stateI := stringValue(sessions[i]["state"]) != string(ScopeIdle)
		stateJ := stringValue(sessions[j]["state"]) != string(ScopeIdle)
		if stateI != stateJ {
			return stateI
		}
		qI := intValue(sessions[i]["queued_count"]) > 0
		qJ := intValue(sessions[j]["queued_count"]) > 0
		if qI != qJ {
			return qI
		}
		return floatValue(sessions[i]["last_activity_at"]) > floatValue(sessions[j]["last_activity_at"])
	})
	pending := make([]map[string]any, 0)
	permissions := make([]*PendingPermissionRecord, 0, len(t.permissions))
	for _, permission := range t.permissions {
		if isScoped && permission.ChatID != *chatID {
			continue
		}
		copied := *permission
		permissions = append(permissions, &copied)
	}
	t.mu.Unlock()
	sort.Slice(permissions, func(i, j int) bool { return permissions[i].CreatedAt < permissions[j].CreatedAt })
	for _, permission := range permissions {
		pending = append(pending, permissionToMap(permission, now, chatNameResolver, isScoped))
	}
	totalQueued := len(inbox)
	if isScoped {
		totalQueued = len(queuedTasks)
	}
	return map[string]any{
		"active_tasks":        activeTasks,
		"queued_tasks":        queuedTasks,
		"recent_tasks":        recentTasks,
		"sessions":            sessions,
		"pending_permissions": pending,
		"total_queued_count":  totalQueued,
	}
}

func (t *AgentTaskTracker) taskSnapshot(taskID, chatID, scopeKey, summary string, now float64, nameResolver func(string) string, queuePos *int, isScoped bool) map[string]any {
	t.mu.Lock()
	task := t.tasks[taskID]
	var copied AgentTaskRecord
	if task != nil {
		copied = *task
	} else {
		copied = AgentTaskRecord{TaskID: taskID, ScopeKey: scopeKey, ChatID: chatID, Summary: summary, Status: TaskQueued, CreatedAt: now}
	}
	t.mu.Unlock()
	return taskToMap(&copied, now, nameResolver, queuePos, isScoped)
}

func resolveDisplayChatName(chatID, scopeKey string, nameResolver func(string) string) string {
	if nameResolver == nil {
		return ""
	}
	nameID := strings.TrimSpace(chatID)
	if nameID == "" && scopeKey != SharedScopeKey && scopeKey != DirectScopeKey {
		nameID = strings.TrimSpace(scopeKey)
	}
	if nameID == "" {
		return ""
	}
	return nameResolver(nameID)
}

func taskToMap(task *AgentTaskRecord, now float64, nameResolver func(string) string, queuePos *int, redactShared bool) map[string]any {
	chatName := resolveDisplayChatName(task.ChatID, task.ScopeKey, nameResolver)
	var elapsed any
	if task.StartedAt != nil {
		end := now
		if task.FinishedAt != nil {
			end = *task.FinishedAt
		}
		if end < *task.StartedAt {
			end = *task.StartedAt
		}
		elapsed = round1(end - *task.StartedAt)
	}
	var externalSID any
	if !(redactShared && task.ScopeKey == SharedScopeKey) && task.ExternalSessionID != "" {
		externalSID = task.ExternalSessionID
	}
	payload := map[string]any{
		"task_id":             task.TaskID,
		"scope_key":           task.ScopeKey,
		"chat_id":             task.ChatID,
		"chat_name":           chatName,
		"summary":             task.Summary,
		"status":              string(task.Status),
		"created_at":          task.CreatedAt,
		"started_at":          timePtrValue(task.StartedAt),
		"finished_at":         timePtrValue(task.FinishedAt),
		"elapsed_sec":         elapsed,
		"external_session_id": externalSID,
		"active_tool":         optionalString(task.ActiveTool),
		"last_tool":           optionalString(task.LastTool),
		"tool_calls_count":    task.ToolCallsCount,
		"error":               task.Error,
	}
	if queuePos != nil {
		payload["queue_position"] = *queuePos
	}
	return payload
}

func scopeToMap(scope *ScopeRuntimeState, now float64, nameResolver func(string) string, queued int) map[string]any {
	var elapsed any
	if scope.StartedAt != nil && scope.State != ScopeIdle {
		elapsed = round1(maxFloat(0, now-*scope.StartedAt))
	}
	chatName := resolveDisplayChatName(scope.ChatID, scope.ScopeKey, nameResolver)
	configOptions := cloneMapSlice(scope.ConfigOptions)
	if configOptions == nil {
		configOptions = []map[string]any{}
	}
	dedupModes := deduplicateModesWithConfigOptions(scope.Modes, configOptions)
	var modesVal any
	if dedupModes != nil {
		modesVal = dedupModes
	}
	var usageVal any
	if len(scope.Usage) > 0 {
		copiedUsage := make(map[string]int, len(scope.Usage))
		for k, v := range scope.Usage {
			copiedUsage[k] = v
		}
		usageVal = copiedUsage
	}
	return map[string]any{
		"scope_key":           scope.ScopeKey,
		"chat_id":             scope.ChatID,
		"chat_name":           chatName,
		"external_session_id": optionalString(scope.ExternalSessionID),
		"state":               string(scope.State),
		"active_task_ids":     append([]string{}, scope.ActiveTaskIDs...),
		"queued_count":        queued,
		"started_at":          timePtrValue(scope.StartedAt),
		"elapsed_sec":         elapsed,
		"last_activity_at":    scope.LastActivityAt,
		"active_tool":         optionalString(scope.ActiveTool),
		"last_tool":           optionalString(scope.LastTool),
		"plan":                append([]map[string]any{}, cloneMapSlice(scope.Plan)...),
		"last_thought":        scope.LastThought,
		"usage":               usageVal,
		"modes":               modesVal,
		"config_options":      configOptions,
		"stop_reason":         optionalString(scope.StopReason),
		"last_error":          scope.LastError,
	}
}

func permissionToMap(permission *PendingPermissionRecord, now float64, nameResolver func(string) string, redactShared bool) map[string]any {
	chatName := resolveDisplayChatName(permission.ChatID, permission.ScopeKey, nameResolver)
	sessionID := any(permission.SessionID)
	if redactShared && permission.ScopeKey == SharedScopeKey {
		sessionID = ""
	}
	var within any
	if permission.WithinWorkspace != nil {
		within = *permission.WithinWorkspace
	}
	options := make([]map[string]any, 0, len(permission.Options))
	for _, option := range permission.Options {
		copied := map[string]any{}
		for key, value := range option {
			copied[key] = value
		}
		options = append(options, copied)
	}
	return map[string]any{
		"request_id":       permission.RequestID,
		"scope_key":        permission.ScopeKey,
		"chat_id":          permission.ChatID,
		"chat_name":        chatName,
		"session_id":       sessionID,
		"tool_call_id":     permission.ToolCallID,
		"tool_kind":        permission.ToolKind,
		"title":            permission.Title,
		"detail":           permission.Detail,
		"changed_paths":    append([]string{}, permission.ChangedPaths...),
		"paths_unknown":    permission.PathsUnknown,
		"within_workspace": within,
		"options":          options,
		"created_at":       permission.CreatedAt,
		"waiting_sec":      round1(maxFloat(0, now-permission.CreatedAt)),
	}
}

// RestoreSession 从持久化状态恢复已知外部会话（不恢复瞬态 modes/configOptions）
func (t *AgentTaskTracker) RestoreSession(scopeKey, chatID, sessionID, stopReason string) {
	if t == nil || strings.TrimSpace(scopeKey) == "" || strings.TrimSpace(sessionID) == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := t.ensureScopeLocked(scopeKey, chatID)
	scope.ExternalSessionID = sessionID
	scope.Modes = nil
	scope.ConfigOptions = nil
	scope.StopReason = stopReason
	scope.State = ScopeIdle
	scope.LastActivityAt = nowSeconds()
}

// RestoreQueued 从持久化 inbox 恢复排队任务
func (t *AgentTaskTracker) RestoreQueued(inbox []HistoryRecord, scopeResolver func(string) string, usesPerChat bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, record := range inbox {
		if record.ID == "" {
			continue
		}
		scopeKey := resolveRecordScope(record, scopeResolver, usesPerChat)
		chatID := strings.TrimSpace(record.ChatID)
		if chatID == "" {
			chatID = record.ReplyTo
		}
		t.tasks[record.ID] = &AgentTaskRecord{
			TaskID: record.ID, ScopeKey: scopeKey, ChatID: chatID,
			Summary: summaryFromRecord(record), Status: TaskQueued, CreatedAt: parseRecordTime(record.Time),
			seenToolCallIDs: map[string]struct{}{},
		}
		t.ensureScopeLocked(scopeKey, chatID)
	}
}

// resolveRecordScope 按当前会话隔离模式解析队列记录归属的 scope_key
func resolveRecordScope(record HistoryRecord, scopeResolver func(string) string, usesPerChat bool) string {
	explicit := strings.TrimSpace(record.ScopeKey)
	if explicit != "" {
		if !usesPerChat {
			return SharedScopeKey
		}
		if explicit != SharedScopeKey && explicit != DirectScopeKey && scopeResolver(explicit) == explicit {
			return explicit
		}
	}
	return scopeResolver(record.ReplyTo)
}

func summaryFromRecord(record HistoryRecord) string {
	var parts []string
	for _, item := range record.Items {
		if text := strings.TrimSpace(item.Text); text != "" {
			parts = append(parts, text)
		}
		for _, part := range item.Parts {
			if stringValue(part["type"]) == "text" {
				if text := strings.TrimSpace(stringValue(part["text"])); text != "" {
					parts = append(parts, text)
				}
			}
		}
	}
	if len(parts) == 0 {
		return "（媒体消息）"
	}
	return summarizeRequestText(strings.Join(parts, "\n"))
}

func summarizeRequestText(text string) string {
	cleaned := relayHeaderRe.ReplaceAllString(strings.TrimSpace(text), "")
	normalized := strings.Join(strings.Fields(cleaned), " ")
	runes := []rune(normalized)
	if len(runes) <= summaryMaxChars {
		return normalized
	}
	return strings.TrimRight(string(runes[:summaryMaxChars-1]), " ") + "…"
}

func normalizePlanEntries(rawEntries []any) []map[string]any {
	normalized := make([]map[string]any, 0, len(rawEntries))
	for _, raw := range rawEntries {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content := strings.TrimSpace(stringValue(entry["content"]))
		if content == "" {
			continue
		}
		status := stringValue(entry["status"])
		if status != "pending" && status != "in_progress" && status != "completed" {
			status = "pending"
		}
		item := map[string]any{"content": content, "status": status}
		if priority := strings.TrimSpace(stringValue(entry["priority"])); priority != "" {
			item["priority"] = priority
		}
		normalized = append(normalized, item)
	}
	return normalized
}

func parsePlanMarkdown(markdown string) []map[string]any {
	entries := make([]map[string]any, 0)
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := planCheckboxRe.FindStringSubmatch(rawLine); len(m) == 3 {
			mark := strings.ToLower(m[1])
			content := strings.TrimSpace(m[2])
			status := "pending"
			switch mark {
			case "x":
				status = "completed"
			case "-", "~", "/":
				status = "in_progress"
			}
			if content != "" {
				entries = append(entries, map[string]any{"content": content, "status": status, "priority": "medium"})
			}
			continue
		}
		if m := planBulletRe.FindStringSubmatch(rawLine); len(m) == 2 {
			content := strings.TrimSpace(m[1])
			if content != "" {
				entries = append(entries, map[string]any{"content": content, "status": "pending", "priority": "medium"})
			}
		}
	}
	if len(entries) == 0 && strings.TrimSpace(markdown) != "" {
		for _, rawLine := range lines {
			first := strings.TrimSpace(rawLine)
			if first != "" {
				entries = append(entries, map[string]any{
					"content":  truncateRunes(first, 240),
					"status":   "in_progress",
					"priority": "medium",
				})
				break
			}
		}
	}
	return entries
}

func normalizeUsagePayload(rawUsage map[string]any) map[string]int {
	if len(rawUsage) == 0 {
		return nil
	}
	source := rawUsage
	if nested, ok := rawUsage["usage"].(map[string]any); ok {
		source = nested
	}
	mapping := []struct {
		target     string
		candidates []string
	}{
		{"total_tokens", []string{"totalTokens", "total_tokens"}},
		{"input_tokens", []string{"inputTokens", "input_tokens"}},
		{"output_tokens", []string{"outputTokens", "output_tokens"}},
		{"cached_read_tokens", []string{"cachedReadTokens", "cached_read_tokens"}},
		{"thought_tokens", []string{"thoughtTokens", "thought_tokens"}},
		{"context_used", []string{"used", "contextUsed", "context_used"}},
		{"context_size", []string{"size", "contextSize", "context_size"}},
	}
	out := map[string]int{}
	for _, spec := range mapping {
		matched := false
		for _, container := range []map[string]any{source, rawUsage} {
			if container == nil {
				continue
			}
			for _, cand := range spec.candidates {
				if val, ok := nonNegativeInt(container[cand]); ok {
					out[spec.target] = val
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
	}
	if _, hasTotal := out["total_tokens"]; !hasTotal {
		inVal, hasIn := out["input_tokens"]
		outVal, hasOut := out["output_tokens"]
		if hasIn || hasOut {
			out["total_tokens"] = inVal + outVal
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func nonNegativeInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, n >= 0
	case int64:
		return int(n), n >= 0
	case float64:
		if n >= 0 && float64(int(n)) == n {
			return int(n), true
		}
	case json.Number:
		if parsed, err := n.Int64(); err == nil && parsed >= 0 {
			return int(parsed), true
		}
	}
	return 0, false
}

func boundedText(v any, limit int) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return truncateRunes(strings.TrimSpace(s), limit)
}

func normalizeSessionModes(rawModes map[string]any) map[string]any {
	if rawModes == nil {
		return nil
	}
	var rawList []any
	if list, ok := rawModes["availableModes"].([]any); ok {
		rawList = list
	} else if list, ok := rawModes["available_modes"].([]any); ok {
		rawList = list
	} else if typed, ok := rawModes["available_modes"].([]map[string]any); ok {
		for _, item := range typed {
			rawList = append(rawList, item)
		}
	}
	if len(rawList) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	available := make([]map[string]any, 0, len(rawList))
	for _, raw := range rawList {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		modeID := boundedText(entry["id"], maxOptionTextLen)
		if modeID == "" {
			continue
		}
		if _, dup := seen[modeID]; dup {
			continue
		}
		seen[modeID] = struct{}{}
		name := boundedText(entry["name"], maxOptionTextLen)
		if name == "" {
			name = modeID
		}
		item := map[string]any{"id": modeID, "name": name}
		if desc := boundedText(entry["description"], maxOptionDescLen); desc != "" {
			item["description"] = desc
		}
		available = append(available, item)
		if len(available) >= maxOptionChoices {
			break
		}
	}
	if len(available) == 0 {
		return nil
	}
	currentModeID := boundedText(rawModes["currentModeId"], maxOptionTextLen)
	if currentModeID == "" {
		currentModeID = boundedText(rawModes["current_mode_id"], maxOptionTextLen)
	}
	if _, ok := seen[currentModeID]; !ok {
		currentModeID = stringValue(available[0]["id"])
	}
	return map[string]any{
		"current_mode_id": currentModeID,
		"available_modes": available,
	}
}

func flattenSelectChoices(rawOptions any) []map[string]any {
	var rawList []any
	switch typed := rawOptions.(type) {
	case []any:
		rawList = typed
	case []map[string]any:
		for _, item := range typed {
			rawList = append(rawList, item)
		}
	default:
		return nil
	}
	flattened := make([]map[string]any, 0, len(rawList))
	for _, raw := range rawList {
		cand, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if nested, ok := cand["options"].([]any); ok {
			for _, childRaw := range nested {
				if child, ok := childRaw.(map[string]any); ok {
					flattened = append(flattened, child)
				}
			}
		} else {
			flattened = append(flattened, cand)
		}
	}
	seen := map[string]struct{}{}
	choices := make([]map[string]any, 0, len(flattened))
	for _, entry := range flattened {
		rawVal, ok := entry["value"].(string)
		if !ok {
			continue
		}
		val := truncateRunes(strings.TrimSpace(rawVal), maxOptionTextLen)
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		name := boundedText(entry["name"], maxOptionTextLen)
		if name == "" {
			name = val
		}
		item := map[string]any{"value": val, "name": name}
		if desc := boundedText(entry["description"], maxOptionDescLen); desc != "" {
			item["description"] = desc
		}
		choices = append(choices, item)
		if len(choices) >= maxOptionChoices {
			break
		}
	}
	return choices
}

func normalizeConfigOptions(rawOptions []map[string]any) []map[string]any {
	if len(rawOptions) == 0 {
		return []map[string]any{}
	}
	seen := map[string]struct{}{}
	normalized := make([]map[string]any, 0, len(rawOptions))
	for _, option := range rawOptions {
		if option == nil {
			continue
		}
		optID := boundedText(option["id"], maxOptionTextLen)
		if optID == "" {
			continue
		}
		if _, dup := seen[optID]; dup {
			continue
		}
		name := boundedText(option["name"], maxOptionTextLen)
		if name == "" {
			name = optID
		}
		item := map[string]any{
			"id":   optID,
			"name": name,
		}
		if desc := boundedText(option["description"], maxOptionDescLen); desc != "" {
			item["description"] = desc
		}
		if category := boundedText(option["category"], 64); category != "" {
			item["category"] = category
		}
		if stringValue(option["type"]) == "boolean" {
			seen[optID] = struct{}{}
			curBool := false
			if b, ok := option["currentValue"].(bool); ok {
				curBool = b
			} else if b, ok := option["current_value"].(bool); ok {
				curBool = b
			}
			item["type"] = "boolean"
			item["current_value"] = curBool
			normalized = append(normalized, item)
		} else {
			choices := flattenSelectChoices(option["options"])
			if len(choices) == 0 {
				continue
			}
			seen[optID] = struct{}{}
			curVal := boundedText(option["currentValue"], maxOptionTextLen)
			if curVal == "" {
				curVal = boundedText(option["current_value"], maxOptionTextLen)
			}
			valid := false
			for _, c := range choices {
				if stringValue(c["value"]) == curVal {
					valid = true
					break
				}
			}
			if !valid {
				curVal = stringValue(choices[0]["value"])
			}
			item["type"] = "select"
			item["current_value"] = curVal
			item["options"] = choices
			normalized = append(normalized, item)
		}
		if len(normalized) >= maxConfigOptions {
			break
		}
	}
	return normalized
}

func deduplicateModesWithConfigOptions(modes map[string]any, configOptions []map[string]any) map[string]any {
	if modes == nil {
		return nil
	}
	rawAvailable, _ := modes["available_modes"].([]map[string]any)
	if len(rawAvailable) <= 1 {
		return nil
	}
	modeIDs := map[string]struct{}{}
	for _, item := range rawAvailable {
		if id := stringValue(item["id"]); id != "" {
			modeIDs[id] = struct{}{}
		}
	}
	for _, option := range configOptions {
		if stringValue(option["type"]) != "select" {
			continue
		}
		choices, _ := option["options"].([]map[string]any)
		if len(choices) == 0 {
			continue
		}
		choiceIDs := map[string]struct{}{}
		for _, c := range choices {
			if v, ok := c["value"].(string); ok {
				choiceIDs[v] = struct{}{}
			}
		}
		if len(choiceIDs) == 0 {
			continue
		}
		same := len(choiceIDs) == len(modeIDs)
		if same {
			for id := range modeIDs {
				if _, ok := choiceIDs[id]; !ok {
					same = false
					break
				}
			}
		}
		subset := true
		for id := range modeIDs {
			if _, ok := choiceIDs[id]; !ok {
				subset = false
				break
			}
		}
		if same || (stringValue(option["category"]) == "mode" && subset) {
			return nil
		}
	}
	return map[string]any{
		"current_mode_id": modes["current_mode_id"],
		"available_modes": cloneMapSlice(rawAvailable),
	}
}

func normalizePermissionOptions(rawOptions []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(rawOptions))
	for _, opt := range rawOptions {
		if opt == nil {
			continue
		}
		optionID, _ := opt["optionId"].(string)
		if optionID == "" {
			optionID, _ = opt["option_id"].(string)
		}
		if optionID == "" {
			continue
		}
		kind := stringValue(opt["kind"])
		name := strings.TrimSpace(stringValue(opt["name"]))
		if name == "" {
			name = kind
		}
		out = append(out, map[string]any{
			"option_id": optionID,
			"kind":      kind,
			"name":      name,
		})
	}
	return out
}

func removeStringFromSlice(slice []string, target string) []string {
	out := slice[:0]
	for _, s := range slice {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}

func mergePlansByOrder(order []string, plans map[string][]map[string]any) []map[string]any {
	var merged []map[string]any
	for _, key := range order {
		if entries := plans[key]; len(entries) > 0 {
			merged = append(merged, cloneMapSlice(entries)...)
		}
	}
	return merged
}

func planEntriesEqual(a, b []map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if stringValue(a[i]["content"]) != stringValue(b[i]["content"]) ||
			stringValue(a[i]["status"]) != stringValue(b[i]["status"]) ||
			stringValue(a[i]["priority"]) != stringValue(b[i]["priority"]) {
			return false
		}
	}
	return true
}

func parseRecordTime(value string) float64 {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return nowSeconds()
	}
	return float64(parsed.UnixNano()) / 1e9
}

func cloneAnyMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		out := make(map[string]any, len(value))
		for k, v := range value {
			out[k] = v
		}
		return out
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return value
	}
	return out
}

func cloneMapSlice(values []map[string]any) []map[string]any {
	if values == nil {
		return nil
	}
	out := make([]map[string]any, 0, len(values))
	for _, item := range values {
		out = append(out, cloneAnyMap(item))
	}
	return out
}

func optionalString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func timePtrValue(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

func floatValue(value any) float64 {
	switch n := value.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}

func intValue(value any) int {
	switch n := value.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func round1(value float64) float64 {
	return float64(int(value*10+0.5)) / 10
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
