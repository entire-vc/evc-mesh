package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// QuotaRepo implements repository.QuotaRepository with PostgreSQL.
type QuotaRepo struct {
	db       *sqlx.DB
	systemDB *sqlx.DB
}

// NewQuotaRepo creates a new QuotaRepo.
func NewQuotaRepo(db *sqlx.DB) *QuotaRepo {
	return &QuotaRepo{db: db, systemDB: db}
}

// WithSystemDB configures the pool for administrative and snapshot reads.
func (r *QuotaRepo) WithSystemDB(systemDB *sqlx.DB) *QuotaRepo {
	if r == nil {
		return nil
	}
	if systemDB != nil {
		r.systemDB = systemDB
	}
	return r
}

func (r *QuotaRepo) sysDB() *sqlx.DB {
	if r.systemDB != nil {
		return r.systemDB
	}
	return r.db
}

type quotaTxReader struct {
	tx *sqlx.Tx
}

func (r *QuotaRepo) RunWithUserLock(ctx context.Context, userID uuid.UUID, fn func(txCtx context.Context, q repository.QuotaTxReader) error) error {
	if tx := ambientTxFromContext(ctx); tx != nil {
		var locked uuid.UUID
		if err := tx.GetContext(ctx, &locked, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return apierror.NotFound("User")
			}
			return err
		}
		return fn(ctx, &quotaTxReader{tx: tx})
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var locked uuid.UUID
	if err := tx.GetContext(ctx, &locked, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apierror.NotFound("User")
		}
		return err
	}
	txCtx := withAmbientTx(ctx, tx)
	if err := fn(txCtx, &quotaTxReader{tx: tx}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func withWorkspaceLock(ctx context.Context, tx *sqlx.Tx, workspaceID uuid.UUID) context.Context {
	ctx = context.WithValue(ctx, ambientTxKey{}, ambientTx{tx: tx, lockedWorkspace: workspaceID})
	return repository.WithWorkspaceID(ctx, workspaceID)
}

func (r *QuotaRepo) RunWithWorkspaceLock(ctx context.Context, workspaceID uuid.UUID, fn func(txCtx context.Context, q repository.QuotaTxReader) error) error {
	if tx := ambientTxFromContext(ctx); tx != nil {
		var locked uuid.UUID
		if err := tx.GetContext(ctx, &locked, `SELECT id FROM workspaces WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, workspaceID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return apierror.NotFound("Workspace")
			}
			return err
		}
		if err := setWorkspaceScope(ctx, tx, workspaceID); err != nil {
			return err
		}
		return fn(withWorkspaceLock(ctx, tx, workspaceID), &quotaTxReader{tx: tx})
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var locked uuid.UUID
	if err := tx.GetContext(ctx, &locked, `SELECT id FROM workspaces WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, workspaceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apierror.NotFound("Workspace")
		}
		return err
	}
	if err := setWorkspaceScope(ctx, tx, workspaceID); err != nil {
		return err
	}
	txCtx := withWorkspaceLock(ctx, tx, workspaceID)
	if err := fn(txCtx, &quotaTxReader{tx: tx}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func (r *QuotaRepo) ResolveTaskWorkspace(ctx context.Context, taskID uuid.UUID) (uuid.UUID, error) {
	const q = `
		SELECT p.workspace_id
		FROM tasks t
		JOIN projects p ON p.id = t.project_id
		WHERE t.id = $1 AND t.deleted_at IS NULL AND p.deleted_at IS NULL
	`
	var wsID uuid.UUID
	db := r.sysDB()
	var err error
	if ctxWS, ok := repository.WorkspaceIDFromContext(ctx); ok && ctxWS != uuid.Nil && db == r.db {
		err = WithExplicitWorkspaceTx(ctx, db, ctxWS, func(txCtx context.Context, tx *sqlx.Tx) error {
			return tx.GetContext(txCtx, &wsID, q, taskID)
		})
	} else {
		err = db.GetContext(ctx, &wsID, q, taskID)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, apierror.NotFound("Task")
		}
		return uuid.Nil, err
	}
	return wsID, nil
}

const workspaceQuotaCols = `workspace_id, max_users, max_agents, max_projects, max_total_projects, max_storage_bytes, max_tasks, max_docs, max_memories, read_only_mode, read_only_reason, expires_at, last_activity_at, updated_by, updated_at`

func (q *quotaTxReader) GetUserQuota(ctx context.Context, userID uuid.UUID) (*domain.UserQuota, error) {
	var row domain.UserQuota
	err := q.tx.GetContext(ctx, &row, `
		SELECT user_id, max_owned_workspaces, updated_by, updated_at
		FROM user_quotas
		WHERE user_id = $1
	`, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (q *quotaTxReader) CountOwnedWorkspaces(ctx context.Context, userID uuid.UUID) (int, error) {
	var n int
	err := q.tx.GetContext(ctx, &n, `SELECT COUNT(*) FROM workspaces WHERE owner_id = $1 AND deleted_at IS NULL`, userID)
	return n, err
}

func (q *quotaTxReader) GetWorkspacePlanAndQuota(ctx context.Context, workspaceID uuid.UUID) (string, *domain.WorkspaceQuota, error) {
	var planPtr *string
	if err := q.tx.GetContext(ctx, &planPtr, `SELECT billing_plan_id FROM workspaces WHERE id = $1 AND deleted_at IS NULL`, workspaceID); err != nil {
		return "", nil, err
	}
	planID := ""
	if planPtr != nil {
		planID = *planPtr
	}
	var wq domain.WorkspaceQuota
	err := q.tx.GetContext(ctx, &wq, `SELECT `+workspaceQuotaCols+` FROM workspace_quotas WHERE workspace_id = $1`, workspaceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return planID, nil, nil
		}
		return "", nil, err
	}
	return planID, &wq, nil
}

func (q *quotaTxReader) CountWorkspaceUsers(ctx context.Context, workspaceID uuid.UUID) (members, pendingInvites int, err error) {
	var activeMembers int
	if err := q.tx.GetContext(ctx, &activeMembers, `
		SELECT COUNT(DISTINCT wm.user_id)
		FROM workspace_members wm
		WHERE wm.workspace_id = $1
	`, workspaceID); err != nil {
		return 0, 0, err
	}
	var pending int
	if err := q.tx.GetContext(ctx, &pending, `
		SELECT COUNT(DISTINCT lower(trim(wi.email)))
		FROM user_invites wi
		WHERE wi.workspace_id = $1
		  AND wi.accepted_at IS NULL
		  AND wi.expires_at > NOW()
		  AND NOT EXISTS (
		      SELECT 1
		      FROM workspace_members wm2
		      JOIN users u2 ON u2.id = wm2.user_id
		      WHERE wm2.workspace_id = $1
		        AND lower(trim(u2.email)) = lower(trim(wi.email))
		  )
	`, workspaceID); err != nil {
		return 0, 0, err
	}
	return activeMembers, pending, nil
}

func (q *quotaTxReader) HasMemberOrPendingInvite(ctx context.Context, workspaceID uuid.UUID, email string) (bool, error) {
	normalized := strings.ToLower(strings.TrimSpace(email))
	var exists bool
	err := q.tx.GetContext(ctx, &exists, `
		SELECT EXISTS (
			SELECT 1
			FROM workspace_members wm
			JOIN users u ON u.id = wm.user_id
			WHERE wm.workspace_id = $1
			  AND lower(trim(u.email)) = $2
		) OR EXISTS (
			SELECT 1
			FROM user_invites wi
			WHERE wi.workspace_id = $1
			  AND lower(trim(wi.email)) = $2
			  AND wi.accepted_at IS NULL
			  AND wi.expires_at > NOW()
		)
	`, workspaceID, normalized)
	return exists, err
}

func (q *quotaTxReader) CountWorkspaceAgents(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	// Only resolve agents hidden by FORCE RLS. Home grants and guests
	// already visible to the caller are accounted for by the first arm.
	const query = `
		WITH hidden_grants AS MATERIALIZED (
			SELECT g.agent_id FROM agent_workspace_grants g
			WHERE g.workspace_id = $1 AND g.revoked_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.id = g.agent_id)
		)
		SELECT COUNT(*) FROM (
			SELECT id FROM agents
			WHERE (workspace_id = $1 OR ` + activeGrantIntoWorkspace + `)
			  AND deleted_at IS NULL AND reader_project_id IS NULL
			UNION ALL
			SELECT agent_id FROM hidden_grants
			WHERE mesh_agent_needs_slot($1, agent_id)
		) counted
	`
	var n int
	err := q.tx.GetContext(ctx, &n, query, workspaceID)
	return n, err
}

func (q *quotaTxReader) CountWorkspaceProjects(ctx context.Context, workspaceID uuid.UUID) (active, total int, err error) {
	var row struct {
		Active int `db:"active"`
		Total  int `db:"total"`
	}
	err = q.tx.GetContext(ctx, &row, `
		SELECT
			COALESCE(COUNT(*) FILTER (WHERE is_archived = FALSE), 0) AS active,
			COUNT(*) AS total
		FROM projects
		WHERE workspace_id = $1 AND deleted_at IS NULL
	`, workspaceID)
	return row.Active, row.Total, err
}

func (q *quotaTxReader) SumWorkspaceStorageBytes(ctx context.Context, workspaceID uuid.UUID) (int64, error) {
	var used int64
	err := q.tx.GetContext(ctx, &used, `
		SELECT
			(SELECT COALESCE(SUM(a.size_bytes), 0)
			 FROM artifacts a
			 JOIN tasks t ON t.id = a.task_id
			 JOIN projects p ON p.id = t.project_id
			 WHERE p.workspace_id = $1 AND t.deleted_at IS NULL AND p.deleted_at IS NULL)
		  + (SELECT COALESCE(SUM(r.size_bytes), 0)
			 FROM artifact_reservations r
			 JOIN tasks t ON t.id = r.task_id
			 JOIN projects p ON p.id = t.project_id
			 WHERE p.workspace_id = $1 AND r.expires_at > NOW() AND t.deleted_at IS NULL AND p.deleted_at IS NULL)
	`, workspaceID)
	return used, err
}

func (q *quotaTxReader) CountWorkspaceTasks(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	var n int
	err := q.tx.GetContext(ctx, &n, `
		SELECT COUNT(*)
		FROM tasks t
		JOIN projects p ON p.id = t.project_id
		WHERE p.workspace_id = $1 AND t.deleted_at IS NULL AND p.deleted_at IS NULL
	`, workspaceID)
	return n, err
}

func (q *quotaTxReader) CountWorkspaceDocs(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	var n int
	err := q.tx.GetContext(ctx, &n, `
		SELECT COUNT(*)
		FROM documents d
		JOIN projects p ON p.id = d.project_id
		WHERE p.workspace_id = $1 AND d.deleted_at IS NULL AND p.deleted_at IS NULL
	`, workspaceID)
	return n, err
}

func (q *quotaTxReader) CountWorkspaceMemories(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	var n int
	err := q.tx.GetContext(ctx, &n, `
		SELECT COUNT(*)
		FROM memories
		WHERE workspace_id = $1 AND archived = FALSE AND status != 'superseded'
	`, workspaceID)
	return n, err
}

func (r *QuotaRepo) GetWorkspaceSnapshot(ctx context.Context, workspaceID uuid.UUID) (*repository.WorkspaceQuotaMeta, domain.WorkspaceQuotaUsage, error) {
	var meta repository.WorkspaceQuotaMeta
	var usage domain.WorkspaceQuotaUsage
	err := WithExplicitWorkspaceTx(ctx, r.sysDB(), workspaceID, func(txCtx context.Context, tx *sqlx.Tx) error {
		var wsRow struct {
			ID                uuid.UUID `db:"id"`
			OwnerID           uuid.UUID `db:"owner_id"`
			BillingPlanID     *string   `db:"billing_plan_id"`
			BillingCustomerID *string   `db:"billing_customer_id"`
			UpdatedAt         time.Time `db:"updated_at"`
		}
		if err := tx.GetContext(txCtx, &wsRow, `
			SELECT id, owner_id, billing_plan_id, billing_customer_id, updated_at
			FROM workspaces
			WHERE id = $1 AND deleted_at IS NULL
		`, workspaceID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return apierror.NotFound("Workspace")
			}
			return err
		}
		meta.WorkspaceID = wsRow.ID
		meta.OwnerID = wsRow.OwnerID
		if wsRow.BillingPlanID != nil {
			meta.BillingPlanID = *wsRow.BillingPlanID
		}
		if wsRow.BillingCustomerID != nil {
			meta.BillingCustomerID = *wsRow.BillingCustomerID
		}
		lastAct := wsRow.UpdatedAt
		meta.LastActivityAt = &lastAct

		qr := &quotaTxReader{tx: tx}
		_, wq, err := qr.GetWorkspacePlanAndQuota(txCtx, workspaceID)
		if err != nil {
			return err
		}
		meta.Quota = wq
		if wq != nil {
			t := wq.LastActivityAt
			meta.LastActivityAt = &t
		}
		uq, err := qr.GetUserQuota(txCtx, wsRow.OwnerID)
		if err != nil {
			return err
		}
		if uq != nil {
			meta.OwnerMaxWorkspaces = uq.MaxOwnedWorkspaces
		}

		if usage.Users, usage.PendingInvites, err = qr.CountWorkspaceUsers(txCtx, workspaceID); err != nil {
			return err
		}
		if usage.Agents, err = qr.CountWorkspaceAgents(txCtx, workspaceID); err != nil {
			return err
		}
		if usage.ActiveProjects, usage.TotalProjects, err = qr.CountWorkspaceProjects(txCtx, workspaceID); err != nil {
			return err
		}
		if usage.StorageBytes, err = qr.SumWorkspaceStorageBytes(txCtx, workspaceID); err != nil {
			return err
		}
		if usage.Tasks, err = qr.CountWorkspaceTasks(txCtx, workspaceID); err != nil {
			return err
		}
		if usage.Docs, err = qr.CountWorkspaceDocs(txCtx, workspaceID); err != nil {
			return err
		}
		if usage.Memories, err = qr.CountWorkspaceMemories(txCtx, workspaceID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, domain.WorkspaceQuotaUsage{}, err
	}
	return &meta, usage, nil
}

func (r *QuotaRepo) GetReadOnlyState(ctx context.Context, workspaceID uuid.UUID) (domain.ReadOnlyState, error) {
	var state domain.ReadOnlyState
	err := WithExplicitWorkspaceTx(ctx, r.db, workspaceID, func(txCtx context.Context, tx *sqlx.Tx) error {
		var row struct {
			ReadOnlyMode   bool    `db:"read_only_mode"`
			ReadOnlyReason *string `db:"read_only_reason"`
		}
		if err := tx.GetContext(txCtx, &row, `
			SELECT read_only_mode, read_only_reason
			FROM workspace_quotas
			WHERE workspace_id = $1
		`, workspaceID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		state.ReadOnly = row.ReadOnlyMode
		if row.ReadOnlyReason != nil {
			state.Reason = *row.ReadOnlyReason
		}
		return nil
	})
	return state, err
}

func (r *QuotaRepo) TouchLastActivity(ctx context.Context, workspaceID uuid.UUID) error {
	return WithExplicitWorkspaceTx(ctx, r.db, workspaceID, func(txCtx context.Context, tx *sqlx.Tx) error {
		_, err := tx.ExecContext(txCtx, `
			INSERT INTO workspace_quotas (workspace_id, last_activity_at, updated_at)
			VALUES ($1, NOW(), NOW())
			ON CONFLICT (workspace_id) DO UPDATE
				SET last_activity_at = NOW()
			WHERE workspace_quotas.last_activity_at < NOW() - INTERVAL '1 hour'
		`, workspaceID)
		return err
	})
}

func (r *QuotaRepo) UpdateWorkspaceLimits(ctx context.Context, workspaceID uuid.UUID, req domain.UpdateWorkspaceLimitsRequest, actorLabel string) error {
	return WithExplicitWorkspaceTx(ctx, r.sysDB(), workspaceID, func(txCtx context.Context, tx *sqlx.Tx) error {
		var wsRow struct {
			OwnerID uuid.UUID `db:"owner_id"`
		}
		if err := tx.GetContext(txCtx, &wsRow, `
			SELECT owner_id FROM workspaces WHERE id = $1 AND deleted_at IS NULL FOR UPDATE
		`, workspaceID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return apierror.NotFound("Workspace")
			}
			return err
		}

		// Update workspaces billing columns when present.
		wsSets := make([]string, 0, 3)
		wsArgs := make([]any, 0, 4)
		argIdx := 1
		if req.BillingPlanID.Present {
			wsSets = append(wsSets, fmt.Sprintf("billing_plan_id = $%d", argIdx))
			wsArgs = append(wsArgs, req.BillingPlanID.Value)
			argIdx++
		}
		if req.BillingCustomerID.Present {
			wsSets = append(wsSets, fmt.Sprintf("billing_customer_id = $%d", argIdx))
			wsArgs = append(wsArgs, req.BillingCustomerID.Value)
			argIdx++
		}
		if len(wsSets) > 0 {
			wsSets = append(wsSets, "updated_at = NOW()")
			wsArgs = append(wsArgs, workspaceID)
			q := fmt.Sprintf("UPDATE workspaces SET %s WHERE id = $%d AND deleted_at IS NULL", strings.Join(wsSets, ", "), argIdx)
			if _, err := tx.ExecContext(txCtx, q, wsArgs...); err != nil {
				return err
			}
		}

		// Ensure workspace_quotas row exists, then apply partial updates.
		if _, err := tx.ExecContext(txCtx, `
			INSERT INTO workspace_quotas (workspace_id, updated_by, updated_at)
			VALUES ($1, $2, NOW())
			ON CONFLICT (workspace_id) DO NOTHING
		`, workspaceID, actorLabel); err != nil {
			return err
		}

		qSets := make([]string, 0, 12)
		qArgs := make([]any, 0, 14)
		qi := 1
		addOpt := func(col string, present bool, val any) {
			if !present {
				return
			}
			qSets = append(qSets, fmt.Sprintf("%s = $%d", col, qi))
			qArgs = append(qArgs, val)
			qi++
		}
		addOpt("max_users", req.MaxUsers.Present, req.MaxUsers.Value)
		addOpt("max_agents", req.MaxAgents.Present, req.MaxAgents.Value)
		addOpt("max_projects", req.MaxProjects.Present, req.MaxProjects.Value)
		addOpt("max_total_projects", req.MaxTotalProjects.Present, req.MaxTotalProjects.Value)
		addOpt("max_storage_bytes", req.MaxStorageBytes.Present, req.MaxStorageBytes.Value)
		addOpt("max_tasks", req.MaxTasks.Present, req.MaxTasks.Value)
		addOpt("max_docs", req.MaxDocs.Present, req.MaxDocs.Value)
		addOpt("max_memories", req.MaxMemories.Present, req.MaxMemories.Value)
		if req.ReadOnlyMode != nil {
			addOpt("read_only_mode", true, *req.ReadOnlyMode)
		}
		addOpt("read_only_reason", req.ReadOnlyReason.Present, req.ReadOnlyReason.Value)
		addOpt("expires_at", req.ExpiresAt.Present, req.ExpiresAt.Value)

		if len(qSets) > 0 {
			qSets = append(qSets, fmt.Sprintf("updated_by = $%d", qi), "updated_at = NOW()")
			qArgs = append(qArgs, actorLabel, workspaceID)
			q := fmt.Sprintf("UPDATE workspace_quotas SET %s WHERE workspace_id = $%d", strings.Join(qSets, ", "), qi+1)
			if _, err := tx.ExecContext(txCtx, q, qArgs...); err != nil {
				return err
			}
		}

		if req.MaxOwnedWorkspaces.Present {
			if _, err := tx.ExecContext(txCtx, `
				INSERT INTO user_quotas (user_id, max_owned_workspaces, updated_by, updated_at)
				VALUES ($1, $2, $3, NOW())
				ON CONFLICT (user_id) DO UPDATE
					SET max_owned_workspaces = EXCLUDED.max_owned_workspaces,
					    updated_by = EXCLUDED.updated_by,
					    updated_at = NOW()
			`, wsRow.OwnerID, req.MaxOwnedWorkspaces.Value, actorLabel); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *QuotaRepo) ListAdminWorkspaces(ctx context.Context, filter domain.AdminWorkspaceFilter) ([]domain.AdminWorkspaceSummary, int, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	conds := []string{"w.deleted_at IS NULL"}
	args := make([]any, 0, 8)
	idx := 1

	if p := strings.TrimSpace(filter.PlanID); p != "" {
		conds = append(conds, fmt.Sprintf("COALESCE(w.billing_plan_id, '') = $%d", idx))
		args = append(args, p)
		idx++
	}
	if filter.OwnerID != nil && *filter.OwnerID != uuid.Nil {
		conds = append(conds, fmt.Sprintf("w.owner_id = $%d", idx))
		args = append(args, *filter.OwnerID)
		idx++
	}
	if filter.ReadOnlyMode != nil {
		conds = append(conds, fmt.Sprintf("COALESCE(wq.read_only_mode, FALSE) = $%d", idx))
		args = append(args, *filter.ReadOnlyMode)
		idx++
	}
	if filter.ExpiresBefore != nil {
		conds = append(conds, fmt.Sprintf("wq.expires_at IS NOT NULL AND wq.expires_at <= $%d", idx))
		args = append(args, *filter.ExpiresBefore)
		idx++
	}
	if s := strings.TrimSpace(filter.Search); s != "" {
		conds = append(conds, fmt.Sprintf("(w.name ILIKE $%d OR w.slug ILIKE $%d)", idx, idx))
		args = append(args, "%"+s+"%")
		idx++
	}

	where := strings.Join(conds, " AND ")

	db := r.sysDB()
	var total int
	countQ := `
		SELECT COUNT(*)
		FROM workspaces w
		LEFT JOIN workspace_quotas wq ON wq.workspace_id = w.id
		WHERE ` + where
	if err := db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, err
	}

	listArgs := append(append([]any{}, args...), limit, offset)
	listQ := fmt.Sprintf(`
		SELECT
			w.id,
			w.name,
			w.slug,
			w.owner_id,
			COALESCE(w.billing_plan_id, '') AS billing_plan_id,
			COALESCE(w.billing_customer_id, '') AS billing_customer_id,
			w.created_at,
			COALESCE(wq.last_activity_at, w.updated_at, w.created_at) AS last_activity_at,
			COALESCE(wq.read_only_mode, FALSE) AS read_only_mode,
			wq.read_only_reason,
			wq.expires_at,
			u.casdoor_user_id AS owner_casdoor_user_id,
			u.email AS owner_email
		FROM workspaces w
		LEFT JOIN workspace_quotas wq ON wq.workspace_id = w.id
		LEFT JOIN users u ON u.id = w.owner_id
		WHERE %s
		ORDER BY w.created_at DESC
		LIMIT $%d OFFSET $%d
	`, where, idx, idx+1)

	var rows []struct {
		ID                 uuid.UUID  `db:"id"`
		Name               string     `db:"name"`
		Slug               string     `db:"slug"`
		OwnerID            uuid.UUID  `db:"owner_id"`
		BillingPlanID      string     `db:"billing_plan_id"`
		BillingCustomerID  string     `db:"billing_customer_id"`
		CreatedAt          time.Time  `db:"created_at"`
		LastActivityAt     time.Time  `db:"last_activity_at"`
		ReadOnlyMode       bool       `db:"read_only_mode"`
		ReadOnlyReason     *string    `db:"read_only_reason"`
		ExpiresAt          *time.Time `db:"expires_at"`
		OwnerCasdoorUserID *string    `db:"owner_casdoor_user_id"`
		OwnerEmail         *string    `db:"owner_email"`
	}
	if err := db.SelectContext(ctx, &rows, listQ, listArgs...); err != nil {
		return nil, 0, err
	}

	out := make([]domain.AdminWorkspaceSummary, len(rows))
	ownerIDSet := make(map[uuid.UUID]struct{}, len(rows))
	ownerIDs := make([]uuid.UUID, 0, len(rows))
	for i, row := range rows {
		identities := make([]domain.OwnerIdentity, 0, 2)
		if row.OwnerCasdoorUserID != nil && *row.OwnerCasdoorUserID != "" {
			id := domain.OwnerIdentity{
				Issuer:  "casdoor",
				Subject: *row.OwnerCasdoorUserID,
			}
			if row.OwnerEmail != nil {
				id.Email = *row.OwnerEmail
			}
			identities = append(identities, id)
		}
		out[i] = domain.AdminWorkspaceSummary{
			ID:                row.ID,
			Name:              row.Name,
			Slug:              row.Slug,
			OwnerID:           row.OwnerID,
			BillingPlanID:     row.BillingPlanID,
			BillingCustomerID: row.BillingCustomerID,
			CreatedAt:         row.CreatedAt,
			LastActivityAt:    row.LastActivityAt,
			ReadOnlyMode:      row.ReadOnlyMode,
			ReadOnlyReason:    row.ReadOnlyReason,
			ExpiresAt:         row.ExpiresAt,
			OwnerIdentities:   identities,
		}
		if _, seen := ownerIDSet[row.OwnerID]; !seen && row.OwnerID != uuid.Nil {
			ownerIDSet[row.OwnerID] = struct{}{}
			ownerIDs = append(ownerIDs, row.OwnerID)
		}
	}

	if len(ownerIDs) > 0 {
		extraIdentities, err := r.loadUserIdentities(ctx, ownerIDs)
		if err != nil {
			return nil, 0, err
		}
		if len(extraIdentities) > 0 {
			for i := range out {
				seen := make(map[string]bool, len(out[i].OwnerIdentities))
				for _, existing := range out[i].OwnerIdentities {
					seen[existing.Issuer+"\x00"+existing.Subject] = true
				}
				for _, extra := range extraIdentities[out[i].OwnerID] {
					k := extra.Issuer + "\x00" + extra.Subject
					if seen[k] {
						continue
					}
					seen[k] = true
					out[i].OwnerIdentities = append(out[i].OwnerIdentities, extra)
				}
			}
		}
	}

	return out, total, nil
}

// loadUserIdentities optionally enriches owner_identities from user_identities
// when that table exists (added by PR1 migration 20261225010_user_identities.sql),
// preserving exact issuer, subject, and email_at_login values.
func (r *QuotaRepo) loadUserIdentities(ctx context.Context, ownerIDs []uuid.UUID) (map[uuid.UUID][]domain.OwnerIdentity, error) {
	db := r.sysDB()
	var exists bool
	if err := db.GetContext(ctx, &exists, `SELECT to_regclass('public.user_identities') IS NOT NULL`); err != nil || !exists {
		return nil, err
	}
	var cols []string
	if err := db.SelectContext(ctx, &cols, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'user_identities'
	`); err != nil {
		return nil, err
	}
	colSet := make(map[string]bool, len(cols))
	for _, c := range cols {
		colSet[c] = true
	}
	if !colSet["user_id"] || !colSet["issuer"] || !colSet["subject"] {
		return nil, nil
	}
	emailExpr := "''"
	if colSet["email_at_login"] {
		emailExpr = "COALESCE(email_at_login, '')"
	}
	q := fmt.Sprintf(`
		SELECT user_id, issuer, subject, %s AS email
		FROM user_identities
		WHERE user_id = ANY($1)
	`, emailExpr)
	var rows []struct {
		UserID  uuid.UUID `db:"user_id"`
		Issuer  string    `db:"issuer"`
		Subject string    `db:"subject"`
		Email   string    `db:"email"`
	}
	if err := db.SelectContext(ctx, &rows, q, pq.Array(ownerIDs)); err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID][]domain.OwnerIdentity)
	for _, row := range rows {
		out[row.UserID] = append(out[row.UserID], domain.OwnerIdentity{
			Issuer:  row.Issuer,
			Subject: row.Subject,
			Email:   row.Email,
		})
	}
	return out, nil
}
