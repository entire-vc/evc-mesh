package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Membership gates precede row locks, matching the revocation path. Lock both
// cards in UUID order so two opposite observers cannot deadlock on their rows.
// No completion graph lock or dependency write belongs to a result observer.
func lockResultSource(ctx context.Context, tx *sqlx.Tx, cmd *domain.TurnCommand) error {
	var workspaceID uuid.UUID
	err := tx.GetContext(ctx, &workspaceID, `SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=$1`, cmd.TaskID)
	if err != nil {
		return err
	}
	if lockErr := lockObserverMemberships(ctx, tx, workspaceID, cmd.AgentID, *cmd.Wait.ResultPublisherID); lockErr != nil {
		return lockErr
	}
	var ids []uuid.UUID
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM tasks WHERE id IN ($1,$2) ORDER BY id FOR NO KEY UPDATE`, cmd.TaskID, *cmd.Wait.TargetTaskID); err != nil {
		return err
	}
	var lockedWorkspace uuid.UUID
	if err := tx.GetContext(ctx, &lockedWorkspace, `SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id=t.project_id
		WHERE t.id=$1 FOR SHARE OF p`, cmd.TaskID); err != nil {
		return err
	}
	if lockedWorkspace != workspaceID {
		return domain.NewOutcomeError(domain.CodeInvalidTarget, "receiver workspace changed during result registration")
	}
	return nil
}

func validateResultSource(ctx context.Context, tx *sqlx.Tx, workspaceID uuid.UUID, denied bool, w *domain.TaskWait) error {
	invalid := func() error {
		return domain.NewOutcomeError(domain.CodeInvalidTarget, "result source or publisher is not valid in this workspace")
	}
	if denied {
		if err := checkObserverGrant(ctx, tx, w, workspaceID); err != nil {
			var apiErr *apierror.Error
			if errors.As(err, &apiErr) {
				return invalid()
			}
			return err
		}
		return nil
	}
	var member bool
	if err := tx.GetContext(ctx, &member, `SELECT EXISTS (SELECT 1 FROM agents a
		WHERE a.id=$1 AND a.deleted_at IS NULL AND `+workspaceAgentSQL+`)`, w.AgentID, workspaceID); err != nil {
		return err
	}
	if !member {
		return invalid()
	}
	var source struct {
		WorkspaceID  uuid.UUID  `db:"workspace_id"`
		AssigneeID   *uuid.UUID `db:"assignee_id"`
		AssigneeType string     `db:"assignee_type"`
	}
	err := tx.GetContext(ctx, &source, `SELECT p.workspace_id, t.assignee_id, t.assignee_type
		FROM tasks t JOIN projects p ON p.id=t.project_id
		WHERE t.id=$1 AND t.deleted_at IS NULL FOR SHARE OF p`, *w.TargetTaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return invalid()
	}
	if err != nil {
		return err
	}
	if source.WorkspaceID != workspaceID || source.AssigneeID == nil || *source.AssigneeID != *w.ResultPublisherID ||
		(source.AssigneeType != "agent" && source.AssigneeType != "user") {
		return invalid()
	}
	return nil
}
