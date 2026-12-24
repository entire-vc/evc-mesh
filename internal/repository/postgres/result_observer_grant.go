package postgres

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const observerGrantCols = `id,workspace_id,target_task_id,receiver_task_id,consumer_agent_id,
	result_publisher_id,source_project_id,receiver_project_id,result_name,result_head_sha,result_preview_ref,created_at,revoked_at`

type ResultObserverGrantRepo struct{ db *sqlx.DB }

func NewResultObserverGrantRepo(db *sqlx.DB) *ResultObserverGrantRepo {
	return &ResultObserverGrantRepo{db: db}
}

func observerDenied() error { return apierror.NotFound("Result observer grant") }

// Membership gates precede task rows everywhere, including claim and revoke.
// Existing membership revocation owns its connection row before taking the
// exclusive gate, so no observer may lock that connection row itself.
func lockObserverMemberships(ctx context.Context, tx *sqlx.Tx, ws uuid.UUID, agents ...uuid.UUID) error {
	sort.Slice(agents, func(i, j int) bool { return agents[i].String() < agents[j].String() })
	for i, id := range agents {
		if i > 0 && id == agents[i-1] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `SELECT card_wait_membership_lock($1,$2,false)`, id, ws); err != nil {
			return err
		}
	}
	return nil
}

type observerTask struct {
	ID           uuid.UUID  `db:"id"`
	ProjectID    uuid.UUID  `db:"project_id"`
	WorkspaceID  uuid.UUID  `db:"workspace_id"`
	AssigneeID   *uuid.UUID `db:"assignee_id"`
	AssigneeType string     `db:"assignee_type"`
	Live         bool       `db:"live"`
}

func lockObserverTasks(ctx context.Context, tx *sqlx.Tx, source, receiver uuid.UUID) ([]observerTask, error) {
	var ids []uuid.UUID
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM tasks WHERE id IN ($1,$2) ORDER BY id FOR NO KEY UPDATE`, source, receiver); err != nil {
		return nil, err
	}
	// Card locks freeze project_id; project locks freeze workspace and deletion.
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM projects WHERE id IN (SELECT project_id FROM tasks WHERE id IN ($1,$2)) ORDER BY id FOR SHARE`, source, receiver); err != nil {
		return nil, err
	}
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM workspaces WHERE id IN
		(SELECT p.workspace_id FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id IN ($1,$2)) ORDER BY id FOR SHARE`, source, receiver); err != nil {
		return nil, err
	}
	var rows []observerTask
	err := tx.SelectContext(ctx, &rows, `SELECT t.id,t.project_id,p.workspace_id,t.assignee_id,t.assignee_type,
		(t.deleted_at IS NULL AND p.deleted_at IS NULL AND w.deleted_at IS NULL) AS live
		FROM tasks t JOIN projects p ON p.id=t.project_id JOIN workspaces w ON w.id=p.workspace_id WHERE t.id IN ($1,$2)`, source, receiver)
	return rows, err
}

// Lock native identity and explicit project membership. profile.role is never
// consulted. A connection tombstone denies even when the agent's home matches.
func observerNativeMember(ctx context.Context, tx *sqlx.Tx, agent, ws, project uuid.UUID) (bool, error) {
	var ids []uuid.UUID
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM agents WHERE id=$1 FOR SHARE`, agent); err != nil {
		return false, err
	}
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM project_members WHERE project_id=$1 AND agent_id=$2 FOR SHARE`, project, agent); err != nil {
		return false, err
	}
	if len(ids) != 1 {
		return false, nil
	}
	var allowed bool
	err := tx.GetContext(ctx, &allowed, `SELECT EXISTS (SELECT 1 FROM agents a WHERE a.id=$1 AND a.deleted_at IS NULL
		AND (a.expires_at IS NULL OR a.expires_at>now())
		AND a.reader_project_id IS NULL
		AND NOT EXISTS (SELECT 1 FROM oauth_grants o WHERE o.agent_id=a.id)
		AND (EXISTS (SELECT 1 FROM agent_workspace_grants g WHERE g.agent_id=a.id AND g.workspace_id=$2 AND g.revoked_at IS NULL AND g.role<>'viewer')
		 OR (a.workspace_id=$2 AND NOT EXISTS (SELECT 1 FROM agent_workspace_grants g WHERE g.agent_id=a.id AND g.workspace_id=$2))))`, agent, ws)
	return allowed, err
}

// Caller holds both task rows before locking authority rows in UUID order.
func observerAuthority(ctx context.Context, tx *sqlx.Tx, g *domain.ResultObserverGrant, rows []observerTask, pin bool) error {
	if len(rows) != 2 {
		return observerDenied()
	}
	for _, row := range rows {
		if !row.Live || row.WorkspaceID != g.WorkspaceID || row.AssigneeType != "agent" || row.AssigneeID == nil {
			return observerDenied()
		}
		if row.ID == g.TargetTaskID {
			if *row.AssigneeID != g.ResultPublisherID || (pin && row.ProjectID != g.SourceProjectID) {
				return observerDenied()
			}
			g.SourceProjectID = row.ProjectID
		} else {
			if *row.AssigneeID != g.ConsumerAgentID || (pin && row.ProjectID != g.ReceiverProjectID) {
				return observerDenied()
			}
			g.ReceiverProjectID = row.ProjectID
		}
	}
	actors := [][2]uuid.UUID{{g.ConsumerAgentID, g.ReceiverProjectID}, {g.ResultPublisherID, g.SourceProjectID}}
	sort.Slice(actors, func(i, j int) bool { return actors[i][0].String() < actors[j][0].String() })
	for _, pair := range actors {
		ok, err := observerNativeMember(ctx, tx, pair[0], g.WorkspaceID, pair[1])
		if err != nil {
			return err
		}
		if !ok {
			return observerDenied()
		}
	}
	return nil
}

func (r *ResultObserverGrantRepo) Create(ctx context.Context, actor, ws uuid.UUID, g domain.ResultObserverGrant) (*domain.ResultObserverGrant, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	if actor == uuid.Nil || actor != g.ResultPublisherID || ws == uuid.Nil {
		return nil, observerDenied()
	}
	g.WorkspaceID = ws
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if lockErr := lockObserverMemberships(ctx, tx, ws, g.ConsumerAgentID, g.ResultPublisherID); lockErr != nil {
		return nil, lockErr
	}
	rows, err := lockObserverTasks(ctx, tx, g.TargetTaskID, g.ReceiverTaskID)
	if err != nil {
		return nil, err
	}
	if authorityErr := observerAuthority(ctx, tx, &g, rows, false); authorityErr != nil {
		return nil, authorityErr
	}
	var stored domain.ResultObserverGrant
	err = tx.GetContext(ctx, &stored, `INSERT INTO result_observer_grants
		(workspace_id,target_task_id,receiver_task_id,consumer_agent_id,result_publisher_id,source_project_id,receiver_project_id,result_name,result_head_sha,result_preview_ref)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING RETURNING `+observerGrantCols,
		ws, g.TargetTaskID, g.ReceiverTaskID, g.ConsumerAgentID, g.ResultPublisherID, g.SourceProjectID, g.ReceiverProjectID, g.ResultName, g.ResultHeadSHA, g.ResultPreviewRef)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.GetContext(ctx, &stored, `SELECT `+observerGrantCols+` FROM result_observer_grants WHERE target_task_id=$1 AND receiver_task_id=$2 AND consumer_agent_id=$3
		AND result_name=$4 AND result_head_sha=$5 AND result_preview_ref=$6 AND result_publisher_id=$7 FOR UPDATE`, g.TargetTaskID, g.ReceiverTaskID, g.ConsumerAgentID, g.ResultName, g.ResultHeadSHA, g.ResultPreviewRef, g.ResultPublisherID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, observerDenied()
	}
	if err != nil {
		return nil, err
	}
	if stored.SourceProjectID != g.SourceProjectID || stored.ReceiverProjectID != g.ReceiverProjectID || stored.RevokedAt != nil {
		return nil, observerDenied()
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return nil, commitErr
	}
	return &stored, nil
}

func readObserverGrant(ctx context.Context, q sqlx.QueryerContext, id uuid.UUID) (*domain.ResultObserverGrant, error) {
	var g domain.ResultObserverGrant
	err := sqlx.GetContext(ctx, q, &g, `SELECT `+observerGrantCols+` FROM result_observer_grants WHERE id=$1`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, observerDenied()
	}
	return &g, err
}

// task is the receiver for consumer reads, or source for publisher audit/revoke.
// Revoke is allowed to the original native publisher with current source access,
// or the current native source assignee. Consumer authority is unnecessary for
// revoke, so a reassigned receiver cannot strand an outstanding authorization.
func (r *ResultObserverGrantRepo) Get(ctx context.Context, actor, ws, task, id uuid.UUID, revoke bool) (*domain.ResultObserverGrant, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	g, err := readObserverGrant(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if g.WorkspaceID != ws {
		return nil, observerDenied()
	}
	if lockErr := lockObserverMemberships(ctx, tx, ws, actor, g.ResultPublisherID, g.ConsumerAgentID); lockErr != nil {
		return nil, lockErr
	}
	rows, err := lockObserverTasks(ctx, tx, g.TargetTaskID, g.ReceiverTaskID)
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, row := range rows {
		if row.ID != task || !row.Live || row.WorkspaceID != ws {
			continue
		}
		if task == g.TargetTaskID && (actor == g.ResultPublisherID || (row.AssigneeType == "agent" && row.AssigneeID != nil && actor == *row.AssigneeID)) {
			allowed, err = observerNativeMember(ctx, tx, actor, ws, row.ProjectID)
		} else if !revoke && task == g.ReceiverTaskID && actor == g.ConsumerAgentID && row.AssigneeType == "agent" && row.AssigneeID != nil && *row.AssigneeID == actor {
			allowed, err = observerNativeMember(ctx, tx, actor, ws, row.ProjectID)
		}
	}
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, observerDenied()
	}
	if loadErr := tx.GetContext(ctx, g, `SELECT `+observerGrantCols+` FROM result_observer_grants WHERE id=$1 FOR UPDATE`, id); loadErr != nil {
		return nil, loadErr
	}
	if task == g.ReceiverTaskID {
		if authorityErr := observerAuthority(ctx, tx, g, rows, true); authorityErr != nil {
			return nil, authorityErr
		}
	}
	if revoke {
		if revokeErr := tx.GetContext(ctx, g, `UPDATE result_observer_grants SET revoked_at=COALESCE(revoked_at,now()) WHERE id=$1 RETURNING `+observerGrantCols, id); revokeErr != nil {
			return nil, revokeErr
		}
		// Operational rollback closes unsealed observers. Historical seals
		// still require the API's exact-consumer reader guard after revoke.
		if _, err = tx.ExecContext(ctx, `UPDATE task_waits SET resolved_at=now(),resolution='cancelled',resolve_cause='result_observer_grant_revoked'
			WHERE result_observer_grant_id=$1 AND resolved_at IS NULL AND result_manifest IS NULL`, id); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE tasks t SET runtime_state=NULL WHERE t.id=$1 AND EXISTS
			(SELECT 1 FROM task_waits w WHERE w.result_observer_grant_id=$2 AND t.runtime_state->>'ref'='wait:'||w.id::text)`, g.ReceiverTaskID, id); err != nil {
			return nil, err
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return nil, commitErr
	}
	return g, nil
}

// Must be called under the membership gates and both task row locks. The grant
// row lock serializes registration/snapshot/seal with an authenticated revoke.
func checkObserverGrant(ctx context.Context, tx *sqlx.Tx, w *domain.TaskWait, ws uuid.UUID) error {
	binding, ok := w.NamedResultBinding()
	if !ok {
		return observerDenied()
	}
	var g domain.ResultObserverGrant
	err := tx.GetContext(ctx, &g, `SELECT `+observerGrantCols+` FROM result_observer_grants WHERE target_task_id=$1 AND receiver_task_id=$2 AND consumer_agent_id=$3
		AND result_name=$4 AND result_head_sha=$5 AND result_preview_ref=$6 AND result_publisher_id=$7 FOR UPDATE`, binding.TargetTaskID, w.TaskID, w.AgentID,
		binding.ResultName, binding.ResultHeadSHA, binding.ResultPreviewRef, binding.ResultPublisherID)
	if errors.Is(err, sql.ErrNoRows) {
		return observerDenied()
	}
	if err != nil {
		return err
	}
	if g.WorkspaceID != ws || g.RevokedAt != nil || (w.ResultObserverGrantID != nil && *w.ResultObserverGrantID != g.ID) {
		return observerDenied()
	}
	rows, err := lockObserverTasks(ctx, tx, g.TargetTaskID, g.ReceiverTaskID)
	if err != nil {
		return err
	}
	if authorityErr := observerAuthority(ctx, tx, &g, rows, true); authorityErr != nil {
		return authorityErr
	}
	w.ResultObserverGrantID = &g.ID
	return nil
}
