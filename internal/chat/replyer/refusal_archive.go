package replyer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"MaiGo/internal/common/fileio"
	"MaiGo/internal/config"
	llm "MaiGo/internal/llm_models"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	defaultRefusalArchiveLimit = 50
	refusalArchiveLimitEnv     = "MAIGO_REFUSAL_ARCHIVE_LIMIT"
	refusalArchiveDirName      = "refusal-archive"
	refusalArchiveFileName     = "archive.json"
)

var (
	refusalArchiveMu         sync.Mutex
	refusalArchiveDirPattern = regexp.MustCompile(`^\d{8}_\d{6}_[A-Za-z0-9_-]+$`)
	refusalArchiveIDPattern  = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

type refusalArchiveInput struct {
	SessionID     string
	RequestID     string
	TraceID       string
	TaskName      string
	RequestType   string
	ModelName     string
	Attempt       int
	RetryCount    int
	Action        string
	RefusalReason string
	RefusalText   string
	Request       ReplyRequest
	RequestItems  []llm.ContextItem
	Generation    GenerationResult
}

func refusalArchiveRoot() string {
	return filepath.Join(config.InstanceRoot(), "data", refusalArchiveDirName)
}

func refusalArchiveLimit() int {
	raw := strings.TrimSpace(os.Getenv(refusalArchiveLimitEnv))
	if raw == "" {
		return defaultRefusalArchiveLimit
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit <= 0 {
		return defaultRefusalArchiveLimit
	}
	return limit
}

func archiveRefusalInteraction(input refusalArchiveInput) (string, error) {
	now := time.Now()
	root := refusalArchiveRoot()
	refusalArchiveMu.Lock()
	defer refusalArchiveMu.Unlock()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("创建拒答留档根目录失败: %w", err)
	}
	shortID := refusalArchiveIDPattern.ReplaceAllString(strings.TrimSpace(input.RequestID), "")
	if shortID == "" {
		shortID = strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	baseName := now.Format("20060102_150405") + "_" + shortID
	archiveDir := filepath.Join(root, baseName)
	for suffix := 2; ; suffix++ {
		_, statErr := os.Stat(archiveDir)
		if os.IsNotExist(statErr) {
			break
		}
		if statErr != nil {
			return "", fmt.Errorf("检查拒答留档目录失败: %w", statErr)
		}
		archiveDir = filepath.Join(root, fmt.Sprintf("%s_%d", baseName, suffix))
	}
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return "", fmt.Errorf("创建拒答留档目录失败: %w", err)
	}
	payload := buildRefusalArchivePayload(input, now, archiveDir)
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		_ = os.RemoveAll(archiveDir)
		return "", fmt.Errorf("序列化拒答留档失败: %w", err)
	}
	archivePath := filepath.Join(archiveDir, refusalArchiveFileName)
	if err := fileio.WriteColdFile(archivePath, encoded); err != nil {
		_ = os.RemoveAll(archiveDir)
		return "", fmt.Errorf("写入拒答留档失败: %w", err)
	}
	trimRefusalArchivesLocked(root, refusalArchiveLimit(), archiveDir)
	return archivePath, nil
}

func trimRefusalArchivesLocked(root string, limit int, keep string) {
	if limit <= 0 || strings.TrimSpace(root) == "" {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		zap.L().Warn("读取拒答留档目录失败，跳过清理", zap.String("root", root), zap.Error(err))
		return
	}
	type archiveEntry struct {
		path    string
		modTime time.Time
	}
	archives := make([]archiveEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !refusalArchiveDirPattern.MatchString(entry.Name()) {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		archives = append(archives, archiveEntry{path: filepath.Join(root, entry.Name()), modTime: info.ModTime()})
	}
	if len(archives) <= limit {
		return
	}
	sort.Slice(archives, func(i, j int) bool {
		if archives[i].modTime.Equal(archives[j].modTime) {
			return archives[i].path < archives[j].path
		}
		return archives[i].modTime.Before(archives[j].modTime)
	})
	remove := len(archives) - limit
	for _, archive := range archives {
		if remove <= 0 {
			break
		}
		if filepath.Clean(archive.path) == filepath.Clean(keep) {
			continue
		}
		if err := os.RemoveAll(archive.path); err != nil {
			zap.L().Warn("清理旧拒答留档失败", zap.String("path", archive.path), zap.Error(err))
			continue
		}
		remove--
	}
}

func buildRefusalArchivePayload(input refusalArchiveInput, now time.Time, archiveDir string) map[string]any {
	createdAt := now.Format(time.RFC3339Nano)
	generation := input.Generation
	modelName := firstNonEmpty(generation.ModelName, input.ModelName)
	clientType := firstNonEmpty(generation.ClientType, "openai")
	apiProvider := cloneStringAnyMap(generation.ProviderDetails)
	if apiProvider == nil {
		apiProvider = map[string]any{}
	}
	if strings.TrimSpace(stringValue(apiProvider["client_type"])) == "" {
		apiProvider["client_type"] = clientType
	}
	modelInfo := cloneStringAnyMap(generation.ModelDetails)
	if modelInfo == nil {
		modelInfo = map[string]any{}
	}
	modelIdentifier := firstNonEmpty(generation.ModelIdentifier, stringValue(modelInfo["model_identifier"]), modelName)
	providerName := firstNonEmpty(stringValue(apiProvider["name"]), stringValue(modelInfo["api_provider"]))
	if strings.TrimSpace(stringValue(apiProvider["name"])) == "" {
		apiProvider["name"] = providerName
	}
	if strings.TrimSpace(stringValue(modelInfo["model_identifier"])) == "" {
		modelInfo["model_identifier"] = modelIdentifier
	}
	if strings.TrimSpace(stringValue(modelInfo["name"])) == "" {
		modelInfo["name"] = modelName
	}
	if strings.TrimSpace(stringValue(modelInfo["api_provider"])) == "" {
		modelInfo["api_provider"] = providerName
	}
	if strings.TrimSpace(stringValue(modelInfo["client_type"])) == "" {
		modelInfo["client_type"] = clientType
	}
	operation := replayOperationForClientType(clientType)
	requestItems := llm.SerializeContextItemsForArchive(input.RequestItems, archiveDir)
	messages := archiveMessageList(requestItems)
	outputItems := llm.SerializeContextItemsForArchive(generation.OutputItems, archiveDir)
	requestParameters := map[string]any{}
	for _, key := range []string{"max_tokens", "temperature"} {
		if value, ok := modelInfo[key]; ok && value != nil {
			requestParameters[key] = value
		}
	}
	usage := map[string]any{
		"prompt_tokens":            generation.PromptTokens,
		"completion_tokens":        generation.CompletionTokens,
		"total_tokens":             generation.TotalTokens,
		"prompt_cache_hit_tokens":  generation.PromptCacheHitTokens,
		"prompt_cache_miss_tokens": generation.PromptCacheMissTokens,
		"prompt_cache_reported":    generation.PromptCacheReported,
	}
	if rawUsage, ok := generation.ProviderResponse["usage"].(map[string]any); ok {
		for key, value := range rawUsage {
			if _, exists := usage[key]; !exists {
				usage[key] = value
			}
		}
	}
	responsePayload := map[string]any{
		"assistant_text":    generation.ResponseText(),
		"raw_text":          generation.ResponseText(),
		"response_text":     generation.Response,
		"reasoning_text":    generation.ReasoningText(),
		"response_id":       generation.ResponseID,
		"finish_reason":     generation.FinishReason,
		"stop_reason":       generation.StopReason,
		"status":            generation.ProviderStatus,
		"error":             generation.ProviderError,
		"usage":             usage,
		"output_items":      outputItems,
		"provider_response": generation.ProviderResponse,
	}
	requestPayload := map[string]any{
		"kind":             "response",
		"operation":        operation,
		"request_type":     firstNonEmpty(input.RequestType, input.TaskName),
		"task_name":        input.TaskName,
		"session_id":       input.SessionID,
		"trace_id":         input.TraceID,
		"request_id":       input.RequestID,
		"attempt":          input.Attempt,
		"retry_count":      input.RetryCount,
		"action":           input.Action,
		"model_name":       modelName,
		"model_identifier": modelIdentifier,
		"provider_name":    providerName,
		"client_type":      clientType,
		"refusal_reason":   input.RefusalReason,
	}
	if target := input.Request.Target; target != nil {
		requestPayload["reply_message_id"] = target.MessageID
		requestPayload["target_message_id"] = target.MessageID
		requestPayload["platform"] = target.Platform
		if target.SenderName != "" {
			requestPayload["target_sender_name"] = target.SenderName
		}
		if target.SenderID != "" {
			requestPayload["target_sender_id"] = target.SenderID
		}
	}
	if reason := strings.TrimSpace(input.Request.ReplyReason); reason != "" {
		requestPayload["reply_reason"] = reason
	}
	metadata := map[string]any{
		"client_type":   clientType,
		"created_at":    createdAt,
		"model_name":    modelName,
		"provider_name": providerName,
		"request_id":    input.RequestID,
		"session_id":    input.SessionID,
		"status":        "upstream_refusal",
		"trace_id":      input.TraceID,
		"updated_at":    createdAt,
	}
	archivePath := filepath.Join(archiveDir, refusalArchiveFileName)
	commandPath := filepath.ToSlash(archivePath)
	commands := []string{
		fmt.Sprintf("go run ./cmd/refusal_replay --no-images %q", commandPath),
		fmt.Sprintf("go run ./cmd/refusal_replay --keep-images 2 %q", commandPath),
		fmt.Sprintf("go run ./cmd/refusal_replay --replace '旧文本=新文本' %q", commandPath),
	}
	return map[string]any{
		"schema_version": 1,
		"generator":      "MaiGo",
		"kind":           "replyer_upstream_refusal",
		"created_at":     createdAt,
		"action":         input.Action,
		"refusal": map[string]any{
			"reason": input.RefusalReason,
			"text":   input.RefusalText,
		},
		"request":            requestPayload,
		"metadata":           metadata,
		"request_items":      requestItems,
		"messages":           messages,
		"provider_request":   refusalReplayProviderRequest(clientType, modelIdentifier, requestParameters),
		"tool_definitions":   []any{},
		"request_parameters": requestParameters,
		"model_info":         modelInfo,
		"api_provider":       apiProvider,
		"response":           responsePayload,
		"replay": map[string]any{
			"commands":    commands,
			"note":        "在仓库根目录运行；设置 MAIBOT_REPLAY_API_KEY。stdout 输出上游原始响应，stderr 输出状态与解析摘要",
			"script_path": "cmd/refusal_replay/main.go",
		},
	}
}

func replayOperationForClientType(clientType string) string {
	normalized := strings.ToLower(strings.TrimSpace(clientType))
	switch {
	case strings.Contains(normalized, "gemini"):
		return "gemini.generate_content"
	case strings.Contains(normalized, "responses"):
		return "responses.create"
	case strings.Contains(normalized, "anthropic"), strings.Contains(normalized, "claude"):
		return "anthropic.messages"
	default:
		return "chat.completions"
	}
}

func refusalReplayProviderRequest(clientType, modelIdentifier string, params map[string]any) map[string]any {
	normalized := strings.ToLower(strings.TrimSpace(clientType))
	switch {
	case strings.Contains(normalized, "responses"):
		kwargs := map[string]any{
			"model":  modelIdentifier,
			"stream": false,
			"store":  false,
		}
		if value, ok := params["max_tokens"]; ok {
			kwargs["max_output_tokens"] = value
		}
		if value, ok := params["temperature"]; ok {
			kwargs["temperature"] = value
		}
		return map[string]any{"request_kwargs": kwargs}
	case strings.Contains(normalized, "gemini"):
		body := map[string]any{"stream": false}
		generationConfig := map[string]any{}
		if value, ok := params["max_tokens"]; ok && value != nil {
			generationConfig["maxOutputTokens"] = value
		}
		if value, ok := params["temperature"]; ok && value != nil {
			generationConfig["temperature"] = value
		}
		if len(generationConfig) > 0 {
			body["generationConfig"] = generationConfig
		}
		return body
	default:
		body := map[string]any{"model": modelIdentifier, "stream": false}
		if value, ok := params["max_tokens"]; ok && value != nil {
			body["max_tokens"] = value
		}
		if value, ok := params["temperature"]; ok && value != nil {
			body["temperature"] = value
		}
		return body
	}
}

func archiveMessageList(items []any) []any {
	messages := make([]any, 0, len(items))
	for _, entry := range items {
		item, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		role := "user"
		switch stringValue(item["item_type"]) {
		case "SystemMessageItem":
			role = "system"
		case "AssistantMessageItem", "ReasoningItem", "FunctionCallItem":
			role = "assistant"
		case "FunctionCallOutputItem":
			role = "tool"
		}
		parts := make([]any, 0)
		if rawParts, ok := item["parts"].([]any); ok {
			for _, rawPart := range rawParts {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				copied := cloneStringAnyMap(part)
				if copied == nil {
					continue
				}
				delete(copied, "image_base64")
				parts = append(parts, copied)
			}
		}
		message := map[string]any{"role": role, "parts": parts}
		if meta, ok := item["meta"].(map[string]any); ok {
			if id := firstNonEmpty(stringValue(meta["item_id"])); id != "" {
				message["message_id"] = id
			}
			if timestamp := strings.TrimSpace(stringValue(meta["timestamp"])); timestamp != "" {
				message["timestamp"] = timestamp
			}
		}
		messages = append(messages, message)
	}
	return messages
}

func cloneStringAnyMap(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]any, len(raw))
	for key, value := range raw {
		out[key] = value
	}
	return out
}
