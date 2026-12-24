package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// AgentWorkspaceGrantRepository manages persistence for agent-workspace
// connections (table agent_workspace_grants, migration 20260909001, task U1).
// agentService.Authenticate (task U2) reads through this repository first;
// AgentRepository.GetByAPIKeyPrefix remains only as the pre-cutover fallback
// for an agent that has no connection row yet.
type AgentWorkspaceGrantRepository interface {
	// GetByWorkspaceAndPrefix returns the connection row for (workspaceID,
	// prefix) — active OR revoked. Returns (nil, nil) when no such row exists
	// at all. Callers rely on that distinction: "no row" means "this agent
	// predates U2, fall back to the legacy agents-table lookup"; "row, but
	// revoked" means "this connection was deliberately cut, deny outright" —
	// collapsing both into the same nil would let a revoked key silently
	// keep working through the fallback.
	GetByWorkspaceAndPrefix(ctx context.Context, workspaceID uuid.UUID, prefix string) (*domain.AgentWorkspaceGrant, error)
	// IsRevoked reports whether the grant identified by id currently has
	// revoked_at set. Used ONLY to re-check a cache hit's freshness
	// (agent_auth_cache.go) — a plain read against the PRIMARY KEY, not the
	// (workspace_id, prefix) lookup above, so it stays cheap enough to run on
	// every cached authentication instead of only on a cache miss.
	//
	// A grant that no longer exists at all (id not found) reports revoked=true:
	// there is no valid state in which the row a live cache entry points at
	// has vanished, so treating "gone" the same as "revoked" is the fail-closed
	// choice, not a guess.
	IsRevoked(ctx context.Context, id uuid.UUID) (bool, error)
	// SetAPIKeySHA256 stores the keyed digest of a grant's key so later
	// authentications skip bcrypt. Guarded by the bcrypt hash the caller
	// verified against; a lost race is not an error.
	SetAPIKeySHA256(ctx context.Context, id uuid.UUID, digest, expectedBcryptHash string) error

	// --- Below: task U3 (invite/revoke API). U1/U2 only needed reads. ---

	// GetByAgentAndWorkspace returns the connection row for (agentID,
	// workspaceID) — active OR revoked, mirroring GetByWorkspaceAndPrefix's
	// "never collapse revoked into absent" contract. This is the (agent_id,
	// workspace_id) unique-index lookup (uq_agent_ws_grant), used by
	// InviteAgent to decide INSERT vs 409-active vs reactivate-revoked (AC6).
	GetByAgentAndWorkspace(ctx context.Context, agentID, workspaceID uuid.UUID) (*domain.AgentWorkspaceGrant, error)
	// Create inserts a brand-new connection row. Callers must have already
	// confirmed no row exists for (g.AgentID, g.WorkspaceID) — the unique
	// index will reject a duplicate, but that surfaces as a raw constraint
	// error, not apierror.Conflict; GetByAgentAndWorkspace is the intended
	// pre-check.
	Create(ctx context.Context, g *domain.AgentWorkspaceGrant) error
	// Reactivate overwrites a REVOKED row's role and key material in place
	// (same id — AC6's "one way to not multiply rows") and clears revoked_at.
	// Callers must have already confirmed the row is currently revoked; this
	// does not check.
	Reactivate(ctx context.Context, id uuid.UUID, role, apiKeyPrefix, apiKeyHash string, invitedBy *uuid.UUID) error
	// Revoke sets revoked_at = NOW() on the grant identified by (id,
	// workspaceID) if it is not already revoked, and reports whether a row
	// matching (id, workspaceID) exists at all (regardless of whether this
	// call changed it) — found=false is the caller's signal for 404: either
	// the id doesn't exist, or it belongs to a DIFFERENT workspace, and this
	// deliberately does not distinguish the two (same non-disclosure shape as
	// other cross-tenant lookups in this codebase). found=true with no error
	// covers both "just revoked" and "was already revoked" — DELETE is
	// idempotent here, same as WorkspaceMemberRepository.Delete.
	Revoke(ctx context.Context, id, workspaceID uuid.UUID) (found bool, err error)
	// ListActiveByWorkspace returns every non-revoked connection into
	// workspaceID, each joined with its agent's brief info, ordered by
	// created_at — the GET /workspaces/:ws_id/agent-grants listing.
	ListActiveByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.AgentWorkspaceGrantWithAgent, error)
	// ListActiveByAgent returns every non-revoked connection agentID holds,
	// each joined with the granting workspace's brief info, ordered by
	// created_at — the GET /agents/:agent_id/workspaces listing.
	ListActiveByAgent(ctx context.Context, agentID uuid.UUID) ([]domain.AgentWorkspaceGrantWithWorkspace, error)
	// GetState reads revoked_at and role of one grant by primary key — the
	// cache-hit freshness check. A vanished row reports revoked=true.
	GetState(ctx context.Context, id uuid.UUID) (revoked bool, role string, err error)
	// UpdateRoleWithAudit changes ONLY the role of an active grant identified
	// by (id, workspaceID). One transaction: lock the row, re-check it is
	// still active, update role, write the audit row. Same role is a no-op
	// without a second audit row. Nothing else on the row is touched.
	UpdateRoleWithAudit(ctx context.Context, id, workspaceID uuid.UUID, newRole string, actorID uuid.UUID, actorType domain.ActorType) (*GrantRoleUpdate, error)
}

// GrantRoleUpdate is the outcome of AgentWorkspaceGrantRepository.UpdateRoleWithAudit.
type GrantRoleUpdate struct {
	Found   bool // false: no such grant in this workspace
	Revoked bool // true: grant exists but is revoked; nothing was changed
	Changed bool // true: role was changed (and exactly one audit row written)
	Grant   domain.AgentWorkspaceGrant
	OldRole string
}

// AgentActivityLogFilter defines filtering options for listing agent activity log entries.
type AgentActivityLogFilter struct {
	EventType string
	Since     *time.Time
	Until     *time.Time
}

// AgentActivityLogRepository manages persistence for agent activity log.
type AgentActivityLogRepository interface {
	Create(ctx context.Context, entry *domain.AgentActivityLog) error
	List(ctx context.Context, agentID uuid.UUID, filter AgentActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.AgentActivityLog], error)
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID, filter AgentActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.AgentActivityLog], error)
}

// EventBusMessageFilter defines filtering options for listing event bus messages.
type EventBusMessageFilter struct {
	EventType     *domain.EventType
	AgentID       *uuid.UUID
	TaskID        *uuid.UUID
	Tags          []string
	CreatedAfter  *time.Time
	CreatedBefore *time.Time
	// AgentOnly filters to events where agent_id IS NOT NULL.
	AgentOnly bool
}

// EventBusMessageRepository manages persistence for event bus messages.
type EventBusMessageRepository interface {
	Create(ctx context.Context, msg *domain.EventBusMessage) error
	Upsert(ctx context.Context, msg *domain.EventBusMessage) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.EventBusMessage, error)
	List(ctx context.Context, projectID uuid.UUID, filter EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EventBusMessage], error)
	// ListEnriched is like List but LEFT JOINs tasks, projects, and agents to populate
	// display fields (task title, project name, actor name) for the UI.
	ListEnriched(ctx context.Context, projectID uuid.UUID, filter EventBusMessageFilter, pg pagination.Params) (*pagination.Page[domain.EnrichedEventBusMessage], error)
	DeleteExpired(ctx context.Context) (int64, error)
}

// AgentEventsRepository manages persistence for durable SSE event replay.
type AgentEventsRepository interface {
	// Create persists a new agent event.
	Create(ctx context.Context, event *domain.AgentEvent) error
	// Lookup returns the event with the given ID if it exists and has not expired.
	// Returns (nil, nil) if not found or expired — used for cursor validation (410 path).
	Lookup(ctx context.Context, eventID uuid.UUID) (*domain.AgentEvent, error)
	// ListAfter returns up to limit events for agentID with event_id > lastEventID, ordered ASC.
	ListAfter(ctx context.Context, agentID uuid.UUID, lastEventID uuid.UUID, limit int) ([]domain.AgentEvent, error)
	// DeleteExpired removes all events past their expires_at. Returns rows deleted.
	DeleteExpired(ctx context.Context) (int64, error)
}

// ActivityLogFilter defines filtering options for listing activity log entries.
type ActivityLogFilter struct {
	EntityType *string
	EntityID   *uuid.UUID
	ActorID    *uuid.UUID
	ActorType  *domain.ActorType
	Action     *string
	From       *time.Time
	To         *time.Time
}

// ActivityLogRepository manages persistence for activity log entries.
type ActivityLogRepository interface {
	Create(ctx context.Context, entry *domain.ActivityLog) error
	List(ctx context.Context, workspaceID uuid.UUID, filter ActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error)
	ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.ActivityLog], error)
	// Export returns all matching entries (up to limit) without pagination, used for CSV/JSON export.
	Export(ctx context.Context, workspaceID uuid.UUID, filter ActivityLogFilter, limit int) ([]domain.ActivityLog, error)
}

// WebhookRepository manages persistence for webhook configurations and deliveries.
type WebhookRepository interface {
	Create(ctx context.Context, webhook *domain.WebhookConfig) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.WebhookConfig, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateWebhookInput) (*domain.WebhookConfig, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.WebhookConfig, error)
	ListActiveByEvent(ctx context.Context, workspaceID uuid.UUID, eventType string) ([]domain.WebhookConfig, error)
	IncrementFailure(ctx context.Context, id uuid.UUID) error
	ResetFailure(ctx context.Context, id uuid.UUID) error
	Deactivate(ctx context.Context, id uuid.UUID) error
	CreateDelivery(ctx context.Context, delivery *domain.WebhookDelivery) error
	ListDeliveries(ctx context.Context, webhookID uuid.UUID, limit int) ([]domain.WebhookDelivery, error)
}

// ExtensionDeliveryLog reads the delivery log of extension subscriptions for
// the event feed and redelivery (GET/POST /ext/me/events). The postgres
// WebhookRepo implements it next to WebhookRepository.
type ExtensionDeliveryLog interface {
	// ListConnectionDeliveries returns up to limit original deliveries (not
	// redeliveries) of every subscription of the connection, strictly after the
	// cursor and created no later than until, oldest first.
	ListConnectionDeliveries(ctx context.Context, connectionID uuid.UUID, after domain.ExtensionEventCursor, until time.Time, limit int) ([]domain.ExtensionEventRecord, error)
	// GetDelivery returns one delivery row, or nil when there is none.
	GetDelivery(ctx context.Context, id uuid.UUID) (*domain.WebhookDelivery, error)
}

// VCSLinkRepository manages persistence for VCS links.
type VCSLinkRepository interface {
	// Create inserts a new link, but returns apierror.Conflict (never a raw
	// driver error) instead of inserting when a row already exists on this
	// task whose url names the same real-world object — regardless of that
	// row's provider (an internal ticket defect 3: provider alone is not a stable
	// identity across a provider correction, so matching only the unique
	// index let a corrected re-add slip past as a silent duplicate).
	Create(ctx context.Context, link *domain.VCSLink) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.VCSLink, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.VCSLink, error)
	// Upsert inserts a new link, or updates one in place when an existing row's
	// url names the same real-world object (domain.NormalizeVCSURL) —
	// REGARDLESS of provider or external_id. Used by the GitHub webhook
	// orchestrator so repeated deliveries (opened → synchronize → closed)
	// update the same row rather than failing the unique index, and by the
	// manual re-link path so correcting a wrongly-inferred provider
	// fixes the existing row instead of inserting a second one.
	// If more than one existing row already names that same url — leftover
	// corruption from matching by (task_id, provider, link_type,
	// external_id) alone — the oldest survives and the rest are deleted as
	// part of the same update; a genuinely different url is never touched.
	// A caller-visible identity collision (e.g. against a DIFFERENT link
	// already owning the target provider+external_id pair) surfaces as
	// apierror.Conflict, never a raw driver error.
	// On the update branch, id and created_at are NOT touched — they keep the
	// existing row's values, never the caller-supplied link's. Upsert mutates
	// *link in place to those actual persisted values so callers never echo a
	// freshly-generated id/created_at that the database silently discarded
	// Returns true when this call inserted a new row, false
	// when it updated an existing one.
	Upsert(ctx context.Context, link *domain.VCSLink) (created bool, err error)
	// ListByExternalID returns all links matching (provider, link_type,
	// external_id), newest first by created_at. Fallback path when a webhook
	// payload has no MESH-<uuid> ref but the (provider, type, external_id)
	// tuple was previously linked to a task.
	ListByExternalID(ctx context.Context, provider domain.VCSProvider, linkType domain.VCSLinkType, externalID string) ([]domain.VCSLink, error)
	// ProjectHasPRLinkToRepo reports whether any live task of projectID holds a
	// PR/MR link (mentions and review subjects excluded) into repo,
	// given as lowercased "host/group/project". The webhook reads it to tell
	// whether a repository is one the project works in.
	ProjectHasPRLinkToRepo(ctx context.Context, projectID uuid.UUID, repo string) (bool, error)
	// ListOpenTasksWithMergedPR returns tasks that are not done/cancelled and whose
	// PR/MR links (review-subject links excluded) include a merged one and no open
	// one, and that have no workflow.shadow_close_on_merge entry yet. Feeds the
	// close_on_merge shadow sweep; at most limit rows from offset, oldest merge first
	// (callers page: projects without the flag are skipped, not journaled).
	ListOpenTasksWithMergedPR(ctx context.Context, limit, offset int) ([]MergedPROpenTask, error)
	// SetPipelineStatus stores the latest pipeline state of a link. A pipeline
	// older than the stored one (by id) is ignored; returns true when written.
	SetPipelineStatus(ctx context.Context, id uuid.UUID, pipelineID int64, status, sha string) (written bool, err error)
	// ConfirmGitLabMR confirms provider status and HEAD on this exact PR row.
	// Other metadata and equivalent-URL rows are preserved; no deduplication.
	// Returns nil when the row does not belong to taskID or no longer exists.
	ConfirmGitLabMR(ctx context.Context, taskID, id uuid.UUID, status domain.VCSLinkStatus, headSHA string, mergedAt *time.Time) (*domain.VCSLink, error)
	// MergeMetadata shallow-merges patch (a JSON object) into the link's
	// metadata (jsonb ||): keys in patch are set, every other existing key is
	// kept. Scoped to taskID and link_type pr or commit in the same statement.
	// Returns the updated link, or nil when no such link exists on that task.
	MergeMetadata(ctx context.Context, taskID, id uuid.UUID, patch json.RawMessage) (*domain.VCSLink, error)
	// SetMergedAt stores the provider's merge time on a merged link whose
	// merged_at is still NULL; a known time is never replaced. Returns true
	// when written.
	SetMergedAt(ctx context.Context, id uuid.UUID, mergedAt time.Time) (written bool, err error)
	// ListMergedPRLinksWithoutMergedAt returns merged pr links with merged_at
	// NULL and id > afterID, ordered by id, at most limit rows.
	ListMergedPRLinksWithoutMergedAt(ctx context.Context, afterID uuid.UUID, limit int) ([]domain.VCSLink, error)
}

// RuleRepository manages persistence for governance rules.
type RuleRepository interface {
	Create(ctx context.Context, rule *domain.Rule) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Rule, error)
	Update(ctx context.Context, rule *domain.Rule) error
	Delete(ctx context.Context, id uuid.UUID) error
	// ListByWorkspace returns rules scoped to the workspace (scope=workspace).
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID, includeDisabled bool) ([]domain.Rule, error)
	// ListByProject returns rules scoped to a project (scope=project).
	ListByProject(ctx context.Context, projectID uuid.UUID, includeDisabled bool) ([]domain.Rule, error)
	// ListByAgent returns rules scoped to a specific agent (scope=agent).
	ListByAgent(ctx context.Context, agentID uuid.UUID, includeDisabled bool) ([]domain.Rule, error)
	// GetEffective fetches all candidate rules for inheritance resolution across workspace,
	// project, and agent scopes. The caller filters and resolves inheritance.
	GetEffective(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID) ([]domain.Rule, error)
	// CountByAssigneeAndStatusCategory counts tasks for an assignee in given status categories.
	// Used by evaluators to check capacity limits without importing taskRepo.
	CountTasksByAssigneeAndCategory(ctx context.Context, workspaceID, assigneeID uuid.UUID, assigneeType string, categories []string) (int, error)
}

// WorkspaceRuleConfigRepository manages persistence for workspace-level rule configs.
type WorkspaceRuleConfigRepository interface {
	Upsert(ctx context.Context, rule *domain.WorkspaceRuleConfig) error
	GetByType(ctx context.Context, workspaceID uuid.UUID, ruleType string) (*domain.WorkspaceRuleConfig, error)
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceRuleConfig, error)
	Delete(ctx context.Context, workspaceID uuid.UUID, ruleType string) error
}

// ProjectRuleConfigRepository manages persistence for project-level rule configs.
type ProjectRuleConfigRepository interface {
	Upsert(ctx context.Context, rule *domain.ProjectRuleConfig) error
	GetByType(ctx context.Context, projectID uuid.UUID, ruleType string) (*domain.ProjectRuleConfig, error)
	ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectRuleConfig, error)
	Delete(ctx context.Context, projectID uuid.UUID, ruleType string) error
}

// RuleViolationLogRepository manages persistence for rule violation log entries.
type RuleViolationLogRepository interface {
	Create(ctx context.Context, v *domain.RuleViolationLog) error
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.RuleViolationLog, error)
}

// InstalledExtensionRepository manages the instance-level installed_extensions table.
type InstalledExtensionRepository interface {
	// UpsertBuiltin writes a builtin extension row from the registry at startup.
	// An existing row of another source is left untouched; when the version
	// changes, the old one is kept in previous_version.
	UpsertBuiltin(ctx context.Context, ext *domain.InstalledExtension) error
	Get(ctx context.Context, extensionID string) (*domain.InstalledExtension, error)
	List(ctx context.Context) ([]domain.InstalledExtension, error)
}

// RepoExtensionRepository is the persistence of extensions installed from a
// repository: install, update, pending consent, rollback and the access token
// of a private repository (encrypted, write-only toward the API).
type RepoExtensionRepository interface {
	// InsertRepo inserts a source=repo row together with its access token (when
	// not empty) in one transaction; apierror.Conflict when the id is taken. The
	// token is stored encrypted or not at all.
	//
	// journal, when not nil, is written in the same transaction: a failed write
	// rolls the install back.
	InsertRepo(ctx context.Context, ext *domain.InstalledExtension, token string, journal *domain.InstanceExtensionJournalEntry) error
	GetState(ctx context.Context, extensionID string) (*domain.ExtensionRepoState, error)
	// ApplyUpdate moves the current version into previous_* and writes the new
	// one, clearing any pending update.
	ApplyUpdate(ctx context.Context, extensionID, version, ref, commitSHA string, manifest []byte) error
	SetPending(ctx context.Context, extensionID, version, ref, commitSHA string, manifest []byte) error
	// Rollback swaps the current version with previous_*; apierror.Conflict when
	// there is nothing to roll back to.
	Rollback(ctx context.Context, extensionID string) error
	// GetToken returns "" when none is stored.
	GetToken(ctx context.Context, extensionID string) (string, error)
	// Repin points the source=repo row named by g at next's URL, ref, commit,
	// version and manifest, applies the token change (the token is stored
	// encrypted or not at all) and writes journal, in one transaction.
	// apierror.Conflict when the row is no longer what g names.
	Repin(ctx context.Context, next *domain.InstalledExtension, g domain.ExtensionStateGuard, tok domain.RepoTokenChange, token string, journal *domain.InstanceExtensionJournalEntry) error
}

// ExtensionConsentRepository reads and writes the consent recorded on an
// integration_configs row (consented_capabilities/at/by). Kept apart from
// IntegrationRepository so the legacy integration paths and their bodies stay
// as they were.
type ExtensionConsentRepository interface {
	// GetConsent returns the consent of a workspace's connection to an
	// extension; (nil, nil) when there is no connection or no consent recorded.
	GetConsent(ctx context.Context, workspaceID uuid.UUID, extensionID string) (*domain.ExtensionConsent, error)
	// SetConsent records consent on a connection (integration_configs.id).
	SetConsent(ctx context.Context, connectionID uuid.UUID, c domain.ExtensionConsent) error
	// Reconsent replaces the consent of an existing connection and the
	// capability snapshot of its extension actor (when it has one) in one
	// transaction. The installed_extensions row of extensionID is locked for the
	// duration, so an instance update either lands before (resolve sees the new
	// release and refuses) or waits until the consent is recorded. NotFound when
	// the connection is gone; resolve's error is returned as is.
	Reconsent(ctx context.Context, connectionID uuid.UUID, extensionID string, resolve domain.ExtensionReconsentResolve) (*domain.ExtensionConsent, error)
}

// ExtensionEventSubscriptionRepository manages extension_event_subscriptions.
type ExtensionEventSubscriptionRepository interface {
	// Create inserts a subscription; a duplicate (connection, event, delivery,
	// target) returns the existing row unchanged.
	Create(ctx context.Context, sub *domain.ExtensionEventSubscription) (*domain.ExtensionEventSubscription, error)
	GetByID(ctx context.Context, id uuid.UUID) (*domain.ExtensionEventSubscription, error)
	ListByConnection(ctx context.Context, connectionID uuid.UUID) ([]domain.ExtensionEventSubscription, error)
	// ListByEvent returns every subscription to one public event across all
	// connections; the delivery side filters on the connection's workspace.
	ListByEvent(ctx context.Context, event string) ([]domain.ExtensionEventSubscription, error)
	Delete(ctx context.Context, id uuid.UUID) error
}

// ExtensionActorRepository manages extension_actors.
type ExtensionActorRepository interface {
	// Issue creates the actor of a connection, or re-arms it with a new token
	// after a revoke (same actor_id, revoked_at cleared, violations reset).
	// An already active actor is replaced the same way: the old token stops at once.
	Issue(ctx context.Context, a *domain.ExtensionActor) (*domain.ExtensionActor, error)
	GetByConnection(ctx context.Context, connectionID uuid.UUID) (*domain.ExtensionActor, error)
	// GetByTokenHash finds the actor a token digest belongs to: its current
	// token, or the previous one while prev_token_expires_at is in the future.
	// Revoked actors are returned (RevokedAt set) so the caller can tell
	// "revoked" from "unknown"; both are a 401.
	GetByTokenHash(ctx context.Context, hash string, now time.Time) (*domain.ExtensionActor, error)
	// Rotate installs newHash as the current token and keeps the old one valid
	// until prevExpiresAt. Reports false when the actor is missing or revoked.
	Rotate(ctx context.Context, connectionID uuid.UUID, newHash string, prevExpiresAt time.Time) (bool, error)
	// RotateKeepingState is Rotate that also returns the token state it replaced
	// (token_hash, prev_token_*, rotated_at, token_delivered_at), read under the
	// same row lock, for RestoreToken. nil when the actor is missing or revoked.
	RotateKeepingState(ctx context.Context, connectionID uuid.UUID, newHash string, prevExpiresAt time.Time) (*domain.ExtensionActor, error)
	// RestoreToken puts the token state before back, but only while newHash is
	// still the current token: a rotation made after it is never undone.
	RestoreToken(ctx context.Context, connectionID uuid.UUID, newHash string, before *domain.ExtensionActor) (bool, error)
	// MarkTokenDelivered records that the token with tokenHash, still current,
	// reached the extension's service at at. Reports false otherwise.
	MarkTokenDelivered(ctx context.Context, connectionID uuid.UUID, tokenHash string, at time.Time) (bool, error)
	// Revoke sets revoked_at and drops the previous token. Idempotent; reports
	// whether this call changed anything.
	Revoke(ctx context.Context, connectionID uuid.UUID) (bool, error)
	// RotateSelf is Rotate driven by the actor itself: presentedHash, the token
	// of the call, becomes the previous token (so a retry after a lost response
	// never locks the caller out) and newHash the current one. It applies only
	// when presentedHash is the current token or a still-valid previous one;
	// reports false otherwise or when the actor is revoked.
	RotateSelf(ctx context.Context, connectionID uuid.UUID, presentedHash, newHash string, prevExpiresAt, now time.Time) (bool, error)
	// DropPrevious clears the previous token when presentedHash is the current
	// one. Idempotent: reports whether the call was allowed (presented token is
	// current), not whether a previous token was there.
	DropPrevious(ctx context.Context, connectionID uuid.UUID, presentedHash string) (bool, error)
	// RecordViolation increments the violation counter shown in the health of
	// the connection.
	RecordViolation(ctx context.Context, connectionID uuid.UUID, what string) error
}

// AgentAPIKeyRepository manages agent_api_keys.
type AgentAPIKeyRepository interface {
	Create(ctx context.Context, k *domain.AgentAPIKey) error
	// GetByPrefix returns the key row for (workspace, prefix), active or revoked.
	GetByPrefix(ctx context.Context, workspaceID uuid.UUID, prefix string) (*domain.AgentAPIKey, error)
	GetByID(ctx context.Context, agentID, keyID uuid.UUID) (*domain.AgentAPIKey, error)
	IsRevoked(ctx context.Context, id uuid.UUID) (bool, error)
	// Revoke sets revoked_at; reports whether it changed anything.
	Revoke(ctx context.Context, agentID, keyID uuid.UUID) (bool, error)
	ListByAgent(ctx context.Context, agentID uuid.UUID) ([]domain.AgentAPIKey, error)
	// CountActiveByAgent counts additional keys that are neither revoked nor expired at now.
	CountActiveByAgent(ctx context.Context, agentID uuid.UUID, now time.Time) (int, error)
	// TouchLastUsed / TouchPrimaryLastUsed stamp a login (throttled to once a
	// minute); PrimaryLastUsed reads the stamp of the agent's original key.
	TouchLastUsed(ctx context.Context, keyID uuid.UUID) error
	TouchPrimaryLastUsed(ctx context.Context, agentID uuid.UUID) error
	PrimaryLastUsed(ctx context.Context, agentID uuid.UUID) (*time.Time, error)
	// PrimaryDigest is the current digest of the agent's original key.
	PrimaryDigest(ctx context.Context, agentID uuid.UUID) (string, error)
	// WithAgentLock serializes fn per agent across API instances.
	WithAgentLock(ctx context.Context, agentID uuid.UUID, fn func() error) error
}

// InstanceExtensionSettingRepository manages instance_extension_settings.
// Values of the named secret keys are encrypted at rest and decrypted on read.
type InstanceExtensionSettingRepository interface {
	// Get returns nil, nil when no row exists.
	Get(ctx context.Context, extensionID string) (*domain.InstanceExtensionSetting, error)
	// InsertIfAbsent writes the row only when none exists (ON CONFLICT DO
	// NOTHING) and reports whether it did. Used by the env startup migration.
	InsertIfAbsent(ctx context.Context, s *domain.InstanceExtensionSetting, secretKeys []string) (bool, error)
	// Upsert replaces the row (source=admin path).
	Upsert(ctx context.Context, s *domain.InstanceExtensionSetting, secretKeys []string) error
}

// InstanceExtensionPolicyRepository holds the instance allow-list, the
// instance auto-update flag and the admin journal.
type InstanceExtensionPolicyRepository interface {
	// Allowed resolves one extension: an explicit row wins, otherwise the
	// default of its installed trust level (no installed row: allowed).
	Allowed(ctx context.Context, extensionID string) (bool, error)
	// ListPolicies returns the explicit rows keyed by extension id.
	ListPolicies(ctx context.Context) (map[string]domain.InstanceExtensionPolicy, error)
	SetAllowed(ctx context.Context, extensionID string, allowed bool, by *uuid.UUID) error
	GetConfig(ctx context.Context) (*domain.InstanceExtensionConfig, error)
	SetAutoUpdate(ctx context.Context, on bool, by *uuid.UUID) error
	AppendJournal(ctx context.Context, e *domain.InstanceExtensionJournalEntry) error
	// ListJournal returns the newest entries first.
	ListJournal(ctx context.Context, limit int) ([]domain.InstanceExtensionJournalEntry, error)
}

// IntegrationRepository manages persistence for workspace integration configurations.
type IntegrationRepository interface {
	Upsert(ctx context.Context, cfg *domain.IntegrationConfig) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.IntegrationConfig, error)
	GetByProvider(ctx context.Context, workspaceID uuid.UUID, provider domain.IntegrationProvider) (*domain.IntegrationConfig, error)
	Update(ctx context.Context, id uuid.UUID, input domain.UpdateIntegrationInput) (*domain.IntegrationConfig, error)
	Delete(ctx context.Context, id uuid.UUID) error
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.IntegrationConfig, error)
	// ListActiveByProvider returns every active integration for one provider,
	// across all workspaces. Used at API startup to know which Telegram bots
	// to start long-polling — ListByWorkspace only answers "what does one
	// workspace have configured", not "what needs a poller right now".
	ListActiveByProvider(ctx context.Context, provider domain.IntegrationProvider) ([]domain.IntegrationConfig, error)
	// ListByProvider returns EVERY integration for one provider across all
	// workspaces, active or not — unlike ListActiveByProvider, an explicitly
	// disabled row still shows up. VCSIntegrationResolver's webhook-secret
	// resolution needs this to tell "no workspace has ever
	// configured this provider" (env fallback applies) apart from "a
	// workspace configured it and then turned it off" (workspace governance
	// owns the provider from then on, full stop — env is not consulted even
	// though the active-only list would come back empty in both cases).
	ListByProvider(ctx context.Context, provider domain.IntegrationProvider) ([]domain.IntegrationConfig, error)
}

// ExtensionProjectScopeRepository answers which projects an extension
// connection may reach (integration_configs.project_scope plus the enabled
// bindings in project_integrations). It is the one place that rule lives: the
// API guard, event delivery, ui-context, the project list and the hierarchy
// export all ask it.
type ExtensionProjectScopeRepository interface {
	// AllowsProject reports whether the connection may reach projectID: the
	// project exists, is not deleted, belongs to the connection's workspace, the
	// connection is active, and either its scope is workspace or the project has
	// an enabled binding for the connection's extension.
	AllowsProject(ctx context.Context, connectionID, projectID uuid.UUID) (bool, error)
	// AllowsProjectFor is AllowsProject for the connection of extensionID in
	// workspaceID. With no connection row the extension runs on its instance
	// setting, which is never project-bound: true when the project is a live
	// project of workspaceID.
	AllowsProjectFor(ctx context.Context, workspaceID uuid.UUID, extensionID string, projectID uuid.UUID) (bool, error)
	// BoundProjects returns the projects a bound connection may reach. all=true
	// (and ids nil) for a workspace-scoped connection.
	BoundProjects(ctx context.Context, connectionID uuid.UUID) (all bool, ids []uuid.UUID, err error)
	// SetProjectScope changes the scope of the connection of extensionID in
	// workspaceID. No connection row is a NotFound error.
	SetProjectScope(ctx context.Context, workspaceID uuid.UUID, extensionID, scope string) error
}

// SchedulerStateRepository persists a durable last-run watermark for background jobs whose
// cadence must survive process restarts. A bare time.Ticker resets its wait to the full
// interval on every restart; on a service that restarts often, a long interval (nightly+)
// then almost never elapses (70 restarts / 6 days → 2 real runs against a
// 24h target). Deliberately generic across job_name rather than one column per job — any
// future long-interval job on this service has the identical failure shape.
type SchedulerStateRepository interface {
	// GetLastRun returns the last recorded run time for jobName, or nil if it has never run.
	GetLastRun(ctx context.Context, jobName string) (*time.Time, error)
	// SetLastRun upserts the last-run watermark for jobName to at.
	SetLastRun(ctx context.Context, jobName string, at time.Time) error
}

// AgentSessionRepository manages persistence for agent session tracking.
type AgentSessionRepository interface {
	Create(ctx context.Context, session *domain.AgentSession) error
	Update(ctx context.Context, session *domain.AgentSession) error
	// AddUsage atomically adds one usage report onto the agent's active session
	// (task-scoped when taskID != nil, else agent-wide), creating it when none
	// exists, and returns the session after the addition. Concurrent calls sum
	// exactly and never create two active sessions for one agent and task.
	AddUsage(ctx context.Context, agentID, workspaceID uuid.UUID, taskID *uuid.UUID, tokensIn, tokensOut int64, cost float64, model string) (*domain.AgentSession, error)
	// ReportUsage is AddUsage for a report that may say tokens in, tokens out or cost are
	// unknown (each separately). An unknown measure adds nothing and sets a flag that no
	// later report clears, so known + unknown stays an incomplete total.
	ReportUsage(ctx context.Context, agentID, workspaceID uuid.UUID, taskID *uuid.UUID, usage domain.SessionUsage, model string) (*domain.AgentSession, error)
	// GetActiveAgentWide returns the agent's active session that is NOT scoped
	// to any task (task_id IS NULL), or nil if none exists. This is the
	// counterpart to GetActiveForTask for untagged reports — it must NOT match
	// a task-scoped active session, however recently that one started, or
	// agent-wide activity (e.g. a periodic fiddler flush with no task_id)
	// silently piles onto whichever task happens to be active instead of
	// getting its own row (see task ea1b9fb6).
	GetActiveAgentWide(ctx context.Context, agentID uuid.UUID) (*domain.AgentSession, error)
	// GetActiveForTask returns the agent's active session for a specific task, or nil.
	// Scopes spend per-task so a busy agent completing multiple tasks within one
	// EndStale window doesn't pile every task's cost onto the first task's session.
	GetActiveForTask(ctx context.Context, agentID, taskID uuid.UUID) (*domain.AgentSession, error)
	EndStale(ctx context.Context, timeout time.Duration) (int, error)
	// GetPreviousStartedAt returns the started_at of the most recent non-active session
	// for the agent. Returns nil when no prior session exists.
	GetPreviousStartedAt(ctx context.Context, agentID uuid.UUID) (*time.Time, error)
	// GetTaskCostSummary aggregates session metrics for a task and computes rework count
	// from the activity_log. Returns a zero-value summary when no sessions exist.
	GetTaskCostSummary(ctx context.Context, taskID uuid.UUID) (*domain.TaskCostSummary, error)
	// IncrementToolBreakdown atomically adds each count in counts onto
	// tool_breakdown[tool] and the total onto tool_calls, for the agent's active
	// session — task-scoped (task_id = *taskID AND task_id IS NOT NULL, by
	// construction) when taskID is non-nil, else agent-wide (task_id IS NULL),
	// mirroring the precedence a session_report with a task_id already
	// resolves by (GetActiveForTask, falling back to GetActiveAgentWide) — see
	// task 33af0928 for the fix that brought this method's own agent-wide SQL
	// in line with GetActiveAgentWide's task_id IS NULL filter. When no
	// matching active session exists yet, one is created seeded with these counts and
	// workspaceID — this is deliberately allowed to be the FIRST thing that creates
	// an agent_sessions row for a spawn, so a spawn that ends without ever calling
	// session_report (crash, timeout) still leaves a populated tool_breakdown
	// behind instead of no session at all. Entries with a non-positive count or an
	// empty key are ignored; a counts map with nothing left after that is a no-op.
	IncrementToolBreakdown(ctx context.Context, agentID, workspaceID uuid.UUID, taskID *uuid.UUID, counts map[string]int64) error
}

// ProjectIntegrationRepository manages project-level integration settings.
type ProjectIntegrationRepository interface {
	Get(ctx context.Context, projectID uuid.UUID, intType string) (*domain.ProjectIntegration, error)
	// GetByShareSlug finds the first enabled team_relay integration whose settings.share_slug matches.
	// Returns nil if not found.
	GetByShareSlug(ctx context.Context, shareSlug string) (*domain.ProjectIntegration, error)
	Upsert(ctx context.Context, pi *domain.ProjectIntegration) error
	Delete(ctx context.Context, projectID uuid.UUID, intType string) error
	ListByProject(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectIntegration, error)
	// ListEnabledByType returns every enabled integration of the given type,
	// across ALL projects — unlike ListByProject, which only ever sees the one
	// project a caller already knows about. This is what a background
	// refresher needs: it has no request to hang a project ID off of, and its
	// whole job is to reach integrations nobody's request has touched.
	ListEnabledByType(ctx context.Context, intType string) ([]domain.ProjectIntegration, error)
	// SetKeyExpiry records the credential's expiry and how the value was
	// obtained. expiresAt nil clears both fields back to "unknown". Deliberately
	// separate from Upsert: Upsert is called on every settings save (share,
	// enabled, subfolder, ...) and folding expiry into it would silently wipe a
	// previously-recorded date whenever an unrelated field changes.
	SetKeyExpiry(ctx context.Context, projectID uuid.UUID, intType string, expiresAt *time.Time, source string) error
	// RecordSyncCheck stamps the outcome of the most recent attempt to reach the
	// integration's source. errMsg is stored only when status is "error".
	// Separate from Upsert for the same reason as SetKeyExpiry.
	RecordSyncCheck(ctx context.Context, projectID uuid.UUID, intType string, checkedAt time.Time, status, errMsg string) error
}

// ErrChatEpochStale is returned by ChatSessionTokenRepository.Issue when the
// session already holds a newer execution epoch, or when it was ended (stop):
// a stop is final for the session id.
var ErrChatEpochStale = errors.New("chat session execution epoch is stale")

// ChatSessionTokenRepository persists cst_ chat-session tokens (table
// chat_session_tokens, migration 20261022003).
type ChatSessionTokenRepository interface {
	// Issue inserts t in one transaction that also serialises on the session:
	// it rejects an epoch below the session's newest (ErrChatEpochStale), rejects
	// any issue for a session a stop ended (whatever the epoch), rejects another runner at
	// the epoch the session already holds (fencing), then supersedes every
	// still-usable older token of the session — revoked_at = supersedeAt (a
	// bounded overlap, not "never") with reason 'superseded'. The stored
	// issued_at is the database clock at insert, not t.IssuedAt; expires_at and
	// revoked_at stay on the caller's clock, the one IsUsable is judged by.
	Issue(ctx context.Context, t *domain.ChatSessionToken, supersedeAt time.Time) error

	// GetByHash returns the token row, or (nil, nil) when none matches.
	GetByHash(ctx context.Context, tokenHash string) (*domain.ChatSessionToken, error)

	// LatestForSession returns the most recently issued token of the session,
	// or (nil, nil) when the session never had one.
	LatestForSession(ctx context.Context, sessionID uuid.UUID) (*domain.ChatSessionToken, error)

	// RevokeSession ends the session: every token not yet revoked is revoked at
	// now with reason. Returns how many rows changed.
	RevokeSession(ctx context.Context, sessionID uuid.UUID, reason string, now time.Time) (int64, error)

	// PurgeExpired deletes rows that expired before cutoff.
	PurgeExpired(ctx context.Context, cutoff time.Time) (int64, error)
}
