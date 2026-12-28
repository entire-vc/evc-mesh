package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// ACPChatTurn returns a single committed snapshot. Reading the body and state
// in the same statement prevents the stream from finishing ahead of its text.
type ACPChatTurn = repository.ACPChatTurn

func (r *AgentChatRepo) ACPChatTurn(ctx context.Context, ws, project, user, thread, turn uuid.UUID) (*ACPChatTurn, error) {
	var snapshot ACPChatTurn
	err := r.db.GetContext(ctx, &snapshot, `SELECT tn.state, COALESCE(tn.stop_reason, '') AS stop_reason,
		COALESCE(m.body, '') AS body
		FROM ext_agent_chat_threads t
		JOIN ext_agent_chat_turns tn ON tn.workspace_id = t.workspace_id AND tn.thread_id = t.id
		LEFT JOIN ext_agent_chat_messages m ON m.workspace_id = tn.workspace_id AND m.id = tn.agent_message_id
		WHERE `+chatOwnThread+` AND t.id = $4 AND t.acp_read_only AND tn.id = $5`, ws, project, user, thread, turn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ChatThreadNotFound()
	}
	return &snapshot, err
}

// ACPChatHistory returns the next chronological page through the load boundary.
// It skips attachment metadata and runner internals.
func (r *AgentChatRepo) ACPChatHistory(ctx context.Context, ws, project, user, thread uuid.UUID, through time.Time, after *ChatMessage) ([]ChatMessage, error) {
	var afterAt *time.Time
	var afterID uuid.UUID
	if after != nil {
		afterAt, afterID = &after.CreatedAt, after.ID
	}
	var rows []chatMessageRow
	err := r.db.SelectContext(ctx, &rows, `SELECT `+chatMessageCols+`
		FROM ext_agent_chat_threads t
		JOIN ext_agent_chat_messages m ON m.workspace_id = t.workspace_id AND m.thread_id = t.id
		WHERE `+chatOwnThread+` AND t.id = $4 AND t.acp_read_only AND m.created_at <= $5
		  AND ($6::timestamptz IS NULL OR (m.created_at, m.id) > ($6, $7))
		ORDER BY m.created_at, m.id LIMIT 32`, ws, project, user, thread, through, afterAt, afterID)
	if err != nil {
		return nil, err
	}
	messages := make([]ChatMessage, 0, len(rows))
	for _, row := range rows {
		messages = append(messages, row.toMessage())
	}
	return messages, nil
}

// CheckACPToken checks live revocation and workspace membership while a stream
// is open. It doesn't retain the bearer or update last_used_at on every chunk.
func (r *AgentChatRepo) CheckACPToken(ctx context.Context, ws, user, token uuid.UUID) error {
	var active bool
	err := workspaceGet(ctx, r.db, ws, &active, `SELECT EXISTS (
		SELECT 1 FROM user_api_tokens pat
		JOIN users u ON u.id = pat.user_id
		JOIN workspaces w ON w.id = pat.workspace_id AND w.deleted_at IS NULL
		WHERE pat.workspace_id = $1 AND pat.user_id = $2 AND pat.id = $3
		  AND pat.revoked_at IS NULL AND pat.expires_at > now() AND u.is_active
		  AND (w.owner_id = pat.user_id OR EXISTS (
			SELECT 1 FROM workspace_members wm
			WHERE wm.workspace_id = pat.workspace_id AND wm.user_id = pat.user_id AND wm.role IS NOT NULL
		  ))
	)`, ws, user, token)
	if err != nil {
		return err
	}
	if !active {
		return apierror.Unauthorized("invalid or expired personal API token")
	}
	return nil
}
