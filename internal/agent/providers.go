package agent

import (
	"context"
	"fmt"

	"github.com/bytedance/sonic"

	"MaiGo/internal/agent/files"
	"MaiGo/internal/files"
)

// FileToolHost 文件工具宿主，端口定义在 files 模块（对应 src/files/provider.py）
type FileToolHost = filesvc.FileToolHost

// AgentToolProvider 对齐 src/agent/provider.py
type AgentToolProvider struct {
	host         AgentToolHost
	status       func() map[string]any
	cancelTask   func(taskID, scopeKey string) (map[string]any, error)
	resetSession func(scopeKey string) (map[string]any, error)
}

// NewAgentToolProvider 创建传话、状态与会话控制工具提供者
func NewAgentToolProvider(
	host AgentToolHost,
	status func() map[string]any,
	cancelTask func(taskID, scopeKey string) (map[string]any, error),
	resetSession func(scopeKey string) (map[string]any, error),
) *AgentToolProvider {
	return &AgentToolProvider{
		host:         host,
		status:       status,
		cancelTask:   cancelTask,
		resetSession: resetSession,
	}
}

// ProviderName 实现 ToolProvider
func (p *AgentToolProvider) ProviderName() string { return "agent" }

// Tools 实现 ToolProvider
func (p *AgentToolProvider) Tools() []ToolDefinition {
	return toolDefinitions(agentfiles.AgentSpecs(), &agentToolsAdapter{
		agent:        p.host,
		status:       p.status,
		cancelTask:   p.cancelTask,
		resetSession: p.resetSession,
	})
}

// FileToolProvider 对齐 src/files/provider.py
type FileToolProvider struct {
	host FileToolHost
}

// NewFileToolProvider 创建文件工具提供者
func NewFileToolProvider(host FileToolHost) *FileToolProvider {
	return &FileToolProvider{host: host}
}

// ProviderName 实现 ToolProvider
func (p *FileToolProvider) ProviderName() string { return "files" }

// Tools 实现 ToolProvider
func (p *FileToolProvider) Tools() []ToolDefinition {
	specs := filesvc.FileToolSpecs()
	out := make([]ToolDefinition, 0, len(specs))
	for _, spec := range specs {
		spec := spec
		out = append(out, ToolDefinition{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.Schema,
			Handler: func(ctx context.Context, args map[string]any) (ToolResult, error) {
				payload, err := filesvc.InvokeFileTool(ctx, spec.Name, args, p.host)
				if err != nil {
					return ToolResult{IsError: true, Text: err.Error()}, nil
				}
				text, marshalErr := sonic.ConfigStd.Marshal(payload)
				if marshalErr != nil {
					return ToolResult{}, marshalErr
				}
				return ToolResult{Text: string(text), Structured: payload}, nil
			},
		})
	}
	return out
}

func toolDefinitions(specs []agentfiles.Spec, host agentfiles.Host) []ToolDefinition {
	out := make([]ToolDefinition, 0, len(specs))
	for _, spec := range specs {
		spec := spec
		out = append(out, ToolDefinition{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.Schema,
			Handler: func(ctx context.Context, args map[string]any) (ToolResult, error) {
				result := agentfiles.Invoke(ctx, spec.Name, args, host)
				if result.Failed {
					return ToolResult{IsError: true, Text: result.ErrorMessage}, nil
				}
				images := make([]ToolImage, 0, len(result.Images))
				for _, image := range result.Images {
					images = append(images, ToolImage{Data: image.Data, MIMEType: image.MIMEType})
				}
				return ToolResult{Text: result.Content, Structured: result.Structured, Images: images}, nil
			},
		})
	}
	return out
}

type agentToolsAdapter struct {
	agent        AgentToolHost
	status       func() map[string]any
	cancelTask   func(taskID, scopeKey string) (map[string]any, error)
	resetSession func(scopeKey string) (map[string]any, error)
}

func (a *agentToolsAdapter) TellAgent(ctx context.Context, text, target string, images []string) (map[string]any, error) {
	if a.agent == nil {
		return nil, fmt.Errorf("Agent 传话通道未接线")
	}
	return a.agent.TellAgent(ctx, text, target, images)
}

func (a *agentToolsAdapter) AgentStatus(ctx context.Context) (map[string]any, []agentfiles.Image, error) {
	_ = ctx
	raw := map[string]any{}
	if a.status != nil {
		raw = a.status()
	}
	payload, images := agentfiles.StatusPayload(raw)
	return payload, images, nil
}

func (a *agentToolsAdapter) AgentChats(ctx context.Context) ([]map[string]any, error) {
	if a.agent == nil {
		return nil, fmt.Errorf("Agent 聊天列表通道未接线")
	}
	return a.agent.ListAgentChats(ctx)
}

func (a *agentToolsAdapter) AgentRecent(ctx context.Context, target string, limit int) (map[string]any, error) {
	if a.agent == nil {
		return nil, fmt.Errorf("Agent 最近消息通道未接线")
	}
	return a.agent.RecentAgentMessages(ctx, target, limit)
}

func (a *agentToolsAdapter) AgentCancel(_ context.Context, taskID, scopeKey string) (map[string]any, error) {
	if a.cancelTask == nil {
		return nil, fmt.Errorf("Agent 任务取消通道未接线")
	}
	return a.cancelTask(taskID, scopeKey)
}

func (a *agentToolsAdapter) AgentResetSession(_ context.Context, scopeKey string) (map[string]any, error) {
	if a.resetSession == nil {
		return nil, fmt.Errorf("Agent 会话重置通道未接线")
	}
	return a.resetSession(scopeKey)
}
