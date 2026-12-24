package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Typed turn outcomes (migration 20261028001, docs/api/typed-outcomes.md).

var (
	_ repository.TaskWaitRepository        = (*TaskWaitRepo)(nil)
	_ repository.TurnOutcomeRepository     = (*TurnOutcomeRepo)(nil)
	_ repository.DecisionRequestRepository = (*DecisionRequestRepo)(nil)
)

const taskWaitCols = `id, task_id, agent_id, session_id, kind, target_task_id, target_condition,
	vcs_link_id, provider, project_path, mr_iid, pipeline_id, required_jobs, until_state,
	until_at, decision_request_id, human_gate_ref, note, event_ref, evidence_source, evidence_why,
	until_at_offset, evidence_status, after_sha, after_pipeline_id, after_status, registration,
	registration_ref, addressee, question, created_at, resolved_at, resolution, resolved_by, resolve_cause, server_observed,
	dependency_id, dependency_generation, dependency_owned,
	criterion, released_by, target_status, target_closed_by, target_closed_at,
	result_name, result_head_sha, result_preview_ref, result_publisher_id, result_manifest, result_observer_grant_id`

// TaskWaitRepo implements repository.TaskWaitRepository.
type TaskWaitRepo struct {
	db *sqlx.DB
}

// NewTaskWaitRepo creates a TaskWaitRepo.
func NewTaskWaitRepo(db *sqlx.DB) *TaskWaitRepo {
	return &TaskWaitRepo{db: db}
}

// Declare supersedes the pair's active wait and inserts w in one transaction.
// The partial unique index task_waits_one_active is what keeps two concurrent
// declarations from both staying active: the loser's INSERT fails.
func (r *TaskWaitRepo) Declare(ctx context.Context, w *domain.TaskWait) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := declareWaitTx(ctx, tx, w); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *TaskWaitRepo) GetActive(ctx context.Context, taskID uuid.UUID, agentID *uuid.UUID) (*domain.TaskWait, error) {
	var w domain.TaskWait
	err := r.db.GetContext(ctx, &w, `SELECT `+taskWaitCols+` FROM task_waits
		 WHERE task_id = $1 AND ($2::uuid IS NULL OR agent_id = $2) AND resolved_at IS NULL
		 ORDER BY created_at DESC LIMIT 1`, taskID, agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

func (r *TaskWaitRepo) Resolve(ctx context.Context, id uuid.UUID, resolution domain.WaitResolution) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE task_waits SET resolved_at = now(), resolution = $2
		 WHERE id = $1 AND resolved_at IS NULL AND kind <> 'shared_result'`, id, resolution)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// GetForTask returns the wait with its card's workspace, or (nil, Nil, nil)
// when the wait does not exist on that card.
func (r *TaskWaitRepo) GetForTask(ctx context.Context, taskID, waitID uuid.UUID) (*domain.TaskWait, uuid.UUID, error) {
	var row struct {
		domain.TaskWait
		WorkspaceID uuid.UUID `db:"workspace_id"`
	}
	err := r.db.GetContext(ctx, &row, `SELECT `+taskWaitCols+`,
		       (SELECT p.workspace_id FROM tasks t JOIN projects p ON p.id = t.project_id
		         WHERE t.id = task_waits.task_id) AS workspace_id
		  FROM task_waits WHERE id = $1 AND task_id = $2`, waitID, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, uuid.Nil, nil
	}
	if err != nil {
		return nil, uuid.Nil, err
	}
	return &row.TaskWait, row.WorkspaceID, nil
}

// ResolveWithCause ends the wait on its card with resolution, recording who
// ended it and why, and clears the card's runtime_state when that state is
// the one this wait wrote (ref wait:<id>) — in one transaction. An already
// resolved wait is returned unchanged with resolved=false.
func (r *TaskWaitRepo) ResolveWithCause(ctx context.Context, taskID, waitID uuid.UUID, resolution domain.WaitResolution, cause string, by uuid.UUID) (*domain.TaskWait, bool, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Declaration/supersede and claim take the receiver before the wait.
	// Cancellation uses that order too, including the runtime-state update.
	var receiver uuid.UUID
	if lockErr := tx.GetContext(ctx, &receiver, `SELECT id FROM tasks WHERE id=$1 FOR NO KEY UPDATE`, taskID); lockErr != nil {
		if errors.Is(lockErr, sql.ErrNoRows) {
			return nil, false, apierror.NotFound("Wait")
		}
		return nil, false, lockErr
	}
	var w domain.TaskWait
	err = tx.GetContext(ctx, &w, `SELECT `+taskWaitCols+` FROM task_waits WHERE id = $1 AND task_id = $2 FOR UPDATE`, waitID, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, apierror.NotFound("Wait")
	}
	if err != nil {
		return nil, false, err
	}
	if w.Kind == domain.TaskWaitSharedResult {
		return nil, false, apierror.NotFound("Wait")
	}
	if w.ResolvedAt != nil {
		return &w, false, nil
	}
	// A met card wait records what released its edge, read off the edge at
	// this moment: evidence, the target's closure without it, or its state.
	err = tx.GetContext(ctx, &w, `UPDATE task_waits SET resolved_at = now(), resolution = $2, resolve_cause = $3, resolved_by = $4,
		released_by = CASE WHEN $2 = 'met' AND kind = 'card' THEN (
			SELECT NULLIF(`+domain.DependencyReleasedBySQL("d", "bt", "bts.category")+`, '')
			  FROM task_dependencies d `+taskDependencyJoins+`
			 WHERE d.task_id = task_waits.task_id AND d.depends_on_task_id = task_waits.target_task_id)
			ELSE released_by END
		 WHERE id = $1 RETURNING `+taskWaitCols, waitID, resolution, cause, by)
	if err == nil && resolution == domain.WaitResolutionMet && w.Kind == domain.TaskWaitCard && w.TargetTaskID != nil {
		// The closure snapshot: what the target was and who moved it there.
		// A target that is gone leaves the snapshot empty.
		err = tx.GetContext(ctx, &w, `UPDATE task_waits SET (target_status, target_closed_by, target_closed_at) =
			(SELECT c.status, c.closed_by, c.closed_at FROM card_wait_target_closure(task_waits.target_task_id) c)
			 WHERE id = $1 RETURNING `+taskWaitCols, waitID)
	}
	if err != nil {
		return nil, false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET runtime_state = NULL, updated_at = now()
		 WHERE id = $1 AND runtime_state->>'ref' = $2`, taskID, domain.WaitRuntimeRefPrefix+waitID.String()); err != nil {
		return nil, false, err
	}
	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}
	return &w, true, nil
}

const turnOutcomeCols = `id, task_id, agent_id, session_id, turn_id, kind, wait_id, result_kind, note, created_at`

// TurnOutcomeRepo implements repository.TurnOutcomeRepository.
type TurnOutcomeRepo struct {
	db *sqlx.DB
}

// NewTurnOutcomeRepo creates a TurnOutcomeRepo.
func NewTurnOutcomeRepo(db *sqlx.DB) *TurnOutcomeRepo {
	return &TurnOutcomeRepo{db: db}
}

func (r *TurnOutcomeRepo) Append(ctx context.Context, o *domain.TurnOutcome) error {
	return r.db.QueryRowxContext(ctx, `
		INSERT INTO turn_outcomes (task_id, agent_id, session_id, turn_id, kind, wait_id, result_kind, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, created_at`,
		o.TaskID, o.AgentID, o.SessionID, o.TurnID, o.Kind, o.WaitID, o.ResultKind, o.Note,
	).Scan(&o.ID, &o.CreatedAt)
}

func (r *TurnOutcomeRepo) ListByTask(ctx context.Context, taskID uuid.UUID, sessionID *string, limit int) ([]domain.TurnOutcome, error) {
	out := []domain.TurnOutcome{}
	err := r.db.SelectContext(ctx, &out, `SELECT `+turnOutcomeCols+`,
		COALESCE((SELECT w.server_observed FROM task_waits w WHERE w.id = turn_outcomes.wait_id), false) AS wait_server_observed
		FROM turn_outcomes
		 WHERE task_id = $1 AND ($2::text IS NULL OR session_id = $2)
		 ORDER BY created_at DESC, id DESC LIMIT $3`, taskID, sessionID, limit)
	return out, err
}

const decisionRequestCols = `id, task_id, from_agent_id, to_agent_id, question, state,
	answer_comment_id, answered_at, created_at`

// DecisionRequestRepo implements repository.DecisionRequestRepository.
type DecisionRequestRepo struct {
	db *sqlx.DB
}

// NewDecisionRequestRepo creates a DecisionRequestRepo.
func NewDecisionRequestRepo(db *sqlx.DB) *DecisionRequestRepo {
	return &DecisionRequestRepo{db: db}
}

// Open inserts the request unless the same one is already open; the conflict
// target is the expression of the partial index decision_requests_one_open.
func (r *DecisionRequestRepo) Open(ctx context.Context, in *domain.DecisionRequest) (*domain.DecisionRequest, bool, error) {
	var d domain.DecisionRequest
	err := r.db.GetContext(ctx, &d, `
		INSERT INTO decision_requests (task_id, from_agent_id, to_agent_id, question)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (task_id, from_agent_id, to_agent_id, md5(lower(btrim(question))))
		   WHERE state = 'open' DO NOTHING
		RETURNING `+decisionRequestCols,
		in.TaskID, in.FromAgentID, in.ToAgentID, in.Question)
	if err == nil {
		return &d, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	err = r.db.GetContext(ctx, &d, `SELECT `+decisionRequestCols+` FROM decision_requests
		 WHERE task_id = $1 AND from_agent_id = $2 AND to_agent_id = $3
		   AND md5(lower(btrim(question))) = md5(lower(btrim($4))) AND state = 'open'`,
		in.TaskID, in.FromAgentID, in.ToAgentID, in.Question)
	if err != nil {
		return nil, false, err
	}
	return &d, true, nil
}

func (r *DecisionRequestRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.DecisionRequest, error) {
	var d domain.DecisionRequest
	err := r.db.GetContext(ctx, &d, `SELECT `+decisionRequestCols+` FROM decision_requests WHERE id = $1`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (r *DecisionRequestRepo) Answer(ctx context.Context, id uuid.UUID, answerCommentID *uuid.UUID) (bool, error) {
	return r.closeOpen(ctx, `UPDATE decision_requests
		   SET state = 'answered', answered_at = now(), answer_comment_id = $2
		 WHERE id = $1 AND state = 'open'`, id, answerCommentID)
}

func (r *DecisionRequestRepo) Withdraw(ctx context.Context, id uuid.UUID) (bool, error) {
	return r.closeOpen(ctx, `UPDATE decision_requests SET state = 'withdrawn'
		 WHERE id = $1 AND state = 'open'`, id)
}

// ListOpenForAgent is the addressee's inbox: open requests to agentID on cards
// of workspaceID that are not deleted, oldest first. The caller must be an
// agent of that workspace — its home or an active grant (workspaceAgentSQL,
// alias a, $2); a revoked grant empties the list. The partial index
// idx_decision_requests_to_open serves the to_agent_id/state filter.
func (r *DecisionRequestRepo) ListOpenForAgent(ctx context.Context, agentID, workspaceID uuid.UUID, limit int, after *domain.DecisionInboxCursor) ([]domain.InboxDecisionRequest, error) {
	out := []domain.InboxDecisionRequest{}
	query := `
		SELECT d.id, d.task_id, d.question, d.state, d.created_at,
		       fa.id AS "from_agent.id", fa.name AS "from_agent.name", fa.slug AS "from_agent.slug",
		       t.id AS "task.id", t.title AS "task.title", t.project_id AS "task.project_id",
		       p.workspace_id AS "task.workspace_id", s.category::text AS "task.status_category"
		  FROM decision_requests d
		  JOIN agents a ON a.id = d.to_agent_id AND a.deleted_at IS NULL
		  JOIN agents fa ON fa.id = d.from_agent_id
		  JOIN tasks t ON t.id = d.task_id AND t.deleted_at IS NULL
		  JOIN projects p ON p.id = t.project_id AND p.deleted_at IS NULL
		  JOIN task_statuses s ON s.id = t.status_id
		 WHERE d.to_agent_id = $1 AND d.state = 'open' AND p.workspace_id = $2
		   AND ` + workspaceAgentSQL
	args := []any{agentID, workspaceID, limit}
	if after != nil {
		query += ` AND (d.created_at, d.id) > ($4, $5)`
		args = append(args, after.CreatedAt, after.ID)
	}
	query += ` ORDER BY d.created_at, d.id LIMIT $3`
	err := r.db.SelectContext(ctx, &out, query, args...)
	return out, err
}

func (r *DecisionRequestRepo) closeOpen(ctx context.Context, q string, args ...any) (bool, error) {
	res, err := r.db.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
