package domain

import (
	"time"

	"github.com/google/uuid"
)

// ResultObserverGrant permits only an exact named-result wait on one receiver.
// Project pins are internal authority checks, never part of the consumer receipt.
type ResultObserverGrant struct {
	ID          uuid.UUID `json:"id" db:"id"`
	WorkspaceID uuid.UUID `json:"-" db:"workspace_id"`
	NamedResultBinding
	ReceiverTaskID    uuid.UUID  `json:"receiver_task_id" db:"receiver_task_id"`
	ConsumerAgentID   uuid.UUID  `json:"consumer_agent_id" db:"consumer_agent_id"`
	SourceProjectID   uuid.UUID  `json:"-" db:"source_project_id"`
	ReceiverProjectID uuid.UUID  `json:"-" db:"receiver_project_id"`
	CreatedAt         time.Time  `json:"created_at" db:"created_at"`
	RevokedAt         *time.Time `json:"revoked_at,omitempty" db:"revoked_at"`
}

func (g ResultObserverGrant) Validate() error {
	if g.ReceiverTaskID == uuid.Nil || g.ConsumerAgentID == uuid.Nil {
		return NewOutcomeError(CodeInvalidTarget, "receiver_task_id and consumer_agent_id are required")
	}
	w := TaskWait{TaskID: g.ReceiverTaskID, Kind: TaskWaitResult,
		TargetTaskID: &g.TargetTaskID, ResultName: &g.ResultName, ResultHeadSHA: &g.ResultHeadSHA,
		ResultPreviewRef: &g.ResultPreviewRef, ResultPublisherID: &g.ResultPublisherID}
	return w.Validate(time.Now())
}
