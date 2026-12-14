package model_client

// 对齐 MaiBot src/llm_models/model_client/image_embedding_protocols.py 的文本嵌入通道：
// `embedding_protocol` 显式指定百炼/方舟原生协议时，文本与图片共用同一套端点和响应结构。

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

const (
	embeddingProtocolKey       = "embedding_protocol"
	embeddingProtocolDashScope = "dashscope"
	embeddingProtocolArk       = "ark"
	embeddingProtocolSilicon   = "siliconflow"
)

// embeddingForeignExtraKeys 只属于 ASR、TTS、聊天方言或回复器路由的 extra_params，不能进入嵌入请求
var embeddingForeignExtraKeys = []string{
	"audio_transcription_path", "asr_protocol",
	"voice_id", "tts_protocol", "tts_path", "tts_body",
	"prompt_profile",
	"replay_reasoning_content", "merge_extra_tools", "reasoning_field",
}

func stripEmbeddingForeignExtraKeys(extra map[string]any) {
	for _, key := range embeddingForeignExtraKeys {
		delete(extra, key)
	}
}

// embeddingProtocolOverride 读取并校验显式 embedding_protocol
func embeddingProtocolOverride(extraParams map[string]any) (string, error) {
	raw, ok := extraParams[embeddingProtocolKey]
	if !ok || raw == nil {
		return "", nil
	}
	text, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("extra_params.embedding_protocol 必须是非空字符串")
	}
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return "", nil
	}
	switch text {
	case embeddingProtocolDashScope, embeddingProtocolArk, embeddingProtocolSilicon:
		return text, nil
	default:
		return "", fmt.Errorf("不支持的嵌入协议: %s（可选：ark, dashscope, siliconflow）", text)
	}
}

// resolveNativeEmbeddingProtocol 优先使用显式协议，否则按官方地址自动识别
func resolveNativeEmbeddingProtocol(baseURL string, extraParams map[string]any) (string, error) {
	protocol, err := embeddingProtocolOverride(extraParams)
	if err != nil {
		return "", err
	}
	if protocol != "" {
		return protocol, nil
	}
	return resolveNativeImageEmbeddingProtocol(baseURL), nil
}

// embedTextNative 使用原生多模态嵌入协议生成文本向量
func (c *openAIEmbeddingClient) embedTextNative(ctx context.Context, protocol, text string) (EmbeddingResult, error) {
	if protocol == embeddingProtocolSilicon {
		return EmbeddingResult{}, fmt.Errorf("siliconflow 文本嵌入使用 OpenAI 兼容 /embeddings 通道")
	}
	extraParams := imageExtraParams(c.cfg.ExtraParams)
	delete(extraParams, embeddingProtocolKey)
	stripEmbeddingForeignExtraKeys(extraParams)
	for _, key := range []string{"image_embedding_input", "image_embedding_body"} {
		delete(extraParams, key)
	}
	request, err := buildNativeTextEmbeddingRequest(protocol, c.cfg.BaseURL, c.cfg.Model, text, extraParams)
	if err != nil {
		return EmbeddingResult{}, err
	}
	raw, err := c.executeImageEmbeddingRequest(ctx, request.EndpointURL, request.Payload, imageRequestOverrides{
		Headers: request.ExtraHeaders,
		Query:   request.ExtraQuery,
	})
	if err != nil {
		return EmbeddingResult{}, fmt.Errorf("%s 文本嵌入失败: %w", protocol, err)
	}
	vector, usage, err := parseNativeImageEmbeddingResponse(protocol, raw)
	if err != nil {
		return EmbeddingResult{}, err
	}
	protocolHash, err := nativeTextEmbeddingFingerprint(request, c.cfg.Model)
	if err != nil {
		return EmbeddingResult{}, err
	}
	return EmbeddingResult{
		Embedding:       vector,
		Model:           stringOrEmpty(c.cfg.Model),
		ModelIdentifier: c.cfg.Model,
		APIProvider:     c.cfg.ProviderName,
		RequestProtocol: protocolHash,
		Usage:           usage,
	}, nil
}

// buildNativeTextEmbeddingRequest 构造原生文本嵌入请求
func buildNativeTextEmbeddingRequest(
	protocol string,
	baseURL string,
	modelIdentifier string,
	text string,
	extraParams map[string]any,
) (nativeImageEmbeddingRequest, error) {
	extra := imageExtraParams(extraParams)
	delete(extra, embeddingProtocolKey)
	headers, err := popImageEmbeddingMapping(extra, "headers")
	if err != nil {
		return nativeImageEmbeddingRequest{}, err
	}
	query, err := popImageEmbeddingMapping(extra, "query")
	if err != nil {
		return nativeImageEmbeddingRequest{}, err
	}
	bodyMapping, err := popImageEmbeddingMapping(extra, "body")
	if err != nil {
		return nativeImageEmbeddingRequest{}, err
	}
	merged := make(map[string]any, len(bodyMapping)+len(extra))
	for key, value := range bodyMapping {
		merged[key] = value
	}
	for key, value := range extra {
		merged[key] = value
	}
	endpointURL, err := buildNativeImageEmbeddingEndpointURL(baseURL, protocol)
	if err != nil {
		return nativeImageEmbeddingRequest{}, err
	}
	var payload map[string]any
	var semanticParams map[string]any
	switch protocol {
	case embeddingProtocolDashScope:
		payload, semanticParams, err = buildDashScopeTextEmbeddingPayload(merged, modelIdentifier, text)
	case embeddingProtocolArk:
		payload, semanticParams, err = buildArkTextEmbeddingPayload(merged, modelIdentifier, text)
	default:
		err = fmt.Errorf("未知的嵌入原生协议: %s", protocol)
	}
	if err != nil {
		return nativeImageEmbeddingRequest{}, err
	}
	extraHeaders := make(map[string]string, len(headers))
	for key, value := range headers {
		extraHeaders[pythonString(key)] = pythonString(value)
	}
	return nativeImageEmbeddingRequest{
		Protocol:       protocol,
		EndpointURL:    endpointURL,
		Payload:        payload,
		SemanticParams: semanticParams,
		ExtraHeaders:   extraHeaders,
		ExtraQuery:     query,
	}, nil
}

func buildDashScopeTextEmbeddingPayload(extra map[string]any, modelIdentifier, text string) (map[string]any, map[string]any, error) {
	for _, key := range dashScopeImageEmbeddingReservedKeys {
		if _, ok := extra[key]; ok {
			return nil, nil, imageEmbeddingReservedConflictError(embeddingProtocolDashScope, key)
		}
	}
	parameters := map[string]any{}
	if raw, ok := extra["parameters"]; ok {
		delete(extra, "parameters")
		if raw != nil {
			mapping, ok := raw.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("extra_params.parameters 必须是对象")
			}
			for key, value := range mapping {
				parameters[key] = value
			}
		}
	}
	if dimensions, ok := extra["dimensions"]; ok {
		delete(extra, "dimensions")
		if dimensions != nil {
			parameters["dimension"] = dimensions
		}
	}
	payload := map[string]any{
		"model": modelIdentifier,
		"input": map[string]any{"contents": []any{map[string]any{"text": text}}},
	}
	if len(parameters) > 0 {
		payload["parameters"] = parameters
	}
	for key, value := range extra {
		payload[key] = value
	}
	semanticParams := make(map[string]any, len(parameters)+len(extra))
	for key, value := range parameters {
		semanticParams[key] = value
	}
	for key, value := range extra {
		semanticParams[key] = value
	}
	return payload, semanticParams, nil
}

func buildArkTextEmbeddingPayload(extra map[string]any, modelIdentifier, text string) (map[string]any, map[string]any, error) {
	for _, key := range arkImageEmbeddingReservedKeys {
		if _, ok := extra[key]; ok {
			return nil, nil, imageEmbeddingReservedConflictError(embeddingProtocolArk, key)
		}
	}
	payload := map[string]any{
		"model":           modelIdentifier,
		"input":           []any{map[string]any{"type": "text", "text": text}},
		"encoding_format": "float",
	}
	for key, value := range extra {
		payload[key] = value
	}
	semanticParams := make(map[string]any, len(extra))
	for key, value := range extra {
		semanticParams[key] = value
	}
	return payload, semanticParams, nil
}

func nativeTextEmbeddingFingerprint(request nativeImageEmbeddingRequest, modelIdentifier string) (string, error) {
	parsed, err := url.Parse(request.EndpointURL)
	endpointPath := request.EndpointURL
	if err == nil {
		endpointPath = parsed.Path
	}
	return imageEmbeddingHash(map[string]any{
		"endpoint":         endpointPath,
		"model":            modelIdentifier,
		"protocol_version": request.Protocol + "_text_embedding_v1",
		"semantic_params":  request.SemanticParams,
	})
}
