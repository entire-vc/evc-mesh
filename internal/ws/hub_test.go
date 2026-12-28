package ws

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// subscribedClient registers a client on the hub with the given subscriptions.
func subscribedClient(h *Hub, userID uuid.UUID, channels ...string) *Client {
	c := NewClient(nil, h, Principal{UserID: userID, WorkspaceSlug: "ws-mine"}, nil)
	for _, ch := range channels {
		c.Subscriptions[ch] = true
	}
	h.clients.Store(c.ID, c)
	return c
}

func received(c *Client) bool {
	select {
	case <-c.Send:
		return true
	default:
		return false
	}
}

// TestHub_FanOut_PersonalChannelIsExactMatchOnly is the regression test for the
// agent-chat leak: a chat event published on one user's personal channel carries
// the project_id of its thread, and the project fallback delivered it to every
// member watching that project.
func TestHub_FanOut_PersonalChannelIsExactMatchOnly(t *testing.T) {
	h := NewHub(nil)
	project := uuid.New().String()
	owner := uuid.New()
	other := uuid.New()

	ownerClient := subscribedClient(h, owner, "ws:ws-mine", "project:"+project, personalChannelPrefix+owner.String())
	otherClient := subscribedClient(h, other, "ws:ws-mine", "project:"+project, personalChannelPrefix+other.String())

	h.fanOut(&redis.Message{
		Channel: personalChannelPrefix + owner.String(),
		Payload: `{"event_type":"chat.message.created","project_id":"` + project + `"}`,
	})

	assert.True(t, received(ownerClient), "owner must get their own personal event")
	assert.False(t, received(otherClient), "another project member must not get someone else's personal event")
}

// TestHub_FanOut_WorkspaceEventReachesProjectSubscribers pins the existing
// contract for project events published on the workspace channel.
func TestHub_FanOut_WorkspaceEventReachesProjectSubscribers(t *testing.T) {
	h := NewHub(nil)
	f := newProjectAccessFixture()
	project := f.project.String()

	projectOnly := clientOn(h, f.authz, f.member, "project:"+project)
	workspace := clientOn(h, f.authz, f.admin, "ws:"+f.slug)
	unrelated := clientOn(h, f.authz, f.member, "project:"+uuid.New().String())

	h.fanOut(&redis.Message{
		Channel: "ws:" + f.slug,
		Payload: `{"event_type":"task.updated","project_id":"` + project + `"}`,
	})

	assert.True(t, received(projectOnly), "project subscriber must get project events")
	assert.True(t, received(workspace), "workspace subscriber must get workspace events")
	assert.False(t, received(unrelated), "subscriber of another project must not get them")
}

// dashboard.updated (Dashboards §6.2) carries no project_id: it reaches every
// subscriber of the workspace channel and no one outside it.
func TestHub_FanOut_DashboardUpdatedReachesWorkspaceSubscribers(t *testing.T) {
	h := NewHub(nil)
	member := subscribedClient(h, uuid.New(), "ws:ws-mine")
	projectOnly := subscribedClient(h, uuid.New(), "project:"+uuid.New().String())
	otherWorkspace := subscribedClient(h, uuid.New(), "ws:ws-other")

	h.fanOut(&redis.Message{
		Channel: "ws:ws-mine",
		Payload: `{"event_type":"dashboard.updated","workspace_id":"` + uuid.New().String() + `","id":"` + uuid.New().String() + `","version":3}`,
	})

	select {
	case msg := <-member.Send:
		assert.Contains(t, string(msg), `"dashboard.updated"`)
		assert.Contains(t, string(msg), `"version":3`)
	default:
		t.Fatal("a workspace subscriber must get dashboard.updated")
	}
	assert.False(t, received(projectOnly), "no project_id: project-only subscribers are not addressed")
	assert.False(t, received(otherWorkspace), "another workspace must not get it")
}

// The default logger can receive writes from other goroutines while the test
// reads the captured output. Use the same lock for writes and snapshots.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureHubLogs(t *testing.T) *logBuffer {
	t.Helper()
	buf := &logBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func TestHub_FanOut_InvalidPayloadAndSlowClient(t *testing.T) {
	buf := captureHubLogs(t)

	h := NewHub(nil)
	h.fanOut(&redis.Message{Channel: "ws:ws-mine", Payload: `{not-json`})
	assert.Contains(t, buf.String(), "ws hub failed to parse event payload")

	slow := &Client{
		ID:            "slow-1",
		Send:          make(chan []byte, 1),
		Subscriptions: map[string]bool{"ws:ws-mine": true},
	}
	slow.Send <- []byte("occupied")
	h.clients.Store(slow.ID, slow)

	h.fanOut(&redis.Message{
		Channel: "ws:ws-mine",
		Payload: `{"event_type":"task.updated"}`,
	})
	assert.Contains(t, buf.String(), "ws hub dropping message for slow client")
}

func TestHub_Run_LifecycleAndSubscribeFailure(t *testing.T) {
	buf := captureHubLogs(t)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	// Subscribe error when context is already canceled.
	hErr := NewHub(rdb)
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	hErr.Run(cctx)
	assert.Contains(t, buf.String(), "ws hub failed to subscribe to Redis pub/sub")

	h := NewHub(rdb)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	c1 := NewClient(nil, h, Principal{UserID: uuid.New(), WorkspaceSlug: "ws-mine"}, nil)
	c2 := NewClient(nil, h, Principal{UserID: uuid.New(), WorkspaceSlug: "ws-mine"}, nil)
	h.register <- c1
	h.register <- c2
	require.Eventually(t, func() bool { return h.ClientCount() == 2 }, 2*time.Second, 10*time.Millisecond)

	h.unregister <- c1
	require.Eventually(t, func() bool { return h.ClientCount() == 1 }, 2*time.Second, 10*time.Millisecond)

	cancel()
	<-done

	out := buf.String()
	assert.Contains(t, out, "ws hub subscribed to Redis pub/sub")
	assert.Contains(t, out, "ws hub client registered")
	assert.Contains(t, out, "ws hub client unregistered")
	assert.Contains(t, out, "ws hub shutting down")
}
