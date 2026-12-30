package replyer

import (
	"os"
	"slices"
	"strconv"
	"strings"

	"MaiGo/internal/llm_models"
)

const (
	defaultReplyerImageLimit     = 3
	replyerImageLimitEnv         = "MAIGO_REPLYER_MAX_IMAGES"
	replyerImageLimitPlaceholder = "[图片已省略]"
)

func replyerImageLimit(existingLimit int) int {
	limit, err := strconv.Atoi(strings.TrimSpace(os.Getenv(replyerImageLimitEnv)))
	if err != nil || limit < 0 {
		limit = defaultReplyerImageLimit
	}
	return min(limit, resolveMaxImageNum(existingLimit))
}

func countReplyerImages(items []llm.ContextItem) int {
	count := 0
	for _, item := range items {
		for _, part := range item.Parts {
			if part.Type == llm.ContextPartImage {
				count++
			}
		}
	}
	return count
}

func limitReplyerImages(items []llm.ContextItem, limit int) []llm.ContextItem {
	if limit < 0 {
		limit = 0
	}
	count := countReplyerImages(items)
	if count <= limit {
		return items
	}
	items = slices.Clone(items)
	remaining := count - limit
	for index := range items {
		if remaining == 0 {
			break
		}
		items[index].Parts = slices.Clone(items[index].Parts)
		for partIndex, part := range items[index].Parts {
			if remaining > 0 && part.Type == llm.ContextPartImage {
				items[index].Parts[partIndex] = llm.ContextContentPart{Type: llm.ContextPartText, Text: replyerImageLimitPlaceholder}
				remaining--
				if items[index].Type == llm.ContextItemAssistantMessage {
					items[index].Replay = nil
				}
			}
		}
	}
	return items
}
