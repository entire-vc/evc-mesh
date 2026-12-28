package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestAcceptInvite_AuthenticatedPasswordless(t *testing.T) {
	invites, userRepo, _ := newInviteTestFixture(t, "Alice@Example.com")
	u := &domain.User{
		ID:       uuid.New(),
		Email:    "alice@example.com",
		Name:     "Alice",
		Username: "alice",
		IsActive: true,
	}
	require.NoError(t, userRepo.Create(context.Background(), u))

	access, refresh, err := invites.AcceptInvite(context.Background(), AcceptInviteInput{
		Token:               "invite-token-for-test",
		AuthenticatedUserID: u.ID,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, access)
	assert.NotEmpty(t, refresh)
}

func TestAcceptInvite_AuthenticatedEmailMismatchForbidden(t *testing.T) {
	invites, userRepo, _ := newInviteTestFixture(t, "alice@example.com")
	other := &domain.User{
		ID:       uuid.New(),
		Email:    "bob@example.com",
		Name:     "Bob",
		Username: "bob",
		IsActive: true,
	}
	require.NoError(t, userRepo.Create(context.Background(), other))

	_, _, err := invites.AcceptInvite(context.Background(), AcceptInviteInput{
		Token:               "invite-token-for-test",
		AuthenticatedUserID: other.ID,
	})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.Code)
}

func TestAcceptInvite_AuthenticatedInactiveRejected(t *testing.T) {
	invites, userRepo, _ := newInviteTestFixture(t, "alice@example.com")
	inactive := &domain.User{
		ID:       uuid.New(),
		Email:    "alice@example.com",
		Name:     "Alice",
		Username: "alice",
		IsActive: false,
	}
	require.NoError(t, userRepo.Create(context.Background(), inactive))

	_, _, err := invites.AcceptInvite(context.Background(), AcceptInviteInput{
		Token:               "invite-token-for-test",
		AuthenticatedUserID: inactive.ID,
	})
	require.ErrorIs(t, err, auth.ErrUserInactive)
}

type txInviteRepo struct {
	minimalInviteRepo
	called bool
	err    error
}

func (r *txInviteRepo) AcceptWithMembership(_ context.Context, _ *domain.WorkspaceInvite, _ uuid.UUID) error {
	r.called = true
	return r.err
}

func TestAcceptInvite_SSOOnlyAndTxAtomicity(t *testing.T) {
	userRepo := NewMockUserRepository()
	authSvc := auth.NewService(userRepo, minimalRefreshTokenRepo{}, nil, nil, testAuthJWTSecret)
	inviteRepo := &txInviteRepo{}
	memberRepo := &minimalWorkspaceMemberRepo{}
	invites := NewInviteService(inviteRepo, userRepo, memberRepo, nil, nil, authSvc, "https://mesh.example.com", WithInviteSSOOnly(true))

	wsID := uuid.New()
	inv := &domain.WorkspaceInvite{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "alice@example.com",
		Role:        domain.RoleMember,
		Token:       "invite-token-sso",
		ExpiresAt:   time.Now().Add(24 * time.Hour),
		CreatedAt:   time.Now(),
	}
	require.NoError(t, inviteRepo.Create(context.Background(), inv))

	// Anonymous password accept is refused with 403 sso_only.
	_, _, err := invites.AcceptInvite(context.Background(), AcceptInviteInput{
		Token:    "invite-token-sso",
		Name:     "Alice",
		Password: "StrongP4ss",
	})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.Code)
	assert.Equal(t, "sso_only", apiErr.ErrorCode)
	assert.False(t, inviteRepo.called)

	// Authenticated passwordless accept still succeeds and runs via AcceptWithMembership.
	u := &domain.User{
		ID:       uuid.New(),
		Email:    "alice@example.com",
		Name:     "Alice",
		Username: "alice",
		IsActive: true,
	}
	require.NoError(t, userRepo.Create(context.Background(), u))
	quotaRepo := newFakeQuotaRepo()
	quotaRepo.wsQuotas[wsID] = &domain.WorkspaceQuota{ReadOnlyMode: true}
	invites.(*inviteService).SetQuotaService(NewQuotaService(quotaRepo, config.QuotaConfig{}))
	input := AcceptInviteInput{Token: inv.Token, AuthenticatedUserID: u.ID}
	_, _, err = invites.AcceptInvite(context.Background(), input)
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusForbidden, apiErr.Code)
	require.Equal(t, apierror.CodeWorkspaceReadOnly, apiErr.ErrorCode)
	require.False(t, inviteRepo.called)

	quotaRepo.wsQuotas[wsID].ReadOnlyMode = false
	access, refresh, err := invites.AcceptInvite(context.Background(), input)
	require.NoError(t, err)
	assert.NotEmpty(t, access)
	assert.NotEmpty(t, refresh)
	assert.True(t, inviteRepo.called)

	// Error from AcceptWithMembership propagates as *apierror.Error.
	inviteRepo.err = apierror.BadRequest("invite is invalid or has expired")
	_, _, err = invites.AcceptInvite(context.Background(), AcceptInviteInput{
		Token:               "invite-token-sso",
		AuthenticatedUserID: u.ID,
	})
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
}
