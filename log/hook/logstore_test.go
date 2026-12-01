package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hkjojo/go-toolkits/log/v2/ingestpb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeIngest is an in-process log store. reply decides each Append's outcome
// (nil = OK); it sees the attempt number starting at 1.
type fakeIngest struct {
	ingestpb.UnimplementedSystemLogIngestServer

	mu       sync.Mutex
	reqs     []*ingestpb.AppendRequest
	attempts int
	reply    func(attempt int, req *ingestpb.AppendRequest) error
	arrived  chan struct{}
}

func (f *fakeIngest) Append(_ context.Context, req *ingestpb.AppendRequest) (*ingestpb.AppendResponse, error) {
	f.mu.Lock()
	f.attempts++
	n := f.attempts
	reply := f.reply
	f.mu.Unlock()
	if reply != nil {
		if err := reply(n, req); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	select {
	case f.arrived <- struct{}{}:
	default:
	}
	return &ingestpb.AppendResponse{}, nil
}

func (f *fakeIngest) requests() []*ingestpb.AppendRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*ingestpb.AppendRequest(nil), f.reqs...)
}

func (f *fakeIngest) records() []*ingestpb.Record {
	var out []*ingestpb.Record
	for _, r := range f.requests() {
		out = append(out, r.Records...)
	}
	return out
}

func startFakeIngest(t testing.TB) (*fakeIngest, string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	f := &fakeIngest{arrived: make(chan struct{}, 1)}
	ingestpb.RegisterSystemLogIngestServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return f, lis.Addr().String()
}

func newTestLogStoreCore(t testing.TB, cfg LogStoreConfig) *LogStoreCore {
	t.Helper()
	core, err := NewLogStoreCore(&cfg, map[string]string{"service": "svc-a"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	return core
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLogStoreBatchTriggers(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		f, addr := startFakeIngest(t)
		logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, BatchSize: 3, FlushMs: 60_000}))
		logger.Info("a")
		logger.Info("b")
		if got := len(f.records()); got != 0 {
			t.Fatalf("sent before the batch was full: %d records", got)
		}
		logger.Info("c")
		waitFor(t, 2*time.Second, func() bool { return len(f.requests()) == 1 }, "one request")
		if got := len(f.requests()[0].Records); got != 3 {
			t.Fatalf("batch = %d records, want 3", got)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		f, addr := startFakeIngest(t)
		logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, BatchBytes: 600, FlushMs: 60_000}))
		pad := strings.Repeat("x", 200)
		for i := 0; i < 3; i++ {
			logger.Info("m", zap.String("pad", pad))
		}
		waitFor(t, 2*time.Second, func() bool { return len(f.requests()) >= 1 }, "a request closed by size")
		for _, r := range f.requests() {
			if len(r.Records) > 2 {
				t.Fatalf("a 600-byte batch carried %d records of ~280 bytes", len(r.Records))
			}
		}
	})
	t.Run("flush_ms", func(t *testing.T) {
		f, addr := startFakeIngest(t)
		logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 300}))
		time.Sleep(20 * time.Millisecond) // off the first tick
		logger.Info("a")
		logger.Info("b")
		if got := len(f.records()); got != 0 {
			t.Fatalf("a partial batch went out at once: %d records", got)
		}
		start := time.Now()
		waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 2 }, "the partial batch")
		if d := time.Since(start); d > 400*time.Millisecond {
			t.Fatalf("partial batch waited %s, more than flush_ms", d)
		}
		if len(f.requests()) != 1 {
			t.Fatalf("want one request for the partial batch, got %d", len(f.requests()))
		}
	})
	t.Run("error is sent at once", func(t *testing.T) {
		f, addr := startFakeIngest(t)
		logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 60_000}))
		logger.Info("before")
		logger.Error("boom")
		waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 2 }, "info + error")
		if len(f.requests()) != 1 {
			t.Fatalf("want the info to ride along with the error in one request, got %d", len(f.requests()))
		}
	})
}

func TestLogStoreRecordShape(t *testing.T) {
	f, addr := startFakeIngest(t)
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, BatchSize: 2, FlushMs: 60_000})
	logger := zap.New(core).With(zap.String("source", "ingest"))
	ts := time.Date(2026, 11, 23, 8, 0, 0, 123_456_789, time.UTC)
	ce := logger.Check(zapcore.WarnLevel, "order_received")
	ce.Time = ts
	ce.Write(zap.Int64("order_id", 42))
	logger.Info("second")
	waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 2 }, "two records")

	req := f.requests()[0]
	if req.Service != "svc-a" || req.Host != processHost() {
		t.Fatalf("request header = %q/%q", req.Service, req.Host)
	}
	r0, r1 := req.Records[0], req.Records[1]
	if r0.TsUs != ts.UnixMilli()*1000 {
		t.Fatalf("ts_us = %d, want millisecond precision %d", r0.TsUs, ts.UnixMilli()*1000)
	}
	if r0.Level != "warn" || r0.Msg != "order_received" || r0.Source != "ingest" {
		t.Fatalf("record = %+v", r0)
	}
	if got := string(r0.Payload); got != `{"order_id":42,"service":"svc-a"}` {
		t.Fatalf("payload = %s", got)
	}
	prefix := idPrefix
	for _, r := range []*ingestpb.Record{r0, r1} {
		if !strings.HasPrefix(r.Id, prefix) || len(r.Id) != len(prefix)+idSeqWidth {
			t.Fatalf("id %q: want %q + %d digits", r.Id, prefix, idSeqWidth)
		}
	}
	if r0.Id >= r1.Id {
		t.Fatalf("ids out of generation order: %q !< %q", r0.Id, r1.Id)
	}
}

type countingStringer struct{ n *atomic.Int32 }

func (s countingStringer) String() string { s.n.Add(1); return "s" }

type plainStruct struct {
	A int
	B string
	c bool
}

type objMarshaler struct{ X int }

func (o objMarshaler) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddInt("x", o.X)
	return nil
}

type panickyErr struct{}

func (*panickyErr) Error() string { panic("boom") }

// TestLogStorePayloadMatchesRedisHook pins the payload bytes to what the Redis
// stream hook produced for the same fields: log pages filter on exact payload
// values, so switching sinks must not change them.
func TestLogStorePayloadMatchesRedisHook(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	fields := []zapcore.Field{
		zap.String("s", `quote " back \ html <a>&amp; ctl `+"\x01\n\t\b\f"+` uni 中文 `+" "+` bad `+"\xff"),
		zap.Int("i", -7),
		zap.Int64("i64", math.MaxInt64),
		zap.Uint64("u64", math.MaxUint64),
		zap.Uint8("u8", 200),
		zap.Bool("t", true),
		zap.Bool("f", false),
		zap.Duration("d", 1500*time.Millisecond),
		zap.Float64("f64", 3.25),
		zap.Float64("f64tiny", 1e-9),
		zap.Float64("f64huge", 1e22),
		zap.Float64("f64neg0", math.Copysign(0, -1)),
		zap.Float32("f32", 0.1),
		zap.Time("tm", time.Date(2026, 11, 23, 8, 0, 0, 123_000_000, loc)),
		zap.NamedError("err", errors.New("disk <full>")),
		zap.Stringer("str", countingStringer{new(atomic.Int32)}),
		zap.Any("struct", plainStruct{A: 1, B: "b"}),
		zap.Any("map", map[string]any{"k": []int{1, 2}}),
		zap.Any("nilptr", (*plainStruct)(nil)),
		zap.ByteString("bs", []byte("raw")),
		zap.Binary("bin", []byte{0, 1, 2}),
		zap.Complex128("c", complex(1, 2)),
		zap.Object("obj", objMarshaler{X: 3}),
		zap.Uintptr("ptr", 0xdead),
	}
	legacy := func(fs []zapcore.Field) string {
		rc := &RedisStreamCore{BaseCore: &BaseCore{}}
		m := map[string]any{}
		for _, f := range fs {
			m[f.Key] = rc.getPayloadField(f)
		}
		b, err := json.Marshal(m)
		if err != nil {
			return string(encodedEncodeError)
		}
		return string(b)
	}
	encode := func(fs []zapcore.Field) string {
		sc := &encodeScratch{}
		merged, _ := mergeFields(sc, fs, nil, nil, nil)
		b, ok := appendPayload(nil, merged)
		if !ok {
			return string(encodedEncodeError)
		}
		return string(b)
	}

	if got, want := encode(fields), legacy(fields); got != want {
		t.Fatalf("payload drifted from the Redis hook\n got: %s\nwant: %s", got, want)
	}
	for _, f := range fields {
		one := []zapcore.Field{f}
		if got, want := encode(one), legacy(one); got != want {
			t.Errorf("%s: got %s, want %s", f.Key, got, want)
		}
	}
	for name, f := range map[string]zapcore.Field{
		"NaN":         zap.Float64("nan", math.NaN()),
		"Inf":         zap.Float64("inf", math.Inf(1)),
		"year 10000":  zap.Time("y", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)),
		"panic error": zap.NamedError("pe", &panickyErr{}),
	} {
		one := []zapcore.Field{f, zap.String("other", "v")}
		got := encode(one)
		var want string
		func() {
			defer func() {
				if recover() != nil {
					want = `{"other":"v","pe":"boom"}` // the Redis hook crashed here; we recover
				}
			}()
			want = legacy(one)
		}()
		if got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}

func TestLogStoreFieldPrecedenceAndFilter(t *testing.T) {
	f, addr := startFakeIngest(t)
	cfg := LogStoreConfig{Endpoint: addr, FlushMs: 60_000}
	cfg.Filter = []string{"password"}
	cfg.Fields = map[string]string{"env": "dev"}
	logger := zap.New(newTestLogStoreCore(t, cfg)).With(zap.String("k", "with"), zap.String("source", "s1"))
	logger.Error("m",
		zap.String("k", "call"),     // With wins over call-site, as in BaseCore
		zap.String("env", "call"),   // configured fields win
		zap.String("password", "x"), // filtered
		zap.String("dup", "first"), zap.String("dup", "last"),
		zap.Skip(),
	)
	waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 1 }, "record")
	r := f.records()[0]
	if got, want := string(r.Payload), `{"dup":"last","env":"dev","k":"with","service":"svc-a"}`; got != want {
		t.Fatalf("payload = %s, want %s", got, want)
	}
	if r.Source != "s1" {
		t.Fatalf("source = %q", r.Source)
	}
}

func TestLogStoreTruncatesLargePayload(t *testing.T) {
	f, addr := startFakeIngest(t)
	logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, MaxPayloadBytes: 64}))
	logger.Error("m", zap.String("big", strings.Repeat("y", 100)))
	waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 1 }, "record")
	if got := string(f.records()[0].Payload); got != `{"_truncated":true}` {
		t.Fatalf("payload = %s", got)
	}
}

func TestLogStoreBurstBucket(t *testing.T) {
	b := newBurstTokenBucket(10, 10*logStoreBurstSeconds)
	admitted := 0
	for i := 0; i < 5000; i++ {
		if b.allow() {
			admitted++
		}
	}
	if admitted != 3000 {
		t.Fatalf("burst admitted %d, want the full 300 s of budget = 3000", admitted)
	}
	// Sustained excess converges to qps: 0.5 s later only ~5 more.
	b.lastRefill.Add(-int64(500 * time.Millisecond))
	more := 0
	for i := 0; i < 100; i++ {
		if b.allow() {
			more++
		}
	}
	if more < 4 || more > 6 {
		t.Fatalf("after 0.5 s at 10/s admitted %d, want ~5", more)
	}
	if !newBurstTokenBucket(-1, 0).allow() {
		t.Fatal("qps < 0 must be unlimited")
	}

	// Frequent callers must still get the full rate: the refill remainder is kept.
	c := newBurstTokenBucket(1000, 1000)
	for c.allow() {
	}
	got := 0
	start := time.Now()
	for time.Since(start) < 500*time.Millisecond {
		if c.allow() {
			got++
		}
	}
	if got < 480 || got > 520 {
		t.Fatalf("hammered at 1000/s for 0.5 s admitted %d, want ~500", got)
	}
}

func TestLogStoreLevelsHaveOwnBuckets(t *testing.T) {
	_, addr := startFakeIngest(t)
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, QPS: 1, FlushMs: 60_000})
	logger := zap.New(core)
	for i := 0; i < logStoreBurstSeconds+50; i++ {
		logger.Info("flood")
	}
	logger.Warn("w")
	logger.Error("e")
	got := core.DropStats()
	if got.Rate.Info != 50 || got.Rate.Warn != 0 || got.Rate.Error != 0 {
		t.Fatalf("rate drops = %+v; info flood must not eat warn / error budget", got.Rate)
	}
}

func TestLogStoreQueueFullDropsBeforeEncoding(t *testing.T) {
	f, addr := startFakeIngest(t)
	release := make(chan struct{})
	f.reply = func(int, *ingestpb.AppendRequest) error { <-release; return nil }
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, BatchSize: 1, SendTimeoutMs: 5000, CoreConfig: CoreConfig{QueueLength: 1}})
	logger := zap.New(core)
	logger.Info("in flight") // the sender blocks in Append
	waitFor(t, 2*time.Second, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.attempts == 1 }, "append in flight")
	logger.Info("queued") // fills the one-slot queue
	var calls atomic.Int32
	logger.Info("dropped", zap.Stringer("s", countingStringer{&calls}))
	close(release)
	if calls.Load() != 0 {
		t.Fatal("a dropped entry was encoded")
	}
	if got := core.DropStats().Queue.Info; got != 1 {
		t.Fatalf("queue drops = %d, want 1", got)
	}
}

func TestLogStoreRetriesUntilDelivered(t *testing.T) {
	f, addr := startFakeIngest(t)
	f.reply = func(attempt int, _ *ingestpb.AppendRequest) error {
		if attempt <= 3 {
			return status.Error(codes.Unavailable, "down")
		}
		return nil
	}
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 60_000})
	logger := zap.New(core)
	logger.Error("first")
	time.Sleep(150 * time.Millisecond) // first batch now backing off
	logger.Error("second")
	waitFor(t, 5*time.Second, func() bool { return len(f.records()) == 2 }, "both records after recovery")

	recs := f.records()
	if recs[0].Msg != "first" || recs[1].Msg != "second" {
		t.Fatalf("order = %q, %q; batches behind a failing one must keep their place", recs[0].Msg, recs[1].Msg)
	}
	if got := core.SendStats().Retries; got != 3 {
		t.Fatalf("retries = %d, want 3 (one per failed attempt)", got)
	}
	if d := core.DropStats(); d.Total() != 0 {
		t.Fatalf("drops = %+v", d)
	}
}

func TestLogStoreRetryKeepsIDs(t *testing.T) {
	f, addr := startFakeIngest(t)
	var firstIDs []string
	f.reply = func(attempt int, req *ingestpb.AppendRequest) error {
		if attempt == 1 {
			for _, r := range req.Records {
				firstIDs = append(firstIDs, r.Id)
			}
			return status.Error(codes.DeadlineExceeded, "slow")
		}
		return nil
	}
	logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr}))
	logger.Error("x")
	waitFor(t, 3*time.Second, func() bool { return len(f.records()) == 1 }, "retried record")
	if got := f.records()[0].Id; len(firstIDs) != 1 || got != firstIDs[0] {
		t.Fatalf("id changed across retry: %v → %q", firstIDs, got)
	}
}

func TestLogStoreRetryBufferOverflowDropsOldest(t *testing.T) {
	f, addr := startFakeIngest(t)
	var down atomic.Bool
	down.Store(true)
	f.reply = func(int, *ingestpb.AppendRequest) error {
		if down.Load() {
			return status.Error(codes.ResourceExhausted, "full")
		}
		return nil
	}
	pad := strings.Repeat("p", 300)
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, BatchSize: 1, BatchBytes: 1024, RetryBufferBytes: 1024})
	logger := zap.New(core)
	for i := 0; i < 6; i++ {
		logger.Info(fmt.Sprintf("m%d", i), zap.String("pad", pad))
	}
	waitFor(t, 2*time.Second, func() bool { return core.DropStats().Overflow.Info > 0 }, "overflow")
	down.Store(false)
	waitFor(t, 8*time.Second, func() bool { return len(f.records()) > 0 && core.SendStats().RetryBufferBytes == 0 }, "drain")
	recs := f.records()
	if recs[len(recs)-1].Msg != "m5" {
		t.Fatalf("newest entry lost; got %v", recs)
	}
	if recs[0].Msg == "m0" {
		t.Fatal("oldest entry survived a full buffer")
	}
	if got, want := int(core.DropStats().Overflow.Info)+len(recs), 6; got != want {
		t.Fatalf("delivered %d + overflow %d != %d logged", len(recs), core.DropStats().Overflow.Info, want)
	}
}

func TestLogStorePermanentErrorDropsBatch(t *testing.T) {
	f, addr := startFakeIngest(t)
	f.reply = func(attempt int, _ *ingestpb.AppendRequest) error {
		if attempt == 1 {
			return status.Error(codes.InvalidArgument, "bad")
		}
		return nil
	}
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr})
	logger := zap.New(core)
	logger.Error("rejected")
	waitFor(t, 2*time.Second, func() bool { return core.DropStats().SendError.Error == 1 }, "send_error")
	logger.Error("next")
	waitFor(t, 2*time.Second, func() bool { return len(f.records()) == 1 }, "next record")
	if core.SendStats().Retries != 0 {
		t.Fatal("INVALID_ARGUMENT must not be retried")
	}
}

func TestLogStoreOversizeEntryDropped(t *testing.T) {
	_, addr := startFakeIngest(t)
	// Messages are capped, so only a payload allowed past max_payload_bytes can
	// still outgrow a request.
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, MaxPayloadBytes: 2 * ingestpb.MaxRequestBytes})
	zap.New(core).Info("m", zap.String("blob", strings.Repeat("x", ingestpb.MaxRequestBytes)))
	if got := core.DropStats().SendError.Info; got != 1 {
		t.Fatalf("send_error = %d, want 1", got)
	}
}

func TestFlushLogStoresDeliversQueued(t *testing.T) {
	f, addr := startFakeIngest(t)
	logger := zap.New(newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 60_000}))
	for i := 0; i < 10; i++ {
		logger.Info("pending")
	}
	if err := FlushLogStores(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	if got := len(f.records()); got != 10 {
		t.Fatalf("delivered %d, want 10", got)
	}
}

func TestFlushLogStoresGivesUpAndCountsOverflow(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close() // nothing listens: every attempt is UNAVAILABLE
	core := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, FlushMs: 60_000})
	logger := zap.New(core)
	for i := 0; i < 4; i++ {
		logger.Info("doomed")
	}
	start := time.Now()
	if err := FlushLogStores(300 * time.Millisecond); err == nil {
		t.Fatal("want an error for undelivered entries")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("flush took %s", d)
	}
	if got := core.DropStats().Overflow.Info; got != 4 {
		t.Fatalf("overflow = %d, want 4", got)
	}
}

func TestNewLogStoreCoreValidation(t *testing.T) {
	ok := LogStoreConfig{Endpoint: "127.0.0.1:1"}
	for name, mut := range map[string]func(*LogStoreConfig){
		"no endpoint":           func(c *LogStoreConfig) { c.Endpoint = "" },
		"negative batch_size":   func(c *LogStoreConfig) { c.BatchSize = -1 },
		"negative flush_ms":     func(c *LogStoreConfig) { c.FlushMs = -1 },
		"batch_bytes over 4MiB": func(c *LogStoreConfig) { c.BatchBytes = ingestpb.MaxRequestBytes + 1 },
		"queue below batch":     func(c *LogStoreConfig) { c.QueueLength = 10; c.BatchSize = 20 },
		"retry below batch":     func(c *LogStoreConfig) { c.RetryBufferBytes = 100; c.BatchBytes = 200 },
	} {
		c := ok
		mut(&c)
		if _, err := NewLogStoreCore(&c, map[string]string{"service": "s"}); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := NewLogStoreCore(&ok, nil); err == nil {
		t.Error("missing service: want error")
	}
	c := ok
	c.QPS = -1
	core, err := NewLogStoreCore(&c, map[string]string{"service": "s"})
	if err != nil {
		t.Fatalf("qps < 0 is allowed: %v", err)
	}
	_ = core.Close()
	if ok.QPS != 0 || ok.BatchSize != 0 {
		t.Fatal("defaults must not be written back into the caller's config")
	}
}

// BenchmarkLogStoreWrite is the caller-side cost of one order-trail entry
// (11 fields): bucket, encode, enqueue. The sender runs against a no-op server.
func BenchmarkLogStoreWrite(b *testing.B) {
	_, addr := startFakeIngest(b)
	core := newTestLogStoreCore(b, LogStoreConfig{Endpoint: addr, QPS: -1})
	logger := zap.New(core).With(zap.String("source", "order"))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		logger.Info("order_received", orderFields(i)...)
	}
	b.StopTimer()
	_ = FlushLogStores(5 * time.Second)
	if d := core.DropStats(); d.Queue.Total() > 0 {
		b.ReportMetric(float64(d.Queue.Total()), "queue_drops")
	}
}

func orderFields(i int) []zapcore.Field {
	return []zapcore.Field{
		zap.Int64("order_id", int64(i)),
		zap.String("taker_conn_id", "taker-67"),
		zap.String("account", "100234"),
		zap.String("symbol", "XAUUSD"),
		zap.Int64("price", 265_012_345),
		zap.Int64("volume", 100),
		zap.String("side", "buy"),
		zap.String("route", "B"),
		zap.Bool("delayed", false),
		zap.Duration("elapsed", 1234*time.Microsecond),
		zap.String("trace_id", "4bf92f3577b34da6a3ce929d0e0e4736"),
	}
}
