package agent

// ACP 工具权限策略：三档纯客户端拦截、工作区路径边界校验与选项匹配。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	PermissionPolicyApprovalRequired = "approval_required"
	PermissionPolicyAutoAcceptEdits  = "auto_accept_edits"
	PermissionPolicyFullAccess       = "full_access"

	PermissionAllowOnce    = "allow_once"
	PermissionAllowAlways  = "allow_always"
	PermissionRejectOnce   = "reject_once"
	PermissionRejectAlways = "reject_always"

	maxChangedPaths       = 256
	maxRawInputScanDepth  = 6
	maxRawInputScanNodes  = 4096
)

// PermissionDisposition 策略求值结果
type PermissionDisposition string

const (
	PermissionDispositionAllow PermissionDisposition = "allow"
	PermissionDispositionAsk   PermissionDisposition = "ask"
	PermissionDispositionDeny  PermissionDisposition = "deny"
)

var (
	readToolKinds     = map[string]struct{}{"read": {}, "search": {}, "think": {}}
	mutationToolKinds = map[string]struct{}{"edit": {}, "delete": {}, "move": {}}

	singleFilePrimaryPathKeys = map[string]struct{}{
		"path": {}, "filePath": {}, "file_path": {},
	}
	rawInputPathKeys = []string{
		"path", "filePath", "file_path",
		"old_path", "oldPath", "new_path", "newPath",
		"source_path", "sourcePath", "destination", "destination_path", "destinationPath",
		"dest", "target_path", "targetPath",
	}
	moveDeleteExtraPathKeys = []string{"source", "src", "from", "to", "target"}
	rawInputPathListKeys    = []string{"paths", "file_paths", "filePaths", "files"}
	rawInputNestedEditKeys  = []string{"edits", "writes", "changes"}
	rawInputPatchKeys       = map[string]struct{}{"patch": {}, "diff": {}}

	readSafeLocationKeys = map[string]struct{}{
		"startLine": {}, "endLine": {}, "start_line": {}, "end_line": {},
		"startCol": {}, "endCol": {}, "start_col": {}, "end_col": {},
		"line": {}, "range": {},
	}
	readSafeMetadataKeys = unionStringSets(readSafeLocationKeys, map[string]struct{}{
		"encoding": {}, "explanation": {}, "description": {}, "reason": {},
		"offset": {}, "limit": {},
	})
	pureTextHunkMutationKeys = map[string]struct{}{
		"oldText": {}, "newText": {}, "old_text": {}, "new_text": {},
		"old_string": {}, "new_string": {}, "oldString": {}, "newString": {},
		"old_str": {}, "new_str": {}, "oldStr": {}, "newStr": {},
		"insertLine": {}, "insert_line": {}, "text": {}, "content": {},
		"replace_all": {}, "replaceAll": {},
	}
	pureTextHunkKeys       = unionStringSets(readSafeLocationKeys, pureTextHunkMutationKeys)
	editMetadataRawKeys    = unionStringSets(pureTextHunkMutationKeys, map[string]struct{}{
		"contents": {}, "create": {}, "overwrite": {}, "append": {}, "mode": {},
		"dry_run": {}, "dryRun": {}, "recursive": {}, "force": {},
		"expected_replacements": {}, "expectedReplacements": {},
		"allow_multiple": {}, "allowMultiple": {}, "is_new_file": {}, "isNewFile": {},
		"create_directories": {}, "createDirectories": {},
		"create_if_missing": {}, "createIfMissing": {},
		"preserve_permissions": {}, "preservePermissions": {},
		"newline": {}, "line_ending": {}, "lineEnding": {},
		"eof_newline": {}, "eofNewline": {},
	})
	safeNonPathRawInputKeys = unionStringSets(readSafeMetadataKeys, editMetadataRawKeys)

	allowedRawChangeOps = map[string]struct{}{
		"add": {}, "delete": {}, "modify": {}, "copy": {}, "move": {},
		"edit": {}, "write": {}, "create": {}, "update": {}, "replace": {},
	}
	rangeCoordKeys = map[string]struct{}{"line": {}, "character": {}, "column": {}}
	rangeDictKeys  = map[string]struct{}{
		"start": {}, "end": {},
		"startLine": {}, "endLine": {}, "start_line": {}, "end_line": {},
		"startCol": {}, "endCol": {}, "start_col": {}, "end_col": {},
		"line": {}, "character": {}, "column": {},
	}
	execRawInputKeys = map[string]struct{}{
		"command": {}, "cmd": {}, "script": {}, "shell": {},
	}
	writeOrExecRawInputKeys = buildWriteOrExecKeys()

	urlSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
)

func unionStringSets(sets ...map[string]struct{}) map[string]struct{} {
	out := map[string]struct{}{}
	for _, s := range sets {
		for k := range s {
			out[k] = struct{}{}
		}
	}
	return out
}

func buildWriteOrExecKeys() map[string]struct{} {
	nonPrimary := map[string]struct{}{}
	for _, k := range rawInputPathKeys {
		if _, primary := singleFilePrimaryPathKeys[k]; !primary {
			nonPrimary[k] = struct{}{}
		}
	}
	nested := map[string]struct{}{}
	for _, k := range rawInputNestedEditKeys {
		nested[k] = struct{}{}
	}
	return unionStringSets(
		execRawInputKeys,
		nested,
		rawInputPatchKeys,
		nonPrimary,
		editMetadataRawKeys,
		map[string]struct{}{"operation": {}},
	)
}

func checkablePath(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" || strings.ContainsRune(text, '\x00') {
		return "", false
	}
	if filepath.IsAbs(text) {
		return text, true
	}
	if strings.HasPrefix(text, "~") || urlSchemeRe.MatchString(text) {
		return "", false
	}
	if os.PathSeparator == '/' && strings.ContainsRune(text, '\\') {
		return "", false
	}
	return text, true
}

func isPlainIntJSON(val any) bool {
	switch n := val.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return float64(int64(n)) == n
	case json.Number:
		_, err := n.Int64()
		return err == nil
	default:
		return false
	}
}

func isSafeRangeValue(val any) bool {
	if isPlainIntJSON(val) {
		return true
	}
	m, ok := val.(map[string]any)
	if !ok || len(m) == 0 {
		return false
	}
	for rk, rv := range m {
		if rv == nil {
			continue
		}
		if _, ok := rangeDictKeys[rk]; !ok {
			return false
		}
		if isPlainIntJSON(rv) {
			continue
		}
		if (rk == "start" || rk == "end") {
			sub, ok := rv.(map[string]any)
			if !ok || len(sub) == 0 {
				return false
			}
			for ck, cv := range sub {
				if _, ok := rangeCoordKeys[ck]; !ok {
					return false
				}
				if cv != nil && !isPlainIntJSON(cv) {
					return false
				}
			}
			continue
		}
		return false
	}
	return true
}

func isSafeNonPathValue(key string, val any) bool {
	if val == nil {
		return true
	}
	switch val.(type) {
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return true
	}
	if key == "range" {
		return isSafeRangeValue(val)
	}
	return false
}

// extractChangedPathsRaw 提取一次工具调用涉及的全部文件路径；无法完整核验时 unknown=true
func extractChangedPathsRaw(toolCall map[string]any) ([]string, bool) {
	if toolCall == nil {
		return nil, false
	}
	paths := make([]string, 0)
	seen := map[string]struct{}{}
	complete := true

	requirePath := func(candidate any) bool {
		checked, ok := checkablePath(candidate)
		if !ok {
			complete = false
			return false
		}
		if _, dup := seen[checked]; !dup {
			seen[checked] = struct{}{}
			paths = append(paths, checked)
		}
		return true
	}

	if locRaw, exists := toolCall["locations"]; exists && locRaw != nil {
		if locations, ok := locRaw.([]any); ok {
			for _, raw := range locations {
				loc, ok := raw.(map[string]any)
				if !ok {
					complete = false
					continue
				}
				requirePath(loc["path"])
			}
		} else {
			complete = false
		}
	}

	if contentRaw, exists := toolCall["content"]; exists && contentRaw != nil {
		if content, ok := contentRaw.([]any); ok {
			for _, raw := range content {
				entry, ok := raw.(map[string]any)
				if !ok {
					complete = false
					continue
				}
				entryType, okType := entry["type"].(string)
				if okType && (entryType == "content" || entryType == "terminal") {
					continue
				}
				if !okType || entryType != "diff" {
					complete = false
					continue
				}
				changesRaw, hasChanges := entry["changes"]
				if !hasChanges || changesRaw == nil {
					requirePath(entry["path"])
					continue
				}
				changes, ok := changesRaw.([]any)
				if !ok {
					complete = false
					continue
				}
				if entry["path"] != nil {
					requirePath(entry["path"])
				}
				for _, chRaw := range changes {
					ch, ok := chRaw.(map[string]any)
					if !ok {
						complete = false
						continue
					}
					op, _ := ch["operation"].(string)
					switch op {
					case "move":
						requirePath(ch["oldPath"])
						requirePath(ch["path"])
					case "add", "delete", "modify", "copy":
						requirePath(ch["path"])
					default:
						complete = false
					}
				}
			}
		} else {
			complete = false
		}
	}

	var validateNestedEditList func(nestedVal any, allowTextOnlyHunks bool, allowMoveDeleteKeys bool, depth int)
	var validateDictItem func(item map[string]any, requireItemPath bool, allowTextOnlyHunks bool, allowMoveDeleteKeys bool, depth int)

	validateDictItem = func(item map[string]any, requireItemPath bool, allowTextOnlyHunks bool, allowMoveDeleteKeys bool, depth int) {
		if len(item) == 0 {
			complete = false
			return
		}
		itemMoveKeys := allowMoveDeleteKeys
		if opVal, exists := item["operation"]; exists && opVal != nil {
			opStr, ok := opVal.(string)
			if !ok {
				complete = false
			} else if _, allowed := allowedRawChangeOps[opStr]; !allowed {
				complete = false
			} else if opStr == "move" {
				itemMoveKeys = true
			}
		}
		allowedPathSet := map[string]struct{}{}
		allowedPathList := make([]string, 0, len(rawInputPathKeys)+len(moveDeleteExtraPathKeys))
		for _, pk := range rawInputPathKeys {
			allowedPathSet[pk] = struct{}{}
			allowedPathList = append(allowedPathList, pk)
		}
		if itemMoveKeys {
			for _, pk := range moveDeleteExtraPathKeys {
				allowedPathSet[pk] = struct{}{}
				allowedPathList = append(allowedPathList, pk)
			}
		}
		itemHasPath := false
		itemHasPrimaryPath := false
		for _, pk := range allowedPathList {
			if val, exists := item[pk]; exists && val != nil {
				if requirePath(val) {
					itemHasPath = true
					if _, primary := singleFilePrimaryPathKeys[pk]; primary {
						itemHasPrimaryPath = true
					}
				}
			}
		}
		if !itemHasPath {
			if requireItemPath || !allowTextOnlyHunks {
				complete = false
				return
			}
			for ik, iv := range item {
				if iv == nil {
					continue
				}
				if _, ok := pureTextHunkKeys[ik]; !ok || !isSafeNonPathValue(ik, iv) {
					complete = false
				}
			}
			return
		}
		for ik, iv := range item {
			if iv == nil || ik == "operation" {
				continue
			}
			if _, ok := allowedPathSet[ik]; ok {
				continue
			}
			if _, ok := rawInputPatchKeys[ik]; ok {
				complete = false
				continue
			}
			isNested := false
			for _, nk := range rawInputNestedEditKeys {
				if ik == nk {
					isNested = true
					break
				}
			}
			if isNested && depth < 2 {
				validateNestedEditList(iv, itemHasPrimaryPath, itemMoveKeys, depth+1)
				continue
			}
			if _, ok := safeNonPathRawInputKeys[ik]; !ok || !isSafeNonPathValue(ik, iv) {
				complete = false
			}
		}
	}

	validateNestedEditList = func(nestedVal any, allowTextOnlyHunks bool, allowMoveDeleteKeys bool, depth int) {
		list, ok := nestedVal.([]any)
		if !ok || len(list) == 0 {
			complete = false
			return
		}
		for _, elem := range list {
			item, ok := elem.(map[string]any)
			if !ok {
				complete = false
				continue
			}
			validateDictItem(item, false, allowTextOnlyHunks, allowMoveDeleteKeys, depth)
		}
	}

	rawInput, hasRawInput := toolCall["rawInput"]
	rawKind := strings.ToLower(strings.TrimSpace(stringValue(toolCall["kind"])))
	_, isMutation := mutationToolKinds[rawKind]
	strictMutationInput := rawKind == "" || isMutation
	if hasRawInput && rawInput != nil {
		rawMap, isMap := rawInput.(map[string]any)
		if !isMap {
			if strictMutationInput {
				complete = false
			}
		} else {
			handledKeys := map[string]struct{}{}
			topPrimaryPath := false
			topMoveDeleteKeys := rawKind == "move" || rawKind == "delete"
			if topOp, exists := rawMap["operation"]; exists && topOp != nil && strictMutationInput {
				handledKeys["operation"] = struct{}{}
				opStr, ok := topOp.(string)
				if !ok {
					complete = false
				} else if _, allowed := allowedRawChangeOps[opStr]; !allowed {
					complete = false
				} else if opStr == "move" {
					topMoveDeleteKeys = true
				}
			}
			for _, key := range rawInputPathKeys {
				if val, exists := rawMap[key]; exists && val != nil {
					handledKeys[key] = struct{}{}
					if requirePath(val) {
						if _, primary := singleFilePrimaryPathKeys[key]; primary {
							topPrimaryPath = true
						}
					}
				}
			}
			if topMoveDeleteKeys {
				for _, key := range moveDeleteExtraPathKeys {
					if val, exists := rawMap[key]; exists && val != nil {
						handledKeys[key] = struct{}{}
						requirePath(val)
					}
				}
			}
			for patchKey := range rawInputPatchKeys {
				if val, exists := rawMap[patchKey]; exists && val != nil {
					complete = false
				}
			}
			for _, listKey := range rawInputPathListKeys {
				val, exists := rawMap[listKey]
				if !exists || val == nil {
					continue
				}
				handledKeys[listKey] = struct{}{}
				listVal, ok := val.([]any)
				if !ok || len(listVal) == 0 {
					complete = false
					continue
				}
				for _, item := range listVal {
					switch typed := item.(type) {
					case string:
						requirePath(typed)
					case map[string]any:
						validateDictItem(typed, true, false, topMoveDeleteKeys, 0)
					default:
						complete = false
					}
				}
			}
			for _, nestedKey := range rawInputNestedEditKeys {
				val, exists := rawMap[nestedKey]
				if !exists || val == nil {
					continue
				}
				handledKeys[nestedKey] = struct{}{}
				validateNestedEditList(val, topPrimaryPath, topMoveDeleteKeys, 0)
			}
			if strictMutationInput {
				for key, val := range rawMap {
					if val == nil {
						continue
					}
					if _, handled := handledKeys[key]; handled {
						continue
					}
					if _, ok := safeNonPathRawInputKeys[key]; !ok || !isSafeNonPathValue(key, val) {
						complete = false
					}
				}
			}
		}
	}

	if !complete || len(paths) > maxChangedPaths {
		return nil, true
	}
	return paths, false
}

// mergeChangedPaths 合并多次工具更新收集到的路径集合；任一侧 unknown 则保持 unknown
func mergeChangedPaths(left []string, leftUnknown bool, right []string, rightUnknown bool) ([]string, bool) {
	if leftUnknown || rightUnknown {
		return nil, true
	}
	merged := make([]string, 0, len(left)+len(right))
	seen := map[string]struct{}{}
	for _, group := range [][]string{left, right} {
		for _, item := range group {
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			merged = append(merged, item)
			if len(merged) > maxChangedPaths {
				return nil, true
			}
		}
	}
	return merged, false
}

func resolvePermissionPath(rawPath, cwd string) (string, bool) {
	if strings.TrimSpace(rawPath) == "" {
		return "", false
	}
	if filepath.IsAbs(rawPath) {
		return rawPath, true
	}
	if strings.TrimSpace(cwd) == "" {
		return "", false
	}
	return filepath.Join(cwd, rawPath), true
}

// realpathLikePython 逐级解析已存在前缀的符号链接，防止 symlink + '..' 逃逸工作区
func realpathLikePython(joined string) (string, bool) {
	abs, err := filepath.Abs(joined)
	if err != nil {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), true
	}
	// 逐步向上找到最长存在祖先，再拼接剩余部分
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), true
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), true
		}
	}
}

func canonicalPathForContainment(rawPath, cwd string) (string, bool) {
	joined, ok := resolvePermissionPath(rawPath, cwd)
	if !ok {
		return "", false
	}
	return realpathLikePython(joined)
}

func pathIsRelativeTo(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func isWithinWorkspace(changedPaths []string, unknown bool, cwd string, extraRoots []string) bool {
	if unknown || len(changedPaths) == 0 {
		return false
	}
	wd, _ := os.Getwd()
	var baseCWD string
	if strings.TrimSpace(cwd) != "" {
		if resolved, ok := resolvePermissionPath(cwd, wd); ok {
			baseCWD = resolved
		}
	}
	roots := make([]string, 0, 1+len(extraRoots))
	if baseCWD != "" {
		if canonical, ok := canonicalPathForContainment(baseCWD, ""); ok {
			roots = append(roots, canonical)
		}
	}
	for _, root := range extraRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if canonical, ok := canonicalPathForContainment(root, baseCWD); ok {
			roots = append(roots, canonical)
		}
	}
	if len(roots) == 0 {
		return false
	}
	for _, changed := range changedPaths {
		canonical, ok := canonicalPathForContainment(changed, baseCWD)
		if !ok {
			return false
		}
		matched := false
		for _, root := range roots {
			if pathIsRelativeTo(canonical, root) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// resolveToolKind 严格按 ACP subject 与 toolCall.kind 判定工具类别，不做标题启发式放行
func resolveToolKind(toolCall map[string]any, subject map[string]any) string {
	if subject != nil && stringValue(subject["type"]) == "command" {
		return "execute"
	}
	if toolCall != nil {
		if rawKind, ok := toolCall["kind"].(string); ok && strings.TrimSpace(rawKind) != "" {
			return strings.ToLower(strings.TrimSpace(rawKind))
		}
	}
	return "other"
}

func rawInputContainsKeys(rawInput any, forbidden map[string]struct{}) bool {
	switch rawInput.(type) {
	case map[string]any, []any:
	default:
		return false
	}
	type frame struct {
		node  any
		depth int
	}
	stack := []frame{{node: rawInput, depth: 0}}
	visited := 0
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		visited++
		if visited > maxRawInputScanNodes {
			return true
		}
		switch typed := top.node.(type) {
		case map[string]any:
			for key, val := range typed {
				if val == nil {
					continue
				}
				if _, hit := forbidden[key]; hit {
					return true
				}
				switch val.(type) {
				case map[string]any, []any:
					if top.depth >= maxRawInputScanDepth {
						return true
					}
					stack = append(stack, frame{node: val, depth: top.depth + 1})
				}
			}
		case []any:
			for _, item := range typed {
				switch item.(type) {
				case map[string]any, []any:
					if top.depth >= maxRawInputScanDepth {
						return true
					}
					stack = append(stack, frame{node: item, depth: top.depth + 1})
				}
			}
		}
	}
	return false
}

// hasExecEvidence 检测工具调用是否暗含命令执行、终端或非文件变更/未知内容证据
func hasExecEvidence(toolCall map[string]any, subject map[string]any) bool {
	if subject != nil && stringValue(subject["type"]) == "command" {
		return true
	}
	if toolCall == nil {
		return false
	}
	if contentRaw, exists := toolCall["content"]; exists && contentRaw != nil {
		content, ok := contentRaw.([]any)
		if !ok {
			return true
		}
		for _, raw := range content {
			entry, ok := raw.(map[string]any)
			if !ok {
				return true
			}
			entryType, ok := entry["type"].(string)
			if !ok || (entryType != "content" && entryType != "diff") {
				return true
			}
		}
	}
	return rawInputContainsKeys(toolCall["rawInput"], execRawInputKeys)
}

// hasWriteOrExecEvidence 检测工具调用是否暗含写文件、diff 或命令执行/终端证据
func hasWriteOrExecEvidence(toolCall map[string]any, subject map[string]any, pathsUnknown bool) bool {
	if subject != nil && stringValue(subject["type"]) == "command" {
		return true
	}
	if pathsUnknown {
		return true
	}
	if toolCall == nil {
		return false
	}
	if contentRaw, exists := toolCall["content"]; exists && contentRaw != nil {
		content, ok := contentRaw.([]any)
		if !ok {
			return true
		}
		for _, raw := range content {
			entry, ok := raw.(map[string]any)
			if !ok {
				return true
			}
			if stringValue(entry["type"]) != "content" {
				return true
			}
		}
	}
	return rawInputContainsKeys(toolCall["rawInput"], writeOrExecRawInputKeys)
}

type policyEvalOptions struct {
	Subject           map[string]any
	HasProvidedPaths  bool
	ChangedPaths      []string
	PathsUnknown      bool
	CWD               string
	ExtraRoots        []string
	RemoteWorkspace   bool
	HasPriorWriteExec bool
	HasPriorExec      bool
}

// evaluatePermissionPolicy 三档纯客户端策略求值，withinWorkspace 仅在涉及路径时非空
func evaluatePermissionPolicy(policy string, toolCall map[string]any, opts policyEvalOptions) (PermissionDisposition, []string, bool, *bool) {
	normalized := NormalizePermissionPolicy(policy)
	kind := resolveToolKind(toolCall, opts.Subject)

	var effectivePaths []string
	var pathsUnknown bool
	if opts.HasProvidedPaths {
		effectivePaths = opts.ChangedPaths
		pathsUnknown = opts.PathsUnknown
	} else {
		effectivePaths, pathsUnknown = extractChangedPathsRaw(toolCall)
	}

	var withinPtr *bool
	if pathsUnknown || len(effectivePaths) > 0 {
		val := false
		if !opts.RemoteWorkspace {
			val = isWithinWorkspace(effectivePaths, pathsUnknown, opts.CWD, opts.ExtraRoots)
		}
		withinPtr = &val
	}

	if normalized == PermissionPolicyFullAccess {
		return PermissionDispositionAllow, effectivePaths, pathsUnknown, withinPtr
	}

	if _, isRead := readToolKinds[kind]; isRead &&
		!opts.HasPriorWriteExec &&
		!hasWriteOrExecEvidence(toolCall, opts.Subject, pathsUnknown) {
		return PermissionDispositionAllow, effectivePaths, pathsUnknown, withinPtr
	}

	if normalized == PermissionPolicyAutoAcceptEdits {
		_, isMutation := mutationToolKinds[kind]
		if isMutation &&
			withinPtr != nil && *withinPtr &&
			!opts.HasPriorExec &&
			!hasExecEvidence(toolCall, opts.Subject) {
			return PermissionDispositionAllow, effectivePaths, pathsUnknown, withinPtr
		}
		return PermissionDispositionAsk, effectivePaths, pathsUnknown, withinPtr
	}

	return PermissionDispositionAsk, effectivePaths, pathsUnknown, withinPtr
}

// selectPermissionOption 按决策选择 ACP 选项；单次决策不提权，持久决策可安全降级为单次
func selectPermissionOption(options []any, decision string) (map[string]any, string) {
	wanted := []string{decision}
	switch decision {
	case PermissionAllowAlways:
		wanted = append(wanted, PermissionAllowOnce)
	case PermissionRejectAlways:
		wanted = append(wanted, PermissionRejectOnce)
	}
	for _, kind := range wanted {
		for _, raw := range options {
			option, _ := raw.(map[string]any)
			if option == nil || stringValue(option["kind"]) != kind {
				continue
			}
			if optionID, ok := option["optionId"].(string); ok && optionID != "" {
				return selectedPermissionOutcome(optionID), kind
			}
		}
	}
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, ""
}

func selectedPermissionOutcome(optionID string) map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
}

// permissionTitle 权限卡片标题
func permissionTitle(toolCall map[string]any) string {
	for _, key := range []string{"title", "name", "toolName", "kind"} {
		if text := strings.TrimSpace(stringValue(toolCall[key])); text != "" {
			return text
		}
	}
	return "外部工具调用"
}

// permissionDetail 提取命令或路径摘要，最多 500 字符
func permissionDetail(toolCall map[string]any, params map[string]any) string {
	if description := strings.TrimSpace(stringValue(params["description"])); description != "" {
		return truncateRunes(description, 500)
	}
	if raw, ok := toolCall["rawInput"].(map[string]any); ok {
		for _, key := range []string{"command", "cmd", "script", "path", "filePath", "file_path", "url"} {
			if text := strings.TrimSpace(stringValue(raw[key])); text != "" {
				return truncateRunes(text, 500)
			}
		}
		serialized := jsonText(raw)
		if serialized != "{}" {
			return truncateRunes(serialized, 500)
		}
		return ""
	}
	if raw := strings.TrimSpace(stringValue(toolCall["rawInput"])); raw != "" {
		return truncateRunes(raw, 500)
	}
	return ""
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func jsonText(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

// parsePermissionDecision 校验 WebUI 决策值
func parsePermissionDecision(value string) (string, error) {
	switch strings.TrimSpace(value) {
	case PermissionAllowOnce, PermissionAllowAlways, PermissionRejectOnce, PermissionRejectAlways:
		return strings.TrimSpace(value), nil
	default:
		return "", fmt.Errorf("decision 必须是 allow_once/allow_always/reject_once/reject_always")
	}
}
