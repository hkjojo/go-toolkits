package hook

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// PipelineCore writes stdout and, optionally, the log-store sink through one
// background goroutine (Config.Async).
//
// On the caller goroutine: the level checks of both outputs, the sink's token
// bucket, a queue watermark check (dropped before any work), then the fields
// are merged, sorted and encoded into the system_log payload once and the
// bytes are enqueued without blocking. No lock is taken and nothing is written.
// Encoding stays on the caller on purpose: handing the structured fields over
// instead (copied and frozen) costs more CPU than the encoding it moves, and
// keeps pointer-heavy entries in the queue for the GC to scan.
//
// On the background goroutine: the same payload bytes become the log-store
// record and the field part of the stdout line, whose header (level, time,
// caller, msg) comes from the configured zap encoder and is unchanged. stdout
// is buffered with a single writer and written out when the buffer fills,
// every second, after an error-and-above entry, and on flush.
//
// When the queue is at 90% info and warn are dropped, leaving the rest for
// error and above; a full queue drops errors too. Drops are counted per output
// (StdoutDropStats; the sink's Queue reason). Panic and fatal entries are
// delivered before Write returns.
type PipelineCore struct {
	p           *pipeline
	stdoutLevel zapcore.LevelEnabler // nil = no stdout
	sinkLevel   zapcore.LevelEnabler // nil = no sink
	with        []zapcore.Field
}

// PipelineConfig configures NewPipelineCore.
type PipelineConfig struct {
	// Stdout receives the stdout lines; nil = no stdout output.
	Stdout      io.Writer
	StdoutLevel zapcore.LevelEnabler
	// Header renders level / time / caller / msg of a stdout line. Only the
	// zap JSON and console encoders are supported; Console says which.
	Header  zapcore.Encoder
	Console bool
	// BufferSize is the stdout write-out threshold in bytes (<=0: 256 KiB).
	BufferSize int
	// QueueLength bounds the entries waiting for the background goroutine
	// (<=0: 32768).
	QueueLength int
	// Sink, when set, receives the records instead of being teed: the
	// pipeline uses its level, budget, fields and filters, and hands it the
	// encoded records. Do not also add Sink to the zap tee.
	Sink *LogStoreCore
	// Fields are added to every payload when there is no Sink (the sink
	// brings its own).
	Fields map[string]string
}

const (
	defaultPipelineQueueLength = 32768
	defaultPipelineBufferSize  = 256 << 10
	pipelineFlushInterval      = time.Second
	// pipelinePollInterval is how often the background goroutine wakes up to
	// take what has been queued. It does not wait on the queue itself: when it
	// keeps up, every enqueue would wake it from the queue, and the wake-up
	// costs more than encoding the entry. Errors and a quarter-full queue
	// kick it early.
	pipelinePollInterval = 2 * time.Millisecond
)

type pipeline struct {
	q       chan *pipelineItem
	kick    chan struct{}
	flushCh chan chan struct{}

	out     io.Writer
	header  zapcore.Encoder
	console bool
	bufSize int
	buf     []byte

	sink    *logStoreSink
	conf    []zapcore.Field
	filters map[string]bool
}

type pipelineItem struct {
	ent     zapcore.Entry
	payload []byte // owned; nil when the fields could not be encoded
	source  string
	stdout  bool
	sink    bool
}

var pipelineItemPool = sync.Pool{New: func() any { return &pipelineItem{} }}

// NewPipelineCore builds the core and starts its goroutine.
func NewPipelineCore(cfg PipelineConfig) (*PipelineCore, error) {
	if cfg.Stdout != nil && cfg.Header == nil {
		return nil, errors.New("pipeline core: Header encoder is required with Stdout")
	}
	if cfg.Stdout == nil && cfg.Sink == nil {
		return nil, errors.New("pipeline core: neither Stdout nor Sink is set")
	}
	n := cfg.QueueLength
	if n <= 0 {
		n = defaultPipelineQueueLength
	}
	size := cfg.BufferSize
	if size <= 0 {
		size = defaultPipelineBufferSize
	}
	p := &pipeline{
		q:       make(chan *pipelineItem, n),
		kick:    make(chan struct{}, 1),
		flushCh: make(chan chan struct{}),
		out:     cfg.Stdout,
		header:  cfg.Header,
		console: cfg.Console,
		bufSize: size,
		buf:     make([]byte, 0, size+4096),
	}
	c := &PipelineCore{p: p}
	if cfg.Stdout != nil {
		c.stdoutLevel = cfg.StdoutLevel
		if c.stdoutLevel == nil {
			c.stdoutLevel = zapcore.InfoLevel
		}
	}
	if cfg.Sink != nil && !cfg.Sink.sink.cfg.Off {
		p.sink = cfg.Sink.sink
		p.conf = p.sink.conf
		p.filters = p.sink.filters
		c.sinkLevel = cfg.Sink.LevelEnabler
	} else {
		for k, v := range cfg.Fields {
			p.conf = append(p.conf, zap.String(k, v))
		}
	}
	registerPipeline(p)
	go p.run()
	return c, nil
}

// Enabled implements zapcore.LevelEnabler.
func (c *PipelineCore) Enabled(lvl zapcore.Level) bool {
	return c.stdoutEnabled(lvl) || c.sinkEnabled(lvl)
}

func (c *PipelineCore) stdoutEnabled(lvl zapcore.Level) bool {
	return c.stdoutLevel != nil && c.stdoutLevel.Enabled(lvl)
}

func (c *PipelineCore) sinkEnabled(lvl zapcore.Level) bool {
	return c.sinkLevel != nil && c.sinkLevel.Enabled(lvl)
}

// With implements zapcore.Core.
func (c *PipelineCore) With(fields []zapcore.Field) zapcore.Core {
	with := make([]zapcore.Field, 0, len(c.with)+len(fields))
	with = append(with, c.with...)
	with = append(with, fields...)
	return &PipelineCore{p: c.p, stdoutLevel: c.stdoutLevel, sinkLevel: c.sinkLevel, with: with}
}

// Check implements zapcore.Core.
func (c *PipelineCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

// Write implements zapcore.Core. It never blocks below panic level.
func (c *PipelineCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	p := c.p
	t := tierOf(ent.Level)
	toStdout := c.stdoutEnabled(ent.Level)
	toSink := c.sinkEnabled(ent.Level)
	if toSink && !p.sink.buckets[t].allow() {
		p.sink.recordDrop(dropRate, t, 1)
		toSink = false
	}
	if !toStdout && !toSink {
		return nil
	}
	if n := len(p.q); n >= cap(p.q) || (ent.Level < zapcore.ErrorLevel && n >= cap(p.q)/10*9) {
		p.drop(ent, t, toStdout, toSink)
		return nil
	}
	// Encode here, once: the entry then holds no reference to the caller's
	// values, and only bytes cross to the background goroutine.
	sc := encodeScratchPool.Get().(*encodeScratch)
	buf, source, ok := encodePayload(sc, fields, c.with, p.conf, p.filters)
	it := pipelineItemPool.Get().(*pipelineItem)
	it.ent = ent
	it.payload = nil
	if ok {
		it.payload = bytes.Clone(buf)
	}
	sc.release(buf)
	it.source = source
	it.stdout, it.sink = toStdout, toSink
	select {
	case p.q <- it:
	default:
		p.drop(ent, t, toStdout, toSink)
		it.release()
		return nil
	}
	if ent.Level > zapcore.ErrorLevel {
		return c.Sync()
	}
	if ent.Level >= zapcore.ErrorLevel || len(p.q) >= cap(p.q)/4 {
		select {
		case p.kick <- struct{}{}:
		default:
		}
	}
	return nil
}

// Sync implements zapcore.Core: everything enqueued so far is written to
// stdout and handed to the sink, then the sink delivers what it holds (both
// bounded by DefaultLogStoreFlushTimeout).
func (c *PipelineCore) Sync() error {
	if !c.p.drain(DefaultLogStoreFlushTimeout) {
		return fmt.Errorf("log pipeline: not drained within %s", DefaultLogStoreFlushTimeout)
	}
	if c.p.sink != nil {
		if left := c.p.sink.flush(DefaultLogStoreFlushTimeout, false); left != 0 {
			return fmt.Errorf("log store: %d entries not delivered within %s", left, DefaultLogStoreFlushTimeout)
		}
	}
	return nil
}

func (it *pipelineItem) release() {
	*it = pipelineItem{}
	pipelineItemPool.Put(it)
}

func (p *pipeline) drop(ent zapcore.Entry, t levelTier, toStdout, toSink bool) {
	if toStdout {
		stdoutDrops[t].Add(1)
		if n, ok := stdoutQueueFullReport.hit(); ok {
			fmt.Fprintf(os.Stderr, "[log] log pipeline queue full, stdout entry dropped (level=%s msg=%q queue_len=%d dropped_total=%d)\n",
				ent.Level, clipMsg(ent.Message), len(p.q), n)
		}
	}
	if toSink {
		p.sink.dropQueueFull(ent, t)
	}
}

// drain asks the background goroutine to process everything enqueued so far
// and write stdout out. false = it did not answer within timeout.
func (p *pipeline) drain(timeout time.Duration) bool {
	done := make(chan struct{})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case p.flushCh <- done:
	case <-timer.C:
		return false
	}
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (p *pipeline) run() {
	poll := time.NewTicker(pipelinePollInterval)
	defer poll.Stop()
	lastOut := time.Now()
	for {
		var done chan struct{}
		select {
		case <-poll.C:
		case <-p.kick:
		case done = <-p.flushCh:
		}
		urgent := false
		// Take what is queued now (a flush request covers exactly that), in
		// chunks so a long queue does not hold stdout back.
		for n := len(p.q); n > 0; n-- {
			urgent = p.process(<-p.q) || urgent
			if len(p.buf) >= p.bufSize {
				p.writeOut()
				lastOut = time.Now()
			}
		}
		if done != nil || urgent || time.Since(lastOut) >= pipelineFlushInterval {
			p.writeOut()
			lastOut = time.Now()
		}
		if done != nil {
			close(done)
		}
	}
}

// process routes one encoded entry; true = it should be written out now
// (error and above).
func (p *pipeline) process(it *pipelineItem) bool {
	ent := it.ent
	payload := it.payload
	if it.sink {
		t := tierOf(ent.Level)
		sp := payload // the record takes ownership
		switch {
		case payload == nil:
			sp = encodedEncodeError
		case len(payload) > p.sink.cfg.MaxPayloadBytes:
			sp = encodedTruncated
		}
		if q, fits := p.sink.record(ent, it.source, sp); fits {
			p.sink.enqueue(ent, t, q)
		} else {
			p.sink.dropOversize(ent, t)
		}
	}
	urgent := false
	if it.stdout {
		if payload == nil {
			payload = encodedEncodeError
		}
		p.appendLine(ent, it.source, payload)
		urgent = ent.Level >= zapcore.ErrorLevel
	}
	it.release()
	return urgent
}

// appendLine renders the header with the configured encoder and splices the
// payload in as the field part.
func (p *pipeline) appendLine(ent zapcore.Entry, source string, payload []byte) {
	hb, err := p.header.EncodeEntry(ent, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[log] log pipeline: header encode failed: %v\n", err)
		return
	}
	h := bytes.TrimRight(hb.Bytes(), "\r\n")
	nl := hb.Bytes()[len(h):]
	hasFields := len(payload) > 2 || source != ""
	switch {
	case !hasFields:
		p.buf = append(p.buf, h...)
	case p.console:
		p.buf = append(p.buf, h...)
		p.buf = append(p.buf, '\t', '{')
		p.buf = appendFieldList(p.buf, source, payload)
		p.buf = append(p.buf, '}')
	default:
		// h ends with '}': reopen the object.
		p.buf = append(p.buf, h[:len(h)-1]...)
		p.buf = append(p.buf, ',')
		p.buf = appendFieldList(p.buf, source, payload)
		p.buf = append(p.buf, '}')
	}
	p.buf = append(p.buf, nl...)
	hb.Free()
}

// appendFieldList writes "source":…,<payload fields> without the braces.
func appendFieldList(dst []byte, source string, payload []byte) []byte {
	if source != "" {
		dst = appendJSONString(dst, "source")
		dst = append(dst, ':')
		dst = appendJSONString(dst, source)
		if len(payload) > 2 {
			dst = append(dst, ',')
		}
	}
	if len(payload) > 2 {
		dst = append(dst, payload[1:len(payload)-1]...)
	}
	return dst
}

func (p *pipeline) writeOut() {
	if len(p.buf) == 0 || p.out == nil {
		p.buf = p.buf[:0]
		return
	}
	if _, err := p.out.Write(p.buf); err != nil {
		if n, ok := stdoutWriteErrReport.hit(); ok {
			fmt.Fprintf(os.Stderr, "[log] log pipeline: stdout write failed: %v (failures_total=%d)\n", err, n)
		}
	}
	if cap(p.buf) > 4*(p.bufSize+4096) {
		p.buf = make([]byte, 0, p.bufSize+4096)
	} else {
		p.buf = p.buf[:0]
	}
}

var (
	stdoutDrops           [tierCount]atomic.Uint64
	stdoutQueueFullReport everyN
	stdoutWriteErrReport  everyN

	pipelines struct {
		mu   sync.Mutex
		list []*pipeline
	}
)

// StdoutDropStats returns the stdout entries every pipeline core of the
// process dropped because its queue was full, by level. Backs the
// log_stdout_dropped_total metric.
func StdoutDropStats() LevelCounts {
	return LevelCounts{
		Info:  stdoutDrops[tierInfo].Load(),
		Warn:  stdoutDrops[tierWarn].Load(),
		Error: stdoutDrops[tierError].Load(),
	}
}

func registerPipeline(p *pipeline) {
	pipelines.mu.Lock()
	pipelines.list = append(pipelines.list, p)
	pipelines.mu.Unlock()
}

// DrainPipelines makes every pipeline core of the process write out to stdout
// and hand to its sink what has been enqueued so far, waiting at most timeout
// in total. FlushStdout and FlushLogStores call it first.
func DrainPipelines(timeout time.Duration) error {
	pipelines.mu.Lock()
	list := append([]*pipeline(nil), pipelines.list...)
	pipelines.mu.Unlock()
	deadline := time.Now().Add(timeout)
	stuck := 0
	for _, p := range list {
		if !p.drain(time.Until(deadline)) {
			stuck++
		}
	}
	if stuck != 0 {
		return fmt.Errorf("log pipeline: %d pipelines not drained within %s", stuck, timeout)
	}
	return nil
}
