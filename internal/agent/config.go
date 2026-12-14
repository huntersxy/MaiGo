package agent

import (
	"strings"
	"sync/atomic"

	"go.uber.org/zap"
)

// ConnectionKind 对齐 AgentConfig.connection
type ConnectionKind string

const (
	ConnectionDSH        ConnectionKind = "dsh"
	ConnectionDSHDesktop ConnectionKind = "dsh_desktop"
	ConnectionCustom     ConnectionKind = "custom"
)

// DefaultAgentID 对齐 AgentService.agent_id
const DefaultAgentID = "__maibot_agent__"

// SessionScopeKind 对齐 AgentConfig.session_scope
type SessionScopeKind string

const (
	SessionScopePerChat SessionScopeKind = "per_chat"
	SessionScopeShared  SessionScopeKind = "shared"
)

// Config 对齐 src/agent/config.py AgentConfig（字段子集）
type Config struct {
	Enabled            bool
	AllowUsers         []string
	AllowGroups        []string
	PlannerEnabled     bool
	PlannerSessions    []string
	Connection         ConnectionKind
	DesktopManifest    string
	SessionScope       SessionScopeKind
	MaxChatSessions    int
	MaxConcurrentTurns int
	ACPCommand         string
	ACPArgs            []string
	ACPCwd             string
	ACPRemoteCwd       string
	MCPPort            int
	ACPEnv             map[string]string
	ACPModel           string
	ACPTimeoutSec      float64
	TurnTimeoutSec     float64
	IdleTimeoutSec     float64
	ApprovalTimeoutSec float64
	PermissionPolicy   string
}

// DefaultConfig 与 Python 默认一致
func DefaultConfig() Config {
	return Config{
		Connection:         ConnectionDSH,
		SessionScope:       SessionScopePerChat,
		MaxChatSessions:    8,
		MaxConcurrentTurns: 1,
		ACPCommand:         "dsh",
		ACPTimeoutSec:      60,
		TurnTimeoutSec:     600,
		IdleTimeoutSec:     0,
		ApprovalTimeoutSec: 1800,
		PermissionPolicy:   PermissionPolicyFullAccess,
		ACPEnv:             map[string]string{},
	}
}

var warnedDeprecatedAuto atomic.Bool

// NormalizePermissionPolicy 对齐 policy.normalize_permission_policy 的别名收敛
func NormalizePermissionPolicy(value string) string {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	switch cleaned {
	case "approval_required", "approval-required", "ask":
		return PermissionPolicyApprovalRequired
	case "auto_accept_edits", "auto-accept-edits", "auto":
		if cleaned == "auto" && warnedDeprecatedAuto.CompareAndSwap(false, true) {
			zap.L().Warn("acp_permission_policy='auto' 已废弃并收敛为纯客户端 'auto_accept_edits'；如需切换外部 Agent 原生模式，请在 WebUI 会话控制栏手动操作。")
		}
		return PermissionPolicyAutoAcceptEdits
	case "full_access", "full-access", "always_allow", "allow":
		return PermissionPolicyFullAccess
	default:
		return strings.TrimSpace(value)
	}
}
