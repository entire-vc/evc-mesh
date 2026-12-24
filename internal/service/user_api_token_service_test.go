package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

type memTokenRepo struct {
	rows    map[uuid.UUID]*domain.UserAPIToken
	touched int
	failGet error
}

func (m *memTokenRepo) Create(_ context.Context, t *domain.UserAPIToken) error {
	cp := *t
	m.rows[t.ID] = &cp
	return nil
}
func (m *memTokenRepo) GetByDigest(_ context.Context, d string) (*domain.UserAPIToken, error) {
	if m.failGet != nil {
		return nil, m.failGet
	}
	for _, r := range m.rows {
		if r.TokenSHA256 == d {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}
func (m *memTokenRepo) GetForUser(context.Context, uuid.UUID, uuid.UUID) (*domain.UserAPIToken, error) {
	return nil, nil
}
func (m *memTokenRepo) ListByUser(context.Context, uuid.UUID) ([]domain.UserAPIToken, error) {
	return nil, nil
}
func (m *memTokenRepo) Revoke(_ context.Context, _, id uuid.UUID) (bool, error) {
	r, ok := m.rows[id]
	if !ok || r.RevokedAt != nil {
		return false, nil
	}
	now := time.Now()
	r.RevokedAt = &now
	return true, nil
}
func (m *memTokenRepo) TouchLastUsed(context.Context, uuid.UUID, time.Time, time.Duration) error {
	m.touched++
	return nil
}

type memUsers struct {
	rows map[uuid.UUID]*domain.User
	err  error
}

// GetByID mirrors UserRepo.GetByID: (nil, nil) for an unknown id.
func (m *memUsers) GetByID(_ context.Context, id uuid.UUID) (*domain.User, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.rows[id], nil
}

type memMembership struct {
	member bool
	err    error
}

func (m *memMembership) check(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return m.member, m.err
}

type tokenSvcFixture struct {
	svc     *UserAPITokenService
	repo    *memTokenRepo
	users   *memUsers
	members *memMembership
	user    *domain.User
}

func newTokenFixture(member bool) *tokenSvcFixture {
	f := &tokenSvcFixture{
		repo:    &memTokenRepo{rows: map[uuid.UUID]*domain.UserAPIToken{}},
		members: &memMembership{member: member},
		user:    &domain.User{ID: uuid.New(), IsActive: true},
	}
	f.users = &memUsers{rows: map[uuid.UUID]*domain.User{f.user.ID: f.user}}
	f.svc = NewUserAPITokenService(f.repo, f.users, f.members.check)
	return f
}

func newTokenSvc(member bool) (*UserAPITokenService, *memTokenRepo, *domain.User) {
	f := newTokenFixture(member)
	return f.svc, f.repo, f.user
}

// A user-store or membership-store failure is a backend error (503 at the
// middleware), never ErrUserAPITokenInvalid (401): an outage must not read as
// a revoked token. A missing user and a non-member stay invalid.
func TestUserAPIToken_OwnerAndMembershipStorageFailuresAreNotInvalid(t *testing.T) {
	ctx := context.Background()
	f := newTokenFixture(true)
	iss, err := f.svc.Issue(ctx, IssueUserAPITokenInput{UserID: f.user.ID, WorkspaceID: uuid.New(), Scopes: []string{"read"}})
	require.NoError(t, err)
	_, _, err = f.svc.Authenticate(ctx, iss.Raw)
	require.NoError(t, err, "control")

	f.users.err = errors.New("users table unavailable")
	_, _, err = f.svc.Authenticate(ctx, iss.Raw)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUserAPITokenInvalid, "user lookup failure")
	f.users.err = nil

	f.members.err = errors.New("workspace_members unavailable")
	_, _, err = f.svc.Authenticate(ctx, iss.Raw)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUserAPITokenInvalid, "membership lookup failure")
	_, err = f.svc.Issue(ctx, IssueUserAPITokenInput{UserID: f.user.ID, WorkspaceID: uuid.New(), Scopes: []string{"read"}})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "workspace access denied", "an outage is not a refusal at issue time either")
	f.members.err = nil

	f.members.member = false
	_, _, err = f.svc.Authenticate(ctx, iss.Raw)
	assert.ErrorIs(t, err, ErrUserAPITokenInvalid, "not a member")
	f.members.member = true

	delete(f.users.rows, f.user.ID)
	_, _, err = f.svc.Authenticate(ctx, iss.Raw)
	assert.ErrorIs(t, err, ErrUserAPITokenInvalid, "user gone")
}

// base64url uses '_' itself: every minted token must authenticate whatever
// its random part holds, so the parser works by fixed offsets. 300 tokens
// make a '_' in the secret part a near certainty (p(miss) ≈ (63/64)^(43*300)).
func TestUserAPIToken_EveryMintedTokenAuthenticates(t *testing.T) {
	svc, repo, u := newTokenSvc(true)
	ws := uuid.New()
	sawUnderscore := false
	for i := 0; i < 300; i++ {
		iss, err := svc.Issue(context.Background(), IssueUserAPITokenInput{UserID: u.ID, WorkspaceID: ws, Scopes: []string{"read"}})
		require.NoError(t, err)
		require.Len(t, iss.Raw, len("mpat_")+8+1+43)
		if strings.Contains(iss.Raw[14:], "_") {
			sawUnderscore = true
		}
		tok, user, err := svc.Authenticate(context.Background(), iss.Raw)
		require.NoError(t, err, iss.Raw[:14])
		assert.Equal(t, iss.Token.ID, tok.ID)
		assert.Equal(t, u.ID, user.ID)
		assert.NotEqual(t, iss.Raw, repo.rows[iss.Token.ID].TokenSHA256)
	}
	assert.True(t, sawUnderscore, "the sample must include a secret with '_'")
}

func TestUserAPIToken_AuthenticateRefusals(t *testing.T) {
	ctx := context.Background()
	svc, repo, u := newTokenSvc(true)
	iss, err := svc.Issue(ctx, IssueUserAPITokenInput{UserID: u.ID, WorkspaceID: uuid.New(), Scopes: []string{"read"}, ExpiresInDays: 1})
	require.NoError(t, err)
	_, _, err = svc.Authenticate(ctx, iss.Raw)
	require.NoError(t, err, "control")

	for name, raw := range map[string]string{
		"empty":      "",
		"agk":        "agk_ws_" + strings.Repeat("a", 48),
		"short":      iss.Raw[:len(iss.Raw)-1],
		"bad hint":   "mpat_zzzzzzzz_" + iss.Raw[14:],
		"no sep":     "mpat_0123abcdX" + iss.Raw[14:],
		"tampered":   iss.Raw[:len(iss.Raw)-1] + flip(iss.Raw[len(iss.Raw)-1]),
		"other hint": "mpat_00000000_" + iss.Raw[14:],
	} {
		_, _, authErr := svc.Authenticate(ctx, raw)
		assert.ErrorIs(t, authErr, ErrUserAPITokenInvalid, name)
	}

	svc.now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	_, _, err = svc.Authenticate(ctx, iss.Raw)
	assert.ErrorIs(t, err, ErrUserAPITokenInvalid, "expired")
	svc.now = time.Now

	u.IsActive = false
	_, _, err = svc.Authenticate(ctx, iss.Raw)
	assert.ErrorIs(t, err, ErrUserAPITokenInvalid, "inactive user")
	u.IsActive = true

	require.NoError(t, svc.Revoke(ctx, u.ID, iss.Token.ID))
	_, _, err = svc.Authenticate(ctx, iss.Raw)
	assert.ErrorIs(t, err, ErrUserAPITokenInvalid, "revoked")

	repo.failGet = errors.New("db down")
	_, _, err = svc.Authenticate(ctx, iss.Raw)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUserAPITokenInvalid, "a storage failure is not a bad token")

	notMember, _, u2 := newTokenSvc(false)
	_, err = notMember.Issue(ctx, IssueUserAPITokenInput{UserID: u2.ID, WorkspaceID: uuid.New(), Scopes: []string{"read"}})
	require.Error(t, err)
}

func flip(b byte) string {
	if b == 'A' {
		return "B"
	}
	return "A"
}

func TestUserAPIToken_IssueNormalizesScopesAndLifetime(t *testing.T) {
	svc, _, u := newTokenSvc(true)
	iss, err := svc.Issue(context.Background(), IssueUserAPITokenInput{UserID: u.ID, WorkspaceID: uuid.New(),
		Scopes: []string{"write", "read", "write", " human_gate:answer "}})
	require.NoError(t, err)
	assert.Equal(t, []string{"human_gate:answer", "read", "write"}, []string(iss.Token.Scopes))
	assert.WithinDuration(t, time.Now().Add(90*24*time.Hour), iss.Token.ExpiresAt, time.Minute)
	for _, days := range []int{-1, 366} {
		_, issueErr := svc.Issue(context.Background(), IssueUserAPITokenInput{UserID: u.ID, WorkspaceID: uuid.New(), Scopes: []string{"read"}, ExpiresInDays: days})
		assert.Error(t, issueErr, days)
	}
	_, err = svc.Issue(context.Background(), IssueUserAPITokenInput{UserID: u.ID, WorkspaceID: uuid.New(), Scopes: []string{"admin"}})
	assert.Error(t, err)
}
