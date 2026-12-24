package domain

import (
	"time"

	"github.com/google/uuid"
)

// RuntimeOpsPrechangeInput is the task owner's assignment of one independent
// review attempt. The request ID is caller-generated for dispatch retry.
type RuntimeOpsPrechangeInput struct {
	TaskID     uuid.UUID `json:"task_id"`
	ReviewerID uuid.UUID `json:"reviewer_id"`
	ProfileID  string    `json:"profile_id"`
	RequestID  uuid.UUID `json:"request_id"`
}

func (in RuntimeOpsPrechangeInput) Valid() bool {
	return in.TaskID != uuid.Nil && in.ReviewerID != uuid.Nil && in.RequestID != uuid.Nil && ValidRuntimeRef(in.ProfileID)
}

// RuntimeOpsPrechangeAssignment authorizes a capacity request but is not a
// reservation or a task checkout. Its generation is allocated by the server.
type RuntimeOpsPrechangeAssignment struct {
	TaskID     uuid.UUID `json:"task_id" db:"task_id"`
	OwnerID    uuid.UUID `json:"owner_id" db:"owner_id"`
	ReviewerID uuid.UUID `json:"reviewer_id" db:"reviewer_id"`
	ProfileID  string    `json:"profile_id" db:"profile_ref"`
	RequestID  uuid.UUID `json:"request_id" db:"request_id"`
	Generation int64     `json:"generation" db:"generation"`
	ExpiresAt  time.Time `json:"expires_at" db:"expires_at"`
}
