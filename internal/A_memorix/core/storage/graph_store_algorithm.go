package storage

// A_memorix 图算法，对齐 Python graph_store.py 的 PageRank、衰减与关系哈希维护

import (
	"context"
	"fmt"
	"math"
	"sort"

	"go.uber.org/zap"
)

// degreeGroupedPageRankMinNodes 避免分组开销落在小图；上限由 uint16 节点编号决定。
const degreeGroupedPageRankMinNodes = 32768

// prDegreeGroup 保存同入度行的起止位置与连续边数组的起点。
type prDegreeGroup struct {
	degree, firstRow, endRow, firstEdge int32
}

type prCSRTransition struct {
	n         int
	indptr    []int32
	srcIdx    []int32
	srcShort  []uint16
	groupRows []uint16
	groups    []prDegreeGroup
	weights   []float32
}

func (g *GraphStore) ensurePageRankTransition(ctx context.Context) (*prCSRTransition, error) {
	n := len(g.nodes)
	if g.prTransition != nil && g.prTransitionRev == g.graphRevision && !g.adjacencyDirty && g.prTransition.n == n {
		return g.prTransition, nil
	}
	adjacency := g.adjacency
	outDegreesInv := make([]float32, n)
	for idx := 0; idx < n; idx++ {
		if idx&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if idx < adjacency.size {
			if degree := adjacency.sumRow(idx); degree != 0 {
				outDegreesInv[idx] = 1.0 / degree
			}
		}
	}
	counts := make([]int32, n)
	totalNNZ := 0
	for source := 0; source < adjacency.size; source++ {
		if source&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, entry := range adjacency.rows[source] {
			if int(entry.col) >= n {
				continue
			}
			counts[entry.col]++
			totalNNZ++
		}
	}
	var tr prCSRTransition
	tr.n = n
	tr.weights = make([]float32, totalNNZ)
	cursor := make([]int32, n)
	if n >= degreeGroupedPageRankMinNodes && n <= 1<<16 && totalNNZ >= 2*n {
		degreeCount := make(map[int32]int32)
		for _, degree := range counts {
			degreeCount[degree]++
		}
		// 行排列与分组元数据必须比普通 CSR 的行偏移表更小。
		if len(degreeCount)*16+n*2 < (n+1)*4 {
			degrees := make([]int32, 0, len(degreeCount))
			for degree := range degreeCount {
				degrees = append(degrees, degree)
			}
			sort.Slice(degrees, func(i, j int) bool { return degrees[i] < degrees[j] })
			tr.groups = make([]prDegreeGroup, len(degrees))
			tr.groupRows = make([]uint16, n)
			tr.srcShort = make([]uint16, totalNNZ)
			var row, edge int32
			for i, degree := range degrees {
				number := degreeCount[degree]
				tr.groups[i] = prDegreeGroup{degree, row, row + number, edge}
				degreeCount[degree] = int32(i)
				row += number
				edge += number * degree
			}
			next := make([]int32, len(degrees))
			for target, degree := range counts {
				i := degreeCount[degree]
				group := tr.groups[i]
				position := next[i]
				tr.groupRows[group.firstRow+position] = uint16(target)
				cursor[target] = group.firstEdge + position*degree
				next[i]++
			}
		}
	}
	if tr.groups == nil {
		tr.indptr = make([]int32, n+1)
		tr.srcIdx = make([]int32, totalNNZ)
		for i := 0; i < n; i++ {
			tr.indptr[i+1] = tr.indptr[i] + counts[i]
		}
		copy(cursor, tr.indptr[:n])
	}
	for source := 0; source < adjacency.size; source++ {
		if source&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		inv := outDegreesInv[source]
		for _, entry := range adjacency.rows[source] {
			target := int(entry.col)
			if target >= n {
				continue
			}
			pos := cursor[target]
			cursor[target] = pos + 1
			if tr.groups == nil {
				tr.srcIdx[pos] = int32(source)
			} else {
				tr.srcShort[pos] = uint16(source)
			}
			tr.weights[pos] = entry.weight * inv
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.prTransition = &tr
	g.prTransitionRev = g.graphRevision
	return g.prTransition, nil
}

// ComputePageRank 计算个性化 PageRank，参数与 Python 版本一一对应
func (g *GraphStore) ComputePageRank(personalization map[string]float64, alpha float64, maxIter int, tol float64) map[string]float64 {
	scores, _ := g.ComputePageRankContext(context.Background(), personalization, alpha, maxIter, tol)
	return scores
}

// ComputePageRankContext 使用相同的迭代与收敛标准，允许调用方取消。
func (g *GraphStore) ComputePageRankContext(ctx context.Context, personalization map[string]float64, alpha float64, maxIter int, tol float64) (map[string]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g.adjacency == nil || len(g.nodes) == 0 {
		zap.L().Warn("图为空，无法计算PageRank")
		return map[string]float64{}, nil
	}
	n := len(g.nodes)
	tr, err := g.ensurePageRankTransition(ctx)
	if err != nil {
		return nil, err
	}

	p := make([]float64, n)
	if personalization == nil {
		uniform := 1.0 / float64(n)
		for idx := range p {
			p[idx] = uniform
		}
	} else {
		keys := make([]string, 0, len(personalization))
		for node := range personalization {
			keys = append(keys, node)
		}
		if len(keys) > 1 {
			sort.Strings(keys)
		}
		for _, node := range keys {
			canon := g.canonicalize(node)
			weight := personalization[node]
			if idx, ok := g.nodeToIdx[canon]; ok && !math.IsNaN(weight) && !math.IsInf(weight, 0) && weight > 0.0 {
				p[idx] += weight
			}
		}
		var sum float64
		for _, value := range p {
			sum += value
		}
		if sum == 0 {
			uniform := 1.0 / float64(n)
			for idx := range p {
				p[idx] = uniform
			}
		} else {
			invSum := 1.0 / sum
			for idx := range p {
				p[idx] *= invSum
			}
		}
	}
	pOrig := make([]float64, n)
	copy(pOrig, p)
	pNew := make([]float64, n)

	oneMinusAlpha := 1 - alpha
	indptr := tr.indptr
	srcIdx := tr.srcIdx
	weights := tr.weights
	converged := false
	for iteration := 0; iteration < maxIter; iteration++ {
		var currentSum float64
		if tr.groups == nil {
			for target := 0; target < n; target++ {
				if target&255 == 0 && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				var total float64
				start, end := indptr[target], indptr[target+1]
				for pos := start; pos < end; pos++ {
					total += float64(weights[pos]) * p[srcIdx[pos]]
				}
				val := alpha*total + oneMinusAlpha*pOrig[target]
				pNew[target] = val
				currentSum += val
			}
		} else {
			for _, group := range tr.groups {
				pos := group.firstEdge
				for row := group.firstRow; row < group.endRow; row++ {
					if row&255 == 0 && ctx.Err() != nil {
						return nil, ctx.Err()
					}
					target := tr.groupRows[row]
					var total float64
					end := pos + group.degree
					for ; pos < end; pos++ {
						total += float64(weights[pos]) * p[tr.srcShort[pos]]
					}
					val := alpha*total + oneMinusAlpha*pOrig[target]
					pNew[target] = val
				}
			}
			// 在原节点顺序求和，保持浮点舍入与普通 CSR 一致。
			for _, v := range pNew {
				currentSum += v
			}
		}
		var delta float64
		if currentSum < 1.0 {
			diff := 1.0 - currentSum
			for idx := range pNew {
				pNew[idx] += diff * pOrig[idx]
				delta += math.Abs(pNew[idx] - p[idx])
			}
		} else {
			for idx := range pNew {
				delta += math.Abs(pNew[idx] - p[idx])
			}
		}
		p, pNew = pNew, p
		if delta < tol {
			zap.L().Debug("PageRank 已收敛", zap.Int("iterations", iteration+1))
			converged = true
			break
		}
	}
	if !converged {
		zap.L().Warn("PageRank 未在限定迭代次数内收敛", zap.Int("max_iter", maxIter))
	}

	result := make(map[string]float64, n)
	for idx, name := range g.nodes {
		if idx&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		result[name] = p[idx]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// GetSaliencyScores 获取节点显著性得分，未脏时复用缓存
func (g *GraphStore) GetSaliencyScores() map[string]float64 {
	if g.saliencyCache != nil && !g.adjacencyDirty {
		return g.saliencyCache
	}
	zap.L().Debug("正在计算节点显著性得分")
	scores := g.ComputePageRank(nil, DefaultPageRankAlpha, DefaultPageRankMaxIter, DefaultPageRankTolerance)
	g.saliencyCache = scores
	return scores
}

// ConnectSynonyms 按相似度矩阵上三角连接同义词节点，返回新增边数量
// Python 侧在 scipy 1.18 下该实现实际会抛 TypeError，这里按文档意图实现
func (g *GraphStore) ConnectSynonyms(similarityMatrix [][]float64, nodeList []string, threshold float64) (int, error) {
	if len(similarityMatrix) != len(nodeList) {
		return 0, fmt.Errorf("节点列表长度与相似度矩阵维度不匹配: %d vs %d", len(nodeList), len(similarityMatrix))
	}
	edges := make([]Edge, 0)
	weights := make([]float64, 0)
	for i := 0; i < len(nodeList); i++ {
		for j := i + 1; j < len(similarityMatrix[i]) && j < len(nodeList); j++ {
			value := similarityMatrix[i][j]
			if value >= threshold && value < 1.0 {
				edges = append(edges, Edge{Source: nodeList[i], Target: nodeList[j]})
				weights = append(weights, value)
			}
		}
	}
	if len(edges) == 0 {
		return 0, nil
	}
	count, err := g.AddEdges(edges, weights, nil)
	if err != nil {
		return 0, err
	}
	zap.L().Info("连接相似节点完成", zap.Int("count", count), zap.Float64("threshold", threshold))
	return count, nil
}

// Decay 对全图权重乘以衰减因子，minActiveWeight 仅对齐 Python 签名
func (g *GraphStore) Decay(factor float64, minActiveWeight float64) {
	_ = minActiveWeight
	if g.adjacency == nil || factor >= 1.0 || factor <= 0.0 {
		return
	}
	graphChanged := false
	if g.adjacency.numEdges() > 0 {
		for _, entries := range g.adjacency.rows {
			for _, entry := range entries {
				if entry.weight != 0.0 {
					graphChanged = true
				}
			}
		}
	}
	factor32 := float32(factor)
	for row := range g.adjacency.rows {
		for idx := range g.adjacency.rows[row] {
			g.adjacency.rows[row][idx].weight *= factor32
		}
	}
	g.adjacencyDirty = true
	g.saliencyCache = nil
	g.prTransition = nil
	if graphChanged {
		g.recordGraphChange(false)
	}
}

// PruneRelationHashes 按 (源, 目标, 哈希) 删除关系哈希，集合清空的边会被冻结
func (g *GraphStore) PruneRelationHashes(operations []RelationHashOperation) {
	if len(operations) == 0 {
		return
	}
	removal := make([]Edge, 0, len(operations))
	removalSeen := make(map[string]struct{}, len(operations))
	for _, operation := range operations {
		srcIdx, okSrc := g.nodeToIdx[g.canonicalize(operation.Source)]
		dstIdx, okDst := g.nodeToIdx[g.canonicalize(operation.Target)]
		if !okSrc || !okDst {
			continue
		}
		key := edgeKey{src: int32(srcIdx), dst: int32(dstIdx)}
		hashes, ok := g.edgeHashMap.get(key)
		if !ok {
			continue
		}
		hashes = hashes.remove(operation.Hash)
		if hashes.len() != 0 {
			g.edgeHashMap.set(key, hashes)
			continue
		}
		// 只有哈希集合被清空的边才进入移除列表，对齐 Python 的 edges_to_check_removal
		g.removeEdgeHash(key)
		removalKey := operation.Source + "\x00" + operation.Target
		if _, exists := removalSeen[removalKey]; exists {
			continue
		}
		removalSeen[removalKey] = struct{}{}
		removal = append(removal, Edge{Source: operation.Source, Target: operation.Target})
	}
	g.DeactivateEdges(removal)
	g.totalEdgesDeleted += int64(len(removal))
}

// RebuildEdgeHashMap 用关系三元组重建边关系哈希映射，返回成功写入的条目数
func (g *GraphStore) RebuildEdgeHashMap(triples []RelationTriple) int {
	g.edgeHashMap = edgeHashIndex{}
	g.edgeHashOrder = nil
	count := 0
	for _, triple := range triples {
		if triple.Hash == "" {
			continue
		}
		srcIdx, okSrc := g.nodeToIdx[g.canonicalize(triple.Subject)]
		dstIdx, okDst := g.nodeToIdx[g.canonicalize(triple.Object)]
		if !okSrc || !okDst {
			continue
		}
		g.addEdgeHash(edgeKey{src: int32(srcIdx), dst: int32(dstIdx)}, triple.Hash)
		count++
	}
	g.adjacencyDirty = true
	return count
}
