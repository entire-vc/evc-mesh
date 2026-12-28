package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

// WorkspaceMemberRepo implements repository.WorkspaceMemberRepository with PostgreSQL.
type WorkspaceMemberRepo struct {
	db *sqlx.DB
}

// NewWorkspaceMemberRepo creates a new WorkspaceMemberRepo.
func NewWorkspaceMemberRepo(db *sqlx.DB) *WorkspaceMemberRepo {
	return &WorkspaceMemberRepo{db: db}
}

func (r *WorkspaceMemberRepo) Create(ctx context.Context, member *domain.WorkspaceMember) error {
	const q = `
		INSERT INTO workspace_members (id, workspace_id, user_id, role, invited_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING capabilities, responsibility_zone, availability
	`
	return withMembershipTx(ctx, r.db, member.WorkspaceID, func(ctx context.Context, tx *sqlx.Tx) error {
		return tx.QueryRowxContext(ctx, q,
			member.ID, member.WorkspaceID, member.UserID,
			member.Role, member.InvitedBy, member.CreatedAt, member.UpdatedAt,
		).Scan(&member.Capabilities, &member.ResponsibilityZone, &member.Availability)
	})
}

func (r *WorkspaceMemberRepo) GetByWorkspaceAndUser(ctx context.Context, workspaceID, userID uuid.UUID) (*domain.WorkspaceMember, error) {
	const q = `SELECT id, workspace_id, user_id, role, invited_by, capabilities, responsibility_zone, availability, created_at, updated_at FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`
	var member domain.WorkspaceMember
	if err := workspaceGet(ctx, r.db, workspaceID, &member, q, workspaceID, userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &member, nil
}

// GetRole returns the workspace_role for a specific workspace + user combination.
// Returns an error (sql.ErrNoRows wrapped) if the membership does not exist —
// including when it exists but the workspace itself has been (soft-)deleted.
// A deleted workspace is not a workspace anyone still has a role in: this is
// the central role lookup RequirePermission/rbac(), MemoryHandler.
// workspaceAllowed and every other caller share, so joining the deleted_at
// check in here closes the "existing member keeps full API access to a
// workspace after it's been deleted" gap in every one of them at once,
// rather than needing the same fix repeated at each call site.
func (r *WorkspaceMemberRepo) GetRole(ctx context.Context, workspaceID, userID uuid.UUID) (string, error) {
	const q = `
		SELECT wm.role
		FROM workspace_members wm
		JOIN workspaces w ON w.id = wm.workspace_id
		WHERE wm.workspace_id = $1 AND wm.user_id = $2 AND w.deleted_at IS NULL
	`
	var role string
	if err := workspaceGet(ctx, r.db, workspaceID, &role, q, workspaceID, userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("user is not a member of this workspace: %w", sql.ErrNoRows)
		}
		return "", fmt.Errorf("GetRole: %w", err)
	}
	return role, nil
}

// workspaceMemberRow is a flat DB scan struct for the JOIN query.
type workspaceMemberRow struct {
	ID           uuid.UUID       `db:"id"`
	WorkspaceID  uuid.UUID       `db:"workspace_id"`
	UserID       uuid.UUID       `db:"user_id"`
	Role         string          `db:"role"`
	InvitedBy    *uuid.UUID      `db:"invited_by"`
	Capabilities json.RawMessage `db:"capabilities"`
	Zone         string          `db:"responsibility_zone"`
	Availability string          `db:"availability"`
	CreatedAt    time.Time       `db:"created_at"`
	UpdatedAt    time.Time       `db:"updated_at"`
	UserIDJoin   uuid.UUID       `db:"u_id"`
	UserEmail    string          `db:"u_email"`
	UserName     string          `db:"u_display_name"`
	UserUsername string          `db:"u_username"`
	UserAvatar   string          `db:"u_avatar_url"`
}

// List returns all workspace members with their user details.
func (r *WorkspaceMemberRepo) List(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceMemberWithUser, error) {
	const q = `
		SELECT
			wm.id, wm.workspace_id, wm.user_id, wm.role, wm.invited_by, wm.created_at, wm.updated_at,
			wm.capabilities, wm.responsibility_zone, wm.availability,
			u.id AS u_id, u.email AS u_email, u.display_name AS u_display_name,
			COALESCE(u.username, '') AS u_username, COALESCE(u.avatar_url, '') AS u_avatar_url
		FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		WHERE wm.workspace_id = $1
		ORDER BY wm.created_at
	`
	var rows []workspaceMemberRow
	if err := workspaceSelect(ctx, r.db, workspaceID, &rows, q, workspaceID); err != nil {
		return nil, err
	}

	result := make([]domain.WorkspaceMemberWithUser, len(rows))
	for i, row := range rows {
		result[i] = domain.WorkspaceMemberWithUser{
			WorkspaceMember: domain.WorkspaceMember{
				ID:                 row.ID,
				WorkspaceID:        row.WorkspaceID,
				UserID:             row.UserID,
				Role:               row.Role,
				InvitedBy:          row.InvitedBy,
				CreatedAt:          row.CreatedAt,
				UpdatedAt:          row.UpdatedAt,
				Capabilities:       row.Capabilities,
				ResponsibilityZone: row.Zone,
				Availability:       row.Availability,
			},
			User: domain.UserBrief{
				ID:        row.UserIDJoin,
				Email:     row.UserEmail,
				Name:      row.UserName,
				Username:  row.UserUsername,
				AvatarURL: row.UserAvatar,
			},
		}
	}
	return result, nil
}

// UpdateRole changes the role for a given workspace + user.
func (r *WorkspaceMemberRepo) UpdateRole(ctx context.Context, workspaceID, userID uuid.UUID, role string) error {
	const q = `UPDATE workspace_members SET role = $3, updated_at = $4 WHERE workspace_id = $1 AND user_id = $2`
	_, err := workspaceExec(ctx, r.db, workspaceID, q, workspaceID, userID, role, time.Now())
	return err
}

// UpdateProfile applies a partial team-profile update to one membership: a nil
// field keeps the stored value. Returns false when there is no such membership.
func (r *WorkspaceMemberRepo) UpdateProfile(ctx context.Context, workspaceID, userID uuid.UUID, upd domain.MemberProfileUpdate) (bool, error) {
	const q = `
		UPDATE workspace_members SET
			capabilities        = COALESCE($3::jsonb, capabilities),
			responsibility_zone = COALESCE($4, responsibility_zone),
			availability        = COALESCE($5, availability),
			updated_at          = $6
		WHERE workspace_id = $1 AND user_id = $2
	`
	var caps any
	if upd.Capabilities != nil {
		caps = string(upd.Capabilities)
	}
	res, err := workspaceExec(ctx, r.db, workspaceID, q, workspaceID, userID, caps, upd.ResponsibilityZone, upd.Availability, time.Now())
	if err != nil {
		return false, fmt.Errorf("update workspace member profile: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("update workspace member profile: %w", err)
	}
	return n > 0, nil
}

// Delete removes the workspace membership for the given user.
func (r *WorkspaceMemberRepo) Delete(ctx context.Context, workspaceID, userID uuid.UUID) error {
	const q = `DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`
	_, err := workspaceExec(ctx, r.db, workspaceID, q, workspaceID, userID)
	return err
}

// CountOwners returns the number of members with the "owner" role in the workspace.
func (r *WorkspaceMemberRepo) CountOwners(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	const q = `SELECT COUNT(*) FROM workspace_members WHERE workspace_id = $1 AND role = 'owner'`
	var count int
	if err := workspaceGet(ctx, r.db, workspaceID, &count, q, workspaceID); err != nil {
		return 0, err
	}
	return count, nil
}

// workspaceMemberWithProjectsRow is the flat DB scan struct for ListWithProjects.
type workspaceMemberWithProjectsRow struct {
	workspaceMemberRow
	ProjectNames json.RawMessage `db:"project_names"`
}

// ListWithProjects returns all workspace members with their project affiliations.
func (r *WorkspaceMemberRepo) ListWithProjects(ctx context.Context, workspaceID uuid.UUID) ([]repository.HumanWithProjects, error) {
	const q = `
		SELECT
			wm.id, wm.workspace_id, wm.user_id, wm.role, wm.invited_by, wm.created_at, wm.updated_at,
			wm.capabilities, wm.responsibility_zone, wm.availability,
			u.id AS u_id, u.email AS u_email, u.display_name AS u_display_name,
			COALESCE(u.username, '') AS u_username, COALESCE(u.avatar_url, '') AS u_avatar_url,
			COALESCE(
			    json_agg(DISTINCT p.name) FILTER (WHERE p.id IS NOT NULL),
			    '[]'::json
			) AS project_names
		FROM workspace_members wm
		JOIN users u ON u.id = wm.user_id
		LEFT JOIN project_members pm ON pm.user_id = wm.user_id
		LEFT JOIN projects p ON p.id = pm.project_id AND p.workspace_id = $1 AND p.deleted_at IS NULL
		WHERE wm.workspace_id = $1
		GROUP BY wm.id, wm.workspace_id, wm.user_id, wm.role, wm.invited_by, wm.created_at, wm.updated_at,
		         wm.capabilities, wm.responsibility_zone, wm.availability,
		         u.id, u.email, u.display_name, u.username, u.avatar_url
		ORDER BY wm.created_at
	`
	var rows []workspaceMemberWithProjectsRow
	if err := workspaceSelect(ctx, r.db, workspaceID, &rows, q, workspaceID); err != nil {
		return nil, fmt.Errorf("list workspace members with projects: %w", err)
	}

	result := make([]repository.HumanWithProjects, len(rows))
	for i, row := range rows {
		var projects []string
		if len(row.ProjectNames) > 0 {
			_ = json.Unmarshal(row.ProjectNames, &projects)
		}
		result[i] = repository.HumanWithProjects{
			WorkspaceMemberWithUser: domain.WorkspaceMemberWithUser{
				WorkspaceMember: domain.WorkspaceMember{
					ID:                 row.ID,
					WorkspaceID:        row.WorkspaceID,
					UserID:             row.UserID,
					Role:               row.Role,
					InvitedBy:          row.InvitedBy,
					CreatedAt:          row.CreatedAt,
					UpdatedAt:          row.UpdatedAt,
					Capabilities:       row.Capabilities,
					ResponsibilityZone: row.Zone,
					Availability:       row.Availability,
				},
				User: domain.UserBrief{
					ID:        row.UserIDJoin,
					Email:     row.UserEmail,
					Name:      row.UserName,
					Username:  row.UserUsername,
					AvatarURL: row.UserAvatar,
				},
			},
			Projects: projects,
		}
	}
	return result, nil
}
