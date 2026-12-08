package expressionvector

import (
	"math"
	"sort"
)

// ExpressionVectorDiversityLambda 对齐 expression_vector_index.VECTOR_DIVERSITY_LAMBDA
const ExpressionVectorDiversityLambda = 0.85

// selectExpressionHitsByMMR 在候选命中上做最大边际相关去冗余
//
// 对齐 expression_vector_index._select_by_mmr：首轮按 lambda*relevance 取最大，
// 后续每轮用候选与已选集合的最大余弦相似度做惩罚；返回集合再按原始分数降序。
func selectExpressionHitsByMMR(hits []ExpressionVectorHit, limit int, lambda float64) []ExpressionVectorHit {
	if len(hits) == 0 || limit <= 0 {
		return nil
	}
	if lambda >= 0.999 {
		out := append([]ExpressionVectorHit(nil), hits...)
		sortSelectedExpressionHits(out)
		if len(out) > limit {
			out = out[:limit]
		}
		return out
	}

	if len(hits) >= 128 && len(hits) <= math.MaxInt32 && limit <= expressionVectorCandidateLimit && lambda >= 0 {
		if out, ok := selectExpressionHitsByLazyMMR(hits, limit, lambda); ok {
			return out
		}
	}
	return selectExpressionHitsByEagerMMR(hits, limit, lambda)
}

func selectExpressionHitsByEagerMMR(hits []ExpressionVectorHit, limit int, lambda float64) []ExpressionVectorHit {
	relevance := make([]float64, len(hits))
	penalties := make([]float64, len(hits))
	mmrScores := make([]float64, len(hits))
	invNorms := make([]float64, len(hits))
	selected := make([]bool, len(hits))
	for index, hit := range hits {
		relevance[index] = float64(hit.Score)
		mmrScores[index] = lambda * relevance[index]
		if hit.invNorm != 0 {
			invNorms[index] = float64(hit.invNorm)
		} else if len(hit.Vector) > 0 {
			if norm := vectorL2Norm(hit.Vector); norm != 0 {
				invNorms[index] = 1.0 / float64(norm)
			}
		}
	}

	chosen := make([]int, 0, min(limit, len(hits)))
	for len(chosen) < limit && len(chosen) < len(hits) {
		best := -1
		bestScore := 0.0
		for index := range hits {
			if selected[index] {
				continue
			}
			if best < 0 || mmrScores[index] > bestScore {
				best = index
				bestScore = mmrScores[index]
			}
		}
		if best < 0 {
			break
		}
		selected[best] = true
		chosen = append(chosen, best)
		bestInvNorm := invNorms[best]
		for index := range hits {
			if selected[index] {
				continue
			}
			if similarity := expressionVectorHitCosine(hits[index], invNorms[index], hits[best], bestInvNorm); similarity > penalties[index] {
				penalties[index] = similarity
			}
			mmrScores[index] = lambda*relevance[index] - (1-lambda)*penalties[index]
		}
	}

	out := make([]ExpressionVectorHit, 0, len(chosen))
	for _, index := range chosen {
		out = append(out, hits[index])
	}
	sortSelectedExpressionHits(out)
	return out
}

type expressionMMRBound struct {
	upper   float64
	penalty float64
	index   int32
	done    int32
}

// The max-similarity penalty cannot decrease. A stale score is therefore an
// upper bound; an up-to-date candidate at the heap root is the exact winner.
func selectExpressionHitsByLazyMMR(hits []ExpressionVectorHit, limit int, lambda float64) ([]ExpressionVectorHit, bool) {
	for _, hit := range hits {
		score := float64(hit.Score)
		if math.IsNaN(score) || math.IsInf(score, 0) || (hit.invNorm == 0 && len(hit.Vector) != 0) {
			return nil, false
		}
	}
	bounds := make([]expressionMMRBound, len(hits))
	for i, hit := range hits {
		bounds[i] = expressionMMRBound{upper: lambda * float64(hit.Score), index: int32(i)}
	}
	for i := len(bounds)/2 - 1; i >= 0; i-- {
		siftExpressionMMRBound(bounds, i)
	}

	chosen := make([]int32, 0, min(limit, len(hits)))
	for len(chosen) < limit && len(bounds) > 0 {
		head := bounds[0]
		if int(head.done) == len(chosen) {
			chosen = append(chosen, head.index)
			bounds[0] = bounds[len(bounds)-1]
			bounds = bounds[:len(bounds)-1]
		} else {
			hit := hits[head.index]
			for _, index := range chosen[head.done:] {
				other := hits[index]
				similarity := expressionVectorHitCosine(hit, float64(hit.invNorm), other, float64(other.invNorm))
				if similarity > head.penalty {
					head.penalty = similarity
				}
			}
			head.done = int32(len(chosen))
			head.upper = lambda*float64(hit.Score) - (1-lambda)*head.penalty
			bounds[0] = head
		}
		if len(bounds) > 1 {
			siftExpressionMMRBound(bounds, 0)
		}
	}

	out := make([]ExpressionVectorHit, 0, len(chosen))
	for _, index := range chosen {
		out = append(out, hits[index])
	}
	sortSelectedExpressionHits(out)
	return out, true
}

func siftExpressionMMRBound(bounds []expressionMMRBound, root int) {
	head := bounds[root]
	for root < len(bounds)/2 {
		child := 2*root + 1
		if right := child + 1; right < len(bounds) && expressionMMRBoundBefore(bounds[right], bounds[child]) {
			child = right
		}
		if !expressionMMRBoundBefore(bounds[child], head) {
			break
		}
		bounds[root] = bounds[child]
		root = child
	}
	bounds[root] = head
}

func expressionMMRBoundBefore(a, b expressionMMRBound) bool {
	if a.upper != b.upper {
		return a.upper > b.upper
	}
	return a.index < b.index
}

func sortSelectedExpressionHits(out []ExpressionVectorHit) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ID < out[j].ID
	})
}

func expressionVectorHitCosine(a ExpressionVectorHit, invNormA float64, b ExpressionVectorHit, invNormB float64) float64 {
	if a.tq4 != nil && b.tq4 != nil && len(a.tq4.packed) == len(b.tq4.packed) {
		return a.tq4.cosine(b.tq4)
	}
	return expressionVectorCosineWithInvNorms(a.Vector, invNormA, b.Vector, invNormB)
}

func expressionVectorCosineWithInvNorms(a []float32, invNormA float64, b []float32, invNormB float64) float64 {
	if len(a) == 0 || len(a) != len(b) || invNormA == 0 || invNormB == 0 {
		return 0
	}
	return float64(dotProduct(a, b)) * invNormA * invNormB
}

func expressionVectorCosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	denom := float64(vectorL2Norm(a)) * float64(vectorL2Norm(b))
	if denom == 0 {
		return 0
	}
	return float64(dotProduct(a, b)) / denom
}
