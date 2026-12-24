package eventbus

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestExtensionSubject(t *testing.T) {
	conn := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	got := ExtensionSubject("acme", conn, "task.updated")
	assert.Equal(t, "events.acme._ext.11111111-2222-3333-4444-555555555555.task.updated", got)
	// A project subject is events.{ws}.{project}.{type}; a project slug cannot
	// start with "_", so the two can never be the same subject.
	assert.NotEqual(t, BuildSubject("acme", "_ext", "task.updated"), got)
}

// mock: external boundary — NATS JetStream publish.
type stubJetStream struct {
	jetstream.JetStream
	subject string
	msg     *nats.Msg
	err     error
}

func (s *stubJetStream) Publish(_ context.Context, subject string, _ []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	s.subject = subject
	if s.err != nil {
		return nil, s.err
	}
	return &jetstream.PubAck{}, nil
}

func (s *stubJetStream) PublishMsg(_ context.Context, msg *nats.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	s.msg = msg
	s.subject = msg.Subject
	if s.err != nil {
		return nil, s.err
	}
	return &jetstream.PubAck{}, nil
}

func TestPublishExtensionEvent(t *testing.T) {
	js := &stubJetStream{}
	eb := &EventBus{js: js}
	require.NoError(t, eb.PublishExtensionEvent(context.Background(), "events.acme._ext.c.task.updated", []byte(`{}`), "m1"))
	assert.Equal(t, "events.acme._ext.c.task.updated", js.subject)
	assert.Nil(t, js.msg, "disabled tracing must keep Publish path without PublishMsg")

	js.err = errors.New("no stream")
	err := eb.PublishExtensionEvent(context.Background(), "events.acme._ext.c.task.updated", []byte(`{}`), "m2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "events.acme._ext.c.task.updated")
}

func TestPublishExtensionEvent_WithOTelTracing(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	js := &stubJetStream{}
	eb := &EventBus{js: js}

	require.NoError(t, eb.PublishExtensionEvent(context.Background(), "events.acme._ext.c.task.updated", []byte(`{}`), "m1"))
	require.NotNil(t, js.msg)
	assert.NotEmpty(t, js.msg.Header.Get("traceparent"))

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, trace.SpanKindProducer, spans[0].SpanKind)
	assert.Equal(t, "publish events.acme._ext.c.task.updated", spans[0].Name)
}
