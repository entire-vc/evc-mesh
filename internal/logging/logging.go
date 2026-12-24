// Package logging configures structured process-wide logging backed by log/slog.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

type traceContextHandler struct {
	inner slog.Handler
}

func (h *traceContextHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *traceContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx != nil {
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			r = r.Clone()
			r.AddAttrs(
				slog.String("trace_id", sc.TraceID().String()),
				slog.String("span_id", sc.SpanID().String()),
			)
		}
	}
	return h.inner.Handle(ctx, r)
}

func (h *traceContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &traceContextHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h *traceContextHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &traceContextHandler{inner: h.inner.WithGroup(name)}
}

// ParseLevel parses a LOG_LEVEL setting into a slog.Level.
// Empty or whitespace-only input defaults to slog.LevelInfo with ok=true.
// Recognized values (trimmed, case-insensitive) are debug, info, warn, warning,
// and error. Any other non-empty input returns (slog.LevelInfo, false).
func ParseLevel(raw string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, true
	case "debug":
		return slog.LevelDebug, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}

func normalizeFormat(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "text":
		return "text", true
	case "json":
		return "json", true
	default:
		return "text", false
	}
}

// New builds a *slog.Logger writing to w (or os.Stderr when w is nil).
// Supported formats (trimmed, case-insensitive) are "text" (default) and "json".
// Unrecognized non-empty formats fall back to text, and unrecognized non-empty
// levels fall back to info.
func New(format, level string, w io.Writer) *slog.Logger {
	if w == nil {
		w = os.Stderr
	}
	lvl, _ := ParseLevel(level)
	opts := &slog.HandlerOptions{Level: lvl}
	normFmt, _ := normalizeFormat(format)
	var h slog.Handler
	if normFmt == "json" {
		h = slog.NewJSONHandler(w, opts)
	} else {
		h = slog.NewTextHandler(w, opts)
	}
	return slog.New(&traceContextHandler{inner: h})
}

// ConfigureDefault builds a logger via New(format, level, os.Stderr), installs it
// as the process-wide default via slog.SetDefault (which also bridges stdlib
// log.* calls), and logs a warning if a non-empty format or level fell back to
// its default.
func ConfigureDefault(format, level string) *slog.Logger {
	logger := New(format, level, os.Stderr)
	slog.SetDefault(logger)
	if _, ok := normalizeFormat(format); !ok {
		logger.Warn("unrecognized LOG_FORMAT, falling back to text", "log_format", strings.TrimSpace(format))
	}
	if _, ok := ParseLevel(level); !ok {
		logger.Warn("unrecognized LOG_LEVEL, falling back to info", "log_level", strings.TrimSpace(level))
	}
	return logger
}
