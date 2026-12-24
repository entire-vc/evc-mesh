package eventbus

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

type fakeEventBusRepo struct {
	repository.EventBusMessageRepository

	createFn        func(context.Context, *domain.EventBusMessage) error
	upsertFn        func(context.Context, *domain.EventBusMessage) error
	deleteExpiredFn func(context.Context) (int64, error)
}

func (r *fakeEventBusRepo) Create(ctx context.Context, msg *domain.EventBusMessage) error {
	if r.createFn != nil {
		return r.createFn(ctx, msg)
	}
	return nil
}

func (r *fakeEventBusRepo) Upsert(ctx context.Context, msg *domain.EventBusMessage) error {
	if r.upsertFn != nil {
		return r.upsertFn(ctx, msg)
	}
	return nil
}

func (r *fakeEventBusRepo) DeleteExpired(ctx context.Context) (int64, error) {
	if r.deleteExpiredFn != nil {
		return r.deleteExpiredFn(ctx)
	}
	return 0, nil
}

type fakeJetStream struct {
	jetstream.JetStream

	publishFn                func(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error)
	publishMsgFn             func(context.Context, *nats.Msg, ...jetstream.PublishOpt) (*jetstream.PubAck, error)
	createOrUpdateConsumerFn func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error)
}

func (f *fakeJetStream) Publish(ctx context.Context, subject string, payload []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if f.publishFn != nil {
		return f.publishFn(ctx, subject, payload, opts...)
	}
	return &jetstream.PubAck{Sequence: 1}, nil
}

func (f *fakeJetStream) PublishMsg(ctx context.Context, msg *nats.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if f.publishMsgFn != nil {
		return f.publishMsgFn(ctx, msg, opts...)
	}
	return &jetstream.PubAck{Sequence: 1}, nil
}

func (f *fakeJetStream) CreateOrUpdateConsumer(ctx context.Context, stream string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	if f.createOrUpdateConsumerFn != nil {
		return f.createOrUpdateConsumerFn(ctx, stream, cfg)
	}
	return &fakeConsumer{}, nil
}

type fakeConsumer struct {
	jetstream.Consumer

	fetchFn func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error)
}

func (f *fakeConsumer) Fetch(batch int, opts ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	if f.fetchFn != nil {
		return f.fetchFn(batch, opts...)
	}
	return newFakeMsgBatch(nil, nil), nil
}

type fakeMsgBatch struct {
	jetstream.MessageBatch

	ch  chan jetstream.Msg
	err error
}

func newFakeMsgBatch(msgs []jetstream.Msg, err error) *fakeMsgBatch {
	ch := make(chan jetstream.Msg, len(msgs))
	for _, m := range msgs {
		ch <- m
	}
	close(ch)
	return &fakeMsgBatch{ch: ch, err: err}
}

func (b *fakeMsgBatch) Messages() <-chan jetstream.Msg { return b.ch }
func (b *fakeMsgBatch) Error() error                   { return b.err }

type fakeMsg struct {
	jetstream.Msg

	data  []byte
	ackFn func() error
}

func (m *fakeMsg) Data() []byte { return m.data }
func (m *fakeMsg) Ack() error {
	if m.ackFn != nil {
		return m.ackFn()
	}
	return nil
}

func TestEventBus_PublishEvent_And_Subscribe(t *testing.T) {
	buf := captureLog(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	msg := &domain.EventBusMessage{
		ID:        uuid.New(),
		EventType: domain.EventTypeStatusChange,
		Payload:   json.RawMessage(`{"ok":true}`),
	}

	js := &fakeJetStream{
		publishFn: func(_ context.Context, _ string, _ []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
			return &jetstream.PubAck{Sequence: 42}, nil
		},
		createOrUpdateConsumerFn: func(_ context.Context, _ string, cfg jetstream.ConsumerConfig) (jetstream.Consumer, error) {
			assert.Equal(t, SubjectWildcard, cfg.FilterSubject)
			return &fakeConsumer{}, nil
		},
	}

	t.Run("success and subscribe", func(t *testing.T) {
		buf.Reset()
		eb := &EventBus{js: js, rdb: rdb, repo: &fakeEventBusRepo{}}
		require.NoError(t, eb.PublishEvent(context.Background(), msg, "ws", "proj"))

		c, err := eb.Subscribe(context.Background(), uuid.New(), "")
		require.NoError(t, err)
		require.NotNil(t, c)

		logs := buf.String()
		assert.Contains(t, logs, "eventbus published event")
		assert.Contains(t, logs, "seq=42")
		assert.Contains(t, logs, "eventbus created durable consumer")
	})

	t.Run("persist failure warns without returning error", func(t *testing.T) {
		buf.Reset()
		eb := &EventBus{
			js:   js,
			rdb:  rdb,
			repo: &fakeEventBusRepo{createFn: func(context.Context, *domain.EventBusMessage) error { return errors.New("pg down") }},
		}
		require.NoError(t, eb.PublishEvent(context.Background(), msg, "ws", "proj"))
		assert.Contains(t, buf.String(), "eventbus failed to persist event to PostgreSQL")
	})

	t.Run("redis failure warns even if jetstream also fails", func(t *testing.T) {
		buf.Reset()
		closedMR := miniredis.RunT(t)
		closedRDB := redis.NewClient(&redis.Options{Addr: closedMR.Addr()})
		closedMR.Close()
		defer func() { _ = closedRDB.Close() }()

		failingJS := &fakeJetStream{
			publishFn: func(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
				return nil, errors.New("nats down")
			},
		}
		eb := &EventBus{js: failingJS, rdb: closedRDB, repo: &fakeEventBusRepo{}}
		err := eb.PublishEvent(context.Background(), msg, "ws", "proj")
		require.Error(t, err)
		assert.Contains(t, buf.String(), "eventbus failed to broadcast event to Redis")
	})
}

func TestEventBus_CleanupAndShutdown(t *testing.T) {
	buf := captureLog(t)

	t.Run("cleanupExpired batches and error", func(t *testing.T) {
		buf.Reset()
		var calls atomic.Int32
		eb := &EventBus{
			repo: &fakeEventBusRepo{
				deleteExpiredFn: func(context.Context) (int64, error) {
					if calls.Add(1) == 1 {
						return 7, nil
					}
					return 0, nil
				},
			},
		}
		eb.cleanupExpired(context.Background())
		assert.Contains(t, buf.String(), "eventbus cleanup deleted expired events")
		assert.Contains(t, buf.String(), "count=7")

		buf.Reset()
		eb.repo = &fakeEventBusRepo{
			deleteExpiredFn: func(context.Context) (int64, error) {
				return 0, errors.New("cleanup db err")
			},
		}
		eb.cleanupExpired(context.Background())
		assert.Contains(t, buf.String(), "eventbus cleanup delete expired failed")
	})

	t.Run("start ticks cleanup and close logs redis close error", func(t *testing.T) {
		buf.Reset()
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		// Pre-close so eb.Close() observes an error from rdb.Close().
		require.NoError(t, rdb.Close())

		tickSeen := make(chan struct{}, 1)
		var repoCalls atomic.Int32
		eb := &EventBus{
			js: &fakeJetStream{
				createOrUpdateConsumerFn: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
					return nil, errors.New("consumer err")
				},
			},
			rdb: rdb,
			repo: &fakeEventBusRepo{
				deleteExpiredFn: func(context.Context) (int64, error) {
					if repoCalls.Add(1) == 1 {
						select {
						case tickSeen <- struct{}{}:
						default:
						}
					}
					return 2, nil
				},
			},
			cfg: EventBusConfig{
				CleanupInterval: 5 * time.Millisecond,
			},
		}
		eb.Start()
		select {
		case <-tickSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("cleanup ticker did not fire")
		}
		require.NoError(t, eb.Close())

		logs := buf.String()
		assert.Contains(t, logs, "eventbus background workers started")
		assert.Contains(t, logs, "eventbus pgwriter failed to create consumer")
		assert.Contains(t, logs, "eventbus cleanup worker shutting down")
		assert.Contains(t, logs, "eventbus error closing Redis")
		assert.Contains(t, logs, "eventbus shutdown complete")
	})
}

func TestEventBus_PGWriter_MessagesAndErrors(t *testing.T) {
	buf := captureLog(t)

	t.Run("processPGWriterMessage branches", func(t *testing.T) {
		buf.Reset()
		var ackedMalformed atomic.Bool
		eb := &EventBus{repo: &fakeEventBusRepo{}}

		eb.processPGWriterMessage(context.Background(), &fakeMsg{
			data:  []byte("{not-json"),
			ackFn: func() error { ackedMalformed.Store(true); return nil },
		})
		assert.True(t, ackedMalformed.Load())
		assert.Contains(t, buf.String(), "eventbus pgwriter failed to unmarshal message")

		buf.Reset()
		payload, err := json.Marshal(domain.EventBusMessage{ID: uuid.New()})
		require.NoError(t, err)
		eb.repo = &fakeEventBusRepo{
			upsertFn: func(context.Context, *domain.EventBusMessage) error { return errors.New("upsert err") },
		}
		eb.processPGWriterMessage(context.Background(), &fakeMsg{
			data:  payload,
			ackFn: func() error { return errors.New("ack err") },
		})
		logs := buf.String()
		assert.Contains(t, logs, "eventbus pgwriter event persist error")
		assert.Contains(t, logs, "eventbus pgwriter failed to ack message")
	})

	t.Run("runPGWriter fetch error, batch processing, batch error, shutdown", func(t *testing.T) {
		buf.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		payload, err := json.Marshal(domain.EventBusMessage{ID: uuid.New()})
		require.NoError(t, err)

		var fetchStep atomic.Int32
		doneCh := make(chan struct{}, 1)
		consumer := &fakeConsumer{
			fetchFn: func(int, ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
				switch fetchStep.Add(1) {
				case 1:
					return nil, errors.New("transient fetch error")
				case 2:
					return newFakeMsgBatch([]jetstream.Msg{&fakeMsg{data: payload}}, errors.New("batch err")), nil
				default:
					cancel()
					select {
					case doneCh <- struct{}{}:
					default:
					}
					return newFakeMsgBatch(nil, nil), nil
				}
			},
		}

		eb := &EventBus{
			js: &fakeJetStream{
				createOrUpdateConsumerFn: func(context.Context, string, jetstream.ConsumerConfig) (jetstream.Consumer, error) {
					return consumer, nil
				},
			},
			repo: &fakeEventBusRepo{},
			cfg: EventBusConfig{
				PGWriterBatchSize: 10,
				PGWriterInterval:  10 * time.Millisecond,
			},
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			eb.runPGWriter(ctx)
		}()

		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("pgwriter did not finish fetch cycle")
		}
		wg.Wait()

		logs := buf.String()
		assert.Contains(t, logs, "eventbus pgwriter worker starting")
		assert.Contains(t, logs, "eventbus pgwriter fetch error")
		assert.Contains(t, logs, "eventbus pgwriter batch error")
		assert.Contains(t, logs, "eventbus pgwriter worker shutting down")
	})
}

func TestEventBus_OTelTracingAndTraceparentInjection(t *testing.T) {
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
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	t.Run("publishTransport creates producer span and injects W3C traceparent", func(t *testing.T) {
		exp.Reset()
		var capturedMsg *nats.Msg
		js := &fakeJetStream{
			publishMsgFn: func(_ context.Context, m *nats.Msg, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
				capturedMsg = m
				return &jetstream.PubAck{Sequence: 9}, nil
			},
		}
		eb := &EventBus{js: js, rdb: rdb, repo: &fakeEventBusRepo{}}

		parentCtx, parentSpan := tp.Tracer("http").Start(context.Background(), "parent-http")
		msg := &domain.EventBusMessage{
			ID:        uuid.New(),
			EventType: domain.EventTypeStatusChange,
			Payload:   json.RawMessage(`{"ok":true}`),
		}
		require.NoError(t, eb.PublishEvent(parentCtx, msg, "ws", "proj"))
		parentSpan.End()

		require.NotNil(t, capturedMsg)
		tpHeader := capturedMsg.Header.Get("traceparent")
		assert.NotEmpty(t, tpHeader)
		assert.Contains(t, tpHeader, parentSpan.SpanContext().TraceID().String())

		// Verify W3C round-trip extraction via natsHeaderCarrier.
		carrier := natsHeaderCarrier(capturedMsg.Header)
		assert.Contains(t, carrier.Keys(), "traceparent")
		extractedCtx := otel.GetTextMapPropagator().Extract(context.Background(), carrier)
		extractedSC := trace.SpanContextFromContext(extractedCtx)
		assert.True(t, extractedSC.IsValid())
		assert.Equal(t, parentSpan.SpanContext().TraceID(), extractedSC.TraceID())

		spans := exp.GetSpans()
		require.GreaterOrEqual(t, len(spans), 2)
		var producerSpan *tracetest.SpanStub
		for i := range spans {
			if spans[i].SpanKind == trace.SpanKindProducer {
				producerSpan = &spans[i]
				break
			}
		}
		require.NotNil(t, producerSpan)
		assert.Equal(t, "publish events.ws.proj.status_change", producerSpan.Name)
		assert.Equal(t, extractedSC.SpanID(), producerSpan.SpanContext.SpanID())
	})

	t.Run("publishTransport records error on PublishMsg failure", func(t *testing.T) {
		exp.Reset()
		js := &fakeJetStream{
			publishMsgFn: func(context.Context, *nats.Msg, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
				return nil, errors.New("nats write failed")
			},
		}
		eb := &EventBus{js: js, rdb: rdb, repo: &fakeEventBusRepo{}}

		msg := &domain.EventBusMessage{
			ID:        uuid.New(),
			EventType: domain.EventTypeStatusChange,
			Payload:   json.RawMessage(`{"ok":true}`),
		}
		err := eb.PublishCommittedEvent(context.Background(), msg, "ws", "proj")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nats write failed")

		spans := exp.GetSpans()
		require.Len(t, spans, 1)
		assert.Equal(t, codes.Error, spans[0].Status.Code)
	})
}
