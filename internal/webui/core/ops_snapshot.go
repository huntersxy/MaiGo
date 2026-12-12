package app

import (
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"

	"MaiGo/internal/common/version"
	"MaiGo/internal/host"
	"MaiGo/internal/services/model_stats"
	"MaiGo/internal/services/ops_snapshot"
	stats "MaiGo/internal/services/statistics"

	"github.com/go-chi/chi/v5"
)

func mountWorkerOps(router chi.Router) {
	token := os.Getenv(opssnapshot.WorkerTokenEnv)
	if !opssnapshot.ValidToken(token) {
		return
	}
	if _, err := host.CurrentRuntimeContext(); err != nil {
		return
	}
	router.Get(opssnapshot.WorkerPath, func(w http.ResponseWriter, r *http.Request) {
		if !opssnapshot.Authorize(w, r, token) {
			return
		}
		counters := stats.DefaultMessageCounters()
		inbound, outbound := counters.Totals()
		all, replyer, recent := modelstats.Default().OpsSnapshot()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(opssnapshot.Worker{
			Revision: version.Revision(), MessageCountersReady: counters != nil,
			Inbound: inbound, Outbound: outbound, All: all, Replyer: replyer, RecentFailures: recent,
			ProcessWriteBytes: opsProcessWriteBytes(),
		})
	})
}

func opsProcessWriteBytes() *uint64 {
	if runtime.GOOS != "linux" {
		return nil
	}
	raw, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return nil
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if value, ok := strings.CutPrefix(line, "write_bytes:"); ok {
			if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
				return &n
			}
			break
		}
	}
	return nil
}
