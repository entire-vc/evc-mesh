package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// --- fakes specific to the bind flow ------------------------------------------

type fakeTelegramIntegrationSource struct {
	active []domain.IntegrationConfig
	byID   map[uuid.UUID]*domain.IntegrationConfig
}

func (f *fakeTelegramIntegrationSource) ListActiveByProvider(context.Context, domain.IntegrationProvider) ([]domain.IntegrationConfig, error) {
	return f.active, nil
}

func (f *fakeTelegramIntegrationSource) GetByID(_ context.Context, id uuid.UUID) (*domain.IntegrationConfig, error) {
	return f.byID[id], nil
}

type fakeTelegramUserLookup struct {
	users map[uuid.UUID]*domain.User
}

func (f *fakeTelegramUserLookup) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	return f.users[id], nil
}

type fakeTelegramProjectLookup struct {
	byWorkspaceUser map[uuid.UUID][]domain.Project // keyed by userID; test scenarios use one workspace
}

func (f *fakeTelegramProjectLookup) GetByID(context.Context, uuid.UUID) (*domain.Project, error) {
	return nil, nil
}

func (f *fakeTelegramProjectLookup) ListForUserInWorkspace(_ context.Context, _, userID uuid.UUID) ([]domain.Project, error) {
	return f.byWorkspaceUser[userID], nil
}

func newTestManager(notifRepo notificationRepository, client TelegramClient, users userEmailLookup, projects projectLookup, workspaces workspaceNameLookup) *TelegramBotManager {
	return NewTelegramBotManager(client, &fakeTelegramIntegrationSource{}, notifRepo, users, projects, workspaces)
}

func telegramPrefWithBind(wsID, userID uuid.UUID, username, bindToken string, expiresIn time.Duration) domain.NotificationPreference {
	var expires *time.Time
	if bindToken != "" {
		t := time.Now().Add(expiresIn)
		expires = &t
	}
	cfg, _ := json.Marshal(TelegramPreferenceConfig{Username: username, BindToken: bindToken, BindExpiresAt: expires})
	return domain.NotificationPreference{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		UserID:      &userID,
		Channel:     "telegram",
		Events:      pq.StringArray{"comment.created"},
		IsEnabled:   true,
		Config:      cfg,
	}
}

// --- tests: handleStart -------------------------------------------------------

func TestHandleStart_ValidTokenBinds(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "good-token", 15*time.Minute)},
	}
	client := &fakeTelegramClient{}
	users := &fakeTelegramUserLookup{users: map[uuid.UUID]*domain.User{userID: {ID: userID, Name: "Alice"}}}
	workspaces := &fakeWorkspaceNameLookup{names: map[uuid.UUID]string{wsID: "Acme"}}
	projects := &fakeTelegramProjectLookup{byWorkspaceUser: map[uuid.UUID][]domain.Project{
		userID: {{Name: "Website"}, {Name: "Mobile"}},
	}}
	mgr := newTestManager(repo, client, users, projects, workspaces)

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "whoever", "good-token")

	upserted := repo.upsertedPrefs()
	require.Len(t, upserted, 1)
	var cfg TelegramPreferenceConfig
	require.NoError(t, json.Unmarshal(upserted[0].Config, &cfg))
	assert.EqualValues(t, 999, cfg.ChatID)
	assert.Empty(t, cfg.BindToken, "bind token was not cleared after binding")
	assert.Nil(t, cfg.BindExpiresAt)

	msgs := client.messages()
	require.Len(t, msgs, 1)
	assert.EqualValues(t, 999, msgs[0].chatID)
	assert.Contains(t, msgs[0].text, "Alice")
	assert.Contains(t, msgs[0].text, "- Acme / Website")
	assert.Contains(t, msgs[0].text, "- Acme / Mobile")
}

func TestHandleStart_NoProjectsSaysSo(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "good-token", 15*time.Minute)},
	}
	client := &fakeTelegramClient{}
	users := &fakeTelegramUserLookup{users: map[uuid.UUID]*domain.User{userID: {ID: userID, Name: "Alice"}}}
	mgr := newTestManager(repo, client, users, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "whoever", "good-token")

	msgs := client.messages()
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].text, "no projects yet")
}

func TestHandleStart_ExpiredTokenDoesNotBind(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "stale-token", -time.Minute)},
	}
	client := &fakeTelegramClient{}
	mgr := newTestManager(repo, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "whoever", "stale-token")

	assert.Empty(t, repo.upsertedPrefs(), "an expired token bound a chat_id")
	msgs := client.messages()
	require.Len(t, msgs, 1, "expired token should still get the neutral reply")
	assert.NotContains(t, msgs[0].text, "999")
}

func TestHandleStart_UnknownTokenDoesNotBind(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "real-token", 15*time.Minute)},
	}
	client := &fakeTelegramClient{}
	mgr := newTestManager(repo, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "stranger", "wrong-token")

	assert.Empty(t, repo.upsertedPrefs())
	require.Len(t, client.messages(), 1)
}

func TestHandleStart_NoTokenGetsNeutralReplyOnly(t *testing.T) {
	wsID := uuid.New()
	repo := &fakeNotificationRepo{} // GetPreferencesByWorkspace should not even be needed
	client := &fakeTelegramClient{}
	mgr := newTestManager(repo, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "stranger", "")

	assert.Empty(t, repo.upsertedPrefs())
	require.Len(t, client.messages(), 1)
}

func TestHandleStart_UsernameMismatchRefusesEvenWithRightToken(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "alice", "good-token", 15*time.Minute)},
	}
	client := &fakeTelegramClient{}
	mgr := newTestManager(repo, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	// Right token, but the Telegram account sending /start claims a different
	// username than the one recorded in Notification Settings.
	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "mallory", "good-token")

	assert.Empty(t, repo.upsertedPrefs(), "bound despite a username mismatch")
}

func TestHandleStart_UsernameMatchIsCaseAndAtInsensitive(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "@Alice", "good-token", 15*time.Minute)},
	}
	client := &fakeTelegramClient{}
	users := &fakeTelegramUserLookup{users: map[uuid.UUID]*domain.User{userID: {ID: userID}}}
	mgr := newTestManager(repo, client, users, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "alice", "good-token")

	require.Len(t, repo.upsertedPrefs(), 1, "case/@ differences should not block a legitimate match")
}

// --- tests: Reload --------------------------------------------------------------

func TestReload_StartsAPollerForAUsableIntegration(t *testing.T) {
	intID := uuid.New()
	cfg := telegramIntegration(true, "tok")
	integrations := &fakeTelegramIntegrationSource{byID: map[uuid.UUID]*domain.IntegrationConfig{intID: cfg}}
	mgr := NewTelegramBotManager(&fakeTelegramClient{}, integrations, &fakeNotificationRepo{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.rootCtx = ctx // simulate Start() having run

	mgr.Reload(context.Background(), intID)

	mgr.mu.Lock()
	_, running := mgr.cancels[intID]
	mgr.mu.Unlock()
	assert.True(t, running, "Reload did not start a poller for a usable integration")
}

func TestReload_DoesNotStartAPollerForAnUnknownIntegration(t *testing.T) {
	intID := uuid.New()
	integrations := &fakeTelegramIntegrationSource{byID: map[uuid.UUID]*domain.IntegrationConfig{}} // GetByID -> nil
	mgr := NewTelegramBotManager(&fakeTelegramClient{}, integrations, &fakeNotificationRepo{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.rootCtx = ctx

	mgr.Reload(context.Background(), intID) // must not panic

	mgr.mu.Lock()
	_, running := mgr.cancels[intID]
	mgr.mu.Unlock()
	assert.False(t, running)
}

func TestReload_StopsAndDoesNotRestartADeactivatedIntegration(t *testing.T) {
	intID := uuid.New()
	cfg := telegramIntegration(false, "tok") // deactivated
	integrations := &fakeTelegramIntegrationSource{byID: map[uuid.UUID]*domain.IntegrationConfig{intID: cfg}}
	mgr := NewTelegramBotManager(&fakeTelegramClient{}, integrations, &fakeNotificationRepo{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.rootCtx = ctx
	mgr.EnsureRunning(intID) // pretend it was running before the deactivation

	mgr.Reload(context.Background(), intID)

	mgr.mu.Lock()
	_, running := mgr.cancels[intID]
	mgr.mu.Unlock()
	assert.False(t, running, "Reload restarted a poller for a deactivated integration")
}

// --- tests: handleUpdate -------------------------------------------------------

func TestHandleUpdate_IgnoresEverythingButStart(t *testing.T) {
	wsID := uuid.New()
	client := &fakeTelegramClient{}
	mgr := newTestManager(&fakeNotificationRepo{}, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleUpdate(context.Background(), wsID, "bot-token", TelegramUpdate{
		Message: &TelegramMessage{Text: "hello there", Chat: TelegramChat{ID: 1}, From: &TelegramUser{Username: "someone"}},
	})

	assert.Empty(t, client.messages(), "a non-/start message got a reply — spec requires silence")
}

func TestHandleUpdate_IgnoresMessagesWithNoSender(t *testing.T) {
	wsID := uuid.New()
	client := &fakeTelegramClient{}
	mgr := newTestManager(&fakeNotificationRepo{}, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleUpdate(context.Background(), wsID, "bot-token", TelegramUpdate{
		Message: &TelegramMessage{Text: "/start abc", Chat: TelegramChat{ID: 1}, From: nil},
	})

	assert.Empty(t, client.messages())
}

func TestHandleStart_WelcomeFollowsUserLocale(t *testing.T) {
	cases := []struct {
		locale, name, want string
	}{
		{"en", "Alice", "Welcome, Alice! Your account is linked.\nYour projects:\n- Acme / Website"},
		{"ru", "Alice", "Добро пожаловать, Alice, ваша учётная запись успешно привязана.\nВот список ваших проектов:\n- Acme / Website"},
		{"en", "", "Welcome, there!"},
		{"ru", "", "Добро пожаловать, коллега,"},
	}
	for _, tc := range cases {
		wsID, userID := uuid.New(), uuid.New()
		repo := &fakeNotificationRepo{
			prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "good-token", 15*time.Minute)},
		}
		client := &fakeTelegramClient{}
		users := &fakeTelegramUserLookup{users: map[uuid.UUID]*domain.User{userID: {ID: userID, Name: tc.name, Locale: tc.locale}}}
		workspaces := &fakeWorkspaceNameLookup{names: map[uuid.UUID]string{wsID: "Acme"}}
		projects := &fakeTelegramProjectLookup{byWorkspaceUser: map[uuid.UUID][]domain.Project{userID: {{Name: "Website"}}}}
		mgr := newTestManager(repo, client, users, projects, workspaces)

		mgr.handleStart(context.Background(), wsID, "bot-token", 999, "whoever", "good-token")

		msgs := client.messages()
		require.Len(t, msgs, 1, tc.locale)
		assert.Contains(t, msgs[0].text, tc.want, "locale %s name %q", tc.locale, tc.name)
	}
}

func TestHandleStart_NoProjectsInRussian(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	repo := &fakeNotificationRepo{
		prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "good-token", 15*time.Minute)},
	}
	client := &fakeTelegramClient{}
	users := &fakeTelegramUserLookup{users: map[uuid.UUID]*domain.User{userID: {ID: userID, Name: "Alice", Locale: "ru"}}}
	mgr := newTestManager(repo, client, users, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "whoever", "good-token")

	require.Len(t, client.messages(), 1)
	assert.Contains(t, client.messages()[0].text, "пока нет проектов")
}

// The sender of an unlinked /start is not a user, so the neutral reply speaks
// the workspace's default language, and English when that is unset.
func TestHandleStart_NeutralReplyFollowsWorkspaceDefaultLocale(t *testing.T) {
	for locale, want := range map[string]string{
		"":   "This bot is for Mesh users only.",
		"en": "This bot is for Mesh users only.",
		"ru": "Бот доступен только пользователям Mesh",
	} {
		wsID := uuid.New()
		client := &fakeTelegramClient{}
		workspaces := &fakeWorkspaceNameLookup{locales: map[uuid.UUID]string{wsID: locale}}
		mgr := newTestManager(&fakeNotificationRepo{}, client, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, workspaces)

		mgr.handleStart(context.Background(), wsID, "bot-token", 999, "stranger", "")

		require.Len(t, client.messages(), 1, locale)
		assert.Contains(t, client.messages()[0].text, want, "workspace locale %q", locale)
	}
}

// The /start binding rewrites the row's config from TelegramPreferenceConfig;
// a scope the subscriber chose before clicking the link must survive it.
func TestHandleStart_BindingKeepsTheSubscriptionScope(t *testing.T) {
	wsID, userID := uuid.New(), uuid.New()
	pref := telegramPrefWithBind(wsID, userID, "", "good-token", 15*time.Minute)
	var cfg map[string]any
	require.NoError(t, json.Unmarshal(pref.Config, &cfg))
	cfg["scope"] = "all"
	pref.Config, _ = json.Marshal(cfg)
	repo := &fakeNotificationRepo{prefs: []domain.NotificationPreference{pref}}
	mgr := newTestManager(repo, &fakeTelegramClient{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})

	mgr.handleStart(context.Background(), wsID, "bot-token", 999, "whoever", "good-token")

	upserted := repo.upsertedPrefs()
	require.Len(t, upserted, 1)
	assert.Equal(t, domain.NotificationScopeAll, domain.PreferenceScope(upserted[0].Config))
}

type failingIntegrationSource struct {
	*fakeTelegramIntegrationSource
	listErr error
}

func (f *failingIntegrationSource) ListActiveByProvider(context.Context, domain.IntegrationProvider) ([]domain.IntegrationConfig, error) {
	return nil, f.listErr
}

type upsertErrNotifRepo struct {
	*fakeNotificationRepo
	upsertErr error
}

func (u *upsertErrNotifRepo) UpsertPreference(context.Context, *domain.NotificationPreference) error {
	return u.upsertErr
}

func TestTelegramBotManager_ErrorLoggingPaths(t *testing.T) {
	wsID, userID, intID := uuid.New(), uuid.New(), uuid.New()

	// 1. Start logs error when ListActiveByProvider fails, then exits on ctx cancel.
	startCtx, startCancel := context.WithCancel(context.Background())
	startCancel()
	NewTelegramBotManager(
		&fakeTelegramClient{},
		&failingIntegrationSource{fakeTelegramIntegrationSource: &fakeTelegramIntegrationSource{}, listErr: errors.New("list failed")},
		&fakeNotificationRepo{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{},
	).Start(startCtx)

	// 2. handleStart GetPreferencesByWorkspace error.
	mgrPrefsErr := newTestManager(&fakeNotificationRepo{prefsErr: errors.New("prefs failed")}, &fakeTelegramClient{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})
	mgrPrefsErr.handleStart(context.Background(), wsID, "bot", 1, "alice", "tok")

	// 3. handleStart UpsertPreference error.
	repoUpsertErr := &upsertErrNotifRepo{
		fakeNotificationRepo: &fakeNotificationRepo{prefs: []domain.NotificationPreference{telegramPrefWithBind(wsID, userID, "", "good", 15*time.Minute)}},
		upsertErr:            errors.New("upsert failed"),
	}
	newTestManager(repoUpsertErr, &fakeTelegramClient{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{}).
		handleStart(context.Background(), wsID, "bot", 1, "alice", "good")

	// 4. replyNeutral & sendWelcome send errors.
	errClient := &fakeTelegramClient{sendErr: errors.New("telegram send failed")}
	mgrSendErr := newTestManager(&fakeNotificationRepo{}, errClient, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{})
	mgrSendErr.replyNeutral(context.Background(), "bot", 1, wsID)
	mgrSendErr.sendWelcome(context.Background(), "bot", 1, wsID, userID)

	// 5. pollLoop GetUpdates error branch.
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	tgCfg, _ := json.Marshal(TelegramIntegrationConfig{BotToken: "tok", BotUsername: "bot"})
	integ := &domain.IntegrationConfig{ID: intID, WorkspaceID: wsID, Provider: domain.IntegrationProviderTelegram, IsActive: true, Config: tgCfg}
	mgrPoll := NewTelegramBotManager(
		NewTelegramClientWithBaseURL(srv.URL),
		&fakeTelegramIntegrationSource{byID: map[uuid.UUID]*domain.IntegrationConfig{intID: integ}},
		&fakeNotificationRepo{}, &fakeTelegramUserLookup{}, &fakeTelegramProjectLookup{}, &fakeWorkspaceNameLookup{},
	)
	pollCtx, pollCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		mgrPoll.pollLoop(pollCtx, intID)
		close(done)
	}()
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 2*time.Second, 10*time.Millisecond)
	pollCancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pollLoop did not stop on cancel")
	}
}
