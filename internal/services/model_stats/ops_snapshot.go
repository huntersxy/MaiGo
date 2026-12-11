package modelstats

import (
	"context"
	"errors"
	"math"
	"net"
	"strings"
	"time"
	"unicode/utf8"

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

func recentOpsFailure(r ModelUsageRecord, now time.Time, elapsedMS int64) opssnapshot.RecentFailure {
	field := func(s string) string {
		text, _ := boundedOpsText(s, r.FailureSecret, 128)
		return text
	}
	failure := opssnapshot.RecentFailure{
		OccurredAt: now.UTC(), DurationMS: elapsedMS,
		Task: field(r.Task), RequestType: field(r.RequestType), Provider: field(r.Provider),
		Model: field(r.ModelIdentifier), RequestID: field(r.FailureRequestID),
	}
	if failure.Model == "" {
		failure.Model = field(r.Model)
	}
	message := "未提供失败详情"
	if r.FailureCause != nil {
		message = r.FailureCause.Error()
	}
	var status *contract.HTTPStatusError
	var network *contract.NetworkError
	switch {
	case errors.As(r.FailureCause, &status):
		failure.HTTPStatus = status.StatusCode
		failure.Operation = field(status.Op)
		failure.ProviderRequestID = field(status.RequestID)
		if status.Message != "" {
			message = status.Message
		}
	case errors.As(r.FailureCause, &network) && network.Err != nil:
		message = network.Err.Error()
	}
	failure.Error, failure.ErrorTruncated = boundedOpsText(message, r.FailureSecret, 2048)
	return failure
}

// 为截断点保留一个密钥长度的前瞻，避免只掩掉截断线内的半个密钥。
func boundedOpsText(s, secret string, limit int) (string, bool) {
	sampled := min(len(s), limit)
	if secret != "" {
		sampled += min(len(s)-sampled, len(secret))
	}
	truncated := sampled < len(s)
	if truncated {
		for sampled > 0 && !utf8.RuneStart(s[sampled]) {
			sampled--
		}
	}
	text := s[:sampled]
	if secret != "" {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	if len(text) <= limit {
		return strings.Clone(text), truncated
	}
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return strings.Clone(text[:end]), true
}

// appendOpsFailure 由 Recorder.mu 保护；只在启用接口后首次失败时分配。
func (r *Recorder) appendOpsFailure(failure opssnapshot.RecentFailure) {
	if r.opsFailures == nil {
		r.opsFailures = make([]opssnapshot.RecentFailure, 0, opssnapshot.MaxRecentFailures)
	}
	if len(r.opsFailures) < opssnapshot.MaxRecentFailures {
		r.opsFailures = append(r.opsFailures, failure)
	} else {
		r.opsFailures[r.opsFailureNext] = failure
	}
	r.opsFailureNext = (r.opsFailureNext + 1) % opssnapshot.MaxRecentFailures
}

func (r *Recorder) OpsSnapshot() (all, replyer *opssnapshot.Model, recent []opssnapshot.RecentFailure) {
	if r == nil || !r.opsEnabled {
		return nil, nil, nil
	}
	r.mu.Lock()
	a, b := r.opsAll, r.opsReplyer
	if n := len(r.opsFailures); n > 0 {
		recent = make([]opssnapshot.RecentFailure, n)
		for i := range recent {
			recent[i] = r.opsFailures[(n+r.opsFailureNext-1-i)%n]
		}
	}
	r.mu.Unlock()
	return &a, &b, recent
}
