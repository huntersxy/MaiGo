package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
)

const (
	defaultAgentID = "__maibot_agent__"
	agentName      = "麦麦的 Agent"
)

// Status 对齐 AgentService.status
type Status struct {
	Enabled             bool    `json:"enabled"`
	Name                string  `json:"name"`
	AgentID             string  `json:"agent_id"`
	Backend             string  `json:"backend"`
	ExternalSessionID   string  `json:"external_session_id,omitempty"`
	Paused              bool    `json:"paused"`
	Error               string  `json:"error"`
	AgentState          string  `json:"agent_state"`
	ACPConnected        bool    `json:"acp_connected"`
	SessionScope        string  `json:"session_scope"`
	PermissionPolicy    string  `json:"permission_policy"`
	MaxConcurrentTurns  int     `json:"max_concurrent_turns"`
	TurnTimeoutSec      float64 `json:"acp_turn_timeout"`
	ApprovalTimeoutSec  float64 `json:"acp_approval_timeout"`
	ActiveTurnsCount    int     `json:"active_turns_count"`
	TotalQueuedCount    int     `json:"total_queued_count"`
	LegacySharedSession bool    `json:"legacy_shared_session_present"`
}

// ServiceOptions AcpAgent 依赖；缺省能力必须显式报错而非伪造
type ServiceOptions struct {
	DataDir       string
	RenderPrompt  func(name string, vars map[string]string) (string, error)
	Profile       string
	AgentToolHost AgentToolHost
	FileHost      FileToolHost
	// ReportFailure 对齐 messaging.report_failure；未接线时只持久化错误
	ReportFailure func(target string, taskIDs []string, errMsg string)
	// ReportApprovalPending 对齐 messaging.report_approval_pending；向原聊天发送等待审批提醒
	ReportApprovalPending func(target, title string, timeoutSec float64)
	// ResolveChatName 解析真实聊天名，供 WebUI/追踪器展示
	ResolveChatName func(chatID string) string
}

type activeTurn struct {
	scopeKey string
	taskIDs  []string
	chats    map[string]struct{}
	cancel   context.CancelFunc
	done     chan struct{}
}

// Service 对齐 AgentService：多会话并发调度、任务取消、权限审批与会话控制
type Service struct {
	cfg    Config
	name   string
	bridge *Bridge
	opts   ServiceOptions
	root   string
	mu     sync.RWMutex

	agent       *Agent
	started     bool
	paused      bool
	manualPause bool
	errMsg      string
	lastState   string
	wake        chan struct{}
	loopCtx     context.Context
	loopCancel  context.CancelFunc
	loopWG      sync.WaitGroup

	activeTurns   map[string]*activeTurn
	resetting     map[string]int
	deferredUntil time.Time
}

// NewService 创建 Agent 服务；options 可省略以兼容旧调用
func NewService(cfg Config, options ...ServiceOptions) *Service {
	opts := ServiceOptions{}
	if len(options) > 0 {
		opts = options[0]
	}
	if strings.TrimSpace(opts.DataDir) == "" {
		opts.DataDir = filepath.Join("data", "agent")
	}
	return &Service{
		cfg:         normalizeConfig(cfg),
		name:        agentName,
		bridge:      NewBridge(),
		opts:        opts,
		root:        opts.DataDir,
		wake:        make(chan struct{}, 1),
		lastState:   "stopped",
		activeTurns: map[string]*activeTurn{},
		resetting:   map[string]int{},
	}
}

// Bridge 返回底层 ACP 连接
func (s *Service) Bridge() *Bridge { return s.bridge }

// DataDir 返回 agent 数据根
func (s *Service) DataDir() string { return s.root }

// Agent 返回内部 AcpAgent
func (s *Service) Agent() *Agent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agent
}

// SetProfile 更新人格资料，供配置热重载后的说明文本使用
func (s *Service) SetProfile(profile string) {
	s.mu.Lock()
	s.opts.Profile = profile
	s.mu.Unlock()
}

// Start 对齐 start/reload；启用后启动后台任务调度
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if !s.cfg.Enabled {
		s.lastState = "stopped"
		s.mu.Unlock()
		return nil
	}
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	if err := s.loadRuntimeState(); err != nil {
		return err
	}
	agent := NewAgent(s.cfg, s.root, s.bridge, s, s.providers())
	if err := agent.Load(); err != nil {
		return err
	}
	loopCtx, cancel := context.WithCancel(context.Background())

	s.mu.Lock()
	s.agent = agent
	s.started = true
	s.loopCtx = loopCtx
	s.loopCancel = cancel
	s.lastState = "idle"
	s.mu.Unlock()

	s.loopWG.Add(1)
	go s.runLoop(loopCtx)
	s.Wake()
	_ = ctx
	return nil
}

func (s *Service) providers() []ToolProvider {
	return []ToolProvider{
		NewAgentToolProvider(
			s.opts.AgentToolHost,
			func() map[string]any { return s.Snapshot(nil) },
			func(taskID, scopeKey string) (map[string]any, error) { return s.CancelTask(taskID, scopeKey, "") },
			func(scopeKey string) (map[string]any, error) { return s.ResetSession(scopeKey, "") },
		),
		NewFileToolProvider(s.opts.FileHost),
	}
}

func (s *Service) runLoop(ctx context.Context) {
	defer s.loopWG.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		s.schedule(ctx)
	}
}

func (s *Service) schedule(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		s.mu.RLock()
		paused := s.paused
		agent := s.agent
		deferredUntil := s.deferredUntil
		s.mu.RUnlock()
		if paused || agent == nil || time.Now().Before(deferredUntil) {
			return
		}
		limit := agent.EffectiveMaxConcurrentTurns()
		busy := map[string]struct{}{}
		excluded := map[string]struct{}{}
		s.mu.Lock()
		if len(s.activeTurns) >= limit {
			s.mu.Unlock()
			return
		}
		for scope := range s.activeTurns {
			busy[scope] = struct{}{}
		}
		for scope := range s.resetting {
			excluded[scope] = struct{}{}
		}
		scope, batch := agent.SelectNextBatch(busy, excluded)
		if scope == "" || len(batch) == 0 {
			s.mu.Unlock()
			return
		}
		turnCtx, cancel := context.WithCancel(ctx)
		turn := &activeTurn{
			scopeKey: scope,
			cancel:   cancel,
			done:     make(chan struct{}),
			chats:    map[string]struct{}{},
		}
		for _, record := range batch {
			turn.taskIDs = append(turn.taskIDs, record.ID)
			if record.ReplyTo != "" {
				turn.chats[record.ReplyTo] = struct{}{}
			}
		}
		s.activeTurns[scope] = turn
		s.errMsg = ""
		s.mu.Unlock()

		go s.executeTurn(turnCtx, agent, turn, batch)
	}
}

func (s *Service) executeTurn(ctx context.Context, agent *Agent, turn *activeTurn, batch []HistoryRecord) {
	err := agent.RunBatch(ctx, turn.scopeKey, batch)
	turn.cancel()
	close(turn.done)

	s.mu.Lock()
	if current := s.activeTurns[turn.scopeKey]; current == turn {
		delete(s.activeTurns, turn.scopeKey)
	}
	s.lastState = agent.State()
	var turnErr *TurnError
	var capacityErr *CapacityDeferredError
	if err != nil {
		if errors.Is(err, context.Canceled) {
			s.mu.Unlock()
			_ = s.saveRuntimeState()
			s.Wake()
			return
		}
		if errors.As(err, &capacityErr) {
			s.deferredUntil = time.Now().Add(time.Second)
			err = nil
			turnErr = nil
		} else {
			s.errMsg = err.Error()
			if !errors.As(err, &turnErr) {
				s.paused = true
				turnErr = nil
			}
		}
	} else {
		s.errMsg = ""
	}
	report := s.opts.ReportFailure
	errMsg := s.errMsg
	s.mu.Unlock()
	_ = s.saveRuntimeState()
	if turnErr != nil && report != nil {
		for target, taskIDs := range turnErr.ReplyTargets {
			func() {
				defer func() { _ = recover() }()
				report(target, taskIDs, errMsg)
			}()
		}
	}
	if capacityErr != nil {
		time.AfterFunc(time.Second, s.Wake)
	}
	s.Wake()
}

// Enqueue 兼容旧调用：按 replyTo 解析会话
func (s *Service) Enqueue(text string, images []string, kind string, replyTo string) (HistoryRecord, error) {
	return s.EnqueueScoped(text, images, kind, replyTo, "")
}

// EnqueueScoped 按显式 scope_key 入队
func (s *Service) EnqueueScoped(text string, images []string, kind, replyTo, scopeKey string) (HistoryRecord, error) {
	s.mu.RLock()
	enabled := s.cfg.Enabled
	agent := s.agent
	s.mu.RUnlock()
	if !enabled {
		return HistoryRecord{}, ErrDisabled
	}
	if agent == nil {
		return HistoryRecord{}, fmt.Errorf("Agent 未启动，请在设置的“Agent连接”中启用连接。")
	}
	if strings.TrimSpace(kind) == "" {
		kind = "user"
	}
	record, err := agent.EnqueueScoped(text, images, kind, replyTo, scopeKey)
	if err != nil {
		return HistoryRecord{}, err
	}
	if kind == "user" {
		s.resumeAfterError()
	}
	s.Wake()
	return record, nil
}

// Wake 唤醒后台任务调度
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ResumeAfterError 对齐 resume_after_error：仅在 paused+error 且非人工暂停时恢复
func (s *Service) ResumeAfterError() { s.resumeAfterError() }

func (s *Service) resumeAfterError() {
	s.mu.Lock()
	if !s.paused || s.errMsg == "" || s.manualPause {
		s.mu.Unlock()
		return
	}
	s.paused = false
	s.mu.Unlock()
	if err := s.saveRuntimeState(); err != nil {
		s.mu.Lock()
		s.paused = true
		s.mu.Unlock()
		return
	}
	s.Wake()
}

// Stop 对齐 stop：取消全部回合、保存状态、关闭连接
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return s.bridge.Stop(ctx, s.cfg.ACPTimeoutSec)
	}
	cancel := s.loopCancel
	agent := s.agent
	s.started = false
	s.agent = nil
	s.loopCancel = nil
	s.lastState = "stopped"
	turns := make([]*activeTurn, 0, len(s.activeTurns))
	for _, turn := range s.activeTurns {
		turns = append(turns, turn)
	}
	s.mu.Unlock()
	for _, turn := range turns {
		turn.cancel()
	}
	for _, turn := range turns {
		select {
		case <-turn.done:
		case <-time.After(5 * time.Second):
		}
	}
	s.mu.Lock()
	s.activeTurns = map[string]*activeTurn{}
	s.resetting = map[string]int{}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.loopWG.Wait()
	var firstErr error
	if agent != nil {
		if err := agent.Close(ctx); err != nil {
			firstErr = err
		}
	}
	if err := s.saveRuntimeState(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// Reload 对齐 reload：配置比较后重建
func (s *Service) Reload(ctx context.Context, cfg Config) error {
	cfg = normalizeConfig(cfg)
	s.mu.RLock()
	previous := s.cfg
	started := s.started
	s.mu.RUnlock()
	if configEqual(previous, cfg) && started == cfg.Enabled {
		return nil
	}
	if err := s.Stop(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	if !cfg.Enabled {
		s.paused = false
		s.manualPause = false
		s.errMsg = ""
		s.lastState = "stopped"
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	return s.Start(ctx)
}

// Status 返回 Agent 状态
func (s *Service) Status() Status {
	s.mu.RLock()
	agent := s.agent
	paused := s.paused
	errMsg := s.errMsg
	cfg := s.cfg
	activeCount := len(s.activeTurns)
	s.mu.RUnlock()
	agentState := s.lastState
	sessionID := ""
	connected := s.bridge.Connected()
	queued := 0
	legacy := false
	scope := ""
	policy := cfg.PermissionPolicy
	maxConcurrent := cfg.MaxConcurrentTurns
	if agent != nil {
		agentState = agent.State()
		sessionID = agent.ExternalSessionID()
		queued = agent.InboxSize()
		legacy = agent.HasLegacySharedSession()
		scope = agent.EffectiveSessionScope()
		maxConcurrent = agent.EffectiveMaxConcurrentTurns()
	}
	if scope == "" {
		if cfg.Connection == ConnectionDSHDesktop || cfg.SessionScope == SessionScopeShared {
			scope = "shared"
		} else {
			scope = "per_chat"
		}
	}
	return Status{
		Enabled: cfg.Enabled, Name: s.name, AgentID: defaultAgentID, Backend: "acp",
		ExternalSessionID: sessionID, Paused: paused, Error: errMsg, AgentState: agentState,
		ACPConnected: connected, SessionScope: scope, PermissionPolicy: policy,
		MaxConcurrentTurns: maxConcurrent, TurnTimeoutSec: cfg.TurnTimeoutSec,
		ApprovalTimeoutSec: cfg.ApprovalTimeoutSec, ActiveTurnsCount: activeCount,
		TotalQueuedCount: queued, LegacySharedSession: legacy,
	}
}

// Snapshot 生成 WebUI 状态快照，chatID 非空时只暴露该聊天自己的信息
func (s *Service) Snapshot(chatID *string) map[string]any {
	base := s.statusMap()
	s.mu.RLock()
	agent := s.agent
	paused := s.paused
	errMsg := s.errMsg
	activeCount := len(s.activeTurns)
	s.mu.RUnlock()
	base["paused"] = paused
	base["error"] = errMsg
	base["active_turns_count"] = activeCount
	if agent == nil {
		base["active_tasks"] = []any{}
		base["queued_tasks"] = []any{}
		base["recent_tasks"] = []any{}
		base["sessions"] = []any{}
		base["pending_permissions"] = []any{}
		return base
	}
	inbox := agent.InboxSnapshot()
	tracked := agent.Tracker().Snapshot(inbox, agent.ScopeKeyFor, s.ResolveChatName, chatID, agent.UsesPerChatSessions())
	for key, value := range tracked {
		base[key] = value
	}
	base["pending"] = agent.HasPending()
	base["agent_state"] = agent.State()
	base["external_session_id"] = optionalString(agent.ExternalSessionID())
	base["session_scope"] = agent.EffectiveSessionScope()
	base["max_concurrent_turns"] = agent.EffectiveMaxConcurrentTurns()
	base["legacy_shared_session_present"] = agent.HasLegacySharedSession()
	base["total_queued_count"] = len(inbox)
	if chatID != nil {
		base["legacy_shared_session_present"] = false
		base["total_queued_count"] = len(tracked["queued_tasks"].([]map[string]any))
		activeTasks, _ := tracked["active_tasks"].([]map[string]any)
		base["active_turns_count"] = 0
		if len(activeTasks) > 0 {
			base["active_turns_count"] = 1
		}
		sessions, _ := tracked["sessions"].([]map[string]any)
		if len(sessions) > 0 {
			base["external_session_id"] = sessions[0]["external_session_id"]
			base["error"] = sessions[0]["last_error"]
			base["agent_state"] = sessions[0]["state"]
		} else {
			base["external_session_id"] = nil
			base["error"] = ""
			scopedState := "idle"
			for _, task := range activeTasks {
				if task["active_tool"] != nil && strings.TrimSpace(stringValue(task["active_tool"])) != "" {
					scopedState = "tool"
					break
				}
				scopedState = "thinking"
			}
			base["agent_state"] = scopedState
		}
	}
	return base
}

// ResolveChatName 解析真实聊天名
func (s *Service) ResolveChatName(chatID string) string {
	if s.opts.ResolveChatName == nil {
		return ""
	}
	return s.opts.ResolveChatName(chatID)
}

// Control 对齐 control(pause/resume)
func (s *Service) Control(ctx context.Context, operation string) (Status, error) {
	if operation != "pause" && operation != "resume" {
		return s.Status(), fmt.Errorf("Agent control 只接受 pause/resume，电脑控制请使用独立电脑接口。")
	}
	s.mu.Lock()
	if !s.cfg.Enabled || s.agent == nil {
		cfg := s.cfg
		paused := s.paused
		errMsg := s.errMsg
		s.mu.Unlock()
		return Status{Enabled: cfg.Enabled, Name: s.name, AgentID: defaultAgentID, Backend: "acp", Paused: paused, Error: errMsg, AgentState: "stopped"}, ErrDisabled
	}
	if operation == "pause" {
		s.paused = true
		s.manualPause = true
		s.lastState = "paused"
		turns := make([]*activeTurn, 0, len(s.activeTurns))
		for _, turn := range s.activeTurns {
			turns = append(turns, turn)
		}
		s.mu.Unlock()
		for _, turn := range turns {
			turn.cancel()
		}
		for _, turn := range turns {
			select {
			case <-turn.done:
			case <-time.After(5 * time.Second):
			}
		}
		return s.Status(), s.saveRuntimeState()
	}
	s.paused = false
	s.manualPause = false
	s.errMsg = ""
	s.lastState = "idle"
	s.mu.Unlock()
	s.Wake()
	return s.Status(), s.saveRuntimeState()
}

// CancelTask 取消排队任务或指定会话的在途回合
func (s *Service) CancelTask(taskID, scopeKey, callerChatID string) (map[string]any, error) {
	s.mu.RLock()
	agent := s.agent
	s.mu.RUnlock()
	if agent == nil {
		return nil, ErrDisabled
	}
	taskID = strings.TrimSpace(taskID)
	scopeKey = strings.TrimSpace(scopeKey)
	if taskID != "" {
		if queued, err := agent.PopQueuedTask(taskID, callerChatID); err != nil {
			return nil, err
		} else if queued != nil {
			_ = agent.Save()
			queued["chat_name"] = s.ResolveChatName(stringValue(queued["chat_id"]))
			s.Wake()
			return queued, nil
		}
	}
	targetScope := scopeKey
	s.mu.Lock()
	if targetScope == "" {
		if callerChatID != "" {
			targetScope = agent.ScopeKeyFor(callerChatID)
		} else if taskID != "" {
			if task := agent.Tracker().FindTask(taskID); task != nil {
				targetScope = task.ScopeKey
			}
		} else if len(s.activeTurns) == 1 {
			for scope := range s.activeTurns {
				targetScope = scope
			}
		} else if len(s.activeTurns) == 0 {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: 当前没有正在执行的 ACP 任务。", ErrInvalidOperation)
		} else {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: 当前有多个并发会话运行中，请指定 task_id 或 scope_key。", ErrInvalidOperation)
		}
	}
	turn := s.activeTurns[targetScope]
	if turn == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: 目标会话当前没有运行中的任务。", ErrInvalidOperation)
	}
	if callerChatID != "" {
		if taskID != "" {
			if task := agent.Tracker().FindTask(taskID); task != nil && task.ChatID != callerChatID {
				s.mu.Unlock()
				return nil, fmt.Errorf("%w: 普通聊天只能取消当前聊天发起的任务。", ErrPermissionDenied)
			}
		}
		if _, ok := turn.chats[callerChatID]; !ok {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: 共享会话当前执行的不是本聊天的任务，无法取消。", ErrPermissionDenied)
		}
	}
	if taskID != "" {
		found := false
		for _, id := range turn.taskIDs {
			if id == taskID {
				found = true
				break
			}
		}
		if !found {
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: 任务 %s 当前不在执行批次中。", ErrInvalidOperation, taskID)
		}
	}
	batchIDs := append([]string(nil), turn.taskIDs...)
	s.mu.Unlock()

	if removed := agent.RemoveUnclaimedBatch(batchIDs); len(removed) > 0 {
		_ = agent.Save()
	}
	agent.CancelTurn(targetScope)
	turn.cancel()
	acknowledged := false
	select {
	case <-turn.done:
		acknowledged = true
	case <-time.After(5 * time.Second):
	}
	detached := agent.SessionDetached(targetScope)
	chatID := agent.ChatIDForScope(targetScope)
	return map[string]any{
		"cancelled":        true,
		"acknowledged":     acknowledged,
		"session_detached": detached,
		"stage":            "running",
		"task_id":          taskID,
		"scope_key":        targetScope,
		"chat_id":          chatID,
		"chat_name":        s.ResolveChatName(chatID),
	}, nil
}

// ResetSession 重置指定聊天流的外部 ACP 会话
func (s *Service) ResetSession(scopeKey, callerChatID string) (map[string]any, error) {
	s.mu.RLock()
	agent := s.agent
	s.mu.RUnlock()
	if agent == nil {
		return nil, ErrDisabled
	}
	cleaned := strings.TrimSpace(scopeKey)
	if callerChatID != "" {
		if !agent.UsesPerChatSessions() {
			return nil, fmt.Errorf("%w: 当前为全局共享会话模式，普通聊天不能重置共享会话。", ErrPermissionDenied)
		}
		resolved := agent.ScopeKeyFor(callerChatID)
		if cleaned != "" && cleaned != resolved {
			return nil, fmt.Errorf("%w: 普通聊天只能重置当前聊天自己的 ACP 会话。", ErrPermissionDenied)
		}
		cleaned = resolved
	}
	if cleaned == "" {
		if agent.UsesPerChatSessions() {
			cleaned = DirectScopeKey
		} else {
			cleaned = SharedScopeKey
		}
	}
	s.mu.Lock()
	s.resetting[cleaned]++
	turn := s.activeTurns[cleaned]
	s.mu.Unlock()
	if turn != nil {
		agent.CancelTurn(cleaned)
		turn.cancel()
		select {
		case <-turn.done:
		case <-time.After(5 * time.Second):
		}
	}
	result, err := agent.ResetScope(context.Background(), cleaned)
	s.mu.Lock()
	if s.resetting[cleaned] <= 1 {
		delete(s.resetting, cleaned)
	} else {
		s.resetting[cleaned]--
	}
	s.mu.Unlock()
	s.Wake()
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValue(result["chat_id"]))
	return result, nil
}

// RespondPermission 响应挂起的 ACP 工具权限审批
func (s *Service) RespondPermission(requestID, decision, optionID string) (map[string]any, error) {
	s.mu.RLock()
	agent := s.agent
	s.mu.RUnlock()
	if agent == nil {
		return nil, ErrDisabled
	}
	result, err := agent.ResolvePermission(requestID, decision, optionID)
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValue(result["chat_id"]))
	return result, nil
}

// SetSessionMode 动态切换指定会话的外部 ACP 模式
func (s *Service) SetSessionMode(scopeKey, modeID string) (map[string]any, error) {
	s.mu.RLock()
	agent := s.agent
	s.mu.RUnlock()
	if agent == nil {
		return nil, ErrDisabled
	}
	if strings.TrimSpace(modeID) == "" {
		return nil, fmt.Errorf("mode_id 不能为空")
	}
	resolved := strings.TrimSpace(scopeKey)
	if resolved == "" {
		if agent.UsesPerChatSessions() {
			resolved = DirectScopeKey
		} else {
			resolved = SharedScopeKey
		}
	}
	result, err := agent.SetSessionMode(context.Background(), resolved, strings.TrimSpace(modeID))
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValue(result["chat_id"]))
	return result, nil
}

// SetSessionConfig 动态修改指定会话的外部 ACP 配置项
func (s *Service) SetSessionConfig(scopeKey, configID string, value any) (map[string]any, error) {
	s.mu.RLock()
	agent := s.agent
	s.mu.RUnlock()
	if agent == nil {
		return nil, ErrDisabled
	}
	resolved := strings.TrimSpace(scopeKey)
	if resolved == "" {
		if agent.UsesPerChatSessions() {
			resolved = DirectScopeKey
		} else {
			resolved = SharedScopeKey
		}
	}
	result, err := agent.SetSessionConfig(context.Background(), resolved, strings.TrimSpace(configID), value)
	if err != nil {
		return nil, err
	}
	result["chat_name"] = s.ResolveChatName(stringValue(result["chat_id"]))
	return result, nil
}

// PendingQueuedIDs 返回 inbox 任务 ID
func (s *Service) PendingQueuedIDs() []string {
	s.mu.RLock()
	agent := s.agent
	s.mu.RUnlock()
	if agent == nil {
		return nil
	}
	records := agent.InboxSnapshot()
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, record.ID)
	}
	return out
}

func (s *Service) statusMap() map[string]any {
	st := s.Status()
	raw, err := sonic.ConfigStd.Marshal(st)
	if err != nil {
		return map[string]any{"enabled": st.Enabled, "agent_state": st.AgentState}
	}
	out := map[string]any{}
	_ = sonic.ConfigStd.Unmarshal(raw, &out)
	// 对齐 Python status 的空值语义
	if st.ExternalSessionID == "" {
		out["external_session_id"] = nil
	}
	return out
}

// NotifyApprovalPending 实现 AgentRuntime，向发起聊天的 IM 发送一次审批等待提醒
func (s *Service) NotifyApprovalPending(target, title string, timeoutSec float64) {
	s.mu.RLock()
	fn := s.opts.ReportApprovalPending
	s.mu.RUnlock()
	if fn == nil || strings.TrimSpace(target) == "" {
		return
	}
	defer func() { _ = recover() }()
	fn(target, title, timeoutSec)
}

// RenderPrompt 实现 AgentRuntime
func (s *Service) RenderPrompt(name string, vars map[string]string) (string, error) {
	if s.opts.RenderPrompt == nil {
		return "", fmt.Errorf("acpagent: Prompt 渲染未接线")
	}
	return s.opts.RenderPrompt(name, vars)
}

// Policy 对齐 AgentService.policy
func (s *Service) Policy() string {
	s.mu.RLock()
	profile := s.opts.Profile
	s.mu.RUnlock()
	if strings.TrimSpace(profile) == "" {
		profile = "麦麦"
	}
	policy, err := s.RenderPrompt("agent_acp", map[string]string{"maibot_profile": profile})
	if err != nil {
		return ""
	}
	return policy
}

// Workspace 对齐 AgentService.workspace：优先 acp_cwd
func (s *Service) Workspace() string {
	s.mu.RLock()
	cfg := s.cfg
	root := s.root
	s.mu.RUnlock()
	if strings.TrimSpace(cfg.ACPCwd) != "" {
		if resolved, err := expandUserPath(cfg.ACPCwd); err == nil && resolved != "" {
			return resolved
		}
	}
	return filepath.Join(root, "workspace")
}

// ContextText 对齐 AgentService.context
func (s *Service) ContextText(workspace string) (string, error) {
	maibotWorkspace := s.Workspace()
	if strings.TrimSpace(workspace) == "" {
		workspace = maibotWorkspace
	}
	text, err := s.RenderPrompt("agent_acp_environment", map[string]string{
		"workspace":        workspace,
		"maibot_workspace": "{maibot_workspace}",
	})
	if err != nil {
		return "", err
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	hasRemote := workspace != maibotWorkspace
	for _, line := range lines {
		if !strings.Contains(line, "{maibot_workspace}") {
			kept = append(kept, line)
			continue
		}
		if hasRemote {
			kept = append(kept, strings.ReplaceAll(line, "{maibot_workspace}", maibotWorkspace))
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n")) + "\n\n", nil
}

type runtimeState struct {
	Paused      bool   `json:"paused"`
	Error       string `json:"error"`
	ManualPause bool   `json:"manual_pause"`
}

func (s *Service) runtimePath() string { return filepath.Join(s.root, "runtime.json") }

func (s *Service) loadRuntimeState() error {
	raw, err := os.ReadFile(s.runtimePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	state, parseErr := parseRuntimeState(raw)
	if parseErr != nil {
		backup := s.runtimePath() + ".corrupt-" + time.Now().Format("20060102150405.000000000")
		_ = os.Rename(s.runtimePath(), backup)
		state = runtimeState{Paused: true, Error: "运行状态文件损坏，原文件已保留：" + backup, ManualPause: true}
		if err := s.writeRuntimeState(state); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.paused = state.Paused
	s.errMsg = state.Error
	s.manualPause = state.ManualPause
	s.mu.Unlock()
	return nil
}

func parseRuntimeState(raw []byte) (runtimeState, error) {
	var payload map[string]any
	if err := sonic.ConfigStd.Unmarshal(raw, &payload); err != nil || payload == nil {
		return runtimeState{}, errors.New("运行状态文件无法解析")
	}
	paused, ok := payload["paused"].(bool)
	if !ok {
		return runtimeState{}, errors.New("运行状态必须包含布尔 paused")
	}
	errorText, ok := payload["error"].(string)
	if !ok {
		return runtimeState{}, errors.New("运行状态必须包含字符串 error")
	}
	manualPause := paused && errorText == ""
	if rawManual, exists := payload["manual_pause"]; exists {
		value, ok := rawManual.(bool)
		if !ok {
			return runtimeState{}, errors.New("manual_pause 必须为布尔值")
		}
		manualPause = value
	}
	return runtimeState{Paused: paused, Error: errorText, ManualPause: manualPause}, nil
}

func (s *Service) saveRuntimeState() error {
	s.mu.RLock()
	state := runtimeState{Paused: s.paused, Error: s.errMsg, ManualPause: s.manualPause}
	s.mu.RUnlock()
	return s.writeRuntimeState(state)
}

func (s *Service) writeRuntimeState(state runtimeState) error {
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return err
	}
	raw, err := sonic.ConfigStd.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	temporary := s.runtimePath() + ".tmp"
	if err := os.WriteFile(temporary, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temporary, s.runtimePath()); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

func configEqual(a Config, b Config) bool {
	ra, _ := sonic.ConfigStd.Marshal(a)
	rb, _ := sonic.ConfigStd.Marshal(b)
	return string(ra) == string(rb)
}
