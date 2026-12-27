package webuiapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/pelletier/go-toml/v2"

	maibotcfg "MaiGo/internal/config/maibot"
	"MaiGo/internal/host"
	webuiutils "MaiGo/internal/webui/utils"
)

var hotReloadSections = map[string]string{
	"desktop_pet": "桌宠配置已保存，但运行时热重载失败，请检查日志",
	"emoji":       "表情包设置已保存，但运行时重载失败，请检查日志",
}

func sectionRevisions(doc map[string]any) map[string]string {
	out := make(map[string]string, len(doc))
	for name, data := range doc {
		out[name] = webuiutils.ConfigRevision(data)
	}
	return out
}

func localCatalogRevision(local map[string]any) string {
	subset := map[string]any{"web": local["web"]}
	for _, section := range maibotcfg.CatalogSections {
		subset[section] = local[section]
	}
	return webuiutils.ConfigRevision(subset)
}

func collectSchemaReplacePaths(schema map[string]any, prefix []string) [][]string {
	nestedMap, _ := schema["nested"].(map[string]any)
	fields, _ := schema["fields"].([]any)
	var paths [][]string
	for _, rawField := range fields {
		field, ok := rawField.(map[string]any)
		if !ok {
			continue
		}
		name, _ := field["name"].(string)
		if name == "" {
			continue
		}
		fieldType, _ := field["type"].(string)
		nextPrefix := append(append([]string{}, prefix...), name)
		if sub, hasNested := nestedMap[name].(map[string]any); hasNested {
			if fieldType == "object" {
				paths = append(paths, collectSchemaReplacePaths(sub, nextPrefix)...)
			}
		} else if fieldType == "object" {
			paths = append(paths, nextPrefix)
		}
	}
	return paths
}

func dynamicMappingPaths(kind string) [][]string {
	payload, err := loadConfigSchema()
	if err != nil {
		return nil
	}
	switch kind {
	case "bot":
		return collectSchemaReplacePaths(payload.Bot, nil)
	case "model":
		return collectSchemaReplacePaths(payload.Model, nil)
	default:
		return nil
	}
}

func applyReplacePaths(target, patch map[string]any, replacePaths [][]string) {
	isReplace := make(map[string]bool, len(replacePaths))
	for _, p := range replacePaths {
		isReplace[strings.Join(p, "\x00")] = true
	}
	mergeWithReplace(target, patch, nil, isReplace)
}

func mergeWithReplace(target, patch map[string]any, prefix []string, isReplace map[string]bool) {
	for key, val := range patch {
		pathKey := strings.Join(append(append([]string{}, prefix...), key), "\x00")
		if patchMap, isMap := val.(map[string]any); isMap {
			if isReplace[pathKey] {
				target[key] = patchMap
				continue
			}
			if existing, ok := target[key].(map[string]any); ok {
				mergeWithReplace(existing, patchMap, append(append([]string{}, prefix...), key), isReplace)
				continue
			}
		}
		target[key] = val
	}
}

func stringSetDiff(left, right map[string]struct{}) []string {
	var out []string
	for k := range left {
		if _, exists := right[k]; !exists {
			out = append(out, k)
		}
	}
	return out
}

// handleConfigBotGet 对应 GET /api/webui/config/bot
func (d Deps) handleConfigBotGet(w http.ResponseWriter, r *http.Request) {
	path, ok := d.botConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	doc, err := readTOMLDocument(path)
	if err != nil {
		writeConfigReadError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"config":    doc,
		"revisions": sectionRevisions(doc),
	})
}

// handleConfigModelGet 对应 GET /api/webui/config/model
func (d Deps) handleConfigModelGet(w http.ResponseWriter, r *http.Request) {
	path, ok := d.modelConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	local, err := readTOMLDocument(path)
	if err != nil {
		writeConfigReadError(w, err)
		return
	}
	effective := local
	revision := localCatalogRevision(local)
	if catalogPath := maibotcfg.SharedCatalogPath(); catalogPath != "" {
		content, readErr := maibotcfg.ReadCatalogBytes(catalogPath)
		if readErr == nil {
			if catalogDoc, parseErr := maibotcfg.ParseCatalog(content); parseErr == nil {
				effective = maibotcfg.MergeCatalogWith(local, catalogDoc)
			}
			revision = maibotcfg.CatalogRevisionBytes(content)
		} else if merged, mergeErr := maibotcfg.MergeSharedCatalogDoc(local); mergeErr == nil {
			effective = merged
			revision = maibotcfg.CatalogRevision(catalogPath)
		}
	}
	for _, section := range maibotcfg.CatalogSections {
		if _, exists := effective[section]; !exists || effective[section] == nil {
			effective[section] = []any{}
		}
	}
	effective["_shared_catalog"] = map[string]any{"revision": revision}
	effective["_task_revision"] = maibotcfg.TaskRevision(local)
	applyModelTaskListDefaults(effective)
	effective["_warnings"] = modelConfigWarnings(effective)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "config": effective})
}

func applyModelTaskListDefaults(doc map[string]any) {
	tasks, _ := doc["model_task_config"].(map[string]any)
	for _, name := range [...]string{
		"web_search", "replyer", "planner", "memory", "utils", "learner", "fast_model", "vlm", "voice", "tts", "embedding", "image_embedding",
	} {
		task, _ := tasks[name].(map[string]any)
		if task != nil {
			if _, exists := task["model_list"]; !exists {
				task["model_list"] = []string{}
			}
		}
	}
}

// handleConfigBotUpdate 对应 POST /api/webui/config/bot
func (d Deps) handleConfigBotUpdate(w http.ResponseWriter, r *http.Request) {
	path, ok := d.botConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	body, err := decodeConfigBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	var expectedRevisions map[string]any
	if rawRevs, exists := body["_section_revisions"]; exists {
		delete(body, "_section_revisions")
		if rawRevs != nil {
			mapped, ok := rawRevs.(map[string]any)
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "_section_revisions 必须是对象"})
				return
			}
			expectedRevisions = mapped
		}
	}
	if maibotcfg.SharedSettingsPath() != "" {
		maibotcfg.StripSharedSettingsDoc(body)
	}
	doc, readErr := readTOMLDocument(path)
	if readErr != nil {
		writeConfigReadError(w, readErr)
		return
	}
	if expectedRevisions != nil {
		currentRevs := sectionRevisions(doc)
		expectedStr := make(map[string]string, len(expectedRevisions))
		for k, v := range expectedRevisions {
			expectedStr[k] = stringValue(v)
		}
		if !reflect.DeepEqual(expectedStr, currentRevs) {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "配置已改变，请刷新后再保存"})
			return
		}
	}
	applyReplacePaths(doc, body, dynamicMappingPaths("bot"))
	if err := validateBotConfigMap(doc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置数据验证失败: " + err.Error()})
		return
	}
	if err := writeTOMLDocument(path, doc); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "保存配置文件失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"message":   "配置已保存",
		"revisions": sectionRevisions(doc),
	})
}

// handleConfigModelUpdate 对应 POST /api/webui/config/model
func (d Deps) handleConfigModelUpdate(w http.ResponseWriter, r *http.Request) {
	path, ok := d.modelConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	body, err := decodeConfigBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	shared, _ := body["_shared_catalog"].(map[string]any)
	delete(body, "_shared_catalog")
	rawExpectedTasks, hasExpectedTasks := body["_task_revision"]
	expectedTasks := ""
	if hasExpectedTasks && rawExpectedTasks != nil {
		expectedTasks = strings.TrimSpace(stringValue(rawExpectedTasks))
	}
	delete(body, "_task_revision")
	rawRenames, hasRenames := body["_model_renames"]
	renames := map[string]string{}
	if hasRenames && rawRenames != nil {
		renameMap, ok := rawRenames.(map[string]any)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "模型改名需要指定旧名称和新名称"})
			return
		}
		for oldName, newName := range renameMap {
			if text, ok := newName.(string); ok {
				renames[oldName] = text
			} else {
				writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "模型改名需要指定旧名称和新名称"})
				return
			}
		}
	}
	delete(body, "_model_renames")
	delete(body, "_warnings")

	if _, hasTaskConfig := body["model_task_config"]; hasTaskConfig && expectedTasks == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "缺少模型分工版本，请重新加载后保存"})
		return
	}
	revision := strings.TrimSpace(r.URL.Query().Get("catalog_revision"))
	taskOnly := len(body) == 1
	if taskOnly {
		_, taskOnly = body["model_task_config"]
	}
	if taskOnly {
		revision = ""
	} else {
		if revision == "" && shared != nil {
			revision = strings.TrimSpace(stringValue(shared["revision"]))
		}
		if revision == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "缺少模型目录版本，请重新加载后保存"})
			return
		}
	}
	if err := validateModelConfigMap(body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置数据验证失败: " + err.Error()})
		return
	}
	if catalogPath := maibotcfg.SharedCatalogPath(); catalogPath != "" {
		nextRevision, savedTasks, warnings, err := host.SaveEffectiveConfigWithWarnings(
			catalogPath, path, body, revision, expectedTasks, renames,
		)
		if err != nil {
			if errors.Is(err, host.ErrCatalogRevisionConflict) {
				writeJSON(w, http.StatusConflict, map[string]any{"detail": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置数据验证失败: " + err.Error()})
			return
		}
		if !d.reloadModelConfigOrFail(w) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success":          true,
			"message":          "配置已保存",
			"catalog_revision": nextRevision,
			"task_revision":    savedTasks,
			"warnings":         warnings,
		})
		return
	}
	previous, readErr := readTOMLDocument(path)
	if readErr != nil {
		writeConfigReadError(w, readErr)
		return
	}
	if revision != "" && revision != localCatalogRevision(previous) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "模型配置已改变，请重新加载后再保存"})
		return
	}
	if expectedTasks != "" && expectedTasks != maibotcfg.TaskRevision(previous) {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "当前 Bot 的模型分工已改变，请重新加载后保存"})
		return
	}
	previousCopy, _ := readTOMLDocument(path)
	applyReplacePaths(previous, body, dynamicMappingPaths("model"))
	if changes, changeErr := maibotcfg.ModelReferenceChanges(previousCopy, previous, renames); changeErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": changeErr.Error()})
		return
	} else {
		maibotcfg.UpdateTaskReferences(previous, changes)
	}
	if newErrs := stringSetDiff(maibotcfg.MissingModelReferences(previous), maibotcfg.MissingModelReferences(previousCopy)); len(newErrs) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": strings.Join(newErrs, "；")})
		return
	}
	if err := writeTOMLDocument(path, previous); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "保存配置文件失败: " + err.Error()})
		return
	}
	if !d.reloadModelConfigOrFail(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":          true,
		"message":          "配置已保存",
		"catalog_revision": localCatalogRevision(previous),
		"task_revision":    maibotcfg.TaskRevision(previous),
		"warnings":         modelConfigWarnings(previous),
	})
}

// handleConfigBotRawGet 对应 GET /api/webui/config/bot/raw 与 GET /api/config/raw
func (d Deps) handleConfigBotRawGet(w http.ResponseWriter, r *http.Request) {
	path, ok := d.botConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		writeConfigReadError(w, err)
		return
	}
	content := string(raw)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"content":  content,
		"revision": webuiutils.ConfigRevision(content),
	})
}

type rawConfigBody struct {
	RawContent *string `json:"raw_content"`
	Content    *string `json:"content"`
}

// handleConfigBotRawUpdate 对应 POST /api/webui/config/bot/raw 与 POST /api/config/raw
func (d Deps) handleConfigBotRawUpdate(w http.ResponseWriter, r *http.Request) {
	path, ok := d.botConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "读取请求体失败: " + err.Error()})
		return
	}
	var body rawConfigBody
	text := string(raw)
	if err := jsonUnmarshalStrict(raw, &body); err == nil {
		if body.RawContent != nil {
			text = *body.RawContent
		} else if body.Content != nil {
			text = *body.Content
		}
	}
	if strings.TrimSpace(text) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置内容不能为空"})
		return
	}
	var doc map[string]any
	if err := toml.Unmarshal([]byte(text), &doc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "TOML 格式错误: " + err.Error()})
		return
	}
	if inner, ok := doc["inner"].(map[string]any); !ok || strings.TrimSpace(fmt.Sprint(inner["version"])) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置缺少 [inner] version，拒绝保存"})
		return
	}
	if err := validateBotConfigMap(doc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置数据验证失败: " + err.Error()})
		return
	}
	if maibotcfg.SharedSettingsPath() != "" {
		maibotcfg.StripSharedSettingsDoc(doc)
		if encoded, err := toml.Marshal(doc); err == nil {
			text = string(encoded)
		}
	}
	if expectedRev, present := r.URL.Query()["revision"]; present && len(expectedRev) > 0 {
		currentRaw, readErr := os.ReadFile(filepath.Clean(path))
		if readErr != nil {
			writeConfigReadError(w, readErr)
			return
		}
		if expectedRev[0] != webuiutils.ConfigRevision(string(currentRaw)) {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "配置文件已改变，请刷新后再保存"})
			return
		}
	}
	if err := writeFileAtomic(path, []byte(text), 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "保存配置文件失败: " + err.Error()})
		return
	}
	if !d.reloadBotConfigOrFail(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"message":  "配置已保存",
		"revision": webuiutils.ConfigRevision(text),
	})
}

// handleConfigBotSectionUpdate 对应 POST /api/webui/config/bot/section/{section_name}
func (d Deps) handleConfigBotSectionUpdate(w http.ResponseWriter, r *http.Request) {
	path, ok := d.botConfigPath()
	if !ok {
		writeInstanceDirMissing(w, r.URL.Path)
		return
	}
	section := strings.TrimSpace(chiURLParam(r, "section_name"))
	doc, err := readTOMLDocument(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "配置文件不存在"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "更新配置节失败: " + err.Error()})
		return
	}
	if _, exists := doc[section]; !exists {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "配置节 '" + section + "' 不存在"})
		return
	}
	if expectedRev, present := r.URL.Query()["revision"]; present && len(expectedRev) > 0 {
		if expectedRev[0] != webuiutils.ConfigRevision(doc[section]) {
			writeJSON(w, http.StatusConflict, map[string]any{"detail": "配置节 '" + section + "' 已改变，请刷新后再保存"})
			return
		}
	}
	patch, err := decodeAnyBody(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	applyReplacePaths(doc, map[string]any{section: patch}, dynamicMappingPaths("bot"))
	if err := validateBotConfigMap(doc); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "配置数据验证失败: " + err.Error()})
		return
	}
	if maibotcfg.SharedSettingsPath() != "" {
		maibotcfg.StripSharedSettingsDoc(doc)
	}
	if err := writeTOMLDocument(path, doc); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "更新配置节失败: " + err.Error()})
		return
	}
	if detail, shouldReload := hotReloadSections[section]; shouldReload && d.ReloadBotConfig != nil {
		if err := d.ReloadBotConfig(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": detail})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"message":  "配置节 '" + section + "' 已保存",
		"revision": webuiutils.ConfigRevision(doc[section]),
	})
}
