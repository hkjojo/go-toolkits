//go:build unix

package hook

import (
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
)

// BenchmarkLogStoreEndToEndCPU reports process CPU per delivered entry
// (caller + sender + gRPC, plus the in-process fake server's decode, so it is
// an upper bound). Cores needed at R entries/s = R × cpu-ns/entry / 1e9.
func BenchmarkLogStoreEndToEndCPU(b *testing.B) {
	f, addr := startFakeIngest(b)
	core := newTestLogStoreCore(b, LogStoreConfig{Endpoint: addr, QPS: -1})
	logger := zap.New(core).With(zap.String("source", "order"))
	cpu := func() time.Duration {
		var ru syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
		return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	}
	b.ResetTimer()
	start := cpu()
	for i := 0; i < b.N; i++ {
		logger.Info("order_received", orderFields(i)...)
	}
	if err := FlushLogStores(30 * time.Second); err != nil {
		b.Fatal(err)
	}
	used := cpu() - start
	b.StopTimer()
	delivered := len(f.records())
	if delivered == 0 {
		b.Fatal("nothing delivered")
	}
	b.ReportMetric(float64(used.Nanoseconds())/float64(delivered), "cpu-ns/entry")
	b.ReportMetric(float64(b.N-delivered), "dropped")
}
