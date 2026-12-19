package contract

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ProviderErrorDetails 是 Provider 错误体中可直接展示的字段。
type ProviderErrorDetails struct {
	Code    string
	Type    string
	Message string
}

// ProviderDetails 解析常见的 OpenAI 兼容错误体，同时保留纯文本响应。
func (e *HTTPStatusError) ProviderDetails() ProviderErrorDetails {
	if e == nil {
		return ProviderErrorDetails{}
	}
	return ParseProviderError(e.Message)
}

// ParseProviderError 解析 {"error":{"code":"...","message":"..."}} 及其常见变体。
func ParseProviderError(raw string) ProviderErrorDetails {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ProviderErrorDetails{}
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return ProviderErrorDetails{Message: trimmed}
	}

	if nested, ok := envelope["error"]; ok {
		details := parseProviderErrorObject(nested)
		if details.Message != "" || details.Code != "" || details.Type != "" {
			return details
		}
	}
	return parseProviderErrorFields(envelope)
}

func parseProviderErrorObject(raw json.RawMessage) ProviderErrorDetails {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ProviderErrorDetails{}
	}
	if trimmed[0] == '"' {
		var message string
		if json.Unmarshal(trimmed, &message) == nil {
			return ProviderErrorDetails{Message: strings.TrimSpace(message)}
		}
		return ProviderErrorDetails{}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(trimmed, &fields) != nil {
		return ProviderErrorDetails{}
	}
	return parseProviderErrorFields(fields)
}

func parseProviderErrorFields(fields map[string]json.RawMessage) ProviderErrorDetails {
	return ProviderErrorDetails{
		Code:    providerErrorString(fields["code"]),
		Type:    providerErrorString(fields["type"]),
		Message: strings.TrimSpace(providerErrorString(fields["message"])),
	}
}

func providerErrorString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var value string
	if trimmed[0] == '"' && json.Unmarshal(trimmed, &value) == nil {
		return value
	}
	return string(trimmed)
}
