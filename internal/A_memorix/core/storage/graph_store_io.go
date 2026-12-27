package storage

// A_memorix 图持久化，对齐 Python graph_store.py 的快照目录 + legacy 镜像 + SQLite 边映射布局
// 邻接矩阵使用 scipy 兼容 npz（graph_store_npz.go），图元数据使用 JSON

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// 图持久化文件名与表名，对齐 Python 侧常量
const (
	graphMetadataFile        = "graph_metadata.json"
	graphAdjacencyFile       = "graph_adjacency.npz"
	graphSnapshotPointerFile = "graph_snapshot.json"
	graphSnapshotsDirName    = "graph_snapshots"
	graphEdgeMapTable        = "graph_edge_relation_map"
)

// EdgeMapConn 图边映射表所需的数据库能力，*Conn、*MigrationDB、*sql.DB 均满足
type EdgeMapConn interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// EnsureGraphEdgeMapTable 确保图边关系哈希表存在
func EnsureGraphEdgeMapTable(conn EdgeMapConn) error {
	if conn == nil {
		return fmt.Errorf("图边映射数据库连接为空")
	}
	if _, err := conn.Exec(graphEdgeMapDDL); err != nil {
		return fmt.Errorf("创建图边映射表失败: %w", err)
	}
	if _, err := conn.Exec(graphEdgeMapIndexDDL); err != nil {
		return fmt.Errorf("创建图边映射索引失败: %w", err)
	}
	return nil
}

// Save 保存图到指定目录，dataDir 为空时使用构造时的目录
func (g *GraphStore) Save(dataDir string) error {
	if dataDir == "" {
		dataDir = g.dataDir
	}
	if dataDir == "" {
		return fmt.Errorf("未指定数据目录")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("创建图数据目录失败: %w", err)
	}

	var adjacencyBytes []byte
	if g.adjacency != nil {
		var err error
		adjacencyBytes, err = encodeAdjacencyNPZ(g.adjacency, g.matrixFormat)
		if err != nil {
			return err
		}
	}

	encodedMeta, err := g.encodeMetadataFields()
	if err != nil {
		return fmt.Errorf("序列化图元数据失败: %w", err)
	}

	generation, err := g.prepareSnapshot(dataDir, encodedMeta, adjacencyBytes)
	if err != nil {
		return err
	}

	matrixPath := filepath.Join(dataDir, graphAdjacencyFile)
	if g.adjacency != nil {
		if err := atomicWriteFile(matrixPath, adjacencyBytes); err != nil {
			return err
		}
	} else if err := os.Remove(matrixPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除陈旧图邻接矩阵失败: %w", err)
	}

	saved, err := g.saveEdgeHashMap(dataDir)
	if err != nil {
		return err
	}

	if err := encodedMeta.write(filepath.Join(dataDir, graphMetadataFile), "", false, !saved); err != nil {
		return fmt.Errorf("保存图元数据失败: %w", err)
	}
	if err := activateSnapshot(dataDir, generation); err != nil {
		return err
	}
	g.cleanupOldSnapshots(dataDir, generation)
	zap.L().Debug("图存储已保存", zap.String("data_dir", dataDir))
	return nil
}

// encodedGraphMetadata 预编码图元数据字段，供快照与 legacy 文件共享序列化字节
type encodedGraphMetadata struct {
	edgeHashMap       map[string][]string
	edgeKeys          []string
	matrixFormat      []byte
	nodeAttrs         []byte
	nodeToIdx         []byte
	nodes             []byte
	schemaVersion     []byte
	totalEdgesAdded   []byte
	totalEdgesDeleted []byte
	totalNodesAdded   []byte
	totalNodesDeleted []byte
}

func encodeGraphJSONField(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("  ", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func (g *GraphStore) encodeMetadataFields() (*encodedGraphMetadata, error) {
	var err error
	out := &encodedGraphMetadata{}
	nodes := g.nodes
	if nodes == nil {
		nodes = []string{}
	}
	nodeToIdx := g.nodeToIdx
	if nodeToIdx == nil {
		nodeToIdx = map[string]int{}
	}
	nodeAttrs := g.nodeAttrs
	if nodeAttrs == nil {
		nodeAttrs = map[string]map[string]any{}
	}
	out.edgeHashMap = g.serializeEdgeHashMap()
	out.edgeKeys = make([]string, 0, len(out.edgeHashMap))
	for key := range out.edgeHashMap {
		out.edgeKeys = append(out.edgeKeys, key)
	}
	sort.Strings(out.edgeKeys)
	if out.matrixFormat, err = encodeGraphJSONField(string(g.matrixFormat)); err != nil {
		return nil, err
	}
	if out.nodeAttrs, err = encodeGraphJSONField(nodeAttrs); err != nil {
		return nil, err
	}
	if out.nodeToIdx, err = encodeGraphJSONField(nodeToIdx); err != nil {
		return nil, err
	}
	if out.nodes, err = encodeGraphJSONField(nodes); err != nil {
		return nil, err
	}
	if out.schemaVersion, err = encodeGraphJSONField(graphSchemaVersion); err != nil {
		return nil, err
	}
	if out.totalEdgesAdded, err = encodeGraphJSONField(g.totalEdgesAdded); err != nil {
		return nil, err
	}
	if out.totalEdgesDeleted, err = encodeGraphJSONField(g.totalEdgesDeleted); err != nil {
		return nil, err
	}
	if out.totalNodesAdded, err = encodeGraphJSONField(g.totalNodesAdded); err != nil {
		return nil, err
	}
	if out.totalNodesDeleted, err = encodeGraphJSONField(g.totalNodesDeleted); err != nil {
		return nil, err
	}
	return out, nil
}

// writeEdgeHashes 按既有的键排序和缩进写出边哈希，只保留单个 JSON 字符串的编码缓冲。
func (m *encodedGraphMetadata) writeEdgeHashes(w *bufio.Writer) error {
	if len(m.edgeKeys) == 0 {
		_, err := w.WriteString("{}")
		return err
	}
	var scratch bytes.Buffer
	encoder := json.NewEncoder(&scratch)
	encoder.SetEscapeHTML(false)
	writeString := func(value string) error {
		ascii := true
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' {
				ascii = false
				break
			}
		}
		if ascii {
			w.WriteByte('"')
			w.WriteString(value)
			return w.WriteByte('"')
		}
		scratch.Reset()
		if err := encoder.Encode(value); err != nil {
			return err
		}
		data := scratch.Bytes()
		_, err := w.Write(data[:len(data)-1])
		return err
	}
	w.WriteByte('{')
	for i, key := range m.edgeKeys {
		if i != 0 {
			w.WriteByte(',')
		}
		// 边键由十进制索引和逗号构成，不需要 JSON 转义。
		w.WriteString("\n    \"")
		w.WriteString(key)
		w.WriteString("\": [")
		hashes := m.edgeHashMap[key]
		for j, hash := range hashes {
			if j != 0 {
				w.WriteByte(',')
			}
			w.WriteString("\n      ")
			if err := writeString(hash); err != nil {
				return err
			}
		}
		if len(hashes) != 0 {
			w.WriteString("\n    ")
		}
		w.WriteByte(']')
	}
	_, err := w.WriteString("\n  }")
	return err
}

func (m *encodedGraphMetadata) write(path string, generation string, hasAdjacency bool, includeEdgeHashes bool) error {
	var generationJSON []byte
	if generation != "" {
		var err error
		generationJSON, err = encodeGraphJSONField(generation)
		if err != nil {
			return err
		}
	}
	return atomicWriteGraphFile(path, func(file *os.File) error {
		w := bufio.NewWriterSize(file, 64*1024)
		// bufio.Writer 保留首个写入错误，由 Flush 返回。
		w.WriteString("{\n")
		if includeEdgeHashes {
			w.WriteString("  \"edge_hash_map\": ")
			if err := m.writeEdgeHashes(w); err != nil {
				return err
			}
			w.WriteString(",\n")
		}
		if generation != "" {
			w.WriteString("  \"has_adjacency\": ")
			if hasAdjacency {
				w.WriteString("true,\n")
			} else {
				w.WriteString("false,\n")
			}
		}
		w.WriteString("  \"matrix_format\": ")
		w.Write(m.matrixFormat)
		w.WriteString(",\n  \"node_attrs\": ")
		w.Write(m.nodeAttrs)
		w.WriteString(",\n  \"node_to_idx\": ")
		w.Write(m.nodeToIdx)
		w.WriteString(",\n  \"nodes\": ")
		w.Write(m.nodes)
		w.WriteString(",\n  \"schema_version\": ")
		w.Write(m.schemaVersion)
		if generation != "" {
			w.WriteString(",\n  \"snapshot_generation\": ")
			w.Write(generationJSON)
		}
		w.WriteString(",\n  \"total_edges_added\": ")
		w.Write(m.totalEdgesAdded)
		w.WriteString(",\n  \"total_edges_deleted\": ")
		w.Write(m.totalEdgesDeleted)
		w.WriteString(",\n  \"total_nodes_added\": ")
		w.Write(m.totalNodesAdded)
		w.WriteString(",\n  \"total_nodes_deleted\": ")
		w.Write(m.totalNodesDeleted)
		w.WriteString("\n}\n")
		return w.Flush()
	})
}

// prepareSnapshot 写入不可变快照目录并返回 generation
func (g *GraphStore) prepareSnapshot(dataDir string, encodedMeta *encodedGraphMetadata, adjacencyBytes []byte) (string, error) {
	snapshotsRoot := filepath.Join(dataDir, graphSnapshotsDirName)
	if err := os.MkdirAll(snapshotsRoot, 0o755); err != nil {
		return "", fmt.Errorf("创建图快照目录失败: %w", err)
	}
	generation := "graph-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	snapshotDir := filepath.Join(snapshotsRoot, generation)
	if err := os.MkdirAll(snapshotDir, 0o755); err != nil {
		return "", fmt.Errorf("创建图快照失败: %w", err)
	}

	if g.adjacency != nil {
		if err := atomicWriteFile(filepath.Join(snapshotDir, graphAdjacencyFile), adjacencyBytes); err != nil {
			return "", err
		}
	}
	if err := encodedMeta.write(filepath.Join(snapshotDir, graphMetadataFile), generation, g.adjacency != nil, true); err != nil {
		return "", fmt.Errorf("写入图快照元数据失败: %w", err)
	}
	return generation, nil
}

// activateSnapshot 原子切换快照指针
func activateSnapshot(dataDir string, generation string) error {
	payload := map[string]any{"generation": generation, "schema_version": graphSchemaVersion}
	if err := writeGraphJSONObject(filepath.Join(dataDir, graphSnapshotPointerFile), payload); err != nil {
		return fmt.Errorf("激活图快照失败: %w", err)
	}
	return nil
}

var (
	snapshotTmpDirPattern = regexp.MustCompile(`^\.graph-[0-9a-f]{32}\.tmp$`)
	snapshotGenDirPattern = regexp.MustCompile(`^graph-[0-9a-f]{32}$`)
)

// IsCorruptSnapshotError 判断图加载错误是否属于损坏或缺失的快照文件
func IsCorruptSnapshotError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "zip:") ||
		strings.Contains(msg, "解析 JSON 元数据失败") ||
		strings.Contains(msg, "图快照元数据不存在") ||
		strings.Contains(msg, "图快照邻接矩阵不存在") ||
		strings.Contains(msg, "元数据文件不存在") ||
		strings.Contains(msg, "图快照指针包含非法 generation") ||
		strings.Contains(msg, "unexpected EOF") ||
		strings.Contains(msg, "EOF")
}

// CleanupStaleSnapshotTemps 清理超过过期时间的残留临时快照目录
func (g *GraphStore) CleanupStaleSnapshotTemps() {
	if g.dataDir == "" {
		return
	}
	g.cleanupOldSnapshots(g.dataDir, "")
}

// cleanupOldSnapshots 回收过期临时快照并按 retention 保留当前快照与最新历史快照
func (g *GraphStore) cleanupOldSnapshots(dataDir string, activeGeneration string) {
	snapshotsRoot := filepath.Join(dataDir, graphSnapshotsDirName)
	rootInfo, err := os.Lstat(snapshotsRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			zap.L().Warn("读取图快照目录失败", zap.Error(err))
		}
		return
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return
	}
	resolvedRoot, err := filepath.EvalSymlinks(snapshotsRoot)
	if err != nil {
		zap.L().Warn("解析图快照根目录失败", zap.Error(err))
		return
	}
	entries, err := os.ReadDir(snapshotsRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			zap.L().Warn("读取图快照目录失败", zap.Error(err))
		}
		return
	}
	cutoff := time.Now().Add(-time.Duration(g.SnapshotTmpMaxAgeHours()) * time.Hour)
	type snapshotDir struct {
		name    string
		modTime time.Time
	}
	generations := make([]snapshotDir, 0, len(entries))
	expired := make([]string, 0)
	for _, entry := range entries {
		name := entry.Name()
		fullPath := filepath.Join(snapshotsRoot, name)
		info, err := os.Lstat(fullPath)
		if err != nil {
			zap.L().Warn("无法检查图快照", zap.String("path", fullPath), zap.Error(err))
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		switch {
		case snapshotTmpDirPattern.MatchString(name):
			if info.ModTime().After(cutoff) {
				continue
			}
			children, err := os.ReadDir(fullPath)
			if err != nil {
				zap.L().Warn("无法检查临时图快照内容", zap.String("path", fullPath), zap.Error(err))
				continue
			}
			allExpiredFiles := true
			for _, child := range children {
				cInfo, err := os.Lstat(filepath.Join(fullPath, child.Name()))
				if err != nil || cInfo.Mode()&os.ModeSymlink != 0 || !cInfo.Mode().IsRegular() || cInfo.ModTime().After(cutoff) {
					allExpiredFiles = false
					break
				}
			}
			if allExpiredFiles {
				expired = append(expired, fullPath)
			}
		case activeGeneration != "" && name != activeGeneration && snapshotGenDirPattern.MatchString(name):
			generations = append(generations, snapshotDir{name: name, modTime: info.ModTime()})
		}
	}
	sort.Slice(generations, func(i, j int) bool {
		if !generations[i].modTime.Equal(generations[j].modTime) {
			return generations[i].modTime.After(generations[j].modTime)
		}
		return generations[i].name > generations[j].name
	})
	keepOthers := g.SnapshotRetention() - 1
	if keepOthers < 0 {
		keepOthers = 0
	}
	obsolete := make([]string, 0)
	if keepOthers < len(generations) {
		for _, dir := range generations[keepOthers:] {
			obsolete = append(obsolete, filepath.Join(snapshotsRoot, dir.name))
		}
	}
	targets := append(expired, obsolete...)
	for _, target := range targets {
		info, err := os.Lstat(target)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		resolvedTarget, err := filepath.EvalSymlinks(target)
		if err != nil || filepath.Dir(resolvedTarget) != resolvedRoot {
			continue
		}
		if err := os.RemoveAll(target); err != nil {
			zap.L().Warn("清理图快照失败", zap.String("path", target), zap.Error(err))
		}
	}
}

// Load 从指定目录加载图，dataDir 为空时使用构造时的目录
func (g *GraphStore) Load(dataDir string) error {
	if dataDir == "" {
		dataDir = g.dataDir
	}
	if dataDir == "" {
		return fmt.Errorf("未指定数据目录")
	}
	info, err := os.Stat(dataDir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("数据目录不存在: %s", dataDir)
	}

	metadataPath, matrixPath, snapshotActive, err := resolveSnapshotPaths(dataDir)
	if err != nil {
		return err
	}
	if _, err := os.Stat(metadataPath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("元数据文件不存在: %s", metadataPath)
		}
		return fmt.Errorf("读取图元数据失败: %w", err)
	}
	metadata, err := readGraphJSONObject(metadataPath)
	if err != nil {
		return err
	}

	nodes, err := metadataNodes(metadata)
	if err != nil {
		return err
	}
	origAttrs, err := metadataNodeAttrs(metadata)
	if err != nil {
		return err
	}
	nodeToIdx := make(map[string]int, len(nodes))
	nodeAttrs := make(map[string]map[string]any, len(nodes))
	for idx, name := range nodes {
		canon := g.canonicalize(name)
		if _, exists := nodeToIdx[canon]; !exists {
			nodeToIdx[canon] = idx
		}
		if attrs, ok := origAttrs[name]; ok {
			if _, exists := nodeAttrs[canon]; !exists {
				nodeAttrs[canon] = attrs
			}
		}
	}

	matrixFormatText, err := metadataRequiredString(metadata, "matrix_format")
	if err != nil {
		return err
	}
	totalNodesAdded, err := metadataRequiredInt(metadata, "total_nodes_added")
	if err != nil {
		return err
	}
	totalEdgesAdded, err := metadataRequiredInt(metadata, "total_edges_added")
	if err != nil {
		return err
	}
	totalNodesDeleted, err := metadataRequiredInt(metadata, "total_nodes_deleted")
	if err != nil {
		return err
	}
	totalEdgesDeleted, err := metadataRequiredInt(metadata, "total_edges_deleted")
	if err != nil {
		return err
	}

	edgeMap := edgeHashIndex{}
	edgeOrder := make([]edgeKey, 0)
	if !snapshotActive {
		edgeMap, edgeOrder, err = loadEdgeHashMap(dataDir)
		if err != nil {
			return err
		}
	}
	if edgeMap.len() == 0 {
		if raw, ok := metadata["edge_hash_map"]; ok {
			if metadataMap, ok := raw.(map[string]any); ok {
				keys := make([]string, 0, len(metadataMap))
				singleCount := 0
				for key, raw := range metadataMap {
					keys = append(keys, key)
					if values, isList := raw.([]any); !isList || len(values) == 1 {
						singleCount++
					}
				}
				edgeMap = newEdgeHashIndex(singleCount)
				edgeOrder = make([]edgeKey, 0, len(keys))
				sort.Strings(keys)
				for _, keyText := range keys {
					key, ok, err := parseEdgeMapKey(keyText)
					if err != nil {
						return err
					}
					if !ok {
						continue
					}
					var set edgeHashSet
					switch raw := metadataMap[keyText].(type) {
					case []any:
						for _, hash := range raw {
							set = set.add(edgeHashValueString(hash))
						}
					default:
						set = set.add(edgeHashValueString(raw))
					}
					if _, exists := edgeMap.get(key); !exists {
						edgeOrder = append(edgeOrder, key)
					}
					edgeMap.set(key, set)
				}
			}
		}
	}

	if _, err := os.Stat(matrixPath); err == nil {
		matrix, err := readAdjacencyNPZ(matrixPath)
		if err != nil {
			return err
		}
		g.adjacency = matrix
	} else if os.IsNotExist(err) {
		if snapshotActive && metadataBool(metadata, "has_adjacency") {
			return fmt.Errorf("图快照邻接矩阵不存在: %s", matrixPath)
		}
		g.adjacency = nil
	} else {
		return fmt.Errorf("读取图邻接矩阵失败: %w", err)
	}

	currentN := len(nodes)
	if g.adjacency != nil {
		adjacencyN := g.adjacency.size
		switch {
		case currentN == 0:
			zap.L().Warn("检测到空图元数据但邻接矩阵仍然存在，已重置为空图")
			g.adjacency = nil
			edgeMap = edgeHashIndex{}
			edgeOrder = nil
		case currentN > adjacencyN:
			zap.L().Warn("检测到图存储维度不匹配，正在自动扩展",
				zap.Int("nodes", currentN), zap.Int("matrix", adjacencyN))
			g.adjacency.growTo(currentN)
		case currentN < adjacencyN:
			zap.L().Warn("检测到过期邻接矩阵，正在重置",
				zap.Int("nodes", currentN), zap.Int("matrix", adjacencyN))
			g.adjacency = newSparseMatrix(currentN)
			filtered := newEdgeHashIndex(len(edgeMap.single))
			filteredOrder := make([]edgeKey, 0, len(edgeOrder))
			for _, key := range edgeOrder {
				hashes, ok := edgeMap.get(key)
				if !ok {
					continue
				}
				if int(key.src) < currentN && int(key.dst) < currentN {
					filtered.set(key, hashes)
					filteredOrder = append(filteredOrder, key)
				}
			}
			edgeMap = filtered
			edgeOrder = filteredOrder
		}
	}

	g.nodes = nodes
	g.nodeToIdx = nodeToIdx
	g.nodeAttrs = nodeAttrs
	g.matrixFormat = SparseMatrixFormat(strings.ToLower(matrixFormatText))
	g.totalNodesAdded = totalNodesAdded
	g.totalEdgesAdded = totalEdgesAdded
	g.totalNodesDeleted = totalNodesDeleted
	g.totalEdgesDeleted = totalEdgesDeleted
	edgeMap.releaseEmpty()
	g.edgeHashMap = edgeMap
	g.edgeHashOrder = edgeOrder
	g.rebuildOffMatrixEdgeHashes()
	g.adjacencyT = nil
	g.adjacencyDirty = true
	g.saliencyCache = nil
	g.recordGraphChange(true)
	zap.L().Info("图存储已加载", zap.Int("nodes", len(g.nodes)), zap.Int("edges", g.NumEdges()))
	return nil
}

// resolveSnapshotPaths 解析快照指针，返回元数据路径、邻接矩阵路径与是否启用快照
func resolveSnapshotPaths(dataDir string) (string, string, bool, error) {
	pointerPath := filepath.Join(dataDir, graphSnapshotPointerFile)
	if _, err := os.Stat(pointerPath); err != nil {
		if os.IsNotExist(err) {
			return filepath.Join(dataDir, graphMetadataFile), filepath.Join(dataDir, graphAdjacencyFile), false, nil
		}
		return "", "", false, fmt.Errorf("读取图快照指针失败: %w", err)
	}
	pointer, err := readGraphJSONObject(pointerPath)
	if err != nil {
		return "", "", false, err
	}
	generation := ""
	if raw, ok := pointer["generation"]; ok && raw != nil {
		generation = strings.TrimSpace(fmt.Sprint(raw))
	}
	if generation == "" || filepath.Base(generation) != generation || !strings.HasPrefix(generation, "graph-") {
		return "", "", false, fmt.Errorf("图快照指针包含非法 generation")
	}
	snapshotDir := filepath.Join(dataDir, graphSnapshotsDirName, generation)
	metadataPath := filepath.Join(snapshotDir, graphMetadataFile)
	if _, err := os.Stat(metadataPath); err != nil {
		if os.IsNotExist(err) {
			return "", "", false, fmt.Errorf("图快照元数据不存在: %s", metadataPath)
		}
		return "", "", false, fmt.Errorf("读取图快照元数据失败: %w", err)
	}
	return metadataPath, filepath.Join(snapshotDir, graphAdjacencyFile), true, nil
}

// serializeEdgeHashMap 序列化边关系哈希映射，键为 "src,dst"，值为排序后的哈希列表
func (g *GraphStore) serializeEdgeHashMap() map[string][]string {
	result := make(map[string][]string, g.edgeHashMap.len())
	for _, key := range g.edgeHashOrder {
		hashes, ok := g.edgeHashMap.get(key)
		if !ok {
			continue
		}
		values := make([]string, 0, hashes.len())
		for hash := range hashes.each {
			if strings.TrimSpace(hash) != "" {
				values = append(values, hash)
			}
		}
		sort.Strings(values)
		result[fmt.Sprintf("%d,%d", key.src, key.dst)] = values
	}
	return result
}

// saveEdgeHashMap 将边关系哈希写入 SQLite，数据库不存在时返回 false
func (g *GraphStore) saveEdgeHashMap(dataDir string) (bool, error) {
	dbPath := edgeMapDBPath(dataDir)
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("检查图边映射数据库失败: %w", err)
	}
	conn, err := newConn(dbPath, DefaultTimeout)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	if err := EnsureGraphEdgeMapTable(conn); err != nil {
		return false, err
	}
	const edgeHashInsertBatchSize = 300
	insertPrefix := "INSERT OR IGNORE INTO " + graphEdgeMapTable + " (src_idx, dst_idx, relation_hash) VALUES "
	fullBatchSQL := insertPrefix + strings.TrimSuffix(strings.Repeat("(?, ?, ?),", edgeHashInsertBatchSize), ",")

	err = TransactionOn(conn, false, func(tx *Tx) error {
		if _, err := tx.Exec("DELETE FROM " + graphEdgeMapTable); err != nil {
			return err
		}
		args := make([]any, 0, edgeHashInsertBatchSize*3)
		rowCount := 0
		flush := func() error {
			if rowCount == 0 {
				return nil
			}
			stmt := fullBatchSQL
			if rowCount != edgeHashInsertBatchSize {
				stmt = insertPrefix + strings.TrimSuffix(strings.Repeat("(?, ?, ?),", rowCount), ",")
			}
			if _, err := tx.Exec(stmt, args...); err != nil {
				return err
			}
			args = args[:0]
			rowCount = 0
			return nil
		}
		for _, key := range g.edgeHashOrder {
			hashes, ok := g.edgeHashMap.get(key)
			if !ok {
				continue
			}
			values := make([]string, 0, hashes.len())
			for hash := range hashes.each {
				if strings.TrimSpace(hash) != "" {
					values = append(values, hash)
				}
			}
			sort.Strings(values)
			for _, hash := range values {
				args = append(args, key.src, key.dst, hash)
				rowCount++
				if rowCount == edgeHashInsertBatchSize {
					if err := flush(); err != nil {
						return err
					}
				}
			}
		}
		return flush()
	})
	if err != nil {
		return false, fmt.Errorf("保存图边映射失败: %w", err)
	}
	return true, nil
}

// loadEdgeHashMap 从 SQLite 读取边关系哈希，数据库不存在时返回空映射
func loadEdgeHashMap(dataDir string) (edgeHashIndex, []edgeKey, error) {
	dbPath := edgeMapDBPath(dataDir)
	result := edgeHashIndex{}
	order := make([]edgeKey, 0)
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return result, order, nil
		}
		return edgeHashIndex{}, nil, fmt.Errorf("检查图边映射数据库失败: %w", err)
	}
	conn, err := newConn(dbPath, DefaultTimeout)
	if err != nil {
		return edgeHashIndex{}, nil, err
	}
	defer func() { _ = conn.Close() }()
	if err := EnsureGraphEdgeMapTable(conn); err != nil {
		return edgeHashIndex{}, nil, err
	}
	rows, err := conn.Query("SELECT src_idx, dst_idx, relation_hash FROM " + graphEdgeMapTable)
	if err != nil {
		return edgeHashIndex{}, nil, fmt.Errorf("读取图边映射失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var pendingKey edgeKey
	var pending edgeHashSet
	havePending := false
	for rows.Next() {
		var src int64
		var dst int64
		var relationHash sql.NullString
		if err := rows.Scan(&src, &dst, &relationHash); err != nil {
			return edgeHashIndex{}, nil, fmt.Errorf("读取图边映射失败: %w", err)
		}
		token := strings.TrimSpace(relationHash.String)
		if token == "" {
			continue
		}
		key := edgeKey{src: int32(src), dst: int32(dst)}
		if !havePending || key != pendingKey {
			if havePending {
				result.set(pendingKey, pending)
			}
			var exists bool
			pending, exists = result.get(key)
			if !exists {
				order = append(order, key)
			}
			pendingKey, havePending = key, true
		}
		pending = pending.add(token)
	}
	if err := rows.Err(); err != nil {
		return edgeHashIndex{}, nil, fmt.Errorf("读取图边映射失败: %w", err)
	}
	if havePending {
		result.set(pendingKey, pending)
	}
	return result, order, nil
}

// edgeMapDBPath 返回图边映射数据库路径：<data_dir 的父目录>/metadata/metadata.db
func edgeMapDBPath(dataDir string) string {
	parent := filepath.Dir(filepath.Clean(dataDir))
	return filepath.Join(parent, "metadata", "metadata.db")
}

// readJSONObject 读取 JSON 对象，非对象时显式报错
func readGraphJSONObject(path string) (map[string]any, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("读取 JSON 元数据失败: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析 JSON 元数据失败: %w", err)
	}
	metadata, ok := payload.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("JSON 元数据必须是对象: %s", path)
	}
	normalizeOwnedGraphJSON(metadata)
	return metadata, nil
}

// normalizeOwnedGraphJSON 直接转换解码器独占的标量，不复制对象和数组。
func normalizeOwnedGraphJSON(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			switch n := item.(type) {
			case json.Number:
				v[key] = normalizeJSONNumbers(n)
			case map[string]any, []any:
				normalizeOwnedGraphJSON(item)
			}
		}
	case []any:
		for i, item := range v {
			switch n := item.(type) {
			case json.Number:
				v[i] = normalizeJSONNumbers(n)
			case map[string]any, []any:
				normalizeOwnedGraphJSON(item)
			}
		}
	}
}

// writeJSONObject 原子写入 JSON 对象，格式对齐 Python 的 indent=2、sort_keys=True
func writeGraphJSONObject(path string, payload map[string]any) error {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(payload); err != nil {
		return fmt.Errorf("序列化 JSON 元数据失败: %w", err)
	}
	return atomicWriteFile(path, buffer.Bytes())
}

// atomicWriteFile 写临时文件后重命名，模拟 Python atomic_write
func atomicWriteFile(path string, data []byte) error {
	return atomicWriteGraphFile(path, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	})
}

func atomicWriteGraphFile(path string, write func(*os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	tempPath := path + ".tmp"
	file, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	writeErr := write(file)
	closeErr := file.Close()
	if writeErr != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("写入临时文件失败: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("关闭临时文件失败: %w", closeErr)
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("原子写入失败: %w", err)
	}
	return nil
}

// metadataNodes 读取节点列表，要求为字符串数组
func metadataNodes(metadata map[string]any) ([]string, error) {
	raw, ok := metadata["nodes"]
	if !ok {
		return nil, fmt.Errorf("图元数据缺少 nodes 字段")
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("图元数据 nodes 字段必须为数组")
	}
	nodes := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("图元数据节点名必须为字符串: %v", value)
		}
		nodes = append(nodes, text)
	}
	return nodes, nil
}

// metadataNodeAttrs 读取节点属性，要求值为 JSON 对象
func metadataNodeAttrs(metadata map[string]any) (map[string]map[string]any, error) {
	result := map[string]map[string]any{}
	raw, ok := metadata["node_attrs"]
	if !ok || raw == nil {
		return result, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("图元数据 node_attrs 字段必须为对象")
	}
	for key, value := range values {
		attrs, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("图元数据节点属性必须为对象: %s", key)
		}
		result[key] = attrs
	}
	return result, nil
}

// metadataRequiredString 读取必填字符串字段
func metadataRequiredString(metadata map[string]any, key string) (string, error) {
	raw, ok := metadata[key]
	if !ok {
		return "", fmt.Errorf("图元数据缺少 %s 字段", key)
	}
	text, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("图元数据 %s 字段必须为字符串", key)
	}
	return text, nil
}

// metadataRequiredInt 读取必填整数字段
func metadataRequiredInt(metadata map[string]any, key string) (int64, error) {
	raw, ok := metadata[key]
	if !ok {
		return 0, fmt.Errorf("图元数据缺少 %s 字段", key)
	}
	switch value := raw.(type) {
	case int64:
		return value, nil
	case float64:
		return int64(value), nil
	default:
		return 0, fmt.Errorf("图元数据 %s 字段必须为整数", key)
	}
}

// metadataBool 读取布尔字段，缺失或类型不符时返回 false
func metadataBool(metadata map[string]any, key string) bool {
	value, ok := metadata[key].(bool)
	return ok && value
}

// parseEdgeMapKey 解析 "src,dst" 形式的边映射键
func parseEdgeMapKey(text string) (edgeKey, bool, error) {
	from, to, ok := strings.Cut(strings.Trim(text, "()"), ",")
	if !ok {
		return edgeKey{}, false, nil
	}
	src, err := strconv.Atoi(strings.TrimSpace(from))
	if err != nil {
		return edgeKey{}, false, fmt.Errorf("解析图边映射键失败: %s", text)
	}
	dst, err := strconv.Atoi(strings.TrimSpace(to))
	if err != nil {
		return edgeKey{}, false, fmt.Errorf("解析图边映射键失败: %s", text)
	}
	return edgeKey{src: int32(src), dst: int32(dst)}, true, nil
}

// edgeHashMapValues 将 JSON 值转换为哈希列表，非数组视为单值
func edgeHashMapValues(value any) []string {
	values, ok := value.([]any)
	if !ok {
		return []string{edgeHashValueString(value)}
	}
	result := make([]string, 0, len(values))
	for _, item := range values {
		result = append(result, edgeHashValueString(item))
	}
	return result
}

// edgeHashValueString 尽力模拟 Python str() 的文本形式
func edgeHashValueString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return "None"
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return formatPythonFloat(typed)
	default:
		return fmt.Sprint(typed)
	}
}
