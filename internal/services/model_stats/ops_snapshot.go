package modelstats

import (
	"math"

	"MaiGo/internal/services/ops_snapshot"
)

func recordOpsModel(s *opssnapshot.Model, r ModelUsageRecord, elapsedMS int64) {
	s.Attempts++
	if r.Failed {
		s.Failures++
		return
	}
	s.SuccessfulDurationMS += elapsedMS
	bounds := opssnapshot.LatencyBoundsMS()
	var i int
	for i = 0; i < len(bounds) && elapsedMS > bounds[i]; i++ {
	}
	s.SuccessfulLatency[i]++
	if !r.UsageReported {
		return
	}
	s.UsageSamples++
	s.PromptTokens += r.PromptTokens
	s.CompletionTokens += r.CompletionTokens
	if r.CacheEnabled {
		s.CacheReportedSamples++
		s.CacheHitTokens += r.CacheHitTokens
	}
	if !math.IsNaN(r.Cost) && !math.IsInf(r.Cost, 0) {
		s.EstimatedCost += r.Cost
	}
}

func (r *Recorder) OpsSnapshot() (all, replyer *opssnapshot.Model) {
	if r == nil || !r.opsEnabled {
		return nil, nil
	}
	r.mu.Lock()
	a, b := r.opsAll, r.opsReplyer
	r.mu.Unlock()
	return &a, &b
}
