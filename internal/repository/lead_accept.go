package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// LeadAcceptObservation is one stored registry observation.
type LeadAcceptObservation struct {
	ObservationID uuid.UUID       `db:"observation_id" json:"observation_id"`
	PrincipalID   uuid.UUID       `db:"principal_id" json:"principal_id"`
	ObservedAt    time.Time       `db:"observed_at" json:"observed_at"`
	ReceivedAt    time.Time       `db:"received_at" json:"received_at"`
	OK            bool            `db:"ok" json:"ok"`
	InSync        bool            `db:"in_sync" json:"in_sync"`
	ErrorStep     *string         `db:"error_step" json:"error_step,omitempty"`
	Body          json.RawMessage `db:"body" json:"-"`
}

// LeadAcceptRefusal is a refusal of an attestation (its error_code).
type LeadAcceptRefusal struct {
	Code    string
	Message string
	Context map[string]any
}

func (e *LeadAcceptRefusal) Error() string { return e.Code + ": " + e.Message }

// LeadAcceptTaskScope is where an evidence task lives.
type LeadAcceptTaskScope struct {
	ProjectID   uuid.UUID `db:"project_id"`
	WorkspaceID uuid.UUID `db:"workspace_id"`
}

// LeadAcceptComment is a comment evidence record.
type LeadAcceptComment struct {
	ID         uuid.UUID `db:"id"`
	TaskID     uuid.UUID `db:"task_id"`
	AuthorID   uuid.UUID `db:"author_id"`
	AuthorType string    `db:"author_type"`
	AuthorName *string   `db:"author_name"`
	Body       string    `db:"body"`
	SystemCode *string   `db:"system_code"`
	IsInternal bool      `db:"is_internal"`
	CreatedAt  time.Time `db:"created_at"`
	UpdatedAt  time.Time `db:"updated_at"`
}

// LeadAcceptArtifact is an artifact evidence record.
type LeadAcceptArtifact struct {
	ID             uuid.UUID `db:"id"`
	TaskID         uuid.UUID `db:"task_id"`
	Name           string    `db:"name"`
	StorageKey     string    `db:"storage_key"`
	SizeBytes      int64     `db:"size_bytes"`
	UploadedBy     uuid.UUID `db:"uploaded_by"`
	UploadedByType string    `db:"uploaded_by_type"`
	UploaderName   *string   `db:"uploader_name"`
	CreatedAt      time.Time `db:"created_at"`
}

// LeadAcceptReceipt is a gate-intake receipt of an approval with the
// description of the card it opened (empty when the card is deleted or gone).
type LeadAcceptReceipt struct {
	PrincipalID   uuid.UUID `db:"principal_id"`
	RequestSHA256 string    `db:"request_sha256"`
	TaskID        uuid.UUID `db:"task_id"`
	Description   string    `db:"description"`
}

// LeadAcceptRepository stores lead-accept principals, observations, and evidence records.
type LeadAcceptRepository interface {
	PrincipalByTokenHash(ctx context.Context, kind, tokenHash string, now time.Time) (*domain.LeadAcceptPrincipal, error)
	AcceptObservation(ctx context.Context, principalID uuid.UUID, a *domain.LeadAcceptAttestation, now func() time.Time) (*LeadAcceptObservation, error)
	CurrentObservation(ctx context.Context) (*LeadAcceptObservation, error)
	TaskScope(ctx context.Context, taskID uuid.UUID) (*LeadAcceptTaskScope, error)
	Comment(ctx context.Context, id uuid.UUID) (*LeadAcceptComment, error)
	Artifact(ctx context.Context, id uuid.UUID) (*LeadAcceptArtifact, error)
	GateIntakeReceipts(ctx context.Context, approvalID uuid.UUID) ([]LeadAcceptReceipt, error)
}
