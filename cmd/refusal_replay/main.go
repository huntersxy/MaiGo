package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	llm "MaiGo/internal/llm_models"
)

const (
	removedImagePlaceholder = "[图片已移除]"
	omittedImagePlaceholder = "[图片已省略]"
)

const usageText = `用法: go run ./cmd/refusal_replay [选项] <archive.json>

选项:
  --no-images              去掉所有图片，替换为 "[图片已移除]" 文本占位
  --keep-images N          只保留最近 N 张图片，更早的替换为 "[图片已省略]" 文本占位
  --replace old=new        替换请求文本（可重复）
  --dump                   只构造并输出请求体，不发送网络请求
  --timeout duration       请求超时，默认 120s
  --archive path           指定 archive.json（也可以作为位置参数）

凭据: MAIBOT_REPLAY_API_KEY（archive 中不保存 API Key）
输出: stdout 为上游原始响应，stderr 为 HTTP 状态与结果摘要。
`

var errHelp = errors.New("help requested")

type textReplacement struct {
	old string
	new string
}

type options struct {
	archivePath  string
	noImages     bool
	keepImages   int
	replacements []textReplacement
	dump         bool
	timeout      time.Duration
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	opts, err := parseArgs(args)
	if err != nil {
		if errors.Is(err, errHelp) {
			fmt.Fprint(stderr, usageText)
			return 0
		}
		fmt.Fprintln(stderr, "参数错误:", err)
		fmt.Fprint(stderr, usageText)
		return 2
	}
	raw, err := os.ReadFile(opts.archivePath)
	if err != nil {
		fmt.Fprintln(stderr, "读取留档失败:", err)
		return 1
	}
	var snapshot map[string]any
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		fmt.Fprintln(stderr, "解析留档失败:", err)
		return 1
	}
	applyImagePolicy(snapshot, opts)
	applyTextReplacements(snapshot, opts.replacements)

	apiKey := firstNonEmptyEnv("MAIBOT_REPLAY_API_KEY", "MAIGO_REFUSAL_REPLAY_API_KEY")
	request, err := llm.BuildReplayRequest(snapshot, opts.archivePath, apiKey)
	if err != nil {
		fmt.Fprintln(stderr, "构造重放请求失败:", err)
		return 1
	}
	if opts.dump {
		if request.Body == nil {
			fmt.Fprintln(stderr, "构造出的请求没有 body")
			return 1
		}
		body, readErr := io.ReadAll(request.Body)
		if readErr != nil {
			fmt.Fprintln(stderr, "读取构造出的请求体失败:", readErr)
			return 1
		}
		_, _ = stdout.Write(body)
		fmt.Fprintf(stderr, "\n构造完成: %s %s (%d bytes)\n", request.Method, request.URL, len(body))
		return 0
	}
	client := &http.Client{Timeout: opts.timeout}
	response, err := client.Do(request)
	if err != nil {
		fmt.Fprintln(stderr, "重放请求失败:", err)
		return 1
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if readErr != nil {
		fmt.Fprintln(stderr, "读取上游响应失败:", readErr)
	}
	fmt.Fprintf(stderr, "HTTP %d %s\n", response.StatusCode, request.URL)
	_, _ = stdout.Write(body)
	if len(body) > 0 && body[len(body)-1] != '\n' {
		fmt.Fprintln(stderr)
	}
	if summary := summarizeProviderResponse(body); summary != "" {
		fmt.Fprintln(stderr, summary)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return 1
	}
	return 0
}

func parseArgs(args []string) (options, error) {
	opts := options{keepImages: -1, timeout: 120 * time.Second}
	positional := make([]string, 0, 1)
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "-h" || arg == "--help":
			return opts, errHelp
		case arg == "--no-images":
			opts.noImages = true
		case arg == "--dump":
			opts.dump = true
		case arg == "--keep-images" || strings.HasPrefix(arg, "--keep-images="):
			value, next, err := flagValue(args, index, "--keep-images")
			if err != nil {
				return opts, err
			}
			index = next
			parsed, parseErr := strconv.Atoi(strings.TrimSpace(value))
			if parseErr != nil || parsed < 0 {
				return opts, fmt.Errorf("--keep-images 需要非负整数，当前值 %q", value)
			}
			opts.keepImages = parsed
		case arg == "--replace" || strings.HasPrefix(arg, "--replace="):
			value, next, err := flagValue(args, index, "--replace")
			if err != nil {
				return opts, err
			}
			index = next
			separator := strings.Index(value, "=")
			if separator <= 0 {
				return opts, fmt.Errorf("--replace 需要 old=new 形式，当前值 %q", value)
			}
			opts.replacements = append(opts.replacements, textReplacement{old: value[:separator], new: value[separator+1:]})
		case arg == "--timeout" || strings.HasPrefix(arg, "--timeout="):
			value, next, err := flagValue(args, index, "--timeout")
			if err != nil {
				return opts, err
			}
			index = next
			parsed, parseErr := time.ParseDuration(strings.TrimSpace(value))
			if parseErr != nil || parsed <= 0 {
				return opts, fmt.Errorf("--timeout 需要大于 0 的时长，当前值 %q", value)
			}
			opts.timeout = parsed
		case arg == "--archive" || strings.HasPrefix(arg, "--archive="):
			value, next, err := flagValue(args, index, "--archive")
			if err != nil {
				return opts, err
			}
			index = next
			if opts.archivePath != "" {
				return opts, errors.New("只能指定一个 archive.json")
			}
			opts.archivePath = strings.TrimSpace(value)
		case strings.HasPrefix(arg, "-"):
			return opts, fmt.Errorf("未知参数 %q", arg)
		default:
			positional = append(positional, arg)
		}
	}
	if opts.noImages && opts.keepImages >= 0 {
		return opts, errors.New("--no-images 与 --keep-images 不能同时使用")
	}
	if len(positional) > 1 {
		return opts, errors.New("只能指定一个 archive.json")
	}
	if len(positional) == 1 {
		if opts.archivePath != "" {
			return opts, errors.New("只能指定一个 archive.json")
		}
		opts.archivePath = positional[0]
	}
	if strings.TrimSpace(opts.archivePath) == "" {
		return opts, errors.New("缺少 archive.json 路径")
	}
	return opts, nil
}

func flagValue(args []string, index int, name string) (string, int, error) {
	arg := args[index]
	if value, ok := strings.CutPrefix(arg, name+"="); ok {
		return value, index, nil
	}
	if index+1 >= len(args) {
		return "", index, fmt.Errorf("%s 缺少参数值", name)
	}
	return args[index+1], index + 1, nil
}

func applyImagePolicy(snapshot map[string]any, opts options) {
	if !opts.noImages && opts.keepImages < 0 {
		return
	}
	keep := opts.keepImages
	placeholder := omittedImagePlaceholder
	if opts.noImages {
		keep = 0
		placeholder = removedImagePlaceholder
	}
	imageParts := make([]map[string]any, 0)
	for _, item := range mapsFromAny(snapshot["request_items"]) {
		for _, part := range mapsFromAny(item["parts"]) {
			if strings.EqualFold(stringField(part, "type"), "image") {
				imageParts = append(imageParts, part)
			}
		}
	}
	if len(imageParts) <= keep {
		return
	}
	remove := len(imageParts) - keep
	for _, part := range imageParts[:remove] {
		clear(part)
		part["type"] = "text"
		part["text"] = placeholder
	}
}

func applyTextReplacements(snapshot map[string]any, replacements []textReplacement) {
	if len(replacements) == 0 {
		return
	}
	for _, item := range mapsFromAny(snapshot["request_items"]) {
		for _, part := range mapsFromAny(item["parts"]) {
			if !strings.EqualFold(stringField(part, "type"), "text") {
				continue
			}
			text, _ := part["text"].(string)
			for _, replacement := range replacements {
				text = strings.ReplaceAll(text, replacement.old, replacement.new)
			}
			part["text"] = text
		}
	}
}

func mapsFromAny(raw any) []map[string]any {
	switch typed := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if item, ok := entry.(map[string]any); ok {
				out = append(out, item)
			}
		}
		return out
	case []map[string]any:
		return typed
	default:
		return nil
	}
}

func stringField(payload map[string]any, key string) string {
	value, _ := payload[key].(string)
	return strings.TrimSpace(value)
}

func firstNonEmptyEnv(names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return ""
}

func summarizeProviderResponse(body []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	fields := make([]string, 0, 8)
	if id := stringField(payload, "id"); id != "" {
		fields = append(fields, "id="+id)
	}
	if responseID := stringField(payload, "responseId"); responseID != "" {
		fields = append(fields, "response_id="+responseID)
	}
	if finishReason := responseFinishReason(payload); finishReason != "" {
		fields = append(fields, "finish_reason="+finishReason)
	}
	if stopReason := stringField(payload, "stop_reason"); stopReason != "" {
		fields = append(fields, "stop_reason="+stopReason)
	}
	if status := stringField(payload, "status"); status != "" {
		fields = append(fields, "status="+status)
	}
	if text := responseAssistantText(payload); text != "" {
		fields = append(fields, fmt.Sprintf("assistant_text=%q", text))
	}
	if usage := jsonField(payload, "usage"); usage != "" {
		fields = append(fields, "usage="+usage)
	}
	if usage := jsonField(payload, "usageMetadata"); usage != "" {
		fields = append(fields, "usage="+usage)
	}
	if apiError := jsonField(payload, "error"); apiError != "" {
		fields = append(fields, "error="+apiError)
	}
	if len(fields) == 0 {
		return ""
	}
	return "summary: " + strings.Join(fields, " ")
}

func responseFinishReason(payload map[string]any) string {
	if choices := mapsFromAny(payload["choices"]); len(choices) > 0 {
		if finish := stringField(choices[0], "finish_reason"); finish != "" {
			return finish
		}
	}
	if candidates := mapsFromAny(payload["candidates"]); len(candidates) > 0 {
		if finish := stringField(candidates[0], "finishReason"); finish != "" {
			return finish
		}
	}
	return ""
}

func responseAssistantText(payload map[string]any) string {
	if choices := mapsFromAny(payload["choices"]); len(choices) > 0 {
		if message, ok := choices[0]["message"].(map[string]any); ok {
			if text := messageContentText(message["content"]); text != "" {
				return text
			}
		}
	}
	if text := responseOutputText(payload); text != "" {
		return text
	}
	if candidates := mapsFromAny(payload["candidates"]); len(candidates) > 0 {
		if content, ok := candidates[0]["content"].(map[string]any); ok {
			return partsText(content["parts"], "text", "thought")
		}
	}
	if blocks := mapsFromAny(payload["content"]); len(blocks) > 0 {
		for _, block := range blocks {
			if stringField(block, "type") == "text" {
				if text := stringField(block, "text"); text != "" {
					return text
				}
			}
		}
	}
	return ""
}

func messageContentText(raw any) string {
	if text, ok := raw.(string); ok {
		return strings.TrimSpace(text)
	}
	blocks := mapsFromAny(raw)
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if text := stringField(block, "text"); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "")
}

func responseOutputText(payload map[string]any) string {
	for _, output := range mapsFromAny(payload["output"]) {
		if text := messageContentText(output["content"]); text != "" {
			return text
		}
		if text := stringField(output, "text"); text != "" {
			return text
		}
	}
	return stringField(payload, "output_text")
}

func partsText(raw any, textKey, skipKey string) string {
	parts := mapsFromAny(raw)
	var builder strings.Builder
	for _, part := range parts {
		if skipKey != "" {
			if skip, _ := part[skipKey].(bool); skip {
				continue
			}
		}
		builder.WriteString(stringField(part, textKey))
	}
	return strings.TrimSpace(builder.String())
}

func jsonField(payload map[string]any, key string) string {
	value, ok := payload[key]
	if !ok || value == nil {
		return ""
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}
