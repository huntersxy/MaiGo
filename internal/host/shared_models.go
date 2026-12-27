package host

// 共享供应商与模型目录的管理；宿主永不加载某个 Bot 的全局配置。
// 对齐 src/host/shared_models.py。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	maibotcfg "MaiGo/internal/config/maibot"
)

// ErrCatalogRevisionConflict 表示提交的版本已被另一个实例更新
var ErrCatalogRevisionConflict = errors.New("公共模型配置已改变，请重新加载后保存")

// SaveEffectiveConfig 模型定义与当前 Bot 设置按归属保存，删除引起的跨实例引用清理一并提交
func SaveEffectiveConfig(catalogPath, localPath string, submitted map[string]any, revision string) (string, error) {
	savedRevision, _, _, err := SaveEffectiveConfigWithWarnings(catalogPath, localPath, submitted, revision, "", nil)
	return savedRevision, err
}

// SaveEffectiveConfigWithWarnings 在同一事务内保存变更的小节，迁移所有 Bot 的模型引用并返回告警
func SaveEffectiveConfigWithWarnings(
	catalogPath, localPath string,
	submitted map[string]any,
	expectedCatalog, expectedTasks string,
	renames map[string]string,
) (string, string, []string, error) {
	hostDir := filepath.Dir(catalogPath)
	modelLock, err := LockFilePath(filepath.Join(hostDir, "model-config.lock"))
	if err != nil {
		return "", "", nil, ErrInstanceBusy
	}
	defer modelLock.Release()
	RecoverConfigTransaction(hostDir)
	content, err := maibotcfg.ReadCatalogBytes(catalogPath)
	if err != nil {
		return "", "", nil, err
	}
	currentRevision := maibotcfg.CatalogRevisionBytes(content)
	if strings.TrimSpace(expectedCatalog) != "" && expectedCatalog != currentRevision {
		return "", "", nil, ErrCatalogRevisionConflict
	}
	previous, err := maibotcfg.ParseCatalog(content)
	if err != nil {
		return "", "", nil, err
	}
	catalog := previous
	if hasCatalogSection(submitted) {
		mergedSubmitted := cloneAnyMap(previous)
		for key, value := range submitted {
			mergedSubmitted[key] = value
		}
		catalog = maibotcfg.ExtractCatalog(mergedSubmitted)
		previousProviders := sectionNames(previous, "api_providers")
		nextProviders := sectionNames(catalog, "api_providers")
		removedProviders := difference(previousProviders, nextProviders)
		catalog["models"] = filterModelsByProvider(catalog["models"], removedProviders)
		if err := maibotcfg.ValidateCatalogDoc(catalog); err != nil {
			return "", "", nil, err
		}
	}
	changes, err := maibotcfg.ModelReferenceChanges(previous, catalog, renames)
	if err != nil {
		return "", "", nil, err
	}
	files, savedTasks, warnings, err := prepareBotConfigsWithChanges(hostDir, previous, catalog, localPath, submitted, changes, expectedTasks)
	if err != nil {
		return "", "", nil, err
	}
	if !documentsEqual(catalog, previous) {
		encoded, err := encodeTOMLDocument(catalog)
		if err != nil {
			return "", "", nil, err
		}
		files[catalogPath] = encoded
		currentRevision = maibotcfg.CatalogRevisionBytes([]byte(encoded))
	}
	if len(files) > 0 {
		if err := CommitConfigFiles(hostDir, files); err != nil {
			return "", "", nil, err
		}
	}
	return currentRevision, savedTasks, warnings, nil
}

func hasCatalogSection(submitted map[string]any) bool {
	for _, section := range maibotcfg.CatalogSections {
		if _, ok := submitted[section]; ok {
			return true
		}
	}
	_, ok := submitted["web"]
	return ok
}

func prepareBotConfigsWithChanges(
	hostDir string,
	previous, catalog map[string]any,
	selectedPath string,
	submitted map[string]any,
	changes map[string]*string,
	expectedTasks string,
) (map[string]string, string, []string, error) {
	selectedOriginal, err := os.ReadFile(selectedPath)
	if err != nil {
		return nil, "", nil, err
	}
	var previousSelected map[string]any
	if err := toml.Unmarshal(selectedOriginal, &previousSelected); err != nil {
		return nil, "", nil, fmt.Errorf("%s: %w", selectedPath, err)
	}
	if strings.TrimSpace(expectedTasks) != "" && expectedTasks != maibotcfg.TaskRevision(previousSelected) {
		return nil, "", nil, fmt.Errorf("%w: 当前 Bot 的模型分工已改变，请重新加载后保存", ErrCatalogRevisionConflict)
	}
	var selected map[string]any
	if err := toml.Unmarshal(selectedOriginal, &selected); err != nil {
		return nil, "", nil, fmt.Errorf("%s: %w", selectedPath, err)
	}
	for _, section := range maibotcfg.CatalogSections {
		delete(selected, section)
	}
	if web, ok := selected["web"].(map[string]any); ok {
		delete(web, "services")
	}
	for key, value := range maibotcfg.ExtractBotModelSettings(submitted) {
		if key == "model_task_config" {
			if existingTasks, ok := selected[key].(map[string]any); ok {
				if submittedTasks, ok := value.(map[string]any); ok {
					for task, settings := range submittedTasks {
						if existingTask, ok := existingTasks[task].(map[string]any); ok {
							if submittedTask, ok := settings.(map[string]any); ok {
								for sk, sv := range submittedTask {
									existingTask[sk] = sv
								}
								continue
							}
						}
						existingTasks[task] = settings
					}
					continue
				}
			}
		}
		selected[key] = value
	}
	maibotcfg.UpdateTaskReferences(selected, changes)
	files := map[string]string{}
	selectedEncoded, err := encodeTOMLDocument(selected)
	if err != nil {
		return nil, "", nil, err
	}
	if !documentsEqual(selected, previousSelected) {
		files[selectedPath] = selectedEncoded
	}
	catalogChanged := !documentsEqual(catalog, previous)
	registry := NewRegistry(filepath.Dir(hostDir))
	bots, err := registry.ListBots()
	if err != nil {
		return nil, "", nil, err
	}
	for _, bot := range bots {
		if bot.Initialization != "initialized" {
			continue
		}
		localPath := filepath.Join(bot.Directory, "config", "model_config.toml")
		isSelected := sameFilePath(localPath, selectedPath)
		if !isSelected && !catalogChanged {
			continue
		}
		if blocker := pendingImportError(bot); blocker != "" {
			return nil, "", nil, errors.New(blocker)
		}
		var (
			local   map[string]any
			current map[string]any
		)
		if isSelected {
			current, local = selected, previousSelected
		} else {
			original, err := os.ReadFile(localPath)
			if err != nil {
				return nil, "", nil, err
			}
			if err := toml.Unmarshal(original, &local); err != nil {
				return nil, "", nil, fmt.Errorf("%s: %w", localPath, err)
			}
			if err := toml.Unmarshal(original, &current); err != nil {
				return nil, "", nil, fmt.Errorf("%s: %w", localPath, err)
			}
			maibotcfg.UpdateTaskReferences(current, changes)
		}
		newErrors := differenceKeys(
			maibotcfg.MissingModelReferences(maibotcfg.MergeCatalogWith(current, catalog)),
			maibotcfg.MissingModelReferences(maibotcfg.MergeCatalogWith(local, previous)),
		)
		if len(newErrors) > 0 {
			keys := make([]string, 0, len(newErrors))
			for key := range newErrors {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			return nil, "", nil, fmt.Errorf("%s: %s", bot.Name, strings.Join(keys, "；"))
		}
		if !isSelected && !documentsEqual(current, local) {
			encoded, err := encodeTOMLDocument(current)
			if err != nil {
				return nil, "", nil, err
			}
			files[localPath] = encoded
		}
	}
	var warnings []string
	mergedEncoded, err := encodeTOMLDocument(maibotcfg.MergeCatalogWith(selected, catalog))
	if err == nil {
		var parsed maibotcfg.ModelConfigFile
		if err := toml.Unmarshal([]byte(mergedEncoded), &parsed); err == nil {
			warnings = maibotcfg.ModelConfigWarnings(parsed)
		}
	}
	return files, maibotcfg.TaskRevision(selected), warnings, nil
}

func readCatalogDocument(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{"api_providers": []any{}, "models": []any{}}, nil
		}
		return nil, err
	}
	var document map[string]any
	if err := toml.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	return document, nil
}

func readTOMLMap(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var document map[string]any
	if err := toml.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	return document, nil
}

func encodeTOMLDocument(document map[string]any) (string, error) {
	encoded, err := toml.Marshal(document)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func sectionNames(document map[string]any, section string) map[string]struct{} {
	names := map[string]struct{}{}
	items, _ := document[section].([]any)
	for _, raw := range items {
		if item, ok := raw.(map[string]any); ok {
			name := strings.TrimSpace(hostString(item["name"]))
			if name != "" {
				names[name] = struct{}{}
			}
		}
	}
	return names
}

func filterModelsByProvider(raw any, removedProviders map[string]struct{}) []any {
	items, _ := raw.([]any)
	if len(removedProviders) == 0 {
		return items
	}
	kept := make([]any, 0, len(items))
	for _, entry := range items {
		item, ok := entry.(map[string]any)
		if !ok {
			kept = append(kept, entry)
			continue
		}
		provider := strings.TrimSpace(hostString(item["api_provider"]))
		if _, removed := removedProviders[provider]; removed {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

func difference(left, right map[string]struct{}) map[string]struct{} {
	result := map[string]struct{}{}
	for key := range left {
		if _, exists := right[key]; !exists {
			result[key] = struct{}{}
		}
	}
	return result
}

func differenceKeys(left, right map[string]struct{}) map[string]struct{} {
	return difference(left, right)
}

func documentsEqual(left, right map[string]any) bool {
	leftEncoded, leftErr := encodeTOMLDocument(left)
	rightEncoded, rightErr := encodeTOMLDocument(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return leftEncoded == rightEncoded
}

func sameFilePath(left, right string) bool {
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	if leftErr != nil || rightErr != nil {
		return left == right
	}
	return strings.EqualFold(filepath.Clean(leftAbs), filepath.Clean(rightAbs))
}

func hostString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}
