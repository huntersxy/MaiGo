package replyer

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"MaiGo/internal/llm_models"
)

const (
	defaultReplyerImageLimit     = 3
	replyerImageLimitEnv         = "MAIGO_REPLYER_MAX_IMAGES"
	replyerImageLimitPlaceholder = "[图片已省略]"
)

func withVisualReplyTarget(history []ChatMessage, target *ReplyTarget) []ChatMessage {
	if target == nil || len(target.Parts) == 0 && len(target.Images) == 0 {
		return history
	}
	for _, message := range history {
		if target.MessageID != "" && message.MessageID == target.MessageID {
			return history
		}
	}
	if len(collectRetroVisualCandidates([]ChatMessage{{Parts: target.Parts, Images: target.Images}})) == 0 {
		return history
	}
	index := len(history)
	if !target.Timestamp.IsZero() {
		for candidate, message := range history {
			if message.Timestamp.After(target.Timestamp) {
				index = candidate
				break
			}
		}
	}
	return slices.Insert(history, index, ChatMessage{
		MessageID: target.MessageID, Timestamp: target.Timestamp, Platform: target.Platform,
		SenderName: target.SenderName, SenderID: target.SenderID, Content: target.Content,
		Parts: target.Parts, Images: target.Images, Quotes: target.Quotes, IsBotSelf: target.IsBotSelf,
	})
}

func visualCandidateOrder(history []ChatMessage) []int {
	indices := make([]int, len(history))
	for index := range indices {
		indices[index] = index
	}
	last := time.Time{}
	times := make([]time.Time, len(history))
	for index, message := range history {
		if !message.Timestamp.IsZero() {
			last = message.Timestamp
		}
		times[index] = last
	}
	slices.SortStableFunc(indices, func(left, right int) int { return times[left].Compare(times[right]) })
	return indices
}

func replyerImageLimit(existingLimit int) int {
	limit, err := strconv.Atoi(strings.TrimSpace(os.Getenv(replyerImageLimitEnv)))
	if err != nil || limit < 0 {
		limit = defaultReplyerImageLimit
	}
	return min(limit, resolveMaxImageNum(existingLimit))
}

func limitReplyerImages(items []llm.ContextItem, limit int) []llm.ContextItem {
	if limit < 0 {
		limit = 0
	}
	count := 0
	for _, item := range items {
		for _, part := range item.Parts {
			if part.Type == llm.ContextPartImage {
				count++
			}
		}
	}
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
