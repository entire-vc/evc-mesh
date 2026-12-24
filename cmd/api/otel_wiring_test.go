package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	sparkext "github.com/entire-vc/evc-mesh/internal/extensions/spark"
	"github.com/entire-vc/evc-mesh/internal/logging"
)

func TestWireEcho_OTelTracingAndAccessLogCorrelation(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	prevLog := slog.Default()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		slog.SetDefault(prevLog)
	})

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	t.Run("enabled traces API routes, skips health/metrics/healthz-version, and correlates access log", func(t *testing.T) {
		exp.Reset()
		var logBuf bytes.Buffer
		slog.SetDefault(logging.New("json", "info", &logBuf))

		deps := &apiDeps{
			cfg: &config.Config{
				CORS: config.CORSConfig{AllowOrigins: []string{"*"}},
				OTel: config.OTelConfig{
					Endpoint:    "http://127.0.0.1:4318",
					ServiceName: "evc-mesh-api",
					SampleRatio: 1.0,
				},
			},
			sparkIntegrationResolver: sparkext.New(extensions.Deps{}),
		}
		wireEcho(deps)

		// Skipped endpoints must not create spans and /metrics must still serve Prometheus output.
		for _, skippedPath := range []string{"/health", "/metrics", "/api/v1/healthz/version"} {
			rec := httptest.NewRecorder()
			deps.e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, skippedPath, http.NoBody))
			require.Equal(t, http.StatusOK, rec.Code, skippedPath)
			if skippedPath == "/metrics" {
				assert.Contains(t, rec.Body.String(), "http_requests_total")
			}
		}
		assert.Empty(t, exp.GetSpans(), "skipped health and metrics paths must not emit spans")

		// Traced route must emit span AND attach trace_id/span_id to RequestLoggerWithConfig log line.
		logBuf.Reset()
		rec := httptest.NewRecorder()
		deps.e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/version", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)

		spans := exp.GetSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, "GET /api/v1/version", spans[0].Name)

		var accessRec map[string]any
		var found bool
		for _, rawLine := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
			if rawLine == "" {
				continue
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(rawLine), &parsed); err == nil {
				if msg, _ := parsed["msg"].(string); strings.Contains(msg, "GET /api/v1/version -> 200") {
					accessRec = parsed
					found = true
					break
				}
			}
		}
		require.True(t, found, "expected access log line for /api/v1/version, got: %s", logBuf.String())
		assert.Equal(t, spans[0].SpanContext.TraceID().String(), accessRec["trace_id"])
		assert.Equal(t, spans[0].SpanContext.SpanID().String(), accessRec["span_id"])
	})

	t.Run("disabled mounts no otelecho middleware and emits no trace fields", func(t *testing.T) {
		exp.Reset()
		var logBuf bytes.Buffer
		slog.SetDefault(logging.New("json", "info", &logBuf))

		deps := &apiDeps{
			cfg: &config.Config{
				CORS: config.CORSConfig{AllowOrigins: []string{"*"}},
				OTel: config.OTelConfig{},
			},
			sparkIntegrationResolver: sparkext.New(extensions.Deps{}),
		}
		wireEcho(deps)

		logBuf.Reset()
		rec := httptest.NewRecorder()
		deps.e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/version", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)

		assert.Empty(t, exp.GetSpans())
		assert.NotContains(t, logBuf.String(), "trace_id")
		assert.NotContains(t, logBuf.String(), "span_id")
	})
}
