package hook

import (
	"math"
	"sync/atomic"
	"time"

	"go.uber.org/zap/zapcore"
)

// levelTier groups zap levels into the three independently budgeted classes of
// the Redis stream hook and the log-store sink. Debug shares the info budget;
// dpanic/panic/fatal share the error budget.
type levelTier int

const (
	tierInfo levelTier = iota
	tierWarn
	tierError
	tierCount
)

func tierOf(lvl zapcore.Level) levelTier {
	switch {
	case lvl >= zapcore.ErrorLevel:
		return tierError
	case lvl == zapcore.WarnLevel:
		return tierWarn
	default:
		return tierInfo
	}
}

// dropReason is why a sink (Redis stream hook or log-store sink) did not
// deliver an entry.
type dropReason int

const (
	dropRate      dropReason = iota // over the level's token-bucket budget
	dropQueue                       // async queue full
	dropXAddError                   // XADD returned an error (Redis stream hook)
	dropSendError                   // log-store rejected the batch for good, or the entry can never fit a request (log-store sink)
	dropOverflow                    // retry buffer full, or still undelivered when FlushLogStore gave up (log-store sink)
	dropReasonCount
)

// LevelCounts is a per-level breakdown of dropped entries.
type LevelCounts struct {
	Info  uint64
	Warn  uint64
	Error uint64
}

// Total sums all levels.
func (c LevelCounts) Total() uint64 { return c.Info + c.Warn + c.Error }

// DropCounts is a snapshot of entries the sinks dropped, by reason and level.
// Counters are cumulative since process start.
type DropCounts struct {
	Rate      LevelCounts // over the level's budget
	Queue     LevelCounts // async queue full
	XAddError LevelCounts // XADD failed (MOVED, NOAUTH, OOM, connection errors, ...)
	SendError LevelCounts // log-store: batch rejected for good (INVALID_ARGUMENT, ...) or entry larger than a request
	Overflow  LevelCounts // log-store: retry buffer full, or undelivered when FlushLogStore gave up
}

// Total sums all reasons and levels.
func (c DropCounts) Total() uint64 {
	return c.Rate.Total() + c.Queue.Total() + c.XAddError.Total() + c.SendError.Total() + c.Overflow.Total()
}

type dropCounters [dropReasonCount][tierCount]atomic.Uint64

func (d *dropCounters) add(r dropReason, lvl zapcore.Level) {
	d[r][tierOf(lvl)].Add(1)
}

func (d *dropCounters) addN(r dropReason, t levelTier, n uint64) {
	if n > 0 {
		d[r][t].Add(n)
	}
}

func (d *dropCounters) snapshot() DropCounts {
	row := func(r dropReason) LevelCounts {
		return LevelCounts{
			Info:  d[r][tierInfo].Load(),
			Warn:  d[r][tierWarn].Load(),
			Error: d[r][tierError].Load(),
		}
	}
	return DropCounts{
		Rate:      row(dropRate),
		Queue:     row(dropQueue),
		XAddError: row(dropXAddError),
		SendError: row(dropSendError),
		Overflow:  row(dropOverflow),
	}
}

// processDrops aggregates every RedisStreamCore and LogStoreCore in the
// process. A process normally runs one sink; the aggregate lets a service
// export the metric without holding a handle to the core buried inside its
// logger.
var processDrops dropCounters

// DropStats returns the process-wide drop counts of all sinks (Redis stream
// hooks and log-store sinks). Backs the system_log_dropped_total metric.
func DropStats() DropCounts { return processDrops.snapshot() }

// tokenBucket is a lock-free token bucket refilled lazily from elapsed time:
// rate tokens per second, holding at most capacity. rate <= 0 means unlimited.
type tokenBucket struct {
	rate       int64
	capacity   int64
	tokens     atomic.Int64
	lastRefill atomic.Int64 // unix nanoseconds
}

// newTokenBucket holds one second of budget (the Redis stream hook's burst).
func newTokenBucket(qps int) *tokenBucket {
	return newBurstTokenBucket(qps, qps)
}

// newBurstTokenBucket refills qps tokens per second and holds up to capacity,
// starting full. qps <= 0 means unlimited.
func newBurstTokenBucket(qps, capacity int) *tokenBucket {
	b := &tokenBucket{rate: int64(qps), capacity: int64(capacity)}
	if qps > 0 {
		if b.capacity < b.rate {
			b.capacity = b.rate
		}
		b.tokens.Store(b.capacity)
		b.lastRefill.Store(time.Now().UnixNano())
	}
	return b
}

// allow consumes one token. Returns true if granted, false if over budget.
func (b *tokenBucket) allow() bool {
	if b.rate <= 0 {
		return true
	}

	now := time.Now().UnixNano()
	last := b.lastRefill.Load()
	elapsed := now - last

	if elapsed > 0 {
		refill := math.Floor(float64(elapsed) * float64(b.rate) / float64(time.Second))
		switch {
		case refill >= float64(b.capacity):
			// Idle long enough to fill the bucket: restart the clock at now.
			// Advancing it by refill's worth (below) would overflow int64 after a
			// long idle period and leave the bucket refilling on every call.
			if b.lastRefill.CompareAndSwap(last, now) {
				b.tokens.Store(b.capacity)
			}
		case refill >= 1:
			// Advance the clock by exactly the time those tokens cover, not to
			// now: with frequent callers the remainder of every refill would
			// otherwise be lost and the sustained rate would sit a few percent
			// under qps.
			advance := int64(refill * float64(time.Second) / float64(b.rate))
			if b.lastRefill.CompareAndSwap(last, last+advance) {
				if tokens := b.tokens.Add(int64(refill)); tokens > b.capacity {
					b.tokens.Store(b.capacity)
				}
			}
		}
	}

	for {
		current := b.tokens.Load()
		if current <= 0 {
			return false
		}
		if b.tokens.CompareAndSwap(current, current-1) {
			return true
		}
	}
}
