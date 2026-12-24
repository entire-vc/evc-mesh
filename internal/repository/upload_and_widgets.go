package repository

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// Upload session kinds: what a confirmed upload becomes.
const (
	UploadKindDocumentAttachment = "document_attachment"
	UploadKindArtifact           = "artifact"
)

// UploadSession is one upload_sessions row: a declared two-step upload.
type UploadSession struct {
	ID              uuid.UUID  `db:"id"`
	WorkspaceID     uuid.UUID  `db:"workspace_id"`
	Kind            string     `db:"kind"`
	TargetID        uuid.UUID  `db:"target_id"`
	Name            string     `db:"name"`
	MimeType        string     `db:"mime_type"`
	ArtifactType    *string    `db:"artifact_type"`
	SizeBytes       int64      `db:"size_bytes"`
	SHA256          string     `db:"sha256"`
	StagingKey      string     `db:"staging_key"`
	CreatedBy       uuid.UUID  `db:"created_by"`
	CreatedByType   string     `db:"created_by_type"`
	CreatedAt       time.Time  `db:"created_at"`
	ExpiresAt       time.Time  `db:"expires_at"`
	ConfirmedAt     *time.Time `db:"confirmed_at"`
	ResultID        *uuid.UUID `db:"result_id"`
	ClaimedUntil    *time.Time `db:"claimed_until"`
	PendingResultID *uuid.UUID `db:"pending_result_id"`
}

// UploadSessionRepository stores two-step upload sessions.
type UploadSessionRepository interface {
	Create(ctx context.Context, s *UploadSession) error
	GetOwned(ctx context.Context, id, createdBy uuid.UUID, createdByType string) (*UploadSession, error)
	Claim(ctx context.Context, id uuid.UUID, lease time.Duration, candidate uuid.UUID) (resultID uuid.UUID, ok bool, err error)
	Release(ctx context.Context, id uuid.UUID) error
	MarkConfirmed(ctx context.Context, id, resultID uuid.UUID) error
}

// ArtifactTaskBytesReader reads the bytes used and reserved for a task's artifacts.
type ArtifactTaskBytesReader interface {
	TaskBytesUsed(ctx context.Context, taskID uuid.UUID) (int64, error)
}

// FailedPipeline is an open GitLab merge request link whose latest pipeline
// failed, with the task it is linked to.
type FailedPipeline struct {
	LinkID            uuid.UUID `json:"link_id" db:"link_id"`
	URL               string    `json:"url" db:"url"`
	Title             string    `json:"title" db:"title"`
	ExternalID        string    `json:"external_id" db:"external_id"`
	PipelineUpdatedAt time.Time `json:"pipeline_updated_at" db:"pipeline_updated_at"`
	TaskID            uuid.UUID `json:"task_id" db:"task_id"`
	TaskTitle         string    `json:"task_title" db:"task_title"`
	ProjectID         uuid.UUID `json:"project_id" db:"project_id"`
	ProjectName       string    `json:"project_name" db:"project_name"`
}

// FailedPipelineReader queries failed MR pipelines for workspace widgets.
type FailedPipelineReader interface {
	FailedMergeRequestPipelines(ctx context.Context, workspaceID, userID uuid.UUID, projectIDs []uuid.UUID, since time.Time, limit int) ([]FailedPipeline, error)
}

// Actor types of a workspace feed event.
const (
	EventActorAgent  = "agent"
	EventActorUser   = "user"
	EventActorSystem = "system"
)

// WorkspaceEventCursor is the keyset position of the last row of a page.
type WorkspaceEventCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

// WorkspaceEventFeedFilter selects events of one workspace.
type WorkspaceEventFeedFilter struct {
	WorkspaceID   uuid.UUID
	AllProjects   bool
	MemberUserID  *uuid.UUID
	MemberAgentID *uuid.UUID

	EventTypes []domain.EventType
	ProjectID  *uuid.UUID
	ActorType  string // agent | user | system; empty = any
	AgentID    *uuid.UUID
	TaskID     *uuid.UUID
	Tags       []string // any of
	From       *time.Time
	To         *time.Time

	Cursor *WorkspaceEventCursor
	Limit  int
}

// WorkspaceFeedEvent is one feed row: the enriched bus message plus the derived actor.
type WorkspaceFeedEvent struct {
	domain.EnrichedEventBusMessage
	ActorType   string     `json:"actor_type"`
	ActorID     *uuid.UUID `json:"actor_id,omitempty"`
	ProjectSlug *string    `json:"project_slug,omitempty"`
}

// ErrEventFeedNoScope is returned when the filter names no project scope.
var ErrEventFeedNoScope = errors.New("event feed: no project scope")

// WorkspaceEventFeedRepository reads the workspace-wide event feed.
type WorkspaceEventFeedRepository interface {
	List(ctx context.Context, f WorkspaceEventFeedFilter) ([]WorkspaceFeedEvent, bool, error)
}
