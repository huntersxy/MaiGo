package host

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"MaiGo/internal/plugin_runtime/protocol"
)

// BuiltinToolBlockScope 一条内置工具禁用规则的会话范围，对齐 Python BuiltinToolBlockScope
type BuiltinToolBlockScope struct {
	Platform  string
	ChatType  string
	SessionID string
}

// matches 判断规则是否命中当前会话
func (s BuiltinToolBlockScope) matches(platform, sessionID string, isGroup bool) bool {
	if s.Platform != "" && !strings.EqualFold(s.Platform, strings.TrimSpace(platform)) {
		return false
	}
	if s.ChatType != "" && (s.ChatType == "group") != isGroup {
		return false
	}
	if s.SessionID != "" && s.SessionID != sessionID {
		return false
	}
	return true
}

// BuiltinToolBlockRule 插件设置的一条内置工具禁用规则
type BuiltinToolBlockRule struct {
	RuleID   string
	Scope    string
	Selector *BuiltinToolBlockScope
	Tools    []string
}

func (r BuiltinToolBlockRule) matches(platform, sessionID string, isGroup bool) bool {
	if r.Scope == "global" {
		return true
	}
	return r.Selector != nil && r.Selector.matches(platform, sessionID, isGroup)
}

// SetBuiltinToolBlockRule 记录插件自己的禁用规则，重复 rule_id 覆盖旧值
func (h *Host) SetBuiltinToolBlockRule(pluginID string, rule BuiltinToolBlockRule) {
	if h == nil {
		return
	}
	rule.RuleID = strings.TrimSpace(rule.RuleID)
	if pluginID == "" || rule.RuleID == "" {
		return
	}
	h.builtinBlockMu.Lock()
	if h.builtinBlocks == nil {
		h.builtinBlocks = map[string]map[string]BuiltinToolBlockRule{}
	}
	rules := h.builtinBlocks[pluginID]
	if rules == nil {
		rules = map[string]BuiltinToolBlockRule{}
		h.builtinBlocks[pluginID] = rules
	}
	rules[rule.RuleID] = rule
	h.builtinBlockMu.Unlock()
}

// RemoveBuiltinToolBlockRule 删除插件的单条规则
func (h *Host) RemoveBuiltinToolBlockRule(pluginID, ruleID string) {
	if h == nil {
		return
	}
	h.builtinBlockMu.Lock()
	if rules := h.builtinBlocks[pluginID]; rules != nil {
		delete(rules, strings.TrimSpace(ruleID))
		if len(rules) == 0 {
			delete(h.builtinBlocks, pluginID)
		}
	}
	h.builtinBlockMu.Unlock()
}

// ClearBuiltinToolBlocks 清除插件的全部规则
func (h *Host) ClearBuiltinToolBlocks(pluginID string) {
	if h == nil {
		return
	}
	h.builtinBlockMu.Lock()
	delete(h.builtinBlocks, pluginID)
	h.builtinBlockMu.Unlock()
}

// SetBuiltinToolNames 注入 MaiSaka 内置工具名集合，供规则校验使用
func (h *Host) SetBuiltinToolNames(names []string) {
	if h == nil {
		return
	}
	known := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			known[name] = struct{}{}
		}
	}
	h.builtinBlockMu.Lock()
	h.builtinToolNames = known
	h.builtinBlockMu.Unlock()
}

// BlockedBuiltinTools 返回已完成加载的插件在当前会话禁用的内置工具名
func (h *Host) BlockedBuiltinTools(platform, sessionID string, isGroup bool) map[string]struct{} {
	if h == nil {
		return nil
	}
	pluginIDs := h.usageActivePluginIDs()
	h.builtinBlockMu.RLock()
	defer h.builtinBlockMu.RUnlock()
	if len(h.builtinBlocks) == 0 {
		return nil
	}
	out := map[string]struct{}{}
	for _, pluginID := range pluginIDs {
		for _, rule := range h.builtinBlocks[pluginID] {
			if !rule.matches(platform, sessionID, isGroup) {
				continue
			}
			for _, name := range rule.Tools {
				out[name] = struct{}{}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// usageActivePluginIDs 返回加载成功且无配置错误的插件 ID
func (h *Host) usageActivePluginIDs() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.plugins))
	for pluginID, rec := range h.plugins {
		if strings.TrimSpace(rec.ConfigError) != "" {
			continue
		}
		if status, ok := h.runtimeLoadStatuses[pluginID]; ok && status == "failed" {
			continue
		}
		out = append(out, pluginID)
		if len(out) >= 64 {
			break
		}
	}
	return out
}

// manageBuiltinToolBlocks 对齐 supervisor.manage_builtin_tool_blocks
func (h *Host) manageBuiltinToolBlocks(pluginID string, args map[string]any) (any, error) {
	if h == nil {
		return nil, &CapabilityError{Code: string(protocol.ErrorCodeCapabilityFailed), Message: "插件运行时未初始化"}
	}
	h.mu.RLock()
	registration, registered := h.plugins[strings.TrimSpace(pluginID)]
	h.mu.RUnlock()
	if !registered || strings.TrimSpace(registration.ConfigError) != "" {
		return nil, &CapabilityError{Code: string(protocol.ErrorCodePluginNotFound), Message: fmt.Sprintf("插件 %s 尚未注册业务组件", pluginID)}
	}
	action, _ := args["action"].(string)
	switch strings.TrimSpace(action) {
	case "remove":
		ruleID, err := builtinBlockRuleID(args)
		if err != nil {
			return nil, err
		}
		h.RemoveBuiltinToolBlockRule(pluginID, ruleID)
		return nil, nil
	case "set":
		h.builtinBlockMu.RLock()
		known := h.builtinToolNames
		h.builtinBlockMu.RUnlock()
		rule, err := parseBuiltinToolBlockRule(args, known)
		if err != nil {
			return nil, err
		}
		h.SetBuiltinToolBlockRule(pluginID, rule)
		return nil, nil
	default:
		return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "内置工具规则操作必须为 set 或 remove"}
	}
}

func builtinBlockRuleID(args map[string]any) (string, error) {
	raw, _ := args["rule_id"].(string)
	ruleID := strings.TrimSpace(raw)
	if ruleID == "" || len([]rune(ruleID)) > 128 {
		return "", &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "rule_id 必须为 1-128 字符"}
	}
	return ruleID, nil
}

func parseBuiltinToolBlockRule(args map[string]any, knownTools map[string]struct{}) (BuiltinToolBlockRule, error) {
	ruleID, err := builtinBlockRuleID(args)
	if err != nil {
		return BuiltinToolBlockRule{}, err
	}
	rule := BuiltinToolBlockRule{RuleID: ruleID}
	switch scope := args["scope"].(type) {
	case string:
		if strings.TrimSpace(scope) != "global" {
			return BuiltinToolBlockRule{}, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: `scope 必须为 "global" 或范围对象`}
		}
		rule.Scope = "global"
	case map[string]any:
		selector, err := parseBuiltinBlockScope(scope)
		if err != nil {
			return BuiltinToolBlockRule{}, err
		}
		rule.Selector = selector
	default:
		return BuiltinToolBlockRule{}, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: `scope 必须为 "global" 或范围对象`}
	}
	names, err := builtinBlockToolNames(args["tool_names"], knownTools)
	if err != nil {
		return BuiltinToolBlockRule{}, err
	}
	rule.Tools = names
	return rule, nil
}

func parseBuiltinBlockScope(raw map[string]any) (*BuiltinToolBlockScope, error) {
	selector := &BuiltinToolBlockScope{}
	if value, ok := raw["platform"]; ok && value != nil {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "平台必须为非空字符串"}
		}
		selector.Platform = strings.TrimSpace(text)
	}
	if value, ok := raw["chat_type"]; ok && value != nil {
		text, ok := value.(string)
		if !ok || (text != "group" && text != "private") {
			return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "聊天类型必须为 group 或 private"}
		}
		selector.ChatType = text
	}
	if value, ok := raw["session_id"]; ok && value != nil {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "会话 ID 必须为非空字符串"}
		}
		selector.SessionID = strings.TrimSpace(text)
	}
	if selector.Platform == "" && selector.ChatType == "" && selector.SessionID == "" {
		return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: `至少指定一个范围条件，或使用 scope="global"`}
	}
	return selector, nil
}

func builtinBlockToolNames(raw any, known map[string]struct{}) ([]string, error) {
	var names []string
	switch value := raw.(type) {
	case []any:
		for _, item := range value {
			text, ok := item.(string)
			if !ok {
				return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "tool_names 必须为非空字符串数组"}
			}
			names = append(names, strings.TrimSpace(text))
		}
	case []string:
		for _, item := range value {
			names = append(names, strings.TrimSpace(item))
		}
	default:
		return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "tool_names 必须为非空字符串数组"}
	}
	if len(names) == 0 {
		return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "tool_names 必须为非空字符串数组"}
	}
	var unknown []string
	seen := map[string]struct{}{}
	for _, name := range names {
		if _, ok := known[name]; !ok {
			unknown = append(unknown, name)
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		quoted := make([]string, 0, len(unknown))
		for _, name := range unknown {
			quoted = append(quoted, fmt.Sprintf("%q", name))
		}
		return nil, &CapabilityError{Code: string(protocol.ErrorCodeBadPayload), Message: "未知的 MaiSaka 内置工具：" + strings.Join(quoted, ", ")}
	}
	unique := make([]string, 0, len(seen))
	for name := range seen {
		unique = append(unique, name)
	}
	sort.Strings(unique)
	return unique, nil
}

func makeBuiltinToolBlocksHandler(host *Host) CapabilityHandler {
	return func(_ context.Context, pluginID, capability string, args map[string]any) (any, error) {
		return host.manageBuiltinToolBlocks(pluginID, args)
	}
}
