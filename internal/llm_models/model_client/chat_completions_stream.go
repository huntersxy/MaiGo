package model_client

// Chat Completions 流式累积：SSE delta 增量文本、<think> 前缀状态机、工具调用分片拼接
//
// 对等 MaiBot src/llm_models/model_client/openai_client.py 的 _OpenAIStreamAccumulator。
// 与 Python 一致，文本和 reasoning 全程累积，只在流结束构建一次响应；
// 文本工具调用恢复在结束构建时执行，避免已下发的调用块无法回收。

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"MaiGo/internal/llm_models/contract"

	"github.com/cloudwego/eino/schema"
)

// ---------- 流式累积 ----------

type chatThinkState int

const (
	chatThinkUnknown chatThinkState = iota
	chatThinkReasoning
	chatThinkContent
	chatThinkDone
)

type chatToolCallState struct {
	id        strings.Builder
	name      strings.Builder
	arguments strings.Builder
}

// chatCompletionsStreamBuilder SSE 增量累积器
type chatCompletionsStreamBuilder struct {
	client               *chatCompletionsClient
	mode                 string
	toolArgMode          string
	maxTokens            *int
	model                string
	responseID           string
	finishReason         string
	usage                *chatUsage
	content              strings.Builder
	refusal              strings.Builder
	reasoning            strings.Builder
	nativeReasoning      strings.Builder
	think                chatThinkState
	thinkBuffer          strings.Builder
	usingNativeReasoning bool
	// rawContent 记录未经过 <think> 解析的正文原文，供打断快照对齐 Python content_buffer
	rawContent strings.Builder
	tools      map[int]*chatToolCallState
	// tools/toolChoice 用于流结束后恢复正文中的文本工具调用
	toolInfos  []*schema.ToolInfo
	toolChoice string
	// occupiedCallIDs 请求上下文中已占用的调用 ID
	occupiedCallIDs []string
	// requestID 本次流式响应的上游请求编号，供流内错误事件对账
	requestID string
	recorder  *snapshotAttemptRecorder
	started   time.Time
}

func newChatCompletionsStreamBuilder(client *chatCompletionsClient, maxTokens *int, toolInfos []*schema.ToolInfo, toolChoice string, occupiedCallIDs []string, requestID string, recorder *snapshotAttemptRecorder, started time.Time) *chatCompletionsStreamBuilder {
	return &chatCompletionsStreamBuilder{
		client:          client,
		mode:            client.reasoningParseMode,
		toolArgMode:     client.toolArgumentParseMode,
		maxTokens:       maxTokens,
		tools:           map[int]*chatToolCallState{},
		toolInfos:       toolInfos,
		toolChoice:      toolChoice,
		occupiedCallIDs: occupiedCallIDs,
		requestID:       requestID,
		recorder:        recorder,
		started:         started,
	}
}

func (b *chatCompletionsStreamBuilder) consume(chunk chatCompletionChunk) error {
	if chunk.decodeErr != nil {
		return &ParseError{Message: "解析 OpenAI 兼容流式响应失败", Err: chunk.decodeErr}
	}
	if chunk.Error != nil {
		return chatCompletionInBandError(*chunk.Error, b.requestID)
	}
	if b.model == "" && chunk.Model != "" {
		b.model = chunk.Model
	}
	if b.responseID == "" && chunk.ID != "" {
		b.responseID = chunk.ID
	}
	if chunk.Usage != nil {
		b.usage = chunk.Usage
		if b.recorder != nil {
			details := chatUsageDetails(chunk.Usage)
			if tokenUsage := chatTokenUsage(chunk.Usage, details); tokenUsage != nil {
				b.recorder.SetReportedUsage(b.started, tokenUsage, details)
			}
		}
	}
	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]
		if b.finishReason == "" && choice.FinishReason != "" {
			b.finishReason = choice.FinishReason
		}
		if choice.Delta != nil {
			native := b.client.nativeReasoning(choice.Delta.ReasoningContent, choice.Delta.Reasoning)
			if native != "" {
				b.usingNativeReasoning = true
				b.nativeReasoning.WriteString(native)
				if b.mode != chatReasoningModeNone {
					b.reasoning.WriteString(native)
				}
			} else if text, ok := chatRawString(choice.Delta.Content); ok && text != "" {
				b.rawContent.WriteString(text)
				b.addContent(text)
			}
			if refusal, ok := chatRawString(choice.Delta.Refusal); ok && refusal != "" {
				b.refusal.WriteString(refusal)
			}
			for _, toolCall := range choice.Delta.ToolCalls {
				b.accumulateToolCall(toolCall)
			}
		}
	}
	return nil
}

func (b *chatCompletionsStreamBuilder) addContent(text string) {
	if b.mode == chatReasoningModeNone || b.mode == chatReasoningModeNative || b.usingNativeReasoning {
		b.content.WriteString(text)
		return
	}
	switch b.think {
	case chatThinkContent, chatThinkDone:
		b.content.WriteString(text)
	case chatThinkReasoning:
		b.thinkBuffer.WriteString(text)
		b.drainReasoning()
	default:
		b.thinkBuffer.WriteString(text)
		b.drainUnknown()
	}
}

func (b *chatCompletionsStreamBuilder) drainUnknown() {
	trimmed := strings.TrimLeftFunc(b.thinkBuffer.String(), unicode.IsSpace)
	if trimmed == "" {
		b.thinkBuffer.Reset()
		return
	}
	const openTag = "<think>"
	if strings.HasPrefix(trimmed, openTag) {
		b.thinkBuffer.Reset()
		b.think = chatThinkReasoning
		b.thinkBuffer.WriteString(trimmed[len(openTag):])
		b.drainReasoning()
		return
	}
	if strings.HasPrefix(openTag, trimmed) {
		b.thinkBuffer.Reset()
		b.thinkBuffer.WriteString(trimmed)
		return
	}
	b.thinkBuffer.Reset()
	b.think = chatThinkContent
	b.content.WriteString(trimmed)
}

func (b *chatCompletionsStreamBuilder) drainReasoning() {
	buffer := b.thinkBuffer.String()
	const closeTag = "</think>"
	if index := strings.Index(buffer, closeTag); index >= 0 {
		reasoningPart := buffer[:index]
		rest := buffer[index+len(closeTag):]
		b.thinkBuffer.Reset()
		b.think = chatThinkDone
		b.reasoning.WriteString(reasoningPart)
		b.content.WriteString(rest)
		return
	}
	hold := chatPartialSuffixLength(buffer, closeTag)
	b.thinkBuffer.Reset()
	b.thinkBuffer.WriteString(buffer[len(buffer)-hold:])
	b.reasoning.WriteString(buffer[:len(buffer)-hold])
}

func chatPartialSuffixLength(text, marker string) int {
	maximum := len(marker) - 1
	if len(text) < maximum {
		maximum = len(text)
	}
	for length := maximum; length > 0; length-- {
		if strings.HasSuffix(text, marker[:length]) {
			return length
		}
	}
	return 0
}

func (b *chatCompletionsStreamBuilder) accumulateToolCall(toolCall chatToolCall) {
	index := 0
	if toolCall.Index != nil {
		index = *toolCall.Index
	}
	state := b.tools[index]
	if state == nil {
		state = &chatToolCallState{}
		b.tools[index] = state
	}
	state.id.WriteString(toolCall.ID)
	if toolCall.Function != nil {
		state.name.WriteString(toolCall.Function.Name)
		if arguments, ok := chatRawString(toolCall.Function.Arguments); ok {
			state.arguments.WriteString(arguments)
		}
	}
}

// snapshotInterruptedOutput 提取已累积的原始片段，供打断后保留未完成输出
//
// 对齐 Python _OpenAIStreamAccumulator.snapshot_interrupted_output：
// 只取缓冲区原文，不解析半截工具参数；<think> 标签保持原样留在 content。
func (b *chatCompletionsStreamBuilder) snapshotInterruptedOutput() StreamPartialOutput {
	indices := make([]int, 0, len(b.tools))
	for index := range b.tools {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	calls := make([]StreamPartialToolCall, 0, len(indices))
	for _, index := range indices {
		state := b.tools[index]
		calls = append(calls, StreamPartialToolCall{
			Name:      state.name.String(),
			Arguments: state.arguments.String(),
		})
	}
	reasoning := ""
	if b.mode != chatReasoningModeNone && (b.mode == chatReasoningModeNative || b.usingNativeReasoning) {
		reasoning = b.reasoning.String()
	}
	return StreamPartialOutput{
		Reasoning: reasoning,
		Content:   b.rawContent.String(),
		ToolCalls: calls,
		ModelName: b.model,
	}
}

func (b *chatCompletionsStreamBuilder) finish() (*schema.AgenticMessage, bool, error) {
	switch b.think {
	case chatThinkUnknown:
		trimmed := strings.TrimLeftFunc(b.thinkBuffer.String(), unicode.IsSpace)
		b.thinkBuffer.Reset()
		const openTag = "<think>"
		if strings.HasPrefix(trimmed, openTag) {
			b.reasoning.WriteString(trimmed[len(openTag):])
		} else {
			b.content.WriteString(trimmed)
		}
	case chatThinkReasoning:
		b.reasoning.WriteString(b.thinkBuffer.String())
		b.thinkBuffer.Reset()
	}
	content := strings.TrimSpace(b.content.String())
	reasoning := strings.TrimSpace(b.reasoning.String())
	refusalText := strings.TrimSpace(b.refusal.String())
	truncationReason := toolTruncationReason(b.finishReason)
	if truncationReason != "" && len(b.tools) > 0 {
		return nil, false, &ParseError{Message: truncationReason}
	}
	calls, err := b.buildToolCalls()
	if err != nil {
		return nil, false, err
	}
	source := chatStandardToolCallSource(reasoning)
	chatWarnMaxTokens(b.model, b.finishReason, content, len(calls), b.maxTokens)
	hasReplay := b.client.reasoningScope != nil && b.nativeReasoning.Len() > 0
	refusalResponse := refusalText != "" || contract.IsContentFilterFinishReason(b.finishReason)
	if content == "" && reasoning == "" && len(calls) == 0 && !hasReplay && !refusalResponse {
		return nil, false, &EmptyResponseError{}
	}
	blocks := make([]*schema.ContentBlock, 0, 2+len(calls))
	blocks = append(blocks, chatReasoningBlocks(reasoning)...)
	blocks = append(blocks, chatTextBlocks(content)...)
	for _, call := range calls {
		blocks = append(blocks, chatToolCallBlock(call, source))
	}
	if refusalText != "" {
		block := schema.NewContentBlock(&schema.AssistantGenText{Text: refusalText})
		block.Extra = map[string]any{"provider_refusal": true}
		blocks = append(blocks, block)
	}
	blocks = attachChatReasoningReplay(blocks, b.client.reasoningScope, b.nativeReasoning.String())
	if len(blocks) == 0 && b.usage == nil && !refusalResponse {
		return nil, false, nil
	}
	msg := b.message(blocks)
	if truncationReason != "" {
		if msg.Extra == nil {
			msg.Extra = map[string]any{}
		}
		msg.Extra[truncationReasonExtraKey] = truncationReason
	}
	message, err := normalizeTextToolCalls(msg, b.toolInfos, b.toolChoice, b.occupiedCallIDs)
	if err != nil {
		return nil, false, &ParseError{Message: err.Error(), Err: err}
	}
	return message, true, nil
}

func (b *chatCompletionsStreamBuilder) buildToolCalls() ([]*schema.FunctionToolCall, error) {
	indices := make([]int, 0, len(b.tools))
	for index := range b.tools {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	calls := make([]*schema.FunctionToolCall, 0, len(indices))
	for _, index := range indices {
		state := b.tools[index]
		name := strings.TrimSpace(state.name.String())
		if name == "" {
			return nil, &ParseError{Message: fmt.Sprintf("响应解析失败，工具调用 %d 缺少函数名。", index)}
		}
		arguments, err := parseChatToolArguments(state.arguments.String(), b.toolArgMode)
		if err != nil {
			return nil, err
		}
		callID := strings.TrimSpace(state.id.String())
		if callID == "" {
			callID = chatGeneratedToolCallID(index)
		}
		calls = append(calls, &schema.FunctionToolCall{
			CallID:    callID,
			Name:      name,
			Arguments: chatMarshalArguments(arguments),
		})
	}
	return calls, nil
}

func (b *chatCompletionsStreamBuilder) message(blocks []*schema.ContentBlock) *schema.AgenticMessage {
	extra := map[string]any{}
	if id := strings.TrimSpace(b.responseID); id != "" {
		extra[contract.ProviderResponseIDExtraKey] = id
	}
	if b.finishReason != "" {
		extra[contract.ProviderFinishReasonExtraKey] = b.finishReason
	}
	if id := strings.TrimSpace(b.requestID); id != "" {
		extra[contract.ProviderRequestIDExtraKey] = id
	}
	var messageExtra map[string]any
	if len(extra) > 0 {
		messageExtra = extra
	}
	return &schema.AgenticMessage{
		Role:          schema.AgenticRoleTypeAssistant,
		ContentBlocks: blocks,
		ResponseMeta:  chatResponseMeta(b.usage),
		Extra:         messageExtra,
	}
}
