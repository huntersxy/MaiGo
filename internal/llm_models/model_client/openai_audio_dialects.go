package model_client

// 对齐 MaiBot src/llm_models/openai_compat.py 的 ASR 方言：
//   - `audio_transcription_path` 自定义相对转写端点
//   - 小米 MiMo / `mimo-*-asr` 走 Chat Completions 的 input_audio 协议
//   - `asr_protocol=deepseek` / `asr_protocol=chat_completions` 显式选择协议

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/eino/schema"
)

const chatCompletionsAudioTranscriptionPath = "/chat/completions"

// asrForeignExtraKeys 只属于嵌入、TTS、聊天方言或回复器路由的 extra_params，不能进入 ASR 请求体
var asrForeignExtraKeys = []string{
	"image_embedding_input", "image_embedding_body",
	"embedding_path", "embedding_input", "embedding_body", "embedding_response_path",
	"embedding_protocol",
	"voice_id", "tts_protocol", "tts_path", "tts_body",
	"prompt_profile",
	"replay_reasoning_content", "merge_extra_tools", "reasoning_field",
}

func stripASRForeignExtraKeys(extra map[string]any) {
	for _, key := range asrForeignExtraKeys {
		delete(extra, key)
	}
}

// normalizeASRProtocolName 归一化 asr_protocol，空值返回空串
func normalizeASRProtocolName(raw any) string {
	text, ok := raw.(string)
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(text))
}

// normalizeRelativeEndpoint 校验并规范化 OpenAI 兼容相对端点
func normalizeRelativeEndpoint(raw any, paramName string) (string, error) {
	if raw == nil {
		return "", nil
	}
	text, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s 必须是相对路径字符串", paramName)
	}
	path := strings.TrimSpace(text)
	if path == "" {
		return "", fmt.Errorf("%s 必须是非空相对路径字符串", paramName)
	}
	if strings.Contains(path, "://") || strings.HasPrefix(path, "//") {
		return "", fmt.Errorf("%s 只能填写相对路径，不能包含协议或主机地址", paramName)
	}
	if strings.ContainsAny(path, "?#\\ \t\r\n") {
		return "", fmt.Errorf("%s 不能包含查询参数、片段或空白字符", paramName)
	}
	stripped := strings.TrimLeft(path, "/")
	if stripped == "" {
		return "", fmt.Errorf("%s 必须是非空相对路径字符串", paramName)
	}
	normalized := "/" + stripped
	for _, segment := range strings.Split(normalized, "/") {
		if segment == ".." {
			return "", fmt.Errorf("%s 不能包含 .. 路径片段", paramName)
		}
	}
	return normalized, nil
}

// matchesMimoASRModel 匹配小米 MiMo 官方或 `mimo-*-asr` 命名模型
func matchesMimoASRModel(baseURL, modelType, modelIdentifier string) bool {
	if modelType != "asr" {
		return false
	}
	normalized := strings.ToLower(strings.TrimSpace(modelIdentifier))
	if !strings.Contains(normalized, "asr") {
		return false
	}
	if strings.HasPrefix(normalized, "mimo-") {
		return true
	}
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	return err == nil && strings.EqualFold(parsed.Hostname(), "api.xiaomimimo.com")
}

// transcribeViaChatCompletions 使用 Chat Completions input_audio 协议转写
func (t *openAIAudioTranscriber) transcribeViaChatCompletions(
	ctx context.Context,
	recorder *snapshotAttemptRecorder,
	started time.Time,
	req AudioTranscriptionRequest,
	extra map[string]any,
	audioBytes []byte, customPath string,
) (AudioTranscriptionResult, error) {
	prepared, err := PrepareChatCompletionsAudio(audioBytes)
	if err != nil {
		return AudioTranscriptionResult{}, t.snapshotFailure(ctx, recorder, started, req, nil, &ParseError{Message: err.Error(), Err: err})
	}
	format := strings.TrimPrefix(strings.ToLower(path.Ext(prepared.Name)), ".")
	if format == "" {
		format = "wav"
	}
	delete(extra, "asr_protocol")
	delete(extra, "audio_transcription_path")
	overrides := splitAudioTranscriptionOverrides(extra)
	payload := map[string]any{
		"model": t.client.model,
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{map[string]any{
				"type":        "input_audio",
				"input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(prepared.Data), "format": format},
			}},
		}},
	}
	for key, value := range overrides.body {
		switch key {
		case "model", "messages":
			continue
		}
		payload[key] = value
	}
	encoded, err := sonic.Marshal(payload)
	if err != nil {
		return AudioTranscriptionResult{}, t.snapshotFailure(ctx, recorder, started, req, nil, &ParseError{Message: err.Error(), Err: err})
	}
	if customPath == "" {
		customPath = chatCompletionsAudioTranscriptionPath
	}
	endpoint := strings.TrimRight(t.client.baseURL, "/") + customPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return AudioTranscriptionResult{}, t.snapshotFailure(ctx, recorder, started, req, nil, &NetworkError{Message: err.Error(), Err: err})
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if t.client.apiKey != "" {
		httpReq.Header.Set(authorizationHeader, "Bearer "+t.client.apiKey)
	}
	for key, value := range overrides.headers {
		httpReq.Header.Set(key, value)
	}
	if len(overrides.query) > 0 {
		query := httpReq.URL.Query()
		for key, value := range overrides.query {
			query.Set(key, value)
		}
		httpReq.URL.RawQuery = query.Encode()
	}
	providerRequest := map[string]any{
		"base_url":       t.client.baseURL,
		"endpoint":       chatCompletionsAudioTranscriptionPath,
		"method":         http.MethodPost,
		"operation":      "chat.completions.audio_transcription",
		"request_format": "chat_completions_input_audio",
		"file_name":      prepared.Name,
		"model":          t.client.model,
		"extra_body":     overrides.body,
		"extra_headers":  overrides.headers,
		"extra_query":    overrides.query,
		"organization":   t.client.cfg.Organization,
		"project":        t.client.cfg.Project,
	}
	raw, err := t.do(httpReq)
	if err != nil {
		return AudioTranscriptionResult{}, t.snapshotFailure(ctx, recorder, started, req, providerRequest, err)
	}
	text, usage, err := parseChatCompletionsTranscriptionResponse(raw)
	if err != nil {
		return AudioTranscriptionResult{}, t.snapshotFailure(ctx, recorder, started, req, providerRequest, err)
	}
	return AudioTranscriptionResult{Text: text, Usage: usage, Raw: raw}, nil
}

// parseChatCompletionsTranscriptionResponse 读取 choices[0].message.content 文本与用量
func parseChatCompletionsTranscriptionResponse(raw []byte) (string, *schema.TokenUsage, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", nil, &ParseError{Message: "Chat Completions 转写响应不是 JSON 对象", Err: err}
	}
	usage := extractTranscriptionUsage(payload)
	choices, _ := payload["choices"].([]any)
	if len(choices) == 0 {
		return "", usage, &ParseError{Message: "Chat Completions 转写响应缺少 choices"}
	}
	first, _ := choices[0].(map[string]any)
	message, _ := first["message"].(map[string]any)
	switch content := message["content"].(type) {
	case string:
		if strings.TrimSpace(content) == "" {
			return "", usage, &ParseError{Message: "Chat Completions 转写响应缺少文本内容"}
		}
		return content, usage, nil
	case []any:
		var builder strings.Builder
		for _, item := range content {
			part, _ := item.(map[string]any)
			if text, _ := part["text"].(string); text != "" {
				builder.WriteString(text)
			}
		}
		if strings.TrimSpace(builder.String()) == "" {
			return "", usage, &ParseError{Message: "Chat Completions 转写响应缺少文本内容"}
		}
		return builder.String(), usage, nil
	default:
		return "", usage, &ParseError{Message: "Chat Completions 转写响应缺少文本内容"}
	}
}
