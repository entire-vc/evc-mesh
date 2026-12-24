package domain

import (
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// UserAPITokenPrefix starts every scoped personal API token (mpat_). A token
// is "mpat_<8 hex>_<43 base64url>": the 8-hex part is a public lookup hint
// shown in listings, the rest is 32 bytes from crypto/rand.
const UserAPITokenPrefix = "mpat_"

// Scopes a personal API token can carry (v1, least privilege).
const (
	// UserTokenScopeRead allows GET/HEAD requests inside the token's workspace.
	UserTokenScopeRead = "read"
	// UserTokenScopeWrite allows mutating requests inside the token's workspace.
	UserTokenScopeWrite = "write"
	// UserTokenScopeHumanGateAnswer allows answering (releasing) a human gate:
	// DELETE /tasks/:id/human-gate, POST /tasks/:id/human-gate-decisions,
	// PATCH {human_gate:false}, and the auto-release on a comment.
	UserTokenScopeHumanGateAnswer = "human_gate:answer"
)

// Token lifetime bounds, in days.
const (
	UserAPITokenDefaultDays = 90
	UserAPITokenMaxDays     = 365
)

// ValidUserTokenScope reports whether s is a known v1 scope.
func ValidUserTokenScope(s string) bool {
	switch s {
	case UserTokenScopeRead, UserTokenScopeWrite, UserTokenScopeHumanGateAnswer:
		return true
	}
	return false
}

// UserAPIToken is a scoped personal API token of a user. The secret is never
// stored: only TokenSHA256 (keyed digest) and the public TokenPrefix.
type UserAPIToken struct {
	ID            uuid.UUID      `json:"id" db:"id"`
	UserID        uuid.UUID      `json:"user_id" db:"user_id"`
	WorkspaceID   uuid.UUID      `json:"workspace_id" db:"workspace_id"`
	WorkspaceName string         `json:"workspace_name,omitempty" db:"workspace_name"`
	TokenPrefix   string         `json:"token_prefix" db:"token_prefix"`
	TokenSHA256   string         `json:"-" db:"token_sha256"`
	Label         string         `json:"label" db:"label"`
	Scopes        pq.StringArray `json:"scopes" db:"scopes"`
	ExpiresAt     time.Time      `json:"expires_at" db:"expires_at"`
	LastUsedAt    *time.Time     `json:"last_used_at,omitempty" db:"last_used_at"`
	RevokedAt     *time.Time     `json:"revoked_at,omitempty" db:"revoked_at"`
	CreatedAt     time.Time      `json:"created_at" db:"created_at"`
}

// HasScope reports whether the token carries scope s.
func (t *UserAPIToken) HasScope(s string) bool {
	for _, have := range t.Scopes {
		if have == s {
			return true
		}
	}
	return false
}
