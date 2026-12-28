package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Read-only audit of Chat with Agent for QA (E6 setup). Everything
// here is a SELECT; no row, token or lease is touched, and no message body,
// attachment key/name or tool label is returned: ids, states, deadlines and
// counts only.
//
// Access: a signed-in human who is owner or admin of the workspace in the
// path. A member, a viewer, an agent key, an OAuth connector or a chat-session
// token is refused with 403, and so is an admin of another workspace — the
// workspace in the path is the only tenant a query can reach, every statement
// carries it as an explicit predicate.

const (
	chatAuditTurnLimit    = 50
	chatAuditMessageLimit = 200
	chatAuditEventLimit   = 500
	// ChatAuditMemoryMaxLimit caps one page of memory-write rows.
	ChatAuditMemoryMaxLimit = repository.ChatAuditMemoryMaxLimit
)

type ChatAuditRepo struct{ db *sqlx.DB }

var _ repository.ChatAuditRepository = (*ChatAuditRepo)(nil)

func NewChatAuditRepo(db *sqlx.DB) *ChatAuditRepo { return &ChatAuditRepo{db: db} }

// authorize returns nil for a human owner/admin of ws.
func (r *ChatAuditRepo) authorize(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID) error {
	if actor.Connector || actor.AgentID != uuid.Nil || actor.UserID == uuid.Nil {
		return apierror.ForbiddenWithDetails("chat audit is for signed-in workspace admins", "user_only")
	}
	// Same rule as the workspace middleware: the owner_id of the workspace counts
	// as owner even when no workspace_members row exists.
	var role string
	err := workspaceGet(ctx, r.db, ws, &role, `SELECT CASE WHEN w.owner_id = $2 THEN 'owner' ELSE COALESCE(m.role::text, '') END
		FROM workspaces w
		LEFT JOIN workspace_members m ON m.workspace_id = w.id AND m.user_id = $2
		WHERE w.id = $1`, ws, actor.UserID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && role != "owner" && role != "admin") {
		return apierror.ForbiddenWithDetails("chat audit needs workspace admin", "admin_only")
	}
	return err
}

type ChatAuditTurn = repository.ChatAuditTurn

type ChatAuditMessage = repository.ChatAuditMessage

type ChatAuditCommand = repository.ChatAuditCommand

type ChatAuditSessionToken = repository.ChatAuditSessionToken

type ChatAuditKindCount = repository.ChatAuditKindCount

type ChatThreadAudit = repository.ChatThreadAudit

// runtimeAuditKeys are the only keys of thread.runtime that leave the server:
// process addressing, nothing that carries content.
var runtimeAuditKeys = []string{"runner_id", "harness", "profile", "session_id"}

type chatThreadHead struct {
	ProjectID uuid.UUID       `db:"project_id"`
	AgentID   uuid.UUID       `db:"agent_id"`
	UserID    uuid.UUID       `db:"user_id"`
	Epoch     int64           `db:"execution_epoch"`
	Deleted   bool            `db:"deleted"`
	Runtime   json.RawMessage `db:"runtime"`
}

// ThreadAudit returns the process/session/stop/expiry picture of one thread.
func (r *ChatAuditRepo) ThreadAudit(ctx context.Context, actor UserRuntimeActor, ws, thread uuid.UUID) (*ChatThreadAudit, error) {
	if err := r.authorize(ctx, actor, ws); err != nil {
		return nil, err
	}
	var head chatThreadHead
	err := r.db.GetContext(ctx, &head, `SELECT project_id, agent_id, user_id, execution_epoch,
			(deleted_at IS NOT NULL) AS deleted, runtime
		FROM ext_agent_chat_threads WHERE id = $1 AND workspace_id = $2`, thread, ws)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apierror.NotFound("chat thread")
	}
	if err != nil {
		return nil, err
	}
	out := &ChatThreadAudit{ThreadID: thread, ProjectID: head.ProjectID, AgentID: head.AgentID, UserID: head.UserID,
		ExecutionEpoch: head.Epoch, Deleted: head.Deleted, Runtime: pickRuntime(head.Runtime),
		Turns: []ChatAuditTurn{}, Messages: []ChatAuditMessage{}, EventKinds: []ChatAuditKindCount{},
		Commands: []ChatAuditCommand{}, SessionTokens: []ChatAuditSessionToken{}, StoppedSession: []uuid.UUID{}}

	if err := r.db.SelectContext(ctx, &out.Turns, `SELECT id, state, runner_id, attempt, execution_epoch, session_id,
			lease_until, COALESCE(lease_until > now(), false) AS lease_live, expires_at, first_claimed_at,
			started_at, finished_at, cancel_requested, cancel_requested_at, stop_reason, error_code,
			last_seq, terminal_seq, model, created_at
		FROM ext_agent_chat_turns WHERE thread_id = $1 AND workspace_id = $2
		ORDER BY created_at DESC, id DESC LIMIT $3`, thread, ws, chatAuditTurnLimit); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.Messages, `SELECT id, role, status, turn_id, error_code, truncated,
			char_length(body) AS body_length, created_at
		FROM ext_agent_chat_messages WHERE thread_id = $1 AND workspace_id = $2
		ORDER BY created_at DESC, id DESC LIMIT $3`, thread, ws, chatAuditMessageLimit); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.EventKinds, `SELECT te.kind, count(*)::int AS count
		FROM ext_agent_chat_tool_events te
		JOIN ext_agent_chat_turns tr ON tr.id = te.turn_id AND tr.workspace_id = te.workspace_id
		WHERE tr.thread_id = $1 AND tr.workspace_id = $2 GROUP BY te.kind ORDER BY te.kind`, thread, ws); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.Commands, `SELECT id, kind, runner_id, session_id, state, attempts, created_at, expires_at
		FROM ext_agent_chat_commands WHERE thread_id = $1 AND workspace_id = $2
		ORDER BY created_at DESC, id DESC LIMIT 50`, thread, ws); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.SessionTokens, `SELECT chat_session_id, runner_id, execution_epoch, issued_at, expires_at,
			revoked_at, revoked_reason, (revoked_at IS NULL AND expires_at > now()) AS live
		FROM chat_session_tokens WHERE chat_thread_id = $1 AND workspace_id = $2
		ORDER BY issued_at DESC LIMIT 50`, thread, ws); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.StoppedSession, `SELECT st.chat_session_id FROM chat_session_stops st
		WHERE st.chat_session_id IN (SELECT chat_session_id FROM chat_session_tokens
				WHERE chat_thread_id = $1 AND workspace_id = $2)
			-- the runner path uses the turn id as chat_session_id, and a Stop that
			-- arrives before the first token leaves a tombstone with no token row
			OR st.chat_session_id IN (SELECT id FROM ext_agent_chat_turns
				WHERE thread_id = $1 AND workspace_id = $2)
		ORDER BY st.stopped_at DESC`, thread, ws); err != nil {
		return nil, err
	}
	if err := r.db.GetContext(ctx, &out.LiveSessions, `SELECT count(*)::int FROM ext_agent_chat_turns
		WHERE agent_id = $1 AND workspace_id = $2 AND state IN ('claimed', 'streaming')`, head.AgentID, ws); err != nil {
		return nil, err
	}
	return out, nil
}

func pickRuntime(raw json.RawMessage) map[string]any {
	out := map[string]any{}
	var all map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &all) != nil {
		return out
	}
	for _, k := range runtimeAuditKeys {
		if v, ok := all[k]; ok {
			out[k] = v
		}
	}
	return out
}

type ChatAgentSessions = repository.ChatAgentSessions

type ChatAuditRunner = repository.ChatAuditRunner

type ChatAuditTurnRef = repository.ChatAuditTurnRef

// AgentSessions counts the live chat sessions of one agent and lists them.
func (r *ChatAuditRepo) AgentSessions(ctx context.Context, actor UserRuntimeActor, ws, agent uuid.UUID) (*ChatAgentSessions, error) {
	if err := r.authorize(ctx, actor, ws); err != nil {
		return nil, err
	}
	out := &ChatAgentSessions{AgentID: agent, Runners: []ChatAuditRunner{}, ActiveTurns: []ChatAuditTurnRef{}}
	err := r.db.GetContext(ctx, &out.MaxConcurrent,
		`SELECT max_concurrent_tasks FROM agents WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL`, agent, ws)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apierror.NotFound("agent")
	}
	if err != nil {
		return nil, err
	}
	err = r.db.QueryRowxContext(ctx, `SELECT
			count(*) FILTER (WHERE state = 'claimed')::int,
			count(*) FILTER (WHERE state = 'streaming')::int,
			count(*) FILTER (WHERE state = 'queued')::int,
			count(*) FILTER (WHERE state IN ('claimed', 'streaming') AND lease_until <= now())::int,
			min(expires_at) FILTER (WHERE state = 'queued'),
			min(lease_until) FILTER (WHERE state IN ('claimed', 'streaming'))
		FROM ext_agent_chat_turns WHERE agent_id = $1 AND workspace_id = $2
			AND state IN ('queued', 'claimed', 'streaming')`, agent, ws).
		Scan(&out.ClaimedTurns, &out.StreamingTurns, &out.QueuedTurns, &out.LeaseLapsed, &out.NextExpiryAt, &out.NextLeaseEndAt)
	if err != nil {
		return nil, err
	}
	if err := r.db.GetContext(ctx, &out.LiveTokens, `SELECT count(*)::int FROM chat_session_tokens
		WHERE agent_id = $1 AND workspace_id = $2 AND revoked_at IS NULL AND expires_at > now()`, agent, ws); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.Runners, `SELECT id, name, created_at, last_seen_at, revoked_at
		FROM ext_agent_chat_runners WHERE agent_id = $1 AND workspace_id = $2 ORDER BY created_at, id`, agent, ws); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.ActiveTurns, `SELECT id AS turn_id, thread_id, state, runner_id, lease_until
		FROM ext_agent_chat_turns WHERE agent_id = $1 AND workspace_id = $2 AND state IN ('claimed', 'streaming')
		ORDER BY created_at, id LIMIT 100`, agent, ws); err != nil {
		return nil, err
	}
	return out, nil
}

type ChatMemoryWrite = repository.ChatMemoryWrite

// ChatAttributionDerived marks attribution inferred from the session window.
const ChatAttributionDerived = repository.ChatAttributionDerived

// MemoryWrites lists chat-session memory writes, newest first, optionally of one
// thread. Neither memory content nor key is returned: scope, version and ids only.
func (r *ChatAuditRepo) MemoryWrites(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID, thread *uuid.UUID, limit int) ([]ChatMemoryWrite, error) {
	if err := r.authorize(ctx, actor, ws); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > ChatAuditMemoryMaxLimit {
		limit = ChatAuditMemoryMaxLimit
	}
	if thread != nil {
		var exists bool
		if err := r.db.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM ext_agent_chat_threads
			WHERE id = $1 AND workspace_id = $2)`, *thread, ws); err != nil {
			return nil, err
		}
		if !exists {
			return nil, apierror.NotFound("chat thread")
		}
	}
	rows := []ChatMemoryWrite{}
	err := r.db.SelectContext(ctx, &rows, `SELECT mr.id AS revision_id, mr.memory_id, mr.version, mr.action,
			m.scope, m.project_id, (mr.reason IS NOT NULL) AS has_reason,
			mr.actor_agent_id, mr.created_at AS written_at,
			s.chat_thread_id, s.chat_session_id, s.user_id AS initiated_by_user_id, t.id AS turn_id
		FROM memory_revisions mr
		LEFT JOIN memories m ON m.id = mr.memory_id AND m.workspace_id = $1
		JOIN LATERAL (SELECT st.chat_thread_id, st.chat_session_id, st.user_id
			FROM chat_session_tokens st
			WHERE st.workspace_id = $1 AND st.agent_id = mr.actor_agent_id
				AND st.issued_at <= mr.created_at
				AND mr.created_at <= LEAST(st.revoked_at, st.expires_at)
			ORDER BY st.issued_at DESC LIMIT 1) s ON true
		LEFT JOIN LATERAL (SELECT tr.id FROM ext_agent_chat_turns tr
			WHERE tr.thread_id = s.chat_thread_id AND tr.workspace_id = $1
				AND tr.started_at <= mr.created_at
				AND (tr.finished_at IS NULL OR mr.created_at <= tr.finished_at)
			ORDER BY tr.started_at DESC LIMIT 1) t ON true
		WHERE mr.workspace_id = $1 AND ($2::uuid IS NULL OR s.chat_thread_id = $2)
		ORDER BY mr.created_at DESC, mr.id DESC LIMIT $3`, ws, thread, limit)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].Attribution = ChatAttributionDerived
	}
	return rows, nil
}

type ChatAuditEvent = repository.ChatAuditEvent

type ChatAuditAttachment = repository.ChatAuditAttachment

type ChatThreadEvents = repository.ChatThreadEvents

// ThreadEvents lists extension-event metadata of a thread: tool events and
// attachments, no body, label, key or file name.
func (r *ChatAuditRepo) ThreadEvents(ctx context.Context, actor UserRuntimeActor, ws, thread uuid.UUID) (*ChatThreadEvents, error) {
	if err := r.authorize(ctx, actor, ws); err != nil {
		return nil, err
	}
	var exists bool
	if err := r.db.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM ext_agent_chat_threads
		WHERE id = $1 AND workspace_id = $2)`, thread, ws); err != nil {
		return nil, err
	}
	if !exists {
		return nil, apierror.NotFound("chat thread")
	}
	out := &ChatThreadEvents{ThreadID: thread, Events: []ChatAuditEvent{}, Attachments: []ChatAuditAttachment{}}
	if err := r.db.SelectContext(ctx, &out.Events, `SELECT te.turn_id, te.seq, te.kind,
			char_length(te.label) AS label_length, te.created_at
		FROM ext_agent_chat_tool_events te
		JOIN ext_agent_chat_turns tr ON tr.id = te.turn_id AND tr.workspace_id = te.workspace_id
		WHERE tr.thread_id = $1 AND tr.workspace_id = $2
		ORDER BY te.created_at, te.turn_id, te.seq LIMIT $3`, thread, ws, chatAuditEventLimit); err != nil {
		return nil, err
	}
	if err := r.db.SelectContext(ctx, &out.Attachments, `SELECT id, message_id, mime, size,
			(uploaded_at IS NOT NULL) AS uploaded, created_at, uploaded_at
		FROM ext_agent_chat_attachments WHERE thread_id = $1 AND workspace_id = $2
		ORDER BY created_at, id LIMIT $3`, thread, ws, chatAuditEventLimit); err != nil {
		return nil, err
	}
	return out, nil
}
