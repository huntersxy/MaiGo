package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// WritebackRetryBackoffSeconds 候选回写重试间隔（秒）
	WritebackRetryBackoffSeconds int64 = 3600
	// WritebackMaxAttempts 候选回写最大自动尝试次数，达到后进入人工复核状态
	WritebackMaxAttempts = 3
	// AttributionMaxEvidenceIDs 单条归属核验允许携带的补充消息 ID 上限
	AttributionMaxEvidenceIDs = 256
)

var (
	zhStatementPattern = regexp.MustCompile(`^(?:(?:喜欢|不喜欢|爱吃|不吃|住在|来自|擅长|是|每周|养了|最近在|最近买了|收藏|正在|在学|使用|毕业于|就读于|工作于)[\p{L}\p{N}_\x{3400}-\x{9fff}]{1,64}|对[\p{L}\p{N}_]{1,48}过敏)$`)
	enStatementPattern = regexp.MustCompile(`^I (?:like|love|live in|am from|am allergic to|have) [\w -]{1,64}$`)
	jaStatementPattern = regexp.MustCompile(`^私は[\p{L}\p{N}_]{1,48}(?:が好きです|に住んでいます|出身です)$`)
)

// PersonAttributionBindings 从段落元数据与 source 中提取绑定的人物 ID 列表（保序去重）
func PersonAttributionBindings(row map[string]any) []string {
	if row == nil {
		return nil
	}
	meta, _ := row["metadata"].(map[string]any)
	people := make([]string, 0, 4)
	if meta != nil {
		switch raw := meta["person_ids"].(type) {
		case []string:
			people = append(people, raw...)
		case []any:
			for _, item := range raw {
				if s, ok := item.(string); ok {
					people = append(people, s)
				}
			}
		case string:
			people = append(people, raw)
		}
		if pid, ok := meta["person_id"].(string); ok && pid != "" {
			people = append(people, pid)
		}
		if declared, ok := meta["identity_bindings"].(map[string]any); ok {
			for _, val := range declared {
				if entry, ok := val.(map[string]any); ok {
					if pid, ok := entry["person_id"].(string); ok && pid != "" {
						people = append(people, pid)
					}
				}
			}
		}
	}
	sources := []any{row["source"]}
	if meta != nil {
		sources = append(sources, meta["source"])
	}
	for _, raw := range sources {
		if s, ok := raw.(string); ok && strings.HasPrefix(s, "person_fact:") {
			people = append(people, strings.TrimPrefix(s, "person_fact:"))
		}
	}
	seen := make(map[string]struct{}, len(people))
	out := make([]string, 0, len(people))
	for _, pid := range people {
		trimmed := strings.TrimSpace(pid)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// PersonAttributionFacts 返回段落内需要逐条核验的事实文本列表
func PersonAttributionFacts(row map[string]any) []string {
	if row == nil {
		return nil
	}
	meta, _ := row["metadata"].(map[string]any)
	if meta != nil {
		if raw, exists := meta["dedup_fact_texts"]; exists && raw != nil {
			switch typed := raw.(type) {
			case []string:
				out := make([]string, 0, len(typed))
				for _, text := range typed {
					if text != "" {
						out = append(out, text)
					}
				}
				return out
			case []any:
				out := make([]string, 0, len(typed))
				for _, item := range typed {
					if text, ok := item.(string); ok && text != "" {
						out = append(out, text)
					}
				}
				return out
			default:
				return []string{}
			}
		}
	}
	content := stringFromRow(row, "content")
	if content == "" {
		return []string{}
	}
	return []string{content}
}

// PersonAttributionRevision 计算段落内容与元数据快照的稳定摘要
func PersonAttributionRevision(row map[string]any) string {
	meta := row["metadata"]
	if meta == nil {
		meta = map[string]any{}
	}
	payload := []any{1, row["content"], row["source"], row["is_deleted"], meta}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// UntrackedSummary 判断聊天摘要段落是否缺少逐句人物归属标记
func UntrackedSummary(row map[string]any) bool {
	if row == nil {
		return false
	}
	meta, _ := row["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	isChatSummary := stringFromRow(meta, "source_type") == "chat_summary" ||
		strings.HasPrefix(stringFromRow(meta, "source"), "chat_summary:") ||
		strings.HasPrefix(stringFromRow(row, "source"), "chat_summary:")
	if !isChatSummary {
		return false
	}
	if !miscBoolValue(meta["dedup_managed"]) {
		return false
	}
	ids, hasIDs := meta["evidence_message_ids"].([]any)
	if !hasIDs || len(ids) == 0 {
		if strIDs, ok := meta["evidence_message_ids"].([]string); !ok || len(strIDs) == 0 {
			return true
		}
	}
	texts := PersonAttributionFacts(row)
	if len(texts) == 0 {
		return true
	}
	attribution, ok := meta["attribution_fact_people"].(map[string]any)
	if !ok {
		return true
	}
	for _, text := range texts {
		raw, exists := attribution[text]
		if !exists {
			return true
		}
		switch typed := raw.(type) {
		case []any:
			if len(typed) != 0 {
				return true
			}
		case []string:
			if len(typed) != 0 {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// ExpectedAttributionStatement 返回用于逐字比对的第一人称陈述模板，不符合规则返回空串
func ExpectedAttributionStatement(fact string, name string, targetBound bool) string {
	text := strings.TrimRight(strings.TrimSpace(fact), "。.!！")
	prefixes := []string{name, "我"}
	if targetBound {
		prefixes = append(prefixes, "他", "她")
	}
	for _, prefix := range prefixes {
		if prefix != "" && strings.HasPrefix(text, prefix) {
			text = strings.TrimPrefix(text, prefix)
			break
		}
	}
	if strings.HasSuffix(text, "吗") || strings.HasSuffix(text, "么") || strings.HasSuffix(text, "吧") || strings.HasSuffix(text, "呢") {
		return ""
	}
	if zhStatementPattern.MatchString(text) {
		return "我" + text
	}
	if enStatementPattern.MatchString(text) || jaStatementPattern.MatchString(text) {
		return text
	}
	return ""
}

// AttributionSourceInspector 定义原始消息库归属核验回调
type AttributionSourceInspector func(row map[string]any, personID string, fact string, supplementJSON string, canonicalName string) (state string, proof string)

// HoldWritebackCandidate 暂存待核验的人物回写候选，按 3600 秒退避重试
func (s *Store) HoldWritebackCandidate(candidateID string, personID string, payload map[string]any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	retryAt := time.Now().Unix() + WritebackRetryBackoffSeconds
	return s.Transaction(true, func(tx *Tx) error {
		_, err := tx.Conn().Exec(
			`INSERT INTO person_writeback_candidates(id, person_id, payload, retry_at, attempts)
			 VALUES (?, ?, ?, ?, 0)
			 ON CONFLICT(id) DO NOTHING`,
			candidateID, personID, string(encoded), retryAt,
		)
		return err
	})
}

// TakeDueWritebackCandidate 领取一条到期且未超重试上限的回写候选
func (s *Store) TakeDueWritebackCandidate() (string, map[string]any, error) {
	now := time.Now().Unix()
	var (
		candidateID string
		rawPayload  string
	)
	c, err := s.ResolveConn(nil)
	if err != nil {
		return "", nil, err
	}
	err = c.QueryRow(
		`SELECT id, payload FROM person_writeback_candidates
		 WHERE attempts < ? AND retry_at <= ?
		 ORDER BY retry_at ASC
		 LIMIT 1`,
		WritebackMaxAttempts, now,
	).Scan(&candidateID, &rawPayload)
	if err != nil {
		if isNoRows(err) {
			return "", nil, nil
		}
		return "", nil, err
	}
	claimed := false
	err = s.Transaction(true, func(tx *Tx) error {
		res, execErr := tx.Conn().Exec(
			`UPDATE person_writeback_candidates
			 SET attempts = attempts + 1, retry_at = ?
			 WHERE id = ? AND attempts < ? AND retry_at <= ?`,
			now+WritebackRetryBackoffSeconds, candidateID, WritebackMaxAttempts, now,
		)
		if execErr != nil {
			return execErr
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		claimed = affected > 0
		return nil
	})
	if err != nil || !claimed {
		return "", nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rawPayload), &payload); err != nil {
		return candidateID, nil, err
	}
	return candidateID, payload, nil
}

// FinishWritebackCandidate 删除已完成的回写候选
func (s *Store) FinishWritebackCandidate(candidateID string) error {
	return s.Transaction(true, func(tx *Tx) error {
		_, err := tx.Conn().Exec("DELETE FROM person_writeback_candidates WHERE id = ?", candidateID)
		return err
	})
}

// ListWritebackCandidates 列出待核验或需人工复核的回写候选，支持按 person_id 过滤
func (s *Store) ListWritebackCandidates(personID string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	c, err := s.ResolveConn(nil)
	if err != nil {
		return nil, err
	}
	query := `SELECT id, person_id, payload, retry_at, attempts FROM person_writeback_candidates`
	args := make([]any, 0, 2)
	if trimmed := strings.TrimSpace(personID); trimmed != "" {
		query += ` WHERE person_id = ?`
		args = append(args, trimmed)
	}
	query += ` ORDER BY attempts DESC, retry_at ASC LIMIT ?`
	args = append(args, limit)
	rows, err := c.Query(query, args...)
	if err != nil {
		return nil, err
	}
	items, err := scanRowsToMaps(rows)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for _, row := range items {
		attempts := intFromRow(row, "attempts")
		status := "pending_retry"
		if attempts >= WritebackMaxAttempts {
			status = "review_required"
		}
		var payload map[string]any
		if raw := stringFromRow(row, "payload"); raw != "" {
			_ = json.Unmarshal([]byte(raw), &payload)
		}
		out = append(out, map[string]any{
			"id":        stringFromRow(row, "id"),
			"person_id": stringFromRow(row, "person_id"),
			"payload":   payload,
			"retry_at":  intFromRow(row, "retry_at"),
			"attempts":  attempts,
			"status":    status,
		})
	}
	return out, nil
}

// ListAttributions 查询人物事实归属核验记录
func (s *Store) ListAttributions(personID string, state string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	c, err := s.ResolveConn(nil)
	if err != nil {
		return nil, err
	}
	conds := make([]string, 0, 2)
	args := make([]any, 0, 3)
	if trimmed := strings.TrimSpace(personID); trimmed != "" {
		conds = append(conds, "person_id = ?")
		args = append(args, trimmed)
	}
	if trimmed := strings.TrimSpace(state); trimmed != "" {
		conds = append(conds, "state = ?")
		args = append(args, trimmed)
	}
	query := `SELECT paragraph_hash, person_id, fact, revision, state, priority, proof, supplement, retry_at, was_verified FROM person_fact_verification`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY priority DESC, retry_at ASC LIMIT ?"
	args = append(args, limit)
	rows, err := c.Query(query, args...)
	if err != nil {
		return nil, err
	}
	items, err := scanRowsToMaps(rows)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for _, row := range items {
		supplement := []string{}
		if raw := stringFromRow(row, "supplement"); raw != "" {
			_ = json.Unmarshal([]byte(raw), &supplement)
		}
		out = append(out, map[string]any{
			"paragraph_hash": stringFromRow(row, "paragraph_hash"),
			"person_id":      stringFromRow(row, "person_id"),
			"fact":           stringFromRow(row, "fact"),
			"revision":       stringFromRow(row, "revision"),
			"state":          stringFromRow(row, "state"),
			"priority":       intFromRow(row, "priority"),
			"proof":          stringFromRow(row, "proof"),
			"supplement":     supplement,
			"retry_at":       intFromRow(row, "retry_at"),
			"was_verified":   miscBoolValue(row["was_verified"]),
		})
	}
	return out, nil
}

// ReviewAttribution 管理端补充或撤回同一聊天流的来源消息 ID，重置核验状态为 pending
func (s *Store) ReviewAttribution(paragraphHash, personID, fact, expectedRevision string, previousMessageIDs, messageIDs []string) error {
	if len(messageIDs) > AttributionMaxEvidenceIDs {
		return fmt.Errorf("证据必须是至多 %d 个消息 ID", AttributionMaxEvidenceIDs)
	}
	for _, item := range messageIDs {
		if strings.TrimSpace(item) == "" {
			return fmt.Errorf("证据必须是至多 %d 个消息 ID", AttributionMaxEvidenceIDs)
		}
	}
	prevJSON, err := encodeSortedUniqueJSON(previousMessageIDs)
	if err != nil {
		return err
	}
	nextJSON, err := encodeSortedUniqueJSON(messageIDs)
	if err != nil {
		return err
	}
	return s.Transaction(true, func(tx *Tx) error {
		row, err := s.GetParagraph(paragraphHash)
		if err != nil {
			return err
		}
		if row == nil || miscBoolValue(row["is_deleted"]) || PersonAttributionRevision(row) != expectedRevision {
			return fmt.Errorf("段落已变更，请重新读取")
		}
		res, err := tx.Conn().Exec(
			`UPDATE person_fact_verification
			 SET state = 'pending', priority = 1, proof = '', was_verified = 0, supplement = ?
			 WHERE paragraph_hash = ? AND person_id = ? AND fact = ? AND revision = ? AND supplement = ?`,
			nextJSON, paragraphHash, personID, fact, expectedRevision, prevJSON,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("核验记录已变更或不存在")
		}
		return nil
	})
}

// VerifiedFacts 返回段落中已通过归属核验的事实文本列表；提供 inspector 时会按原始消息复核
func (s *Store) VerifiedFacts(row map[string]any, personID string, inspector AttributionSourceInspector) ([]string, error) {
	if row == nil {
		return nil, nil
	}
	if err := s.requestAttributionVerification(row, 1); err != nil {
		return nil, err
	}
	rev := PersonAttributionRevision(row)
	hashValue := stringFromRow(row, "hash")
	c, err := s.ResolveConn(nil)
	if err != nil {
		return nil, err
	}
	rows, err := c.Query(
		`SELECT person_id, fact, state, proof, supplement
		 FROM person_fact_verification
		 WHERE paragraph_hash = ? AND revision = ? AND (state = 'verified' OR was_verified = 1)`,
		hashValue, rev,
	)
	if err != nil {
		return nil, err
	}
	items, err := scanRowsToMaps(rows)
	if err != nil {
		return nil, err
	}
	verified := make(map[string]struct{}, len(items))
	for _, item := range items {
		pid := stringFromRow(item, "person_id")
		if personID != "" && pid != personID {
			continue
		}
		fact := stringFromRow(item, "fact")
		oldState := stringFromRow(item, "state")
		proof := stringFromRow(item, "proof")
		supplement := stringFromRow(item, "supplement")
		state := oldState
		latest := proof
		if inspector != nil {
			canonical := s.canonicalNameForBinding(c, row, pid)
			state, latest = inspector(row, pid, fact, supplement, canonical)
			if state != oldState || latest != proof {
				retryAt := time.Now().Unix() + WritebackRetryBackoffSeconds
				updated := false
				err := s.Transaction(true, func(tx *Tx) error {
					res, execErr := tx.Conn().Exec(
						`UPDATE person_fact_verification
						 SET state = ?, proof = ?, was_verified = 1, retry_at = ?
						 WHERE paragraph_hash = ? AND person_id = ? AND fact = ? AND revision = ?
						   AND state = ? AND proof = ? AND supplement = ?`,
						state, latest, retryAt, hashValue, pid, fact, rev, oldState, proof, supplement,
					)
					if execErr != nil {
						return execErr
					}
					affected, affErr := res.RowsAffected()
					if affErr != nil {
						return affErr
					}
					updated = affected > 0
					return nil
				})
				if err != nil || !updated {
					continue
				}
			}
		}
		if state == "verified" {
			verified[fact] = struct{}{}
		}
	}
	out := make([]string, 0, len(verified))
	for _, text := range PersonAttributionFacts(row) {
		if _, ok := verified[text]; ok {
			out = append(out, text)
		}
	}
	return out, nil
}

func (s *Store) requestAttributionVerification(row map[string]any, priority int) error {
	people := PersonAttributionBindings(row)
	if len(people) == 0 || miscBoolValue(row["is_deleted"]) {
		return nil
	}
	meta, _ := row["metadata"].(map[string]any)
	if meta == nil {
		return nil
	}
	explicit, ok := meta["attribution_fact_people"]
	explicitMap := map[string]any{}
	if ok && explicit != nil {
		cast, isMap := explicit.(map[string]any)
		if !isMap {
			return nil
		}
		explicitMap = cast
	}
	texts := PersonAttributionFacts(row)
	if len(texts) > 64 {
		return nil
	}
	peopleSet := make(map[string]struct{}, len(people))
	for _, pid := range people {
		peopleSet[pid] = struct{}{}
	}
	hashValue := stringFromRow(row, "hash")
	rev := PersonAttributionRevision(row)
	type taskEntry struct {
		personID string
		fact     string
	}
	tasks := make([]taskEntry, 0, len(texts))
	for _, fact := range texts {
		var candidates []string
		if raw, exists := explicitMap[fact]; exists {
			switch typed := raw.(type) {
			case []string:
				candidates = typed
			case []any:
				for _, v := range typed {
					if s, ok := v.(string); ok {
						candidates = append(candidates, s)
					}
				}
			}
		} else {
			candidates = people
		}
		if len(candidates) == 1 {
			if _, ok := peopleSet[candidates[0]]; ok {
				tasks = append(tasks, taskEntry{personID: candidates[0], fact: fact})
			}
		}
	}
	if len(tasks) == 0 {
		return nil
	}
	c, err := s.ResolveConn(nil)
	if err != nil {
		return err
	}
	type existingState struct {
		rev      string
		state    string
		priority int
	}
	rows, err := c.Query("SELECT person_id, fact, revision, state, priority FROM person_fact_verification WHERE paragraph_hash = ?", hashValue)
	if err != nil {
		return err
	}
	items, err := scanRowsToMaps(rows)
	if err != nil {
		return err
	}
	existing := make(map[taskEntry]existingState, len(items))
	for _, item := range items {
		key := taskEntry{personID: stringFromRow(item, "person_id"), fact: stringFromRow(item, "fact")}
		existing[key] = existingState{
			rev:      stringFromRow(item, "revision"),
			state:    stringFromRow(item, "state"),
			priority: intFromRow(item, "priority"),
		}
	}
	changed := make([]taskEntry, 0, len(tasks))
	for _, task := range tasks {
		old, exists := existing[task]
		if !exists || old.rev != rev || (old.state == "pending" && old.priority < priority) {
			changed = append(changed, task)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	return s.Transaction(true, func(tx *Tx) error {
		current, err := s.GetParagraph(hashValue)
		if err != nil || current == nil || PersonAttributionRevision(current) != rev {
			return err
		}
		for _, task := range changed {
			if _, err := tx.Conn().Exec(
				`INSERT INTO person_fact_verification(paragraph_hash, person_id, fact, revision, priority, state)
				 VALUES (?, ?, ?, ?, ?, 'pending')
				 ON CONFLICT(paragraph_hash, person_id, fact) DO UPDATE SET
				     was_verified = CASE WHEN revision <> excluded.revision THEN 0 ELSE was_verified END,
				     state = CASE WHEN revision <> excluded.revision THEN 'pending' ELSE state END,
				     supplement = CASE WHEN revision <> excluded.revision THEN '[]' ELSE supplement END,
				     proof = CASE WHEN revision <> excluded.revision THEN '' ELSE proof END,
				     priority = MAX(priority, excluded.priority),
				     revision = excluded.revision`,
				hashValue, task.personID, task.fact, rev, priority,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) canonicalNameForBinding(c *Conn, row map[string]any, personID string) string {
	meta, _ := row["metadata"].(map[string]any)
	declared, ok := meta["identity_bindings"].(map[string]any)
	if !ok {
		return ""
	}
	var canonical string
	err := c.QueryRow("SELECT canonical_name FROM person_identities WHERE person_id = ?", personID).Scan(&canonical)
	if err != nil || canonical == "" {
		return ""
	}
	binding, ok := declared[canonical].(map[string]any)
	if !ok || stringFromRow(binding, "person_id") != personID {
		return ""
	}
	return canonical
}

func encodeSortedUniqueJSON(items []string) (string, error) {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	sort.Strings(out)
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
