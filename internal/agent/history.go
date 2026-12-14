package agent

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
)

const (
	maxHistoryRingRecords       = 1000
	streamFlushDelay            = 500 * time.Millisecond
	maxPersistedToolOutputBytes = 16384
)

// ContextItem 对齐 history 中的 ContextItem / ProviderActivityItem 快照
type ContextItem struct {
	ID             string           `json:"id,omitempty"`
	Type           string           `json:"type,omitempty"`
	ItemType       string           `json:"item_type,omitempty"`
	Text           string           `json:"text,omitempty"`
	Parts          []map[string]any `json:"parts,omitempty"`
	Path           string           `json:"path,omitempty"`
	MIMEType       string           `json:"mime_type,omitempty"`
	Name           string           `json:"name,omitempty"`
	Data           string           `json:"data,omitempty"`
	LogicalTurnID  string           `json:"logical_turn_id,omitempty"`
	ActionType     string           `json:"action_type,omitempty"`
	CallID         string           `json:"call_id,omitempty"`
	DisplayKind    string           `json:"display_kind,omitempty"`
	DisplaySummary string           `json:"display_summary,omitempty"`
	ProviderType   string           `json:"provider_type,omitempty"`
	Status         string           `json:"status,omitempty"`
	ToolCall       map[string]any   `json:"tool_call,omitempty"`
	ToolName       string           `json:"tool_name,omitempty"`
	Success        *bool            `json:"success,omitempty"`
	Output         string           `json:"output,omitempty"`
	PlanEntries    []map[string]any `json:"plan_entries,omitempty"`
}

// HistoryRecord 对齐 rollout.jsonl 的一条记录
type HistoryRecord struct {
	ID       string        `json:"id"`
	Time     string        `json:"time"`
	Kind     string        `json:"kind"`
	ReplyTo  string        `json:"reply_to,omitempty"`
	ScopeKey string        `json:"scope_key,omitempty"`
	ChatID   string        `json:"chat_id,omitempty"`
	Items    []ContextItem `json:"items"`
}

// PendingTurn 记录未确认结束的回合
type PendingTurn struct {
	InputIDs []string `json:"input_ids"`
	ChatID   string   `json:"chat_id,omitempty"`
	Token    string   `json:"token,omitempty"`
}

// BackendState 对齐 acp_agent state.json 的单个 backend
type BackendState struct {
	SessionID    string                        `json:"session_id,omitempty"`
	CWD          string                        `json:"cwd,omitempty"`
	Policy       string                        `json:"policy,omitempty"`
	StopReason   string                        `json:"stop_reason,omitempty"`
	Pending      *PendingTurn                  `json:"pending,omitempty"`
	PendingTurns map[string]*PendingTurn       `json:"pending_turns,omitempty"`
	Sessions     map[string]*ScopeSessionState `json:"sessions,omitempty"`
}

// ScopeSessionState 单个聊天流的 ACP 会话持久化状态（不含瞬态 modes/configOptions）
type ScopeSessionState struct {
	SessionID  string  `json:"session_id,omitempty"`
	CWD        string  `json:"cwd,omitempty"`
	Policy     string  `json:"policy,omitempty"`
	StopReason string  `json:"stop_reason,omitempty"`
	UpdatedAt  float64 `json:"updated_at,omitempty"`
}

// agentStateFile 对齐 AcpAgent.save 的状态文件
type agentStateFile struct {
	Inbox    []HistoryRecord          `json:"inbox"`
	Backends map[string]*BackendState `json:"backends"`
}

type pendingStreamBuffer struct {
	streamKey string
	record    HistoryRecord
	timer     *time.Timer
}

// AgentHistory 对齐 agent/history.py：1000 条内存环形缓存、稳定 generation、流式合并落盘
type AgentHistory struct {
	root string
	mu   sync.Mutex

	loaded     bool
	generation string
	baseIndex  int
	nextIndex  int
	ring       []HistoryRecord
	seenIDs    map[string]struct{}

	pendingStream *pendingStreamBuffer
}

// NewAgentHistory 创建历史存储
func NewAgentHistory(root string) *AgentHistory {
	return &AgentHistory{
		root:       root,
		generation: randomRecordID(),
		seenIDs:    map[string]struct{}{},
	}
}

// Root 返回 agent 数据根
func (h *AgentHistory) Root() string { return h.root }

func (h *AgentHistory) path() string {
	return filepath.Join(h.root, "rollout.jsonl")
}

func (h *AgentHistory) ensureLoadedLocked() error {
	if h.loaded {
		return nil
	}
	records, total, err := h.readTailLocked(maxHistoryRingRecords)
	if err != nil {
		return err
	}
	h.ring = records
	h.seenIDs = make(map[string]struct{}, len(records))
	for _, r := range records {
		h.seenIDs[r.ID] = struct{}{}
	}
	h.nextIndex = total
	h.baseIndex = total - len(records)
	if h.baseIndex < 0 {
		h.baseIndex = 0
	}
	h.loaded = true
	return nil
}

func (h *AgentHistory) readTailLocked(limit int) ([]HistoryRecord, int, error) {
	file, err := os.Open(h.path())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer file.Close()
	seen := map[string]struct{}{}
	var records []HistoryRecord
	total := 0
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var record HistoryRecord
		if err := sonic.ConfigStd.Unmarshal([]byte(line), &record); err != nil {
			return nil, 0, fmt.Errorf("解析 Agent 历史失败: %w", err)
		}
		if record.ID == "" {
			continue
		}
		if _, dup := seen[record.ID]; dup {
			continue
		}
		seen[record.ID] = struct{}{}
		total++
		records = append(records, record)
		if limit > 0 && len(records) > limit {
			records = records[len(records)-limit:]
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, err
	}
	return records, total, nil
}

// Load 返回当前环形缓存中的历史记录（先刷盘挂起的流式缓冲）
func (h *AgentHistory) Load() ([]HistoryRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	_ = h.flushStreamLocked()
	out := make([]HistoryRecord, len(h.ring))
	copy(out, h.ring)
	return out, nil
}

// SnapshotEvents 原子生成 WebUI /agent/events 所需增量事件与游标元数据
func (h *AgentHistory) SnapshotEvents(after int, clientGeneration string) ([]map[string]any, string, int, int, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.ensureLoadedLocked(); err != nil {
		return nil, "", 0, 0, false, err
	}
	_ = h.flushStreamLocked()
	reset := false
	effectiveAfter := after
	if effectiveAfter < 0 {
		effectiveAfter = 0
	}
	if strings.TrimSpace(clientGeneration) != "" && strings.TrimSpace(clientGeneration) != h.generation {
		reset = true
		effectiveAfter = h.baseIndex
	} else if effectiveAfter < h.baseIndex {
		reset = after > 0
		effectiveAfter = h.baseIndex
	} else if effectiveAfter > h.nextIndex {
		reset = true
		effectiveAfter = h.baseIndex
	}

	offset := effectiveAfter - h.baseIndex
	if offset < 0 {
		offset = 0
	}
	if offset > len(h.ring) {
		offset = len(h.ring)
	}
	slice := h.ring[offset:]
	events := make([]map[string]any, 0, len(slice))
	for i, record := range slice {
		event := map[string]any{
			"index": h.baseIndex + offset + i,
			"id":    record.ID,
			"time":  record.Time,
			"kind":  record.Kind,
			"items": record.Items,
		}
		if record.ScopeKey != "" {
			event["scope_key"] = record.ScopeKey
		}
		if record.ChatID != "" {
			event["chat_id"] = record.ChatID
		}
		if record.ReplyTo != "" {
			event["reply_to"] = record.ReplyTo
		}
		events = append(events, event)
	}
	return events, h.generation, h.baseIndex, h.nextIndex, reset, nil
}

// AppendStreamChunk 合并同一 streamKey 的连续流式文本/思考分片，0.5s 后自动刷盘
func (h *AgentHistory) AppendStreamChunk(streamKey string, record HistoryRecord) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.ensureLoadedLocked(); err != nil {
		return err
	}
	if streamKey == "" {
		_ = h.flushStreamLocked()
		return h.appendRecordsLocked([]HistoryRecord{record})
	}
	if h.pendingStream != nil && h.pendingStream.streamKey == streamKey && len(record.Items) == 1 && len(h.pendingStream.record.Items) == 1 {
		h.pendingStream.record.Items[0].Text += record.Items[0].Text
		h.pendingStream.record.Time = record.Time
		return nil
	}
	if err := h.flushStreamLocked(); err != nil {
		return err
	}
	if record.ID == "" {
		record.ID = randomRecordID()
	}
	buf := &pendingStreamBuffer{
		streamKey: streamKey,
		record:    record,
	}
	buf.timer = time.AfterFunc(streamFlushDelay, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.pendingStream == buf {
			_ = h.flushStreamLocked()
		}
	})
	h.pendingStream = buf
	return nil
}

// Flush 立即刷盘挂起的流式缓冲
func (h *AgentHistory) Flush() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flushStreamLocked()
}

func (h *AgentHistory) flushStreamLocked() error {
	if h.pendingStream == nil {
		return nil
	}
	buf := h.pendingStream
	h.pendingStream = nil
	if buf.timer != nil {
		buf.timer.Stop()
	}
	return h.appendRecordsLocked([]HistoryRecord{buf.record})
}

// Append 刷盘未落盘流式缓冲后追加记录；同一 id 只保留首次写入
func (h *AgentHistory) Append(records ...HistoryRecord) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(records) == 0 {
		return nil
	}
	if err := h.ensureLoadedLocked(); err != nil {
		return err
	}
	if err := h.flushStreamLocked(); err != nil {
		return err
	}
	return h.appendRecordsLocked(records)
}

func (h *AgentHistory) appendRecordsLocked(records []HistoryRecord) error {
	if len(records) == 0 {
		return nil
	}
	if err := os.MkdirAll(h.root, 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(h.path(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	for _, record := range records {
		if record.ID == "" {
			record.ID = randomRecordID()
		}
		if _, dup := h.seenIDs[record.ID]; dup {
			continue
		}
		line, err := sonic.ConfigStd.Marshal(record)
		if err != nil {
			return err
		}
		if _, err := file.Write(append(line, '\n')); err != nil {
			return err
		}
		h.seenIDs[record.ID] = struct{}{}
		h.ring = append(h.ring, record)
		h.nextIndex++
		if len(h.ring) > maxHistoryRingRecords {
			evicted := h.ring[0]
			h.ring = h.ring[1:]
			delete(h.seenIDs, evicted.ID)
			h.baseIndex++
		}
	}
	return file.Sync()
}

// Pack 把图片 base64 写入 images/<sha256>.<ext>，返回可持久化的快照
func (h *AgentHistory) Pack(items []ContextItem) ([]ContextItem, error) {
	out := make([]ContextItem, 0, len(items))
	for _, item := range items {
		if item.Type != "image" || strings.TrimSpace(item.Data) == "" {
			out = append(out, item)
			continue
		}
		data, err := base64.StdEncoding.DecodeString(item.Data)
		if err != nil {
			return nil, fmt.Errorf("ACP 图片 base64 无效: %w", err)
		}
		sum := sha256.Sum256(data)
		format := imageFormat(item.MIMEType)
		dir := filepath.Join(h.root, "images")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		path := filepath.Join(dir, hex.EncodeToString(sum[:])+"."+format)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return nil, err
		}
		item.Path = path
		item.Data = ""
		if item.MIMEType == "" {
			item.MIMEType = "image/" + format
		}
		out = append(out, item)
	}
	return out, nil
}

// Unpack 还原图片 base64，供 ACP prompt 使用
func (h *AgentHistory) Unpack(items []ContextItem) ([]ContextItem, error) {
	out := make([]ContextItem, 0, len(items))
	for _, item := range items {
		if item.Type == "image" && item.Path != "" && item.Data == "" {
			raw, err := os.ReadFile(item.Path)
			if err != nil {
				return nil, fmt.Errorf("读取 ACP 图片失败: %w", err)
			}
			item.Data = base64.StdEncoding.EncodeToString(raw)
			if item.MIMEType == "" {
				item.MIMEType = mimeForPath(item.Path)
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// NewRecord 创建一条快照记录
func NewRecord(kind string, replyTo string, items []ContextItem, history *AgentHistory) (HistoryRecord, error) {
	packed, err := history.Pack(items)
	if err != nil {
		return HistoryRecord{}, err
	}
	return HistoryRecord{
		ID:      randomRecordID(),
		Time:    time.Now().UTC().Format(time.RFC3339),
		Kind:    kind,
		ReplyTo: replyTo,
		Items:   packed,
	}, nil
}

// previewLargeValue 对嵌套容器做轻量截断，避免巨型工具输出耗尽序列化内存
func previewLargeValue(value any, charBudget int, depth int) any {
	if depth >= 6 {
		return "[nested]"
	}
	switch v := value.(type) {
	case string:
		runes := []rune(v)
		if len(runes) <= charBudget {
			return v
		}
		return fmt.Sprintf("%s... [truncated %d chars]", string(runes[:charBudget]), len(runes)-charBudget)
	case []any:
		const maxItems = 64
		divisor := len(v)
		if divisor > 4 {
			divisor = 4
		}
		if divisor < 1 {
			divisor = 1
		}
		childBudget := charBudget / divisor
		if childBudget < 512 {
			childBudget = 512
		}
		limit := len(v)
		if limit > maxItems {
			limit = maxItems
		}
		head := make([]any, 0, limit+1)
		for i := 0; i < limit; i++ {
			head = append(head, previewLargeValue(v[i], childBudget, depth+1))
		}
		if len(v) > maxItems {
			head = append(head, fmt.Sprintf("... [truncated %d items]", len(v)-maxItems))
		}
		return head
	case map[string]any:
		const maxKeys = 64
		divisor := len(v)
		if divisor > 4 {
			divisor = 4
		}
		if divisor < 1 {
			divisor = 1
		}
		childBudget := charBudget / divisor
		if childBudget < 512 {
			childBudget = 512
		}
		out := make(map[string]any, min(len(v), maxKeys)+1)
		count := 0
		for k, val := range v {
			if count >= maxKeys {
				out["__truncated_keys__"] = len(v) - maxKeys
				break
			}
			out[k] = previewLargeValue(val, childBudget, depth+1)
			count++
		}
		return out
	default:
		return value
	}
}

// boundToolOutput 按 UTF-8 字节预算限制落盘的工具结果长度（默认 16 KiB）
func boundToolOutput(rawValue any, maxBytes int) string {
	if maxBytes < 64 {
		maxBytes = maxPersistedToolOutputBytes
	}
	preview := previewLargeValue(rawValue, maxBytes, 0)
	serialized, err := json.Marshal(preview)
	if err != nil {
		serialized = []byte(fmt.Sprint(preview))
	}
	if len(serialized) <= maxBytes {
		return string(serialized)
	}
	omitted := len(serialized) - maxBytes
	suffix := fmt.Sprintf("... [truncated %d bytes]", omitted)
	headBudget := maxBytes - len(suffix)
	if headBudget < 0 {
		headBudget = 0
	}
	prefix := truncateUTF8Bytes(serialized, headBudget)
	return prefix + suffix
}

func truncateUTF8Bytes(data []byte, maxBytes int) string {
	if len(data) <= maxBytes {
		return string(data)
	}
	cut := maxBytes
	for cut > 0 && !utf8.Valid(data[:cut]) {
		cut--
	}
	return string(data[:cut])
}

func imageFormat(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	default:
		return "png"
	}
}

func mimeForPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return "image/png"
	}
}

func expandUserPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if path == "~" {
			return home, nil
		}
		path = filepath.Join(home, path[2:])
	}
	return filepath.Abs(path)
}
