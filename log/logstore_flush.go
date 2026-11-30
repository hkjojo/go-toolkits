package log

import (
	"time"

	"github.com/hkjojo/go-toolkits/log/v2/hook"
)

// FlushLogStore delivers what every log-store sink created by New has queued,
// waiting at most timeout (hook.DefaultLogStoreFlushTimeout is the usual
// value). Call it before the process exits, including os.Exit paths and
// before FlushStdout. Entries still undelivered at the deadline are dropped and
// counted as overflow. A no-op when no log-store sink exists.
func FlushLogStore(timeout time.Duration) error {
	return hook.FlushLogStores(timeout)
}
