// Package opssnapshot defines the opt-in, read-only Host/Worker snapshot contract.
package opssnapshot

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const (
	TokenEnv       = "MAIGO_OPS_READ_TOKEN"
	WorkerTokenEnv = "MAIGO_OPS_WORKER_TOKEN"
	HostPath       = "/api/host/ops/v1/snapshot"
	WorkerPath     = "/_host/ops/v1/snapshot"
)

func ValidToken(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for i := range len(value) {
		ch := value[i]
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

// WorkerToken separates the IPC credential from the externally usable credential.
func WorkerToken(hostToken string) string {
	if !ValidToken(hostToken) {
		return ""
	}
	digest := sha256.Sum256([]byte("MaiGo ops worker v1\x00" + hostToken))
	return hex.EncodeToString(digest[:])
}

func Authorize(w http.ResponseWriter, r *http.Request, token string) bool {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !ValidToken(token) {
		http.NotFound(w, r)
		return false
	}
	values := r.Header.Values("Authorization")
	value := ""
	if len(values) == 1 {
		if candidate, ok := strings.CutPrefix(values[0], "Bearer "); ok {
			value = candidate
		}
	}
	if subtle.ConstantTimeCompare([]byte(value), []byte(token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	if r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		http.Error(w, "query parameters and request bodies are not supported", http.StatusBadRequest)
		return false
	}
	return true
}

const LatencyBucketCount = 12

const (
	MaxRecentFailures = 12
	// JSON 转义会放大字符串，宿主的读取上限需覆盖最坏情况。
	MaxWorkerSnapshotBytes = 256 << 10
)

type RecentFailure struct {
	OccurredAt        time.Time `json:"occurred_at"`
	Task              string    `json:"task"`
	RequestType       string    `json:"request_type,omitempty"`
	Provider          string    `json:"provider,omitempty"`
	Model             string    `json:"model,omitempty"`
	RequestID         string    `json:"request_id,omitempty"`
	ProviderRequestID string    `json:"provider_request_id,omitempty"`
	Operation         string    `json:"operation,omitempty"`
	HTTPStatus        int       `json:"http_status,omitempty"`
	DurationMS        int64     `json:"duration_ms"`
	Error             string    `json:"error"`
	ErrorTruncated    bool      `json:"error_truncated,omitempty"`
}

func LatencyBoundsMS() [LatencyBucketCount - 1]int64 {
	return [...]int64{100, 250, 500, 1000, 2000, 3000, 5000, 10000, 20000, 60000, 120000}
}

type ModelFailureReasons struct {
	BadRequest      uint64 `json:"bad_request"`
	AuthDenied      uint64 `json:"auth_denied"`
	PaymentRequired uint64 `json:"payment_required"`
	NotFound        uint64 `json:"not_found"`
	PayloadTooLarge uint64 `json:"payload_too_large"`
	RateLimited     uint64 `json:"rate_limited"`
	UpstreamServer  uint64 `json:"upstream_5xx"`
	OtherHTTP       uint64 `json:"other_http"`
	Timeout         uint64 `json:"timeout"`
	Aborted         uint64 `json:"aborted"`
	ConsumerClosed  uint64 `json:"consumer_closed"`
	Network         uint64 `json:"network"`
	EmptyResponse   uint64 `json:"empty_response"`
	Parse           uint64 `json:"parse"`
	Other           uint64 `json:"other"`
}

type Model struct {
	FailureReasons       ModelFailureReasons        `json:"failure_reasons"`
	Attempts             uint64                     `json:"attempts"`
	Failures             uint64                     `json:"failures"`
	UsageSamples         uint64                     `json:"usage_samples"`
	PromptTokens         int64                      `json:"prompt_tokens"`
	CompletionTokens     int64                      `json:"completion_tokens"`
	CacheHitTokens       int64                      `json:"cache_hit_tokens"`
	CacheReportedSamples uint64                     `json:"cache_reported_samples"`
	EstimatedCost        float64                    `json:"estimated_cost"`
	SuccessfulDurationMS int64                      `json:"successful_duration_ms_sum"`
	SuccessfulLatency    [LatencyBucketCount]uint64 `json:"successful_latency_buckets"`
}

type Worker struct {
	Revision             string          `json:"revision"`
	StartedAt            string          `json:"started_at"`
	MessageCountersReady bool            `json:"message_counters_ready"`
	Inbound              int64           `json:"inbound"`
	Outbound             int64           `json:"outbound"`
	All                  *Model          `json:"model_calls,omitempty"`
	Replyer              *Model          `json:"replyer_calls,omitempty"`
	RecentFailures       []RecentFailure `json:"recent_failures,omitempty"`
	ProcessWriteBytes    *uint64         `json:"process_write_bytes,omitempty"`
}
