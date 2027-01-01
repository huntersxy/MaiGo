package llm

import "path/filepath"

func SerializeContextItemsForArchive(items []ContextItem, archiveDir string) []any {
	assets := &snapshotAssetCollector{dir: filepath.Join(archiveDir, "assets")}
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, snapshotContextItem(item, assets, ""))
	}
	return out
}

func ProviderReplayDetails(cfg ModelConfig) map[string]any {
	return snapshotAPIProviderDetails(cfg)
}

func ModelReplayDetails(cfg ModelConfig) map[string]any {
	return snapshotModelInfo(requestSnapshotSpec{Config: cfg, Model: cfg.Model})
}
