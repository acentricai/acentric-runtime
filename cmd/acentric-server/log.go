package main

// What the server says of itself, a line at a time ([SRV-037]): as text, for a person reading its
// log, or as JSON, one object to a line, for what collects logs. The same lines and the same
// fields either way. Warnings and errors go to stderr, the rest to stdout.
//
//   text:  request method=GET route="GET /v1/actors" status=200 ms=12 requestId=9f2c…
//          warn: turn ended actor=act_… end=failed
//   json:  {"time":"2026-11-23T…","level":"info","msg":"request","method":"GET",…}

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
)

func levelOf(name string) slog.Level {
	switch name {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// newLogger is the server's log: format "text" or "json", from level up.
func newLogger(format, level string, out, errOut io.Writer) *slog.Logger {
	return slog.New(&lineHandler{
		json:  format == "json",
		least: levelOf(level),
		out:   out,
		err:   errOut,
		mu:    &sync.Mutex{},
	})
}

type lineHandler struct {
	json   bool
	least  slog.Level
	out    io.Writer
	err    io.Writer
	mu     *sync.Mutex
	attrs  []slog.Attr
	groups []string
}

func (h *lineHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.least }

func (h *lineHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = append(append([]slog.Attr{}, h.attrs...), h.qualify(attrs)...)
	return &next
}

func (h *lineHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.groups = append(append([]string{}, h.groups...), name)
	return &next
}

func (h *lineHandler) qualify(attrs []slog.Attr) []slog.Attr {
	if len(h.groups) == 0 {
		return attrs
	}
	prefix := strings.Join(h.groups, ".") + "."
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = slog.Attr{Key: prefix + a.Key, Value: a.Value}
	}
	return out
}

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	case l >= slog.LevelInfo:
		return "info"
	default:
		return "debug"
	}
}

var bare = regexp.MustCompile(`^[^\s"=]+$`)

// textOf is a field's value as text: bare when it has no space, quote or = in it, else as JSON.
func textOf(v slog.Value) string {
	var text string
	switch v.Kind() {
	case slog.KindDuration:
		text = fmt.Sprint(v.Duration().Milliseconds())
	case slog.KindTime:
		text = v.Time().UTC().Format(time.RFC3339Nano)
	default:
		text = fmt.Sprint(v.Any())
	}
	if bare.MatchString(text) {
		return text
	}
	quoted, _ := json.Marshal(text)
	return string(quoted)
}

func jsonOf(v slog.Value) any {
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		f := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Sprint(f)
		}
		return f
	case slog.KindBool:
		return v.Bool()
	case slog.KindDuration:
		return v.Duration().Milliseconds()
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	default:
		if err, ok := v.Any().(error); ok {
			return err.Error()
		}
		return fmt.Sprint(v.Any())
	}
}

func (h *lineHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := append([]slog.Attr{}, h.attrs...)
	var own []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		own = append(own, a)
		return true
	})
	attrs = append(attrs, h.qualify(own)...)

	var line string
	if h.json {
		at := r.Time
		if at.IsZero() {
			at = time.Now()
		}
		var b strings.Builder
		head, _ := json.Marshal(map[string]any{"time": at.UTC().Format(time.RFC3339Nano)})
		b.Write(head[:len(head)-1])
		level, _ := json.Marshal(levelName(r.Level))
		msg, _ := json.Marshal(r.Message)
		fmt.Fprintf(&b, `,"level":%s,"msg":%s`, level, msg)
		for _, a := range attrs {
			a.Value = a.Value.Resolve()
			if a.Key == "" {
				continue
			}
			k, _ := json.Marshal(a.Key)
			v, _ := json.Marshal(jsonOf(a.Value))
			fmt.Fprintf(&b, ",%s:%s", k, v)
		}
		b.WriteString("}")
		line = b.String()
	} else {
		var b strings.Builder
		if r.Level >= slog.LevelWarn {
			b.WriteString(levelName(r.Level) + ": ")
		}
		msg := strings.NewReplacer("\r\n", `\n`, "\n", `\n`, "\r", `\r`).Replace(r.Message)
		b.WriteString(msg)
		for _, a := range attrs {
			a.Value = a.Value.Resolve()
			if a.Key == "" {
				continue
			}
			b.WriteString(" " + a.Key + "=" + textOf(a.Value))
		}
		line = b.String()
	}
	w := h.out
	if r.Level >= slog.LevelWarn {
		w = h.err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(w, line+"\n")
	return err
}
