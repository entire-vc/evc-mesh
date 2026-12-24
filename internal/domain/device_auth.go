package domain

import (
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// DeviceAuthStatus represents the lifecycle state of a Device Authorization
// Flow code (RFC 8628).
type DeviceAuthStatus string

const (
	DeviceAuthStatusPending  DeviceAuthStatus = "pending"
	DeviceAuthStatusApproved DeviceAuthStatus = "approved"
	DeviceAuthStatusDenied   DeviceAuthStatus = "denied"
	DeviceAuthStatusConsumed DeviceAuthStatus = "consumed"
)

// DeviceAuthCode holds a single RFC 8628 device authorization session.
// Neither the raw device_code nor the plaintext PAT is ever persisted:
// DeviceCodeSHA256 is a keyed HMAC-SHA256 digest and EncryptedToken holds an
// AES-256-GCM ciphertext (enc:v1:...) cleared atomically on first poll.
type DeviceAuthCode struct {
	ID               uuid.UUID        `json:"id" db:"id"`
	DeviceCodeSHA256 string           `json:"-" db:"device_code_sha256"`
	UserCode         string           `json:"user_code" db:"user_code"`
	ClientName       string           `json:"client_name" db:"client_name"`
	DeviceLabel      string           `json:"device_label" db:"device_label"`
	RequestedScopes  pq.StringArray   `json:"requested_scopes" db:"requested_scopes"`
	Status           DeviceAuthStatus `json:"status" db:"status"`
	IntervalSeconds  int              `json:"interval_seconds" db:"interval_seconds"`
	LastPolledAt     *time.Time       `json:"last_polled_at,omitempty" db:"last_polled_at"`
	UserID           *uuid.UUID       `json:"user_id,omitempty" db:"user_id"`
	WorkspaceID      *uuid.UUID       `json:"workspace_id,omitempty" db:"workspace_id"`
	WorkspaceName    string           `json:"workspace_name,omitempty" db:"workspace_name"`
	UserEmail        string           `json:"user_email,omitempty" db:"user_email"`
	ApprovedScopes   pq.StringArray   `json:"approved_scopes,omitempty" db:"approved_scopes"`
	TokenID          *uuid.UUID       `json:"token_id,omitempty" db:"token_id"`
	EncryptedToken   *string          `json:"-" db:"encrypted_token"`
	ExpiresAt        time.Time        `json:"expires_at" db:"expires_at"`
	ApprovedAt       *time.Time       `json:"approved_at,omitempty" db:"approved_at"`
	ConsumedAt       *time.Time       `json:"consumed_at,omitempty" db:"consumed_at"`
	CreatedAt        time.Time        `json:"created_at" db:"created_at"`
}

// DeviceAuthWorkspace is a workspace summary with the caller's effective role,
// returned by GET /api/v1/auth/device/info for the /connect approval screen.
type DeviceAuthWorkspace struct {
	ID   uuid.UUID `json:"id" db:"id"`
	Name string    `json:"name" db:"name"`
	Slug string    `json:"slug" db:"slug"`
	Role string    `json:"role" db:"role"`
}

// DeviceAuthPollOutcome is the atomic storage result of Poll for a device_code.
type DeviceAuthPollOutcome struct {
	State          string // "expired_token", "access_denied", "authorization_pending", "slow_down", "approved"
	ID             uuid.UUID
	NextInterval   int
	EncryptedToken string
	WorkspaceID    uuid.UUID
	WorkspaceName  string
	UserEmail      string
	ApprovedScopes []string
}
