package contract

import "strings"

const (
	ProviderResponseIDExtraKey   = "provider_response_id"
	ProviderFinishReasonExtraKey = "provider_finish_reason"
	ProviderRequestIDExtraKey    = "provider_request_id"
)

// IsContentFilterFinishReason 判断 OpenAI 兼容 finish_reason 是否为内容过滤拒答
func IsContentFilterFinishReason(reason string) bool {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	return normalized == "content_filter" || normalized == "content-filter"
}

// IsGeminiSafetyFinishReason 判断 Gemini finishReason/blockReason 是否为安全类拒答
func IsGeminiSafetyFinishReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "SAFETY", "PROHIBITED_CONTENT", "BLOCKLIST", "RECITATION", "SPII",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return true
	default:
		return false
	}
}

// IsAnthropicRefusalStopReason 判断 Anthropic stop_reason 是否为拒答
func IsAnthropicRefusalStopReason(reason string) bool {
	return strings.EqualFold(strings.TrimSpace(reason), "refusal")
}
