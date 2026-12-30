package replyer

import (
	"regexp"
	"strings"
	"unicode"

	"MaiGo/internal/llm_models/contract"
)

var (
	upstreamRefusalSpaceBeforePunct = regexp.MustCompile(`\s+([,.!?;:])`)
	upstreamRefusalQuotedSpace      = regexp.MustCompile(`\s*'\s*`)
	upstreamRefusalEnglishPattern   = regexp.MustCompile(
		`^(?:(?:sorry|apologies|i am sorry|i'm sorry)[,! ]*)?i\s+(?:have\s+not|haven't|havent)\s+learned\s+how\s+to\s+answer\s+this\s+question\s+yet(?:\s*,\s*|\s+)and\s+(?:i\s+)?(?:cannot|can't|can not)\s+provide\s+(?:any\s+)?relevant\s+information\s+at\s+this\s+time\s*[.!]*$`,
	)
	upstreamRefusalChinesePattern = regexp.MustCompile(
		`^(?:(?:很|非常)?(?:抱歉|对不起)[,:]?)?(?:` +
			`(?:这个|该|此)?问题我(?:还)?(?:没有|没)学会(?:(?:如何|怎么|怎样)?回答)?` +
			`|我(?:还)?(?:没有|没)学会(?:(?:如何|怎么|怎样)?回答)?(?:这个|该|此)?问题` +
			`)(?:(?:所以|因此)?[,:]?(?:暂时|目前|现在)?(?:还)?无法(?:为你|为您)?提供(?:相关(?:的)?(?:信息|内容|回答)|相关信息))?[.!?]*$`,
	)
)

// detectUpstreamRefusal 识别上游模型返回的固定拒答兜底文案，返回命中原因
func detectUpstreamRefusal(text string) string {
	normalized := normalizeUpstreamRefusalText(text)
	if normalized == "" {
		return ""
	}
	if upstreamRefusalEnglishPattern.MatchString(normalized) {
		return "english_canned_refusal"
	}
	compact := strings.ReplaceAll(normalized, " ", "")
	if upstreamRefusalChinesePattern.MatchString(compact) {
		return "chinese_canned_refusal"
	}
	return ""
}

// detectUpstreamRefusalResult 同时识别兜底文案与 Provider 明确返回的拒答元信息
func detectUpstreamRefusalResult(result GenerationResult) (string, string) {
	text := strings.TrimSpace(result.ResponseText())
	if text == "" {
		text = strings.TrimSpace(result.ProviderRefusalText)
	}
	if reason := upstreamRefusalFromMetadata(result); reason != "" {
		return reason, text
	}
	if result.ProviderRefusal {
		return "provider_refusal", text
	}
	if reason := detectUpstreamRefusal(text); reason != "" {
		return reason, text
	}
	return "", ""
}

func upstreamRefusalFromMetadata(result GenerationResult) string {
	finishReason := strings.TrimSpace(result.FinishReason)
	if contract.IsContentFilterFinishReason(finishReason) {
		return "finish_reason_content_filter"
	}
	if contract.IsGeminiSafetyFinishReason(finishReason) {
		return "gemini_finish_reason_" + strings.ToLower(finishReason)
	}
	if contract.IsAnthropicRefusalStopReason(result.StopReason) {
		return "stop_reason_refusal"
	}
	return ""
}

func normalizeUpstreamRefusalText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(text))
	lastSpace := false
	writeSpace := func() {
		if !lastSpace && builder.Len() > 0 {
			builder.WriteByte(' ')
			lastSpace = true
		}
	}
	for _, r := range text {
		switch r {
		case '\u00a0', '\u200b', '\u200c', '\u200d', '\ufeff':
			writeSpace()
			continue
		case '\u2018', '\u2019', '\u201b', '\u2032', '`', '\u00b4':
			r = '\''
		case '\u201c', '\u201d', '\u201e', '\u00ab', '\u00bb':
			r = '"'
		case '\uff0c', '\u3001':
			r = ','
		case '\u3002':
			r = '.'
		case '\uff01':
			r = '!'
		case '\uff1f':
			r = '?'
		case '\uff1a':
			r = ':'
		case '\uff1b':
			r = ';'
		case '\u2026':
			lastSpace = false
			builder.WriteString("...")
			continue
		}
		if unicode.IsSpace(r) {
			writeSpace()
			continue
		}
		lastSpace = false
		builder.WriteRune(unicode.ToLower(r))
	}
	out := strings.TrimSpace(builder.String())
	out = upstreamRefusalSpaceBeforePunct.ReplaceAllString(out, "$1")
	out = upstreamRefusalQuotedSpace.ReplaceAllString(out, "'")
	for len(out) >= 2 {
		if (out[0] == '"' && out[len(out)-1] == '"') || (out[0] == '\'' && out[len(out)-1] == '\'') {
			out = strings.TrimSpace(out[1 : len(out)-1])
			continue
		}
		break
	}
	return out
}

func summarizeUpstreamRefusalOutput(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	summary := strings.Join(fields, " ")
	runes := []rune(summary)
	if len(runes) > 200 {
		return string(runes[:200]) + "..."
	}
	return summary
}
