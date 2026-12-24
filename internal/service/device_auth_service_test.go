package service

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func TestNormalizeDeviceUserCode(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"ABCD-EFGH", "ABCD-EFGH", true},
		{"abcd-efgh", "ABCD-EFGH", true},
		{"abcdefgh", "ABCD-EFGH", true},
		{"  ab cd - ef gh  ", "ABCD-EFGH", true},
		{"2345-6789", "2345-6789", true},
		{"", "", false},
		{"ABC-DEF", "", false},
		{"ABCD-EFGH-I", "", false},
		{"ABCD_EFGH", "", false},
		{"ABCD!EFGH", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeDeviceUserCode(tc.in)
		assert.Equal(t, tc.ok, ok, "input %q", tc.in)
		assert.Equal(t, tc.want, got, "input %q", tc.in)
	}
}

func TestDeviceAuthCipher_RoundTripAndFailClosed(t *testing.T) {
	rawKey := make([]byte, 32)
	for i := range rawKey {
		rawKey[i] = byte(i + 1)
	}
	b64Key := base64.StdEncoding.EncodeToString(rawKey)

	k1, err := DeriveDeviceAuthKey(b64Key, "jwt-secret")
	require.NoError(t, err)
	require.Len(t, k1, 32)

	// Fallback to JWT secret when integration key is absent.
	k2, err := DeriveDeviceAuthKey("", "jwt-secret")
	require.NoError(t, err)
	require.Len(t, k2, 32)
	assert.NotEqual(t, k1, k2, "integration key must be preferred over jwt secret")

	// Fails closed when both are empty.
	_, err = DeriveDeviceAuthKey("", "   ")
	require.Error(t, err)

	c1, err := NewDeviceAuthCipher(k1)
	require.NoError(t, err)
	c2, err := NewDeviceAuthCipher(k2)
	require.NoError(t, err)

	rowID := uuid.New()
	secret := "mpat_0123abcd_super_secret_token_payload_1234567890"
	ct, err := c1.Seal(rowID, secret)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ct, "enc:v1:"))
	assert.NotContains(t, ct, secret)

	// Same key + same row ID opens cleanly.
	plain, err := c1.Open(rowID, ct)
	require.NoError(t, err)
	assert.Equal(t, secret, plain)

	// Swapped row ID (AAD mismatch) must fail closed.
	_, err = c1.Open(uuid.New(), ct)
	require.Error(t, err)

	// Wrong key must fail closed.
	_, err = c2.Open(rowID, ct)
	require.Error(t, err)

	// Plaintext without enc:v1: prefix must fail closed.
	_, err = c1.Open(rowID, secret)
	require.Error(t, err)

	// Keyed HMAC-SHA256 digest depends on secret server key material (never a public constant).
	d1 := c1.Digest("sample-device-code")
	d2 := c2.Digest("sample-device-code")
	assert.Len(t, d1, 64)
	assert.NotEqual(t, d1, d2, "different server keys must produce different device_code digests")
	assert.Equal(t, d1, c1.Digest("sample-device-code"), "digest must be deterministic for the same key")
}

type fakeDeviceAuthRepo struct {
	created      *domain.DeviceAuthCode
	createErrs   []error
	byUserCode   map[string]*domain.DeviceAuthCode
	workspaces   []domain.DeviceAuthWorkspace
	approveOK    bool
	approveErr   error
	denyOK       bool
	pollOutcome  *domain.DeviceAuthPollOutcome
	cleanupCount int64
}

func (f *fakeDeviceAuthRepo) Create(_ context.Context, code *domain.DeviceAuthCode) error {
	if len(f.createErrs) > 0 {
		err := f.createErrs[0]
		f.createErrs = f.createErrs[1:]
		if err != nil {
			return err
		}
	}
	f.created = code
	if f.byUserCode == nil {
		f.byUserCode = map[string]*domain.DeviceAuthCode{}
	}
	f.byUserCode[code.UserCode] = code
	return nil
}
func (f *fakeDeviceAuthRepo) GetByUserCode(_ context.Context, userCode string) (*domain.DeviceAuthCode, error) {
	return f.byUserCode[userCode], nil
}
func (f *fakeDeviceAuthRepo) Approve(_ context.Context, _, _, _ uuid.UUID, _, _ string, _ []string, _ uuid.UUID, _ string, _, _ time.Time) (bool, error) {
	return f.approveOK, f.approveErr
}
func (f *fakeDeviceAuthRepo) Deny(_ context.Context, _, _ uuid.UUID, _ time.Time) (bool, error) {
	return f.denyOK, nil
}
func (f *fakeDeviceAuthRepo) Poll(_ context.Context, _ string, _ time.Time, _, _ int) (*domain.DeviceAuthPollOutcome, error) {
	return f.pollOutcome, nil
}
func (f *fakeDeviceAuthRepo) ListUserWorkspaces(_ context.Context, _ uuid.UUID) ([]domain.DeviceAuthWorkspace, error) {
	return f.workspaces, nil
}
func (f *fakeDeviceAuthRepo) CleanupExpired(_ context.Context, _ time.Time, _ time.Duration) (int64, error) {
	return f.cleanupCount, nil
}

type fakeDeviceTokenIssuer struct {
	issuedID uuid.UUID
	raw      string
	revoked  []uuid.UUID
}

func (f *fakeDeviceTokenIssuer) Issue(_ context.Context, in IssueUserAPITokenInput) (*IssuedUserAPIToken, error) {
	id := f.issuedID
	if id == uuid.Nil {
		id = uuid.New()
	}
	raw := f.raw
	if raw == "" {
		raw = "mpat_deadbeef_" + strings.Repeat("A", 43)
	}
	return &IssuedUserAPIToken{
		Token: domain.UserAPIToken{
			ID:          id,
			UserID:      in.UserID,
			WorkspaceID: in.WorkspaceID,
			TokenPrefix: "mpat_deadbeef",
			Label:       in.Label,
			Scopes:      in.Scopes,
		},
		Raw: raw,
	}, nil
}

func (f *fakeDeviceTokenIssuer) Revoke(_ context.Context, _, tokenID uuid.UUID) error {
	f.revoked = append(f.revoked, tokenID)
	return nil
}

type fakeDeviceUserLookup struct {
	user *domain.User
}

func (f *fakeDeviceUserLookup) GetByID(_ context.Context, _ uuid.UUID) (*domain.User, error) {
	return f.user, nil
}

func newTestDeviceAuthCipher(t *testing.T) *DeviceAuthCipher {
	t.Helper()
	k, err := DeriveDeviceAuthKey("", "unit-test-secret")
	require.NoError(t, err)
	c, err := NewDeviceAuthCipher(k)
	require.NoError(t, err)
	return c
}

func TestDeviceAuthService_StartValidationAndFormat(t *testing.T) {
	repo := &fakeDeviceAuthRepo{}
	c := newTestDeviceAuthCipher(t)
	svc := NewDeviceAuthService(repo, &fakeDeviceTokenIssuer{}, &fakeDeviceUserLookup{}, nil, c, "https://mesh.example.invalid/")

	// Validation errors.
	_, err := svc.Start(context.Background(), StartDeviceAuthInput{ClientName: "   "})
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Code)

	_, err = svc.Start(context.Background(), StartDeviceAuthInput{ClientName: strings.Repeat("x", 101)})
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Code)

	_, err = svc.Start(context.Background(), StartDeviceAuthInput{ClientName: "BB", DeviceLabel: strings.Repeat("y", 101)})
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Code)

	_, err = svc.Start(context.Background(), StartDeviceAuthInput{ClientName: "BB", Scopes: []string{"read", "superuser"}})
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Code)

	// Happy path with defaults.
	res, err := svc.Start(context.Background(), StartDeviceAuthInput{ClientName: "BB Plugin", DeviceLabel: "MacBook Pro"})
	require.NoError(t, err)
	assert.Len(t, res.DeviceCode, 43) // base64url(32 bytes)
	assert.Regexp(t, `^[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}$`, res.UserCode)
	assert.Equal(t, "https://mesh.example.invalid/connect", res.VerificationURI)
	assert.Equal(t, "https://mesh.example.invalid/connect?code="+res.UserCode, res.VerificationURIComplete)
	assert.Equal(t, 600, res.ExpiresIn)
	assert.Equal(t, 5, res.Interval)

	require.NotNil(t, repo.created)
	assert.Equal(t, c.Digest(res.DeviceCode), repo.created.DeviceCodeSHA256)
	assert.NotEqual(t, res.DeviceCode, repo.created.DeviceCodeSHA256)
	assert.Equal(t, []string{"read", "write", "human_gate:answer"}, []string(repo.created.RequestedScopes))
}

func TestDeviceAuthService_ApproveRevokesOrphanPATOnRaceOrDBError(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	t.Run("atomic update returns false (lost race)", func(t *testing.T) {
		tokenID := uuid.New()
		repo := &fakeDeviceAuthRepo{
			byUserCode: map[string]*domain.DeviceAuthCode{
				"ABCD-EFGH": {
					ID:              uuid.New(),
					UserCode:        "ABCD-EFGH",
					ClientName:      "BB Plugin",
					RequestedScopes: []string{"read"},
					Status:          domain.DeviceAuthStatusPending,
					ExpiresAt:       now.Add(5 * time.Minute),
				},
			},
			workspaces: []domain.DeviceAuthWorkspace{{ID: wsID, Name: "WS", Slug: "ws", Role: domain.RoleMember}},
			approveOK:  false,
		}
		issuer := &fakeDeviceTokenIssuer{issuedID: tokenID}
		svc := NewDeviceAuthService(repo, issuer, &fakeDeviceUserLookup{user: &domain.User{ID: userID, Email: "u@example.com", IsActive: true}}, nil, newTestDeviceAuthCipher(t), "https://mesh.example.invalid")
		svc.SetClock(func() time.Time { return now })

		_, err := svc.Approve(context.Background(), ApproveDeviceAuthInput{
			UserID:      userID,
			UserCode:    "abcd efgh",
			WorkspaceID: wsID,
			Scopes:      []string{"read"},
		})
		assert.ErrorIs(t, err, ErrDeviceCodeExpired)
		assert.Equal(t, []uuid.UUID{tokenID}, issuer.revoked, "orphan PAT must be revoked when Approve loses race")
	})

	t.Run("atomic update returns DB error", func(t *testing.T) {
		tokenID := uuid.New()
		repo := &fakeDeviceAuthRepo{
			byUserCode: map[string]*domain.DeviceAuthCode{
				"ABCD-EFGH": {
					ID:              uuid.New(),
					UserCode:        "ABCD-EFGH",
					ClientName:      "BB Plugin",
					RequestedScopes: []string{"read"},
					Status:          domain.DeviceAuthStatusPending,
					ExpiresAt:       now.Add(5 * time.Minute),
				},
			},
			workspaces: []domain.DeviceAuthWorkspace{{ID: wsID, Name: "WS", Slug: "ws", Role: domain.RoleOwner}},
			approveErr: errors.New("db write error"),
		}
		issuer := &fakeDeviceTokenIssuer{issuedID: tokenID}
		svc := NewDeviceAuthService(repo, issuer, &fakeDeviceUserLookup{user: &domain.User{ID: userID, Email: "u@example.com", IsActive: true}}, nil, newTestDeviceAuthCipher(t), "https://mesh.example.invalid")
		svc.SetClock(func() time.Time { return now })

		_, err := svc.Approve(context.Background(), ApproveDeviceAuthInput{
			UserID:      userID,
			UserCode:    "ABCD-EFGH",
			WorkspaceID: wsID,
			Scopes:      []string{"read"},
		})
		require.Error(t, err)
		assert.Equal(t, []uuid.UUID{tokenID}, issuer.revoked, "orphan PAT must be revoked on DB failure")
	})
}

func TestDeviceAuthService_ApproveViewerRoleClamping(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	repo := &fakeDeviceAuthRepo{
		byUserCode: map[string]*domain.DeviceAuthCode{
			"ABCD-EFGH": {
				ID:              uuid.New(),
				UserCode:        "ABCD-EFGH",
				ClientName:      "BB Plugin",
				RequestedScopes: []string{"read", "write", "human_gate:answer"},
				Status:          domain.DeviceAuthStatusPending,
				ExpiresAt:       now.Add(5 * time.Minute),
			},
		},
		workspaces: []domain.DeviceAuthWorkspace{{ID: wsID, Name: "WS", Slug: "ws", Role: domain.RoleViewer}},
		approveOK:  true,
	}
	svc := NewDeviceAuthService(repo, &fakeDeviceTokenIssuer{}, &fakeDeviceUserLookup{user: &domain.User{ID: userID, Email: "v@example.com", IsActive: true}}, nil, newTestDeviceAuthCipher(t), "https://mesh.example.invalid")
	svc.SetClock(func() time.Time { return now })

	// Viewer cannot grant write or human_gate:answer.
	for _, scopes := range [][]string{{"read", "write"}, {"human_gate:answer"}} {
		_, err := svc.Approve(context.Background(), ApproveDeviceAuthInput{
			UserID:      userID,
			UserCode:    "ABCD-EFGH",
			WorkspaceID: wsID,
			Scopes:      scopes,
		})
		var apiErr *apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 403, apiErr.Code)
	}

	// Viewer CAN grant read-only.
	res, err := svc.Approve(context.Background(), ApproveDeviceAuthInput{
		UserID:      userID,
		UserCode:    "ABCD-EFGH",
		WorkspaceID: wsID,
		Scopes:      []string{"read"},
	})
	require.NoError(t, err)
	assert.Equal(t, "approved", res.Status)
}

func TestDeviceAuthService_ApproveRejectsScopesOutsideRequestedSet(t *testing.T) {
	wsID := uuid.New()
	userID := uuid.New()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	repo := &fakeDeviceAuthRepo{
		byUserCode: map[string]*domain.DeviceAuthCode{
			"ABCD-EFGH": {
				ID:              uuid.New(),
				UserCode:        "ABCD-EFGH",
				ClientName:      "ReadOnly CLI",
				RequestedScopes: []string{"read"},
				Status:          domain.DeviceAuthStatusPending,
				ExpiresAt:       now.Add(5 * time.Minute),
			},
		},
		workspaces: []domain.DeviceAuthWorkspace{{ID: wsID, Name: "WS", Slug: "ws", Role: domain.RoleOwner}},
		approveOK:  true,
	}
	svc := NewDeviceAuthService(repo, &fakeDeviceTokenIssuer{}, &fakeDeviceUserLookup{user: &domain.User{ID: userID, Email: "o@example.com", IsActive: true}}, nil, newTestDeviceAuthCipher(t), "https://mesh.example.invalid")
	svc.SetClock(func() time.Time { return now })

	// Trying to approve write or human_gate:answer when only read was requested -> 400.
	for _, scopes := range [][]string{{"read", "write"}, {"human_gate:answer"}} {
		_, err := svc.Approve(context.Background(), ApproveDeviceAuthInput{
			UserID:      userID,
			UserCode:    "ABCD-EFGH",
			WorkspaceID: wsID,
			Scopes:      scopes,
		})
		var apiErr *apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 400, apiErr.Code)
	}

	// Approving the requested subset succeeds.
	res, err := svc.Approve(context.Background(), ApproveDeviceAuthInput{
		UserID:      userID,
		UserCode:    "ABCD-EFGH",
		WorkspaceID: wsID,
		Scopes:      []string{"read"},
	})
	require.NoError(t, err)
	assert.Equal(t, "approved", res.Status)
}

func TestDeviceAuthService_EdgeBranchesAndValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	wsID := uuid.New()
	userID := uuid.New()

	// Cipher validation & nil guards.
	_, err := NewDeviceAuthCipher([]byte("too-short"))
	require.Error(t, err)
	var nilCipher *DeviceAuthCipher
	_, err = nilCipher.Seal(uuid.New(), "x")
	require.Error(t, err)
	_, err = nilCipher.Open(uuid.New(), "enc:v1:AAAA")
	require.Error(t, err)

	c := newTestDeviceAuthCipher(t)
	_, err = c.Open(uuid.New(), "enc:v1:%%%not-base64%%%")
	require.Error(t, err)
	_, err = c.Open(uuid.New(), "enc:v1:AA==") // shorter than GCM nonce
	require.Error(t, err)

	// Start retries user_code collision and succeeds on 2nd attempt; fails on exhausted retries.
	repo := &fakeDeviceAuthRepo{
		createErrs: []error{errors.New("device auth user_code collision")},
	}
	svc := NewDeviceAuthService(repo, &fakeDeviceTokenIssuer{}, &fakeDeviceUserLookup{user: &domain.User{ID: userID, Email: "u@example.com", IsActive: true}}, nil, c, "https://mesh.example.invalid")
	svc.SetClock(func() time.Time { return now })

	res, err := svc.Start(ctx, StartDeviceAuthInput{ClientName: "BB", Scopes: []string{"read", "read"}})
	require.NoError(t, err)
	assert.NotEmpty(t, res.UserCode)

	repo.createErrs = []error{
		errors.New("user_code collision"),
		errors.New("user_code collision"),
		errors.New("user_code collision"),
	}
	_, err = svc.Start(ctx, StartDeviceAuthInput{ClientName: "BB"})
	require.Error(t, err)

	// Nil cipher fails closed on Start and Poll.
	noCipherSvc := NewDeviceAuthService(repo, &fakeDeviceTokenIssuer{}, &fakeDeviceUserLookup{}, nil, nil, "https://mesh.example.invalid")
	_, err = noCipherSvc.Start(ctx, StartDeviceAuthInput{ClientName: "BB"})
	require.Error(t, err)
	_, err = noCipherSvc.Poll(ctx, "some-code")
	require.Error(t, err)

	// Info edge cases: nil user, empty code, malformed code, unknown code, expired code.
	_, err = svc.Info(ctx, uuid.Nil, "ABCD-EFGH")
	require.Error(t, err)
	_, err = svc.Info(ctx, userID, "   ")
	require.Error(t, err)
	_, err = svc.Info(ctx, userID, "!!!")
	assert.ErrorIs(t, err, ErrDeviceCodeNotFound)
	_, err = svc.Info(ctx, userID, "ZZZZ-ZZZZ")
	assert.ErrorIs(t, err, ErrDeviceCodeNotFound)

	// Deny edge cases: nil user, empty code, malformed code, unknown code, race (denyOK=false).
	require.Error(t, svc.Deny(ctx, uuid.Nil, "ABCD-EFGH"))
	require.Error(t, svc.Deny(ctx, userID, "   "))
	assert.ErrorIs(t, svc.Deny(ctx, userID, "!!!"), ErrDeviceCodeNotFound)
	assert.ErrorIs(t, svc.Deny(ctx, userID, "ZZZZ-ZZZZ"), ErrDeviceCodeNotFound)

	repo.byUserCode = map[string]*domain.DeviceAuthCode{
		"ABCD-EFGH": {
			ID:              uuid.New(),
			UserCode:        "ABCD-EFGH",
			ClientName:      strings.Repeat("C", 90),
			DeviceLabel:     strings.Repeat("D", 90),
			RequestedScopes: []string{"read"},
			Status:          domain.DeviceAuthStatusPending,
			ExpiresAt:       now.Add(5 * time.Minute),
		},
	}
	repo.denyOK = false
	assert.ErrorIs(t, svc.Deny(ctx, userID, "ABCD-EFGH"), ErrDeviceCodeExpired)

	// Approve edge cases: nil user, empty code, nil workspace, long label, malformed code, unknown code, inactive user, nil scopes defaulting + label truncation.
	_, err = svc.Approve(ctx, ApproveDeviceAuthInput{UserID: uuid.Nil, UserCode: "ABCD-EFGH", WorkspaceID: wsID})
	require.Error(t, err)
	_, err = svc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "  ", WorkspaceID: wsID})
	require.Error(t, err)
	_, err = svc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "ABCD-EFGH", WorkspaceID: uuid.Nil})
	require.Error(t, err)
	_, err = svc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "ABCD-EFGH", WorkspaceID: wsID, Label: strings.Repeat("L", 129)})
	require.Error(t, err)
	_, err = svc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "!!!", WorkspaceID: wsID})
	assert.ErrorIs(t, err, ErrDeviceCodeNotFound)
	_, err = svc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "ZZZZ-ZZZZ", WorkspaceID: wsID})
	assert.ErrorIs(t, err, ErrDeviceCodeNotFound)

	repo.workspaces = []domain.DeviceAuthWorkspace{{ID: wsID, Name: "WS", Slug: "ws", Role: domain.RoleOwner}}
	repo.approveOK = true
	inactiveSvc := NewDeviceAuthService(repo, &fakeDeviceTokenIssuer{}, &fakeDeviceUserLookup{user: &domain.User{ID: userID, IsActive: false}}, nil, c, "https://mesh.example.invalid")
	inactiveSvc.SetClock(func() time.Time { return now })
	_, err = inactiveSvc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "ABCD-EFGH", WorkspaceID: wsID})
	require.Error(t, err)

	// Nil scopes defaults to RequestedScopes and long ClientName+DeviceLabel truncates to 128 runes.
	appRes, err := svc.Approve(ctx, ApproveDeviceAuthInput{UserID: userID, UserCode: "ABCD-EFGH", WorkspaceID: wsID})
	require.NoError(t, err)
	assert.Equal(t, "approved", appRes.Status)

	// Poll edge cases: empty device_code, decryption error on corrupted ciphertext.
	_, err = svc.Poll(ctx, "   ")
	require.Error(t, err)
	repo.pollOutcome = &domain.DeviceAuthPollOutcome{
		State:          "approved",
		ID:             uuid.New(),
		EncryptedToken: "enc:v1:corrupted",
		WorkspaceID:    wsID,
	}
	_, err = svc.Poll(ctx, "some-device-code")
	require.Error(t, err)

	// CleanupExpired delegates cleanly.
	repo.cleanupCount = 3
	n, err := svc.CleanupExpired(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)

	// UserAPITokenService.RevokeSelf rejects nil token.
	tokSvc := NewUserAPITokenService(nil, nil, nil)
	require.Error(t, tokSvc.RevokeSelf(ctx, nil))
}
