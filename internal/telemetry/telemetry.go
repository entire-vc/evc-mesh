// Package telemetry configures opt-in OpenTelemetry distributed tracing.
// Prometheus /metrics instrumentation is intentionally excluded so existing
// metrics scraping stays untouched.
package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strings"

	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/entire-vc/evc-mesh/internal/config"
)

type options struct {
	exporter sdktrace.SpanExporter
}

// Option customizes tracer provider construction (primarily for tests).
type Option func(*options)

// WithSpanExporter overrides the OTLP HTTP span exporter (for example with
// tracetest.NewInMemoryExporter in tests).
func WithSpanExporter(exp sdktrace.SpanExporter) Option {
	return func(o *options) {
		o.exporter = exp
	}
}

// NewPropagator returns the W3C TraceContext + Baggage propagator used globally.
func NewPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

// Init configures the global OpenTelemetry TracerProvider and TextMapPropagator.
// When cfg.Enabled() is false, it installs a no-op TracerProvider and W3C
// propagator with zero network connections and zero background goroutines.
func Init(ctx context.Context, cfg config.OTelConfig, version string) (func(context.Context) error, error) {
	if !cfg.Enabled() {
		otel.SetTracerProvider(noop.NewTracerProvider())
		otel.SetTextMapPropagator(NewPropagator())
		return func(context.Context) error { return nil }, nil
	}

	tp, err := NewTracerProvider(ctx, cfg, version)
	if err != nil {
		return nil, err
	}
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(NewPropagator())
	return tp.Shutdown, nil
}

// NewTracerProvider constructs a configured *sdktrace.TracerProvider with a
// batch span processor, service resource attributes, and TraceIDRatioBased
// sampling.
func NewTracerProvider(ctx context.Context, cfg config.OTelConfig, version string, opts ...Option) (*sdktrace.TracerProvider, error) {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	exp := o.exporter
	if exp == nil {
		if !cfg.Enabled() {
			return nil, fmt.Errorf("telemetry: OTel endpoint is empty")
		}
		var err error
		exp, err = newOTLPExporter(ctx, cfg)
		if err != nil {
			return nil, err
		}
	}

	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = "evc-mesh-api"
	}
	attrs := []attribute.KeyValue{
		semconv.ServiceName(serviceName),
	}
	if v := strings.TrimSpace(version); v != "" {
		attrs = append(attrs, semconv.ServiceVersion(v))
	}

	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(semconv.SchemaURL, attrs...),
	)
	if err != nil {
		_ = exp.Shutdown(ctx)
		return nil, fmt.Errorf("telemetry: build resource: %w", err)
	}

	sampler := sdktrace.ParentBased(sdktrace.TraceIDRatioBased(clampSampleRatio(cfg.SampleRatio)))
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
	)
	return tp, nil
}

// InstrumentRedis attaches OpenTelemetry tracing hooks to rdb when cfg.Enabled()
// is true. It never registers metrics instrumentation.
func InstrumentRedis(rdb redis.UniversalClient, cfg config.OTelConfig) {
	if rdb == nil || !cfg.Enabled() {
		return
	}
	if err := redisotel.InstrumentTracing(rdb, redisotel.WithDBStatement(false)); err != nil {
		slog.Warn("telemetry: failed to instrument redis client", "error", err)
	}
}

func newOTLPExporter(ctx context.Context, cfg config.OTelConfig) (sdktrace.SpanExporter, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	var opts []otlptracehttp.Option

	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("telemetry: invalid OTEL_EXPORTER_OTLP_ENDPOINT %q", endpoint)
		}
		switch strings.ToLower(u.Scheme) {
		case "http":
			opts = append(opts, otlptracehttp.WithInsecure())
		case "https":
			if cfg.Insecure {
				opts = append(opts, otlptracehttp.WithInsecure())
			}
		default:
			return nil, fmt.Errorf("telemetry: unsupported OTEL_EXPORTER_OTLP_ENDPOINT scheme %q", u.Scheme)
		}
		opts = append(opts, otlptracehttp.WithEndpoint(u.Host))
		if urlPath := strings.TrimRight(u.Path, "/"); urlPath != "" {
			if !strings.HasSuffix(urlPath, "/v1/traces") {
				urlPath += "/v1/traces"
			}
			opts = append(opts, otlptracehttp.WithURLPath(urlPath))
		}
	} else {
		opts = append(opts, otlptracehttp.WithEndpoint(endpoint))
		if cfg.Insecure {
			opts = append(opts, otlptracehttp.WithInsecure())
		}
	}

	return otlptracehttp.New(ctx, opts...)
}

func clampSampleRatio(ratio float64) float64 {
	if math.IsNaN(ratio) {
		return 1.0
	}
	if ratio < 0 {
		return 0
	}
	if ratio > 1 {
		return 1
	}
	return ratio
}
