package agent

import "errors"

var (
	// ErrDisabled 外接 Agent 未启用
	ErrDisabled = errors.New("acpagent: 外接 Agent 未启用")

	// ErrNotConnected ACP 桥未建立或已关闭
	ErrNotConnected = errors.New("acpagent: ACP 未连接")

	// ErrPermissionDenied 调用方无权执行该 Agent 操作
	ErrPermissionDenied = errors.New("acpagent: 无权执行该操作")

	// ErrInvalidOperation 请求参数或会话状态不满足前置条件
	ErrInvalidOperation = errors.New("acpagent: 请求参数或状态无效")
)

// WriteTimeoutError ACP 传输层写入或排空超时
type WriteTimeoutError struct {
	Message string
}

func (e *WriteTimeoutError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// CapacityDeferredError 会话驻留名额暂满，任务保持排队等待其他会话释放
type CapacityDeferredError struct {
	Message string
}

func (e *CapacityDeferredError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}
