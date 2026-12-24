package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/hostlocalqa"
)

// Runner protocol defaults (agent-chat-runner-protocol §11).
const (
	ChatLeaseSeconds = 60
	ChatMaxAttempts  = 3
)

// Stable codes of the runner protocol (§5.1, §5.4, §10).
const (
	ChatErrStaleClaim      = "chat_stale_claim"
	ChatErrLeaseExpired    = "chat_lease_expired"
	ChatErrTurnTerminal    = "chat_turn_terminal"
	ChatErrNotClaimHolder  = "chat_not_claim_holder"
	ChatErrTurnNotFound    = "chat_turn_not_found"
	ChatErrNotStarted      = "chat_not_started"
	ChatErrCancelRequested = "chat_cancel_requested"
)

// Runner-facing chat order bounds and ack results.
const (
	ChatCommandMaxAttempts  = 10
	ChatHistoryDefaultLimit = 20
	ChatHistoryMaxLimit     = 100

	ChatAckDone     = "done"
	ChatAckNotFound = "not_found"
	ChatAckFailed   = "failed"

	ChatRunnerTokenPrefix = "crt_"
)

// ChatRunner is a registered runner of an agent.
type ChatRunner struct {
	ID         uuid.UUID  `db:"id" json:"runner_id"`
	AgentID    uuid.UUID  `db:"agent_id" json:"agent_id"`
	Name       string     `db:"name" json:"name"`
	CreatedAt  time.Time  `db:"created_at" json:"created_at"`
	LastSeenAt *time.Time `db:"last_seen_at" json:"last_seen_at"`
}

// ChatCommand is one durable order for a runner.
type ChatCommand struct {
	ID        uuid.UUID  `db:"id" json:"command_id"`
	Kind      string     `db:"kind" json:"kind"`
	AgentID   uuid.UUID  `db:"agent_id" json:"agent_id"`
	RunnerID  *uuid.UUID `db:"runner_id" json:"runner_id"`
	ThreadID  uuid.UUID  `db:"thread_id" json:"thread_id"`
	SessionID *string    `db:"session_id" json:"session_id"`
	Harness   *string    `db:"harness" json:"harness"`
	CreatedAt time.Time  `db:"created_at" json:"created_at"`
}

type ChatHistoryAttachment struct {
	FileName string `json:"file_name"`
	Mime     string `json:"mime"`
	Size     int64  `json:"size"`
}

type ChatHistoryMessage struct {
	MessageID   uuid.UUID               `json:"message_id"`
	Role        string                  `json:"role"`
	Body        string                  `json:"body"`
	CreatedAt   time.Time               `json:"created_at"`
	Status      string                  `json:"status"`
	Truncated   bool                    `json:"truncated"`
	Attachments []ChatHistoryAttachment `json:"attachments"`
}

type ChatHistory struct {
	ThreadID uuid.UUID            `json:"thread_id"`
	Messages []ChatHistoryMessage `json:"messages"`
	HasMore  bool                 `json:"has_more"`
}

type ChatClaimParams struct {
	WorkspaceID  uuid.UUID
	AgentIDs     []uuid.UUID
	RunnerID     uuid.UUID
	Max          int
	LeaseSeconds int
	MaxAttempts  int
	ACPReadOnly  bool
}

type ChatClaimedAttachment struct {
	ID       uuid.UUID `db:"id"`
	FileName string    `db:"file_name"`
	Mime     string    `db:"mime"`
	Size     int64     `db:"size"`
	Width    *int      `db:"width"`
	Height   *int      `db:"height"`
}

type ChatClaimedTurn struct {
	TurnID         uuid.UUID
	ThreadID       uuid.UUID
	AgentID        uuid.UUID
	ProjectID      uuid.UUID
	WorkspaceID    uuid.UUID
	Attempt        int
	ClaimToken     string
	ExecutionEpoch int64
	LeaseUntil     time.Time
	CreatedAt      time.Time
	ExpiresAt      time.Time
	RequestedBy    uuid.UUID
	DisplayName    string
	MessageID      uuid.UUID
	Body           string
	Attachments    []ChatClaimedAttachment
	Runtime        []byte
	ACPReadOnly    bool
}

type ChatLease struct {
	LeaseUntil      time.Time
	State           string
	CancelRequested bool
	ExecutionEpoch  int64
}

type ChatStarted struct {
	State           string
	LeaseUntil      time.Time
	CancelRequested bool
	LastSeq         int
	ExecutionEpoch  int64
}

type ChatSessionContext struct {
	UserID         uuid.UUID
	AgentID        uuid.UUID
	WorkspaceID    uuid.UUID
	ProjectID      uuid.UUID
	ThreadID       uuid.UUID
	TurnID         uuid.UUID
	ExecutionEpoch int64
}

type ChatActiveTurn struct {
	TurnID         uuid.UUID `db:"id"`
	ThreadID       uuid.UUID `db:"thread_id"`
	AgentID        uuid.UUID `db:"agent_id"`
	State          string    `db:"state"`
	Attempt        int       `db:"attempt"`
	ClaimToken     string    `db:"claim_token"`
	LeaseUntil     time.Time `db:"lease_until"`
	ExecutionEpoch int64     `db:"execution_epoch"`
}

type ChatTurnAttachment struct {
	ID          uuid.UUID
	WorkspaceID uuid.UUID
	FileName    string
	Mime        string
	Size        int64
}

// ChatRunnerAuthenticator verifies runner bearer tokens for an agent.
type ChatRunnerAuthenticator interface {
	AuthenticateRunner(ctx context.Context, caller uuid.UUID, token string) (uuid.UUID, error)
}

// ChatRunnerRepository manages chat runner credentials, commands, claims, leases, and recovery history.
type ChatRunnerRepository interface {
	ChatRunnerAuthenticator
	RegisterRunner(ctx context.Context, caller uuid.UUID, name string) (*ChatRunner, string, error)
	RevokeRunner(ctx context.Context, caller, runner uuid.UUID) error
	PendingCommands(ctx context.Context, caller uuid.UUID, agents []uuid.UUID, runnerID *uuid.UUID, limit int) ([]ChatCommand, error)
	AckCommand(ctx context.Context, caller, command uuid.UUID, runner *uuid.UUID, result, detail string) (string, error)
	History(ctx context.Context, caller uuid.UUID, runner *uuid.UUID, thread uuid.UUID, limit int, before *uuid.UUID) (*ChatHistory, error)
	ClaimTurns(ctx context.Context, p ChatClaimParams) ([]ChatClaimedTurn, error)
	RenewLease(ctx context.Context, workspaceID uuid.UUID, agentIDs []uuid.UUID, runnerID, turnID uuid.UUID, claimToken string, leaseSeconds int) (*ChatLease, error)
	StartTurn(ctx context.Context, workspaceID uuid.UUID, agentIDs []uuid.UUID, runnerID, turnID uuid.UUID, claimToken string, leaseSeconds int) (*ChatStarted, error)
	SessionContext(ctx context.Context, workspaceID uuid.UUID, agentIDs []uuid.UUID, runnerID, turnID uuid.UUID, claimToken string, epoch int64) (*ChatSessionContext, error)
	SessionGeneration(ctx context.Context, sessionID, tokenID uuid.UUID) (int, error)
	ActiveTurns(ctx context.Context, workspaceID uuid.UUID, agentIDs []uuid.UUID, runnerID uuid.UUID) ([]ChatActiveTurn, error)
	HeldTurnAttachment(ctx context.Context, workspaceID uuid.UUID, agentIDs []uuid.UUID, runnerID, turnID, attachmentID uuid.UUID) (*ChatTurnAttachment, error)
}

// Runner protocol §6 / §11 limits and defaults.
const (
	ChatMaxBatchEvents    = 200
	ChatMaxBatchBytes     = 256 << 10
	ChatMessageBodyCap    = 256 << 10
	ChatToolLabelRunes    = 120
	ChatDefaultOfflineTTL = 24 * time.Hour
)

// Turn states (protocol §3).
const (
	ChatTurnQueued    = "queued"
	ChatTurnClaimed   = "claimed"
	ChatTurnStreaming = "streaming"
	ChatTurnDone      = "done"
	ChatTurnFailed    = "failed"
	ChatTurnCancelled = "cancelled"
	ChatTurnExpired   = "expired"
)

// Event types a runner sends.
const (
	ChatEvSession    = "session"
	ChatEvTextDelta  = "text_delta"
	ChatEvToolStatus = "tool_status"
	ChatEvUsage      = "usage"
	ChatEvFinal      = "final"
	ChatEvError      = "error"
)

type ChatTurnUsage struct {
	TokensIn  *int     `json:"tokens_in"`
	TokensOut *int     `json:"tokens_out"`
	CostUSD   *float64 `json:"cost_usd"`
	Model     string   `json:"model"`
}

type ChatTurnEvent struct {
	Seq        int            `json:"seq"`
	Type       string         `json:"type"`
	SessionID  string         `json:"session_id"`
	Harness    string         `json:"harness"`
	Profile    string         `json:"profile"`
	Text       *string        `json:"text"`
	ToolCallID string         `json:"tool_call_id"`
	Label      string         `json:"label"`
	Status     string         `json:"status"`
	TokensIn   *int           `json:"tokens_in"`
	TokensOut  *int           `json:"tokens_out"`
	CostUSD    *float64       `json:"cost_usd"`
	Model      string         `json:"model"`
	Usage      *ChatTurnUsage `json:"usage"`
	StopReason string         `json:"stop_reason"`
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	Retryable  bool           `json:"retryable"`
}

type ChatEventsInput struct {
	TurnID      uuid.UUID
	RunnerID    uuid.UUID
	ServesAgent func(agentID uuid.UUID) bool
	ClaimToken  string
	Events      []ChatTurnEvent
}

type ChatIgnoredEvent struct {
	Seq    int    `json:"seq"`
	Reason string `json:"reason"`
}

type ChatEventsResult struct {
	AppliedSeq      int                `json:"applied_seq"`
	State           string             `json:"state"`
	CancelRequested bool               `json:"cancel_requested"`
	LeaseUntil      *time.Time         `json:"lease_until"`
	ExecutionEpoch  int64              `json:"execution_epoch"`
	Ignored         []ChatIgnoredEvent `json:"ignored"`
}

type ChatMessageRow struct {
	ID        uuid.UUID  `db:"id"`
	ThreadID  uuid.UUID  `db:"thread_id"`
	Role      string     `db:"role"`
	Body      string     `db:"body"`
	Status    string     `db:"status"`
	Truncated bool       `db:"truncated"`
	TurnID    *uuid.UUID `db:"turn_id"`
	ErrorCode *string    `db:"error_code"`
	CreatedAt time.Time  `db:"created_at"`
}

type ChatToolEffect struct{ Kind, Label string }

type ChatStateEffect struct {
	State     string
	ErrorCode *string
}

type ChatEventEffects struct {
	WorkspaceID uuid.UUID
	ProjectID   uuid.UUID
	ThreadID    uuid.UUID
	OwnerID     uuid.UUID
	TurnID      uuid.UUID

	Created     *ChatMessageRow
	Deltas      []string
	DeltaOffset int
	Tools       []ChatToolEffect
	Terminal    *ChatStateEffect
	Message     *ChatMessageRow
}

type ChatTurnOutcome struct {
	ChatEventEffects
	State       string
	ErrorCode   *string
	UserMessage *ChatMessageRow
}

// ChatTurnEventsRepository applies runner event batches and handles turn expiry/cancel transitions.
type ChatTurnEventsRepository interface {
	ApplyEvents(ctx context.Context, in ChatEventsInput) (*ChatEventsResult, *ChatEventEffects, error)
	LockTurn(ctx context.Context, turn uuid.UUID) (unlock func(), err error)
	HoldsClaim(ctx context.Context, turn uuid.UUID, runner, token string) bool
	OfflineTTL(ctx context.Context, workspaceID uuid.UUID) (time.Duration, error)
	ExpireQueued(ctx context.Context, limit int) ([]ChatTurnOutcome, error)
	RequestCancel(ctx context.Context, userID, project, thread uuid.UUID) (*ChatTurnOutcome, error)
}

// Existing-session metadata delivery constants.
const (
	ExistingSessionCapability = "readonly_metadata"
	ExistingSessionMaxText    = 16 * 1024
	ExistingSessionMaxSenders = 32

	ExistingSessionQueued       = "queued"
	ExistingSessionReceived     = "received"
	ExistingSessionAcknowledged = "acknowledged"
	ExistingSessionFailed       = "failed"
)

type ExistingSessionTarget struct {
	WorkspaceID uuid.UUID `json:"workspace_id"`
	AgentID     uuid.UUID `json:"agent_id"`
	RunnerID    uuid.UUID `json:"runner_id"`
	HostID      string    `json:"host_id"`
	Hostname    string    `json:"hostname"`
	SessionID   string    `json:"session_id"`
}

type ExistingSessionReceiver struct {
	ID                uuid.UUID      `db:"id" json:"receiver_id"`
	WorkspaceID       uuid.UUID      `db:"workspace_id" json:"workspace_id"`
	AgentID           uuid.UUID      `db:"agent_id" json:"agent_id"`
	RunnerID          uuid.UUID      `db:"runner_id" json:"runner_id"`
	HostID            string         `db:"host_id" json:"host_id"`
	Hostname          string         `db:"hostname" json:"hostname"`
	SessionID         string         `db:"session_id" json:"session_id"`
	Capability        string         `db:"capability" json:"capability"`
	AdmissionRevision int64          `db:"admission_revision" json:"admission_revision"`
	AllowedSenders    pq.StringArray `db:"allowed_senders" json:"-"`
	AllowedSenderIDs  []uuid.UUID    `db:"-" json:"allowed_sender_agent_ids"`
}

type ExistingSessionReceiverIdentity struct {
	ReceiverID        uuid.UUID `json:"receiver_id"`
	RunnerID          uuid.UUID `json:"runner_id"`
	HostID            string    `json:"host_id"`
	Hostname          string    `json:"hostname"`
	SessionID         string    `json:"session_id"`
	AdmissionRevision int64     `json:"admission_revision"`
}

type ExistingSessionReceipt struct {
	DeliveryID       uuid.UUID                       `json:"delivery_id"`
	RequestID        uuid.UUID                       `json:"request_id"`
	Target           ExistingSessionTarget           `json:"target"`
	ExpectedRevision int64                           `json:"expected_admission_revision"`
	Capability       string                          `json:"capability"`
	TextSHA256       string                          `json:"text_sha256"`
	State            string                          `json:"state"`
	ReceiverIdentity ExistingSessionReceiverIdentity `json:"receiver_identity"`
	ReceivedAt       *time.Time                      `json:"received_at"`
	AcknowledgedAt   *time.Time                      `json:"acknowledged_at"`
	ResultCommentURL *string                         `json:"result_comment_url"`
	ErrorCode        *string                         `json:"error_code"`
}

type ExistingSessionQueuedDelivery struct {
	DeliveryID       uuid.UUID             `json:"delivery_id"`
	RequestID        uuid.UUID             `json:"request_id"`
	Text             string                `json:"text"`
	TextSHA256       string                `json:"text_sha256"`
	Capability       string                `json:"capability"`
	Target           ExistingSessionTarget `json:"target"`
	ExpectedRevision int64                 `json:"expected_admission_revision"`
	CreatedAt        time.Time             `json:"created_at"`
}

type ExistingSessionRequest struct {
	RequestID  uuid.UUID
	Target     ExistingSessionTarget
	Expected   int64
	Text       string
	TextSHA256 string
}

type ExistingSessionAck struct {
	HostID, SessionID string
	Revision          int64
	State             string
	ResultCommentURL  string
	ErrorCode         string
}

// ExistingSessionRepository stores receiver registrations and deliveries for existing-session metadata.
type ExistingSessionRepository interface {
	Register(ctx context.Context, ws, agent, runner uuid.UUID, hostID, hostname, sessionID string, allowed []uuid.UUID) (*ExistingSessionReceiver, error)
	Revoke(ctx context.Context, ws, agent, runner, receiver uuid.UUID) error
	Enqueue(ctx context.Context, ws, sender uuid.UUID, req ExistingSessionRequest) (*ExistingSessionReceipt, bool, error)
	Get(ctx context.Context, ws, sender, delivery uuid.UUID) (*ExistingSessionReceipt, error)
	Pending(ctx context.Context, ws, agent, runner uuid.UUID, hostID, sessionID string) ([]ExistingSessionQueuedDelivery, error)
	Ack(ctx context.Context, ws, agent, runner, delivery uuid.UUID, a ExistingSessionAck) (*ExistingSessionReceipt, error)
}

type HostLocalQAReceiver struct {
	ID                uuid.UUID            `json:"receiver_id"`
	AdmissionRevision int64                `json:"admission_revision"`
	WorkspaceID       uuid.UUID            `json:"workspace_id"`
	AgentID           uuid.UUID            `json:"agent_id"`
	RunnerID          uuid.UUID            `json:"runner_id"`
	SchemaVersion     int                  `json:"schema_version"`
	Capability        string               `json:"capability"`
	PolicySHA256      string               `json:"policy_sha256"`
	Target            hostlocalqa.Target   `json:"target"`
	Producer          hostlocalqa.Producer `json:"producer"`
	Expires           int64                `json:"expires"`
	Senders           []uuid.UUID          `json:"allowed_sender_agent_ids"`
}

type HostLocalQAReceipt struct {
	DeliveryID        uuid.UUID            `json:"delivery_id"`
	RequestID         uuid.UUID            `json:"request_id"`
	SchemaVersion     int                  `json:"schema_version"`
	Capability        string               `json:"capability"`
	Target            hostlocalqa.Target   `json:"target"`
	Producer          hostlocalqa.Producer `json:"producer"`
	ReceiverID        uuid.UUID            `json:"receiver_id"`
	AdmissionRevision int64                `json:"admission_revision"`
	PolicySHA256      string               `json:"policy_sha256"`
	TextSHA256        string               `json:"text_sha256"`
	Expires           int64                `json:"expires"`
	State             string               `json:"state"`
	ReceivedAt        *time.Time           `json:"received_at"`
	AcknowledgedAt    *time.Time           `json:"acknowledged_at"`
	ResultCommentURL  *string              `json:"result_comment_url"`
	ErrorCode         *string              `json:"error_code"`
}

type HostLocalQAQueued struct {
	hostlocalqa.Envelope
	Text       string    `json:"text"`
	DeliveryID uuid.UUID `json:"delivery_id"`
	CreatedAt  time.Time `json:"created_at"`
}

type HostLocalQACheck struct {
	Active            bool                 `json:"active"`
	ReceiverID        uuid.UUID            `json:"receiver_id"`
	AdmissionRevision int64                `json:"admission_revision"`
	DeliveryID        uuid.UUID            `json:"delivery_id"`
	RequestID         uuid.UUID            `json:"request_id"`
	Capability        string               `json:"capability"`
	PolicySHA256      string               `json:"policy_sha256"`
	TextSHA256        string               `json:"text_sha256"`
	Target            hostlocalqa.Target   `json:"target"`
	Producer          hostlocalqa.Producer `json:"producer"`
	Expires           int64                `json:"expires"`
	CheckedAt         string               `json:"checked_at"`
}

// HostLocalQARepository stores capability-scoped receiver admissions and deliveries.
type HostLocalQARepository interface {
	Register(ctx context.Context, ws, agent, runner uuid.UUID, reg *hostlocalqa.Registration) (*HostLocalQAReceiver, error)
	Revoke(ctx context.Context, ws, agent, runner, receiver uuid.UUID) error
	Send(ctx context.Context, ws, sender uuid.UUID, env *hostlocalqa.Envelope) (*HostLocalQAReceipt, bool, error)
	Get(ctx context.Context, ws, sender, delivery uuid.UUID) (*HostLocalQAReceipt, error)
	Pending(ctx context.Context, ws, agent, runner uuid.UUID, hostID, sessionID string) ([]HostLocalQAQueued, error)
	Ack(ctx context.Context, ws, agent, runner, delivery uuid.UUID, b *hostlocalqa.Binding) (*HostLocalQAReceipt, error)
	Check(ctx context.Context, ws, agent, runner, delivery uuid.UUID, b *hostlocalqa.Binding) (*HostLocalQACheck, error)
}
