package log

import (
	"strings"
	"testing"
	"time"

	"github.com/hkjojo/go-toolkits/log/v2/hook"
)

// Both sinks would store every entry twice under two different ids.
func TestNewRejectsRedisAndLogStoreTogether(t *testing.T) {
	_, err := New(&Config{
		DisableStdout: true,
		Fields:        map[string]string{"service": "s"},
		Redis:         &hook.RedisStreamConfig{Addr: "127.0.0.1:1"},
		LogStore:      &hook.LogStoreConfig{Endpoint: "127.0.0.1:1"},
	})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("err = %v, want mutually exclusive", err)
	}
}

func TestFlushLogStoreNoSinkIsNoop(t *testing.T) {
	if err := FlushLogStore(100 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
