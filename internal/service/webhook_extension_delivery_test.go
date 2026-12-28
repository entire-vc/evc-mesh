package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/extsig"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
)

type fakeExtSubs struct {
	repository.ExtensionEventSubscriptionRepository
	subs []domain.ExtensionEventSubscription
}

func (f *fakeExtSubs) ListByEvent(_ context.Context, event string) ([]domain.ExtensionEventSubscription, error) {
	var out []domain.ExtensionEventSubscription
	for _, s := range f.subs {
		if s.Event == event {
			out = append(out, s)
		}
	}
	return out, nil
}

type fakeExtIntegrations struct {
	repository.IntegrationRepository
	conns map[uuid.UUID]*domain.IntegrationConfig
}

func (f *fakeExtIntegrations) GetByID(_ context.Context, id uuid.UUID) (*domain.IntegrationConfig, error) {
	return f.conns[id], nil
}

type fakeExtSecrets struct {
	repository.SecretMaterializer
	values []domain.MaterializedSecret
}

func (f *fakeExtSecrets) ResolveCurrentValues(context.Context, uuid.UUID, *uuid.UUID, *uuid.UUID) ([]domain.MaterializedSecret, error) {
	return f.values, nil
}

type extFixture struct {
	svc      *webhookService
	repo     *recordingWebhookRepo
	ws       uuid.UUID
	subID    uuid.UUID
	subsRepo *fakeExtSubs
}

func newExtFixture(t *testing.T, target string, secrets []domain.MaterializedSecret) *extFixture {
	t.Helper()
	ws, connID, subID := uuid.New(), uuid.New(), uuid.New()
	subs := &fakeExtSubs{subs: []domain.ExtensionEventSubscription{{
		ID: subID, ConnectionID: connID, Event: "task.updated",
		Delivery: domain.ExtensionDeliveryWebhook, Target: target, SecretRef: "ext-hook-secret",
	}}}
	conns := &fakeExtIntegrations{conns: map[uuid.UUID]*domain.IntegrationConfig{
		connID: {ID: connID, WorkspaceID: ws, IsActive: true},
	}}
	repo := &recordingWebhookRepo{}
	svc := &webhookService{
		repo:     repo,
		client:   newWebhookHTTPClient(func(net.IP) bool { return true }),
		backoffs: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
		ext:      &extensionDelivery{subs: subs, integrations: conns, secrets: &fakeExtSecrets{values: secrets}},
	}
	return &extFixture{svc: svc, repo: repo, ws: ws, subID: subID, subsRepo: subs}
}

func (f *extFixture) waitDeliveries(t *testing.T, n int) []*domain.WebhookDelivery {
	t.Helper()
	require.Eventually(t, func() bool {
		f.repo.mu.Lock()
		defer f.repo.mu.Unlock()
		return len(f.repo.deliveries) >= n
	}, 5*time.Second, 5*time.Millisecond)
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	return append([]*domain.WebhookDelivery(nil), f.repo.deliveries...)
}

// validSignature is the documented scheme (docs/webhooks.md): hex HMAC-SHA256
// of "{X-Mesh-Timestamp}.{body}" with Unix-seconds timestamp.
func validSignature(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// A receiver that verifies the signature the way an extension would: Mesh's
// task.updated delivery passes it, and the same receiver rejects a request
// with a corrupted signature (red control, so a pass is not a receiver that
// accepts anything).
func TestExtensionDelivery_SignedTaskUpdated(t *testing.T) {
	const secret = "whsec-test-value"
	var mu sync.Mutex
	var events []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !hmac.Equal([]byte(r.Header.Get("X-Mesh-Signature")), []byte(validSignature(secret, r.Header.Get("X-Mesh-Timestamp"), b))) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		events = append(events, r.Header.Get("X-Mesh-Event"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Red control: a corrupted signature is refused by this receiver.
	body := []byte(`{"task_id":"t1"}`)
	bad := validSignature(secret, "1700000000", body)
	bad = bad[:len(bad)-1] + map[bool]string{true: "1", false: "0"}[bad[len(bad)-1] == '0']
	req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
	req.Header.Set("X-Mesh-Signature", bad)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	f := newExtFixture(t, srv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: secret}})
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "t1"})

	ds := f.waitDeliveries(t, 1)
	require.Len(t, ds, 1)
	assert.True(t, ds[0].Success, "the receiver accepted the signature")
	assert.Equal(t, 1, ds[0].Attempt)
	require.NotNil(t, ds[0].SubscriptionID)
	assert.Equal(t, f.subID, *ds[0].SubscriptionID)
	assert.Equal(t, uuid.Nil, ds[0].WebhookID)
	assert.Equal(t, "task.updated", ds[0].EventType)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"task.updated"}, events)
}

// Every body an extension receives names its workspace (docs/webhooks.md):
// receivers such as Keep pick the signing secret by workspace_id and refuse a
// body without it. A payload that already carries workspace_id keeps it.
func TestExtensionDelivery_BodyCarriesWorkspaceID(t *testing.T) {
	bodies := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodies <- m
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	f := newExtFixture(t, srv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "v"}})
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "t1"})
	got := <-bodies
	assert.Equal(t, f.ws.String(), got["workspace_id"], "workspace_id added to a payload without it")
	assert.Equal(t, "t1", got["task_id"], "the event's own fields are unchanged")

	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "t2", "workspace_id": "kept"})
	got = <-bodies
	assert.Equal(t, "kept", got["workspace_id"], "a workspace_id set by the event is not overwritten")
}

// A redelivered event keeps its id (docs/webhooks.md "Event id"): every attempt
// carries the same X-Mesh-Event-Id and the same event_id in the body, so a
// receiver that lost its answer to the first attempt dedups the retry. Two
// different events get different ids.
func TestExtensionDelivery_EventIDStableAcrossRetries(t *testing.T) {
	type seen struct{ header, body string }
	var mu sync.Mutex
	var got []seen
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodyID, _ := m["event_id"].(string)
		mu.Lock()
		got = append(got, seen{r.Header.Get("X-Mesh-Event-Id"), bodyID})
		mu.Unlock()
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	f := newExtFixture(t, srv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "v"}})
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "t1"})
	ds := f.waitDeliveries(t, 1)
	require.True(t, ds[0].Success)

	mu.Lock()
	first := append([]seen(nil), got...)
	mu.Unlock()
	require.Len(t, first, 3)
	id, err := uuid.Parse(first[0].header)
	require.NoError(t, err, "X-Mesh-Event-Id is a UUID")
	for i, s := range first {
		assert.Equal(t, id.String(), s.header, "attempt %d header", i+1)
		assert.Equal(t, id.String(), s.body, "attempt %d body", i+1)
	}

	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "t1"})
	f.waitDeliveries(t, 2)
	mu.Lock()
	defer mu.Unlock()
	assert.NotEqual(t, id.String(), got[len(got)-1].header, "another event gets another id")
}

// 500 from the receiver is retried; webhook_deliveries ends with the delivery
// that finally went through, at attempt 2.
func TestExtensionDelivery_RetriesOn500(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	f := newExtFixture(t, srv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "v"}})
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "t1"})

	ds := f.waitDeliveries(t, 1)
	require.Len(t, ds, 1)
	assert.EqualValues(t, 2, hits.Load())
	assert.True(t, ds[0].Success)
	assert.Equal(t, 2, ds[0].Attempt)
	require.NotNil(t, ds[0].ResponseStatus)
	assert.Equal(t, http.StatusOK, *ds[0].ResponseStatus)
}

func TestExtensionDelivery_AlwaysFailing_RecordedAfterAllAttempts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	f := newExtFixture(t, srv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "v"}})
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{})

	ds := f.waitDeliveries(t, 1)
	assert.EqualValues(t, 4, hits.Load(), "first try plus the 1s, 5s and 25s retries")
	assert.False(t, ds[0].Success)
	assert.Equal(t, 4, ds[0].Attempt)
}

// A subscription whose secret cannot be resolved is not sent unsigned: it is
// recorded as a failed delivery naming the reason, without the value.
func TestExtensionDelivery_MissingOrExpiredSecret(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()

	for name, secrets := range map[string][]domain.MaterializedSecret{
		"missing": nil,
		"expired": {{Name: "ext-hook-secret", Expired: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newExtFixture(t, srv.URL, secrets)
			f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{})
			ds := f.waitDeliveries(t, 1)
			assert.False(t, ds[0].Success)
			require.NotNil(t, ds[0].ResponseBody)
			assert.Contains(t, *ds[0].ResponseBody, "ext-hook-secret")
		})
	}
	assert.Zero(t, hits.Load(), "nothing is sent without a signing secret")
}

// Another workspace's connection, an inactive one, a nats subscription and a
// different event all get nothing.
func TestExtensionDelivery_OnlyMatchingSubscriptions(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	secrets := []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "v"}}

	f := newExtFixture(t, srv.URL, secrets)
	f.svc.Dispatch(context.Background(), uuid.New(), "task.updated", map[string]any{}) // other workspace
	f.svc.Dispatch(context.Background(), f.ws, "task.created", map[string]any{})       // not subscribed

	f.subsRepo.subs[0].Delivery = domain.ExtensionDeliveryNATS
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{})

	time.Sleep(100 * time.Millisecond)
	f.repo.mu.Lock()
	defer f.repo.mu.Unlock()
	assert.Empty(t, f.repo.deliveries)
	assert.Zero(t, hits.Load())
}

func TestPublicEventName(t *testing.T) {
	assert.Equal(t, "task.moved", publicEventName("task.status_changed"))
	assert.Equal(t, "task.updated", publicEventName("task.updated"))
	assert.Equal(t, "comment.created", publicEventName("comment.created"))
}

// The id minted for the dispatch is the event's id on every transport; an
// event_id the payload already carries is overwritten, so the body never
// disagrees with X-Mesh-Event-Id or the NATS envelope and two events never
// share an identity.
func TestWithEventID(t *testing.T) {
	id := uuid.Must(uuid.NewV7())
	want := `{"event_id":"` + id.String() + `","a":1}`

	for _, in := range []string{
		`{"a":1}`,
		`{"event_id":"evt_1","a":1}`,
		`{"event_id":"` + uuid.New().String() + `","a":1}`,
		`{"event_id":"` + uuid.Must(uuid.NewV7()).String() + `","a":1}`,
	} {
		assert.JSONEq(t, want, string(withEventID([]byte(in), id)), in)
	}
	assert.Equal(t, `[1,2]`, string(withEventID([]byte(`[1,2]`), id)))
}

type fakeExtScope struct {
	repository.ExtensionProjectScopeRepository
	allowed map[uuid.UUID]bool
}

func (f *fakeExtScope) AllowsProject(_ context.Context, _, projectID uuid.UUID) (bool, error) {
	return f.allowed[projectID], nil
}

// A project-bound connection receives the events of its bound projects only:
// an event of another project and an event with no project are not delivered,
// and the bound project's event is (the positive control that the filter is not
// simply dropping everything).
func TestExtensionDelivery_ProjectBoundConnection(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer srv.Close()
	secrets := []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "v"}}

	f := newExtFixture(t, srv.URL, secrets)
	connID := f.subsRepo.subs[0].ConnectionID
	f.svc.ext.integrations.(*fakeExtIntegrations).conns[connID].ProjectScope = domain.ExtensionProjectScopeBound
	bound, other := uuid.New(), uuid.New()

	// Without a scope checker a bound connection gets nothing: fail closed.
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"project_id": bound})
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, hits.Load())

	f.svc.extScope = &fakeExtScope{allowed: map[uuid.UUID]bool{bound: true}}
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"project_id": other})
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"task_id": "no-project"})
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, hits.Load(), "foreign-project and project-less events are not delivered")

	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"project_id": bound})
	ds := f.waitDeliveries(t, 1)
	require.Len(t, ds, 1)
	assert.Equal(t, int32(1), hits.Load())

	// Unbinding (the checker now says no) stops deliveries again.
	f.svc.extScope = &fakeExtScope{allowed: map[uuid.UUID]bool{}}
	f.svc.Dispatch(context.Background(), f.ws, "task.updated", map[string]any{"project_id": bound})
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(1), hits.Load())
}

func TestContract_ExtensionDelivery_MembershipEvents(t *testing.T) {
	const secret = "member-test-key"
	type delivery struct {
		Path, Event                    string
		WorkspaceID, ProjectID, UserID uuid.UUID
		Role                           string
	}
	received := make(chan delivery, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		event := r.Header.Get(extsig.HeaderEvent)
		timestamp := r.Header.Get(extsig.HeaderTimestamp)
		signature := validSignature(secret, timestamp, body)
		if r.URL.Path == "/bound" {
			signature, err = extsig.Sign(secret, timestamp, r.Header.Get(extsig.HeaderDelivery), event, body)
			if err != nil || r.Header.Get(extsig.HeaderVersion) != "2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		if !hmac.Equal([]byte(signature), []byte(r.Header.Get(extsig.HeaderSignature))) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var payload struct {
			WorkspaceID uuid.UUID `json:"workspace_id"`
			ProjectID   uuid.UUID `json:"project_id"`
			UserID      uuid.UUID `json:"user_id"`
			Role        string    `json:"role"`
			EventID     string    `json:"event_id"`
		}
		if json.Unmarshal(body, &payload) != nil || payload.EventID == "" || payload.EventID != r.Header.Get("X-Mesh-Event-Id") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- delivery{r.URL.Path, event, payload.WorkspaceID, payload.ProjectID, payload.UserID, payload.Role}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	f := newExtFixture(t, srv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: secret}})
	bound, other, user := uuid.New(), uuid.New(), uuid.New()
	conns := f.svc.ext.integrations.(*fakeExtIntegrations).conns
	boundConn, workspaceConn := f.subsRepo.subs[0].ConnectionID, uuid.New()
	conns[boundConn].ProjectScope = domain.ExtensionProjectScopeBound
	conns[boundConn].Provider = "bound-test"
	conns[workspaceConn] = &domain.IntegrationConfig{ID: workspaceConn, WorkspaceID: f.ws, IsActive: true}
	f.svc.extScope = &fakeExtScope{allowed: map[uuid.UUID]bool{bound: true}}
	f.svc.ext.signatureVersion = func(extensionID string) int {
		if extensionID == "bound-test" {
			return 2
		}
		return 1
	}
	f.subsRepo.subs = nil
	for _, event := range []string{
		extensions.EventProjectMemberAdded, extensions.EventProjectMemberUpdated,
		extensions.EventProjectMemberRemoved, extensions.EventWorkspaceMemberUpdated,
	} {
		for path, conn := range map[string]uuid.UUID{"/bound": boundConn, "/workspace": workspaceConn} {
			f.subsRepo.subs = append(f.subsRepo.subs, domain.ExtensionEventSubscription{
				ID: uuid.New(), ConnectionID: conn, Event: event, Delivery: domain.ExtensionDeliveryWebhook,
				Target: srv.URL + path, SecretRef: "ext-hook-secret",
			})
		}
	}

	ctx := context.Background()
	projectRepo := NewMockProjectRepository().WithDefaultWorkspace(f.ws)
	projectMembers := NewMockProjectMemberRepository()
	workspaceMembers := &minimalWorkspaceMemberRepo{}
	require.NoError(t, workspaceMembers.Create(ctx, &domain.WorkspaceMember{
		ID: uuid.New(), WorkspaceID: f.ws, UserID: user, Role: domain.RoleMember,
	}))
	projects := NewProjectMemberService(projectMembers, workspaceMembers, projectRepo, WithProjectMemberEvents(f.svc))
	workspaces := NewWorkspaceMemberService(workspaceMembers, nil, projectMembers, nil, nil).(*workspaceMemberService)
	workspaces.SetEventDispatcher(f.svc)

	var want []delivery
	for _, project := range []uuid.UUID{bound, other} {
		_, err := projects.AddMember(ctx, project, user, "invalid")
		require.Error(t, err)
		projectMember, err := projects.AddMember(ctx, project, user, "")
		require.NoError(t, err)
		require.Equal(t, domain.ProjectRoleMember, projectMember.Role)
		_, err = projects.AddMember(ctx, project, user, domain.ProjectRoleAdmin)
		require.Error(t, err)

		require.NoError(t, projects.UpdateMemberRole(ctx, project, user, domain.ProjectRoleViewer))
		stored, err := projectMembers.GetByProjectAndUser(ctx, project, user)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, domain.ProjectRoleViewer, stored.Role)

		require.NoError(t, projects.RemoveMember(ctx, project, user))
		stored, err = projectMembers.GetByProjectAndUser(ctx, project, user)
		require.NoError(t, err)
		require.Nil(t, stored)
		require.Error(t, projects.RemoveMember(ctx, project, user))

		for event, role := range map[string]string{
			extensions.EventProjectMemberAdded:   domain.ProjectRoleMember,
			extensions.EventProjectMemberUpdated: domain.ProjectRoleViewer,
			extensions.EventProjectMemberRemoved: domain.ProjectRoleViewer,
		} {
			want = append(want, delivery{"/workspace", event, f.ws, project, user, role})
			if project == bound {
				want = append(want, delivery{"/bound", event, f.ws, project, user, role})
			}
		}
	}
	projectLifecycle := NewProjectService(projectRepo, NewMockTaskStatusRepository(), NewMockActivityLogRepository(),
		WithProjectMemberRepo(projectMembers)).(*projectService)
	projectLifecycle.SetEventDispatcher(f.svc)
	created := &domain.Project{WorkspaceID: f.ws, Name: "Created by user"}
	require.NoError(t, projectLifecycle.Create(actorctx.WithActor(ctx, user, domain.ActorTypeUser), created))
	creator, err := projectMembers.GetByProjectAndUser(ctx, created.ID, user)
	require.NoError(t, err)
	require.NotNil(t, creator)
	assert.Equal(t, domain.ProjectRoleAdmin, creator.Role)
	want = append(want, delivery{"/workspace", extensions.EventProjectMemberAdded, f.ws, created.ID, user, domain.ProjectRoleAdmin})

	assignee := uuid.New()
	tasks := &taskService{projectRepo: projectRepo, projectMemberRepo: projectMembers, webhookSvc: f.svc}
	tasks.ensureUserProjectMember(ctx, bound, assignee)
	enrolled, err := projectMembers.GetByProjectAndUser(ctx, bound, assignee)
	require.NoError(t, err)
	require.NotNil(t, enrolled)
	assert.Equal(t, domain.ProjectRoleMember, enrolled.Role)
	tasks.ensureUserProjectMember(ctx, bound, assignee)
	enrolledAgain, err := projectMembers.GetByProjectAndUser(ctx, bound, assignee)
	require.NoError(t, err)
	require.NotNil(t, enrolledAgain)
	assert.Equal(t, enrolled.ID, enrolledAgain.ID)
	want = append(want,
		delivery{"/workspace", extensions.EventProjectMemberAdded, f.ws, bound, assignee, domain.ProjectRoleMember},
		delivery{"/bound", extensions.EventProjectMemberAdded, f.ws, bound, assignee, domain.ProjectRoleMember},
	)

	require.Error(t, workspaces.UpdateMemberRole(ctx, f.ws, user, domain.RoleOwner))
	require.NoError(t, workspaces.UpdateMemberRole(ctx, f.ws, user, domain.RoleAdmin))
	stored, err := workspaceMembers.GetByWorkspaceAndUser(ctx, f.ws, user)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, domain.RoleAdmin, stored.Role)
	want = append(want, delivery{"/workspace", extensions.EventWorkspaceMemberUpdated, f.ws, uuid.Nil, user, domain.RoleAdmin})

	for _, attempt := range f.waitDeliveries(t, len(want)) {
		assert.True(t, attempt.Success)
		assert.Equal(t, 1, attempt.Attempt)
	}
	got := make([]delivery, 0, len(want))
	for range want {
		select {
		case d := <-received:
			got = append(got, d)
		default:
			t.Fatal("delivery did not pass receiver verification")
		}
	}
	assert.ElementsMatch(t, want, got)
	assert.Never(t, func() bool { return len(received) > 0 }, 100*time.Millisecond, time.Millisecond)
}

func TestEventProjectID(t *testing.T) {
	id := uuid.New()
	got, ok := eventProjectID([]byte(`{"project_id":"` + id.String() + `"}`))
	assert.True(t, ok)
	assert.Equal(t, id, got)
	for _, body := range []string{`{}`, `{"project_id":null}`, `{"project_id":"00000000-0000-0000-0000-000000000000"}`, `[1]`, `x`} {
		_, ok := eventProjectID([]byte(body))
		assert.False(t, ok, body)
	}
}

type errWebhookRepo struct {
	*recordingWebhookRepo
	listActiveErr     error
	getByIDErr        error
	getByIDResult     *domain.WebhookConfig
	createDeliveryErr error
	resetErr          error
	incrErr           error
	deactivateErr     error
}

func (r *errWebhookRepo) ListActiveByEvent(context.Context, uuid.UUID, string) ([]domain.WebhookConfig, error) {
	return nil, r.listActiveErr
}

func (r *errWebhookRepo) GetByID(context.Context, uuid.UUID) (*domain.WebhookConfig, error) {
	if r.getByIDErr != nil {
		return nil, r.getByIDErr
	}
	return r.getByIDResult, nil
}

func (r *errWebhookRepo) CreateDelivery(ctx context.Context, d *domain.WebhookDelivery) error {
	if r.createDeliveryErr != nil {
		return r.createDeliveryErr
	}
	return r.recordingWebhookRepo.CreateDelivery(ctx, d)
}

func (r *errWebhookRepo) ResetFailure(context.Context, uuid.UUID) error {
	return r.resetErr
}

func (r *errWebhookRepo) IncrementFailure(context.Context, uuid.UUID) error {
	return r.incrErr
}

func (r *errWebhookRepo) Deactivate(context.Context, uuid.UUID) error {
	return r.deactivateErr
}

type errExtConsentRepo struct {
	repository.ExtensionConsentRepository
	err error
}

func (e *errExtConsentRepo) GetConsent(context.Context, uuid.UUID, string) (*domain.ExtensionConsent, error) {
	return nil, e.err
}

type errExtScopeRepo struct {
	repository.ExtensionProjectScopeRepository
	err error
}

func (e *errExtScopeRepo) AllowsProject(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, e.err
}

func TestWebhookService_AndExtension_ErrorLoggingPaths(t *testing.T) {
	ctx := context.Background()
	wsID, whID := uuid.New(), uuid.New()

	// 1. Dispatch list error + marshal error; TestDelivery not found.
	repo := &errWebhookRepo{
		recordingWebhookRepo: &recordingWebhookRepo{},
		listActiveErr:        errors.New("list active boom"),
		getByIDErr:           errors.New("get webhook boom"),
	}
	svc := &webhookService{
		repo:     repo,
		client:   newWebhookHTTPClient(func(net.IP) bool { return true }),
		backoffs: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond},
	}
	svc.Dispatch(ctx, wsID, "task.created", map[string]any{"ok": true})
	svc.Dispatch(ctx, wsID, "task.created", map[string]any{"bad": func() {}})
	svc.TestDelivery(ctx, whID)

	// 2. dispatchOne success with CreateDelivery + ResetFailure errors.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(okSrv.Close)
	repo.createDeliveryErr = errors.New("create delivery boom")
	repo.resetErr = errors.New("reset boom")
	svc.dispatchOne(newTestWebhook(okSrv.URL), "task.created", uuid.New(), []byte(`{}`))

	// 3. dispatchOne failure with IncrementFailure error + Deactivate error, then Deactivate success.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(failSrv.Close)
	wh := newTestWebhook(failSrv.URL)
	repo.incrErr = errors.New("incr boom")
	repo.getByIDErr = nil
	repo.getByIDResult = &domain.WebhookConfig{ID: wh.ID, FailureCount: webhookMaxFailures}
	repo.deactivateErr = errors.New("deactivate boom")
	svc.dispatchOne(wh, "task.created", uuid.New(), []byte(`{}`))

	repo.deactivateErr = nil
	svc.dispatchOne(wh, "task.created", uuid.New(), []byte(`{}`))

	// 4. Extension delivery consentAllows error, connectionReceives project scope error, and CreateDelivery errors.
	f := newExtFixture(t, okSrv.URL, []domain.MaterializedSecret{{Name: "ext-hook-secret", Value: "sec"}})
	sub := f.subsRepo.subs[0]
	conn := f.svc.ext.integrations.(*fakeExtIntegrations).conns[sub.ConnectionID]
	conn.ProjectScope = domain.ExtensionProjectScopeBound
	f.svc.ext.consents = &errExtConsentRepo{err: errors.New("consent boom")}
	f.svc.extScope = &errExtScopeRepo{err: errors.New("scope boom")}
	_ = f.svc.ext.consentAllows(ctx, conn, "task.updated")
	_ = f.svc.connectionReceives(ctx, conn, f.ws, []byte(`{"project_id":"`+uuid.New().String()+`"}`))

	f.svc.repo = &errWebhookRepo{recordingWebhookRepo: &recordingWebhookRepo{}, createDeliveryErr: errors.New("ext delivery save boom")}
	f.svc.backoffs = []time.Duration{time.Millisecond}
	f.svc.deliverToSubscription(f.ws, sub, "task.updated", uuid.New(), []byte(`{}`), sigExtensionV1)
	subMissingSecret := sub
	subMissingSecret.SecretRef = "missing-secret"
	f.svc.deliverToSubscription(f.ws, subMissingSecret, "task.updated", uuid.New(), []byte(`{}`), sigExtensionV1)
}
