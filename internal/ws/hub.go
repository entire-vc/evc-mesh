// Package ws implements a WebSocket hub that bridges Redis pub/sub events
// to connected browser clients for real-time UI updates.
package ws

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Hub manages WebSocket client connections and fans out events from
// Redis pub/sub to the appropriate clients based on their subscriptions.
type Hub struct {
	clients    sync.Map // map[string]*Client (clientID -> Client)
	register   chan *Client
	unregister chan *Client
	rdb        *redis.Client
}

// NewHub creates a new Hub with the given Redis client.
func NewHub(rdb *redis.Client) *Hub {
	return &Hub{
		register:   make(chan *Client, 64),
		unregister: make(chan *Client, 64),
		rdb:        rdb,
	}
}

// Run starts the hub's main loop. It subscribes to Redis pub/sub pattern
// ws:* and dispatches incoming events to connected clients.
// This method blocks and should be called in a goroutine.
func (h *Hub) Run(ctx context.Context) {
	// Subscribe to Redis pub/sub pattern for all workspace channels.
	pubsub := h.rdb.PSubscribe(ctx, "ws:*")
	defer func() {
		if err := pubsub.Close(); err != nil {
			slog.Warn("ws hub error closing Redis pub/sub", "error", err)
		}
	}()

	// Wait for subscription confirmation.
	_, err := pubsub.Receive(ctx)
	if err != nil {
		slog.Error("ws hub failed to subscribe to Redis pub/sub", "error", err)
		return
	}
	slog.Info("ws hub subscribed to Redis pub/sub", "pattern", "ws:*")

	redisCh := pubsub.Channel()

	for {
		select {
		case <-ctx.Done():
			slog.Info("ws hub shutting down")
			// Close all client connections.
			h.clients.Range(func(_, value any) bool {
				client := value.(*Client)
				close(client.Send)
				return true
			})
			return

		case client := <-h.register:
			h.clients.Store(client.ID, client)
			slog.Info("ws hub client registered", "client_id", client.ID, "user_id", client.UserID)

		case client := <-h.unregister:
			if _, loaded := h.clients.LoadAndDelete(client.ID); loaded {
				close(client.Send)
				slog.Info("ws hub client unregistered", "client_id", client.ID)
			}

		case msg := <-redisCh:
			h.fanOut(msg)
		}
	}
}

// fanOut dispatches a Redis pub/sub message to all clients subscribed
// to the matching workspace or project channel.
func (h *Hub) fanOut(msg *redis.Message) {
	// msg.Channel is e.g. "ws:my-workspace"
	// msg.Payload is the JSON event data.

	// Parse the event to determine project_id for channel matching.
	var event struct {
		ProjectID   string `json:"project_id"`
		WorkspaceID string `json:"workspace_id"`
		EventType   string `json:"event_type"`
		Subject     string `json:"subject"`
	}

	if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
		slog.Warn("ws hub failed to parse event payload", "error", err)
		return
	}

	// Build the outgoing WebSocket message.
	outMsg := OutgoingMessage{
		Type:      event.EventType,
		Channel:   msg.Channel,
		Data:      json.RawMessage(msg.Payload),
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}

	outBytes, err := json.Marshal(outMsg)
	if err != nil {
		slog.Error("ws hub failed to marshal outgoing message", "error", err)
		return
	}

	// Derive workspace channel from Redis channel (ws:slug -> workspace:slug).
	wsChannel := msg.Channel // e.g. "ws:my-workspace"
	personal := strings.HasPrefix(msg.Channel, personalChannelPrefix)

	// A frame about a project carries that project's data (task.created puts the
	// title in Changes, task.updated the changed fields), so it reaches only the
	// clients that may open the project — through ws:<slug> and project:<id>
	// alike. Events with no project are workspace-wide and pass as before.
	// EventBusMessage.ProjectID is a plain uuid, so "no project" arrives as the
	// nil uuid; an unparseable id is treated as a project nobody may see.
	var projectID uuid.UUID
	projectScoped := false
	projectChannel := ""
	// A personal channel (ws:user:<id>) goes only to its exact subscriber. Its
	// payload may still carry a project_id (chat threads, mentions); falling back
	// to project subscribers would hand one user's events to every member. Its
	// addressee is decided by the channel name, so the project rule is not applied.
	if event.ProjectID != "" && !personal {
		parsed, perr := uuid.Parse(event.ProjectID)
		if perr != nil || parsed != uuid.Nil {
			projectScoped = true
			projectID = parsed // uuid.Nil on a parse error: MayReceiveProject refuses it
			projectChannel = projectChannelPrefix + event.ProjectID
		}
	}

	h.clients.Range(func(_, value any) bool {
		client := value.(*Client)

		// Check if client is subscribed to this workspace or project.
		client.mu.RLock()
		subscribedToWS := client.Subscriptions[wsChannel]
		subscribedToProject := projectChannel != "" && client.Subscriptions[projectChannel]
		client.mu.RUnlock()

		if !subscribedToWS && !subscribedToProject {
			return true
		}
		if projectScoped && !client.MayReceiveProject(projectID) {
			return true
		}
		select {
		case client.Send <- outBytes:
		default:
			// Client send buffer is full; drop the message.
			slog.Warn("ws hub dropping message for slow client", "client_id", client.ID)
		}

		return true
	})
}

// ClientCount returns the number of currently connected clients.
func (h *Hub) ClientCount() int {
	count := 0
	h.clients.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}
