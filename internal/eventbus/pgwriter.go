package eventbus

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// runPGWriter is a background goroutine that reads events from the NATS
// MESH_EVENTS stream via a durable pull consumer and upserts them into
// PostgreSQL. This ensures all events are persisted even if the inline
// write in PublishEvent failed.
func (eb *EventBus) runPGWriter(ctx context.Context) {
	slog.Info("eventbus pgwriter worker starting")

	// Create (or attach to) the pg-writer durable consumer.
	consumer, err := eb.js.CreateOrUpdateConsumer(ctx, StreamName, jetstream.ConsumerConfig{
		Durable:       PGWriterConsumer,
		FilterSubject: SubjectWildcard,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       30 * time.Second,
		MaxDeliver:    10,
	})
	if err != nil {
		slog.Error("eventbus pgwriter failed to create consumer", "error", err)
		return
	}

	batchSize := eb.cfg.PGWriterBatchSize
	fetchWait := eb.cfg.PGWriterInterval

	for {
		select {
		case <-ctx.Done():
			slog.Info("eventbus pgwriter worker shutting down")
			return
		default:
		}

		// Fetch a batch of messages from NATS.
		msgs, err := consumer.Fetch(batchSize,
			jetstream.FetchMaxWait(fetchWait),
		)
		if err != nil {
			// Context cancelled during shutdown is expected.
			if ctx.Err() != nil {
				return
			}
			slog.Warn("eventbus pgwriter fetch error", "error", err)
			time.Sleep(1 * time.Second)
			continue
		}

		for natsMsg := range msgs.Messages() {
			eb.processPGWriterMessage(ctx, natsMsg)
		}

		if fetchErr := msgs.Error(); fetchErr != nil {
			if ctx.Err() != nil {
				return
			}
			// Log non-timeout errors. Timeouts are normal when no messages are available.
			slog.Warn("eventbus pgwriter batch error", "error", fetchErr)
		}
	}
}

// processPGWriterMessage deserializes a NATS message into an EventBusMessage
// and upserts it into PostgreSQL. On success, the message is acked.
func (eb *EventBus) processPGWriterMessage(ctx context.Context, natsMsg jetstream.Msg) {
	var msg domain.EventBusMessage
	if err := json.Unmarshal(natsMsg.Data(), &msg); err != nil {
		slog.Error("eventbus pgwriter failed to unmarshal message", "error", err)
		// Ack the message to avoid redelivery of malformed data.
		_ = natsMsg.Ack()
		return
	}

	if err := eb.repo.Upsert(ctx, &msg); err != nil {
		slog.Error("eventbus pgwriter event persist error", "event_id", msg.ID, "error", err)
	}

	if err := natsMsg.Ack(); err != nil {
		slog.Error("eventbus pgwriter failed to ack message", "error", err)
	}
}
