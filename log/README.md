# Log

## Telegrame

- Telegram search BotFather,type cmd(/newbot) to create token and robot
- Add robot by robot_name to group
- Send a dummy message to the bot /my_id @my_bot
- https://api.telegram.org/botXXXXX/getUpdates, XXX as token
- get the chat_id
- use https://api.telegram.org/botXXXXX/sendMessage as URL
- char_id as CharID

## DingDing

- Create DingDing group
- Add Group Assistant(Custom robot)
- Get Webhook url as URL

## Redis Stream Hook

Producer-side core that XADDs each log entry into a Redis stream. Designed
for cross-service runtime event aggregation (e.g., a system_log table where
N services produce and a single consumer persists). The hook builds its own
`redis.UniversalClient` from `RedisStreamConfig` — no external client
required.

```go
import (
    tlog "github.com/hkjojo/go-toolkits/log/v2"
    "github.com/hkjojo/go-toolkits/log/v2/hook"
)

cfg := &tlog.Config{
    Level:  "info",
    Format: "json",
    Caller: true,
    Fields: map[string]string{"service": "maker-adapter"},
    Redis: &hook.RedisStreamConfig{
        Addr:      "redis:6379",
        StreamKey: "system_logs",
        MaxLen:    200_000,
        QPS:       50, // info/debug per second
        WarnQPS:   50, // warn per second
        ErrorQPS:  50, // error and above per second
        // Filter is the BaseCore drop list — listed field keys are removed
        // before serialization (e.g., to keep secrets out of logs).
        CoreConfig: hook.CoreConfig{
            Filter: []string{"password", "api_key", "secret"},
        },
    },
}
logger, _ := tlog.New(cfg)
```

### Buffered stdout

`Config.StdoutBufferSize > 0` (json `stdout_buffer_size`, bytes) buffers stdout
and flushes it at least every second; error-and-above entries are flushed
immediately. Call `tlog.FlushStdout()` before the process exits, including
`os.Exit` paths — it flushes every buffer `New` created, however the logger was
wrapped afterwards. Default 0 writes each entry straight to stdout.

### Async pipeline

`Config.Async` (json `async`) routes stdout and the log-store sink through one
background goroutine (`hook.PipelineCore`). The caller checks the levels, the
sink budget and the queue, encodes the fields once into the system_log payload
and enqueues the bytes: no lock, no write. The background goroutine writes the
stdout line — the header (level, time, caller, msg) exactly as the json /
console encoder writes it, then the payload as the field part — and hands the
same bytes to the sink.

- **Field part**: keys sorted, duplicates resolved (last wins), configured
  `fields` included, `source` first; bools as 1 / 0, durations in nanoseconds,
  errors as their text. Only the json and console formats are supported.
- **Levels**: stdout follows `level`, the sink its own `log_store.level`.
- **Queue**: `async_queue_length` entries (default 32768). From 90% full info
  and warn are dropped; a full queue drops errors too. Drops are counted per
  level in `tlog.StdoutDropStats()` and, for the sink, as `queue`.
- **Writes**: when `stdout_buffer_size` bytes are pending (0: 256 KiB), every
  second, after an error-and-above entry, and on flush; error lines are no
  longer written before the call returns. Panic and fatal entries are written
  out before `Write` returns. `FlushStdout` / `FlushLogStore` drain the
  pipeline first.

`Mode` selects the server topology: `""` / `"single"` (default) or `"cluster"`.
Cluster mode builds a cluster client even from a single seed (e.g. an ElastiCache
configuration endpoint) and accepts a comma-separated seed list in `Addr`; `DB` must
be 0. A single-node client pointed at a cluster gets `MOVED` whenever the stream's
slot lives on another node, so set the mode explicitly. The consumer shares the
same `RedisStreamConfig`, so producer and consumer always use the same topology.

```go
Redis: &hook.RedisStreamConfig{
    Mode:      "cluster",
    Addr:      "my-cluster.xxxxxx.clustercfg.apse1.cache.amazonaws.com:6379",
    StreamKey: "system_logs",
},
```

Each XADD writes the following fields:

| Field     | Source                                             |
|-----------|----------------------------------------------------|
| `ts`      | unix milliseconds (string)                         |
| `level`   | zap raw level (`debug`/`info`/`warn`/`error`/...)  |
| `service` | `RedisStreamConfig.Fields["service"]`              |
| `source`  | sub-logger field via `log.With("source", "...")`   |
| `msg`     | zap entry message                                  |
| `payload` | remaining structured fields, JSON-encoded          |
| `host`    | `os.Hostname()` (auto-injected)                    |

Consumer side (parses the same wire format and feeds a user-provided
`SaverFunc` for batch persistence):

```go
consumer, _ := hook.NewRedisStreamConsumer(cfg.Redis, hook.ConsumerOpts{
    GroupName:  "system-log-persister",
    ConsumerID: "apiserver-" + os.Getenv("HOSTNAME"),
}, func(ctx context.Context, batch []hook.Entry) error {
    return repo.BulkInsertSystemLog(ctx, batch)
})
_ = consumer.Start(ctx)
defer consumer.Stop()
```

The consumer runs three internal goroutines:

1. main loop — `XReadGroup` + saver + `XAck`
2. autoclaim loop — periodic `XAutoClaim` of stale PEL entries
3. cleanup loop — periodic `XGroupDelConsumer` for idle consumers

Failure modes:

- invalid topology config (unknown `Mode`, node list without `Mode: cluster`, non-zero `DB` in cluster mode) → constructor returns an error
- redis ping fail at startup → stderr warning, core continues, sink degrades silently
- saver returns error → batch left in PEL, reclaimed on next autoclaim cycle
- producer storm → one token bucket per level class (`QPS` info/debug, `WarnQPS` warn, `ErrorQPS` error and above; default 50 each, negative = unlimited), checked on the caller goroutine before any field work, so an info flood never uses up the warn or error budget
- async queue full → only the incoming entry is dropped (entries already queued are kept)
- XADD error → entry dropped; stderr reports the first failure and then every 10,000th
- every drop is counted by reason (`Rate` / `Queue` / `XAddError`) and level: `hook.DropStats()` (process-wide) or `(*RedisStreamCore).DropStats()`
- oversized payload → replaced with `{"_truncated":true}` (cap via `MaxPayloadBytes`)

## Log Store Sink

`Config.LogStore` (json `log_store`) pushes entries to a log store over gRPC in
batches, instead of one XADD per entry. The contract is `ingestpb`
(`SystemLogIngest.Append`); the log store implements
`ingestpb.SystemLogIngestServer`. `log.redis` and `log.log_store` are mutually
exclusive — `New` fails if both are set.

```yaml
log:
  fields:
    service: decision-engine   # required: names the producing service
  log_store:
    endpoint: log-store-srv:9003
    # everything below is optional; values shown are the defaults
    qps: 8192                  # per level class; bucket holds qps × 300 s; < 0 = unlimited
    queue_length: 65536
    batch_size: 1024           # a batch closes at batch_size / batch_bytes / flush_ms,
    batch_bytes: 524288        #   whichever comes first; error and above close it at once
    flush_ms: 1000
    send_timeout_ms: 2000      # one request in flight
    retry_buffer_bytes: 67108864
    max_payload_bytes: 4096
```

- **Caller goroutine**: level → token bucket (over budget: dropped, nothing
  encoded) → queue full? (dropped, nothing encoded) → encode → enqueue. The
  queued record holds no reference to the logged values.
- **Payload** keeps the Redis hook's value format: bool 1/0, durations as
  nanoseconds, times as RFC3339Nano strings, errors as `Error()`, keys sorted.
- **Message** is capped at `hook.MaxLogStoreMsgBytes` (4096) bytes, cut on a rune
  boundary and marked `…[truncated]`; invalid UTF-8 in the message, source,
  service or host becomes U+FFFD (protobuf would otherwise reject the whole
  request).
- **Sender**: one goroutine, one `Append` in flight. An error-and-above entry
  sends what is queued at once when nothing is already waiting to be sent, so
  errors that queue together share a request. UNAVAILABLE / DEADLINE_EXCEEDED /
  RESOURCE_EXHAUSTED / ABORTED / CANCELED keep the batch at the head of the
  retry buffer, retried with backoff 100 ms → 5 s ±20% (every retry counted);
  other errors drop the batch. The connection's reconnect backoff is held to the
  same range. The retry buffer counts approximate memory (serialized size plus a
  per-record overhead); when full it drops its oldest batch.
- **Ids**: `<host>-<process start unix ms>-<12-digit sequence>`, unique per entry
  and unchanged across retries.
- **Exit**: call `tlog.FlushLogStore(hook.DefaultLogStoreFlushTimeout)` before the
  process exits (before `FlushStdout`). Panic and fatal entries are delivered
  before `Write` returns.
- **Drops** are counted by reason (`rate` / `queue` / `send_error` / `overflow`)
  and level in `hook.DropStats()`; `hook.LogStoreSendStats()` gives retries and
  retry-buffer bytes.

A server should set its gRPC receive limit above `ingestpb.MaxRequestBytes`
(4 MiB) and answer INVALID_ARGUMENT for larger requests: grpc-go rejects an
over-limit message with RESOURCE_EXHAUSTED, which the sink would retry. It
should also permit keepalive pings every 30 s without active streams.
