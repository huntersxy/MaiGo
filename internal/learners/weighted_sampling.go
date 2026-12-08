package learners

import "math/rand/v2"

// ComputeExpressionWeights 按 count 线性映射到 [1,5] 权重，对齐 weighted_sampling._compute_weights
func ComputeExpressionWeights(counts []int) []float64 {
	if len(counts) == 0 {
		return nil
	}
	values := make([]float64, len(counts))
	minValue := float64(0)
	maxValue := float64(0)
	for i, count := range counts {
		value := float64(count)
		if value < 0 {
			value = 0
		}
		values[i] = value
		if i == 0 || value < minValue {
			minValue = value
		}
		if i == 0 || value > maxValue {
			maxValue = value
		}
	}
	weights := make([]float64, len(values))
	if maxValue == minValue {
		for i := range weights {
			weights[i] = 1
		}
		return weights
	}
	span := maxValue - minValue
	for i, value := range values {
		weights[i] = 1 + (value-minValue)/span*4
	}
	return weights
}

// WeightedSample 按 count 权重不放回抽样，对齐 weighted_sampling.weighted_sample
func WeightedSample[T any](population []T, k int, countOf func(T) int) []T {
	if len(population) == 0 || k <= 0 {
		return nil
	}
	if len(population) <= k {
		out := make([]T, len(population))
		copy(out, population)
		return out
	}
	if countOf == nil {
		countOf = func(T) int { return 1 }
	}

	indices := make([]int, len(population))
	for i := range indices {
		indices[i] = i
	}
	counts := make([]float64, len(indices))
	selected := make([]T, 0, k)
	for range k {
		var low, high float64
		for i, index := range indices {
			value := float64(max(countOf(population[index]), 0))
			counts[i] = value
			if i == 0 || value < low {
				low = value
			}
			if i == 0 || value > high {
				high = value
			}
		}
		span := high - low
		weight := func(value float64) float64 {
			if span == 0 {
				return 1
			}
			return 1 + (value-low)/span*4
		}
		// Keep the accumulation and removal order of the weighted draw.
		total := 0.0
		for _, count := range counts[:len(indices)] {
			total += weight(count)
		}
		threshold := rand.Float64() * total
		cumulative := 0.0
		for i, count := range counts[:len(indices)] {
			cumulative += weight(count)
			if threshold <= cumulative {
				selected = append(selected, population[indices[i]])
				indices = append(indices[:i], indices[i+1:]...)
				break
			}
		}
	}
	return selected
}
