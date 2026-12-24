package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// userAPITokenDigestLabel keys the HMAC of a personal API token. Distinct from
// agentKeyDigestLabel so a digest of one kind of credential can never be
// matched against the other kind's table. Not a secret, for the same reasons
// as agentKeyDigestLabel (see agent_key_digest.go).
var userAPITokenDigestLabel = []byte("evc-mesh/user-api-token/v1")

// userAPITokenSecretBytes is the random part of a token: 256 bits.
const userAPITokenSecretBytes = 32

// userAPITokenLastUsedInterval throttles last_used_at writes.
const userAPITokenLastUsedInterval = time.Minute

// userAPITokenEncodedSecretLen is len(base64.RawURLEncoding of 32 bytes).
var userAPITokenEncodedSecretLen = base64.RawURLEncoding.EncodedLen(userAPITokenSecretBytes)

// UserAPITokenDigest returns the hex HMAC-SHA256 of a raw token.
func UserAPITokenDigest(raw string) string {
	mac := hmac.New(sha256.New, userAPITokenDigestLabel)
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}

// ErrUserAPITokenInvalid is returned by Authenticate for every refusal
// (malformed, unknown, revoked, expired, inactive user, lost membership). The
// reasons are deliberately not told apart to the caller.
var ErrUserAPITokenInvalid = errors.New("invalid personal API token")

// UserAPITokenRepository is the storage the service needs.
type UserAPITokenRepository interface {
	Create(ctx context.Context, t *domain.UserAPIToken) error
	GetByDigest(ctx context.Context, digest string) (*domain.UserAPIToken, error)
	GetForUser(ctx context.Context, userID, tokenID uuid.UUID) (*domain.UserAPIToken, error)
	ListByUser(ctx context.Context, userID uuid.UUID) ([]domain.UserAPIToken, error)
	Revoke(ctx context.Context, userID, tokenID uuid.UUID) (bool, error)
	TouchLastUsed(ctx context.Context, tokenID uuid.UUID, at time.Time, interval time.Duration) error
}

// UserAPITokenUserLookup reads the token's owner.
type UserAPITokenUserLookup interface {
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
}

// WorkspaceMemberCheck reports whether userID may act inside wsID (membership
// row or the owner fallback, in a live workspace). A lookup failure is an
// error, never "not a member".
type WorkspaceMemberCheck func(ctx context.Context, wsID, userID uuid.UUID) (bool, error)

// IssueUserAPITokenInput is the request to mint a token.
type IssueUserAPITokenInput struct {
	UserID        uuid.UUID
	WorkspaceID   uuid.UUID
	Label         string
	Scopes        []string
	ExpiresInDays int // 0 = default
}

// IssuedUserAPIToken is a freshly minted token: Raw is shown exactly once.
type IssuedUserAPIToken struct {
	Token domain.UserAPIToken
	Raw   string
}

// UserAPITokenService mints, lists, revokes and authenticates mpat_ tokens.
type UserAPITokenService struct {
	repo         UserAPITokenRepository
	users        UserAPITokenUserLookup
	isMember     WorkspaceMemberCheck
	activityRepo repository.ActivityLogRepository
	now          func() time.Time
}

// NewUserAPITokenService builds the service.
func NewUserAPITokenService(repo UserAPITokenRepository, users UserAPITokenUserLookup, isMember WorkspaceMemberCheck) *UserAPITokenService {
	return &UserAPITokenService{repo: repo, users: users, isMember: isMember, now: time.Now}
}

// WithActivityLog attaches an audit log repository for recording token lifecycle events.
func (s *UserAPITokenService) WithActivityLog(r repository.ActivityLogRepository) *UserAPITokenService {
	s.activityRepo = r
	return s
}

// normalizeScopes validates and de-duplicates the scope list (sorted).
func normalizeScopes(in []string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if !domain.ValidUserTokenScope(s) {
			return nil, apierror.ValidationError(map[string]string{"scopes": "unknown scope: " + s})
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, apierror.ValidationError(map[string]string{"scopes": "at least one scope is required (read, write, human_gate:answer)"})
	}
	sort.Strings(out)
	return out, nil
}

// Issue mints a token for in.UserID pinned to in.WorkspaceID.
func (s *UserAPITokenService) Issue(ctx context.Context, in IssueUserAPITokenInput) (*IssuedUserAPIToken, error) {
	if in.UserID == uuid.Nil {
		return nil, apierror.Unauthorized("user authentication required")
	}
	if in.WorkspaceID == uuid.Nil {
		return nil, apierror.ValidationError(map[string]string{"workspace_id": "workspace_id is required"})
	}
	scopes, err := normalizeScopes(in.Scopes)
	if err != nil {
		return nil, err
	}
	days := in.ExpiresInDays
	if days == 0 {
		days = domain.UserAPITokenDefaultDays
	}
	if days < 1 || days > domain.UserAPITokenMaxDays {
		return nil, apierror.ValidationError(map[string]string{"expires_in_days": "must be between 1 and 365"})
	}
	label := strings.TrimSpace(in.Label)
	if len(label) > 128 {
		return nil, apierror.ValidationError(map[string]string{"label": "at most 128 characters"})
	}
	if s.isMember == nil {
		return nil, apierror.Forbidden("workspace access denied")
	}
	member, err := s.isMember(ctx, in.WorkspaceID, in.UserID)
	if err != nil {
		return nil, fmt.Errorf("workspace membership: %w", err)
	}
	if !member {
		return nil, apierror.Forbidden("workspace access denied")
	}

	hint := make([]byte, 4)
	secret := make([]byte, userAPITokenSecretBytes)
	if _, err := rand.Read(hint); err != nil {
		return nil, apierror.InternalError("token generation failed")
	}
	if _, err := rand.Read(secret); err != nil {
		return nil, apierror.InternalError("token generation failed")
	}
	prefix := domain.UserAPITokenPrefix + hex.EncodeToString(hint)
	raw := prefix + "_" + base64.RawURLEncoding.EncodeToString(secret)

	now := s.now().UTC()
	tok := domain.UserAPIToken{
		ID:          uuid.New(),
		UserID:      in.UserID,
		WorkspaceID: in.WorkspaceID,
		TokenPrefix: prefix,
		TokenSHA256: UserAPITokenDigest(raw),
		Label:       label,
		Scopes:      scopes,
		ExpiresAt:   now.Add(time.Duration(days) * 24 * time.Hour),
		CreatedAt:   now,
	}
	if err := s.repo.Create(ctx, &tok); err != nil {
		return nil, err
	}
	return &IssuedUserAPIToken{Token: tok, Raw: raw}, nil
}

// List returns the user's tokens (metadata only).
func (s *UserAPITokenService) List(ctx context.Context, userID uuid.UUID) ([]domain.UserAPIToken, error) {
	return s.repo.ListByUser(ctx, userID)
}

// Revoke revokes the user's token. 404 when it is not the user's live token.
func (s *UserAPITokenService) Revoke(ctx context.Context, userID, tokenID uuid.UUID) error {
	ok, err := s.repo.Revoke(ctx, userID, tokenID)
	if err != nil {
		return err
	}
	if !ok {
		return apierror.NotFound("token")
	}
	return nil
}

// RevokeSelf revokes the personal API token that authenticated the request and
// records an audit entry in its workspace.
func (s *UserAPITokenService) RevokeSelf(ctx context.Context, tok *domain.UserAPIToken) error {
	if tok == nil || tok.ID == uuid.Nil || tok.UserID == uuid.Nil {
		return apierror.Forbidden("personal API token required")
	}
	if err := s.Revoke(ctx, tok.UserID, tok.ID); err != nil {
		return err
	}
	if s.activityRepo != nil && tok.WorkspaceID != uuid.Nil {
		changes, err := json.Marshal(map[string]any{
			"token_id":     tok.ID,
			"token_prefix": tok.TokenPrefix,
			"label":        tok.Label,
		})
		if err == nil {
			if logErr := s.activityRepo.Create(ctx, &domain.ActivityLog{
				ID:          uuid.New(),
				WorkspaceID: tok.WorkspaceID,
				EntityType:  "user_api_token",
				EntityID:    tok.ID,
				Action:      "user_api_token_self_revoked",
				ActorID:     tok.UserID,
				ActorType:   domain.ActorTypeUser,
				Changes:     changes,
				CreatedAt:   s.now().UTC(),
			}); logErr != nil {
				slog.Warn("user api token: audit log for self-revoke failed", "token_id", tok.ID, "error", logErr)
			}
		}
	}
	return nil
}

// wellFormedUserAPIToken checks "mpat_<8 hex>_<43 base64url>" by fixed
// offsets: base64url itself may contain '_', so the token is not split on it.
func wellFormedUserAPIToken(raw string) bool {
	p := len(domain.UserAPITokenPrefix)
	if len(raw) != p+8+1+userAPITokenEncodedSecretLen || !strings.HasPrefix(raw, domain.UserAPITokenPrefix) {
		return false
	}
	if _, err := hex.DecodeString(raw[p : p+8]); err != nil {
		return false
	}
	if raw[p+8] != '_' {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(raw[p+9:])
	return err == nil
}

// Authenticate resolves a raw token to its live record and its owner. Every
// check runs on every request (no cache), so a revocation, an expiry, a
// deactivated user or a removed membership takes effect on the next call.
// A storage failure is returned as-is (not ErrUserAPITokenInvalid) so the
// caller can answer 503 instead of silently treating it as a bad token.
func (s *UserAPITokenService) Authenticate(ctx context.Context, raw string) (*domain.UserAPIToken, *domain.User, error) {
	if !wellFormedUserAPIToken(raw) {
		return nil, nil, ErrUserAPITokenInvalid
	}
	tok, err := s.repo.GetByDigest(ctx, UserAPITokenDigest(raw))
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	if tok == nil || tok.RevokedAt != nil || !now.Before(tok.ExpiresAt) || raw[:len(tok.TokenPrefix)] != tok.TokenPrefix {
		return nil, nil, ErrUserAPITokenInvalid
	}
	user, err := s.users.GetByID(ctx, tok.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("token owner lookup: %w", err)
	}
	if user == nil || !user.IsActive {
		return nil, nil, ErrUserAPITokenInvalid
	}
	if s.isMember == nil {
		return nil, nil, ErrUserAPITokenInvalid
	}
	member, err := s.isMember(ctx, tok.WorkspaceID, tok.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("token workspace membership: %w", err)
	}
	if !member {
		return nil, nil, ErrUserAPITokenInvalid
	}
	if err := s.repo.TouchLastUsed(ctx, tok.ID, now.UTC(), userAPITokenLastUsedInterval); err != nil {
		slog.Warn("user api token: last_used_at update failed", "token_id", tok.ID, "error", err)
	}
	return tok, user, nil
}
