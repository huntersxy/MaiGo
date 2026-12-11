package modelstats

import (
	"context"
	"errors"
	"math"
	"net"

	"MaiGo/internal/llm_models/contract"
	"MaiGo/internal/services/ops_snapshot"
)

// ErrStreamConsumerClosed 标记尚未完成的流被消费者关闭。
var ErrStreamConsumerClosed = errors.New("model stream consumer closed")

// opsFailureCounter 只按类型和状态码分类，不读取错误文本或供应商响应体。
func opsFailureCounter(b *opssnapshot.ModelFailureReasons, err error) *uint64 {
	var status *contract.HTTPStatusError
	var deadline *contract.TaskTimeoutError
	var abort *contract.AbortError
	var network *contract.NetworkError
	var networkTimeout net.Error
	var empty *contract.EmptyResponseError
	var parse *contract.ParseError
	switch {
	case errors.As(err, &status):
		switch code := status.StatusCode; {
		case code == 400:
			return &b.BadRequest
		case code == 401 || code == 403:
			return &b.AuthDenied
		case code == 402:
			return &b.PaymentRequired
		case code == 404:
			return &b.NotFound
		case code == 413:
			return &b.PayloadTooLarge
		case code == 429:
			return &b.RateLimited
		case code >= 500 && code < 600:
			return &b.UpstreamServer
		default:
			return &b.OtherHTTP
		}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &deadline),
		errors.As(err, &networkTimeout) && networkTimeout.Timeout():
		return &b.Timeout
	case errors.Is(err, context.Canceled), errors.As(err, &abort):
		return &b.Aborted
	case errors.Is(err, ErrStreamConsumerClosed):
		return &b.ConsumerClosed
	case errors.As(err, &network), networkTimeout != nil:
		return &b.Network
	case errors.As(err, &empty):
		return &b.EmptyResponse
	case errors.As(err, &parse):
		return &b.Parse
	default:
		return &b.Other
	}
}

func recordOpsModel(s *opssnapshot.Model, r ModelUsageRecord, elapsedMS int64) {
	s.Attempts++
	if r.Failed {
		s.Failures++
		*opsFailureCounter(&s.FailureReasons, r.FailureCause)++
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
