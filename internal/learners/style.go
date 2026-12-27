package learners

import "strings"

// 对齐 src/learners/expression_style_utils.py

var promptExampleExpressionStyles = map[string]struct{}{
	"我嘞个xxxx": {},
	"对对对":     {},
	"这么强！":    {},
}

// NormalizeExpressionStyleForLearning 仅从新增风格中移除一次 prompt 示例带出的"使用"前缀
func NormalizeExpressionStyleForLearning(style string, originalStyles ...string) string {
	normalized := strings.TrimSpace(style)
	for _, orig := range originalStyles {
		if normalized == strings.TrimSpace(orig) {
			return normalized
		}
	}
	return strings.TrimSpace(strings.TrimPrefix(normalized, "使用"))
}

// IsPromptExampleExpressionStyle 判断是否为 prompt 示例泄漏
func IsPromptExampleExpressionStyle(style string) bool {
	_, ok := promptExampleExpressionStyles[NormalizeExpressionStyleForLearning(style)]
	return ok
}
