// Package logger configures structured logging (log/slog) for Ruvyra.
package logger

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Options configures the default logger.
type Options struct {
	Level  string // debug|info|warn|error
	JSON   bool   // JSON handler (prod) vs text handler (dev)
	Output io.Writer
}

// ParseLevel converts a level string to slog.Level (default info).
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// New builds a logger from options.
func New(o Options) *slog.Logger {
	out := o.Output
	if out == nil {
		out = os.Stderr
	}
	hopts := &slog.HandlerOptions{Level: ParseLevel(o.Level)}
	var h slog.Handler
	if o.JSON {
		h = slog.NewJSONHandler(out, hopts)
	} else {
		h = slog.NewTextHandler(out, hopts)
	}
	return slog.New(h)
}

// Init builds a logger and installs it as the slog default.
func Init(o Options) *slog.Logger {
	l := New(o)
	slog.SetDefault(l)
	return l
}

type ctxKey struct{}

// WithLogger stores a logger on the context.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

// FromContext returns the logger stored on ctx, or slog.Default().
func FromContext(ctx context.Context) *slog.Logger {
	if ctx != nil {
		if l, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok && l != nil {
			return l
		}
	}
	return slog.Default()
}

// Redact hides a secret value, keeping at most the first 6 characters so
// values remain correlatable in logs without being usable.
func Redact(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 6 {
		return "***"
	}
	return s[:6] + "***"
}

// RedactURL hides the stream key (last path segment) and any query of an RTMP/HTTP URL.
func RedactURL(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u = u[:i]
	}
	schemeEnd := strings.Index(u, "://")
	slash := strings.LastIndexByte(u, '/')
	if slash <= schemeEnd+2 || slash == len(u)-1 {
		return u
	}
	return u[:slash+1] + "{redacted}"
}
