package hook

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hkjojo/go-toolkits/log/v2/ingestpb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A level class idle for weeks must still be limited: advancing the refill
// clock by refill's worth used to overflow int64 after ~13 days at qps 8192 and
// leave the bucket refilling on every call.
func TestTokenBucketLongIdleStillLimits(t *testing.T) {
	b := newBurstTokenBucket(8192, 8192*logStoreBurstSeconds)
	b.lastRefill.Store(time.Now().Add(-14 * 24 * time.Hour).UnixNano())
	admitted := 0
	for i := 0; i < 3_000_000; i++ {
		if b.allow() {
			admitted++
		}
	}
	if max := 8192*logStoreBurstSeconds + 8192; admitted > max {
		t.Fatalf("after 14 days idle admitted %d of 3,000,000, want at most the bucket (%d)", admitted, max)
	}
}

// One message with invalid UTF-8 used to fail protobuf marshalling for the
// whole request and drop every entry batched with it.
func TestLogStoreInvalidUTF8DoesNotDropBatch(t *testing.T) {
	f, addr := startFakeIngest(t)
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, BatchSize: 3, FlushMs: 60_000})
	logger := zap.New(core)
	logger.Info("ok one")
	logger.With(zap.String("source", "bad\xffsrc")).Info("bad \xff msg")
	logger.Info("ok two")
	waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 3 }, "all three records")
	if got := f.records()[1]; got.Msg != "bad � msg" || got.Source != "bad�src" {
		t.Fatalf("record = %q / %q, want invalid bytes replaced", got.Msg, got.Source)
	}
	if d := core.DropStats(); d.Total() != 0 {
		t.Fatalf("drops = %+v", d)
	}
}

func TestLogStoreCapsLongMessage(t *testing.T) {
	f, addr := startFakeIngest(t)
	logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr}))
	long := strings.Repeat("a", MaxLogStoreMsgBytes-1) + "中" + strings.Repeat("b", 100) // 3-byte rune across the cut
	logger.Error(long)
	waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 1 }, "record")
	got := f.records()[0].Msg
	if !strings.HasSuffix(got, logStoreMsgTruncated) || len(got) > MaxLogStoreMsgBytes+len(logStoreMsgTruncated) {
		t.Fatalf("msg len %d, suffix %q", len(got), got[len(got)-20:])
	}
	if want := strings.Repeat("a", MaxLogStoreMsgBytes-1) + logStoreMsgTruncated; got != want {
		t.Fatal("cut must fall on a rune boundary and keep the prefix")
	}
}

// Errors that queue while a request is in flight share the next request
// instead of one Append each.
func TestLogStoreErrorsQueuedTogetherShareARequest(t *testing.T) {
	f, addr := startFakeIngest(t)
	release := make(chan struct{})
	var first atomic.Bool
	f.reply = func(int, *ingestpb.AppendRequest) error {
		if first.CompareAndSwap(false, true) {
			<-release
		}
		return nil
	}
	logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 60_000, SendTimeoutMs: 5000}))
	logger.Error("first") // sent at once; the server holds it
	waitFor(t, 2*time.Second, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.attempts == 1 }, "first in flight")
	for i := 0; i < 50; i++ {
		logger.Error("storm")
	}
	close(release)
	waitFor(t, 3*time.Second, func() bool { return len(f.records()) == 51 }, "all errors")
	if n := len(f.requests()); n > 3 {
		t.Fatalf("51 errors went out in %d requests; the 50 queued behind the first should share one or two", n)
	}
}

// A partial batch waiting in the retry buffer must not pin a batch_size array,
// and the buffer accounts per-record overhead so its cap bounds memory.
func TestLogStorePartialBatchIsExactSize(t *testing.T) {
	s := &logStoreSink{cfg: LogStoreConfig{BatchSize: 1024, RetryBufferBytes: 1 << 20}, batchBytes: 1 << 20}
	w := newLogStoreSender(s)
	for i := 0; i < 3; i++ {
		w.add(queuedRecord{rec: &ingestpb.Record{Id: "x"}, size: 10})
	}
	w.closeBatch()
	if len(w.fifo) != 1 {
		t.Fatalf("fifo = %d", len(w.fifo))
	}
	if recs := w.fifo[0].req.Records; len(recs) != 3 || cap(recs) != 3 {
		t.Fatalf("pending batch len/cap = %d/%d, want 3/3", len(recs), cap(recs))
	}
	if want := 3*10 + 3*logStoreRecordOverhead; w.fifoBytes != want {
		t.Fatalf("fifo bytes = %d, want %d", w.fifoBytes, want)
	}
	if cap(w.batch) != 1024 || len(w.batch) != 0 {
		t.Fatalf("builder len/cap = %d/%d, want reused 0/1024", len(w.batch), cap(w.batch))
	}
}

// Panic and fatal entries are on the wire before Write returns: the process is
// about to unwind or exit.
func TestLogStorePanicLevelDeliveredBeforeWriteReturns(t *testing.T) {
	f, addr := startFakeIngest(t)
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 60_000})
	if err := core.Write(zapcore.Entry{Level: zapcore.PanicLevel, Time: time.Now(), Message: "about to panic"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(f.records()); got != 1 {
		t.Fatalf("delivered %d when Write returned, want 1", got)
	}

	_, dead := startFakeIngest(t)
	dcore := newTestLogStoreCore(t, LogStoreConfig{Endpoint: dead, FlushMs: 60_000, SendTimeoutMs: 200})
	dcore.sink.conn.Close() // every Append now fails at once
	start := time.Now()
	err := dcore.Write(zapcore.Entry{Level: zapcore.FatalLevel, Time: time.Now(), Message: "about to exit"}, nil)
	if err == nil {
		t.Fatal("want an error when the entry could not be delivered")
	}
	if d := time.Since(start); d > DefaultLogStoreFlushTimeout+time.Second {
		t.Fatalf("Write blocked %s", d)
	}
}

func TestLogStoreRetryableCodes(t *testing.T) {
	for _, c := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted, codes.Canceled} {
		f, addr := startFakeIngest(t)
		f.reply = func(attempt int, _ *ingestpb.AppendRequest) error {
			if attempt == 1 {
				return status.Error(c, "x")
			}
			return nil
		}
		core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr})
		zap.New(core).Error("e")
		waitFor(t, 3*time.Second, func() bool { return len(f.records()) == 1 }, c.String()+" retried")
		if core.SendStats().Retries != 1 {
			t.Errorf("%s: retries = %d, want 1", c, core.SendStats().Retries)
		}
	}
	for _, c := range []codes.Code{codes.InvalidArgument, codes.Internal, codes.Unimplemented, codes.PermissionDenied} {
		f, addr := startFakeIngest(t)
		f.reply = func(int, *ingestpb.AppendRequest) error { return status.Error(c, "x") }
		core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr})
		zap.New(core).Error("e")
		waitFor(t, 2*time.Second, func() bool { return core.DropStats().SendError.Error == 1 }, c.String()+" dropped")
		if core.SendStats().Retries != 0 {
			t.Errorf("%s: retried %d times, want none", c, core.SendStats().Retries)
		}
	}
}
