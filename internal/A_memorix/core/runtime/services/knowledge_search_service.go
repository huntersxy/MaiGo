package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"MaiGo/internal/A_memorix/core/retrieval"
	"MaiGo/internal/A_memorix/core/storage"
	"MaiGo/internal/A_memorix/core/utils"
)

const (
	knowledgeCatalogMaxItems       = 20
	knowledgeCatalogDescMaxRunes   = 80
	knowledgeEvidenceBudgetRunes   = 16000
	knowledgeContextMaxPerHit      = 2
	knowledgeContextMaxTotal       = 8
)

// ErrKnowledgeInstallationUnavailable 不区分安装不存在与当前聊天无权访问
var ErrKnowledgeInstallationUnavailable = errors.New("knowledge_installation_unavailable")

// KnowledgeSearchService 以安装映射确定可读资料，候选排名不代表答案充分性
type KnowledgeSearchService struct {
	*Base
	deps SearchDeps
}

// NewKnowledgeSearchService 构造知识包检索服务
func NewKnowledgeSearchService(base *Base, deps SearchDeps) *KnowledgeSearchService {
	return &KnowledgeSearchService{Base: base, deps: deps}
}

// ResolveOptions 控制知识安装快照解析的内容粒度
type ResolveOptions struct {
	IncludeContent      bool
	IncludeAssociations bool
	EvidenceHashes      []string
}

// Resolve 解析当前会话可见的知识包安装映射与检索作用域
func (s *KnowledgeSearchService) Resolve(
	chatID string,
	sharedChatIDs []string,
	installationIDs []string,
	opts ResolveOptions,
) ([]map[string]any, []map[string]any, *RetrievalScope, error) {
	store := s.Meta()
	if store == nil {
		return nil, nil, nil, errors.New("metadata store 未初始化")
	}
	var (
		packages []map[string]any
		mappings []map[string]any
		scope    *RetrievalScope
	)
	err := store.Transaction(false, func(tx *storage.Tx) error {
		var resolveErr error
		packages, mappings, scope, resolveErr = s.resolveSnapshot(store, chatID, sharedChatIDs, installationIDs, opts)
		return resolveErr
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return packages, mappings, scope, nil
}

func (s *KnowledgeSearchService) resolveSnapshot(
	store Metadata,
	chatID string,
	sharedChatIDs []string,
	installationIDs []string,
	opts ResolveOptions,
) ([]map[string]any, []map[string]any, *RetrievalScope, error) {
	packages, err := s.catalogRows(store, chatID, sharedChatIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	available := make(map[string]struct{}, len(packages))
	for _, pkg := range packages {
		available[asString(pkg["installation_id"])] = struct{}{}
	}
	if len(installationIDs) > 0 {
		selected := make(map[string]struct{}, len(installationIDs))
		for _, id := range installationIDs {
			if _, ok := available[id]; !ok {
				return nil, nil, nil, ErrKnowledgeInstallationUnavailable
			}
			selected[id] = struct{}{}
		}
		filtered := make([]map[string]any, 0, len(selected))
		for _, pkg := range packages {
			if _, ok := selected[asString(pkg["installation_id"])]; ok {
				filtered = append(filtered, pkg)
			}
		}
		packages = filtered
	}
	pkgIDs := make([]string, 0, len(packages))
	for _, pkg := range packages {
		pkgIDs = append(pkgIDs, asString(pkg["installation_id"]))
	}
	idsJSONBytes, err := json.Marshal(pkgIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	idsJSON := string(idsJSONBytes)
	columns := "m.paragraph_hash"
	if opts.IncludeContent {
		columns = "m.installation_id, m.doc_id, m.paragraph_hash, m.document_metadata_json, p.content"
	}
	criterion := ""
	params := []any{idsJSON}
	if opts.EvidenceHashes != nil {
		hashesJSONBytes, err := json.Marshal(opts.EvidenceHashes)
		if err != nil {
			return nil, nil, nil, err
		}
		criterion = "AND m.paragraph_hash IN (SELECT value FROM json_each(?))"
		params = append(params, string(hashesJSONBytes))
	}
	mappings, err := store.Query(fmt.Sprintf(`
		SELECT %s
		FROM knowledge_package_paragraphs m
		JOIN paragraphs p ON p.hash = m.paragraph_hash
		WHERE m.installation_id IN (SELECT value FROM json_each(?))
		  AND COALESCE(p.is_deleted, 0) = 0 %s
		ORDER BY m.installation_id, m.doc_id
	`, columns, criterion), params...)
	if err != nil {
		return nil, nil, nil, err
	}
	if opts.EvidenceHashes != nil && opts.IncludeContent && len(mappings) > 0 {
		neighbors, nErr := s.neighborRows(store, mappings)
		if nErr != nil {
			return nil, nil, nil, nErr
		}
		mappings = append(mappings, neighbors...)
	}
	paragraphIDs := make(map[string]struct{}, len(mappings))
	for _, mapping := range mappings {
		if h := strings.TrimSpace(asString(mapping["paragraph_hash"])); h != "" {
			paragraphIDs[h] = struct{}{}
		}
	}
	scope := &RetrievalScope{
		Key:          "knowledge:" + idsJSON,
		ParagraphIDs: paragraphIDs,
		RelationIDs:  map[string]struct{}{},
		EntityIDs:    map[string]struct{}{},
		EpisodeIDs:   map[string]struct{}{},
	}
	if len(paragraphIDs) == 0 || !opts.IncludeAssociations {
		return packages, mappings, scope, nil
	}
	sortedHashes := make([]string, 0, len(paragraphIDs))
	for h := range paragraphIDs {
		sortedHashes = append(sortedHashes, h)
	}
	sort.Strings(sortedHashes)
	hashesJSONBytes, err := json.Marshal(sortedHashes)
	if err != nil {
		return nil, nil, nil, err
	}
	hashesJSON := string(hashesJSONBytes)
	relRows, err := store.Query(`
		WITH allowed(value) AS MATERIALIZED (SELECT value FROM json_each(?))
		SELECT r.hash FROM allowed a
		CROSS JOIN relations r ON r.source_paragraph = a.value
		WHERE COALESCE(r.is_inactive, 0) = 0
		UNION
		SELECT r.hash FROM allowed a
		CROSS JOIN paragraph_relations pr ON pr.paragraph_hash = a.value
		CROSS JOIN relations r ON r.hash = pr.relation_hash
		WHERE COALESCE(r.is_inactive, 0) = 0
	`, hashesJSON)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, row := range relRows {
		if h := strings.TrimSpace(asString(row["hash"])); h != "" {
			scope.RelationIDs[h] = struct{}{}
		}
	}
	entRows, err := store.Query(`
		SELECT DISTINCT e.hash FROM entities e
		JOIN paragraph_entities pe ON e.hash = pe.entity_hash
		WHERE COALESCE(e.is_deleted, 0) = 0
		  AND pe.paragraph_hash IN (SELECT value FROM json_each(?))
	`, hashesJSON)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, row := range entRows {
		if h := strings.TrimSpace(asString(row["hash"])); h != "" {
			scope.EntityIDs[h] = struct{}{}
		}
	}
	return packages, mappings, scope, nil
}

func (s *KnowledgeSearchService) neighborRows(store Metadata, hits []map[string]any) ([]map[string]any, error) {
	wanted := make([][]any, 0, len(hits)*2)
	direct := make(map[string]struct{}, len(hits))
	for _, row := range hits {
		instID := asString(row["installation_id"])
		docID := asString(row["doc_id"])
		direct[instID+"\x00"+docID] = struct{}{}
		meta := jsonObject(rowString(row, "document_metadata_json"))
		chunk, ok := strictInt(meta["chunk_index"])
		docRef := asString(meta["document_id"])
		sectionPath, hasSection := meta["section_path"]
		if !ok || docRef == "" || !hasSection {
			continue
		}
		for _, offset := range []int{-1, 1} {
			wanted = append(wanted, []any{instID, docRef, sectionPath, chunk + offset})
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	wantedBytes, err := json.Marshal(wanted)
	if err != nil {
		return nil, err
	}
	rows, err := store.Query(`
		WITH wanted AS MATERIALIZED (
			SELECT DISTINCT json_extract(value,'$[0]') AS installation,
				   json_extract(value,'$[1]') AS document,
				   json_extract(value,'$[2]') AS section,
				   json_extract(value,'$[3]') AS chunk
			FROM json_each(?)
		)
		SELECT m.installation_id, m.doc_id, m.paragraph_hash, m.document_metadata_json, p.content
		FROM knowledge_package_paragraphs m
		JOIN wanted w ON w.installation = m.installation_id
			AND w.document = json_extract(m.document_metadata_json, '$.document_id')
			AND w.section = json_extract(m.document_metadata_json, '$.section_path')
			AND w.chunk = json_extract(m.document_metadata_json, '$.chunk_index')
		JOIN paragraphs p ON p.hash = m.paragraph_hash
		WHERE COALESCE(p.is_deleted, 0) = 0
		ORDER BY m.installation_id, m.doc_id
	`, string(wantedBytes))
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		key := asString(row["installation_id"]) + "\x00" + asString(row["doc_id"])
		if _, exists := direct[key]; !exists {
			out = append(out, row)
		}
	}
	return out, nil
}

// Catalog 返回当前聊天可见的知识包目录（最多 20 项，描述截断至 80 字符）
func (s *KnowledgeSearchService) Catalog(chatID string, sharedChatIDs []string, groupID string, userID string) map[string]any {
	if s.deps.IsChatFiltered != nil && s.deps.IsChatFiltered(true, chatID, groupID, userID) {
		return map[string]any{"success": true, "filtered": true, "items": []map[string]any{}, "total": 0, "truncated": false}
	}
	store := s.Meta()
	if store == nil {
		return map[string]any{"success": false, "error": "metadata store 未初始化", "items": []map[string]any{}, "total": 0, "truncated": false}
	}
	packages, err := s.catalogRows(store, chatID, sharedChatIDs)
	if err != nil {
		return map[string]any{"success": false, "error": err.Error(), "items": []map[string]any{}, "total": 0, "truncated": false}
	}
	limit := len(packages)
	if limit > knowledgeCatalogMaxItems {
		limit = knowledgeCatalogMaxItems
	}
	items := make([]map[string]any, 0, limit)
	for _, row := range packages[:limit] {
		manifest := jsonObject(rowString(row, "manifest_json"))
		pkgInfo := asMap(manifest["package"])
		desc := asString(pkgInfo["description"])
		if utf8.RuneCountInString(desc) > knowledgeCatalogDescMaxRunes {
			desc = string([]rune(desc)[:knowledgeCatalogDescMaxRunes])
		}
		items = append(items, map[string]any{
			"installation_id": asString(row["installation_id"]),
			"package_id":      asString(row["package_id"]),
			"name":            asString(row["name"]),
			"version":         asString(row["version"]),
			"description":     desc,
		})
	}
	return map[string]any{
		"success":   true,
		"items":     items,
		"total":     len(packages),
		"truncated": len(packages) > knowledgeCatalogMaxItems,
	}
}

func (s *KnowledgeSearchService) catalogRows(store Metadata, chatID string, sharedChatIDs []string) ([]map[string]any, error) {
	seen := map[string]struct{}{}
	chats := make([]string, 0, 1+len(sharedChatIDs))
	for _, raw := range append([]string{chatID}, sharedChatIDs...) {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			if _, ok := seen[trimmed]; !ok {
				seen[trimmed] = struct{}{}
				chats = append(chats, trimmed)
			}
		}
	}
	sort.Strings(chats)
	chatsBytes, err := json.Marshal(chats)
	if err != nil {
		return nil, err
	}
	return store.Query(`
		SELECT installation_id, package_id, version, name, manifest_json
		FROM knowledge_packages
		WHERE status = 'installed' AND content_level = 'knowledge'
		  AND (scope_type = 'global' OR
		       (scope_type = 'chat' AND chat_id IN (SELECT value FROM json_each(?))))
		ORDER BY package_id, version, installation_id
	`, string(chatsBytes))
}

func knowledgeProvenance(mapping map[string]any, pkg map[string]any) map[string]any {
	source := map[string]any{
		"installation_id": asString(pkg["installation_id"]),
		"package_id":      asString(pkg["package_id"]),
		"name":            asString(pkg["name"]),
		"version":         asString(pkg["version"]),
		"doc_id":          asString(mapping["doc_id"]),
	}
	meta := jsonObject(rowString(mapping, "document_metadata_json"))
	for _, key := range []string{"original_source", "document_id", "section_path", "chunk_index"} {
		if val, ok := meta[key]; ok {
			source[key] = val
		}
	}
	return source
}

// BuildEvidence 按规范化文本去重、挂载出处、补充相邻块并执行 16000 字符预算裁剪
func (s *KnowledgeSearchService) BuildEvidence(
	results []map[string]any,
	packages []map[string]any,
	mappings []map[string]any,
	limit int,
) []map[string]any {
	pkgMap := make(map[string]map[string]any, len(packages))
	for _, pkg := range packages {
		pkgMap[asString(pkg["installation_id"])] = pkg
	}
	byHash := make(map[string][]map[string]any, len(mappings))
	byText := make(map[string][]map[string]any, len(mappings))
	for _, mapping := range mappings {
		hashValue := asString(mapping["paragraph_hash"])
		byHash[hashValue] = append(byHash[hashValue], mapping)
		norm := utils.NormalizeText(asString(mapping["content"]))
		byText[norm] = append(byText[norm], mapping)
	}
	hits := make([]map[string]any, 0, limit)
	seen := make(map[string]struct{}, limit)
	for _, item := range results {
		hashValue := asString(item["hash"])
		matchedMappings, ok := byHash[hashValue]
		if !ok || len(matchedMappings) == 0 {
			continue
		}
		content := asString(matchedMappings[0]["content"])
		normKey := utils.NormalizeText(content)
		if _, dup := seen[normKey]; dup {
			continue
		}
		seen[normKey] = struct{}{}
		sources := make([]map[string]any, 0, len(byText[normKey]))
		for _, m := range byText[normKey] {
			sources = append(sources, knowledgeProvenance(m, pkgMap[asString(m["installation_id"])]))
		}
		score, _ := asFloat(item["score"])
		hits = append(hits, map[string]any{
			"hash":       hashValue,
			"type":       "paragraph",
			"content":    content,
			"score":      score,
			"source":     "knowledge_package",
			"metadata":   map[string]any{},
			"provenance": sources,
			"context":    []map[string]any{},
		})
		if len(hits) >= limit {
			break
		}
	}

	type orderKey struct {
		installationID string
		documentID     string
		sectionKey     string
	}
	ordered := make(map[orderKey]map[int][]map[string]any)
	for _, mapping := range mappings {
		source := knowledgeProvenance(mapping, pkgMap[asString(mapping["installation_id"])])
		chunk, ok := strictInt(source["chunk_index"])
		docID := asString(source["document_id"])
		sectionPath, hasSection := source["section_path"]
		if !ok || docID == "" || !hasSection {
			continue
		}
		sectionBytes, _ := json.Marshal(sectionPath)
		key := orderKey{
			installationID: asString(mapping["installation_id"]),
			documentID:     docID,
			sectionKey:     string(sectionBytes),
		}
		if ordered[key] == nil {
			ordered[key] = make(map[int][]map[string]any)
		}
		ordered[key][chunk] = append(ordered[key][chunk], mapping)
	}

	used := make(map[string]struct{}, len(hits))
	for _, hit := range hits {
		used[asString(hit["hash"])] = struct{}{}
	}
	supplements := 0
	for _, hit := range hits {
		usedDirections := map[int]bool{}
		provenanceList, _ := hit["provenance"].([]map[string]any)
		contexts, _ := hit["context"].([]map[string]any)
		for _, source := range provenanceList {
			chunk, ok := strictInt(source["chunk_index"])
			docID := asString(source["document_id"])
			sectionPath, hasSection := source["section_path"]
			if !ok || docID == "" || !hasSection {
				continue
			}
			sectionBytes, _ := json.Marshal(sectionPath)
			key := orderKey{
				installationID: asString(source["installation_id"]),
				documentID:     docID,
				sectionKey:     string(sectionBytes),
			}
			neighbors := ordered[key]
			for _, direction := range []int{-1, 1} {
				if usedDirections[direction] {
					continue
				}
				choices := neighbors[chunk+direction]
				if len(choices) != 1 || supplements >= knowledgeContextMaxTotal || len(contexts) >= knowledgeContextMaxPerHit {
					continue
				}
				mapping := choices[0]
				mHash := asString(mapping["paragraph_hash"])
				if _, exists := used[mHash]; exists {
					continue
				}
				used[mHash] = struct{}{}
				usedDirections[direction] = true
				contexts = append(contexts, map[string]any{
					"hash":       mHash,
					"content":    asString(mapping["content"]),
					"provenance": []map[string]any{knowledgeProvenance(mapping, pkgMap[asString(mapping["installation_id"])])},
				})
				supplements++
			}
		}
		hit["context"] = contexts
	}

	totalRunes := 0
	for _, hit := range hits {
		totalRunes += utf8.RuneCountInString(asString(hit["content"]))
		contexts, _ := hit["context"].([]map[string]any)
		for _, c := range contexts {
			totalRunes += utf8.RuneCountInString(asString(c["content"]))
		}
	}
	for i := len(hits) - 1; i >= 0 && totalRunes > knowledgeEvidenceBudgetRunes; i-- {
		contexts, _ := hits[i]["context"].([]map[string]any)
		for len(contexts) > 0 && totalRunes > knowledgeEvidenceBudgetRunes {
			removed := contexts[len(contexts)-1]
			contexts = contexts[:len(contexts)-1]
			totalRunes -= utf8.RuneCountInString(asString(removed["content"]))
		}
		hits[i]["context"] = contexts
	}
	for len(hits) > 0 && totalRunes > knowledgeEvidenceBudgetRunes {
		removed := hits[len(hits)-1]
		hits = hits[:len(hits)-1]
		totalRunes -= utf8.RuneCountInString(asString(removed["content"]))
	}
	for i, hit := range hits {
		hit["evidence_id"] = fmt.Sprintf("K%d", i+1)
		contexts, _ := hit["context"].([]map[string]any)
		for j, c := range contexts {
			c["evidence_id"] = fmt.Sprintf("K%d.%d", i+1, j+1)
		}
		hit["context"] = contexts
	}
	return hits
}

// Search 执行知识包检索并在检索后重新校验安装可见性
func (s *KnowledgeSearchService) Search(ctx context.Context, request SearchMemoryRequest) (map[string]any, error) {
	base := map[string]any{
		"purpose":             "knowledge",
		"summary":             "",
		"hits":                []map[string]any{},
		"success":             true,
		"filtered":            false,
		"retrieval_status":    "empty",
		"evidence_assessment": "unverified",
	}
	mode := strings.ToLower(strings.TrimSpace(request.Mode))
	if mode == "" {
		mode = "search"
	}
	if mode != "search" ||
		request.PersonID != "" ||
		request.TimeStart != nil ||
		request.TimeEnd != nil ||
		strings.TrimSpace(request.Query) == "" ||
		request.Limit < 1 || request.Limit > 20 ||
		!request.RespectFilter {
		base["success"] = false
		base["retrieval_status"] = "error"
		base["error"] = "invalid_knowledge_parameters"
		return base, nil
	}
	if s.deps.IsChatFiltered != nil && s.deps.IsChatFiltered(true, request.ChatID, request.GroupID, request.UserID) {
		base["filtered"] = true
		base["retrieval_status"] = "filtered"
		return base, nil
	}
	if s.deps.Initialize != nil {
		if err := s.deps.Initialize(ctx); err != nil {
			base["success"] = false
			base["retrieval_status"] = "error"
			base["error"] = err.Error()
			return base, nil
		}
	}
	if s.Meta() == nil || s.deps.ExecuteSearch == nil {
		base["success"] = false
		base["retrieval_status"] = "unavailable"
		base["error"] = "knowledge_runtime_unavailable"
		return base, nil
	}
	if s.deps.RuntimeCapabilityStatus != nil {
		status := s.deps.RuntimeCapabilityStatus()
		base["degraded"] = pyTruthy(status["degraded"])
		base["retrieval_ready"] = pyTruthy(status["retrieval_ready"])
		base["retrieval_mode"] = asString(status["retrieval_mode"])
		channels := asStringList(status["available_channels"])
		base["available_channels"] = channels
		base["unavailable_channels"] = asStringList(status["unavailable_channels"])
		channelSet := make(map[string]struct{}, len(channels))
		for _, ch := range channels {
			channelSet[ch] = struct{}{}
		}
		_, hasSparse := channelSet["sparse"]
		_, hasVec := channelSet["vector_read"]
		_, hasEmb := channelSet["embedding"]
		knowledgeReady := hasSparse || (hasVec && hasEmb)
		if !pyTruthy(status["retrieval_ready"]) || !knowledgeReady {
			base["success"] = false
			base["retrieval_status"] = "unavailable"
			base["error"] = "knowledge_runtime_unavailable"
			return base, nil
		}
	}
	_, _, scope, err := s.Resolve(request.ChatID, request.SharedChatIDs, request.InstallationIDs, ResolveOptions{
		IncludeContent:      false,
		IncludeAssociations: true,
	})
	if err != nil {
		if errors.Is(err, ErrKnowledgeInstallationUnavailable) {
			base["success"] = false
			base["retrieval_status"] = "unavailable"
			base["error"] = err.Error()
			return base, nil
		}
		base["success"] = false
		base["retrieval_status"] = "error"
		base["error"] = err.Error()
		return base, nil
	}
	if len(scope.ParagraphIDs) == 0 {
		return base, nil
	}
	budget := request.Limit
	paragraphs := pyIntOr(s.Cfg("retrieval.top_k_paragraphs", 20), 20, 0)
	relations := pyIntOr(s.Cfg("retrieval.top_k_relations", 10), 10, 0)
	if paragraphs+relations > budget {
		budget = paragraphs + relations
	}
	execRes, err := s.deps.ExecuteSearch(ctx, SearchExecutionRequest{
		Caller:          "knowledge_search",
		StreamID:        stringPtrOrNil(request.ChatID),
		GroupID:         stringPtrOrNil(request.GroupID),
		UserID:          stringPtrOrNil(request.UserID),
		QueryType:       "search",
		Query:           request.Query,
		TopK:            request.Limit,
		CandidateTopK:   budget,
		Scope:           scope,
		UseThreshold:    false,
		EnablePPR:       pyTruthy(s.Cfg("retrieval.enable_ppr", true)),
		EnforceChatFilt: true,
		Purpose:         "knowledge",
		InstallationIDs: request.InstallationIDs,
		PolicyKey:       retrieval.KnowledgePolicy.Key,
	})
	if err != nil {
		base["success"] = false
		base["retrieval_status"] = "error"
		base["error"] = err.Error()
		return base, nil
	}
	if !execRes.Success {
		base["success"] = false
		base["retrieval_status"] = "error"
		base["error"] = execRes.Error
		return base, nil
	}
	if execRes.ChatFiltered {
		base["filtered"] = true
		base["retrieval_status"] = "filtered"
		return base, nil
	}
	evidenceHashes := make([]string, 0, len(execRes.Results))
	for _, item := range execRes.Results {
		if h := strings.TrimSpace(asString(item["hash"])); h != "" {
			evidenceHashes = append(evidenceHashes, h)
		}
	}
	packages, mappings, currentScope, err := s.Resolve(request.ChatID, request.SharedChatIDs, request.InstallationIDs, ResolveOptions{
		IncludeContent:      true,
		IncludeAssociations: false,
		EvidenceHashes:      evidenceHashes,
	})
	if err != nil {
		if errors.Is(err, ErrKnowledgeInstallationUnavailable) {
			base["success"] = false
			base["retrieval_status"] = "unavailable"
			base["error"] = err.Error()
			return base, nil
		}
		base["success"] = false
		base["retrieval_status"] = "error"
		base["error"] = err.Error()
		return base, nil
	}
	hits := s.BuildEvidence(execRes.Results, packages, mappings, request.Limit)
	hasVisibleMatch := false
	for _, h := range evidenceHashes {
		if _, ok := currentScope.ParagraphIDs[h]; ok {
			hasVisibleMatch = true
			break
		}
	}
	budgetFiltered := len(hits) == 0 && hasVisibleMatch
	base["hits"] = hits
	if len(hits) > 0 {
		base["retrieval_status"] = "candidates"
		base["summary"] = "待核验资料"
	} else if budgetFiltered {
		base["retrieval_status"] = "filtered"
		base["filtered"] = true
		base["reason"] = "evidence_budget_exceeded"
	} else {
		base["retrieval_status"] = "empty"
	}
	return base, nil
}

func strictInt(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		if typed == float64(int(typed)) {
			return int(typed), true
		}
	case json.Number:
		if v, err := typed.Int64(); err == nil {
			return int(v), true
		}
	}
	return 0, false
}
