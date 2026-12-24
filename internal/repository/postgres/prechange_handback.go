package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type prechangeTask struct {
	ProjectID       uuid.UUID  `db:"project_id"`
	Version         int64      `db:"version"`
	AssigneeID      *uuid.UUID `db:"assignee_id"`
	AssigneeIsAgent bool       `db:"assignee_is_agent"`
	OriginalOwner   *uuid.UUID `db:"pre_review_assignee_id"`
	OwnerIsAgent    bool       `db:"owner_is_agent"`
	Blocked         bool       `db:"blocked"`
}

func loadPrechangeTask(ctx context.Context, tx *sqlx.Tx, taskID, workspaceID, reviewerID uuid.UUID, lock bool) (prechangeTask, error) {
	var task prechangeTask
	if lock {
		// Read the evidence in subsequent READ COMMITTED statements. When a
		// comment or VCS writer wins the row lock, we must see its commit.
		var id uuid.UUID
		err := tx.GetContext(ctx, &id, `SELECT id FROM tasks WHERE id=$1 AND deleted_at IS NULL FOR NO KEY UPDATE`, taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return task, apierror.NotFound("Task")
		}
		if err != nil {
			return task, err
		}
	}
	err := tx.GetContext(ctx, &task, `
		SELECT t.project_id, t.version, t.assignee_id, t.pre_review_assignee_id,
		       t.assignee_type='agent' AS assignee_is_agent,
		       COALESCE(t.pre_review_assignee_type='agent',false) AS owner_is_agent,
		       (t.checked_out_by IS NOT NULL OR t.checkout_token IS NOT NULL OR t.checkout_expires IS NOT NULL
		        OR t.checkout_acquired_at IS NOT NULL OR t.assigned_by='human' OR t.human_gate
		        OR t.completion_signal OR t.delegation_level='supervised'
		        OR COALESCE(t.start_after>now(),false)
		        OR s.category NOT IN ('todo','in_progress','review')
		        OR EXISTS (SELECT 1 FROM unnest(t.labels) AS label WHERE lower(label)='hold')) AS blocked
		FROM tasks t JOIN projects p ON p.id=t.project_id
		JOIN task_statuses s ON s.id=t.status_id
		WHERE t.id=$1 AND p.workspace_id=$2 AND p.deleted_at IS NULL AND t.deleted_at IS NULL`,
		taskID, workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return task, apierror.NotFound("Task")
	}
	if err != nil {
		return task, err
	}
	// Match the task route's live workspace/project membership checks, also
	// when the card moved between middleware authorization and our lock.
	var allowed bool
	err = tx.GetContext(ctx, &allowed, `SELECT EXISTS (
		SELECT 1 FROM project_members m JOIN agents a ON a.id=m.agent_id
		WHERE m.project_id=$3 AND a.id=$1 AND a.deleted_at IS NULL
		  AND a.reader_project_id IS NULL AND `+workspaceAgentSQL+`)`, reviewerID, workspaceID, task.ProjectID)
	if err == nil && !allowed {
		err = apierror.Forbidden("agent cannot access the task's project")
	}
	return task, err
}

type prechangeReceiptRow struct {
	domain.PrechangeHandbackReceipt
	ReviewerID     uuid.UUID `db:"reviewer_id"`
	RequestVersion int64     `db:"request_version"`
	Snapshot       string    `db:"snapshot"`
}

func readPrechangeReceipt(ctx context.Context, tx *sqlx.Tx, taskID, reviewerID uuid.UUID, e domain.PrechangeHandbackEvidence) (*prechangeReceiptRow, error) {
	var row prechangeReceiptRow
	err := tx.GetContext(ctx, &row, `SELECT id, reviewer_id, owner_id, head_sha, vcs_link_id,
		verdict_comment_id, outcome_id, request_version, snapshot, task_version FROM prechange_handback_receipts
		WHERE task_id=$1 AND head_sha=$2 AND vcs_link_id=$3 AND verdict_comment_id=$4`,
		taskID, e.HeadSHA, e.VCSLinkID, e.VerdictCommentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.ReviewerID != reviewerID {
		return nil, apierror.Forbidden("only the original reviewer may read the handback receipt")
	}
	return &row, nil
}

// InspectPrechangeHandback reads a candidate or receipt at a single MVCC snapshot.
func (r *TurnCommandRepo) InspectPrechangeHandback(ctx context.Context, taskID, workspaceID, reviewerID uuid.UUID, evidence *domain.PrechangeHandbackEvidence) (*domain.PrechangeHandbackCandidate, *domain.PrechangeHandbackReceipt, error) {
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	task, err := loadPrechangeTask(ctx, tx, taskID, workspaceID, reviewerID, false)
	if err != nil {
		return nil, nil, err
	}
	if evidence != nil {
		receipt, readErr := readPrechangeReceipt(ctx, tx, taskID, reviewerID, *evidence)
		if readErr != nil {
			return nil, nil, readErr
		}
		if receipt == nil {
			return nil, nil, apierror.Conflict("no receipt matches this evidence")
		}
		return nil, &receipt.PrechangeHandbackReceipt, nil
	}
	candidate, err := attestPrechangeHandback(ctx, tx, task, taskID, workspaceID, reviewerID)
	return candidate, nil, err
}

// CommitPrechangeHandback applies the attested handoff without acquiring a
// checkout. The bool is true only for the transaction that performed the write.
func (r *TurnCommandRepo) CommitPrechangeHandback(ctx context.Context, taskID, workspaceID, reviewerID uuid.UUID, req domain.PrechangeHandbackRequest) (*domain.PrechangeHandbackReceipt, bool, error) {
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	task, err := loadPrechangeTask(ctx, tx, taskID, workspaceID, reviewerID, true)
	if err != nil {
		return nil, false, err
	}
	saved, err := readPrechangeReceipt(ctx, tx, taskID, reviewerID, req.PrechangeHandbackEvidence)
	if err != nil {
		return nil, false, err
	}
	if saved != nil {
		if saved.RequestVersion != req.TaskVersion || saved.Snapshot != req.Snapshot {
			return nil, false, apierror.Conflict("request differs from the completed handback")
		}
		return &saved.PrechangeHandbackReceipt, false, nil
	}
	candidate, err := attestPrechangeHandback(ctx, tx, task, taskID, workspaceID, reviewerID)
	if err != nil {
		return nil, false, err
	}
	if candidate.PrechangeHandbackRequest != req {
		return nil, false, apierror.Conflict("handback evidence changed")
	}
	receipt, err := r.writePrechangeHandback(ctx, tx, taskID, workspaceID, task.ProjectID, candidate)
	if err != nil {
		return nil, false, err
	}
	_, err = tx.ExecContext(ctx, prechangeUpdateRoute+` AND workspace_id=$4 AND project_id=$5 AND reviewer_id=$6 AND author_id=$7 AND head_sha=$8`,
		taskID, "signed", "prechange_handback", workspaceID, task.ProjectID, reviewerID, candidate.OwnerID, candidate.HeadSHA)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return receipt, true, nil
}

func (r *TurnCommandRepo) writePrechangeHandback(ctx context.Context, tx *sqlx.Tx, taskID, workspaceID, projectID uuid.UUID, candidate *domain.PrechangeHandbackCandidate) (*domain.PrechangeHandbackReceipt, error) {
	var todo uuid.UUID
	todoErr := tx.GetContext(ctx, &todo, `SELECT id FROM task_statuses WHERE project_id=$1 AND category='todo'
		ORDER BY position, is_default DESC, id LIMIT 1`, projectID)
	if errors.Is(todoErr, sql.ErrNoRows) {
		return nil, apierror.Conflict("the project has no todo status")
	}
	if todoErr != nil {
		return nil, todoErr
	}
	const note = "Returned to the owner after confirming the signed PRE-CHANGE verdict."
	outcome := &domain.TurnOutcome{TaskID: taskID, AgentID: candidate.ReviewerID, Kind: domain.TurnOutcomeHandoff, Note: note}
	if err := updateHandoffTask(ctx, tx, outcome, candidate.OwnerID, todo, &candidate.TaskVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apierror.Conflict("task assignment changed")
		}
		return nil, err
	}
	// Cancel the reviewer's outstanding wait as in the regular typed handoff.
	if _, err := tx.ExecContext(ctx, `UPDATE task_waits SET resolved_at=now(), resolution='cancelled'
		WHERE task_id=$1 AND agent_id=$2 AND resolved_at IS NULL`, taskID, candidate.ReviewerID); err != nil {
		return nil, err
	}
	if err := insertTurnOutcome(ctx, tx, outcome); err != nil {
		return nil, err
	}
	if _, err := insertTurnOutcomeComment(ctx, tx, outcome, note, make(map[string]any)); err != nil {
		return nil, err
	}
	var version int64
	if err := tx.GetContext(ctx, &version, `SELECT version FROM tasks WHERE id=$1`, taskID); err != nil {
		return nil, err
	}
	changes, err := json.Marshal(map[string]any{
		"source": "typed-outcome", "outcome": domain.TurnOutcomeHandoff, "assignee_id": candidate.OwnerID,
		"outcome_id": outcome.ID, "old_version": candidate.TaskVersion, "new_version": version,
	})
	if err != nil {
		return nil, err
	}
	err = insertActivityLog(ctx, tx, &domain.ActivityLog{
		ID: outcome.ID, WorkspaceID: workspaceID, EntityType: "task", EntityID: taskID,
		Action: "task.assigned", ActorID: candidate.ReviewerID, ActorType: domain.ActorTypeAgent,
		Changes: changes, CreatedAt: outcome.CreatedAt,
	})
	if err != nil {
		return nil, err
	}
	var receipt domain.PrechangeHandbackReceipt
	err = tx.GetContext(ctx, &receipt, `INSERT INTO prechange_handback_receipts
		(task_id, reviewer_id, owner_id, head_sha, vcs_link_id, verdict_comment_id, outcome_id, request_version, snapshot, task_version)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		RETURNING id, outcome_id, owner_id, head_sha, vcs_link_id, verdict_comment_id, task_version`,
		taskID, candidate.ReviewerID, candidate.OwnerID, candidate.HeadSHA, candidate.VCSLinkID,
		candidate.VerdictCommentID, outcome.ID, candidate.TaskVersion, candidate.Snapshot, version)
	return &receipt, err
}
