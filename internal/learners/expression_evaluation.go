package learners

import (
	"context"
	"errors"
	"strings"
	"sync"

	"MaiGo/internal/llm_models"
	"MaiGo/internal/prompt"

	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"
)

// 对齐 src/learners/expression_utils.py 的 check_expression_suitability

var (
	evaluationPromptOnce sync.Once
	evaluationPromptMgr  *prompt.Manager
	evaluationPromptErr  error
)

func defaultEvaluationPromptManager() *prompt.Manager {
	evaluationPromptOnce.Do(func() {
		evaluationPromptMgr, evaluationPromptErr = prompt.NewManager()
		if evaluationPromptErr != nil {
			zap.L().Debug("表达评估 prompt 管理器初始化失败", zap.Error(evaluationPromptErr))
		}
	})
	return evaluationPromptMgr
}

// ExpressionSuitabilityItem 批量表达审核的输入项
type ExpressionSuitabilityItem struct {
	Situation string
	Style     string
}

// ExpressionSuitabilityResult 单条表达审核结果
type ExpressionSuitabilityResult struct {
	Suitable  bool
	Reason    string
	ErrorText string
}

// CheckExpressionsSuitabilityBatch 批量评估多条表达方式是否适合学习
// 单条或批量解析失败时回退到单条 CheckExpressionSuitability，保证审核行为一致
func CheckExpressionsSuitabilityBatch(ctx context.Context, sessionID string, items []ExpressionSuitabilityItem) []ExpressionSuitabilityResult {
	results := make([]ExpressionSuitabilityResult, len(items))
	if len(items) == 0 {
		return results
	}
	if len(items) == 1 {
		suitable, reason, errorText := CheckExpressionSuitability(ctx, sessionID, items[0].Situation, items[0].Style)
		results[0] = ExpressionSuitabilityResult{Suitable: suitable, Reason: reason, ErrorText: errorText}
		return results
	}

	router := DefaultRegistry().ExpressionRouter()
	if router == nil {
		message := "表达评估 LLM 未配置"
		for i := range results {
			results[i] = ExpressionSuitabilityResult{
				Suitable:  false,
				Reason:    "评估表达方式时发生错误: " + message,
				ErrorText: message,
			}
		}
		return results
	}

	promptText, err := buildBatchExpressionEvaluationPrompt(items)
	if err == nil {
		if response, genErr := generateExpressionEvaluation(ctx, router, sessionID, promptText); genErr == nil {
			if parsed, ok := parseBatchExpressionEvaluationResponse(response, len(items)); ok {
				for i := range items {
					if res, exists := parsed[i]; exists {
						results[i] = res
						continue
					}
					suitable, reason, errorText := CheckExpressionSuitability(ctx, sessionID, items[i].Situation, items[i].Style)
					results[i] = ExpressionSuitabilityResult{Suitable: suitable, Reason: reason, ErrorText: errorText}
				}
				return results
			}
		}
	}

	for i, item := range items {
		suitable, reason, errorText := CheckExpressionSuitability(ctx, sessionID, item.Situation, item.Style)
		results[i] = ExpressionSuitabilityResult{Suitable: suitable, Reason: reason, ErrorText: errorText}
	}
	return results
}

func buildBatchExpressionEvaluationPrompt(items []ExpressionSuitabilityItem) (string, error) {
	payload := make([]map[string]any, 0, len(items))
	for i, item := range items {
		payload = append(payload, map[string]any{
			"index":     i + 1,
			"situation": item.Situation,
			"style":     item.Style,
		})
	}
	encoded, err := marshalJSONNoEscape(payload)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("请批量评估以下语言表达方式是否适合作为聊天表达习惯进行学习。\n\n")
	b.WriteString("评估标准：\n")
	b.WriteString("1. 表达方式或言语风格是否与使用条件或使用情景匹配\n")
	b.WriteString("2. 允许部分语法错误或口语化或缺省出现\n")
	b.WriteString("3. 表达方式不能太过特指，需要具有泛用性\n")
	b.WriteString("4. 一般不涉及具体的人名或名称\n\n")
	b.WriteString("请严格只输出一个 JSON 数组，每个元素对应输入的一条，格式为：\n")
	b.WriteString(`[{"index":1,"suitable":true,"reason":"简短理由"}]` + "\n\n")
	b.WriteString("待评估列表：\n")
	b.WriteString(encoded)
	return b.String(), nil
}

func parseBatchExpressionEvaluationResponse(raw string, count int) (map[int]ExpressionSuitabilityResult, bool) {
	decoded := ParseJSONLoose(strings.TrimSpace(raw))
	var list []any
	switch typed := decoded.(type) {
	case []any:
		list = typed
	case map[string]any:
		for _, key := range []string{"results", "items", "evaluations"} {
			if arr, ok := typed[key].([]any); ok {
				list = arr
				break
			}
		}
	}
	if len(list) == 0 {
		return nil, false
	}
	out := make(map[int]ExpressionSuitabilityResult, len(list))
	for pos, entry := range list {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		rawSuitable, hasSuitable := obj["suitable"]
		if !hasSuitable {
			continue
		}
		suitable, ok := rawSuitable.(bool)
		if !ok {
			continue
		}
		idx := pos
		if rawIdx, hasIdx := obj["index"]; hasIdx {
			switch v := rawIdx.(type) {
			case float64:
				idx = int(v) - 1
			case int:
				idx = v - 1
			case int64:
				idx = int(v) - 1
			}
		}
		if idx < 0 || idx >= count {
			continue
		}
		reason := "未提供理由"
		if rawReason, ok := obj["reason"]; ok {
			reason = NormalizeReasonText(rawReason)
		}
		out[idx] = ExpressionSuitabilityResult{
			Suitable: suitable,
			Reason:   reason,
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// CheckExpressionSuitability 单次 LLM 评估表达方式是否适合学习
// 返回 (suitable, reason, errorText)，出错时 suitable 为 false 且 errorText 为原始错误
func CheckExpressionSuitability(ctx context.Context, sessionID, situation, style string) (bool, string, string) {
	router := DefaultRegistry().ExpressionRouter()
	if router == nil {
		message := "表达评估 LLM 未配置"
		return false, "评估表达方式时发生错误: " + message, message
	}

	pm := defaultEvaluationPromptManager()
	if pm == nil {
		message := "表达评估 prompt 管理器不可用"
		if evaluationPromptErr != nil {
			message = evaluationPromptErr.Error()
		}
		return false, "评估表达方式时发生错误: " + message, message
	}

	criteria := []string{
		"表达方式或言语风格是否与使用条件或使用情景匹配",
		"允许部分语法错误或口语化或缺省出现",
		"表达方式不能太过特指，需要具有泛用性",
		"一般不涉及具体的人名或名称",
	}
	var criteriaBuilder strings.Builder
	for index, item := range criteria {
		if index > 0 {
			criteriaBuilder.WriteString("\n")
		}
		criteriaBuilder.WriteString(itoa(index + 1))
		criteriaBuilder.WriteString(". ")
		criteriaBuilder.WriteString(item)
	}

	rendered, err := pm.Render("expression_evaluation", map[string]string{
		"situation":     situation,
		"style":         style,
		"criteria_list": criteriaBuilder.String(),
	})
	if err != nil {
		return false, "评估表达方式时发生错误: " + err.Error(), err.Error()
	}

	response, err := generateExpressionEvaluation(ctx, router, sessionID, rendered)
	if err != nil {
		return false, "评估表达方式时发生错误: " + err.Error(), err.Error()
	}

	parsed, err := ParseEvaluationResponse(response)
	if err != nil {
		return false, "评估表达方式时发生错误: " + err.Error(), err.Error()
	}

	rawSuitable, hasSuitable := parsed["suitable"]
	if !hasSuitable {
		message := "评估结果缺少 suitable 字段"
		return false, "评估结果格式错误: " + message, message
	}
	suitable, ok := rawSuitable.(bool)
	if !ok {
		message := "评估结果 suitable 字段必须为 JSON 布尔类型"
		return false, "评估结果格式错误: " + message, message
	}

	reason := "未提供理由"
	if rawReason, ok := parsed["reason"]; ok {
		reason = NormalizeReasonText(rawReason)
	}
	return suitable, reason, ""
}

func generateExpressionEvaluation(ctx context.Context, router *llm.Router, sessionID, promptText string) (string, error) {
	if router == nil {
		return "", errors.New("表达评估 LLM 未配置")
	}
	resolved, client, err := router.NewClientForTask(ctx, llm.TaskLearner)
	if err != nil {
		resolved, client, err = router.NewClientForTask(ctx, llm.TaskUtils)
	}
	if err != nil {
		return "", err
	}
	_ = sessionID
	// llm_usage 的 request_type 对齐 MaiBot 的 expression.check
	ctx = llm.WithTask(ctx, "expression.check", expressionEvaluationModelName(resolved))
	message, err := client.Generate(ctx, []*schema.AgenticMessage{
		schema.UserAgenticMessage(promptText),
	})
	if err != nil {
		return "", err
	}
	return agenticMessageText(message), nil
}

func expressionEvaluationModelName(resolved llm.ResolvedRoute) string {
	if name := strings.TrimSpace(resolved.MaiBotModel); name != "" {
		return name
	}
	if name := strings.TrimSpace(resolved.Profile.ModelName); name != "" {
		return name
	}
	return strings.TrimSpace(resolved.Config.Model)
}

func agenticMessageText(message *schema.AgenticMessage) string {
	if message == nil {
		return ""
	}
	var builder strings.Builder
	for _, block := range message.ContentBlocks {
		if block == nil {
			continue
		}
		switch block.Type {
		case schema.ContentBlockTypeUserInputText:
			if block.UserInputText != nil {
				builder.WriteString(block.UserInputText.Text)
			}
		case schema.ContentBlockTypeAssistantGenText:
			if block.AssistantGenText != nil {
				builder.WriteString(block.AssistantGenText.Text)
			}
		}
	}
	return strings.TrimSpace(builder.String())
}
