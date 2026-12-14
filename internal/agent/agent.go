package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"go.uber.org/zap"
)

const (
	maxTrackedToolCallsPerSession = 256
	maxSecurityToolIDsPerSession  = 8192
)

// TurnError 对齐 Python AgentTurnError：携带失败通知所需的 reply_targets
type TurnError struct {
	Message      string
	ReplyTargets map[string][]string
	ScopeKey     string
	Err          error
}

func (e *TurnError) Error() string { return e.Message }
func (e *TurnError) Unwrap() error { return e.Err }

// AgentRuntime 提供 prompt、麦麦上下文与审批提醒，由 Service 实现
type AgentRuntime interface {
	RenderPrompt(name string, vars map[string]string) (string, error)
	Policy() string
	ContextText(workspace string) (string, error)
	NotifyApprovalPending(target, title string, timeoutSec float64)
}

type permissionWaiter struct {
	requestID string
	scopeKey  string
	sessionID string
	chatID    string
	turnToken string
	options   []map[string]any
	ch        chan permissionResolution
}

type permissionResolution struct {
	decision string
	optionID string
}

type promptResult struct {
	result any
	err    error
}

type channelKey struct {
	kind string
	id   string
}

type trackedToolCall struct {
	raw           map[string]any
	changedPaths  []string
	pathsUnknown  bool
	hasWriteExec  bool
	hasExec       bool
}

type rawScopeModeMeta struct {
	modes         map[string]any
	currentModeID string
	configOptions []map[string]any
}

// Agent 对齐 acp_agent.AcpAgent：按聊天流隔离外部 ACP 会话、并发任务、权限审批与模式版本控制
type Agent struct {
	mu        sync.Mutex
	connectMu sync.Mutex

	cfg        Config
	history    *AgentHistory
	statePath  string
	state      agentStateFile
	backendKey string
	tracker    *AgentTaskTracker

	bridge  *Bridge
	runtime AgentRuntime
	tools   []ToolProvider

	sessionID    string
	connectedID  string
	cwd          string
	capabilities map[string]any
	toolServer   *ToolMCPServer
	mcpMount     map[string]any

	openSessions            map[string]string
	openOrder               []string
	sessionToScope          map[string]string
	abandonedSessions       map[string]struct{}
	unclosedRemoteSessions  map[string]struct{}
	scopeTokens             map[string]string
	lastScopeTokens         map[string]string
	activeScopes            map[string]struct{}
	activity                map[string]chan struct{}
	turnCancelSignals       map[string]chan struct{}
	turnApprovalNotified    map[string]struct{}
	permissionWaiters       map[string]*permissionWaiter
	permissionSeq           int
	replaying               map[string]struct{}
	closing                 bool

	trackedToolCalls        map[string]map[string]*trackedToolCall
	trackedToolOrder        map[string][]string
	sessionWriteExecCalls   map[string]map[string]struct{}
	sessionExecCalls        map[string]map[string]struct{}
	sessionEvictedPathCalls map[string]map[string]struct{}
	sessionSecurityEvicted  map[string]struct{}

	rawModeMeta            map[string]*rawScopeModeMeta
	modeRevCounter         int64
	scopeChannelWireSeqs   map[string]map[channelKey]int64
	scopeChannelDirectRevs map[string]map[channelKey]int64
}

// NewAgent 创建 AcpAgent；bridge 由 Service 共享
func NewAgent(cfg Config, root string, bridge *Bridge, runtime AgentRuntime, tools []ToolProvider) *Agent {
	cfg = normalizeConfig(cfg)
	return &Agent{
		cfg:                     cfg,
		history:                 NewAgentHistory(root),
		statePath:               filepath.Join(root, "state.json"),
		state:                   agentStateFile{Backends: map[string]*BackendState{}},
		backendKey:              backendStateKey(cfg),
		tracker:                 NewAgentTaskTracker(),
		bridge:                  bridge,
		runtime:                 runtime,
		tools:                   tools,
		openSessions:            map[string]string{},
		sessionToScope:          map[string]string{},
		abandonedSessions:       map[string]struct{}{},
		unclosedRemoteSessions:  map[string]struct{}{},
		scopeTokens:             map[string]string{},
		lastScopeTokens:         map[string]string{},
		activeScopes:            map[string]struct{}{},
		activity:                map[string]chan struct{}{},
		turnCancelSignals:       map[string]chan struct{}{},
		turnApprovalNotified:    map[string]struct{}{},
		permissionWaiters:       map[string]*permissionWaiter{},
		replaying:               map[string]struct{}{},
		trackedToolCalls:        map[string]map[string]*trackedToolCall{},
		trackedToolOrder:        map[string][]string{},
		sessionWriteExecCalls:   map[string]map[string]struct{}{},
		sessionExecCalls:        map[string]map[string]struct{}{},
		sessionEvictedPathCalls: map[string]map[string]struct{}{},
		sessionSecurityEvicted:  map[string]struct{}{},
		rawModeMeta:             map[string]*rawScopeModeMeta{},
		scopeChannelWireSeqs:    map[string]map[channelKey]int64{},
		scopeChannelDirectRevs:  map[string]map[channelKey]int64{},
	}
}

func normalizeConfig(cfg Config) Config {
	defaults := DefaultConfig()
	if cfg.SessionScope == "" {
		cfg.SessionScope = defaults.SessionScope
	}
	if cfg.Connection == ConnectionDSHDesktop {
		cfg.SessionScope = SessionScopeShared
	}
	if cfg.MaxChatSessions <= 0 {
		cfg.MaxChatSessions = defaults.MaxChatSessions
	}
	if cfg.MaxConcurrentTurns <= 0 {
		cfg.MaxConcurrentTurns = defaults.MaxConcurrentTurns
	}
	if cfg.ACPTimeoutSec <= 0 {
		cfg.ACPTimeoutSec = defaults.ACPTimeoutSec
	}
	if strings.TrimSpace(cfg.PermissionPolicy) == "" {
		cfg.PermissionPolicy = defaults.PermissionPolicy
	} else {
		cfg.PermissionPolicy = NormalizePermissionPolicy(cfg.PermissionPolicy)
	}
	return cfg
}

// History 返回历史存储
func (a *Agent) History() *AgentHistory { return a.history }

// Tracker 返回任务追踪器
func (a *Agent) Tracker() *AgentTaskTracker { return a.tracker }

// Config 返回当前配置
func (a *Agent) Config() Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

// UsesPerChatSessions 是否按聊天流隔离外部会话
func (a *Agent) UsesPerChatSessions() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.usesPerChatSessionsLocked()
}

func (a *Agent) usesPerChatSessionsLocked() bool {
	return a.cfg.Connection != ConnectionDSHDesktop && a.cfg.SessionScope == SessionScopePerChat
}

// EffectiveSessionScope 对外会话隔离粒度
func (a *Agent) EffectiveSessionScope() string {
	if a.UsesPerChatSessions() {
		return "per_chat"
	}
	return "shared"
}

// EffectiveMaxConcurrentTurns 并发上限不超过最大驻留会话数
func (a *Agent) EffectiveMaxConcurrentTurns() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.usesPerChatSessionsLocked() {
		return 1
	}
	limit := a.cfg.MaxConcurrentTurns
	if limit < 1 {
		limit = 1
	}
	sessions := a.cfg.MaxChatSessions
	if sessions < 1 {
		sessions = 1
	}
	if limit > sessions {
		limit = sessions
	}
	return limit
}

// HasLegacySharedSession 升级前的顶层共享 session_id 是否仍存在
func (a *Agent) HasLegacySharedSession() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	backend := a.backendLocked()
	return a.usesPerChatSessionsLocked() && backend != nil && strings.TrimSpace(backend.SessionID) != ""
}

// State 聚合所有会话状态（对齐 tracker.aggregate_state）
func (a *Agent) State() string {
	a.mu.Lock()
	closing := a.closing
	a.mu.Unlock()
	if closing {
		return "stopped"
	}
	return string(a.tracker.AggregateState())
}

// Load 读取历史与状态
func (a *Agent) Load() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loadLocked()
}

func (a *Agent) backendLocked() *BackendState {
	if a.state.Backends == nil {
		a.state.Backends = map[string]*BackendState{}
	}
	backend := a.state.Backends[a.backendKey]
	if backend == nil {
		backend = &BackendState{}
		a.state.Backends[a.backendKey] = backend
	}
	return backend
}

func (a *Agent) scopeStateLocked(scopeKey string) *ScopeSessionState {
	backend := a.backendLocked()
	if backend.Sessions == nil {
		backend.Sessions = map[string]*ScopeSessionState{}
	}
	state := backend.Sessions[scopeKey]
	if state == nil {
		state = &ScopeSessionState{}
		backend.Sessions[scopeKey] = state
	}
	return state
}

func (a *Agent) loadLocked() error {
	if err := os.MkdirAll(a.history.Root(), 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(a.statePath)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
	} else if len(strings.TrimSpace(string(raw))) > 0 {
		if err := sonic.ConfigStd.Unmarshal(raw, &a.state); err != nil {
			return fmt.Errorf("解析 Agent 状态失败: %w", err)
		}
	}
	if a.state.Backends == nil {
		a.state.Backends = map[string]*BackendState{}
	}
	if a.state.Inbox == nil {
		a.state.Inbox = []HistoryRecord{}
	}
	backend := a.backendLocked()
	if backend.Sessions == nil {
		backend.Sessions = map[string]*ScopeSessionState{}
	}
	if backend.PendingTurns == nil {
		backend.PendingTurns = map[string]*PendingTurn{}
	}
	if strings.TrimSpace(backend.SessionID) != "" {
		shared := a.scopeStateLocked(SharedScopeKey)
		if shared.SessionID == "" {
			shared.SessionID = backend.SessionID
			shared.CWD = backend.CWD
			shared.Policy = backend.Policy
		}
	}
	if legacyPending := backend.Pending; legacyPending != nil && len(backend.PendingTurns) == 0 {
		backend.PendingTurns[SharedScopeKey] = legacyPending
		backend.Pending = nil
	}
	a.sessionID = backend.SessionID
	a.cwd = backend.CWD
	a.tracker.RestoreQueued(a.state.Inbox, a.scopeKeyForLocked, a.usesPerChatSessionsLocked())
	for scopeKey, session := range backend.Sessions {
		if session == nil || strings.TrimSpace(session.SessionID) == "" {
			continue
		}
		chatID := ""
		if scopeKey != SharedScopeKey && scopeKey != DirectScopeKey {
			chatID = scopeKey
		}
		a.tracker.RestoreSession(scopeKey, chatID, session.SessionID, session.StopReason)
	}
	return nil
}

func (a *Agent) saveLocked() error {
	if err := os.MkdirAll(a.history.Root(), 0o755); err != nil {
		return err
	}
	backend := a.backendLocked()
	if backend.Sessions == nil {
		backend.Sessions = map[string]*ScopeSessionState{}
	}
	if backend.PendingTurns == nil {
		backend.PendingTurns = map[string]*PendingTurn{}
	}
	if shared := backend.Sessions[SharedScopeKey]; shared != nil {
		backend.SessionID = shared.SessionID
		backend.CWD = shared.CWD
		backend.Policy = shared.Policy
		backend.StopReason = shared.StopReason
	}
	if legacy := backend.PendingTurns[SharedScopeKey]; legacy != nil {
		backend.Pending = legacy
	} else {
		backend.Pending = nil
	}
	raw, err := sonic.ConfigStd.MarshalIndent(a.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.statePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, a.statePath)
}

// Save 持久化状态
func (a *Agent) Save() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saveLocked()
}

// ScopeKeyFor 返回聊天记录对应的会话键
func (a *Agent) ScopeKeyFor(replyTo string) string {
	return a.scopeKeyFor(replyTo)
}

// ResolveRecordScope 对外暴露记录归属解析，供 WebUI 队列视图复用
func (a *Agent) ResolveRecordScope(record HistoryRecord) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return resolveRecordScope(record, a.scopeKeyForLocked, a.usesPerChatSessionsLocked())
}

// ExternalSessionID 返回最近使用的外部会话 ID
func (a *Agent) ExternalSessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionID
}

func (a *Agent) scopeKeyFor(replyTo string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.scopeKeyForLocked(replyTo)
}

func (a *Agent) scopeKeyForLocked(replyTo string) string {
	if !a.usesPerChatSessionsLocked() {
		return SharedScopeKey
	}
	if strings.TrimSpace(replyTo) != "" {
		return strings.TrimSpace(replyTo)
	}
	return DirectScopeKey
}

func (a *Agent) resolveScopeLocked(scopeKey, replyTo string) string {
	cleaned := strings.TrimSpace(scopeKey)
	if cleaned != "" && a.usesPerChatSessionsLocked() && cleaned != SharedScopeKey && cleaned != DirectScopeKey {
		return cleaned
	}
	return a.scopeKeyForLocked(replyTo)
}

// ChatIDForScope 返回会话对应的聊天 ID
func (a *Agent) ChatIDForScope(scopeKey string) string {
	if scopeKey == SharedScopeKey || scopeKey == DirectScopeKey {
		return ""
	}
	return scopeKey
}

// Enqueue 对齐 enqueue：保存快照记录到 inbox
func (a *Agent) Enqueue(text string, images []string, kind string, replyTo string) (HistoryRecord, error) {
	return a.EnqueueScoped(text, images, kind, replyTo, "")
}

// EnqueueScoped 按会话入队
func (a *Agent) EnqueueScoped(text string, images []string, kind, replyTo, scopeKey string) (HistoryRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	items := make([]ContextItem, 0, 1+len(images))
	if strings.TrimSpace(text) != "" {
		items = append(items, ContextItem{Type: "text", Text: text})
	}
	for _, image := range images {
		items = append(items, imageContextItem(image))
	}
	if len(items) == 0 {
		return HistoryRecord{}, fmt.Errorf("A_Memorix Agent 任务内容为空")
	}
	resolvedScope := a.resolveScopeLocked(scopeKey, replyTo)
	record, err := NewRecord(kind, replyTo, items, a.history)
	if err != nil {
		return HistoryRecord{}, err
	}
	record.ScopeKey = resolvedScope
	if replyTo != "" {
		record.ChatID = replyTo
	}
	a.state.Inbox = append(a.state.Inbox, record)
	a.tracker.RegisterQueued(record.ID, resolvedScope, replyTo, text)
	if err := a.saveLocked(); err != nil {
		return HistoryRecord{}, err
	}
	return record, nil
}

// InboxSize 返回待执行任务数
func (a *Agent) InboxSize() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.state.Inbox)
}

// InboxSnapshot 返回 inbox 副本
func (a *Agent) InboxSnapshot() []HistoryRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]HistoryRecord, len(a.state.Inbox))
	copy(out, a.state.Inbox)
	return out
}

// HasPending 是否有未确认结束的回合
func (a *Agent) HasPending() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	backend := a.backendLocked()
	return len(backend.PendingTurns) > 0
}

// remoteSessionLoadLocked 当前已占用远端会话数（打开 + 未关闭泄露）
func (a *Agent) remoteSessionLoadLocked() int {
	return len(a.openSessions) + len(a.unclosedRemoteSessions)
}

func (a *Agent) canScheduleScopeLocked(scopeKey string) bool {
	if !a.usesPerChatSessionsLocked() {
		return true
	}
	if _, open := a.openSessions[scopeKey]; open {
		return true
	}
	if a.remoteSessionLoadLocked() < a.cfg.MaxChatSessions {
		return true
	}
	// 是否有非活跃会话可淘汰
	for _, cand := range a.openOrder {
		if cand == scopeKey {
			continue
		}
		if _, active := a.activeScopes[cand]; !active {
			return true
		}
	}
	return false
}

// SelectNextBatch 选择首个非忙碌且满足容量与排空屏障的连续同会话批次
func (a *Agent) SelectNextBatch(busyScopes, excludedScopes map[string]struct{}) (string, []HistoryRecord) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.state.Inbox) == 0 {
		return "", nil
	}
	skip := map[string]struct{}{}
	for scope := range busyScopes {
		skip[scope] = struct{}{}
	}
	for scope := range excludedScopes {
		skip[scope] = struct{}{}
	}
	for scope := range a.activeScopes {
		skip[scope] = struct{}{}
	}
	start := -1
	selectedScope := ""
	selectedOrigin := ""
	usesPerChat := a.usesPerChatSessionsLocked()
	drainBarrier := false
	for index, record := range a.state.Inbox {
		origin := strings.TrimSpace(record.ReplyTo)
		scope := resolveRecordScope(record, a.scopeKeyForLocked, usesPerChat)
		if _, busy := skip[scope]; busy {
			continue
		}
		if !a.canScheduleScopeLocked(scope) {
			// 更早排队的会话等待槽位释放时开启排空屏障，防止后续已打开会话饿死它
			drainBarrier = true
			continue
		}
		if drainBarrier {
			return "", nil
		}
		start = index
		selectedScope = scope
		selectedOrigin = origin
		break
	}
	if start < 0 {
		return "", nil
	}
	batch := make([]HistoryRecord, 0, len(a.state.Inbox)-start)
	for _, record := range a.state.Inbox[start:] {
		if resolveRecordScope(record, a.scopeKeyForLocked, usesPerChat) != selectedScope ||
			strings.TrimSpace(record.ReplyTo) != selectedOrigin {
			break
		}
		batch = append(batch, record)
	}
	return selectedScope, batch
}

// Connect 连接默认会话
func (a *Agent) Connect(ctx context.Context) error {
	a.mu.Lock()
	scope := a.scopeKeyForLocked("")
	a.mu.Unlock()
	_, err := a.ConnectScope(ctx, scope)
	return err
}

// EnsureTransport 建立一次 ACP 传输与共享 MCP 工具服务
func (a *Agent) EnsureTransport(ctx context.Context) error {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()
	return a.ensureTransportLocked(ctx)
}

func (a *Agent) ensureTransportLocked(ctx context.Context) error {
	a.mu.Lock()
	if a.bridge != nil && a.bridge.Connected() && a.capabilities != nil && a.toolServer != nil {
		a.mu.Unlock()
		return nil
	}
	cfg := a.cfg
	root := a.history.Root()
	persistedCWD := strings.TrimSpace(a.backendLocked().CWD)
	a.mu.Unlock()

	cwd := filepath.Join(root, "workspace")
	if strings.TrimSpace(cfg.ACPCwd) != "" {
		resolved, err := expandUserPath(cfg.ACPCwd)
		if err != nil {
			return err
		}
		cwd = resolved
	}
	remoteCWD, err := SessionCWD(cfg, cwd)
	if err != nil {
		return err
	}
	if persistedCWD != "" && persistedCWD != remoteCWD {
		return fmt.Errorf("外部 ACP 会话的工作目录已从 %s 变为 %s；请恢复原 acp_cwd/acp_remote_cwd 配置，或先重置已保存会话", persistedCWD, remoteCWD)
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return err
	}
	toolServer := NewToolMCPServerWithPort(a.tools, cfg.MCPPort)
	if err := toolServer.Start(); err != nil {
		return err
	}
	fail := func(err error) error {
		_ = toolServer.Close(context.Background())
		_ = a.bridge.Stop(context.Background(), 2)
		return err
	}
	port := toolServer.Port()
	capabilities, err := a.bridge.Initialize(ctx, cfg, cwd, "maibot-agent", &port)
	if err != nil {
		return fail(err)
	}
	mount, err := buildMCPServerMount(capabilities, toolServer.Mount(), cfg)
	if err != nil {
		return fail(err)
	}
	a.bridge.SetUpdateHandler(a.onUpdate)
	a.bridge.SetServerRequestHandler(a.handleServerRequest)
	a.bridge.SetServerRequestHooks(ServerRequestHooks{
		WriteGuard:      a.makePermissionWriteGuard,
		DeliveryFailure: a.makePermissionDeliveryFailureHandler,
	})

	a.mu.Lock()
	a.capabilities = capabilities
	a.cwd = remoteCWD
	a.toolServer = toolServer
	a.mcpMount = mount
	a.mu.Unlock()
	return nil
}

// recycleTransportLocked 在无活跃会话时回收 ACP 传输以释放远端泄露的会话名额
func (a *Agent) recycleTransportLocked(ctx context.Context) error {
	a.mu.Lock()
	if len(a.activeScopes) > 0 {
		a.mu.Unlock()
		return &CapacityDeferredError{Message: "当前存在运行中的 ACP 会话，无法回收传输连接，任务保持排队等待。"}
	}
	toolServer := a.toolServer
	resumable := false
	if a.capabilities != nil {
		method, _ := resolveResumeMethod(a.capabilities)
		resumable = method != ""
	}
	for scopeKey, sid := range a.openSessions {
		delete(a.sessionToScope, sid)
		a.clearSessionToolStateLocked(sid)
		a.clearScopeModeStateLocked(scopeKey)
		if !resumable {
			state := a.scopeStateLocked(scopeKey)
			state.SessionID = ""
		}
	}
	a.openSessions = map[string]string{}
	a.openOrder = nil
	a.unclosedRemoteSessions = map[string]struct{}{}
	a.abandonedSessions = map[string]struct{}{}
	a.toolServer = nil
	a.capabilities = nil
	a.mcpMount = nil
	a.connectedID = ""
	_ = a.saveLocked()
	timeout := a.cfg.ACPTimeoutSec
	a.mu.Unlock()

	if toolServer != nil {
		_ = toolServer.Close(ctx)
	}
	if err := a.bridge.Stop(ctx, timeout); err != nil {
		return err
	}
	return a.ensureTransportLocked(ctx)
}

// ConnectScope 打开或恢复指定会话
func (a *Agent) ConnectScope(ctx context.Context, scopeKey string) (string, error) {
	if err := a.EnsureTransport(ctx); err != nil {
		return "", err
	}
	a.mu.Lock()
	scopeKey = a.resolveScopeLocked(scopeKey, "")
	if sid := a.openSessions[scopeKey]; sid != "" {
		a.touchOpenLocked(scopeKey)
		a.sessionID = sid
		a.mu.Unlock()
		return sid, nil
	}
	evicted := a.pickEvictionCandidatesLocked(scopeKey)
	a.mu.Unlock()

	needRecycle := false
	for _, candidate := range evicted {
		closed, _ := a.closeOpenSession(ctx, candidate, false)
		if !closed {
			needRecycle = true
		}
	}

	a.mu.Lock()
	usesPerChat := a.usesPerChatSessionsLocked()
	overCap := usesPerChat && a.remoteSessionLoadLocked() >= a.cfg.MaxChatSessions
	if overCap || needRecycle {
		hasActive := len(a.activeScopes) > 0
		a.mu.Unlock()
		if hasActive {
			return "", &CapacityDeferredError{Message: "当前活跃 ACP 会话已达 max_chat_sessions 上限，任务保持排队等待其他会话回合结束。"}
		}
		a.connectMu.Lock()
		err := a.recycleTransportLocked(ctx)
		a.connectMu.Unlock()
		if err != nil {
			return "", err
		}
		a.mu.Lock()
	}

	state := a.scopeStateLocked(scopeKey)
	savedSID := strings.TrimSpace(state.SessionID)
	caps := a.capabilities
	remoteCWD := a.cwd
	mount := cloneAnyMap(a.mcpMount)
	cfg := a.cfg
	if usesPerChat && a.remoteSessionLoadLocked() >= cfg.MaxChatSessions {
		a.mu.Unlock()
		return "", &CapacityDeferredError{Message: "当前活跃 ACP 会话已达 max_chat_sessions 上限，任务保持排队等待其他会话回合结束。"}
	}
	a.mu.Unlock()

	resumeMethod, canLoad := resolveResumeMethod(caps)
	resumable := resumeMethod != ""
	if savedSID == "" {
		resumeMethod = ""
	}
	if savedSID != "" && !resumable {
		return "", fmt.Errorf("外部 Agent 未声明 session/resume 或 session/load 能力，不能恢复已记录的会话；如需重新开始请先重置该会话")
	}

	var session map[string]any
	var openSeq int64
	var err error
	if savedSID != "" && resumeMethod == "load" {
		session, openSeq, err = a.openSessionWithReplaySuppressed(ctx, remoteCWD, mount, savedSID)
	} else {
		session, openSeq, err = a.bridge.OpenSessionWithMethodAndSeq(ctx, remoteCWD, mount, savedSID, resumeMethod, cfg.ACPTimeoutSec, nil)
		if err != nil {
			var reqErr *RequestError
			if errors.As(err, &reqErr) && reqErr.Code() == -32601 && canLoad && resumeMethod != "load" && savedSID != "" {
				resumeMethod = "load"
				session, openSeq, err = a.openSessionWithReplaySuppressed(ctx, remoteCWD, mount, savedSID)
			}
		}
	}
	if err != nil {
		return "", err
	}

	newSID := savedSID
	if newSID == "" {
		newSID = strings.TrimSpace(stringValue(session["sessionId"]))
	}
	if newSID == "" {
		return "", fmt.Errorf("ACP 会话未返回 sessionId")
	}

	// 先选择模型再提交，避免失败后半提交状态残留
	var modelResp map[string]any
	var modelSeq int64
	if strings.TrimSpace(cfg.ACPModel) != "" {
		modelResp, modelSeq, err = a.selectModel(ctx, session, newSID)
		if err != nil {
			a.closeUncommittedSession(ctx, newSID, caps)
			return "", err
		}
	}

	a.mu.Lock()
	a.openSessions[scopeKey] = newSID
	a.sessionToScope[newSID] = scopeKey
	a.touchOpenLocked(scopeKey)
	state = a.scopeStateLocked(scopeKey)
	prevSID, prevCWD := state.SessionID, state.CWD
	if resumable {
		state.SessionID = newSID
		state.CWD = remoteCWD
	} else {
		state.SessionID = ""
		state.CWD = ""
	}
	state.UpdatedAt = nowSeconds()
	a.applySessionControlsLocked(scopeKey, session, openSeq)
	if modelResp != nil {
		a.applySessionControlsLocked(scopeKey, modelResp, modelSeq)
	}
	a.sessionID = newSID
	a.connectedID = newSID
	if saveErr := a.saveLocked(); saveErr != nil {
		// 提交写盘失败回滚内存状态并关闭未提交远端会话
		delete(a.openSessions, scopeKey)
		delete(a.sessionToScope, newSID)
		state.SessionID = prevSID
		state.CWD = prevCWD
		a.mu.Unlock()
		a.closeUncommittedSession(ctx, newSID, caps)
		return "", saveErr
	}
	a.mu.Unlock()

	a.tracker.UpdateSession(scopeKey, a.ChatIDForScope(scopeKey), newSID)
	return newSID, nil
}

func (a *Agent) closeUncommittedSession(ctx context.Context, sessionID string, caps map[string]any) {
	if sessionID == "" {
		return
	}
	sessionCaps, _ := caps["sessionCapabilities"].(map[string]any)
	if _, ok := sessionCaps["close"]; ok && a.bridge.Connected() {
		timeout := a.cfg.ACPTimeoutSec
		if timeout > 2 {
			timeout = 2
		}
		if _, err := a.bridge.Request(ctx, "session/close", map[string]any{"sessionId": sessionID}, timeout); err == nil {
			return
		}
	}
	a.mu.Lock()
	a.unclosedRemoteSessions[sessionID] = struct{}{}
	a.mu.Unlock()
}

func (a *Agent) openSessionWithReplaySuppressed(ctx context.Context, cwd string, mount map[string]any, sessionID string) (map[string]any, int64, error) {
	a.mu.Lock()
	a.replaying[sessionID] = struct{}{}
	timeout := a.cfg.ACPTimeoutSec
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.replaying, sessionID)
		a.mu.Unlock()
	}()
	return a.bridge.OpenSessionWithMethodAndSeq(ctx, cwd, mount, sessionID, "load", timeout, nil)
}

func resolveResumeMethod(capabilities map[string]any) (string, bool) {
	sessionCaps, _ := capabilities["sessionCapabilities"].(map[string]any)
	if value, ok := sessionCaps["resume"]; ok && value != nil {
		return "resume", sessionLoadSupported(capabilities)
	}
	if sessionLoadSupported(capabilities) {
		return "load", true
	}
	return "", false
}

func sessionLoadSupported(capabilities map[string]any) bool {
	value, _ := capabilities["loadSession"].(bool)
	return value
}

func (a *Agent) touchOpenLocked(scopeKey string) {
	filtered := a.openOrder[:0]
	for _, existing := range a.openOrder {
		if existing != scopeKey {
			filtered = append(filtered, existing)
		}
	}
	a.openOrder = append(filtered, scopeKey)
}

func (a *Agent) pickEvictionCandidatesLocked(scopeKey string) []string {
	if !a.usesPerChatSessionsLocked() || a.remoteSessionLoadLocked() < a.cfg.MaxChatSessions {
		return nil
	}
	out := make([]string, 0)
	for _, candidate := range a.openOrder {
		if candidate == scopeKey {
			continue
		}
		if _, active := a.activeScopes[candidate]; active {
			continue
		}
		out = append(out, candidate)
		if a.remoteSessionLoadLocked()-len(out) < a.cfg.MaxChatSessions {
			break
		}
	}
	return out
}

func (a *Agent) clearScopeModeStateLocked(scopeKey string) {
	delete(a.rawModeMeta, scopeKey)
	delete(a.scopeChannelWireSeqs, scopeKey)
	delete(a.scopeChannelDirectRevs, scopeKey)
	a.tracker.ClearSessionControls(scopeKey)
}

func (a *Agent) ensureModeMetaLocked(scopeKey string) *rawScopeModeMeta {
	meta := a.rawModeMeta[scopeKey]
	if meta == nil {
		meta = &rawScopeModeMeta{}
		a.rawModeMeta[scopeKey] = meta
	}
	return meta
}

func (a *Agent) bumpChannelRevLocked(scopeKey string, channels []channelKey, wireSeq int64) {
	a.modeRevCounter++
	rev := a.modeRevCounter
	wireMap := a.scopeChannelWireSeqs[scopeKey]
	if wireMap == nil {
		wireMap = map[channelKey]int64{}
		a.scopeChannelWireSeqs[scopeKey] = wireMap
	}
	directMap := a.scopeChannelDirectRevs[scopeKey]
	if directMap == nil {
		directMap = map[channelKey]int64{}
		a.scopeChannelDirectRevs[scopeKey] = directMap
	}
	for _, ch := range channels {
		if wireSeq > 0 {
			if wireSeq > wireMap[ch] {
				wireMap[ch] = wireSeq
			}
		} else {
			directMap[ch] = rev
		}
	}
}

func (a *Agent) applySessionControlsLocked(scopeKey string, payload map[string]any, wireSeq int64) {
	if payload == nil {
		return
	}
	meta := a.ensureModeMetaLocked(scopeKey)
	var touched []channelKey
	topMode := strings.TrimSpace(stringValue(payload["currentModeId"]))
	if modes, ok := payload["modes"].(map[string]any); ok {
		cloned := cloneAnyMap(modes)
		if strings.TrimSpace(stringValue(cloned["currentModeId"])) == "" && topMode != "" {
			cloned["currentModeId"] = topMode
		}
		meta.modes = cloned
		if reported := strings.TrimSpace(stringValue(cloned["currentModeId"])); reported != "" {
			meta.currentModeID = reported
		}
		a.tracker.SetSessionModes(scopeKey, cloned)
		touched = append(touched, channelKey{kind: "mode"})
	} else if topMode != "" {
		meta.currentModeID = topMode
		if meta.modes != nil {
			meta.modes["currentModeId"] = topMode
		}
		a.tracker.UpdateCurrentMode(scopeKey, topMode)
		touched = append(touched, channelKey{kind: "mode"})
	}
	if options, ok := payload["configOptions"].([]any); ok {
		rawOpts := mapSliceFromAny(options)
		meta.configOptions = cloneMapSlice(rawOpts)
		a.tracker.SetSessionConfigOptions(scopeKey, rawOpts)
		touched = append(touched, channelKey{kind: "config_list"})
		for _, opt := range rawOpts {
			if oid := strings.TrimSpace(stringValue(opt["id"])); oid != "" {
				touched = append(touched, channelKey{kind: "config", id: oid})
			}
		}
	}
	if len(touched) > 0 {
		a.bumpChannelRevLocked(scopeKey, touched, wireSeq)
	}
}

func mapSliceFromAny(values []any) []map[string]any {
	out := make([]map[string]any, 0, len(values))
	for _, raw := range values {
		if item, ok := raw.(map[string]any); ok {
			out = append(out, item)
		}
	}
	return out
}

// selectModel 设置 ACP 模型选项（匹配 category == "model" 或 id == "model"）
func (a *Agent) selectModel(ctx context.Context, session map[string]any, sessionID string) (map[string]any, int64, error) {
	options, _ := session["configOptions"].([]any)
	modelID := ""
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		if option == nil {
			continue
		}
		if stringValue(option["category"]) == "model" || stringValue(option["id"]) == "model" {
			modelID = strings.TrimSpace(stringValue(option["id"]))
			if modelID != "" {
				break
			}
		}
	}
	if modelID == "" {
		return nil, 0, fmt.Errorf("外部 Agent 未提供 model 配置选项")
	}
	a.mu.Lock()
	timeout := a.cfg.ACPTimeoutSec
	a.mu.Unlock()
	raw, seq, err := a.bridge.RequestWithSeq(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID,
		"configId":  modelID,
		"value":     a.cfg.ACPModel,
	}, timeout, nil)
	if err != nil {
		return nil, seq, err
	}
	resp, _ := raw.(map[string]any)
	return resp, seq, nil
}

func (a *Agent) clearSessionToolStateLocked(sessionID string) {
	if sessionID == "" {
		return
	}
	delete(a.trackedToolCalls, sessionID)
	delete(a.trackedToolOrder, sessionID)
	delete(a.sessionWriteExecCalls, sessionID)
	delete(a.sessionExecCalls, sessionID)
	delete(a.sessionEvictedPathCalls, sessionID)
	delete(a.sessionSecurityEvicted, sessionID)
}

func (a *Agent) recordTrackedToolCallLocked(sessionID string, update map[string]any) {
	callID := strings.TrimSpace(stringValue(update["toolCallId"]))
	if sessionID == "" || callID == "" {
		return
	}
	byID := a.trackedToolCalls[sessionID]
	if byID == nil {
		byID = map[string]*trackedToolCall{}
		a.trackedToolCalls[sessionID] = byID
	}
	entry := byID[callID]
	if entry == nil {
		entry = &trackedToolCall{raw: map[string]any{}}
		byID[callID] = entry
		a.trackedToolOrder[sessionID] = append(a.trackedToolOrder[sessionID], callID)
		for len(a.trackedToolOrder[sessionID]) > maxTrackedToolCallsPerSession {
			evictedID := a.trackedToolOrder[sessionID][0]
			a.trackedToolOrder[sessionID] = a.trackedToolOrder[sessionID][1:]
			if evicted := byID[evictedID]; evicted != nil {
				if evicted.pathsUnknown || len(evicted.changedPaths) > 0 {
					a.markSecuritySetLocked(a.sessionEvictedPathCalls, sessionID, evictedID)
				}
			}
			delete(byID, evictedID)
		}
	}
	for _, key := range []string{"toolCallId", "title", "name", "toolName", "kind", "status", "rawInput", "locations", "content"} {
		if val, exists := update[key]; exists && val != nil {
			entry.raw[key] = val
		}
	}
	newPaths, newUnknown := extractChangedPathsRaw(update)
	if newUnknown || len(newPaths) > 0 {
		entry.changedPaths, entry.pathsUnknown = mergeChangedPaths(entry.changedPaths, entry.pathsUnknown, newPaths, newUnknown)
	}
	if hasWriteOrExecEvidence(update, nil, newUnknown) {
		entry.hasWriteExec = true
		a.markSecuritySetLocked(a.sessionWriteExecCalls, sessionID, callID)
	}
	if hasExecEvidence(update, nil) {
		entry.hasExec = true
		a.markSecuritySetLocked(a.sessionExecCalls, sessionID, callID)
	}
}

func (a *Agent) markSecuritySetLocked(store map[string]map[string]struct{}, sessionID, callID string) {
	set := store[sessionID]
	if set == nil {
		set = map[string]struct{}{}
		store[sessionID] = set
	}
	if _, exists := set[callID]; exists {
		return
	}
	if len(set) >= maxSecurityToolIDsPerSession {
		a.sessionSecurityEvicted[sessionID] = struct{}{}
		return
	}
	set[callID] = struct{}{}
}

func (a *Agent) enrichPermissionToolCallLocked(sessionID string, toolCall map[string]any) (map[string]any, []string, bool, bool, bool, bool) {
	merged := cloneAnyMap(toolCall)
	if merged == nil {
		merged = map[string]any{}
	}
	callID := strings.TrimSpace(stringValue(merged["toolCallId"]))
	_, securityEvicted := a.sessionSecurityEvicted[sessionID]

	paths, unknown := extractChangedPathsRaw(merged)
	hasProvidedPaths := unknown || len(paths) > 0
	hasPriorWriteExec := securityEvicted
	hasPriorExec := securityEvicted

	if callID != "" {
		if set := a.sessionWriteExecCalls[sessionID]; set != nil {
			if _, ok := set[callID]; ok {
				hasPriorWriteExec = true
			}
		}
		if set := a.sessionExecCalls[sessionID]; set != nil {
			if _, ok := set[callID]; ok {
				hasPriorExec = true
			}
		}
		if set := a.sessionEvictedPathCalls[sessionID]; set != nil {
			if _, ok := set[callID]; ok {
				unknown = true
				hasProvidedPaths = true
			}
		}
		if byID := a.trackedToolCalls[sessionID]; byID != nil {
			if tracked := byID[callID]; tracked != nil {
				for _, key := range []string{"title", "name", "toolName", "kind", "rawInput", "locations", "content"} {
					if _, exists := merged[key]; !exists {
						if prev, ok := tracked.raw[key]; ok {
							merged[key] = prev
						}
					}
				}
				if tracked.pathsUnknown || len(tracked.changedPaths) > 0 {
					paths, unknown = mergeChangedPaths(tracked.changedPaths, tracked.pathsUnknown, paths, unknown)
					hasProvidedPaths = true
				}
				if tracked.hasWriteExec {
					hasPriorWriteExec = true
				}
				if tracked.hasExec {
					hasPriorExec = true
				}
			}
		}
	}
	return merged, paths, unknown, hasProvidedPaths, hasPriorWriteExec, hasPriorExec
}

func isReplayParams(params map[string]any) bool {
	if meta, ok := params["_meta"].(map[string]any); ok {
		if replay, _ := meta["isReplay"].(bool); replay {
			return true
		}
	}
	return false
}

func (a *Agent) onUpdate(ctx context.Context, params map[string]any) {
	_ = ctx
	sessionID := stringValue(params["sessionId"])
	update, _ := params["update"].(map[string]any)
	if sessionID == "" || update == nil {
		return
	}
	wireSeq := a.bridge.ActiveUpdateSeq()
	a.mu.Lock()
	scopeKey := a.sessionToScope[sessionID]
	_, abandoned := a.abandonedSessions[sessionID]
	_, replayingSession := a.replaying[sessionID]
	a.mu.Unlock()
	if abandoned || scopeKey == "" {
		return
	}
	replaying := replayingSession || isReplayParams(params)
	kind := stringValue(update["sessionUpdate"])
	chatID := a.ChatIDForScope(scopeKey)

	// 回放期间静默同步控制面与计划/用量状态，不写入 rollout 也不重置看门狗
	if replaying {
		switch kind {
		case "plan":
			rawEntries, _ := update["entries"].([]any)
			_, _ = a.tracker.UpdatePlan(scopeKey, stringValue(update["planId"]), rawEntries)
		case "plan_update":
			a.applyPlanUpdate(scopeKey, update, false, chatID)
		case "plan_removed":
			_ = a.tracker.ClearPlan(scopeKey, stringValue(update["planId"]))
		case "usage_update":
			a.tracker.NoteUsage(scopeKey, update)
		case "current_mode_update":
			a.applyCurrentModeUpdate(scopeKey, update, wireSeq)
		case "config_option_update":
			a.applyConfigOptionUpdate(scopeKey, update, wireSeq)
		}
		return
	}

	switch kind {
	case "tool_call_content_chunk", "terminal_output_chunk", "terminal_update", "compaction_update", "compaction_summary_chunk":
		a.pulseActivity(scopeKey)
		a.tracker.NoteActivity(scopeKey, chatID)
	case "agent_message", "agent_message_chunk", "agent_thought", "agent_thought_chunk":
		a.pulseActivity(scopeKey)
		content := update["content"]
		text := extractBlockText(content)
		name := "assistant"
		isThought := kind == "agent_thought" || kind == "agent_thought_chunk"
		if isThought {
			name = "reasoning"
			a.tracker.NoteThought(scopeKey, text)
		}
		if text == "" {
			if block, ok := content.(map[string]any); ok && stringValue(block["type"]) == "image" {
				item := ContextItem{Type: "image", Name: name, Data: stringValue(block["data"]), MIMEType: stringValue(block["mimeType"])}
				record, err := a.recordForScope("step", scopeKey, chatID, []ContextItem{item})
				if err == nil {
					_ = a.history.Append(record)
				}
			}
			return
		}
		turnID := stringValue(update["messageId"])
		if turnID == "" {
			turnID = sessionID
		}
		record, err := a.recordForScope("step", scopeKey, chatID, []ContextItem{{
			Type:          "text",
			Name:          name,
			Text:          text,
			LogicalTurnID: turnID,
		}})
		if err == nil {
			if kind == "agent_message_chunk" || kind == "agent_thought_chunk" {
				streamKey := sessionID + ":" + name + ":" + turnID
				_ = a.history.AppendStreamChunk(streamKey, record)
			} else {
				_ = a.history.Append(record)
			}
		}
	case "tool_call", "tool_call_update":
		a.pulseActivity(scopeKey)
		a.mu.Lock()
		a.recordTrackedToolCallLocked(sessionID, update)
		a.mu.Unlock()
		status := stringValue(update["status"])
		if status == "" {
			status = "pending"
		}
		callID := strings.TrimSpace(stringValue(update["toolCallId"]))
		title := strings.TrimSpace(stringValue(update["title"]))
		if title == "" {
			title = strings.TrimSpace(stringValue(update["name"]))
		}
		if title == "" {
			title = callID
		}
		a.tracker.NoteToolUpdate(scopeKey, title, status, callID)
		item := ContextItem{
			Type:           "tool",
			ItemType:       "provider_activity",
			ActionType:     "tool",
			ProviderType:   "acp",
			CallID:         callID,
			Name:           status,
			Status:         status,
			Text:           title,
			ToolName:       title,
			DisplaySummary: title,
		}
		if kind == "tool_call" {
			item.DisplayKind = "tool_call"
			argsMap, _ := update["rawInput"].(map[string]any)
			item.ToolCall = map[string]any{
				"func_name": title,
				"args":      argsMap,
			}
		} else {
			item.DisplayKind = "tool_result"
			if status == "completed" || status == "failed" {
				okVal := status == "completed"
				item.Success = &okVal
			}
			if rawOut, exists := update["rawOutput"]; exists && rawOut != nil {
				item.Output = boundToolOutput(rawOut, maxPersistedToolOutputBytes)
			} else if content, exists := update["content"]; exists && content != nil {
				item.Output = boundToolOutput(content, maxPersistedToolOutputBytes)
			}
		}
		record, err := a.recordForScope("step", scopeKey, chatID, []ContextItem{item})
		if err == nil {
			_ = a.history.Append(record)
		}
	case "plan":
		rawEntries, _ := update["entries"].([]any)
		merged, changed := a.tracker.UpdatePlan(scopeKey, stringValue(update["planId"]), rawEntries)
		if changed {
			a.pulseActivity(scopeKey)
			a.recordPlanChange(scopeKey, chatID, merged)
		}
	case "plan_update":
		a.applyPlanUpdate(scopeKey, update, true, chatID)
	case "plan_removed":
		if a.tracker.ClearPlan(scopeKey, stringValue(update["planId"])) {
			a.pulseActivity(scopeKey)
		}
	case "usage_update":
		a.tracker.NoteUsage(scopeKey, update)
	case "current_mode_update":
		a.applyCurrentModeUpdate(scopeKey, update, wireSeq)
	case "config_option_update":
		a.applyConfigOptionUpdate(scopeKey, update, wireSeq)
	}
}

func (a *Agent) applyPlanUpdate(scopeKey string, update map[string]any, live bool, chatID string) {
	plan, _ := update["plan"].(map[string]any)
	planID := stringValue(update["planId"])
	if plan != nil && strings.TrimSpace(stringValue(plan["planId"])) != "" {
		planID = stringValue(plan["planId"])
	}
	var merged []map[string]any
	var changed bool
	if plan != nil && stringValue(plan["type"]) == "markdown" {
		md := stringValue(plan["markdown"])
		if md == "" {
			md = stringValue(plan["content"])
		}
		merged, changed = a.tracker.UpdatePlanMarkdown(scopeKey, planID, md)
	} else if plan != nil {
		rawEntries, _ := plan["entries"].([]any)
		merged, changed = a.tracker.UpdatePlan(scopeKey, planID, rawEntries)
	} else if rawEntries, ok := update["entries"].([]any); ok {
		merged, changed = a.tracker.UpdatePlan(scopeKey, planID, rawEntries)
	}
	if live && changed {
		a.pulseActivity(scopeKey)
		a.recordPlanChange(scopeKey, chatID, merged)
	}
}

func (a *Agent) recordPlanChange(scopeKey, chatID string, entries []map[string]any) {
	if len(entries) == 0 {
		return
	}
	doneCount := 0
	for _, e := range entries {
		if stringValue(e["status"]) == "completed" {
			doneCount++
		}
	}
	summary := fmt.Sprintf("%d/%d", doneCount, len(entries))
	item := ContextItem{
		Type:           "plan",
		ItemType:       "provider_activity",
		ActionType:     "plan",
		DisplayKind:    "plan",
		ProviderType:   "acp",
		DisplaySummary: summary,
		Text:           "执行计划 " + summary,
		PlanEntries:    entries,
	}
	record, err := a.recordForScope("step", scopeKey, chatID, []ContextItem{item})
	if err == nil {
		_ = a.history.Append(record)
	}
}

func (a *Agent) applyCurrentModeUpdate(scopeKey string, update map[string]any, wireSeq int64) {
	modeID := strings.TrimSpace(stringValue(update["currentModeId"]))
	if modeID == "" {
		return
	}
	a.mu.Lock()
	meta := a.ensureModeMetaLocked(scopeKey)
	meta.currentModeID = modeID
	if meta.modes != nil {
		meta.modes["currentModeId"] = modeID
	} else {
		meta.modes = map[string]any{"currentModeId": modeID, "availableModes": []any{}}
	}
	a.tracker.UpdateCurrentMode(scopeKey, modeID)
	a.bumpChannelRevLocked(scopeKey, []channelKey{{kind: "mode"}}, wireSeq)
	a.mu.Unlock()
}

func (a *Agent) applyConfigOptionUpdate(scopeKey string, update map[string]any, wireSeq int64) {
	options, ok := update["configOptions"].([]any)
	if !ok {
		return
	}
	rawOpts := mapSliceFromAny(options)
	a.mu.Lock()
	meta := a.ensureModeMetaLocked(scopeKey)
	meta.configOptions = cloneMapSlice(rawOpts)
	a.tracker.SetSessionConfigOptions(scopeKey, rawOpts)
	touched := []channelKey{{kind: "config_list"}}
	for _, opt := range rawOpts {
		if oid := strings.TrimSpace(stringValue(opt["id"])); oid != "" {
			touched = append(touched, channelKey{kind: "config", id: oid})
		}
	}
	a.bumpChannelRevLocked(scopeKey, touched, wireSeq)
	a.mu.Unlock()
}

func extractBlockText(content any) string {
	switch value := content.(type) {
	case map[string]any:
		if stringValue(value["type"]) == "text" {
			return stringValue(value["text"])
		}
	case []any:
		var builder strings.Builder
		for _, raw := range value {
			block, _ := raw.(map[string]any)
			if block != nil && stringValue(block["type"]) == "text" {
				builder.WriteString(stringValue(block["text"]))
			}
		}
		return builder.String()
	}
	return ""
}

func (a *Agent) recordForScope(kind, scopeKey, chatID string, items []ContextItem) (HistoryRecord, error) {
	record, err := NewRecord(kind, "", items, a.history)
	if err != nil {
		return HistoryRecord{}, err
	}
	record.ScopeKey = scopeKey
	if chatID != "" {
		record.ChatID = chatID
	}
	return record, nil
}

func (a *Agent) pulseActivity(scopeKey string) {
	a.mu.Lock()
	channel := a.activity[scopeKey]
	a.mu.Unlock()
	if channel != nil {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}

// RunTurn 兼容旧调用：选择可运行批次并执行
func (a *Agent) RunTurn(ctx context.Context) (*TurnResult, error) {
	scopeKey, batch := a.SelectNextBatch(nil, nil)
	if scopeKey == "" || len(batch) == 0 {
		return &TurnResult{StopReason: "empty"}, nil
	}
	if err := a.RunBatch(ctx, scopeKey, batch); err != nil {
		return nil, err
	}
	return &TurnResult{StopReason: "end_turn"}, nil
}

// TurnResult 对齐 session/prompt 的 stopReason
type TurnResult struct {
	StopReason string
}

// RunBatch 执行指定会话的一批任务
func (a *Agent) RunBatch(ctx context.Context, scopeKey string, batch []HistoryRecord) error {
	if len(batch) == 0 {
		return nil
	}
	token, cancelSignal := a.beginScopeTurn(scopeKey)
	defer a.finishScopeTurn(scopeKey, token, cancelSignal)

	if err := a.drainUncertainPending(scopeKey); err != nil {
		return err
	}
	batch = a.liveBatch(batch)
	if len(batch) == 0 {
		return nil
	}
	origin := strings.TrimSpace(batch[0].ReplyTo)
	sessionID, err := a.ConnectScope(ctx, scopeKey)
	if err != nil {
		return err
	}

	a.mu.Lock()
	state := a.scopeStateLocked(scopeKey)
	a.mu.Unlock()
	policy := ""
	if a.runtime != nil {
		policy = a.runtime.Policy()
	}
	policyHash := sha256Hex(policy)

	allItems := make([]ContextItem, 0)
	ids := make([]string, 0, len(batch))
	for _, record := range batch {
		ids = append(ids, record.ID)
		allItems = append(allItems, record.Items...)
	}
	items, err := a.history.Unpack(allItems)
	if err != nil {
		return err
	}
	contextText := ""
	if a.runtime != nil {
		contextText, err = a.runtime.ContextText(a.cwd)
		if err != nil {
			return err
		}
	}
	a.mu.Lock()
	imageCapable := promptImageSupported(a.capabilities)
	needsPolicy := state.Policy != policyHash && policy != ""
	a.mu.Unlock()
	var prompt []any
	if needsPolicy {
		prompt = append(prompt, map[string]any{"type": "text", "text": policy})
	}
	if contextText != "" {
		prompt = append(prompt, map[string]any{"type": "text", "text": contextText})
	}
	for _, item := range items {
		switch item.Type {
		case "image":
			if !imageCapable {
				return fmt.Errorf("ACP 当前模型路由未声明图片输入能力，任务保留在队列中")
			}
			prompt = append(prompt, map[string]any{"type": "image", "data": item.Data, "mimeType": item.MIMEType})
		default:
			if item.Text != "" {
				prompt = append(prompt, map[string]any{"type": "text", "text": item.Text})
			}
		}
	}

	a.mu.Lock()
	liveIDs := map[string]struct{}{}
	for _, record := range a.state.Inbox {
		liveIDs[record.ID] = struct{}{}
	}
	remaining := make([]HistoryRecord, 0, len(batch))
	for _, record := range batch {
		if _, ok := liveIDs[record.ID]; ok {
			if record.ScopeKey == "" {
				record.ScopeKey = scopeKey
			}
			if origin != "" && record.ChatID == "" {
				record.ChatID = origin
			}
			remaining = append(remaining, record)
		}
	}
	if len(remaining) == 0 {
		a.mu.Unlock()
		return nil
	}
	batch = remaining
	ids = ids[:0]
	for _, record := range batch {
		ids = append(ids, record.ID)
	}
	claimed := map[string]struct{}{}
	for _, id := range ids {
		claimed[id] = struct{}{}
	}
	inbox := a.state.Inbox[:0]
	for _, record := range a.state.Inbox {
		if _, drop := claimed[record.ID]; !drop {
			inbox = append(inbox, record)
		}
	}
	a.state.Inbox = inbox
	backend := a.backendLocked()
	backend.PendingTurns[scopeKey] = &PendingTurn{InputIDs: append([]string(nil), ids...), ChatID: origin, Token: token}
	_ = a.saveLocked()
	a.mu.Unlock()

	if err := a.history.Append(batch...); err != nil {
		return err
	}
	a.tracker.MarkRunning(scopeKey, origin, ids, sessionID)

	activity := make(chan struct{}, 1)
	a.mu.Lock()
	a.activity[scopeKey] = activity
	a.mu.Unlock()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	resultCh := make(chan promptResult, 1)
	go func() {
		raw, requestErr := a.bridge.Request(reqCtx, "session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    prompt,
		}, 0)
		resultCh <- promptResult{result: raw, err: requestErr}
	}()

	result, timeoutReason := a.awaitPrompt(ctx, scopeKey, resultCh, activity)
	_ = a.history.Flush()
	if timeoutReason != "" {
		a.cancelScopePermissions(scopeKey)
		a.cancelAndAwaitPrompt(scopeKey, sessionID, resultCh, cancelReq)
		a.mu.Lock()
		state = a.scopeStateLocked(scopeKey)
		state.StopReason = "timeout"
		delete(backend.PendingTurns, scopeKey)
		_ = a.saveLocked()
		a.mu.Unlock()
		timeoutError := timeoutErrorMessage(timeoutReason, a.cfg)
		a.tracker.MarkFinished(scopeKey, ids, TaskTimedOut, "timeout", timeoutError)
		return &TurnError{Message: timeoutError, ReplyTargets: replyTargets(batch), ScopeKey: scopeKey}
	}
	if ctx.Err() != nil {
		a.cancelScopePermissions(scopeKey)
		a.cancelAndAwaitPrompt(scopeKey, sessionID, resultCh, cancelReq)
		a.mu.Lock()
		state = a.scopeStateLocked(scopeKey)
		state.StopReason = "cancelled"
		delete(backend.PendingTurns, scopeKey)
		_ = a.saveLocked()
		a.mu.Unlock()
		a.tracker.MarkFinished(scopeKey, ids, TaskCancelled, "cancelled", "任务已取消")
		return ctx.Err()
	}
	if result.err != nil {
		cancelReq()
		a.cancelScopePermissions(scopeKey)
		a.mu.Lock()
		state = a.scopeStateLocked(scopeKey)
		state.StopReason = "error"
		delete(backend.PendingTurns, scopeKey)
		_ = a.saveLocked()
		a.mu.Unlock()
		a.tracker.MarkFinished(scopeKey, ids, TaskFailed, "error", result.err.Error())
		return &TurnError{Message: result.err.Error(), ReplyTargets: replyTargets(batch), ScopeKey: scopeKey, Err: result.err}
	}
	cancelReq()
	payload, _ := result.result.(map[string]any)
	stopReason := stringValue(payload["stopReason"])
	a.mu.Lock()
	state = a.scopeStateLocked(scopeKey)
	state.Policy = policyHash
	state.StopReason = stopReason
	state.UpdatedAt = nowSeconds()
	delete(backend.PendingTurns, scopeKey)
	_ = a.saveLocked()
	a.mu.Unlock()
	if stopReason != "end_turn" {
		stopError := fmt.Sprintf("外接 Agent 未正常完成：%s，已有输出已保留，原任务不会自动重发", stopReason)
		a.tracker.MarkFinished(scopeKey, ids, TaskFailed, stopReason, stopError)
		return &TurnError{Message: stopError, ReplyTargets: replyTargets(batch), ScopeKey: scopeKey}
	}
	a.tracker.MarkFinished(scopeKey, ids, TaskCompleted, "end_turn", "")
	return nil
}

// cancelAndAwaitPrompt 发送 session/cancel 并等待对端确认 stopReason==cancelled；超时则摘除孤立会话
func (a *Agent) cancelAndAwaitPrompt(scopeKey, sessionID string, resultCh <-chan promptResult, cancelReq context.CancelFunc) (bool, bool) {
	a.notifyCancel(sessionID)
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case rep := <-resultCh:
		cancelReq()
		if rep.err == nil {
			if m, ok := rep.result.(map[string]any); ok && stringValue(m["stopReason"]) == "cancelled" {
				return true, false
			}
		}
		return true, false
	case <-timer.C:
		cancelReq()
		a.detachAbandonedSession(scopeKey, sessionID)
		return false, true
	}
}

func (a *Agent) detachAbandonedSession(scopeKey, sessionID string) {
	if sessionID == "" {
		return
	}
	a.mu.Lock()
	if a.openSessions[scopeKey] == sessionID {
		delete(a.openSessions, scopeKey)
	}
	delete(a.sessionToScope, sessionID)
	a.abandonedSessions[sessionID] = struct{}{}
	a.unclosedRemoteSessions[sessionID] = struct{}{}
	a.clearSessionToolStateLocked(sessionID)
	a.clearScopeModeStateLocked(scopeKey)
	a.mu.Unlock()
}

func (a *Agent) beginScopeTurn(scopeKey string) (string, chan struct{}) {
	token := randomRecordID()
	signal := make(chan struct{})
	a.mu.Lock()
	if existing := a.turnCancelSignals[scopeKey]; existing != nil {
		close(existing)
	}
	a.scopeTokens[scopeKey] = token
	a.lastScopeTokens[scopeKey] = token
	a.turnCancelSignals[scopeKey] = signal
	a.activeScopes[scopeKey] = struct{}{}
	a.mu.Unlock()
	return token, signal
}

func (a *Agent) finishScopeTurn(scopeKey, token string, signal chan struct{}) {
	a.cancelScopePermissions(scopeKey)
	a.mu.Lock()
	delete(a.activeScopes, scopeKey)
	delete(a.activity, scopeKey)
	delete(a.turnApprovalNotified, token)
	if a.scopeTokens[scopeKey] == token {
		delete(a.scopeTokens, scopeKey)
	}
	if a.turnCancelSignals[scopeKey] == signal {
		delete(a.turnCancelSignals, scopeKey)
	}
	a.mu.Unlock()
}

func (a *Agent) drainUncertainPending(scopeKey string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	backend := a.backendLocked()
	pending := backend.PendingTurns[scopeKey]
	if pending == nil {
		return nil
	}
	delete(backend.PendingTurns, scopeKey)
	uncertain := map[string]struct{}{}
	for _, id := range pending.InputIDs {
		uncertain[id] = struct{}{}
	}
	if len(uncertain) == 0 {
		return nil
	}
	kept := a.state.Inbox[:0]
	for _, record := range a.state.Inbox {
		if _, drop := uncertain[record.ID]; !drop {
			kept = append(kept, record)
		}
	}
	a.state.Inbox = kept
	warning, err := a.recordForScope("step", scopeKey, a.ChatIDForScope(scopeKey), []ContextItem{{Type: "text", Name: "system", Text: "上次 ACP 回合在进程中断前未确认结束，执行结果未知，未重发原任务。请检查外部会话及原桌面操作 ID。"}})
	if err != nil {
		return err
	}
	_ = a.history.Append(warning)
	for id := range uncertain {
		a.tracker.MarkQueuedCancelled(id)
	}
	return a.saveLocked()
}

func (a *Agent) liveBatch(batch []HistoryRecord) []HistoryRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	live := map[string]struct{}{}
	for _, record := range a.state.Inbox {
		live[record.ID] = struct{}{}
	}
	out := make([]HistoryRecord, 0, len(batch))
	for _, record := range batch {
		if _, ok := live[record.ID]; ok {
			out = append(out, record)
		}
	}
	return out
}

// awaitPrompt 等待单轮完成，同时监测总超时、无进展超时和审批等待超时
func (a *Agent) awaitPrompt(ctx context.Context, scopeKey string, resultCh <-chan promptResult, activity <-chan struct{}) (promptResult, string) {
	a.mu.Lock()
	turnTimeout := a.cfg.TurnTimeoutSec
	idleTimeout := a.cfg.IdleTimeoutSec
	approvalTimeout := a.cfg.ApprovalTimeoutSec
	a.mu.Unlock()
	if turnTimeout <= 0 && idleTimeout <= 0 && approvalTimeout <= 0 {
		select {
		case result := <-resultCh:
			return result, ""
		case <-ctx.Done():
			return promptResult{err: ctx.Err()}, ""
		}
	}
	remainingTurn := turnTimeout
	remainingIdle := idleTimeout
	remainingApproval := approvalTimeout
	turnEnabled := turnTimeout > 0
	idleEnabled := idleTimeout > 0
	approvalEnabled := approvalTimeout > 0
	for {
		pausedBefore := a.tracker.HasPendingPermissions(scopeKey)
		var step time.Duration
		if pausedBefore {
			if approvalEnabled && remainingApproval <= 0 {
				return promptResult{}, "approval"
			}
			if idleEnabled {
				remainingIdle = idleTimeout
			}
			step = 500 * time.Millisecond
			if approvalEnabled && remainingApproval < 0.5 {
				step = time.Duration(remainingApproval * float64(time.Second))
			}
		} else {
			if turnEnabled && remainingTurn <= 0 {
				return promptResult{}, "turn"
			}
			if idleEnabled && remainingIdle <= 0 {
				return promptResult{}, "idle"
			}
			step = 500 * time.Millisecond
			if turnEnabled && remainingTurn < 0.5 {
				step = time.Duration(remainingTurn * float64(time.Second))
			}
			if idleEnabled && remainingIdle < 0.5 {
				candidate := time.Duration(remainingIdle * float64(time.Second))
				if candidate < step {
					step = candidate
				}
			}
		}
		if step <= 0 {
			step = time.Millisecond
		}
		started := time.Now()
		timer := time.NewTimer(step)
		activityFired := false
		select {
		case result := <-resultCh:
			timer.Stop()
			return result, ""
		case <-ctx.Done():
			timer.Stop()
			return promptResult{err: ctx.Err()}, ""
		case <-activity:
			timer.Stop()
			activityFired = true
		case <-timer.C:
		}
		elapsed := time.Since(started).Seconds()
		pausedAfter := a.tracker.HasPendingPermissions(scopeKey)
		if !pausedBefore {
			if turnEnabled {
				remainingTurn -= elapsed
			}
			if pausedAfter {
				if idleEnabled {
					remainingIdle = idleTimeout
				}
			} else if idleEnabled {
				remainingIdle -= elapsed
			}
		} else {
			if approvalEnabled {
				remainingApproval -= elapsed
			}
			if idleEnabled {
				remainingIdle = idleTimeout
			}
		}
		if pausedBefore && approvalEnabled && remainingApproval <= 0 {
			return promptResult{}, "approval"
		}
		if !pausedBefore && turnEnabled && remainingTurn <= 0 {
			return promptResult{}, "turn"
		}
		if activityFired && idleEnabled {
			remainingIdle = idleTimeout
			continue
		}
		if !pausedAfter {
			if turnEnabled && remainingTurn <= 0.01 {
				return promptResult{}, "turn"
			}
			if idleEnabled && remainingIdle <= 0.01 {
				return promptResult{}, "idle"
			}
		}
	}
}

func timeoutErrorMessage(reason string, cfg Config) string {
	switch reason {
	case "approval":
		return fmt.Sprintf("等待 WebUI 权限审批超过 %g s 超时，已发送 session/cancel 中止本轮任务并释放队列槽位", cfg.ApprovalTimeoutSec)
	case "idle":
		return fmt.Sprintf("外接 Agent 连续无真实进展超过 %g s，已发送 session/cancel 中止本轮任务", cfg.IdleTimeoutSec)
	default:
		return fmt.Sprintf("外接 Agent 单轮执行超过 %g s 超时，已发送 session/cancel 中止本轮任务", cfg.TurnTimeoutSec)
	}
}

func (a *Agent) notifyCancel(sessionID string) {
	if sessionID == "" {
		return
	}
	_ = a.bridge.Notify(context.Background(), "session/cancel", map[string]any{"sessionId": sessionID})
}

// CancelTurn 通知指定会话取消当前回合
func (a *Agent) CancelTurn(scopeKey string) {
	a.mu.Lock()
	sessionID := a.openSessions[scopeKey]
	signal := a.turnCancelSignals[scopeKey]
	a.mu.Unlock()
	if signal != nil {
		select {
		case <-signal:
		default:
			close(signal)
		}
	}
	a.cancelScopePermissions(scopeKey)
	a.notifyCancel(sessionID)
}

func (a *Agent) makePermissionWriteGuard(params map[string]any) func(result map[string]any) bool {
	sessionID := strings.TrimSpace(stringValue(params["sessionId"]))
	a.mu.Lock()
	expectedScope := a.sessionToScope[sessionID]
	expectedToken := ""
	if expectedScope != "" {
		expectedToken = a.scopeTokens[expectedScope]
	}
	a.mu.Unlock()
	return func(result map[string]any) bool {
		if expectedScope == "" || expectedToken == "" {
			return false
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.openSessions[expectedScope] != sessionID {
			return false
		}
		if a.scopeTokens[expectedScope] != expectedToken {
			return false
		}
		return true
	}
}

func (a *Agent) makePermissionDeliveryFailureHandler(params map[string]any) func(reason string) {
	sessionID := strings.TrimSpace(stringValue(params["sessionId"]))
	a.mu.Lock()
	expectedScope := a.sessionToScope[sessionID]
	expectedToken := ""
	if expectedScope != "" {
		expectedToken = a.scopeTokens[expectedScope]
	}
	a.mu.Unlock()
	return func(reason string) {
		if expectedScope == "" || expectedToken == "" {
			return
		}
		a.mu.Lock()
		stillSame := a.openSessions[expectedScope] == sessionID && a.scopeTokens[expectedScope] == expectedToken
		a.mu.Unlock()
		if !stillSame {
			return
		}
		zap.L().Warn("ACP 权限响应投递失败，摘除对应会话",
			zap.String("scope_key", expectedScope),
			zap.String("session_id", sessionID),
			zap.String("reason", reason))
		a.detachAbandonedSession(expectedScope, sessionID)
		a.CancelTurn(expectedScope)
	}
}

// handleServerRequest 处理外部 Agent 请求；仅权限审批交由 Go 侧策略
func (a *Agent) handleServerRequest(ctx context.Context, method string, params map[string]any) (map[string]any, bool) {
	if method != "session/request_permission" {
		return nil, false
	}
	return a.handlePermissionRequest(ctx, params), true
}

func (a *Agent) isPermissionStaleLocked(scopeKey, sessionID, token string) bool {
	if scopeKey == "" || token == "" {
		return true
	}
	if a.openSessions[scopeKey] != sessionID {
		return true
	}
	if a.scopeTokens[scopeKey] != token {
		return true
	}
	return false
}

func (a *Agent) handlePermissionRequest(ctx context.Context, params map[string]any) map[string]any {
	sessionID := strings.TrimSpace(stringValue(params["sessionId"]))
	optionsRaw, _ := params["options"].([]any)
	rawToolCall, _ := params["toolCall"].(map[string]any)
	subject, _ := params["subject"].(map[string]any)

	a.mu.Lock()
	scopeKey := a.sessionToScope[sessionID]
	token := ""
	chatID := ""
	if scopeKey != "" {
		token = a.scopeTokens[scopeKey]
		if pending := a.backendLocked().PendingTurns[scopeKey]; pending != nil {
			chatID = pending.ChatID
		}
	}
	policy := a.cfg.PermissionPolicy
	cwd := a.cwd
	remoteWorkspace := strings.TrimSpace(a.cfg.ACPRemoteCwd) != ""
	approvalTimeout := a.cfg.ApprovalTimeoutSec
	if a.isPermissionStaleLocked(scopeKey, sessionID, token) {
		a.mu.Unlock()
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
	toolCall, trackedPaths, trackedUnknown, hasProvidedPaths, hasPriorWriteExec, hasPriorExec := a.enrichPermissionToolCallLocked(sessionID, rawToolCall)
	a.mu.Unlock()

	disposition, changedPaths, pathsUnknown, withinPtr := evaluatePermissionPolicy(policy, toolCall, policyEvalOptions{
		Subject:           subject,
		HasProvidedPaths:  hasProvidedPaths,
		ChangedPaths:      trackedPaths,
		PathsUnknown:      trackedUnknown,
		CWD:               cwd,
		RemoteWorkspace:   remoteWorkspace,
		HasPriorWriteExec: hasPriorWriteExec,
		HasPriorExec:      hasPriorExec,
	})
	if disposition == PermissionDispositionAllow {
		response, _ := selectPermissionOption(optionsRaw, PermissionAllowOnce)
		return response
	}
	if disposition == PermissionDispositionDeny {
		response, _ := selectPermissionOption(optionsRaw, PermissionRejectOnce)
		return response
	}

	options := mapSliceFromAny(optionsRaw)
	requestID := randomRecordID()
	title := permissionTitle(toolCall)
	waiter := &permissionWaiter{
		requestID: requestID,
		scopeKey:  scopeKey,
		sessionID: sessionID,
		chatID:    chatID,
		turnToken: token,
		options:   options,
		ch:        make(chan permissionResolution, 1),
	}
	a.mu.Lock()
	if a.isPermissionStaleLocked(scopeKey, sessionID, token) {
		a.mu.Unlock()
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
	a.permissionSeq++
	a.permissionWaiters[requestID] = waiter
	shouldNotifyIM := false
	if chatID != "" {
		if _, notified := a.turnApprovalNotified[token]; !notified {
			a.turnApprovalNotified[token] = struct{}{}
			shouldNotifyIM = true
		}
	}
	a.mu.Unlock()

	a.tracker.AddPendingPermission(PendingPermissionRecord{
		RequestID:       requestID,
		ScopeKey:        scopeKey,
		ChatID:          chatID,
		SessionID:       sessionID,
		ToolCallID:      strings.TrimSpace(stringValue(toolCall["toolCallId"])),
		ToolKind:        resolveToolKind(toolCall, subject),
		Title:           title,
		Detail:          permissionDetail(toolCall, params),
		ChangedPaths:    changedPaths,
		PathsUnknown:    pathsUnknown,
		WithinWorkspace: withinPtr,
		Options:         options,
	})
	a.pulseActivity(scopeKey)

	if shouldNotifyIM && a.runtime != nil {
		go a.sendApprovalPendingNotice(requestID, scopeKey, sessionID, token, chatID, title, approvalTimeout)
	}

	select {
	case resolution := <-waiter.ch:
		a.mu.Lock()
		delete(a.permissionWaiters, requestID)
		stale := a.isPermissionStaleLocked(scopeKey, sessionID, token)
		a.mu.Unlock()
		a.tracker.RemovePendingPermission(requestID)
		if !a.tracker.HasPendingPermissions(scopeKey) {
			a.mu.Lock()
			delete(a.turnApprovalNotified, token)
			a.mu.Unlock()
		}
		a.pulseActivity(scopeKey)
		if stale || resolution.decision == "" {
			return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		}
		if resolution.optionID != "" {
			return selectedPermissionOutcome(resolution.optionID)
		}
		response, _ := selectPermissionOption(optionsRaw, resolution.decision)
		return response
	case <-ctx.Done():
		a.mu.Lock()
		delete(a.permissionWaiters, requestID)
		a.mu.Unlock()
		a.tracker.RemovePendingPermission(requestID)
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
}

func (a *Agent) sendApprovalPendingNotice(requestID, scopeKey, sessionID, token, chatID, title string, timeoutSec float64) {
	a.mu.Lock()
	if a.isPermissionStaleLocked(scopeKey, sessionID, token) {
		a.mu.Unlock()
		return
	}
	_, stillWaiting := a.permissionWaiters[requestID]
	a.mu.Unlock()
	if !stillWaiting {
		fallbackTitle := a.tracker.NextPendingPermissionTitle(scopeKey)
		if fallbackTitle == "" {
			return
		}
		title = fallbackTitle
	}
	a.runtime.NotifyApprovalPending(chatID, title, timeoutSec)
}

// ResolvePermission 响应 WebUI 审批（同步移除待审批并脉冲活动）
func (a *Agent) ResolvePermission(requestID, decision, optionID string) (map[string]any, error) {
	decision, err := parsePermissionDecision(decision)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidOperation, err.Error())
	}
	a.mu.Lock()
	waiter := a.permissionWaiters[requestID]
	a.mu.Unlock()
	if waiter == nil {
		return nil, fmt.Errorf("%w: 该权限审批请求不存在或已处理。", ErrInvalidOperation)
	}
	if optionID != "" {
		found := false
		for _, option := range waiter.options {
			if optID, _ := option["optionId"].(string); optID == optionID {
				found = true
				if stringValue(option["kind"]) != decision {
					return nil, fmt.Errorf("%w: 权限审批选项 %s 的类型（%s）与提交决策 %s 不一致。", ErrInvalidOperation, optionID, stringValue(option["kind"]), decision)
				}
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: 权限审批选项不存在于当前请求：%s", ErrInvalidOperation, optionID)
		}
	}
	select {
	case waiter.ch <- permissionResolution{decision: decision, optionID: optionID}:
	default:
		return nil, fmt.Errorf("%w: 该权限审批请求已完成。", ErrInvalidOperation)
	}
	a.tracker.RemovePendingPermission(requestID)
	a.pulseActivity(waiter.scopeKey)
	return map[string]any{
		"resolved":   true,
		"request_id": requestID,
		"decision":   decision,
		"option_id":  optionID,
		"scope_key":  waiter.scopeKey,
		"chat_id":    waiter.chatID,
	}, nil
}

func (a *Agent) cancelScopePermissions(scopeKey string) {
	a.mu.Lock()
	waiters := make([]*permissionWaiter, 0)
	for id, waiter := range a.permissionWaiters {
		if waiter.scopeKey == scopeKey {
			waiters = append(waiters, waiter)
			delete(a.permissionWaiters, id)
		}
	}
	a.mu.Unlock()
	for _, waiter := range waiters {
		select {
		case waiter.ch <- permissionResolution{}:
		default:
		}
		a.tracker.RemovePendingPermission(waiter.requestID)
	}
}

// ResetScope 关闭并清除指定会话，下次请求重新建会话
func (a *Agent) ResetScope(ctx context.Context, scopeKey string) (map[string]any, error) {
	if strings.TrimSpace(scopeKey) == "" {
		if a.UsesPerChatSessions() {
			scopeKey = DirectScopeKey
		} else {
			scopeKey = SharedScopeKey
		}
	}
	a.cancelScopePermissions(scopeKey)
	a.mu.Lock()
	previousSessionID := a.openSessions[scopeKey]
	if previousSessionID == "" {
		previousSessionID = strings.TrimSpace(a.scopeStateLocked(scopeKey).SessionID)
	}
	a.mu.Unlock()
	_, err := a.closeOpenSession(ctx, scopeKey, true)
	if err != nil {
		return nil, err
	}
	a.tracker.ClearScope(scopeKey)
	return map[string]any{
		"reset":               true,
		"scope_key":           scopeKey,
		"chat_id":             a.ChatIDForScope(scopeKey),
		"previous_session_id": optionalString(previousSessionID),
	}, nil
}

// closeOpenSession 关闭已打开会话；返回远端是否确认关闭
func (a *Agent) closeOpenSession(ctx context.Context, scopeKey string, reset bool) (bool, error) {
	a.mu.Lock()
	sessionID := a.openSessions[scopeKey]
	caps := a.capabilities
	resumable := false
	if caps != nil {
		m, _ := resolveResumeMethod(caps)
		resumable = m != ""
	}
	timeout := a.cfg.ACPTimeoutSec
	if timeout > 2 {
		timeout = 2
	}
	delete(a.openSessions, scopeKey)
	if sessionID != "" {
		delete(a.sessionToScope, sessionID)
		a.clearSessionToolStateLocked(sessionID)
	}
	a.clearScopeModeStateLocked(scopeKey)
	if a.sessionID == sessionID {
		a.sessionID = ""
		for index := len(a.openOrder) - 1; index >= 0; index-- {
			candidate := a.openOrder[index]
			if sid := a.openSessions[candidate]; sid != "" {
				a.sessionID = sid
				break
			}
		}
	}
	if reset || !resumable {
		state := a.scopeStateLocked(scopeKey)
		state.SessionID = ""
		state.CWD = ""
		state.Policy = ""
		state.StopReason = ""
		state.UpdatedAt = nowSeconds()
	}
	_ = a.saveLocked()
	a.mu.Unlock()
	if sessionID == "" {
		return true, nil
	}
	sessionCaps, _ := caps["sessionCapabilities"].(map[string]any)
	if _, ok := sessionCaps["close"]; ok && a.bridge.Connected() {
		if _, err := a.bridge.Request(ctx, "session/close", map[string]any{"sessionId": sessionID}, timeout); err == nil {
			return true, nil
		}
	}
	a.mu.Lock()
	a.unclosedRemoteSessions[sessionID] = struct{}{}
	a.mu.Unlock()
	return false, nil
}

func (a *Agent) isChannelFreshLocked(scopeKey string, ch channelKey, respWireSeq int64, preDirect map[channelKey]int64) bool {
	if respWireSeq <= 0 {
		return true
	}
	liveWire := a.scopeChannelWireSeqs[scopeKey][ch]
	liveDirect := a.scopeChannelDirectRevs[scopeKey][ch]
	return liveWire <= respWireSeq && liveDirect == preDirect[ch]
}

func (a *Agent) applyFullConfigOptionsWithFreshnessLocked(scopeKey string, rawOpts []map[string]any, isFresh func(channelKey) bool) ([]map[string]any, []channelKey) {
	if isFresh == nil {
		meta := a.ensureModeMetaLocked(scopeKey)
		meta.configOptions = cloneMapSlice(rawOpts)
		synced := a.tracker.SetSessionConfigOptions(scopeKey, rawOpts)
		touched := []channelKey{{kind: "config_list"}}
		for _, opt := range rawOpts {
			if oid := strings.TrimSpace(stringValue(opt["id"])); oid != "" {
				touched = append(touched, channelKey{kind: "config", id: oid})
			}
		}
		return synced, touched
	}
	if !isFresh(channelKey{kind: "config_list"}) {
		return a.tracker.SessionConfigOptions(scopeKey), nil
	}
	meta := a.ensureModeMetaLocked(scopeKey)
	existingByID := map[string]map[string]any{}
	for _, opt := range meta.configOptions {
		if oid := strings.TrimSpace(stringValue(opt["id"])); oid != "" {
			existingByID[oid] = cloneAnyMap(opt)
		}
	}
	merged := make([]map[string]any, 0, len(rawOpts))
	touched := []channelKey{{kind: "config_list"}}
	for _, opt := range rawOpts {
		oid := strings.TrimSpace(stringValue(opt["id"]))
		if oid != "" && !isFresh(channelKey{kind: "config", id: oid}) {
			if prev, ok := existingByID[oid]; ok {
				merged = append(merged, prev)
				continue
			}
		}
		merged = append(merged, cloneAnyMap(opt))
		if oid != "" {
			touched = append(touched, channelKey{kind: "config", id: oid})
		}
	}
	meta.configOptions = merged
	synced := a.tracker.SetSessionConfigOptions(scopeKey, merged)
	return synced, touched
}

func (a *Agent) applyScalarConfigUpdateIfPresentLocked(scopeKey, configID string, value any) bool {
	cleaned := strings.TrimSpace(configID)
	if cleaned == "" {
		return false
	}
	meta := a.rawModeMeta[scopeKey]
	if meta == nil || len(meta.configOptions) == 0 {
		return false
	}
	found := false
	updated := cloneMapSlice(meta.configOptions)
	for i := range updated {
		if strings.TrimSpace(stringValue(updated[i]["id"])) == cleaned {
			updated[i]["currentValue"] = value
			found = true
			break
		}
	}
	if !found {
		return false
	}
	meta.configOptions = updated
	a.tracker.SetSessionConfigOptions(scopeKey, updated)
	return true
}

// SetSessionMode 动态切换外部 ACP 会话模式（带接收序号新鲜度保护与归一化返回）
func (a *Agent) SetSessionMode(ctx context.Context, scopeKey, modeID string) (map[string]any, error) {
	a.mu.Lock()
	sessionID := a.openSessions[scopeKey]
	timeout := a.cfg.ACPTimeoutSec
	preDirect := map[channelKey]int64{}
	for k, v := range a.scopeChannelDirectRevs[scopeKey] {
		preDirect[k] = v
	}
	a.mu.Unlock()
	if sessionID == "" {
		return nil, fmt.Errorf("%w: 目标聊天尚未建立活动的外部 ACP 会话。", ErrInvalidOperation)
	}
	raw, respSeq, err := a.bridge.RequestWithSeq(ctx, "session/set_mode", map[string]any{"sessionId": sessionID, "modeId": modeID}, timeout, nil)
	if err != nil {
		return nil, err
	}
	response, _ := raw.(map[string]any)
	actualMode := modeID

	a.mu.Lock()
	if a.openSessions[scopeKey] != sessionID {
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: 目标 ACP 会话在切换期间已变更或重置，请刷新后重试。", ErrInvalidOperation)
	}
	isFresh := func(ch channelKey) bool {
		return a.isChannelFreshLocked(scopeKey, ch, respSeq, preDirect)
	}
	meta := a.ensureModeMetaLocked(scopeKey)
	var touched []channelKey
	if isFresh(channelKey{kind: "mode"}) {
		touched = append(touched, channelKey{kind: "mode"})
		respTopMode := strings.TrimSpace(stringValue(response["currentModeId"]))
		if modes, ok := response["modes"].(map[string]any); ok {
			cloned := cloneAnyMap(modes)
			if strings.TrimSpace(stringValue(cloned["currentModeId"])) == "" && respTopMode != "" {
				cloned["currentModeId"] = respTopMode
			}
			meta.modes = cloned
			if reported := strings.TrimSpace(stringValue(cloned["currentModeId"])); reported != "" {
				actualMode = reported
			} else if respTopMode != "" {
				actualMode = respTopMode
			}
			meta.currentModeID = actualMode
			a.tracker.SetSessionModes(scopeKey, cloned)
		} else if respTopMode != "" {
			actualMode = respTopMode
			meta.currentModeID = actualMode
			if meta.modes != nil {
				meta.modes["currentModeId"] = actualMode
			}
			a.tracker.UpdateCurrentMode(scopeKey, actualMode)
		} else {
			meta.currentModeID = modeID
			if meta.modes != nil {
				meta.modes["currentModeId"] = modeID
			}
			a.tracker.UpdateCurrentMode(scopeKey, modeID)
		}
	}
	if options, ok := response["configOptions"].([]any); ok {
		_, cfgTouched := a.applyFullConfigOptionsWithFreshnessLocked(scopeKey, mapSliceFromAny(options), isFresh)
		touched = append(touched, cfgTouched...)
	}
	if len(touched) > 0 {
		a.bumpChannelRevLocked(scopeKey, touched, respSeq)
	}
	if meta.currentModeID != "" {
		actualMode = meta.currentModeID
	}
	a.mu.Unlock()

	return map[string]any{
		"updated":        true,
		"scope_key":      scopeKey,
		"chat_id":        a.ChatIDForScope(scopeKey),
		"session_id":     sessionID,
		"mode_id":        actualMode,
		"config_options": a.tracker.SessionConfigOptions(scopeKey),
	}, nil
}

// SetSessionConfig 动态修改外部 ACP 会话配置项（带新鲜度保护、副作用 mode 同步与归一化返回）
func (a *Agent) SetSessionConfig(ctx context.Context, scopeKey, configID string, value any) (map[string]any, error) {
	configID = strings.TrimSpace(configID)
	if configID == "" {
		return nil, fmt.Errorf("%w: config_id 不能为空", ErrInvalidOperation)
	}
	a.mu.Lock()
	sessionID := a.openSessions[scopeKey]
	timeout := a.cfg.ACPTimeoutSec
	preDirect := map[channelKey]int64{}
	for k, v := range a.scopeChannelDirectRevs[scopeKey] {
		preDirect[k] = v
	}
	a.mu.Unlock()
	if sessionID == "" {
		return nil, fmt.Errorf("%w: 目标聊天尚未建立活动的外部 ACP 会话。", ErrInvalidOperation)
	}
	payload := map[string]any{"sessionId": sessionID, "configId": configID, "value": value}
	if _, ok := value.(bool); ok {
		payload["type"] = "boolean"
	}
	raw, respSeq, err := a.bridge.RequestWithSeq(ctx, "session/set_config_option", payload, timeout, nil)
	if err != nil {
		return nil, err
	}
	response, _ := raw.(map[string]any)
	actualValue := value

	a.mu.Lock()
	if a.openSessions[scopeKey] != sessionID {
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: 目标 ACP 会话在切换期间已变更或重置，请刷新后重试。", ErrInvalidOperation)
	}
	isFresh := func(ch channelKey) bool {
		return a.isChannelFreshLocked(scopeKey, ch, respSeq, preDirect)
	}
	meta := a.ensureModeMetaLocked(scopeKey)
	var touched []channelKey
	if response != nil && isFresh(channelKey{kind: "mode"}) {
		respTopMode := strings.TrimSpace(stringValue(response["currentModeId"]))
		if modes, ok := response["modes"].(map[string]any); ok {
			cloned := cloneAnyMap(modes)
			if strings.TrimSpace(stringValue(cloned["currentModeId"])) == "" && respTopMode != "" {
				cloned["currentModeId"] = respTopMode
			}
			meta.modes = cloned
			if reported := strings.TrimSpace(stringValue(cloned["currentModeId"])); reported != "" {
				meta.currentModeID = reported
			} else if respTopMode != "" {
				meta.currentModeID = respTopMode
			}
			a.tracker.SetSessionModes(scopeKey, cloned)
			touched = append(touched, channelKey{kind: "mode"})
		} else if respTopMode != "" {
			meta.currentModeID = respTopMode
			if meta.modes != nil {
				meta.modes["currentModeId"] = respTopMode
			}
			a.tracker.UpdateCurrentMode(scopeKey, respTopMode)
			touched = append(touched, channelKey{kind: "mode"})
		}
	}
	if options, ok := response["configOptions"].([]any); ok {
		_, fullTouched := a.applyFullConfigOptionsWithFreshnessLocked(scopeKey, mapSliceFromAny(options), isFresh)
		touched = append(touched, fullTouched...)
	} else if isFresh(channelKey{kind: "config", id: configID}) {
		effVal := value
		if response != nil {
			if rawV, exists := response["currentValue"]; exists {
				switch rawV.(type) {
				case string, bool:
					effVal = rawV
				}
			} else if rawV, exists := response["value"]; exists {
				switch rawV.(type) {
				case string, bool:
					effVal = rawV
				}
			}
		}
		if a.applyScalarConfigUpdateIfPresentLocked(scopeKey, configID, effVal) {
			actualValue = effVal
			touched = append(touched, channelKey{kind: "config", id: configID})
		}
	}
	if len(touched) > 0 {
		a.bumpChannelRevLocked(scopeKey, touched, respSeq)
	}
	liveModeID := meta.currentModeID
	a.mu.Unlock()

	normalizedOptions := a.tracker.SessionConfigOptions(scopeKey)
	for _, opt := range normalizedOptions {
		if strings.TrimSpace(stringValue(opt["id"])) == configID {
			if liveVal, exists := opt["current_value"]; exists {
				switch liveVal.(type) {
				case string, bool:
					actualValue = liveVal
				}
			}
			break
		}
	}
	result := map[string]any{
		"updated":        true,
		"scope_key":      scopeKey,
		"chat_id":        a.ChatIDForScope(scopeKey),
		"session_id":     sessionID,
		"config_id":      configID,
		"value":          actualValue,
		"config_options": normalizedOptions,
	}
	if liveModeID != "" {
		result["mode_id"] = liveModeID
	}
	return result, nil
}

// Close 保存状态，关闭全部 ACP 会话与连接
func (a *Agent) Close(ctx context.Context) error {
	_ = a.history.Flush()
	a.mu.Lock()
	a.closing = true
	_ = a.saveLocked()
	toolServer := a.toolServer
	caps := a.capabilities
	sessions := make([]string, 0, len(a.openSessions))
	for _, sid := range a.openSessions {
		sessions = append(sessions, sid)
	}
	a.toolServer = nil
	a.mcpMount = nil
	a.connectedID = ""
	a.openSessions = map[string]string{}
	a.sessionToScope = map[string]string{}
	timeout := a.cfg.ACPTimeoutSec
	a.mu.Unlock()
	a.cancelAllPermissions()

	var firstErr error
	if toolServer != nil {
		if err := toolServer.Close(ctx); err != nil {
			firstErr = err
		}
	}
	sessionCaps, _ := caps["sessionCapabilities"].(map[string]any)
	if _, ok := sessionCaps["close"]; ok && a.bridge.Connected() {
		closeTimeout := timeout
		if closeTimeout > 2 {
			closeTimeout = 2
		}
		for _, sid := range sessions {
			_, _ = a.bridge.Request(ctx, "session/close", map[string]any{"sessionId": sid}, closeTimeout)
		}
	}
	if err := a.bridge.Stop(ctx, timeout); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (a *Agent) cancelAllPermissions() {
	a.mu.Lock()
	waiters := make([]*permissionWaiter, 0, len(a.permissionWaiters))
	for id, waiter := range a.permissionWaiters {
		waiters = append(waiters, waiter)
		delete(a.permissionWaiters, id)
	}
	a.mu.Unlock()
	for _, waiter := range waiters {
		select {
		case waiter.ch <- permissionResolution{}:
		default:
		}
		a.tracker.RemovePendingPermission(waiter.requestID)
	}
}

// RemoveUnclaimedBatch 取消尚未认领的批次任务
func (a *Agent) RemoveUnclaimedBatch(taskIDs []string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	targets := map[string]struct{}{}
	for _, id := range taskIDs {
		if strings.TrimSpace(id) != "" {
			targets[id] = struct{}{}
		}
	}
	removed := make([]string, 0)
	kept := a.state.Inbox[:0]
	for _, record := range a.state.Inbox {
		if _, drop := targets[record.ID]; drop {
			removed = append(removed, record.ID)
			a.tracker.MarkQueuedCancelled(record.ID)
			continue
		}
		kept = append(kept, record)
	}
	a.state.Inbox = kept
	return removed
}

// PopQueuedTask 从队列移除单条任务
func (a *Agent) PopQueuedTask(taskID, chatID string) (map[string]any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for index, record := range a.state.Inbox {
		if record.ID != taskID {
			continue
		}
		if chatID != "" && record.ReplyTo != chatID {
			return nil, fmt.Errorf("%w: 普通聊天只能取消当前聊天发起的任务。", ErrPermissionDenied)
		}
		a.state.Inbox = append(a.state.Inbox[:index], a.state.Inbox[index+1:]...)
		a.tracker.MarkQueuedCancelled(taskID)
		scopeKey := resolveRecordScope(record, a.scopeKeyForLocked, a.usesPerChatSessionsLocked())
		return map[string]any{
			"cancelled": true,
			"stage":     "queued",
			"task_id":   taskID,
			"scope_key": scopeKey,
			"chat_id":   record.ReplyTo,
		}, nil
	}
	return nil, nil
}

// CurrentTurnToken 返回会话当前回合令牌
func (a *Agent) CurrentTurnToken(scopeKey string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.scopeTokens[scopeKey]
}

// ActiveScopes 返回正在执行的会话
func (a *Agent) ActiveScopes() map[string]struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]struct{}, len(a.activeScopes))
	for scope := range a.activeScopes {
		out[scope] = struct{}{}
	}
	return out
}

// OpenSessionID 返回会话当前外部 session_id
func (a *Agent) OpenSessionID(scopeKey string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.openSessions[scopeKey]
}

// SessionDetached 返回该会话最近是否因取消超时被摘除
func (a *Agent) SessionDetached(scopeKey string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.openSessions[scopeKey] == ""
}

func promptImageSupported(capabilities map[string]any) bool {
	promptCaps, _ := capabilities["promptCapabilities"].(map[string]any)
	value, _ := promptCaps["image"].(bool)
	return value
}

func replyTargets(records []HistoryRecord) map[string][]string {
	out := map[string][]string{}
	for _, record := range records {
		if record.ReplyTo == "" {
			continue
		}
		out[record.ReplyTo] = append(out[record.ReplyTo], record.ID)
	}
	return out
}

func backendStateKey(cfg Config) string {
	if cfg.Connection == ConnectionDSHDesktop {
		return "acp_desktop:" + strings.ToLower(filepath.Clean(DesktopManifestPath(cfg)))
	}
	return "acp"
}

func imageContextItem(ref string) ContextItem {
	ref = strings.TrimSpace(ref)
	if strings.HasPrefix(ref, "data:") {
		if comma := strings.IndexByte(ref, ','); comma >= 0 {
			meta := ref[5:comma]
			mime := strings.TrimSuffix(meta, ";base64")
			return ContextItem{Type: "image", Data: ref[comma+1:], MIMEType: mime}
		}
	}
	return ContextItem{Type: "image", Path: ref, MIMEType: mimeForPath(ref)}
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func stringValue(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case fmt.Stringer:
		return value.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(value)
	}
}
