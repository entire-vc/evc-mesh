package domain

import (
	"time"

	"github.com/google/uuid"
)

// UserIdentity links an external OIDC identity (issuer, subject) to a Mesh user.
type UserIdentity struct {
	ID           uuid.UUID `json:"id" db:"id"`
	UserID       uuid.UUID `json:"user_id" db:"user_id"`
	Issuer       string    `json:"issuer" db:"issuer"`
	Subject      string    `json:"subject" db:"subject"`
	EmailAtLogin *string   `json:"email_at_login,omitempty" db:"email_at_login"`
	CreatedAt    time.Time `json:"created_at" db:"created_at"`
	LastLoginAt  time.Time `json:"last_login_at" db:"last_login_at"`
}
