package hook

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap/zapcore"
)

// The log-store sink encodes on the caller goroutine, so the queued record no
// longer references the caller's objects. The payload bytes must equal what the
// Redis stream hook produced — json.Marshal of map[key]getPayloadField(field) —
// because log pages filter on exact payload values: bool 1/0, durations as
// integer nanoseconds, times as RFC3339Nano strings, errors as Error() text,
// keys sorted. Scalars are written directly; everything else goes through
// json.Marshal exactly as before. TestLogStorePayloadMatchesRedisHook pins this.

var (
	encodedTruncated   = []byte(`{"_truncated":true}`)
	encodedEncodeError = []byte(`{"_encode_error":true}`)
)

// encodeScratch is the per-call working set, pooled so a steady log stream does
// not allocate beyond the record it hands to the queue.
type encodeScratch struct {
	fields []zapcore.Field
	buf    []byte
}

var encodeScratchPool = sync.Pool{New: func() any {
	return &encodeScratch{fields: make([]zapcore.Field, 0, 32), buf: make([]byte, 0, 1024)}
}}

// mergeFields applies the BaseCore precedence (call-site fields, then With
// fields, then configured fields; the later wins on a duplicate key; filtered
// keys removed), drops zap.Skip fields and returns the survivors sorted by key
// together with the hoisted "source" value. The result aliases s.fields.
func mergeFields(s *encodeScratch, call, with, conf []zapcore.Field, filters map[string]bool) ([]zapcore.Field, string) {
	fs := s.fields[:0]
	fs = append(fs, call...)
	fs = append(fs, with...)
	fs = append(fs, conf...)
	// Stable: within one key the insertion order (= precedence) survives, so the
	// last element of each run is the winner.
	slices.SortStableFunc(fs, func(a, b zapcore.Field) int { return strings.Compare(a.Key, b.Key) })

	out := fs[:0]
	source := ""
	for i := 0; i < len(fs); i++ {
		if i+1 < len(fs) && fs[i+1].Key == fs[i].Key {
			continue
		}
		f := fs[i]
		if f.Type == zapcore.SkipType || filters[f.Key] {
			continue
		}
		if f.Key == "source" {
			source = fieldString(f)
			continue
		}
		out = append(out, f)
	}
	s.fields = fs
	return out, source
}

// fieldString is BaseCore.getFieldString without a receiver.
func fieldString(f zapcore.Field) string {
	if f.Type == zapcore.StringType {
		return f.String
	}
	return fmt.Sprintf("%v", fieldValue(f))
}

// fieldValue is BaseCore.getField without a receiver.
func fieldValue(field zapcore.Field) interface{} {
	return (*BaseCore)(nil).getField(field)
}

// appendPayload writes the JSON object for fields (already sorted, deduped)
// into dst. ok=false means some value cannot be encoded; the caller then uses
// the _encode_error marker, as the Redis hook did when json.Marshal failed.
func appendPayload(dst []byte, fields []zapcore.Field) ([]byte, bool) {
	dst = append(dst, '{')
	for i, f := range fields {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, f.Key)
		dst = append(dst, ':')
		var ok bool
		if dst, ok = appendPayloadValue(dst, f); !ok {
			return dst, false
		}
	}
	return append(dst, '}'), true
}

func appendPayloadValue(dst []byte, f zapcore.Field) ([]byte, bool) {
	switch f.Type {
	case zapcore.StringType:
		return appendJSONString(dst, f.String), true
	case zapcore.Float64Type:
		return appendJSONFloat(dst, math.Float64frombits(uint64(f.Integer)), 64)
	case zapcore.Float32Type:
		return appendJSONFloat(dst, float64(math.Float32frombits(uint32(f.Integer))), 32)
	case zapcore.TimeType:
		t := time.Unix(0, f.Integer)
		if f.Interface != nil {
			t = t.In(f.Interface.(*time.Location))
		}
		if y := t.Year(); y < 0 || y >= 10000 {
			// MarshalJSON refuses these; safeJSONValue then fell back to the
			// struct walk, which finds no exported fields.
			return append(dst, '{', '}'), true
		}
		dst = append(dst, '"')
		dst = t.AppendFormat(dst, time.RFC3339Nano)
		return append(dst, '"'), true
	case zapcore.ErrorType:
		if err, ok := f.Interface.(error); ok {
			return appendJSONString(dst, safeError(err)), true
		}
		return appendJSONAny(dst, f.Interface)
	case zapcore.StringerType:
		if s, ok := f.Interface.(fmt.Stringer); ok {
			return appendJSONString(dst, safeString(s)), true
		}
		return appendJSONAny(dst, f.Interface)
	case zapcore.ArrayMarshalerType, zapcore.ObjectMarshalerType, zapcore.BinaryType,
		zapcore.ByteStringType, zapcore.Complex128Type, zapcore.Complex64Type, zapcore.ReflectType:
		return appendJSONAny(dst, f.Interface)
	}
	// Integers, bools (1/0), durations (ns) and every other type: getField
	// returns field.Integer.
	return strconv.AppendInt(dst, f.Integer, 10), true
}

func appendJSONAny(dst []byte, v any) ([]byte, bool) {
	b, err := json.Marshal(safeJSONValue(v))
	if err != nil {
		return dst, false
	}
	return append(dst, b...), true
}

func safeError(err error) (out string) {
	defer func() {
		if rec := recover(); rec != nil {
			out = fmt.Sprint(rec)
		}
	}()
	return err.Error()
}

// appendJSONFloat formats like encoding/json; NaN and ±Inf are not JSON.
func appendJSONFloat(dst []byte, f float64, bits int) ([]byte, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dst, false
	}
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			format = 'e'
		}
	}
	dst = strconv.AppendFloat(dst, f, format, -1, bits)
	if format == 'e' {
		// clean up e-09 to e-9
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, true
}

const hexDigits = "0123456789abcdef"

// appendJSONString quotes s the way encoding/json does with HTML escaping on
// (its default): <, > and & become < etc., invalid UTF-8 becomes �,
// U+2028 / U+2029 are escaped.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', 'f', 'f', 'f', 'd')
			i += size
			start = i
			continue
		}
		if r == ' ' || r == ' ' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}
