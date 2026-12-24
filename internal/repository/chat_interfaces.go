package repository

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Error codes of the agent-chat user API (agent-chat-openapi).
const (
	ChatCodeThreadNotFound  = "thread_not_found"
	ChatCodeNotAllowed      = "chat_not_allowed"
	ChatCodeNotEnabled      = "chat_not_enabled"
	ChatCodeUserOnly        = "user_only"
	ChatCodeAgentNA         = "agent_not_available"
	ChatCodeTurnInProgress  = "turn_in_progress"
	ChatCodeEmptyMessage    = "empty_message"
	ChatCodeAttachmentNF    = "attachment_not_found"
	ChatCodeInvalidCursor   = "invalid_cursor"
	ChatCodeValidationError = "validation_failed"
)

// Limits of the thread and message API.
const (
	ChatTitleMax          = 120
	ChatAutoTitleRunes    = 60
	ChatBodyMax           = 20000
	ChatPageDefault       = 30
	ChatPageMax           = 100
	DefaultOfflineTurnTTL = 24 * time.Hour
)

// ChatThreadNotFound is the one answer for a stranger's thread, a deleted one
// and one that never existed: they must be identical on the wire.
func ChatThreadNotFound() *apierror.Error {
	return &apierror.Error{Code: http.StatusNotFound, ErrorCode: ChatCodeThreadNotFound, Message: "thread not found"}
}

// ChatWireRole maps stored DB roles to the wire role expected by clients.
func ChatWireRole(stored string) string {
	if stored == "agent" {
		return "assistant"
	}
	return stored
}

// ChatTurnRef is the TurnRef of the OpenAPI.
type ChatTurnRef struct {
	ID            uuid.UUID `json:"id"`
	State         string    `json:"state"`
	QueuePosition *int      `json:"queue_position,omitempty"`
	AgentOffline  bool      `json:"agent_offline,omitempty"`
}

// ChatThread is the Thread of the OpenAPI.
type ChatThread struct {
	ID            uuid.UUID    `json:"id"`
	ProjectID     uuid.UUID    `json:"project_id"`
	AgentID       uuid.UUID    `json:"agent_id"`
	Title         string       `json:"title"`
	TitleIsCustom bool         `json:"title_is_custom"`
	LastMessageAt *time.Time   `json:"last_message_at"`
	CreatedAt     time.Time    `json:"created_at"`
	SessionState  string       `json:"session_state"`
	ActiveTurn    *ChatTurnRef `json:"active_turn"`
	ACPReadOnly   bool         `json:"-"`
}

// ChatAttachmentView is the Attachment of the OpenAPI.
type ChatAttachmentView struct {
	ID          uuid.UUID `json:"id"`
	FileName    string    `json:"file_name"`
	Mime        string    `json:"mime"`
	Size        int64     `json:"size"`
	Width       *int      `json:"width"`
	Height      *int      `json:"height"`
	DownloadURL string    `json:"download_url,omitempty"`
}

// ChatMessage is the Message of the OpenAPI.
type ChatMessage struct {
	ID              uuid.UUID            `json:"id"`
	ThreadID        uuid.UUID            `json:"thread_id"`
	Role            string               `json:"role"`
	Body            string               `json:"body"`
	Status          string               `json:"status"`
	Truncated       bool                 `json:"truncated"`
	TurnID          *uuid.UUID           `json:"turn_id"`
	ErrorCode       *string              `json:"error_code"`
	ClientMessageID *string              `json:"client_message_id"`
	Attachments     []ChatAttachmentView `json:"attachments"`
	CreatedAt       time.Time            `json:"created_at"`
}

type ChatThreadPage struct {
	Items      []ChatThread `json:"items"`
	HasMore    bool         `json:"has_more"`
	NextCursor *string      `json:"next_cursor"`
}

type ChatMessagePage struct {
	Items      []ChatMessage `json:"items"`
	HasMore    bool          `json:"has_more"`
	NextCursor *string       `json:"next_cursor"`
	ActiveTurn *ChatTurnRef  `json:"active_turn"`
}

// ChatAccepted is the MessageAccepted of the OpenAPI.
type ChatAccepted struct {
	Message ChatMessage `json:"message"`
	Turn    ChatTurnRef `json:"turn"`
	AgentID uuid.UUID   `json:"-"`
}

// ChatStopResult is the StopResponse of the OpenAPI.
type ChatStopResult struct {
	Stopped bool         `json:"stopped"`
	Turn    *ChatTurnRef `json:"turn"`
}

// ChatWorkspaceSettings is the typed form of the agent-chat workspace integration config.
type ChatWorkspaceSettings struct {
	HistoryRetentionDays int `json:"history_retention_days"`
	MaxAttachmentMB      int `json:"max_attachment_mb"`
	SessionIdleMinutes   int `json:"session_idle_minutes"`
	OfflineExpiryHours   int `json:"offline_expiry_hours"`
}

// ChatProjectSettings is the typed form of the agent-chat project integration settings.
type ChatProjectSettings struct {
	Agents       []uuid.UUID `json:"agents"`
	AllowedRoles []string    `json:"allowed_roles"`
}

// Allows reports whether a project member with this role may use the chat.
func (s ChatProjectSettings) Allows(role string) bool {
	for _, r := range s.AllowedRoles {
		if r == role {
			return true
		}
	}
	return false
}

// HasAgent reports whether the agent is one of the project's chat agents.
func (s ChatProjectSettings) HasAgent(id uuid.UUID) bool {
	for _, a := range s.Agents {
		if a == id {
			return true
		}
	}
	return false
}

// ChatGate carries resolved workspace/project settings and effective role for chat access.
type ChatGate struct {
	WorkspaceID uuid.UUID
	Role        string
	Workspace   ChatWorkspaceSettings
	Project     ChatProjectSettings
}

// SendInput is the body of POST .../messages.
type SendInput struct {
	ClientMessageID string
	Body            string
	AttachmentIDs   []uuid.UUID
}

// ACPChatTurn is a committed snapshot of a read-only ACP chat turn.
type ACPChatTurn struct {
	State      string `db:"state"`
	StopReason string `db:"stop_reason"`
	Body       string `db:"body"`
}

// AgentChatRepository stores user/agent chat threads and messages.
type AgentChatRepository interface {
	Gate(ctx context.Context, actor UserRuntimeActor, project uuid.UUID) (*ChatGate, error)
	CreateThread(ctx context.Context, gate *ChatGate, project, user, agent uuid.UUID, title string) (*ChatThread, error)
	CreateACPThread(ctx context.Context, gate *ChatGate, project, user, agent uuid.UUID) (*ChatThread, error)
	GetThread(ctx context.Context, ws, project, user, thread uuid.UUID) (*ChatThread, error)
	ListThreads(ctx context.Context, ws, project, user, agent uuid.UUID, limit int, cursor string) (*ChatThreadPage, error)
	RenameThread(ctx context.Context, ws, project, user, thread uuid.UUID, title string) (*ChatThread, error)
	StopTurn(ctx context.Context, ws, project, user, thread uuid.UUID) (*ChatStopResult, error)
	StopTurnIfCurrent(ctx context.Context, ws, project, user, thread, expected uuid.UUID) (*ChatStopResult, error)
	ListMessages(ctx context.Context, ws, project, user, thread uuid.UUID, limit int, before string) (*ChatMessagePage, error)
	SendMessage(ctx context.Context, gate *ChatGate, project, user, thread uuid.UUID, in SendInput) (*ChatAccepted, error)
	ServedAgents(ctx context.Context, project uuid.UUID, agents []uuid.UUID) (map[uuid.UUID]bool, error)
	OwnThreadIDs(ctx context.Context, ws, project, user uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error)
	ACPChatTurn(ctx context.Context, ws, project, user, thread, turn uuid.UUID) (*ACPChatTurn, error)
	ACPChatHistory(ctx context.Context, ws, project, user, thread uuid.UUID, through time.Time, after *ChatMessage) ([]ChatMessage, error)
	CheckACPToken(ctx context.Context, ws, user, token uuid.UUID) error
}

// Presence values of a ChatAgent, as in the agent-chat OpenAPI.
const (
	ChatPresenceOnline  = "online"
	ChatPresenceOffline = "offline"
	ChatPresenceBusy    = "busy"
)

// ChatAgent is one row of GET /projects/{id}/chat/agents.
type ChatAgent struct {
	AgentID        uuid.UUID `json:"agent_id"`
	Name           string    `json:"name"`
	ColorToken     string    `json:"color_token"`
	Presence       string    `json:"presence"`
	ActiveSessions int       `json:"active_sessions"`
	QueueLength    int       `json:"queue_length"`
}

// ChatAgentPickerRepository lists chat agents available for a project.
type ChatAgentPickerRepository interface {
	List(ctx context.Context, actor UserRuntimeActor, project uuid.UUID) ([]ChatAgent, error)
}

// ChatAttachmentHardLimit is the upload ceiling (25 MiB).
const ChatAttachmentHardLimit int64 = 25 << 20

// ChatAttachment is one ext_agent_chat_attachments row.
type ChatAttachment struct {
	ID          uuid.UUID  `db:"id"`
	WorkspaceID uuid.UUID  `db:"workspace_id"`
	ThreadID    uuid.UUID  `db:"thread_id"`
	MessageID   *uuid.UUID `db:"message_id"`
	S3Key       string     `db:"s3_key"`
	FileName    string     `db:"file_name"`
	Mime        string     `db:"mime"`
	Size        int64      `db:"size"`
	Width       *int       `db:"width"`
	Height      *int       `db:"height"`
	UploadedAt  *time.Time `db:"uploaded_at"`
}

// ChatAttachmentRepository manages chat message attachment metadata.
type ChatAttachmentRepository interface {
	Create(ctx context.Context, actor UserRuntimeActor, project, thread uuid.UUID, fileName, mime string, size int64, width, height *int, keyFor func(ws, id uuid.UUID) string) (ChatAttachment, error)
	GetOwned(ctx context.Context, actor UserRuntimeActor, project, id uuid.UUID) (ChatAttachment, error)
	PendingInThread(ctx context.Context, ws, thread uuid.UUID, ids []uuid.UUID) ([]ChatAttachment, error)
	MarkUploaded(ctx context.Context, id uuid.UUID) error
}

// ChatAuditMemoryMaxLimit caps one page of memory-write rows.
const ChatAuditMemoryMaxLimit = 200

// ChatAttributionDerived marks attribution inferred from the session window.
const ChatAttributionDerived = "derived_from_session_window"

type ChatAuditTurn struct {
	ID              uuid.UUID  `json:"id" db:"id"`
	State           string     `json:"state" db:"state"`
	RunnerID        *uuid.UUID `json:"runner_id" db:"runner_id"`
	Attempt         int        `json:"attempt" db:"attempt"`
	ExecutionEpoch  *int64     `json:"execution_epoch" db:"execution_epoch"`
	SessionID       *string    `json:"session_id" db:"session_id"`
	LeaseUntil      *time.Time `json:"lease_until" db:"lease_until"`
	LeaseLive       bool       `json:"lease_live" db:"lease_live"`
	ExpiresAt       time.Time  `json:"expires_at" db:"expires_at"`
	FirstClaimedAt  *time.Time `json:"first_claimed_at" db:"first_claimed_at"`
	StartedAt       *time.Time `json:"started_at" db:"started_at"`
	FinishedAt      *time.Time `json:"finished_at" db:"finished_at"`
	CancelRequested bool       `json:"cancel_requested" db:"cancel_requested"`
	CancelAt        *time.Time `json:"cancel_requested_at" db:"cancel_requested_at"`
	StopReason      *string    `json:"stop_reason" db:"stop_reason"`
	ErrorCode       *string    `json:"error_code" db:"error_code"`
	LastSeq         int        `json:"last_seq" db:"last_seq"`
	TerminalSeq     *int       `json:"terminal_seq" db:"terminal_seq"`
	Model           *string    `json:"model" db:"model"`
	CreatedAt       time.Time  `json:"created_at" db:"created_at"`
}

type ChatAuditMessage struct {
	ID         uuid.UUID  `json:"id" db:"id"`
	Role       string     `json:"role" db:"role"`
	Status     string     `json:"status" db:"status"`
	TurnID     *uuid.UUID `json:"turn_id" db:"turn_id"`
	ErrorCode  *string    `json:"error_code" db:"error_code"`
	Truncated  bool       `json:"truncated" db:"truncated"`
	BodyLength int        `json:"body_length" db:"body_length"`
	CreatedAt  time.Time  `json:"created_at" db:"created_at"`
}

type ChatAuditCommand struct {
	ID        uuid.UUID  `json:"id" db:"id"`
	Kind      string     `json:"kind" db:"kind"`
	RunnerID  *uuid.UUID `json:"runner_id" db:"runner_id"`
	SessionID *string    `json:"session_id" db:"session_id"`
	State     string     `json:"state" db:"state"`
	Attempts  int        `json:"attempts" db:"attempts"`
	CreatedAt time.Time  `json:"created_at" db:"created_at"`
	ExpiresAt time.Time  `json:"expires_at" db:"expires_at"`
}

type ChatAuditSessionToken struct {
	ChatSessionID  uuid.UUID  `json:"chat_session_id" db:"chat_session_id"`
	RunnerID       string     `json:"runner_id" db:"runner_id"`
	ExecutionEpoch int64      `json:"execution_epoch" db:"execution_epoch"`
	IssuedAt       time.Time  `json:"issued_at" db:"issued_at"`
	ExpiresAt      time.Time  `json:"expires_at" db:"expires_at"`
	RevokedAt      *time.Time `json:"revoked_at" db:"revoked_at"`
	RevokedReason  *string    `json:"revoked_reason" db:"revoked_reason"`
	Live           bool       `json:"live" db:"live"`
}

type ChatAuditKindCount struct {
	Kind  string `json:"kind" db:"kind"`
	Count int    `json:"count" db:"count"`
}

type ChatThreadAudit struct {
	ThreadID       uuid.UUID               `json:"thread_id"`
	ProjectID      uuid.UUID               `json:"project_id"`
	AgentID        uuid.UUID               `json:"agent_id"`
	UserID         uuid.UUID               `json:"user_id"`
	ExecutionEpoch int64                   `json:"execution_epoch"`
	Deleted        bool                    `json:"deleted"`
	Runtime        map[string]any          `json:"runtime"`
	LiveSessions   int                     `json:"agent_live_sessions"`
	Turns          []ChatAuditTurn         `json:"turns"`
	Messages       []ChatAuditMessage      `json:"messages"`
	EventKinds     []ChatAuditKindCount    `json:"event_kinds"`
	Commands       []ChatAuditCommand      `json:"commands"`
	SessionTokens  []ChatAuditSessionToken `json:"session_tokens"`
	StoppedSession []uuid.UUID             `json:"stopped_sessions"`
}

type ChatAuditRunner struct {
	ID         uuid.UUID  `json:"id" db:"id"`
	Name       string     `json:"name" db:"name"`
	CreatedAt  time.Time  `json:"created_at" db:"created_at"`
	LastSeenAt *time.Time `json:"last_seen_at" db:"last_seen_at"`
	RevokedAt  *time.Time `json:"revoked_at" db:"revoked_at"`
}

type ChatAuditTurnRef struct {
	TurnID     uuid.UUID  `json:"turn_id" db:"turn_id"`
	ThreadID   uuid.UUID  `json:"thread_id" db:"thread_id"`
	State      string     `json:"state" db:"state"`
	RunnerID   *uuid.UUID `json:"runner_id" db:"runner_id"`
	LeaseUntil *time.Time `json:"lease_until" db:"lease_until"`
}

type ChatAgentSessions struct {
	AgentID        uuid.UUID          `json:"agent_id"`
	MaxConcurrent  int                `json:"max_concurrent_tasks"`
	ClaimedTurns   int                `json:"claimed_turns"`
	StreamingTurns int                `json:"streaming_turns"`
	QueuedTurns    int                `json:"queued_turns"`
	LeaseLapsed    int                `json:"lease_lapsed_turns"`
	LiveTokens     int                `json:"live_session_tokens"`
	Runners        []ChatAuditRunner  `json:"runners"`
	ActiveTurns    []ChatAuditTurnRef `json:"active_turns"`
	NextExpiryAt   *time.Time         `json:"next_queued_expiry_at"`
	NextLeaseEndAt *time.Time         `json:"next_lease_end_at"`
}

type ChatMemoryWrite struct {
	RevisionID    uuid.UUID  `json:"revision_id" db:"revision_id"`
	MemoryID      uuid.UUID  `json:"memory_id" db:"memory_id"`
	Version       int        `json:"version" db:"version"`
	Action        string     `json:"action" db:"action"`
	Scope         *string    `json:"scope" db:"scope"`
	ProjectID     *uuid.UUID `json:"project_id" db:"project_id"`
	HasReason     bool       `json:"has_reason" db:"has_reason"`
	ActorAgentID  uuid.UUID  `json:"actor_agent_id" db:"actor_agent_id"`
	WrittenAt     time.Time  `json:"written_at" db:"written_at"`
	ChatThreadID  uuid.UUID  `json:"chat_thread_id" db:"chat_thread_id"`
	ChatSessionID uuid.UUID  `json:"chat_session_id" db:"chat_session_id"`
	UserID        uuid.UUID  `json:"initiated_by_user_id" db:"initiated_by_user_id"`
	TurnID        *uuid.UUID `json:"turn_id" db:"turn_id"`
	Attribution   string     `json:"attribution" db:"-"`
}

type ChatAuditEvent struct {
	TurnID      uuid.UUID `json:"turn_id" db:"turn_id"`
	Seq         int       `json:"seq" db:"seq"`
	Kind        string    `json:"kind" db:"kind"`
	LabelLength int       `json:"label_length" db:"label_length"`
	CreatedAt   time.Time `json:"created_at" db:"created_at"`
}

type ChatAuditAttachment struct {
	ID         uuid.UUID  `json:"id" db:"id"`
	MessageID  *uuid.UUID `json:"message_id" db:"message_id"`
	Mime       string     `json:"mime" db:"mime"`
	Size       int64      `json:"size" db:"size"`
	Uploaded   bool       `json:"uploaded" db:"uploaded"`
	CreatedAt  time.Time  `json:"created_at" db:"created_at"`
	UploadedAt *time.Time `json:"uploaded_at" db:"uploaded_at"`
}

type ChatThreadEvents struct {
	ThreadID    uuid.UUID             `json:"thread_id"`
	Events      []ChatAuditEvent      `json:"events"`
	Attachments []ChatAuditAttachment `json:"attachments"`
}

// ChatAuditRepository provides read-only audit queries for chat troubleshooting.
type ChatAuditRepository interface {
	ThreadAudit(ctx context.Context, actor UserRuntimeActor, ws, thread uuid.UUID) (*ChatThreadAudit, error)
	AgentSessions(ctx context.Context, actor UserRuntimeActor, ws, agent uuid.UUID) (*ChatAgentSessions, error)
	MemoryWrites(ctx context.Context, actor UserRuntimeActor, ws uuid.UUID, thread *uuid.UUID, limit int) ([]ChatMemoryWrite, error)
	ThreadEvents(ctx context.Context, actor UserRuntimeActor, ws, thread uuid.UUID) (*ChatThreadEvents, error)
}

// ChatPurgeAfter is how long a soft-deleted thread stays before physical purge.
const ChatPurgeAfter = 30 * 24 * time.Hour

// PurgeResult counts what one purge pass removed.
type PurgeResult struct {
	Threads int
	Objects int
}

// ChatThreadDeleteRepository handles thread soft-deletion, history expiration, and purge.
type ChatThreadDeleteRepository interface {
	SoftDeleteThread(ctx context.Context, actor UserRuntimeActor, project, thread uuid.UUID) error
	ExpireHistory(ctx context.Context, limit int) (int, error)
	PurgeDeleted(ctx context.Context, limit int) (PurgeResult, error)
}
