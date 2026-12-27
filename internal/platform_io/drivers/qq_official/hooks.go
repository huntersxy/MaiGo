package qq_official

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"MaiGo/internal/platform_io"
	"MaiGo/internal/plugin_runtime/capabilities"
)

// InboundSink 入站投递面：只允许 ReceiveGatewayMessage
type InboundSink interface {
	ReceiveGatewayMessage(ctx context.Context, request capabilities.PluginGatewayInboundRequest, message map[string]any) (bool, map[string]any, error)
}

// LocalAPIInvoker 调用其他原生适配器 LocalAPI（如 snowluma identity）
type LocalAPIInvoker interface {
	InvokeAPI(ctx context.Context, pluginID, componentName string, args map[string]any, timeoutMS int64) (map[string]any, error)
}

type LocalAPIBinder interface {
	SetAPILocalHandler(name, pluginID string, metadata map[string]any, handler func(ctx context.Context, pluginID, componentName string, args map[string]any) (any, error)) bool
	RemoveAPIsByPlugin(pluginID string) int
}

// HostHooks 适配器与 Host 的交互面。
type HostHooks struct {
	Inbound            InboundSink
	APIs               LocalAPIBinder
	InvokeAPI          LocalAPIInvoker
	ReportGatewayState func(ctx context.Context, state *RuntimeState) error
	RegisterDriver     func(ctx context.Context, adapter platformio.Adapter) error
	DataDir            func() string
	InstanceRoot       func() string
	ConfigPath         func() (string, error)
	ResolveFile        platformio.PluginFileResolver
}

func driverID() string {
	return "gateway:" + PluginID + ":" + GatewayName
}

func resolveDataDir(hooks *HostHooks) string {
	if hooks != nil && hooks.DataDir != nil {
		if dir := strings.TrimSpace(hooks.DataDir()); dir != "" {
			return dir
		}
	}
	return filepath.Join("data", "plugins", PluginID)
}

func deliverInbound(ctx context.Context, sink InboundSink, accountID string, message map[string]any) (bool, error) {
	if sink == nil {
		return false, fmt.Errorf("入站端口未接线")
	}
	messageID := asString(message["message_id"])
	scene := "private"
	target := ""
	if info, ok := message["message_info"].(map[string]any); ok {
		if groupInfo, ok := info["group_info"].(map[string]any); ok {
			if gid := asString(groupInfo["group_id"]); gid != "" {
				scene = "group"
				target = gid
			}
		}
		if target == "" {
			if userInfo, ok := info["user_info"].(map[string]any); ok {
				target = asString(userInfo["user_id"])
			}
		}
	}
	dedupeKey := messageID
	if encoded, err := json.Marshal([]string{accountID, scene, target, messageID}); err == nil {
		dedupeKey = string(encoded)
	}
	request := capabilities.PluginGatewayInboundRequest{
		PluginID:          PluginID,
		GatewayName:       GatewayName,
		DriverID:          driverID(),
		Platform:          PlatformQQ,
		AccountID:         accountID,
		Scope:             "",
		ExternalMessageID: messageID,
		DedupeKey:         dedupeKey,
	}
	accepted, _, err := sink.ReceiveGatewayMessage(ctx, request, message)
	return accepted, err
}
