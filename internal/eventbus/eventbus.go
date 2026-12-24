// Package eventbus provides NATS JetStream integration for the inter-agent
// event bus. It handles publishing, subscribing, and persistence of events.
package eventbus

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/telemetry"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// Publisher is the interface exposed by EventBus for publishing events.
// This is used by the service layer to avoid a hard dependency on the
// concrete EventBus type.
type Publisher interface {
	PublishEvent(ctx context.Context, msg *domain.EventBusMessage, workspaceSlug, projectSlug string) error
}

// EventBus manages the NATS JetStream event bus, Redis pub/sub broadcast,
// and PostgreSQL persistence for events.
type EventBus struct {
	nc       *nats.Conn
	js       jetstream.JetStream
	stream   jetstream.Stream
	rdb      *redis.Client
	repo     repository.EventBusMessageRepository
	cfg      EventBusConfig
	cancelFn context.CancelFunc
	wg       sync.WaitGroup
}

// Verify EventBus implements Publisher at compile time.
var _ Publisher = (*EventBus)(nil)

// New creates a new EventBus. It connects to NATS and Redis, ensures
// the JetStream stream exists, but does NOT start background workers.
// Call Start() to begin the PG writer and cleanup workers.
func New(ctx context.Context, cfg EventBusConfig, repo repository.EventBusMessageRepository) (*EventBus, error) {
	cfg.applyDefaults()

	// Connect to NATS.
	nc, err := nats.Connect(cfg.NATSUrl,
		nats.Name("evc-mesh-eventbus"),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				slog.Warn("eventbus NATS disconnected", "error", err)
			}
		}),
		nats.ReconnectHandler(func(_ *nats.Conn) {
			slog.Info("eventbus NATS reconnected")
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NATS at %s: %w", cfg.NATSUrl, err)
	}
	slog.Info("eventbus connected to NATS", "url", cfg.NATSUrl)

	// Create JetStream context.
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("failed to create JetStream context: %w", err)
	}

	// Ensure stream exists.
	stream, err := ensureStream(ctx, js, cfg)
	if err != nil {
		nc.Close()
		return nil, err
	}

	// Connect to Redis.
	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})
	telemetry.InstrumentRedis(rdb, cfg.OTel)

	if err := rdb.Ping(ctx).Err(); err != nil {
		nc.Close()
		return nil, fmt.Errorf("failed to connect to Redis at %s: %w", cfg.RedisAddr, err)
	}
	slog.Info("eventbus connected to Redis", "addr", cfg.RedisAddr)

	return &EventBus{
		nc:     nc,
		js:     js,
		stream: stream,
		rdb:    rdb,
		repo:   repo,
		cfg:    cfg,
	}, nil
}

// PublishEvent publishes an event to NATS JetStream, persists it to PostgreSQL,
// and broadcasts it to Redis pub/sub for WebSocket distribution.
//
// workspaceSlug and projectSlug are used to construct the NATS subject.
// The msg must have a valid ID (used as Nats-Msg-Id for deduplication).
func (eb *EventBus) PublishEvent(ctx context.Context, msg *domain.EventBusMessage, workspaceSlug, projectSlug string) error {
	if err := eb.publishTransport(ctx, msg, workspaceSlug, projectSlug); err != nil {
		return err
	}
	if err := eb.repo.Create(ctx, msg); err != nil {
		slog.WarnContext(ctx, "eventbus failed to persist event to PostgreSQL", "event_id", msg.ID, "error", err)
	}
	return nil
}

// PublishExtensionEvent publishes one already-serialised event to an extension
// connection's subject (see ExtensionSubject). msgID dedups a redelivery inside
// the stream's duplicate window. It does not touch Redis or the events table:
// an extension delivery is not a workspace event.
func (eb *EventBus) PublishExtensionEvent(ctx context.Context, subject string, data []byte, msgID string) error {
	if _, _, err := eb.publishJetStream(ctx, subject, data, msgID); err != nil {
		return fmt.Errorf("failed to publish to NATS subject %s: %w", subject, err)
	}
	return nil
}

func (eb *EventBus) publishTransport(ctx context.Context, msg *domain.EventBusMessage, workspaceSlug, projectSlug string) error {
	// 1. Serialize the event once; NATS and Redis both send this exact payload.
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal event: %w", err)
	}

	// 2. Broadcast to Redis pub/sub for WebSocket consumers FIRST and
	// unconditionally, ahead of the NATS publish below. Live WebSocket
	// delivery and JetStream's durable agent-consumer stream are two
	// independent transports for the same event, and one's health must
	// never gate the other's. Before this fix, the Redis broadcast lived
	// after the NATS publish and was skipped entirely whenever that publish
	// errored (JetStream store under disk/I-O pressure, a network blip to
	// the broker, etc.) — every WebSocket client went silently, permanently
	// dark for that event, while the HTTP request that triggered it still
	// returned 200/201 as if nothing were wrong. That is the exact defect
	// Caught as "the workspace owner received no event for a task
	// created in their own workspace": not a timing flake, an early return
	// that dropped the WS fan-out whenever JetStream misbehaved.
	redisChannel := fmt.Sprintf("ws:%s", workspaceSlug)
	if pubErr := eb.rdb.Publish(ctx, redisChannel, data).Err(); pubErr != nil {
		slog.WarnContext(ctx, "eventbus failed to broadcast event to Redis", "event_id", msg.ID, "channel", redisChannel, "error", pubErr)
	}

	// 3. Publish to NATS JetStream with dedup ID (durable delivery for agent
	// consumers). A failure here is reported as before — the caller falls
	// back to a direct PostgreSQL write — but it no longer un-does the
	// Redis broadcast that already happened above.
	subject := BuildSubject(workspaceSlug, projectSlug, string(msg.EventType))
	ack, spanCtx, err := eb.publishJetStream(ctx, subject, data, msg.ID.String())
	if err != nil {
		return fmt.Errorf("failed to publish to NATS subject %s: %w", subject, err)
	}
	slog.InfoContext(spanCtx, "eventbus published event", "event_id", msg.ID, "subject", subject, "seq", ack.Sequence)

	return nil
}

// natsHeaderCarrier adapts case-sensitive nats.Header to propagation.TextMapCarrier
// so W3C traceparent/tracestate/baggage keys keep their canonical lowercase names.
type natsHeaderCarrier nats.Header

func (c natsHeaderCarrier) Get(key string) string {
	return nats.Header(c).Get(key)
}

func (c natsHeaderCarrier) Set(key, val string) {
	nats.Header(c).Set(key, val)
}

func (c natsHeaderCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

func (eb *EventBus) publishJetStream(ctx context.Context, subject string, data []byte, msgID string) (*jetstream.PubAck, context.Context, error) {
	spanCtx, span := otel.Tracer("github.com/entire-vc/evc-mesh/internal/eventbus").Start(
		ctx,
		"publish "+subject,
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(
			semconv.MessagingSystemNameKey.String("nats"),
			semconv.MessagingDestinationName(subject),
			semconv.MessagingMessageID(msgID),
			semconv.MessagingOperationName("publish"),
		),
	)
	defer span.End()

	if !span.SpanContext().IsValid() {
		ack, err := eb.js.Publish(ctx, subject, data, jetstream.WithMsgID(msgID))
		return ack, ctx, err
	}

	natsMsg := &nats.Msg{
		Subject: subject,
		Data:    data,
		Header:  make(nats.Header),
	}
	otel.GetTextMapPropagator().Inject(spanCtx, natsHeaderCarrier(natsMsg.Header))

	ack, err := eb.js.PublishMsg(spanCtx, natsMsg, jetstream.WithMsgID(msgID))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, spanCtx, err
	}
	return ack, spanCtx, nil
}

// PublishCommittedEvent delivers an outbox message with its original ID. The
// PostgreSQL feed sink is already committed and keyed by that ID. JetStream
// deduplicates retries within its window; consumers use ID for durable dedup
// across longer crash/outage windows. Redis is a transient fan-out.
func (eb *EventBus) PublishCommittedEvent(ctx context.Context, msg *domain.EventBusMessage, workspaceSlug, projectSlug string) error {
	return eb.publishTransport(ctx, msg, workspaceSlug, projectSlug)
}

// GetEvents retrieves events from PostgreSQL using the repository.
func (eb *EventBus) GetEvents(ctx context.Context, projectID uuid.UUID, filter repository.EventBusMessageFilter, limit int) ([]domain.EventBusMessage, error) {
	if limit <= 0 {
		limit = 50
	}

	pg := pagination.Params{
		Page:     1,
		PageSize: limit,
		SortBy:   "created_at",
		SortDir:  "desc",
	}

	page, err := eb.repo.List(ctx, projectID, filter, pg)
	if err != nil {
		return nil, err
	}

	return page.Items, nil
}

// Subscribe creates a durable pull consumer for an agent on the MESH_EVENTS stream.
// The consumer name is derived from the agent ID for durability.
// The caller receives a jetstream.Consumer that can be used to fetch messages.
func (eb *EventBus) Subscribe(ctx context.Context, agentID uuid.UUID, filterSubject string) (jetstream.Consumer, error) {
	consumerName := fmt.Sprintf("agent-%s", agentID.String())

	if filterSubject == "" {
		filterSubject = SubjectWildcard
	}

	consumer, err := eb.js.CreateOrUpdateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		Durable:       consumerName,
		FilterSubject: filterSubject,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxDeliver:    5,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create consumer %s: %w", consumerName, err)
	}

	slog.Info("eventbus created durable consumer", "consumer", consumerName, "filter", filterSubject)
	return consumer, nil
}

// Start launches background workers (PG writer and cleanup).
func (eb *EventBus) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	eb.cancelFn = cancel

	eb.wg.Add(2)

	go func() {
		defer eb.wg.Done()
		eb.runPGWriter(ctx)
	}()

	go func() {
		defer eb.wg.Done()
		eb.runCleanup(ctx)
	}()

	slog.Info("eventbus background workers started")
}

// Close gracefully shuts down the event bus, stopping background workers
// and closing NATS and Redis connections.
func (eb *EventBus) Close() error {
	slog.Info("eventbus shutting down")

	if eb.cancelFn != nil {
		eb.cancelFn()
	}
	eb.wg.Wait()

	if eb.rdb != nil {
		if err := eb.rdb.Close(); err != nil {
			slog.Warn("eventbus error closing Redis", "error", err)
		}
	}

	if eb.nc != nil {
		eb.nc.Close()
	}

	slog.Info("eventbus shutdown complete")
	return nil
}
