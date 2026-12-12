package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"MaiGo/internal/common/version"
	"MaiGo/internal/services/ops_snapshot"

	"github.com/go-chi/chi/v5"
)

const maxOpsWorkers = 8

type opsWorkerTarget struct {
	endpoint, startedAt string
}

type opsMemory struct {
	CurrentBytes      uint64  `json:"current_bytes"`
	PeakBytes         *uint64 `json:"peak_bytes,omitempty"`
	AnonBytes         *uint64 `json:"anon_bytes,omitempty"`
	FileBytes         *uint64 `json:"file_bytes,omitempty"`
	InactiveFileBytes *uint64 `json:"inactive_file_bytes,omitempty"`
	KernelBytes       *uint64 `json:"kernel_bytes,omitempty"`
	SwapCurrentBytes  *uint64 `json:"swap_current_bytes,omitempty"`
	OOMEvents         *uint64 `json:"oom_events,omitempty"`
	OOMKills          *uint64 `json:"oom_kills,omitempty"`
}

type opsHostSnapshot struct {
	SchemaVersion     int                                       `json:"schema_version"`
	ObservedAt        time.Time                                 `json:"observed_at"`
	HostUptimeSeconds int64                                     `json:"host_uptime_seconds"`
	Revision          string                                    `json:"revision"`
	ReadyWorkers      int                                       `json:"ready_workers"`
	MissingWorkers    int                                       `json:"missing_workers"`
	Workers           []opssnapshot.Worker                      `json:"workers"`
	CgroupMemory      *opsMemory                                `json:"cgroup_v2_memory,omitempty"`
	LatencyBoundsMS   [opssnapshot.LatencyBucketCount - 1]int64 `json:"latency_bucket_upper_bounds_ms"`
}

func (w *WebUI) mountOps(router chi.Router) {
	token := os.Getenv(opssnapshot.TokenEnv)
	workerToken := opssnapshot.WorkerToken(token)
	started := time.Now()
	active := make(chan struct{}, 1)
	router.Get(opssnapshot.HostPath, func(rw http.ResponseWriter, r *http.Request) {
		if !opssnapshot.Authorize(rw, r, token) {
			return
		}
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			rw.Header().Set("Retry-After", "2")
			http.Error(rw, "snapshot busy", http.StatusTooManyRequests)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		targets, ready := w.supervisor.opsTargets()
		data := opsHostSnapshot{
			SchemaVersion: 1, ObservedAt: time.Now().UTC(),
			HostUptimeSeconds: int64(time.Since(started) / time.Second),
			Revision:          version.Revision(), ReadyWorkers: ready,
			Workers:      make([]opssnapshot.Worker, 0, len(targets)),
			CgroupMemory: snapshotCgroupMemory(), LatencyBoundsMS: opssnapshot.LatencyBoundsMS(),
		}
		for _, target := range targets {
			sample, err := readWorkerOps(ctx, target, workerToken)
			if err == nil {
				data.Workers = append(data.Workers, sample)
			}
		}
		data.MissingWorkers = ready - len(data.Workers)
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(data)
	})
}

func (s *Supervisor) opsTargets() ([]opsWorkerTarget, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Stable selection when a Host runs more Workers than one snapshot can sample.
	keys := make([]string, 0, len(s.bots))
	for id := range s.bots {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	targets := make([]opsWorkerTarget, 0, min(len(keys), maxOpsWorkers))
	var ready int
	for _, id := range keys {
		bot := s.bots[id]
		bot.mu.Lock()
		if bot.status == "running" && bot.ready && bot.endpoint != "" {
			ready++
			if len(targets) < maxOpsWorkers {
				targets = append(targets, opsWorkerTarget{bot.endpoint, bot.startedAt})
			}
		}
		bot.mu.Unlock()
	}
	return targets, ready
}

func readWorkerOps(ctx context.Context, target opsWorkerTarget, token string) (opssnapshot.Worker, error) {
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	var sample opssnapshot.Worker
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://worker"+opssnapshot.WorkerPath, nil)
	if err != nil {
		return sample, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	transport := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 4096,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialEndpoint(ctx, target.endpoint)
		},
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return sample, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sample, errors.New("worker snapshot unavailable")
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, opssnapshot.MaxWorkerSnapshotBytes))
	if err := decoder.Decode(&sample); err != nil {
		return sample, err
	}
	sample.StartedAt = target.startedAt
	return sample, nil
}

func snapshotCgroupMemory() *opsMemory {
	if runtime.GOOS != "linux" {
		return nil
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(raw), "\n") {
		path, ok := strings.CutPrefix(line, "0::/")
		if !ok || !filepath.IsLocal(path) {
			continue
		}
		root := filepath.Join("/sys/fs/cgroup", path)
		if current := readOpsUint(filepath.Join(root, "memory.current")); current != nil {
			return readOpsMemory(root, *current)
		}
	}
	return nil
}

func readOpsMemory(root string, current uint64) *opsMemory {
	memory := &opsMemory{
		CurrentBytes:     current,
		PeakBytes:        readOpsUint(filepath.Join(root, "memory.peak")),
		SwapCurrentBytes: readOpsUint(filepath.Join(root, "memory.swap.current")),
	}
	readOpsMemoryFields(filepath.Join(root, "memory.stat"), map[string]**uint64{
		"anon": &memory.AnonBytes, "file": &memory.FileBytes,
		"inactive_file": &memory.InactiveFileBytes, "kernel": &memory.KernelBytes,
	})
	readOpsMemoryFields(filepath.Join(root, "memory.events"), map[string]**uint64{
		"oom": &memory.OOMEvents, "oom_kill": &memory.OOMKills,
	})
	return memory
}

func readOpsMemoryFields(path string, fields map[string]**uint64) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		field, value, ok := strings.Cut(line, " ")
		target := fields[field]
		if !ok || target == nil {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
			*target = &n
		}
	}
}

func readOpsUint(path string) *uint64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return nil
	}
	return &value
}
