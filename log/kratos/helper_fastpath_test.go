package kratos

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	klog "github.com/go-kratos/kratos/v2/log"

	tklog "github.com/hkjojo/go-toolkits/log/v2"
)

func captureLines(t *testing.T, cfg *tklog.Config, emit func(logger klog.Logger)) []map[string]any {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	logger, err := NewZapLog(cfg)
	os.Stdout = stdout
	if err != nil {
		t.Fatal(err)
	}
	emit(logger)
	_ = w.Close()
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not JSON: %q", l)
		}
		delete(m, "time")
		out = append(out, m)
	}
	return out
}

// The Xw fast path keeps AddCallerSkip(3) right: caller is the call site.
func TestHelperXw_CallerIsCallSite(t *testing.T) {
	var wantLine int
	lines := captureLines(t, &tklog.Config{Level: "info", Format: "json", Caller: true}, func(logger klog.Logger) {
		h := NewHelper(logger)
		_, _, here, _ := runtime.Caller(0)
		h.Infow("hello", "k", "v")
		wantLine = here + 1
	})
	want := filepath.Base("helper_fastpath_test.go") + ":" + strconv.Itoa(wantLine)
	if got, _ := lines[0]["caller"].(string); !strings.HasSuffix(got, want) {
		t.Fatalf("caller = %q, want …%s", got, want)
	}
}

// Fast path (adapter directly) and old path (adapter wrapped by kratos
// log.With) emit the same line; unpaired keyvals keep the old behaviour.
func TestHelperXw_FastPathMatchesOldPath(t *testing.T) {
	lines := captureLines(t, &tklog.Config{Level: "info", Format: "json"}, func(logger klog.Logger) {
		NewHelper(logger).Warnw("same", "a", 1, "b", "x")
		NewHelper(klog.With(logger)).Warnw("same", "a", 1, "b", "x")
		NewHelper(logger).Infow("unpaired", "a")
		NewHelper(klog.With(logger)).Infow("unpaired", "a")
	})
	if len(lines) != 4 {
		t.Fatalf("%d lines", len(lines))
	}
	for i := 0; i < 4; i += 2 {
		a, _ := json.Marshal(lines[i])
		b, _ := json.Marshal(lines[i+1])
		if string(a) != string(b) {
			t.Errorf("fast %s\n old %s", a, b)
		}
	}
}
