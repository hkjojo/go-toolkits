package log

import (
	"encoding/json"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// Async: stdout goes through the pipeline; the header keeps the configured
// encoder's keys, the fields take the system_log payload form.
func TestAsync_JSONStdoutThroughPipeline(t *testing.T) {
	read := withStdoutFile(t)
	l, err := New(&Config{Level: "info", Format: "json", Async: true, Fields: map[string]string{"service": "svc-a"}})
	if err != nil {
		t.Fatal(err)
	}
	l.Info("order request received", zap.String("order_id", "o-1"), zap.Bool("ok", true))
	if err := FlushStdout(); err != nil {
		t.Fatal(err)
	}
	out := strings.TrimSpace(read())
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not one JSON line: %q", out)
	}
	if m["level"] != "INFO" || m["msg"] != "order request received" || m["order_id"] != "o-1" || m["ok"] != float64(1) || m["service"] != "svc-a" {
		t.Fatalf("line = %s", out)
	}
	if !strings.HasPrefix(out, `{"level":"INFO","time":"`) {
		t.Fatalf("header changed: %s", out)
	}
}

func TestAsync_RejectsCustomFormats(t *testing.T) {
	for _, f := range []string{"text", "fix"} {
		if _, err := New(&Config{Level: "info", Format: f, Async: true}); err == nil {
			t.Errorf("format %s accepted with async", f)
		}
	}
}

// Without Async nothing changes: the stdout buffer path is still used.
func TestAsync_OffKeepsSyncStdout(t *testing.T) {
	read := withStdoutFile(t)
	l, err := New(&Config{Level: "info", Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	l.Info("m", zap.Bool("ok", true))
	if out := read(); !strings.Contains(out, `"ok":true`) {
		t.Fatalf("sync stdout = %q", out)
	}
}
