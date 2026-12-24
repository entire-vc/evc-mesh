package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestParseLevel(t *testing.T) {
	tests := []struct {
		raw    string
		want   slog.Level
		wantOK bool
	}{
		{raw: "", want: slog.LevelInfo, wantOK: true},
		{raw: "   ", want: slog.LevelInfo, wantOK: true},
		{raw: "debug", want: slog.LevelDebug, wantOK: true},
		{raw: " DEBUG ", want: slog.LevelDebug, wantOK: true},
		{raw: "info", want: slog.LevelInfo, wantOK: true},
		{raw: "INFO", want: slog.LevelInfo, wantOK: true},
		{raw: "warn", want: slog.LevelWarn, wantOK: true},
		{raw: "warning", want: slog.LevelWarn, wantOK: true},
		{raw: "  WaRnInG\t", want: slog.LevelWarn, wantOK: true},
		{raw: "error", want: slog.LevelError, wantOK: true},
		{raw: " ERROR ", want: slog.LevelError, wantOK: true},
		{raw: "trace", want: slog.LevelInfo, wantOK: false},
		{raw: "fatal", want: slog.LevelInfo, wantOK: false},
		{raw: "123", want: slog.LevelInfo, wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			got, ok := ParseLevel(tc.raw)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantOK, ok)
		})
	}
}

func TestNew_FormatsAndLevels(t *testing.T) {
	t.Run("text format default and explicit", func(t *testing.T) {
		for _, fmtName := range []string{"", "text", " TEXT ", "unknown"} {
			var buf bytes.Buffer
			l := New(fmtName, "info", &buf)
			l.Info("hello", "k", "v")
			out := buf.String()
			assert.Contains(t, out, "level=INFO")
			assert.Contains(t, out, "msg=hello")
			assert.Contains(t, out, "k=v")
		}
	})

	t.Run("json format", func(t *testing.T) {
		for _, fmtName := range []string{"json", "  JSON  "} {
			var buf bytes.Buffer
			l := New(fmtName, "info", &buf)
			l.Info("hello", "count", 3)

			var rec map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec))
			assert.Equal(t, "INFO", rec["level"])
			assert.Equal(t, "hello", rec["msg"])
			assert.Equal(t, float64(3), rec["count"])
		}
	})

	t.Run("level filtering", func(t *testing.T) {
		var buf bytes.Buffer
		l := New("json", "warn", &buf)
		l.Debug("d")
		l.Info("i")
		l.Warn("w")
		l.Error("e")

		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		require.Len(t, lines, 2)
		assert.Contains(t, lines[0], `"msg":"w"`)
		assert.Contains(t, lines[1], `"msg":"e"`)
	})

	t.Run("nil writer falls back to stderr", func(t *testing.T) {
		out := captureStderr(t, func() {
			l := New("text", "info", nil)
			l.Info("stderr-fallback")
		})
		assert.Contains(t, out, "msg=stderr-fallback")
	})
}

func TestConfigureDefault(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() {
		slog.SetDefault(prev)
	})

	t.Run("installs json default and bridges stdlib log", func(t *testing.T) {
		out := captureStderr(t, func() {
			logger := ConfigureDefault("json", "debug")
			assert.Same(t, logger, slog.Default())
			slog.Debug("structured-debug", "ok", true)
			log.Println("bridged-stdlib-call")
		})
		lines := strings.Split(strings.TrimSpace(out), "\n")
		require.Len(t, lines, 2)

		var rec1, rec2 map[string]any
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &rec1))
		assert.Equal(t, "DEBUG", rec1["level"])
		assert.Equal(t, "structured-debug", rec1["msg"])
		assert.Equal(t, true, rec1["ok"])

		require.NoError(t, json.Unmarshal([]byte(lines[1]), &rec2))
		assert.Equal(t, "INFO", rec2["level"])
		assert.Equal(t, "bridged-stdlib-call", rec2["msg"])
	})

	t.Run("warns on unrecognized format and level", func(t *testing.T) {
		out := captureStderr(t, func() {
			ConfigureDefault("yaml", "verbose")
		})
		assert.Contains(t, out, "level=WARN")
		assert.Contains(t, out, "unrecognized LOG_FORMAT")
		assert.Contains(t, out, "log_format=yaml")
		assert.Contains(t, out, "unrecognized LOG_LEVEL")
		assert.Contains(t, out, "log_level=verbose")
	})

	t.Run("empty or valid inputs emit no warning", func(t *testing.T) {
		out := captureStderr(t, func() {
			ConfigureDefault("", "")
			ConfigureDefault("text", "info")
		})
		assert.Empty(t, out)
	})
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	prev := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() {
		os.Stderr = prev
	})

	fn()

	require.NoError(t, w.Close())
	os.Stderr = prev
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(data)
}

func TestTraceContextHandler(t *testing.T) {
	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	require.NoError(t, err)
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	require.NoError(t, err)
	validSC := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	validCtx := trace.ContextWithSpanContext(context.Background(), validSC)

	t.Run("byte-for-byte identical without valid span or with noop tracer", func(t *testing.T) {
		fixedTime := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

		for _, format := range []string{"text", "json"} {
			t.Run(format, func(t *testing.T) {
				var rawBuf, wrappedBuf bytes.Buffer
				var rawHandler slog.Handler
				if format == "json" {
					rawHandler = slog.NewJSONHandler(&rawBuf, &slog.HandlerOptions{Level: slog.LevelInfo})
				} else {
					rawHandler = slog.NewTextHandler(&rawBuf, &slog.HandlerOptions{Level: slog.LevelInfo})
				}

				wrapped := New(format, "info", &wrappedBuf)

				rec := slog.NewRecord(fixedTime, slog.LevelInfo, "event", 0)
				rec.AddAttrs(slog.String("k", "v"))

				noopCtx, noopSpan := noop.NewTracerProvider().Tracer("t").Start(context.Background(), "op")
				defer noopSpan.End()

				require.NoError(t, rawHandler.Handle(noopCtx, rec.Clone()))
				require.NoError(t, wrapped.Handler().Handle(noopCtx, rec.Clone()))
				assert.Equal(t, rawBuf.String(), wrappedBuf.String())
			})
		}
	})

	t.Run("attaches trace_id and span_id when span context is valid", func(t *testing.T) {
		var buf bytes.Buffer
		l := New("json", "info", &buf).With("component", "api").WithGroup("req")
		l.InfoContext(validCtx, "handled", "status", 200)

		var out map[string]any
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &out))
		assert.Equal(t, "api", out["component"])
		reqObj, ok := out["req"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(200), reqObj["status"])
		assert.Equal(t, traceID.String(), reqObj["trace_id"])
		assert.Equal(t, spanID.String(), reqObj["span_id"])
	})

	t.Run("WithGroup empty returns same handler and nil ctx does not panic", func(t *testing.T) {
		var buf bytes.Buffer
		l := New("text", "warn", &buf)
		h := l.Handler()
		assert.Same(t, h, h.WithGroup(""))
		assert.False(t, h.Enabled(context.Background(), slog.LevelInfo))
		assert.True(t, h.Enabled(context.Background(), slog.LevelWarn))

		rec := slog.NewRecord(time.Now(), slog.LevelWarn, "nil-ctx", 0)
		//nolint:staticcheck // SA1012: deliberately testing nil context defensive branch
		require.NoError(t, h.Handle(nil, rec))
		out := buf.String()
		assert.Contains(t, out, "msg=nil-ctx")
		assert.NotContains(t, out, "trace_id=")
	})
}
