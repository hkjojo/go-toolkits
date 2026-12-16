package hook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/hkjojo/go-toolkits/log/v2/ingestpb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// LogStoreConfig configures LogStoreCore, which pushes log entries to a log
// store in batches over gRPC (ingestpb.SystemLogIngest). Zero values take the
// defaults below; negative values are rejected, except QPS.
//
// The record shape is the one the Redis stream hook wrote (ts / level /
// service / source / msg / payload / host, see RedisStreamConfig), plus a
// producer-generated id; service and host travel once per request.
type LogStoreConfig struct {
	// QueueLength defaults to 65536 and must be >= BatchSize. Filter / Fields /
	// Level / Off behave as on the other hooks.
	CoreConfig `json:",inline"`

	// Endpoint is the log store's gRPC address (host:port). Required.
	Endpoint string `json:"endpoint"`
	// QPS is the budget per level class (info+debug / warn / error+): each
	// class has its own token bucket refilled QPS per second and holding
	// QPS × 300 seconds, so bursts of tens of seconds pass whole and only a
	// flood lasting minutes is held to QPS. Default 8192; < 0 disables it.
	QPS int `json:"qps"`
	// BatchSize, BatchBytes and FlushMs close a batch, whichever comes first;
	// an error-and-above entry sends what is queued at once when nothing is
	// already waiting to be sent. Defaults 1024 entries,
	// 512 KiB (serialized, at most ingestpb.MaxRequestBytes), 1000 ms.
	BatchSize  int `json:"batch_size"`
	BatchBytes int `json:"batch_bytes"`
	FlushMs    int `json:"flush_ms"`
	// SendTimeoutMs bounds one Append. Default 2000. One request is in flight
	// at a time.
	SendTimeoutMs int `json:"send_timeout_ms"`
	// RetryBufferBytes caps the batches waiting to be (re)sent while the log
	// store is unreachable or overloaded, counted as approximate memory
	// (serialized size plus a per-record overhead); when full the oldest batch
	// is dropped. Default 64 MiB, at least BatchBytes.
	RetryBufferBytes int `json:"retry_buffer_bytes"`
	// MaxPayloadBytes replaces a larger payload with {"_truncated":true}.
	// Default 4096.
	MaxPayloadBytes int `json:"max_payload_bytes"`
}

const (
	defaultLogStoreQPS              = 8192
	logStoreBurstSeconds            = 300
	defaultLogStoreQueueLength      = 65536
	defaultLogStoreBatchSize        = 1024
	defaultLogStoreBatchBytes       = 512 << 10
	defaultLogStoreFlushMs          = 1000
	defaultLogStoreSendTimeoutMs    = 2000
	defaultLogStoreRetryBufferBytes = 64 << 20
	defaultLogStoreMaxPayloadBytes  = 4096

	logStoreBackoffMin = 100 * time.Millisecond
	logStoreBackoffMax = 5 * time.Second

	// MaxLogStoreMsgBytes caps a message; a longer one keeps its first
	// MaxLogStoreMsgBytes bytes (on a UTF-8 boundary) plus logStoreMsgTruncated.
	// Messages are meant to be short event names; this only bites on text a
	// framework dumped into the message, and keeps one entry from costing
	// megabytes in the queue, on the wire and in the log store's buffer.
	MaxLogStoreMsgBytes  = 4096
	logStoreMsgTruncated = "…[truncated]"

	// logStoreRecordOverhead approximates the heap a pending record holds beyond
	// its serialized size (the Record struct, string headers, allocator
	// rounding), so retry_buffer_bytes bounds memory rather than wire bytes.
	logStoreRecordOverhead = 192

	// Keepalive pings find a dead connection (peer gone without a RST), which
	// a deadline alone does not: every retry would reuse the dead connection.
	// The server must permit pings this often without active streams.
	logStoreKeepaliveTime    = 30 * time.Second
	logStoreKeepaliveTimeout = 10 * time.Second

	// idSeqWidth zero-pads the id sequence so that ids generated in the same
	// millisecond sort as strings in generation order.
	idSeqWidth = 12

	// DefaultLogStoreFlushTimeout is how long Sync (and FlushLogStore at exit)
	// waits for queued entries to be delivered.
	DefaultLogStoreFlushTimeout = 2 * time.Second
)

// withLogStoreDefaults returns a validated copy with defaults applied.
func withLogStoreDefaults(in *LogStoreConfig) (LogStoreConfig, error) {
	if in == nil {
		return LogStoreConfig{}, errors.New("log store core: nil config")
	}
	cfg := *in
	if cfg.Endpoint == "" {
		return cfg, errors.New("log store core: endpoint is required")
	}
	for name, v := range map[string]int{
		"batch_size": cfg.BatchSize, "batch_bytes": cfg.BatchBytes, "flush_ms": cfg.FlushMs,
		"send_timeout_ms": cfg.SendTimeoutMs, "retry_buffer_bytes": cfg.RetryBufferBytes,
		"max_payload_bytes": cfg.MaxPayloadBytes,
	} {
		if v < 0 {
			return cfg, fmt.Errorf("log store core: %s must be >= 0 (0 = default), got %d", name, v)
		}
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&cfg.QPS, defaultLogStoreQPS)
	def(&cfg.BatchSize, defaultLogStoreBatchSize)
	def(&cfg.BatchBytes, defaultLogStoreBatchBytes)
	def(&cfg.FlushMs, defaultLogStoreFlushMs)
	def(&cfg.SendTimeoutMs, defaultLogStoreSendTimeoutMs)
	def(&cfg.RetryBufferBytes, defaultLogStoreRetryBufferBytes)
	def(&cfg.MaxPayloadBytes, defaultLogStoreMaxPayloadBytes)
	if cfg.QueueLength == 0 {
		cfg.QueueLength = defaultLogStoreQueueLength
	}
	if cfg.BatchBytes > ingestpb.MaxRequestBytes {
		return cfg, fmt.Errorf("log store core: batch_bytes must be <= %d, got %d", ingestpb.MaxRequestBytes, cfg.BatchBytes)
	}
	if int(cfg.QueueLength) < cfg.BatchSize {
		return cfg, fmt.Errorf("log store core: queue_length (%d) must be >= batch_size (%d)", cfg.QueueLength, cfg.BatchSize)
	}
	if cfg.RetryBufferBytes < cfg.BatchBytes {
		return cfg, fmt.Errorf("log store core: retry_buffer_bytes (%d) must be >= batch_bytes (%d)", cfg.RetryBufferBytes, cfg.BatchBytes)
	}
	return cfg, nil
}

// LogStoreCore is a zapcore.Core that pushes entries to a log store.
//
// On the caller goroutine: level check, the level class's token bucket (over
// budget = dropped before any work), a queue-full check (full = dropped before
// encoding), encoding into an ingestpb.Record (the record holds no reference to
// the caller's values), a non-blocking enqueue. A background goroutine batches
// the queue and sends one Append at a time; a failed batch (unreachable,
// timeout, RESOURCE_EXHAUSTED) stays at the head of the retry buffer and is
// resent with backoff 100 ms → 5 s, each retry counted, while new batches queue
// behind it. Other errors drop the batch. Every drop is counted by reason and
// level — see DropStats and LogStoreSendStats.
//
// Entries at panic level and above are delivered (bounded by
// DefaultLogStoreFlushTimeout) before Write returns, since the process is
// about to unwind or exit. Call FlushLogStores before a normal exit.
type LogStoreCore struct {
	zapcore.LevelEnabler
	sink *logStoreSink
	with []zapcore.Field
}

// NewLogStoreCore builds the core and starts its sender. fields (normally
// Config.Fields) are merged with cfg.Fields and added to every payload, as on
// the other hooks; fields["service"] names the process and is required.
func NewLogStoreCore(cfg *LogStoreConfig, fields map[string]string) (*LogStoreCore, error) {
	c, err := withLogStoreDefaults(cfg)
	if err != nil {
		return nil, err
	}
	merged := CombineFields(fields, c.Fields)
	service := validUTF8(merged["service"])
	if service == "" {
		return nil, errors.New("log store core: fields.service is required (it names the producing service)")
	}
	conn, err := grpc.NewClient(c.Endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                logStoreKeepaliveTime,
			Timeout:             logStoreKeepaliveTimeout,
			PermitWithoutStream: true,
		}),
		// gRPC's default reconnect backoff grows to 120 s: after a log store
		// restart, producers would keep failing fast for up to two minutes
		// while their retry buffers fill. Keep it within the sender's own
		// backoff range.
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  logStoreBackoffMin,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   logStoreBackoffMax,
			},
			MinConnectTimeout: time.Duration(c.SendTimeoutMs) * time.Millisecond,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("log store core: %w", err)
	}

	conf := make([]zapcore.Field, 0, len(merged))
	for k, v := range merged {
		conf = append(conf, zap.String(k, v))
	}
	host := processHost()
	header := proto.Size(&ingestpb.AppendRequest{Service: service, Host: host})
	burst := c.QPS * logStoreBurstSeconds
	s := &logStoreSink{
		cfg:            c,
		service:        service,
		host:           host,
		conf:           conf,
		filters:        getfilters(c.Filter),
		maxRecordBytes: ingestpb.MaxRequestBytes - header,
		batchBytes:     c.BatchBytes - header,
		queue:          make(chan queuedRecord, c.QueueLength),
		kick:           make(chan struct{}, 1),
		flushCh:        make(chan *flushRequest),
		stopCh:         make(chan struct{}),
		stopped:        make(chan struct{}),
		conn:           conn,
		client:         ingestpb.NewSystemLogIngestClient(conn),
		buckets: [tierCount]*tokenBucket{
			tierInfo:  newBurstTokenBucket(c.QPS, burst),
			tierWarn:  newBurstTokenBucket(c.QPS, burst),
			tierError: newBurstTokenBucket(c.QPS, burst),
		},
	}
	registerLogStoreSink(s)
	go newLogStoreSender(s).run()

	return &LogStoreCore{
		LevelEnabler: zap.NewAtomicLevelAt(ParseLevel(c.Level)),
		sink:         s,
	}, nil
}

// With implements zapcore.Core.
func (c *LogStoreCore) With(fields []zapcore.Field) zapcore.Core {
	with := make([]zapcore.Field, 0, len(c.with)+len(fields))
	with = append(with, c.with...)
	with = append(with, fields...)
	return &LogStoreCore{LevelEnabler: c.LevelEnabler, sink: c.sink, with: with}
}

// Check implements zapcore.Core.
func (c *LogStoreCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.sink.cfg.Off {
		return ce
	}
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

// Write implements zapcore.Core. It never blocks below panic level.
func (c *LogStoreCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	s := c.sink
	t := tierOf(ent.Level)
	if !s.buckets[t].allow() {
		s.recordDrop(dropRate, t, 1)
		return nil
	}
	if len(s.queue) >= cap(s.queue) {
		s.dropQueueFull(ent, t)
		return nil
	}
	q, fits := s.encode(ent, fields, c.with)
	if !fits {
		s.dropOversize(ent, t)
		return nil
	}
	if !s.enqueue(ent, t, q) {
		return nil
	}
	if ent.Level >= zapcore.PanicLevel {
		return c.Sync()
	}
	return nil
}

// Sync waits, at most DefaultLogStoreFlushTimeout, until everything queued so
// far has been delivered. Entries still undelivered stay queued.
func (c *LogStoreCore) Sync() error {
	if left := c.sink.flush(DefaultLogStoreFlushTimeout, false); left != 0 {
		return fmt.Errorf("log store: %d entries not delivered within %s", left, DefaultLogStoreFlushTimeout)
	}
	return nil
}

// Close stops the sender without delivering what is queued and releases the
// connection. For tests and embedders that build cores by hand; a process
// exits through FlushLogStores instead.
func (c *LogStoreCore) Close() error {
	return c.sink.close()
}

// DropStats returns this core's drop counts by reason and level.
func (c *LogStoreCore) DropStats() DropCounts { return c.sink.drops.snapshot() }

// SendStats returns this core's sender counters.
func (c *LogStoreCore) SendStats() LogStoreStats {
	return LogStoreStats{Retries: c.sink.retries.Load(), RetryBufferBytes: c.sink.retryBufferBytes.Load()}
}

// LogStoreStats are the log-store sender counters.
type LogStoreStats struct {
	// Retries counts every resend of a batch that failed with a retryable error.
	Retries uint64
	// RetryBufferBytes is the size of the batches waiting to be (re)sent.
	RetryBufferBytes int64
}

// LogStoreSendStats sums the sender counters of every log-store sink in the
// process. Backs the system_log_send_retries_total and
// system_log_retry_buffer_bytes metrics.
func LogStoreSendStats() LogStoreStats {
	var out LogStoreStats
	for _, s := range logStoreSinkList() {
		out.Retries += s.retries.Load()
		out.RetryBufferBytes += s.retryBufferBytes.Load()
	}
	out.Retries += closedSinkRetries.Load()
	return out
}

// FlushLogStores delivers what every log-store sink of the process has queued,
// waiting at most timeout in total. Call it right before the process exits,
// including os.Exit paths. Entries still undelivered at the deadline are
// dropped and counted as overflow; the sinks keep working afterwards.
func FlushLogStores(timeout time.Duration) error {
	// Async pipelines hand records to their sink; move what they hold first.
	start := time.Now()
	_ = DrainPipelines(timeout)
	if timeout -= time.Since(start); timeout < 0 {
		timeout = 0
	}
	sinks := logStoreSinkList()
	left := make(chan int, len(sinks))
	for _, s := range sinks {
		go func(s *logStoreSink) { left <- s.flush(timeout, true) }(s)
	}
	total, unanswered := 0, 0
	for range sinks {
		if n := <-left; n < 0 {
			unanswered++ // the sender was stuck past the deadline; its count is unknown
		} else {
			total += n
		}
	}
	if total != 0 || unanswered != 0 {
		fmt.Fprintf(os.Stderr, "[log] log store: %d entries not delivered at exit (%d sinks did not answer)\n", total, unanswered)
		return fmt.Errorf("log store: %d entries not delivered within %s, %d sinks did not answer", total, timeout, unanswered)
	}
	return nil
}

var (
	logStoreQueueFullReport everyN
	logStoreOversizeReport  everyN
	logStoreSendErrReport   everyN
	logStoreOverflowReport  everyN

	logStoreSinks struct {
		mu   sync.Mutex
		list []*logStoreSink
	}
	// closedSinkRetries keeps Retries monotonic after a sink is closed.
	closedSinkRetries atomic.Uint64
)

func registerLogStoreSink(s *logStoreSink) {
	logStoreSinks.mu.Lock()
	logStoreSinks.list = append(logStoreSinks.list, s)
	logStoreSinks.mu.Unlock()
}

func unregisterLogStoreSink(s *logStoreSink) {
	logStoreSinks.mu.Lock()
	defer logStoreSinks.mu.Unlock()
	for i, x := range logStoreSinks.list {
		if x == s {
			logStoreSinks.list = append(logStoreSinks.list[:i], logStoreSinks.list[i+1:]...)
			closedSinkRetries.Add(s.retries.Load())
			return
		}
	}
}

func logStoreSinkList() []*logStoreSink {
	logStoreSinks.mu.Lock()
	defer logStoreSinks.mu.Unlock()
	return append([]*logStoreSink(nil), logStoreSinks.list...)
}

// Record ids: <host>-<process start unix ms>-<zero-padded sequence>, one
// counter per process however many cores exist.
var (
	idOnce   sync.Once
	idPrefix string
	idHost   string
	idSeq    atomic.Uint64
)

func initProcessID() {
	idOnce.Do(func() {
		idHost, _ = os.Hostname()
		idHost = validUTF8(idHost)
		if idHost == "" {
			idHost = "unknown"
		}
		idPrefix = idHost + "-" + strconv.FormatInt(time.Now().UnixMilli(), 10) + "-"
	})
}

func processHost() string {
	initProcessID()
	return idHost
}

func nextRecordID() string {
	initProcessID()
	var digits [20]byte
	d := strconv.AppendUint(digits[:0], idSeq.Add(1), 10)
	var b [96]byte
	out := append(b[:0], idPrefix...)
	for i := len(d); i < idSeqWidth; i++ {
		out = append(out, '0')
	}
	out = append(out, d...)
	return string(out)
}

// validUTF8 replaces invalid UTF-8 with U+FFFD, as the payload encoder does.
// Protobuf refuses to marshal a string field holding invalid UTF-8, which would
// fail the whole request and drop every entry batched with this one.
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// capMsg keeps the first MaxLogStoreMsgBytes bytes of a long message, cut on a
// rune boundary, and marks the cut.
func capMsg(m string) string {
	if len(m) <= MaxLogStoreMsgBytes {
		return m
	}
	cut := MaxLogStoreMsgBytes
	for cut > 0 && !utf8.RuneStart(m[cut]) {
		cut--
	}
	return m[:cut] + logStoreMsgTruncated
}

// clipMsg keeps stderr reports readable when a message is huge.
func clipMsg(m string) string {
	if len(m) > 200 {
		return m[:200] + "…"
	}
	return m
}

type queuedRecord struct {
	rec    *ingestpb.Record
	size   int // bytes the record adds to an AppendRequest
	tier   levelTier
	urgent bool // error and above: close the batch now
}

type logStoreSink struct {
	cfg            LogStoreConfig
	service, host  string
	conf           []zapcore.Field
	filters        map[string]bool
	maxRecordBytes int
	batchBytes     int // BatchBytes minus the request header
	buckets        [tierCount]*tokenBucket

	queue       chan queuedRecord
	queuedBytes atomic.Int64  // bytes in queue, to wake the sender on batch_bytes
	kick        chan struct{} // wakes the sender before the next tick
	flushCh     chan *flushRequest
	stopCh      chan struct{}
	stopped     chan struct{}
	stopOne     sync.Once

	conn   *grpc.ClientConn
	client ingestpb.SystemLogIngestClient

	drops            dropCounters
	retries          atomic.Uint64
	retryBufferBytes atomic.Int64
}

func (s *logStoreSink) recordDrop(r dropReason, t levelTier, n uint64) {
	s.drops.addN(r, t, n)
	processDrops.addN(r, t, n)
}

func (s *logStoreSink) dropQueueFull(ent zapcore.Entry, t levelTier) {
	s.recordDrop(dropQueue, t, 1)
	if n, ok := logStoreQueueFullReport.hit(); ok {
		fmt.Fprintf(os.Stderr, "[log] log store queue full, entry dropped (level=%s msg=%q queue_len=%d dropped_total=%d)\n",
			ent.Level, clipMsg(ent.Message), len(s.queue), n)
	}
}

// encode builds the record on the caller goroutine. fits=false: the record
// would not fit in any request.
func (s *logStoreSink) encode(ent zapcore.Entry, call, with []zapcore.Field) (q queuedRecord, fits bool) {
	sc := encodeScratchPool.Get().(*encodeScratch)
	buf, source, ok := encodePayload(sc, call, with, s.conf, s.filters)
	q, fits = s.record(ent, source, s.sinkPayload(buf, ok))
	sc.release(buf)
	return q, fits
}

// sinkPayload is what a record carries for an encoded payload: the encode
// error / truncation markers, or a copy the record owns.
func (s *logStoreSink) sinkPayload(buf []byte, ok bool) []byte {
	switch {
	case !ok:
		return encodedEncodeError
	case len(buf) > s.cfg.MaxPayloadBytes:
		return encodedTruncated
	default:
		return bytes.Clone(buf)
	}
}

// record wraps an encoded payload. fits=false: the record would not fit in
// any request.
func (s *logStoreSink) record(ent zapcore.Entry, source string, payload []byte) (q queuedRecord, fits bool) {
	rec := &ingestpb.Record{
		Id:      nextRecordID(),
		TsUs:    ent.Time.UnixMilli() * 1000,
		Level:   ent.Level.String(),
		Source:  validUTF8(source),
		Msg:     capMsg(validUTF8(ent.Message)),
		Payload: payload,
	}
	n := proto.Size(rec)
	size := protowire.SizeTag(3) + protowire.SizeBytes(n)
	if size > s.maxRecordBytes {
		return queuedRecord{}, false
	}
	return queuedRecord{rec: rec, size: size, tier: tierOf(ent.Level), urgent: ent.Level >= zapcore.ErrorLevel}, true
}

// enqueue hands a record to the sender without blocking; false = queue full,
// dropped and counted.
func (s *logStoreSink) enqueue(ent zapcore.Entry, t levelTier, q queuedRecord) bool {
	select {
	case s.queue <- q:
	default:
		s.dropQueueFull(ent, t)
		return false
	}
	if qb := s.queuedBytes.Add(int64(q.size)); q.urgent || len(s.queue) >= s.cfg.BatchSize || qb >= int64(s.batchBytes) {
		select {
		case s.kick <- struct{}{}:
		default:
		}
	}
	return true
}

func (s *logStoreSink) dropOversize(ent zapcore.Entry, t levelTier) {
	s.recordDrop(dropSendError, t, 1)
	if n, ok := logStoreOversizeReport.hit(); ok {
		fmt.Fprintf(os.Stderr, "[log] log store: entry larger than a request (%d bytes), dropped (level=%s msg=%q dropped_total=%d)\n",
			ingestpb.MaxRequestBytes, ent.Level, clipMsg(ent.Message), n)
	}
}

type flushRequest struct {
	deadline time.Time
	final    bool     // drop and count what is left at the deadline
	done     chan int // entries left undelivered
}

// flush asks the sender to deliver everything queued so far. Returns the
// number of entries left undelivered, or -1 if the sender did not answer in
// time.
func (s *logStoreSink) flush(timeout time.Duration, final bool) int {
	r := &flushRequest{deadline: time.Now().Add(timeout), final: final, done: make(chan int, 1)}
	// The sender may be inside an Append; allow for that on top of timeout.
	wait := time.NewTimer(timeout + time.Duration(s.cfg.SendTimeoutMs)*time.Millisecond)
	defer wait.Stop()
	select {
	case s.flushCh <- r:
	case <-s.stopped:
		return 0
	case <-wait.C:
		return -1
	}
	select {
	case n := <-r.done:
		return n
	case <-wait.C:
		return -1
	}
}

func (s *logStoreSink) close() error {
	s.stopOne.Do(func() {
		close(s.stopCh)
		<-s.stopped
		unregisterLogStoreSink(s)
	})
	return s.conn.Close()
}

type pendingBatch struct {
	req   *ingestpb.AppendRequest
	bytes int
	tiers [tierCount]uint64
}

func (b *pendingBatch) records() int {
	return len(b.req.Records)
}

// logStoreSender owns the batch being built and the retry buffer; only the
// sender goroutine touches it.
type logStoreSender struct {
	s           *logStoreSink
	flushEvery  time.Duration
	sendTimeout time.Duration

	batch []*ingestpb.Record
	bytes int
	tiers [tierCount]uint64
	// urgentPending: an error-and-above entry joined the batch being built.
	urgentPending bool

	fifo      []*pendingBatch // retry buffer; fifo[0] is sent next
	fifoBytes int
	backoff   time.Duration
	retryAt   time.Time
}

func newLogStoreSender(s *logStoreSink) *logStoreSender {
	return &logStoreSender{
		s:           s,
		flushEvery:  time.Duration(s.cfg.FlushMs) * time.Millisecond,
		sendTimeout: time.Duration(s.cfg.SendTimeoutMs) * time.Millisecond,
		batch:       make([]*ingestpb.Record, 0, s.cfg.BatchSize),
	}
}

// run waits on a flush_ms ticker and wakes early only when the caller kicks
// (batch_size entries or batch_bytes queued, or an error-and-above entry). Waking per entry would
// make every Write pay a goroutine wake-up.
func (w *logStoreSender) run() {
	defer close(w.s.stopped)
	tick := time.NewTicker(w.flushEvery)
	defer tick.Stop()
	retry := time.NewTimer(time.Hour)
	stopTimer(retry)
	for {
		if len(w.fifo) > 0 && !time.Now().Before(w.retryAt) {
			w.sendHead(w.sendTimeout)
			// Pick up full batches that queued during the send before sending
			// again, so a backlog in the retry buffer does not starve the queue.
			w.drainQueue()
			select {
			case <-w.s.stopCh:
				return
			case r := <-w.s.flushCh:
				w.flush(r)
			default:
			}
			continue
		}

		var retryC <-chan time.Time
		if len(w.fifo) > 0 {
			retry.Reset(time.Until(w.retryAt))
			retryC = retry.C
		}
		select {
		case <-w.s.kick:
			w.drainQueue()
		case <-tick.C:
			w.drainQueue()
			w.closeBatch()
		case <-retryC:
		case r := <-w.s.flushCh:
			w.flush(r)
		case <-w.s.stopCh:
			stopTimer(retry)
			return
		}
		stopTimer(retry)
	}
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

// drainQueue takes what is queued right now without waiting. An error-and-above
// entry closes the batch once, after the drain, so errors that queued together
// share a request; and only when nothing is waiting to be sent — while a batch
// is in flight or backing off, closing early would not deliver anything sooner.
func (w *logStoreSender) drainQueue() {
	defer func() {
		if w.urgentPending && len(w.fifo) == 0 {
			w.closeBatch()
		}
	}()
	for n := len(w.s.queue); n > 0; n-- {
		select {
		case q := <-w.s.queue:
			w.s.queuedBytes.Add(-int64(q.size))
			w.add(q)
		default:
			return
		}
	}
}

func (w *logStoreSender) add(q queuedRecord) {
	if len(w.batch) > 0 && w.bytes+q.size > w.s.batchBytes {
		w.closeBatch()
	}
	w.batch = append(w.batch, q.rec)
	w.bytes += q.size
	w.tiers[q.tier]++
	if q.urgent {
		w.urgentPending = true
	}
	if len(w.batch) >= w.s.cfg.BatchSize || w.bytes >= w.s.batchBytes {
		w.closeBatch()
	}
}

// closeBatch moves the batch being built to the tail of the retry buffer,
// dropping the oldest batches if the buffer is over its limit.
func (w *logStoreSender) closeBatch() {
	if len(w.batch) == 0 {
		return
	}
	// A full batch hands its slice over; a partial one (closed by flush_ms or
	// an error) hands over an exact-size copy and keeps the builder, so small
	// batches waiting in the retry buffer do not each pin a batch_size array.
	recs := w.batch
	if len(w.batch) < cap(w.batch) {
		recs = make([]*ingestpb.Record, len(w.batch))
		copy(recs, w.batch)
		clear(w.batch)
		w.batch = w.batch[:0]
	} else {
		w.batch = make([]*ingestpb.Record, 0, w.s.cfg.BatchSize)
	}
	b := &pendingBatch{
		req:   &ingestpb.AppendRequest{Service: w.s.service, Host: w.s.host, Records: recs},
		bytes: w.bytes + len(recs)*logStoreRecordOverhead,
		tiers: w.tiers,
	}
	w.fifo = append(w.fifo, b)
	w.fifoBytes += b.bytes
	w.bytes = 0
	w.tiers = [tierCount]uint64{}
	w.urgentPending = false

	for w.fifoBytes > w.s.cfg.RetryBufferBytes && len(w.fifo) > 1 {
		old := w.popHead()
		w.dropBatch(dropOverflow, old)
		if n, ok := logStoreOverflowReport.hit(); ok {
			fmt.Fprintf(os.Stderr, "[log] log store retry buffer full, oldest batch dropped (records=%d batches_dropped_total=%d)\n",
				old.records(), n)
		}
	}
	w.s.retryBufferBytes.Store(int64(w.fifoBytes))
}

func (w *logStoreSender) popHead() *pendingBatch {
	b := w.fifo[0]
	w.fifo[0] = nil
	w.fifo = w.fifo[1:]
	w.fifoBytes -= b.bytes
	w.s.retryBufferBytes.Store(int64(w.fifoBytes))
	return b
}

func (w *logStoreSender) dropBatch(r dropReason, b *pendingBatch) {
	for t, n := range b.tiers {
		w.s.recordDrop(r, levelTier(t), n)
	}
}

// sendHead sends fifo[0] once: delivered or permanently rejected → removed;
// retryable failure → kept, backoff extended, retry counted.
func (w *logStoreSender) sendHead(timeout time.Duration) {
	head := w.fifo[0]
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	_, err := w.s.client.Append(ctx, head.req)
	cancel()
	if err == nil {
		w.popHead()
		w.backoff = 0
		w.retryAt = time.Time{}
		return
	}
	if retryableAppend(status.Code(err)) {
		w.s.retries.Add(1)
		switch {
		case w.backoff == 0:
			w.backoff = logStoreBackoffMin
		case w.backoff < logStoreBackoffMax:
			w.backoff = min(2*w.backoff, logStoreBackoffMax)
		}
		// ±20% so producers do not retry in lockstep after a log store restart.
		w.retryAt = time.Now().Add(w.backoff - w.backoff/5 + time.Duration(rand.Int64N(int64(w.backoff)*2/5+1)))
		if n, ok := logStoreSendErrReport.hit(); ok {
			fmt.Fprintf(os.Stderr, "[log] log store append failed, will retry in %s (retry_buffer_bytes=%d failures_total=%d): %v\n",
				w.backoff, w.fifoBytes, n, err)
		}
		return
	}
	w.popHead()
	w.dropBatch(dropSendError, head)
	w.backoff = 0
	w.retryAt = time.Time{}
	if n, ok := logStoreSendErrReport.hit(); ok {
		fmt.Fprintf(os.Stderr, "[log] log store append rejected, batch dropped (records=%d failures_total=%d): %v\n",
			head.records(), n, err)
	}
}

// retryableAppend: the log store was unreachable, slow or full. Anything else
// (INVALID_ARGUMENT, UNIMPLEMENTED, INTERNAL, ...) would fail again the same
// way, and retrying it would block every batch behind it.
func retryableAppend(c codes.Code) bool {
	switch c {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted, codes.Canceled:
		return true
	}
	return false
}

func (w *logStoreSender) flush(r *flushRequest) {
	w.drainQueue()
	w.closeBatch()
	tried := false
	for len(w.fifo) > 0 {
		now := time.Now()
		if !now.Before(r.deadline) {
			break
		}
		// First attempt right away even if backing off: the caller is waiting.
		if tried && now.Before(w.retryAt) {
			t := time.NewTimer(min(w.retryAt.Sub(now), r.deadline.Sub(now)))
			select {
			case <-t.C:
			case <-w.s.stopCh:
				t.Stop()
				r.deadline = now // stop waiting; count what is left below
			}
			continue
		}
		tried = true
		w.sendHead(min(w.sendTimeout, r.deadline.Sub(now)))
	}
	left := 0
	for _, b := range w.fifo {
		left += b.records()
	}
	if r.final {
		for len(w.fifo) > 0 {
			w.dropBatch(dropOverflow, w.popHead())
		}
	}
	r.done <- left
}
