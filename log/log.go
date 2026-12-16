package log

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hkjojo/go-toolkits/log/v2/encoder"
	"github.com/hkjojo/go-toolkits/log/v2/hook"
	"github.com/jinzhu/copier"
	rotatelogs "github.com/lestrrat-go/file-rotatelogs"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Config ...
type Config struct {
	Path          string                  `json:"path"`
	Level         string                  `json:"level"`
	Fields        map[string]string       `json:"fields"`
	MaxSize       int                     `json:"max_size"`
	MaxBackups    int                     `json:"max_backups"`
	MaxAge        int                     `json:"max_age"`
	DisableStdout bool                    `json:"disable_stdout"`
	Compress      bool                    `json:"compress"`
	Format        string                  `json:"format"` // json/console/text
	ForbidTime    bool                    `json:"forbid_time"`
	ForbidLevel   bool                    `json:"forbid_level"`
	Caller        bool                    `json:"caller"`
	Prefix        string                  `json:"prefix"`
	Kafka         *hook.KafkaConfig       `json:"kafka"`
	WebHook       []*hook.WebHookConfig   `json:"webhook"`
	Redis         *hook.RedisStreamConfig `json:"redis"`
	// LogStore pushes entries to a log store over gRPC in batches. Mutually
	// exclusive with Redis: the two sinks generate different entry ids, so a
	// process writing both would store every entry twice. Call FlushLogStore
	// before the process exits.
	LogStore  *hook.LogStoreConfig `json:"log_store"`
	RotateDay int                  `json:"rotate_day"`
	// StdoutBufferSize > 0 buffers stdout writes (bytes) and flushes them at
	// least every second; error-and-above entries are flushed immediately.
	// 0 (default) writes every entry straight to stdout. Call FlushStdout
	// before the process exits.
	StdoutBufferSize int `json:"stdout_buffer_size"`
	// Async routes stdout and the log-store sink through one background
	// goroutine (hook.PipelineCore): the caller only checks levels and budget,
	// freezes and enqueues; the fields are encoded once, in the system_log
	// payload format, for both outputs. The stdout header (level, time,
	// caller, msg) is unchanged; the field part takes the payload's form
	// (keys sorted, configured fields included, bools as 1/0, durations in
	// nanoseconds, errors as text). When the queue is at 90% info and warn are
	// dropped, a full queue drops errors too (StdoutDropStats). Supports the
	// json and console formats. StdoutBufferSize is the write-out threshold
	// (0: 256 KiB).
	Async bool `json:"async"`
	// AsyncQueueLength bounds the entries waiting for the Async goroutine
	// (0: 32768).
	AsyncQueueLength int `json:"async_queue_length"`
}

func (c *Config) Metric() *Config {
	var metricCfg Config
	if c != nil {
		_ = copier.Copy(&metricCfg, c)
	}
	metricCfg.Path = "log/metric.log"
	metricCfg.DisableStdout = true
	return &metricCfg
}

func (c *Config) Database(fileName string) *Config {
	var dbCfg Config
	if c != nil {
		_ = copier.Copy(&dbCfg, c)
	}
	dbCfg.Path = fmt.Sprintf("log/%s.log", fileName)
	dbCfg.DisableStdout = true
	return &dbCfg
}

// SugaredLogger ..
type SugaredLogger struct {
	*zap.SugaredLogger
}

// Logger ..
type Logger struct {
	*zap.Logger
	config *Config
}

var (
	// std is the name of the standard logger in stdlib `log`
	logger = &Logger{}
	sugger = &SugaredLogger{}
)

// CoreType ..
type CoreType int

// CoreDefine
const (
	CoreUndefine CoreType = iota
	CoreTelegram
	CoreDingDing
	CoreKafKa
)

func init() {
	l, _ := zap.NewDevelopment()
	logger = &Logger{l, &Config{}}
	sugger = logger.Sugar()
}

// AddFields ..
func (c *Config) AddFields(fs map[string]string) {
	if c.Fields == nil {
		c.Fields = make(map[string]string)
	}
	for k, v := range fs {
		c.Fields[k] = v
	}
}

// Sugar copy zaplog
func (log *Logger) Sugar() *SugaredLogger {
	return &SugaredLogger{log.Logger.Sugar()}
}

// Fields ...
type Fields map[string]interface{}

type Option func() *EncoderOptions

type EncoderOptions struct {
	Text []encoder.TextOption
	//Fix []encode.FixOption
}

func New(config *Config, opts ...Option) (*Logger, error) {
	var (
		lvl        zapcore.Level
		err        error
		hooks      []zapcore.WriteSyncer
		rotatehook *rotatelogs.RotateLogs
		ecoder     zapcore.Encoder
		timeKey    = "time"
		levelKey   = "level"
		msgKey     = "msg"
	)
	if config.Level != "" {
		lvl = hook.ParseLevel(config.Level)
	}
	if config.Redis != nil && config.LogStore != nil {
		return nil, errors.New("log: redis and log_store sinks are mutually exclusive; configure one of them")
	}

	if config.Path != "" {
		dir := getDir(config.Path)
		if isPathNotExist(dir) {
			if err = os.MkdirAll(dir, os.ModePerm); err != nil {
				return nil, err
			}
		}

		if config.MaxSize != 0 {
			h := lumberjack.Logger{
				Filename:   config.Path,       // log path
				MaxSize:    config.MaxSize,    // file max size：M
				MaxBackups: config.MaxBackups, // max backup file num
				MaxAge:     config.MaxAge,     // file age
				Compress:   config.Compress,   // compress gz
			}
			hooks = append(hooks, zapcore.AddSync(&h))
		}

		if config.RotateDay != 0 {
			var fn = config.Path
			if !filepath.IsAbs(fn) {
				v, err := filepath.Abs(fn)
				if err != nil {
					return nil, err
				}
				fn = v
			}

			rotatehook, err = rotatelogs.New(
				fn+".%Y%m%d",
				rotatelogs.WithLinkName(fn),
				rotatelogs.WithMaxAge(time.Hour*24*time.Duration(config.MaxAge)),
				rotatelogs.WithRotationTime(time.Hour*24*time.Duration(config.RotateDay)),
			)
			if err != nil {
				return nil, err
			}
			hooks = append(hooks, zapcore.AddSync(rotatehook))
		}
	}

	if config.Async {
		switch strings.ToLower(config.Format) {
		case "json", "console", "":
		default:
			return nil, fmt.Errorf("log: async supports the json and console formats, not %q", config.Format)
		}
	}

	var stdoutBuffered bool
	if !config.DisableStdout && !config.Async {
		if config.StdoutBufferSize > 0 {
			hooks = append(hooks, newStdoutBuffer(config.StdoutBufferSize))
			stdoutBuffered = true
		} else {
			hooks = append(hooks, os.Stdout)
		}
	}

	if config.ForbidTime {
		timeKey = ""
	}

	if config.ForbidLevel {
		levelKey = ""
	}

	encoderConfig := zapcore.EncoderConfig{
		TimeKey:        timeKey,
		LevelKey:       levelKey,
		NameKey:        "logger",
		CallerKey:      "caller",
		MessageKey:     msgKey,
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.CapitalLevelEncoder,
		EncodeTime:     zapcore.RFC3339NanoTimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}

	var optsAgg EncoderOptions
	for _, opt := range opts {
		if opt != nil {
			v := opt()
			if v != nil {
				if len(v.Text) > 0 {
					optsAgg.Text = append(optsAgg.Text, v.Text...)
				}
			}
		}
	}

	switch strings.ToLower(config.Format) {
	case "json":
		ecoder = zapcore.NewJSONEncoder(encoderConfig)
	case "fix":
		ecoder = encoder.NewFixEncoder(encoderConfig)
	case "text":
		ecoder = encoder.NewTextEncoder(encoderConfig, optsAgg.Text...)
	default:
		ecoder = zapcore.NewConsoleEncoder(encoderConfig)
	}

	var cores []zapcore.Core
	// Async: stdout goes through the pipeline, so the io core only serves file
	// outputs, and only exists when there are some.
	if !config.Async || len(hooks) > 0 {
		var ioCore zapcore.Core = zapcore.NewCore(
			ecoder,
			zapcore.NewMultiWriteSyncer(hooks...),
			lvl,
		)
		if stdoutBuffered {
			ioCore = syncOnErrorCore{Core: ioCore}
		}
		cores = append(cores, ioCore)
	}

	for _, cfg := range config.WebHook {
		cores = append(cores, hook.NewWebHookCore(cfg, encoderConfig))
	}

	if config.Kafka != nil {
		core, err := hook.NewKafkaCore(config.Kafka, config.Prefix, config.Fields, encoderConfig)
		if err != nil {
			return nil, err
		}
		cores = append(cores, core)
	}

	if config.Redis != nil {
		core, err := hook.NewRedisStreamCore(config.Redis, config.Prefix, config.Fields, encoderConfig)
		if err != nil {
			return nil, err
		}
		cores = append(cores, core)
	}

	var logStore *hook.LogStoreCore
	if config.LogStore != nil {
		core, err := hook.NewLogStoreCore(config.LogStore, config.Fields)
		if err != nil {
			return nil, err
		}
		if config.Async {
			logStore = core // the pipeline feeds it; not teed
		} else {
			cores = append(cores, core)
		}
	}

	if config.Async && (!config.DisableStdout || logStore != nil) {
		pc := hook.PipelineConfig{
			StdoutLevel: lvl,
			Header:      ecoder,
			Console:     strings.ToLower(config.Format) != "json",
			BufferSize:  config.StdoutBufferSize,
			QueueLength: config.AsyncQueueLength,
			Sink:        logStore,
			Fields:      config.Fields,
		}
		if !config.DisableStdout {
			pc.Stdout = os.Stdout
		}
		core, err := hook.NewPipelineCore(pc)
		if err != nil {
			return nil, err
		}
		cores = append(cores, core)
	}

	core := zapcore.NewTee(cores...)
	var l *zap.Logger
	l = zap.New(core)
	if config.Caller {
		l = l.WithOptions(zap.AddCaller())
	}

	return &Logger{l, config}, nil
}

// Init ...
func Init(config *Config) error {
	var err error
	logger, err = New(config)
	if err != nil {
		return err
	}
	sugger = logger.Sugar()
	return nil
}

func isPathNotExist(path string) bool {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return true
		}
	}
	return false
}

func getDir(path string) string {
	paths := strings.Split(path, "/")
	return strings.Join(
		paths[:len(paths)-1],
		"/",
	)
}

// WithExt ...
func (s *SugaredLogger) WithExt(args ...interface{}) *SugaredLogger {
	return &SugaredLogger{s.SugaredLogger.With(args...)}
}
