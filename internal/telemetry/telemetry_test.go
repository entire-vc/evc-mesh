package telemetry

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/entire-vc/evc-mesh/internal/config"
)

func restoreGlobalOTel(t *testing.T) {
	t.Helper()
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
}

func TestInit_DisabledIsNoopWithZeroGoroutines(t *testing.T) {
	restoreGlobalOTel(t)

	// Settle any background goroutines from previous tests.
	runtime.Gosched()
	before := runtime.NumGoroutine()

	shutdown, err := Init(context.Background(), config.OTelConfig{
		Endpoint:    "",
		ServiceName: "evc-mesh-api",
		SampleRatio: 1.0,
	}, "1.2.3")
	require.NoError(t, err)
	require.NotNil(t, shutdown)

	after := runtime.NumGoroutine()
	assert.LessOrEqual(t, after, before, "disabled telemetry must not spawn background goroutines")

	// Tracer must produce invalid (no-op) span contexts.
	ctx, span := otel.Tracer("test").Start(context.Background(), "noop-op")
	assert.False(t, span.SpanContext().IsValid())
	assert.False(t, trace.SpanContextFromContext(ctx).IsValid())
	span.End()

	// W3C TraceContext + Baggage propagator must still be installed.
	prop := otel.GetTextMapPropagator()
	assert.Contains(t, prop.Fields(), "traceparent")
	assert.Contains(t, prop.Fields(), "baggage")

	require.NoError(t, shutdown(context.Background()))
}

func TestNewTracerProvider_InMemoryCaptureAndResourceAttributes(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp, err := NewTracerProvider(
		context.Background(),
		config.OTelConfig{
			ServiceName: "evc-mesh-test",
			SampleRatio: 1.0,
		},
		"v0.9.0",
		WithSpanExporter(exp),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	_, span := tp.Tracer("unit").Start(context.Background(), "sample-span")
	span.End()

	require.NoError(t, tp.ForceFlush(context.Background()))
	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "sample-span", spans[0].Name)

	resAttrs := map[string]string{}
	for _, kv := range spans[0].Resource.Attributes() {
		resAttrs[string(kv.Key)] = kv.Value.AsString()
	}
	assert.Equal(t, "evc-mesh-test", resAttrs[string(semconv.ServiceNameKey)])
	assert.Equal(t, "v0.9.0", resAttrs[string(semconv.ServiceVersionKey)])
}

func TestNewTracerProvider_SamplerAndDefaults(t *testing.T) {
	t.Run("zero ratio drops root spans and blank service falls back", func(t *testing.T) {
		exp := tracetest.NewInMemoryExporter()
		tp, err := NewTracerProvider(
			context.Background(),
			config.OTelConfig{
				ServiceName: "  ",
				SampleRatio: -0.5, // clamps to 0.0
			},
			"",
			WithSpanExporter(exp),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

		_, span := tp.Tracer("unit").Start(context.Background(), "dropped")
		assert.False(t, span.IsRecording())
		assert.False(t, span.SpanContext().IsSampled())
		span.End()

		require.NoError(t, tp.ForceFlush(context.Background()))
		assert.Empty(t, exp.GetSpans())
	})

	t.Run("NaN and >1 ratios clamp to 1.0", func(t *testing.T) {
		for _, ratio := range []float64{math.NaN(), 2.5} {
			exp := tracetest.NewInMemoryExporter()
			tp, err := NewTracerProvider(
				context.Background(),
				config.OTelConfig{
					ServiceName: "svc",
					SampleRatio: ratio,
				},
				"1.0.0",
				WithSpanExporter(exp),
			)
			require.NoError(t, err)
			_, span := tp.Tracer("unit").Start(context.Background(), "kept")
			assert.True(t, span.SpanContext().IsValid())
			span.End()
			require.NoError(t, tp.ForceFlush(context.Background()))
			assert.Len(t, exp.GetSpans(), 1)
			require.NoError(t, tp.Shutdown(context.Background()))
		}
	})

	t.Run("empty endpoint without exporter errors", func(t *testing.T) {
		_, err := NewTracerProvider(context.Background(), config.OTelConfig{}, "1.0.0")
		require.Error(t, err)
	})
}

func TestInit_EnabledExportsOverOTLPHTTP(t *testing.T) {
	restoreGlobalOTel(t)

	var hits atomic.Int32
	var gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gotPath.Store(r.URL.Path)
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	shutdown, err := Init(context.Background(), config.OTelConfig{
		Endpoint:    srv.URL,
		ServiceName: "evc-mesh-api",
		Insecure:    true,
		SampleRatio: 1.0,
	}, "1.0.0")
	require.NoError(t, err)

	pCtx, span := otel.Tracer("test").Start(context.Background(), "http-export-span")
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(pCtx, carrier)
	assert.Contains(t, carrier.Get("traceparent"), span.SpanContext().TraceID().String())
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, shutdown(ctx))

	assert.Equal(t, int32(1), hits.Load())
	assert.Equal(t, "/v1/traces", gotPath.Load())
}

func TestInit_EndpointFormatsAndValidation(t *testing.T) {
	restoreGlobalOTel(t)

	t.Run("custom base path appends /v1/traces", func(t *testing.T) {
		var gotPath atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			gotPath.Store(r.URL.Path)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		shutdown, err := Init(context.Background(), config.OTelConfig{
			Endpoint:    srv.URL + "/collector",
			ServiceName: "evc-mesh-api",
			SampleRatio: 1.0,
		}, "1.0.0")
		require.NoError(t, err)
		_, span := otel.Tracer("test").Start(context.Background(), "subpath")
		span.End()
		require.NoError(t, shutdown(context.Background()))
		assert.Equal(t, "/collector/v1/traces", gotPath.Load())
	})

	t.Run("host:port without scheme succeeds", func(t *testing.T) {
		shutdown, err := Init(context.Background(), config.OTelConfig{
			Endpoint:    "127.0.0.1:4318",
			ServiceName: "evc-mesh-api",
			Insecure:    true,
			SampleRatio: 1.0,
		}, "1.0.0")
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = shutdown(ctx)
	})

	t.Run("https scheme with insecure flag", func(t *testing.T) {
		shutdown, err := Init(context.Background(), config.OTelConfig{
			Endpoint:    "https://127.0.0.1:4318/v1/traces",
			ServiceName: "evc-mesh-api",
			Insecure:    true,
			SampleRatio: 1.0,
		}, "1.0.0")
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = shutdown(ctx)
	})

	t.Run("invalid URL and unsupported scheme fail cleanly", func(t *testing.T) {
		_, err := Init(context.Background(), config.OTelConfig{Endpoint: "://bad"}, "1.0.0")
		require.Error(t, err)

		_, err = Init(context.Background(), config.OTelConfig{Endpoint: "ftp://collector:4318"}, "1.0.0")
		require.Error(t, err)
	})
}

func TestInstrumentRedis(t *testing.T) {
	restoreGlobalOTel(t)

	exp := tracetest.NewInMemoryExporter()
	tp, err := NewTracerProvider(
		context.Background(),
		config.OTelConfig{ServiceName: "redis-test", SampleRatio: 1.0},
		"1.0.0",
		WithSpanExporter(exp),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)

	mr := miniredis.RunT(t)

	t.Run("disabled config is a no-op", func(t *testing.T) {
		InstrumentRedis(nil, config.OTelConfig{Endpoint: "http://localhost:4318"})

		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		InstrumentRedis(rdb, config.OTelConfig{})

		require.NoError(t, rdb.Set(context.Background(), "k1", "v1", 0).Err())
		require.NoError(t, tp.ForceFlush(context.Background()))
		assert.Empty(t, exp.GetSpans())
	})

	t.Run("enabled config captures tracing spans without db.statement", func(t *testing.T) {
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		InstrumentRedis(rdb, config.OTelConfig{Endpoint: "http://localhost:4318"})

		require.NoError(t, rdb.Set(context.Background(), "secret-key", "secret-val", 0).Err())
		val, getErr := rdb.Get(context.Background(), "secret-key").Result()
		require.NoError(t, getErr)
		assert.Equal(t, "secret-val", val)

		require.NoError(t, tp.ForceFlush(context.Background()))
		spans := exp.GetSpans()
		require.GreaterOrEqual(t, len(spans), 2)

		var names []string
		for _, s := range spans {
			names = append(names, s.Name)
			for _, attr := range s.Attributes {
				assert.NotEqual(t, "db.statement", string(attr.Key), "raw redis arguments must not be recorded")
			}
		}
		assert.Contains(t, names, "set")
		assert.Contains(t, names, "get")
	})

	t.Run("unsupported universal client logs warning safely", func(t *testing.T) {
		var fake redis.UniversalClient = struct{ redis.UniversalClient }{}
		assert.NotPanics(t, func() {
			InstrumentRedis(fake, config.OTelConfig{Endpoint: "http://localhost:4318"})
		})
	})
}
