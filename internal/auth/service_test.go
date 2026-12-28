package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

// ---------------------------------------------------------------------------
// In-memory mock repositories
// ---------------------------------------------------------------------------

type mockUserRepo struct {
	mu    sync.RWMutex
	users map[uuid.UUID]*domain.User

	// getByIDErr, when non-nil, makes the next GetByID call fail instead of
	// looking the user up — exercises callers' repo-failure branches (a real
	// DB blip) separately from the "no such user" case, which returns
	// (nil, nil) and is reachable without this field.
	getByIDErr error
}

func newMockUserRepo() *mockUserRepo {
	return &mockUserRepo{users: make(map[uuid.UUID]*domain.User)}
}

func (r *mockUserRepo) Create(_ context.Context, user *domain.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users[user.ID] = user
	return nil
}

func (r *mockUserRepo) UsernameExists(_ context.Context, _ string) (bool, error) {
	return false, nil
}

func (r *mockUserRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.getByIDErr != nil {
		return nil, r.getByIDErr
	}
	u, ok := r.users[id]
	if !ok {
		return nil, nil
	}
	return u, nil
}

func (r *mockUserRepo) GetByEmail(_ context.Context, email string) (*domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, u := range r.users {
		if u.Email == email {
			return u, nil
		}
	}
	return nil, nil
}

func (r *mockUserRepo) Update(_ context.Context, user *domain.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users[user.ID] = user
	return nil
}

func (r *mockUserRepo) SearchAddableUsers(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.User, error) {
	return nil, nil
}
func (r *mockUserRepo) GetByUsername(_ context.Context, _ uuid.UUID, _ string) (*domain.User, error) {
	return nil, nil
}
func (r *mockUserRepo) SearchInWorkspace(_ context.Context, _ uuid.UUID, _ string, _ int) ([]domain.User, error) {
	return nil, nil
}
func (r *mockUserRepo) GetByUsernameGlobal(_ context.Context, username string) (*domain.User, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, u := range r.users {
		if u.Username != "" && strings.EqualFold(u.Username, username) {
			return u, nil
		}
	}
	return nil, nil
}

func (r *mockUserRepo) Count(_ context.Context) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.users), nil
}

// ---

// raceBarrier releases its waiters only once n of them have arrived. It exists so a
// concurrency test can pin one specific interleaving instead of hoping the scheduler
// produces it: without it, goroutines racing through a mutex-guarded mock almost always
// serialise, each losing racer reads an already-revoked row, and the test passes even
// against code that has the race. That variant was written first and confirmed vacuous —
// it stayed green with the fix mutated out.
type raceBarrier struct {
	mu      sync.Mutex
	n       int
	arrived int
	ready   chan struct{}
}

func newRaceBarrier(n int) *raceBarrier {
	return &raceBarrier{n: n, ready: make(chan struct{})}
}

func (b *raceBarrier) wait() {
	b.mu.Lock()
	b.arrived++
	if b.arrived == b.n {
		close(b.ready)
	}
	b.mu.Unlock()
	<-b.ready
}

type mockRefreshTokenRepo struct {
	mu     sync.RWMutex
	tokens map[string]*repository.RefreshToken

	// readBarrier, when non-nil, holds every GetByHash caller until n of them have
	// read. That is the TOCTOU window made deterministic: all callers leave with a
	// snapshot saying "not revoked", so nothing but the atomicity of the revoke
	// itself can decide who is allowed to mint.
	readBarrier *raceBarrier

	// createErr, when non-nil, makes the next Create call fail — exercises
	// generateTokenPair's own repo-failure branch (a real DB blip while minting
	// the rotated pair), distinct from every other error path in this file.
	createErr error
	// afterRevokeByHash, when non-nil, runs right after a successful
	// RevokeByHash — lets a test cancel the request context, or replay the
	// token, at exactly the point between revoking and minting the successor.
	afterRevokeByHash func()
}

func newMockRefreshTokenRepo() *mockRefreshTokenRepo {
	return &mockRefreshTokenRepo{tokens: make(map[string]*repository.RefreshToken)}
}

func (r *mockRefreshTokenRepo) Create(_ context.Context, userID uuid.UUID, tokenHash string, expiresAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return r.createErr
	}
	r.tokens[tokenHash] = &repository.RefreshToken{
		ID:        uuid.New(),
		UserID:    userID,
		TokenHash: tokenHash,
		ExpiresAt: expiresAt,
		CreatedAt: time.Now(),
	}
	return nil
}

// GetByHash returns a COPY, mirroring the real repo, which scans a fresh struct out of
// the DB on every call. Handing out the stored pointer would let a caller read RevokedAt
// while a concurrent RevokeByHash writes it — a data race manufactured by the test double
// itself, which -race would report against code that does not have one.
func (r *mockRefreshTokenRepo) GetByHash(_ context.Context, tokenHash string) (*repository.RefreshToken, error) {
	r.mu.RLock()
	t, ok := r.tokens[tokenHash]
	var snapshot repository.RefreshToken
	if ok {
		snapshot = *t
	}
	r.mu.RUnlock() // released before the barrier: blocking under the lock would deadlock

	if r.readBarrier != nil {
		r.readBarrier.wait()
	}
	if !ok {
		return nil, nil
	}
	return &snapshot, nil
}

func (r *mockRefreshTokenRepo) RevokeByUserID(_ context.Context, userID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, t := range r.tokens {
		if t.UserID == userID {
			t.RevokedAt = &now
		}
	}
	return nil
}

// RevokeByHash models the real repo's conditional UPDATE: the test-and-set happens under
// one lock, so exactly one concurrent caller can observe true for a given token. A mock
// that unconditionally reported true would make the concurrency test below vacuous.
func (r *mockRefreshTokenRepo) RevokeByHash(ctx context.Context, tokenHash, successorHash string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r.mu.Lock()
	t, ok := r.tokens[tokenHash]
	if !ok || t.RevokedAt != nil {
		r.mu.Unlock()
		return false, nil
	}
	now := time.Now()
	t.RevokedAt = &now
	t.ReplacedByHash = &successorHash
	r.mu.Unlock()
	if r.afterRevokeByHash != nil {
		r.afterRevokeByHash()
	}
	return true, nil
}

func (r *mockRefreshTokenRepo) DeleteExpired(_ context.Context) error {
	return nil
}

// ---

type mockWorkspaceRepo struct {
	mu    sync.RWMutex
	items map[uuid.UUID]*domain.Workspace
}

func newMockWorkspaceRepo() *mockWorkspaceRepo {
	return &mockWorkspaceRepo{items: make(map[uuid.UUID]*domain.Workspace)}
}

func (r *mockWorkspaceRepo) Create(_ context.Context, ws *domain.Workspace) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[ws.ID] = ws
	return nil
}

func (r *mockWorkspaceRepo) GetByID(_ context.Context, id uuid.UUID) (*domain.Workspace, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ws, ok := r.items[id]
	if !ok {
		return nil, nil
	}
	return ws, nil
}

func (r *mockWorkspaceRepo) GetBySlug(_ context.Context, slug string) (*domain.Workspace, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, ws := range r.items {
		if ws.Slug == slug {
			return ws, nil
		}
	}
	return nil, nil
}

func (r *mockWorkspaceRepo) Update(_ context.Context, ws *domain.Workspace) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[ws.ID] = ws
	return nil
}

func (r *mockWorkspaceRepo) Delete(_ context.Context, id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.items, id)
	return nil
}

func (r *mockWorkspaceRepo) ListByOwner(_ context.Context, ownerID uuid.UUID) ([]domain.Workspace, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []domain.Workspace
	for _, ws := range r.items {
		if ws.OwnerID == ownerID {
			result = append(result, *ws)
		}
	}
	return result, nil
}

// ListForUser: this mock stores no memberships, so visibility collapses to
// ownership. Membership listing is covered in internal/service and the
// postgres integration tests.
func (r *mockWorkspaceRepo) ListForUser(ctx context.Context, userID uuid.UUID) ([]domain.Workspace, error) {
	return r.ListByOwner(ctx, userID)
}

// ---

type mockWorkspaceMemberRepo struct {
	mu    sync.RWMutex
	items map[uuid.UUID]*domain.WorkspaceMember
}

func newMockWorkspaceMemberRepo() *mockWorkspaceMemberRepo {
	return &mockWorkspaceMemberRepo{items: make(map[uuid.UUID]*domain.WorkspaceMember)}
}

func (r *mockWorkspaceMemberRepo) Create(_ context.Context, m *domain.WorkspaceMember) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items[m.ID] = m
	return nil
}

func (r *mockWorkspaceMemberRepo) GetByWorkspaceAndUser(_ context.Context, wsID, userID uuid.UUID) (*domain.WorkspaceMember, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, m := range r.items {
		if m.WorkspaceID == wsID && m.UserID == userID {
			return m, nil
		}
	}
	return nil, nil
}

func (r *mockWorkspaceMemberRepo) GetRole(_ context.Context, wsID, userID uuid.UUID) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, m := range r.items {
		if m.WorkspaceID == wsID && m.UserID == userID {
			return m.Role, nil
		}
	}
	return "", fmt.Errorf("user is not a member of this workspace")
}

func (r *mockWorkspaceMemberRepo) List(_ context.Context, _ uuid.UUID) ([]domain.WorkspaceMemberWithUser, error) {
	return nil, nil
}

func (r *mockWorkspaceMemberRepo) UpdateRole(_ context.Context, _, _ uuid.UUID, _ string) error {
	return nil
}

func (r *mockWorkspaceMemberRepo) UpdateProfile(_ context.Context, _, _ uuid.UUID, _ domain.MemberProfileUpdate) (bool, error) {
	return true, nil
}

func (r *mockWorkspaceMemberRepo) Delete(_ context.Context, _, _ uuid.UUID) error {
	return nil
}

func (r *mockWorkspaceMemberRepo) CountOwners(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}

func (r *mockWorkspaceMemberRepo) ListWithProjects(_ context.Context, _ uuid.UUID) ([]repository.HumanWithProjects, error) {
	return nil, nil
}

// ---------------------------------------------------------------------------
// Helper: create a test service
// ---------------------------------------------------------------------------

const testJWTSecret = "test-secret-key-for-jwt-signing-32b"

func newTestService() (*Service, *mockUserRepo, *mockRefreshTokenRepo, *mockWorkspaceRepo, *mockWorkspaceMemberRepo) {
	userRepo := newMockUserRepo()
	refreshRepo := newMockRefreshTokenRepo()
	wsRepo := newMockWorkspaceRepo()
	wsMemberRepo := newMockWorkspaceMemberRepo()

	svc := NewService(userRepo, refreshRepo, wsRepo, wsMemberRepo, testJWTSecret)
	return svc, userRepo, refreshRepo, wsRepo, wsMemberRepo
}

// ---------------------------------------------------------------------------
// Tests: Register
// ---------------------------------------------------------------------------

func TestRegister_Success(t *testing.T) {
	svc, userRepo, _, wsRepo, wsMemberRepo := newTestService()

	user, tokens, err := svc.Register(context.Background(), "test@example.com", "StrongP4ss", "Test User")
	require.NoError(t, err)
	require.NotNil(t, user)
	require.NotNil(t, tokens)

	assert.Equal(t, "test@example.com", user.Email)
	assert.Equal(t, "Test User", user.Name)
	assert.True(t, user.IsActive)
	assert.NotEqual(t, uuid.Nil, user.ID)

	// Password hash should not be empty.
	storedUser, _ := userRepo.GetByID(context.Background(), user.ID)
	assert.NotEmpty(t, storedUser.PasswordHash)

	// Tokens should be present.
	assert.NotEmpty(t, tokens.AccessToken)
	assert.NotEmpty(t, tokens.RefreshToken)
	assert.Equal(t, 900, tokens.ExpiresIn) // 15 minutes = 900 seconds

	// Default workspace should be created.
	var foundWS bool
	wsRepo.mu.RLock()
	for _, ws := range wsRepo.items {
		if ws.OwnerID == user.ID {
			foundWS = true
			break
		}
	}
	wsRepo.mu.RUnlock()
	assert.True(t, foundWS, "default workspace should be created")

	// Workspace member should be created with owner role.
	var foundMember bool
	wsMemberRepo.mu.RLock()
	for _, m := range wsMemberRepo.items {
		if m.UserID == user.ID && m.Role == domain.RoleOwner {
			foundMember = true
			break
		}
	}
	wsMemberRepo.mu.RUnlock()
	assert.True(t, foundMember, "workspace member with owner role should be created")
}

// The default workspace is named after the registering user, not a fixed
// "My Workspace" every account got — the first thing a new user sees
// shouldn't read like an unfilled placeholder.
func TestRegister_DefaultWorkspaceIsNamedAfterUser(t *testing.T) {
	svc, _, _, wsRepo, _ := newTestService()

	user, _, err := svc.Register(context.Background(), "test@example.com", "StrongP4ss", "Test User")
	require.NoError(t, err)

	var ws *domain.Workspace
	wsRepo.mu.RLock()
	for _, w := range wsRepo.items {
		if w.OwnerID == user.ID {
			ws = w
			break
		}
	}
	wsRepo.mu.RUnlock()

	require.NotNil(t, ws, "default workspace should be created")
	assert.Equal(t, "Test User's Workspace", ws.Name)
}

// A caller that somehow passes an empty name (Register does not itself
// require one) must not produce an empty or malformed workspace name —
// fall back to the old generic default rather than "'s Workspace".
func TestRegister_EmptyNameFallsBackToGenericWorkspaceName(t *testing.T) {
	svc, _, _, wsRepo, _ := newTestService()

	user, _, err := svc.Register(context.Background(), "blank@example.com", "StrongP4ss", "   ")
	require.NoError(t, err)

	var ws *domain.Workspace
	wsRepo.mu.RLock()
	for _, w := range wsRepo.items {
		if w.OwnerID == user.ID {
			ws = w
			break
		}
	}
	wsRepo.mu.RUnlock()

	require.NotNil(t, ws)
	assert.Equal(t, "My Workspace", ws.Name)
}

func TestRegister_DuplicateEmail(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "dupe@example.com", "StrongP4ss", "User One")
	require.NoError(t, err)

	_, _, err = svc.Register(context.Background(), "dupe@example.com", "StrongP4ss", "User Two")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

func TestRegister_WeakPassword(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	tests := []struct {
		name     string
		password string
		wantErr  string
	}{
		{"too short", "Abc1", "at least 8"},
		{"no uppercase", "abcdefg1", "uppercase"},
		{"no lowercase", "ABCDEFG1", "lowercase"},
		{"no digit", "Abcdefgh", "digit"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := svc.Register(context.Background(), "weak@example.com", tt.password, "User")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestRegister_InvalidEmail(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "not-an-email", "StrongP4ss", "User")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid email")
}

// ---------------------------------------------------------------------------
// Tests: Registration gating (MESH_ALLOW_REGISTRATION / WithAllowRegistration)
// ---------------------------------------------------------------------------

func newClosedTestService() (*Service, *mockUserRepo) {
	userRepo := newMockUserRepo()
	refreshRepo := newMockRefreshTokenRepo()
	wsRepo := newMockWorkspaceRepo()
	wsMemberRepo := newMockWorkspaceMemberRepo()

	svc := NewService(userRepo, refreshRepo, wsRepo, wsMemberRepo, testJWTSecret, WithAllowRegistration(false))
	return svc, userRepo
}

func TestRegister_DefaultAllowsRegistration(t *testing.T) {
	// NewService with no options at all — the zero-value Option slice — must
	// still default to open, matching the documented "default true" policy.
	svc, _, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "first@example.com", "StrongP4ss", "First User")
	require.NoError(t, err)

	_, _, err = svc.Register(context.Background(), "second@example.com", "StrongP4ss", "Second User")
	require.NoError(t, err, "registration must stay open for every user when the flag is not overridden")
}

func TestRegister_ClosedBlocksSecondUser(t *testing.T) {
	svc, _ := newClosedTestService()

	// First user: database starts with zero users, so this must always succeed
	// even though registration is closed — this is the bootstrap invariant.
	_, _, err := svc.Register(context.Background(), "admin@example.com", "StrongP4ss", "Admin")
	require.NoError(t, err, "the first user on a fresh install must always be able to register")

	// Second user: the instance now has one user, so the closed flag must bite.
	_, _, err = svc.Register(context.Background(), "intruder@example.com", "StrongP4ss", "Intruder")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRegistrationClosed)
	assert.Contains(t, err.Error(), "registration is closed")
}

func TestRegister_ClosedStillRejectsWhenFirstAttemptFailed(t *testing.T) {
	// Guards against a bootstrap invariant implemented as "no successful
	// registration yet" instead of "the users table is actually empty" — a
	// failed first attempt (e.g. weak password) must not leave the instance
	// open forever.
	svc, _ := newClosedTestService()

	_, _, err := svc.Register(context.Background(), "weak@example.com", "weak", "Weak")
	require.Error(t, err, "weak password must still be rejected before the registration gate would matter")

	// No user was ever created, so the bootstrap exception must still apply.
	_, _, err = svc.Register(context.Background(), "admin@example.com", "StrongP4ss", "Admin")
	require.NoError(t, err, "zero users means the bootstrap exception still applies after a failed attempt")

	// Now a real user exists — the gate must close.
	_, _, err = svc.Register(context.Background(), "second@example.com", "StrongP4ss", "Second")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrRegistrationClosed)
}

func TestRegistrationOpen_MirrorsRegisterDecision(t *testing.T) {
	svc, _ := newClosedTestService()
	ctx := context.Background()

	// Zero users: RegistrationOpen must agree with Register's own bootstrap
	// exception — this is what the frontend /auth/config endpoint relies on.
	open, err := svc.RegistrationOpen(ctx)
	require.NoError(t, err)
	assert.True(t, open, "RegistrationOpen must report open while the instance has zero users")

	_, _, err = svc.Register(ctx, "admin@example.com", "StrongP4ss", "Admin")
	require.NoError(t, err)

	open, err = svc.RegistrationOpen(ctx)
	require.NoError(t, err)
	assert.False(t, open, "RegistrationOpen must report closed once a user exists and the flag is off")
}

// countErrorUserRepo wraps mockUserRepo but fails Count — used to prove that
// RegistrationOpen short-circuits on the (common) allow=true path without
// ever touching the user count.
type countErrorUserRepo struct {
	*mockUserRepo
}

func (r *countErrorUserRepo) Count(_ context.Context) (int, error) {
	return 0, errors.New("Count must not be called while allowRegistration=true")
}

func TestRegistrationOpen_DefaultTrueNeverCountsUsers(t *testing.T) {
	userRepo := &countErrorUserRepo{newMockUserRepo()}
	refreshRepo := newMockRefreshTokenRepo()
	wsRepo := newMockWorkspaceRepo()
	wsMemberRepo := newMockWorkspaceMemberRepo()
	svc := NewService(userRepo, refreshRepo, wsRepo, wsMemberRepo, testJWTSecret)

	open, err := svc.RegistrationOpen(context.Background())
	require.NoError(t, err, "RegistrationOpen must not call Count (and hit its error) when the flag defaults to open")
	assert.True(t, open)
}

// With the flag closed, RegistrationOpen has no shortcut and must actually
// call Count — a failure there must be surfaced, not swallowed into a
// default true/false.
func TestRegistrationOpen_ClosedPropagatesCountError(t *testing.T) {
	userRepo := &countErrorUserRepo{newMockUserRepo()}
	refreshRepo := newMockRefreshTokenRepo()
	wsRepo := newMockWorkspaceRepo()
	wsMemberRepo := newMockWorkspaceMemberRepo()
	svc := NewService(userRepo, refreshRepo, wsRepo, wsMemberRepo, testJWTSecret, WithAllowRegistration(false))

	_, err := svc.RegistrationOpen(context.Background())
	require.Error(t, err, "a Count failure must be surfaced, not swallowed")
	assert.Contains(t, err.Error(), "Count must not be called")
}

// Register calls RegistrationOpen internally; a Count failure there must
// propagate out of Register too, rather than being misreported as either a
// successful registration or ErrRegistrationClosed.
func TestRegister_PropagatesRegistrationOpenError(t *testing.T) {
	userRepo := &countErrorUserRepo{newMockUserRepo()}
	refreshRepo := newMockRefreshTokenRepo()
	wsRepo := newMockWorkspaceRepo()
	wsMemberRepo := newMockWorkspaceMemberRepo()
	svc := NewService(userRepo, refreshRepo, wsRepo, wsMemberRepo, testJWTSecret, WithAllowRegistration(false))

	_, _, err := svc.Register(context.Background(), "someone@example.com", "StrongP4ss", "Someone")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRegistrationClosed, "a Count failure must not be misreported as a closed-registration rejection")
	assert.Contains(t, err.Error(), "Count must not be called")
}

// ---------------------------------------------------------------------------
// Tests: Login
// ---------------------------------------------------------------------------

func TestLogin_Success(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	// Register first.
	_, _, err := svc.Register(context.Background(), "login@example.com", "StrongP4ss", "Login User")
	require.NoError(t, err)

	// Login.
	user, tokens, err := svc.Login(context.Background(), "login@example.com", "StrongP4ss")
	require.NoError(t, err)
	require.NotNil(t, user)
	require.NotNil(t, tokens)
	assert.Equal(t, "login@example.com", user.Email)
	assert.NotEmpty(t, tokens.AccessToken)
	assert.NotEmpty(t, tokens.RefreshToken)
}

func TestLogin_WrongPassword(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "wrongpw@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	_, _, err = svc.Login(context.Background(), "wrongpw@example.com", "WrongPassword1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid email or password")
}

func TestLogin_NonExistentEmail(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, _, err := svc.Login(context.Background(), "nobody@example.com", "StrongP4ss")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid email or password")
}

func TestLogin_InactiveUser(t *testing.T) {
	svc, userRepo, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "inactive@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	// Deactivate the user.
	userRepo.mu.Lock()
	for _, u := range userRepo.users {
		if u.Email == "inactive@example.com" {
			u.IsActive = false
		}
	}
	userRepo.mu.Unlock()

	_, _, err = svc.Login(context.Background(), "inactive@example.com", "StrongP4ss")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inactive")
}

// AC: a deactivated account probed with a WRONG password must
// be indistinguishable from a nonexistent account — same error TYPE, not
// merely the same string. Before the fix, IsActive was checked BEFORE the
// password, so this exact request (wrong password, inactive account)
// returned ErrUserInactive — a body an attacker could tell apart from
// ErrInvalidCredentials in one request, no brute force needed, revealing
// "an account exists at this email" on an instance where registration is
// closed.
//
// MUTATION CONTROL: put the `if !user.IsActive { return nil, nil,
// ErrUserInactive }` block back BEFORE the bcrypt.CompareHashAndPassword
// call in Service.Login (i.e. restore the pre-fix order) and this test
// must go RED — err would be ErrUserInactive, not ErrInvalidCredentials,
// and the ErrorIs assertion below fails.
//
// Verified red on the pre-fix ordering (IsActive checked before the
// password) — actual captured output:
//
//	--- FAIL: TestLogin_InactiveUser_WrongPassword_IndistinguishableFromNonexistent (0.08s)
//	    service_test.go:719:
//	        	Error Trace:	internal/auth/service_test.go:719
//	        	Error:      	Target error should be in err chain:
//	        	            	expected: "[401] invalid email or password"
//	        	            	in chain: "[401] user account is inactive"
//	        	Messages:   	a WRONG password against a deactivated account must
//	        	            	return the SAME error as a nonexistent account — not
//	        	            	ErrUserInactive
//	    service_test.go:727:
//	        	Error:      	Not equal:
//	        	            	expected: "[401] invalid email or password"
//	        	            	actual  : "[401] user account is inactive"
//	FAIL
func TestLogin_InactiveUser_WrongPassword_IndistinguishableFromNonexistent(t *testing.T) {
	svc, userRepo, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "inactive-wrongpw@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	userRepo.mu.Lock()
	for _, u := range userRepo.users {
		if u.Email == "inactive-wrongpw@example.com" {
			u.IsActive = false
		}
	}
	userRepo.mu.Unlock()

	_, _, inactiveErr := svc.Login(context.Background(), "inactive-wrongpw@example.com", "TotallyWrongPassword1")
	require.Error(t, inactiveErr)
	assert.ErrorIs(t, inactiveErr, ErrInvalidCredentials,
		"a WRONG password against a deactivated account must return the SAME error as a nonexistent account — not ErrUserInactive")
	assert.NotErrorIs(t, inactiveErr, ErrUserInactive,
		"ErrUserInactive must never surface for an incorrect password — that is exactly the oracle this fix closes")

	_, _, nonexistentErr := svc.Login(context.Background(), "no-such-account@example.com", "TotallyWrongPassword1")
	require.Error(t, nonexistentErr)

	assert.Equal(t, nonexistentErr.Error(), inactiveErr.Error(),
		"deactivated-account-wrong-password and nonexistent-account-wrong-password must produce byte-identical error text")
}

// AC, the complementary case: a deactivated account probed with
// the CORRECT password must still get the clear "account is inactive"
// response, not be folded into ErrInvalidCredentials. At that point the
// caller has already proven they hold the credential — telling the actual
// owner what happened to their account is not a leak.
func TestLogin_InactiveUser_CorrectPassword_StillReturnsClearInactiveError(t *testing.T) {
	svc, userRepo, _, _, _ := newTestService()

	_, _, err := svc.Register(context.Background(), "inactive-rightpw@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	userRepo.mu.Lock()
	for _, u := range userRepo.users {
		if u.Email == "inactive-rightpw@example.com" {
			u.IsActive = false
		}
	}
	userRepo.mu.Unlock()

	_, _, err = svc.Login(context.Background(), "inactive-rightpw@example.com", "StrongP4ss")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUserInactive,
		"the CORRECT password on a deactivated account must still surface the clear inactive-account error")
}

// ---------------------------------------------------------------------------
// Tests: RefreshTokens
// ---------------------------------------------------------------------------

func TestRefreshTokens_Success(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, tokens, err := svc.Register(context.Background(), "refresh@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	newTokens, err := svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err)
	require.NotNil(t, newTokens)
	assert.NotEmpty(t, newTokens.AccessToken)
	assert.NotEmpty(t, newTokens.RefreshToken)
	// New refresh token should differ from the old one.
	assert.NotEqual(t, tokens.RefreshToken, newTokens.RefreshToken)
}

func TestRefreshTokens_ExpiredToken(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	_, tokens, err := svc.Register(context.Background(), "expired@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	// Manually expire the refresh token.
	tokenHash := hashRefreshToken(tokens.RefreshToken)
	refreshRepo.mu.Lock()
	if t, ok := refreshRepo.tokens[tokenHash]; ok {
		t.ExpiresAt = time.Now().Add(-1 * time.Hour)
	}
	refreshRepo.mu.Unlock()

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expired")
}

// TestRefreshTokens_RevokedToken_WithinGraceWindow_ReturnsFreshPair pins
// Grace window: a replay of a token that died in an ordinary,
// successful rotation — the shape a client produces when it rotates
// successfully but never sees the response (dropped mobile connection,
// closed tab, proxy timeout) and retries with the only token it has — gets a
// fresh pair instead of a full-account revoke, as long as the replay lands
// inside the window (default 10s).
//
// Verified by mutation: this test fails against the earlier service
// (unconditional revoke-all on any replay of a revoked token) — it is not a
// restatement of the implementation.
func TestRefreshTokens_RevokedToken_WithinGraceWindow_ReturnsFreshPair(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "grace@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	// A second live session for the same user (another device) — what an
	// unconditional revoke-all would touch, and what the grace window must
	// NOT touch. This is the assertion that actually distinguishes
	// "grace window granted" from "happened to also return no error".
	otherHash := "other-device-token-hash"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	// First refresh: succeeds, rotates, and links the successor.
	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err)

	// Replay the now-revoked original token immediately — well inside the
	// default 10s window.
	newPair, err := svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err, "a replay inside the grace window must succeed, not be treated as theft")
	require.NotNil(t, newPair)
	assert.NotEmpty(t, newPair.RefreshToken)

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.Nil(t, otherToken.RevokedAt, "grace-window replay must not revoke the account's other sessions")
}

// TestRefreshTokens_RevokedToken_OutsideGraceWindow_TheftDetection is the
// other half of the AC: a replay older than the window gets no
// benefit of the doubt — full revoke, same as before the window existed.
func TestRefreshTokens_RevokedToken_OutsideGraceWindow_TheftDetection(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "stale-replay@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-token-hash-2"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err)

	// Jump the clock past the default 10s window before replaying.
	origTimeNow := timeNow
	future := time.Now().Add(11 * time.Second)
	timeNow = func() time.Time { return future }
	defer func() { timeNow = origTimeNow }()

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrTokenReused)

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.NotNil(t, otherToken.RevokedAt, "a replay outside the grace window must still revoke all sessions")
}

// TestRefreshTokens_RevokedToken_GraceWindowDisabled_AlwaysTheftDetection
// pins the rollback lever (WithRefreshReuseGraceWindow(0) /
// MESH_AUTH_REFRESH_REUSE_GRACE_WINDOW=0): with the window off, behavior
// matches the service before that fix exactly — no exceptions.
func TestRefreshTokens_RevokedToken_GraceWindowDisabled_AlwaysTheftDetection(t *testing.T) {
	userRepo := newMockUserRepo()
	refreshRepo := newMockRefreshTokenRepo()
	wsRepo := newMockWorkspaceRepo()
	wsMemberRepo := newMockWorkspaceMemberRepo()
	svc := NewService(userRepo, refreshRepo, wsRepo, wsMemberRepo, testJWTSecret, WithRefreshReuseGraceWindow(0))

	_, tokens, err := svc.Register(context.Background(), "no-grace@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err)

	// Immediate replay — would be grace-eligible under the default window,
	// but the kill switch must still treat it as theft.
	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrTokenReused)
}

// TestRefreshTokens_Rotation_GenerateTokenPairError covers the ordinary
// rotation path's own repo-failure branch: RevokeByHash already won (the old
// token is gone) when minting the replacement fails. The caller must see the
// error, not a partial/nil success — a lost old token with no new one handed
// back would strand the client with neither.
func TestRefreshTokens_Rotation_GenerateTokenPairError(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	_, tokens, err := svc.Register(context.Background(), "rotate-fail@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	refreshRepo.mu.Lock()
	refreshRepo.createErr = errors.New("db blip")
	refreshRepo.mu.Unlock()

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTokenReused, "a repo blip while minting the replacement is not theft")
}

// TestRefreshTokens_MintFailsAfterRevoke_RetryGetsGrace pins the contract the
// web client's refresh retry rests on (prod 27.10, agent-chat-e2e S03): the
// rotation revoked the old token, then its successor write ran past the
// deadline and the request answered 500. The client still holds only the old
// token; replaying it inside the grace window must mint a fresh pair and
// leave the user's other sessions alone.
func TestRefreshTokens_MintFailsAfterRevoke_RetryGetsGrace(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "mint-fail-retry@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-token-hash-mint-fail"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	refreshRepo.mu.Lock()
	refreshRepo.createErr = context.DeadlineExceeded
	refreshRepo.mu.Unlock()
	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.Error(t, err)
	refreshRepo.mu.Lock()
	refreshRepo.createErr = nil
	refreshRepo.mu.Unlock()

	retryPair, err := svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err, "a retry after a failed successor write must be grace-eligible")
	assert.NotEmpty(t, retryPair.RefreshToken)

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.Nil(t, otherToken.RevokedAt, "a failed successor write must not revoke the user's other sessions")
}

// TestRefreshTokens_ClientDisconnectAfterRevoke_RetryGetsGrace reproduces a
// page reload landing mid-rotation: the request context is cancelled right
// after the old token is revoked. The rotation must still insert its
// successor, so the browser's retry with the old token (it never saw the new
// cookie) gets a fresh pair inside the grace window instead of a theft
// verdict that revokes every session the user has.
func TestRefreshTokens_ClientDisconnectAfterRevoke_RetryGetsGrace(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "reload@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-token-hash-reload"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	ctx, cancel := context.WithCancel(context.Background())
	refreshRepo.afterRevokeByHash = cancel
	_, _ = svc.RefreshTokens(ctx, tokens.RefreshToken)
	refreshRepo.afterRevokeByHash = nil

	retryPair, err := svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err, "a retry after a mid-rotation disconnect must be grace-eligible")
	assert.NotEmpty(t, retryPair.RefreshToken)

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.Nil(t, otherToken.RevokedAt, "a client disconnect must not revoke the user's other sessions")
}

// TestRefreshTokens_RetryMidRotation_GetsGrace reproduces a page reload whose
// new page replays the old cookie while the first rotation is still in
// flight: the old token is already revoked but the new pair is not minted yet
// (prod: age_s=0.050 grace=false). The replay is sequential — it reads the
// token as already revoked — so it must already see the rotation's successor
// and get a fresh pair, leaving the user's other sessions alone.
func TestRefreshTokens_RetryMidRotation_GetsGrace(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "mid-rotation@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-token-hash-mid-rotation"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	var retryPair *TokenPair
	var retryErr error
	refreshRepo.afterRevokeByHash = func() {
		refreshRepo.afterRevokeByHash = nil
		retryPair, retryErr = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	}
	firstPair, err := svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err, "the rotation the retry overlapped must still succeed")
	assert.NotEmpty(t, firstPair.RefreshToken)

	require.NoError(t, retryErr, "a replay between revoke and successor insert must be grace-eligible")
	assert.NotEmpty(t, retryPair.RefreshToken)

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.Nil(t, otherToken.RevokedAt, "a mid-rotation replay must not revoke the user's other sessions")
}

// TestRefreshTokens_WithinGraceWindow_UserLookupError covers handleTokenReuse's
// own repo-failure branch: a replay lands inside the grace window (would
// otherwise mint a fresh pair), but looking up the user fails. The caller
// must see an error, not a fresh pair minted for an unverified account —
// and, just as importantly, the account's other live sessions must NOT be
// swept by this branch: a DB blip that could resolve on retry is not the
// same event as a confirmed theft, so it must not pay theft's cost.
func TestRefreshTokens_WithinGraceWindow_UserLookupError(t *testing.T) {
	svc, userRepo, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "lookup-fail@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-token-hash-lookup-fail"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.NoError(t, err)

	userRepo.mu.Lock()
	userRepo.getByIDErr = errors.New("db blip")
	userRepo.mu.Unlock()

	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTokenReused, "a repo blip while re-verifying the user is not theft")

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.Nil(t, otherToken.RevokedAt, "a user-lookup blip during a grace-eligible replay must not revoke other sessions either")
}

// TestRefreshTokens_WithinGraceWindow_UserNoLongerExists covers the other half
// of handleTokenReuse's user check: the lookup succeeds but finds nothing (or
// an inactive account) — must fail closed with ErrUserInactive, not mint a
// pair for an account that no longer has one to mint for.
func TestRefreshTokens_WithinGraceWindow_UserNoLongerExists(t *testing.T) {
	svc, _, refreshRepo, _, _ := newTestService()

	orphanUserID := uuid.New()
	oldHash := "orphan-old-hash"
	require.NoError(t, refreshRepo.Create(context.Background(), orphanUserID, oldHash, time.Now().Add(time.Hour)))
	revoked, err := refreshRepo.RevokeByHash(context.Background(), oldHash, "orphan-new-hash")
	require.NoError(t, err)
	require.True(t, revoked)

	// No user row for orphanUserID at all — the account was deleted after the
	// token was issued, or never existed. Exercise handleTokenReuse directly
	// (same package) with a stored record whose RevokedAt/ReplacedByHash are
	// already set the way the rotating RevokeByHash left them above — the exact shape
	// RefreshTokens hands it when reached through the real sequential-replay
	// path, without needing to also re-derive the token's plaintext/hash here.
	stored, err := refreshRepo.GetByHash(context.Background(), oldHash)
	require.NoError(t, err)
	require.NotNil(t, stored.RevokedAt)
	require.NotNil(t, stored.ReplacedByHash)

	_, err = svc.handleTokenReuse(context.Background(), stored, "already_revoked")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUserInactive)
}

// TestRefreshTokens_ConcurrentRequests_OnlyOneSucceeds pins the one-shot guarantee under
// concurrency with the grace window switched off (WithRefreshReuseGraceWindow(0), the
// rollback lever). Presenting one refresh token N times at once must then mint exactly
// one pair — never N — and every loser must land on the same theft-detection path as a
// sequential replay.
//
// This is a genuine regression test, not a restatement of the implementation: with the
// pre-fix service (revoke, then mint unconditionally) every goroutine here returns a
// distinct valid access token and the assertion below fails. Verified by mutation — the
// fix was removed and this test went red, then restored and it went green. Run under -race.
func TestRefreshTokens_ConcurrentRequests_OnlyOneSucceeds(t *testing.T) {
	const racers = 8

	refreshRepo := newMockRefreshTokenRepo()
	svc := NewService(newMockUserRepo(), refreshRepo, newMockWorkspaceRepo(), newMockWorkspaceMemberRepo(), testJWTSecret, WithRefreshReuseGraceWindow(0))

	_, tokens, err := svc.Register(context.Background(), "race@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	// Install the barrier only now, so registration's own repo calls don't trip it.
	// Every racer will hold inside GetByHash until all 8 have read the token as
	// un-revoked — the exact window the old code minted from.
	refreshRepo.readBarrier = newRaceBarrier(racers)

	// Release every goroutine at once so they collide inside RefreshTokens rather than
	// serialising on goroutine start-up.
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]*TokenPair, racers)
	errs := make([]error, racers)

	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
		}(i)
	}
	close(start)
	wg.Wait()

	var succeeded int
	minted := make(map[string]struct{})
	for i := 0; i < racers; i++ {
		if errs[i] == nil {
			succeeded++
			require.NotNil(t, results[i])
			minted[results[i].AccessToken] = struct{}{}
			continue
		}
		// Every loser must be told the token was reused, not handed some other error.
		assert.ErrorIs(t, errs[i], ErrTokenReused,
			"racer %d lost the rotation but did not get the theft-detection error", i)
		assert.Nil(t, results[i], "racer %d got an error AND a token pair", i)
	}

	assert.Equal(t, 1, succeeded,
		"one-shot refresh token minted %d pairs under %d concurrent requests; exactly 1 is allowed",
		succeeded, racers)
	assert.Len(t, minted, succeeded, "distinct access tokens must equal the number of winners")
}

// TestRefreshTokens_ConcurrentRequests_WithinGraceWindow_NoSweep reproduces a page
// reload whose new page sends the refresh cookie while the old page's refresh is
// still reading it: both requests see the token live, one wins the conditional
// revoke, the other loses it (prod: reason=lost_conditional_revoke grace=false, the
// user logged out everywhere). The winner has already recorded its successor, so a
// loser inside the grace window is the same benign replay as a sequential one and
// must get a fresh pair, without revoking the user's other sessions.
func TestRefreshTokens_ConcurrentRequests_WithinGraceWindow_NoSweep(t *testing.T) {
	const racers = 8

	svc, _, refreshRepo, _, _ := newTestService()

	user, tokens, err := svc.Register(context.Background(), "race-grace@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-token-hash-race-grace"
	require.NoError(t, refreshRepo.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	refreshRepo.readBarrier = newRaceBarrier(racers)

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]*TokenPair, racers)
	errs := make([]error, racers)

	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
		}(i)
	}
	close(start)
	wg.Wait()
	refreshRepo.readBarrier = nil

	for i := 0; i < racers; i++ {
		require.NoError(t, errs[i], "racer %d: a concurrent replay inside the grace window must not be theft", i)
		require.NotNil(t, results[i])
	}

	refreshRepo.mu.RLock()
	otherToken := refreshRepo.tokens[otherHash]
	refreshRepo.mu.RUnlock()
	require.NotNil(t, otherToken)
	assert.Nil(t, otherToken.RevokedAt, "a concurrent replay inside the grace window must not revoke other sessions")
}

func TestRefreshTokens_InvalidToken(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, err := svc.RefreshTokens(context.Background(), "rt_completely_invalid_token")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid refresh token")
}

// ---------------------------------------------------------------------------
// Tests: ValidateAccessToken
// ---------------------------------------------------------------------------

func TestValidateAccessToken_Valid(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, tokens, err := svc.Register(context.Background(), "validate@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	claims, err := svc.ValidateAccessToken(tokens.AccessToken)
	require.NoError(t, err)
	require.NotNil(t, claims)
	assert.Equal(t, "validate@example.com", claims.Email)
	assert.Equal(t, "User", claims.Name)
}

func TestValidateAccessToken_Expired(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	// Override clock to create an already-expired token.
	past := time.Now().Add(-1 * time.Hour)
	origTimeNow := timeNow
	timeNow = func() time.Time { return past }

	_, tokens, err := svc.Register(context.Background(), "expiredaccess@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	// Restore clock.
	timeNow = origTimeNow

	_, err = svc.ValidateAccessToken(tokens.AccessToken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid or expired")
}

func TestValidateAccessToken_InvalidSignature(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	// Create a service with a different secret.
	otherSvc := NewService(newMockUserRepo(), newMockRefreshTokenRepo(), newMockWorkspaceRepo(), newMockWorkspaceMemberRepo(), "different-secret-key-for-signing!")

	_, tokens, err := otherSvc.Register(context.Background(), "other@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	// Validate with the original service (different secret).
	_, err = svc.ValidateAccessToken(tokens.AccessToken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid or expired")
}

func TestValidateAccessToken_Malformed(t *testing.T) {
	svc, _, _, _, _ := newTestService()

	_, err := svc.ValidateAccessToken("not-a-jwt-token")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid or expired")
}

// ---------------------------------------------------------------------------
// Tests: ValidatePassword
// ---------------------------------------------------------------------------

func TestValidatePassword(t *testing.T) {
	assert.NoError(t, ValidatePassword("StrongP4ss"))
	assert.NoError(t, ValidatePassword("A1bcdefg"))
	assert.Error(t, ValidatePassword("short1A"))   // too short
	assert.Error(t, ValidatePassword("alllower1")) // no uppercase
	assert.Error(t, ValidatePassword("ALLUPPER1")) // no lowercase
	assert.Error(t, ValidatePassword("NoDigits"))  // no digit
}

// Everything the policy accepts must also hash: bcrypt stops at 72 bytes.
func TestValidatePassword_LengthMatchesBcryptLimit(t *testing.T) {
	longest := "Aa1" + strings.Repeat("x", 69)
	require.NoError(t, ValidatePassword(longest))
	_, err := bcrypt.GenerateFromPassword([]byte(longest), bcrypt.MinCost)
	require.NoError(t, err)

	assert.ErrorIs(t, ValidatePassword(longest+"x"), ErrPasswordTooLong)
	// multi-byte characters count by bytes, as bcrypt does
	assert.ErrorIs(t, ValidatePassword("Aa1"+strings.Repeat("я", 35)), ErrPasswordTooLong)
}

func (r *mockUserRepo) UpdateEmail(_ context.Context, _ uuid.UUID, _ string) error { return nil }

func (r *mockUserRepo) UpdatePasswordHash(_ context.Context, _ uuid.UUID, _ string) error { return nil }

type lostRevokeRefreshRepo struct {
	*mockRefreshTokenRepo
	forceFalseRevoke atomic.Bool
}

func (r *lostRevokeRefreshRepo) RevokeByHash(ctx context.Context, tokenHash, successorHash string) (bool, error) {
	if r.forceFalseRevoke.CompareAndSwap(true, false) {
		return false, nil
	}
	return r.mockRefreshTokenRepo.RevokeByHash(ctx, tokenHash, successorHash)
}

func TestRefreshTokens_LostConditionalRevokeWithoutRevokedAtLogsAndSweeps(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	userRepo := newMockUserRepo()
	baseRefresh := newMockRefreshTokenRepo()
	refreshRepo := &lostRevokeRefreshRepo{mockRefreshTokenRepo: baseRefresh}
	svc := NewService(userRepo, refreshRepo, newMockWorkspaceRepo(), newMockWorkspaceMemberRepo(), testJWTSecret)

	user, tokens, err := svc.Register(context.Background(), "lost-revoke@example.com", "StrongP4ss", "User")
	require.NoError(t, err)

	otherHash := "other-device-hash"
	require.NoError(t, baseRefresh.Create(context.Background(), user.ID, otherHash, time.Now().Add(time.Hour)))

	refreshRepo.forceFalseRevoke.Store(true)
	_, err = svc.RefreshTokens(context.Background(), tokens.RefreshToken)
	require.ErrorIs(t, err, ErrTokenReused)

	baseRefresh.mu.RLock()
	other := baseRefresh.tokens[otherHash]
	baseRefresh.mu.RUnlock()
	require.NotNil(t, other)
	require.NotNil(t, other.RevokedAt, "all user sessions must be swept on unexpected lost conditional revoke")

	logs := buf.String()
	assert.Contains(t, logs, "refresh token reuse detected")
	assert.Contains(t, logs, "reason=lost_conditional_revoke")
	assert.Contains(t, logs, "grace=false")
}

func TestRegister_DefaultLocale(t *testing.T) {
	svc, users, _, workspaces, _ := newTestService()
	WithDefaultLocale("ru")(svc)
	ctx := t.Context()
	user, _, err := svc.Register(ctx, "test@example.com", "StrongP4ss", "Алексей")
	require.NoError(t, err)
	stored, err := users.GetByID(ctx, user.ID)
	require.NoError(t, err)
	require.Equal(t, "ru", stored.Locale)
	require.False(t, stored.LocaleSetExplicitly)
	list, err := workspaces.ListByOwner(ctx, user.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "Пространство — Алексей", list[0].Name)
}
