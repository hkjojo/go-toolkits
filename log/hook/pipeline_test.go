package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var pipelineEncCfg = zapcore.EncoderConfig{
	TimeKey: "time", LevelKey: "level", NameKey: "logger", CallerKey: "caller", MessageKey: "msg",
	StacktraceKey: "stacktrace", LineEnding: zapcore.DefaultLineEnding, EncodeLevel: zapcore.CapitalLevelEncoder,
	EncodeTime: zapcore.RFC3339NanoTimeEncoder, EncodeDuration: zapcore.SecondsDurationEncoder, EncodeCaller: zapcore.ShortCallerEncoder,
}

// lineWriter records what the pipeline writes; with gate set, every Write
// first reports on entered and then waits for gate to close.
type lineWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	gate    chan struct{}
	entered chan struct{}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	if w.gate != nil {
		select {
		case w.entered <- struct{}{}:
		default:
		}
		<-w.gate
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lineWriter) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := strings.TrimSuffix(w.buf.String(), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func newTestPipeline(t *testing.T, w *lineWriter, console bool, sink *LogStoreCore, queue int, stdoutLevel zapcore.Level) *PipelineCore {
	t.Helper()
	var enc zapcore.Encoder = zapcore.NewJSONEncoder(pipelineEncCfg)
	if console {
		enc = zapcore.NewConsoleEncoder(pipelineEncCfg)
	}
	cfg := PipelineConfig{Header: enc, Console: console, StdoutLevel: stdoutLevel, QueueLength: queue, Sink: sink,
		Fields: map[string]string{"service": "svc-a"}}
	if w != nil {
		cfg.Stdout = w
	}
	c, err := NewPipelineCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pipelineEntry(lvl zapcore.Level, msg string) zapcore.Entry {
	return zapcore.Entry{
		Level:   lvl,
		Time:    time.Date(2026, 12, 16, 11, 4, 5, 558216878, time.FixedZone("UTC+8", 8*3600)),
		Message: msg,
		Caller:  zapcore.NewEntryCaller(0, "/src/tradepass/app/sal/internal/service/gotrading.go", 412, true),
	}
}

func encodeFields(call, with, conf []zapcore.Field) (string, string) {
	sc := &encodeScratch{}
	buf, source, ok := encodePayload(sc, call, with, conf, nil)
	if !ok {
		return string(encodedEncodeError), source
	}
	return string(buf), source
}

type mutableErr struct{ msg string }

func (e *mutableErr) Error() string { return e.msg }

type mutableStringer struct{ s string }

func (m *mutableStringer) String() string { return m.s }

// Values changed right after the call must not show in the output (run with
// -race: the background goroutine must not read them at all).
func TestPipelineDetachesCallerValues(t *testing.T) {
	w := &lineWriter{}
	c := newTestPipeline(t, w, false, nil, 0, zapcore.InfoLevel)
	b := []byte("abc")
	st := &plainStruct{A: 1, B: "b"}
	me := &mutableErr{msg: "before"}
	ms := &mutableStringer{s: "before"}
	if err := c.Write(pipelineEntry(zapcore.InfoLevel, "m"), []zapcore.Field{
		zap.Binary("bin", b), zap.Any("st", st), zap.NamedError("err", me), zap.Stringer("str", ms),
	}); err != nil {
		t.Fatal(err)
	}
	b[0] = 'X'
	st.A, st.B = 9, "changed"
	me.msg = "after"
	ms.s = "after"
	if err := c.Sync(); err != nil {
		t.Fatal(err)
	}
	line := w.lines()[0]
	for _, want := range []string{`"bin":"YWJj"`, `"st":{"A":1,"B":"b"}`, `"err":"before"`, `"str":"before"`} {
		if !strings.Contains(line, want) {
			t.Errorf("line %s lacks %s", line, want)
		}
	}
}

// stdout = the header the configured encoder writes, unchanged, plus the
// payload as the field part (source first).
func TestPipelineStdoutLineIsHeaderPlusPayload(t *testing.T) {
	call := []zapcore.Field{zap.String("order_id", "o-1"), zap.Bool("to_reclaim", true), zap.Duration("wait", 1500*time.Millisecond),
		zap.String("source", "update"), zap.Int32("taker_conn_id", 216)}
	with := []zapcore.Field{zap.String("instance", "gb-1")}
	conf := []zapcore.Field{zap.String("service", "svc-a")}
	payload, source := encodeFields(call, with, conf)
	inner := `"source":` + `"` + source + `",` + payload[1:len(payload)-1]

	for _, tc := range []struct {
		name    string
		console bool
	}{{"json", false}, {"console", true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := &lineWriter{}
			c := newTestPipeline(t, w, tc.console, nil, 0, zapcore.InfoLevel).With(with)
			ent := pipelineEntry(zapcore.WarnLevel, `push deferred "full" <ch>`)
			if err := c.Write(ent, call); err != nil {
				t.Fatal(err)
			}
			_ = c.Write(pipelineEntry(zapcore.InfoLevel, "no fields"), nil)
			if err := c.Sync(); err != nil {
				t.Fatal(err)
			}
			var enc zapcore.Encoder = zapcore.NewJSONEncoder(pipelineEncCfg)
			if tc.console {
				enc = zapcore.NewConsoleEncoder(pipelineEncCfg)
			}
			hb, _ := enc.EncodeEntry(ent, nil)
			header := strings.TrimSuffix(hb.String(), "\n")
			var want string
			if tc.console {
				want = header + "\t{" + inner + "}"
			} else {
				want = strings.TrimSuffix(header, "}") + "," + inner + "}"
			}
			lines := w.lines()
			if len(lines) != 2 || lines[0] != want {
				t.Fatalf("line\n got: %q\nwant: %q", lines, want)
			}
			if !tc.console && !json.Valid([]byte(lines[0])) {
				t.Fatalf("not JSON: %s", lines[0])
			}
			// With fields and the pipeline's Fields (service) still form the field part.
			hb2, _ := enc.EncodeEntry(pipelineEntry(zapcore.InfoLevel, "no fields"), nil)
			wantBare := strings.TrimSuffix(hb2.String(), "\n")
			if tc.console {
				wantBare += "\t{" + `"instance":"gb-1","service":"svc-a"` + "}"
			} else {
				wantBare = strings.TrimSuffix(wantBare, "}") + `,"instance":"gb-1","service":"svc-a"}`
			}
			if lines[1] != wantBare {
				t.Fatalf("bare line\n got: %q\nwant: %q", lines[1], wantBare)
			}
		})
	}
}

// The log-store record from the pipeline equals the one the plain sink core
// builds for the same call.
func TestPipelineSinkRecordMatchesLogStoreCore(t *testing.T) {
	f, addr := startFakeIngest(t)
	direct := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr})
	piped := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr})
	c := newTestPipeline(t, &lineWriter{}, false, piped, 0, zapcore.InfoLevel)
	call := []zapcore.Field{zap.String("order_id", "o-1"), zap.Bool("ok", true), zap.String("source", "update"),
		zap.NamedError("err", errors.New("x")), zap.Any("st", plainStruct{A: 1})}
	ent := pipelineEntry(zapcore.ErrorLevel, "submit failed")
	if err := direct.Write(ent, call); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ent, call); err != nil {
		t.Fatal(err)
	}
	if err := c.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := direct.Sync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(f.records()) == 2 }, "two records")
	r := f.records()
	a, b := r[0], r[1]
	if a.Level != b.Level || a.Source != b.Source || a.Msg != b.Msg || a.TsUs != b.TsUs || !bytes.Equal(a.Payload, b.Payload) || a.Id == b.Id {
		t.Fatalf("records differ:\n%v\n%v", a, b)
	}
}

// stdout and the sink keep their own levels; an entry neither takes is not
// enqueued at all.
func TestPipelineLevelsPerOutput(t *testing.T) {
	f, addr := startFakeIngest(t)
	sink := newTestLogStoreCore(t, LogStoreConfig{Endpoint: addr, CoreConfig: CoreConfig{Level: "info"}})
	w := &lineWriter{}
	c := newTestPipeline(t, w, false, sink, 0, zapcore.WarnLevel)
	if c.Enabled(zapcore.DebugLevel) {
		t.Fatal("debug enabled though neither output takes it")
	}
	_ = c.Write(pipelineEntry(zapcore.InfoLevel, "info only to sink"), nil)
	_ = c.Write(pipelineEntry(zapcore.WarnLevel, "warn to both"), nil)
	if err := c.Sync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(f.records()) == 2 }, "two records")
	lines := w.lines()
	if len(lines) != 1 || !strings.Contains(lines[0], "warn to both") {
		t.Fatalf("stdout = %q, want only the warn line", lines)
	}
}

// At 90% of the queue info is dropped and error still gets in; a full queue
// drops error too. Nothing accepted is lost or reordered.
func TestPipelineWatermarkDropsInfoKeepsError(t *testing.T) {
	w := &lineWriter{gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	c := newTestPipeline(t, w, false, nil, 10, zapcore.InfoLevel)
	before := StdoutDropStats()

	_ = c.Write(pipelineEntry(zapcore.ErrorLevel, "e0"), nil) // written out at once → the writer blocks
	select {
	case <-w.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("background goroutine never wrote")
	}
	for i := 1; i <= 10; i++ { // 9 fit under the 90% mark, the 10th is dropped
		_ = c.Write(pipelineEntry(zapcore.InfoLevel, "i"+string(rune('0'+i%10))), nil)
	}
	_ = c.Write(pipelineEntry(zapcore.ErrorLevel, "e1"), nil) // takes the reserved slot
	_ = c.Write(pipelineEntry(zapcore.ErrorLevel, "e2"), nil) // queue full: dropped
	after := StdoutDropStats()
	if d := after.Info - before.Info; d != 1 {
		t.Errorf("info dropped %d, want 1", d)
	}
	if d := after.Error - before.Error; d != 1 {
		t.Errorf("error dropped %d, want 1", d)
	}
	close(w.gate)
	if err := c.Sync(); err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, l := range w.lines() {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, m["msg"].(string))
	}
	want := []string{"e0", "i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9", "e1"}
	if strings.Join(msgs, ",") != strings.Join(want, ",") {
		t.Fatalf("written %v, want %v", msgs, want)
	}
}

// Fatal / panic entries are written out before Write returns (zap exits right
// after).
func TestPipelineFatalWrittenBeforeReturn(t *testing.T) {
	w := &lineWriter{}
	c := newTestPipeline(t, w, false, nil, 0, zapcore.InfoLevel)
	_ = c.Write(pipelineEntry(zapcore.InfoLevel, "before"), nil)
	if err := c.Write(pipelineEntry(zapcore.FatalLevel, "dying"), nil); err != nil {
		t.Fatal(err)
	}
	lines := w.lines()
	if len(lines) != 2 || !strings.Contains(lines[1], "dying") {
		t.Fatalf("after fatal Write stdout = %q", lines)
	}
}

// DrainPipelines writes everything out without waiting for the 1 s tick, in
// order.
func TestDrainPipelinesWritesInOrder(t *testing.T) {
	w := &lineWriter{}
	c := newTestPipeline(t, w, false, nil, 0, zapcore.InfoLevel)
	for i := 0; i < 1000; i++ {
		_ = c.Write(pipelineEntry(zapcore.InfoLevel, "m"), []zapcore.Field{zap.Int("n", i)})
	}
	if err := DrainPipelines(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	lines := w.lines()
	if len(lines) != 1000 {
		t.Fatalf("%d lines, want 1000", len(lines))
	}
	for i, l := range lines {
		if !strings.Contains(l, `"n":`+itoa(i)+`,`) {
			t.Fatalf("line %d out of order: %s", i, l)
		}
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

func BenchmarkPipelineCallerWrite(b *testing.B) {
	c, err := NewPipelineCore(PipelineConfig{Stdout: discardWriter{}, Header: zapcore.NewJSONEncoder(pipelineEncCfg),
		StdoutLevel: zapcore.InfoLevel, QueueLength: 1 << 20, Fields: map[string]string{"service": "svc-a"}})
	if err != nil {
		b.Fatal(err)
	}
	ent := pipelineEntry(zapcore.InfoLevel, "order request received")
	fields := benchOrderFields()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = c.Write(ent, fields)
	}
	b.StopTimer()
	_ = DrainPipelines(10 * time.Second)
}

func benchItem(ent zapcore.Entry, fields []zapcore.Field) *pipelineItem {
	sc := &encodeScratch{}
	buf, source, _ := encodePayload(sc, fields, nil, []zapcore.Field{zap.String("service", "svc-a")}, nil)
	it := pipelineItemPool.Get().(*pipelineItem)
	it.ent, it.payload, it.source, it.stdout = ent, buf, source, true
	return it
}

func BenchmarkPipelineBackgroundProcess(b *testing.B) {
	c, err := NewPipelineCore(PipelineConfig{Stdout: discardWriter{}, Header: zapcore.NewJSONEncoder(pipelineEncCfg),
		StdoutLevel: zapcore.InfoLevel, Fields: map[string]string{"service": "svc-a"}})
	if err != nil {
		b.Fatal(err)
	}
	p := c.p
	ent := pipelineEntry(zapcore.InfoLevel, "order request received")
	fields := benchOrderFields()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.process(benchItem(ent, fields))
		if len(p.buf) >= p.bufSize {
			p.buf = p.buf[:0]
		}
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func benchOrderFields() []zapcore.Field {
	return []zapcore.Field{
		zap.String("order_id", "0193b2c4-7e1a-7c3d-9f00-1a2b3c4d5e6f"), zap.String("request_id", "1734312345678-00042"),
		zap.String("cl_ord_id", "c-1734312345678-42"), zap.Int32("taker_conn_id", 216), zap.String("instance", "gb-1-0-0"),
		zap.Int32("broker_id", 7), zap.String("symbol", "EURUSD"), zap.String("side", "SIDE_BUY"),
		zap.String("order_type", "ORDER_TYPE_MARKET"), zap.Int64("qty", 100000), zap.String("protocol", "gotrading"),
	}
}
