package logging

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap/buffer"
	"go.uber.org/zap/zapcore"
)

var consoleBufPool = buffer.NewPool()

type kvField struct {
	key string
	val any
}

// consoleEncoder renders human-readable console logs without trailing JSON braces:
//   - proxy access logs ("proxy request") use a Squid-inspired single-line layout:
//     <ts> <LEVEL> [proxy] <dur> <client> <ROUTE>/<status> <tx>/<rx> <METHOD> <target> proto=<proto> rule=<rule> [err=<err>]
//   - all other logs render cleanly as:
//     <ts> <LEVEL> [<logger>] <msg> k=v ...
type consoleEncoder struct {
	fields []kvField
}

func newConsoleEncoder() zapcore.Encoder {
	return &consoleEncoder{}
}

func (c *consoleEncoder) Clone() zapcore.Encoder {
	cp := &consoleEncoder{}
	if len(c.fields) > 0 {
		cp.fields = append([]kvField(nil), c.fields...)
	}
	return cp
}

func (c *consoleEncoder) add(key string, val any) {
	c.fields = append(c.fields, kvField{key: key, val: val})
}

func (c *consoleEncoder) AddArray(key string, m zapcore.ArrayMarshaler) error {
	ae := zapcore.NewMapObjectEncoder()
	if err := ae.AddArray(key, m); err != nil {
		return err
	}
	c.add(key, fmt.Sprint(ae.Fields[key]))
	return nil
}

func (c *consoleEncoder) AddObject(key string, m zapcore.ObjectMarshaler) error {
	oe := zapcore.NewMapObjectEncoder()
	if err := oe.AddObject(key, m); err != nil {
		return err
	}
	c.add(key, fmt.Sprint(oe.Fields[key]))
	return nil
}

func (c *consoleEncoder) AddBinary(key string, v []byte)        { c.add(key, fmt.Sprintf("%x", v)) }
func (c *consoleEncoder) AddByteString(key string, v []byte)    { c.add(key, string(v)) }
func (c *consoleEncoder) AddBool(key string, v bool)            { c.add(key, v) }
func (c *consoleEncoder) AddComplex128(key string, v complex128) { c.add(key, fmt.Sprint(v)) }
func (c *consoleEncoder) AddComplex64(key string, v complex64)   { c.add(key, fmt.Sprint(v)) }
func (c *consoleEncoder) AddDuration(key string, v time.Duration) { c.add(key, v) }
func (c *consoleEncoder) AddFloat64(key string, v float64)      { c.add(key, v) }
func (c *consoleEncoder) AddFloat32(key string, v float32)      { c.add(key, float64(v)) }
func (c *consoleEncoder) AddInt(key string, v int)              { c.add(key, int64(v)) }
func (c *consoleEncoder) AddInt64(key string, v int64)          { c.add(key, v) }
func (c *consoleEncoder) AddInt32(key string, v int32)          { c.add(key, int64(v)) }
func (c *consoleEncoder) AddInt16(key string, v int16)          { c.add(key, int64(v)) }
func (c *consoleEncoder) AddInt8(key string, v int8)            { c.add(key, int64(v)) }
func (c *consoleEncoder) AddString(key, v string)               { c.add(key, v) }
func (c *consoleEncoder) AddTime(key string, v time.Time)       { c.add(key, v.Format(time.RFC3339Nano)) }
func (c *consoleEncoder) AddUint(key string, v uint)            { c.add(key, uint64(v)) }
func (c *consoleEncoder) AddUint64(key string, v uint64)        { c.add(key, v) }
func (c *consoleEncoder) AddUint32(key string, v uint32)        { c.add(key, uint64(v)) }
func (c *consoleEncoder) AddUint16(key string, v uint16)        { c.add(key, uint64(v)) }
func (c *consoleEncoder) AddUint8(key string, v uint8)          { c.add(key, uint64(v)) }
func (c *consoleEncoder) AddUintptr(key string, v uintptr)      { c.add(key, uint64(v)) }
func (c *consoleEncoder) AddReflected(key string, v any) error  { c.add(key, fmt.Sprint(v)); return nil }
func (c *consoleEncoder) OpenNamespace(string)                  {}

func (c *consoleEncoder) EncodeEntry(ent zapcore.Entry, fields []zapcore.Field) (*buffer.Buffer, error) {
	line := consoleBufPool.Get()

	// Collect base + entry fields into a local slice (never mutating c).
	col := consoleEncoder{}
	if len(c.fields)+len(fields) > 0 {
		col.fields = make([]kvField, 0, len(c.fields)+len(fields))
		col.fields = append(col.fields, c.fields...)
		for _, f := range fields {
			f.AddTo(&col)
		}
	}

	line.AppendString(ent.Time.Format("2006-01-02T15:04:05.000-0700"))
	line.AppendByte(' ')
	line.AppendString(formatLevelPadded(ent.Level))

	if ent.LoggerName != "" {
		line.AppendString(" [")
		line.AppendString(ent.LoggerName)
		line.AppendByte(']')
	}

	if ent.LoggerName == "proxy" && ent.Message == "proxy request" {
		encodeSquidProxyLine(line, col.fields)
	} else {
		if ent.Message != "" {
			line.AppendByte(' ')
			line.AppendString(ent.Message)
		}
		for _, f := range col.fields {
			appendKV(line, f.key, f.val)
		}
	}

	line.AppendByte('\n')
	return line, nil
}

func encodeSquidProxyLine(line *buffer.Buffer, fields []kvField) {
	var (
		method, target, route, proto, rule, client, errStr string
		status, tx, rx                                     int64
		hasStatus, hasTx, hasRx, hasDur                    bool
		dur                                                time.Duration
		extras                                             []kvField
	)

	for _, f := range fields {
		switch f.key {
		case "method":
			method, _ = f.val.(string)
		case "target":
			target, _ = f.val.(string)
		case "route":
			route, _ = f.val.(string)
		case "proto":
			proto, _ = f.val.(string)
		case "rule":
			rule, _ = f.val.(string)
		case "client":
			client, _ = f.val.(string)
		case "status":
			if v, ok := f.val.(int64); ok {
				status = v
				hasStatus = true
			}
		case "tx":
			if v, ok := f.val.(int64); ok {
				tx = v
				hasTx = true
			}
		case "rx":
			if v, ok := f.val.(int64); ok {
				rx = v
				hasRx = true
			}
		case "dur":
			if v, ok := f.val.(time.Duration); ok {
				dur = v
				hasDur = true
			}
		case "error":
			errStr, _ = f.val.(string)
		default:
			extras = append(extras, f)
		}
	}

	// Squid column order: <dur> <client> <ACTION>/<status> <tx>/<rx> <METHOD> <target> <hierarchy/meta>
	line.AppendByte(' ')
	if hasDur {
		line.AppendString(formatReadableDuration(dur))
	} else {
		line.AppendByte('-')
	}

	line.AppendByte(' ')
	if client != "" {
		appendConsoleToken(line, client)
	} else {
		line.AppendByte('-')
	}

	line.AppendByte(' ')
	action := "PROXY"
	if route != "" {
		action = strings.ToUpper(route)
	}
	line.AppendString(action)
	line.AppendByte('/')
	if hasStatus {
		line.AppendInt(status)
	} else {
		line.AppendByte('-')
	}

	line.AppendByte(' ')
	if hasTx || hasRx {
		line.AppendInt(tx)
		line.AppendByte('/')
		line.AppendInt(rx)
	} else {
		line.AppendString("0/0")
	}

	line.AppendByte(' ')
	if method != "" {
		line.AppendString(method)
	} else {
		line.AppendByte('-')
	}

	line.AppendByte(' ')
	if target != "" {
		appendConsoleToken(line, target)
	} else {
		line.AppendByte('-')
	}

	if proto != "" {
		appendKV(line, "proto", proto)
	}
	if rule != "" {
		appendKV(line, "rule", rule)
	}
	if errStr != "" {
		appendKV(line, "err", errStr)
	}
	for _, f := range extras {
		appendKV(line, f.key, f.val)
	}
}

func formatLevelPadded(lvl zapcore.Level) string {
	switch lvl {
	case zapcore.DebugLevel:
		return "DEBUG"
	case zapcore.InfoLevel:
		return "INFO "
	case zapcore.WarnLevel:
		return "WARN "
	case zapcore.ErrorLevel:
		return "ERROR"
	default:
		return lvl.CapitalString()
	}
}

func formatReadableDuration(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	case d < time.Second:
		return d.Round(time.Millisecond).String()
	default:
		return d.Round(10 * time.Millisecond).String()
	}
}

func appendKV(line *buffer.Buffer, key string, val any) {
	line.AppendByte(' ')
	line.AppendString(key)
	line.AppendByte('=')
	switch v := val.(type) {
	case string:
		appendConsoleValue(line, v)
	case int64:
		line.AppendInt(v)
	case uint64:
		line.AppendUint(v)
	case float64:
		line.AppendFloat(v, 64)
	case bool:
		line.AppendBool(v)
	case time.Duration:
		line.AppendString(formatReadableDuration(v))
	default:
		appendConsoleValue(line, fmt.Sprint(v))
	}
}

func appendConsoleToken(line *buffer.Buffer, s string) {
	if needsQuoting(s) {
		line.AppendString(strconv.Quote(s))
		return
	}
	line.AppendString(s)
}

func appendConsoleValue(line *buffer.Buffer, s string) {
	if s == "" || needsQuoting(s) {
		line.AppendString(strconv.Quote(s))
		return
	}
	line.AppendString(s)
}

func needsQuoting(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f || c == '"' || c == '\\' {
			return true
		}
	}
	return false
}
