package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// AgentFilter defines filtering options for listing agents.
type AgentFilter struct {
	Status        *domain.AgentStatus
	AgentType     *domain.AgentType
	Search        string
	ParentAgentID *uuid.UUID
	// IncludeGranted also returns guest agents: home workspace elsewhere, active
	// agent_workspace_grants connection into this one. Off by default — callers
	// that merge guests themselves (GetTeamDirectory) must not see them twice.
	IncludeGranted bool
}

// MergedPROpenTask is one card still open although its PR/MR is merged.
type MergedPROpenTask struct {
	TaskID    uuid.UUID
	ProjectID uuid.UUID
	LinkURL   string
	MergedAt  time.Time
}

// VCSRepoActivity is one repository as the vcs_links name it: Repo is the
// lowercased path ("group/project", "owner/name"), Host the lowercased host
// without scheme, Links how many links point into it, LastEventAt the latest
// sign of life of any of them.
type VCSRepoActivity struct {
	Repo        string    `db:"repo"`
	Host        string    `db:"host"`
	Links       int       `db:"links"`
	LastEventAt time.Time `db:"last_event_at"`
}

// AgentWithProjects pairs an agent with its project affiliation names.
type AgentWithProjects struct {
	domain.Agent
	Projects []string
}

// UpdateHeartbeatParams holds optional fields for the heartbeat update.
type UpdateHeartbeatParams struct {
	Status   string
	Message  string
	Metadata json.RawMessage
	// AgentType (harness) and Model are optional self-reports; "" / nil = leave as is.
	AgentType domain.AgentType
	Model     *string
}

// AgentRepository manages persistence for agents.
type AgentRepository interface {
	Create(ctx context.Context, agent *domain.Agent) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Agent, error)
	GetByAPIKeyPrefix(ctx context.Context, workspaceID uuid.UUID, prefix string) (*domain.Agent, error)
	// SetAPIKeySHA256 fills in the fast-verification digest for an agent whose
	// row still predates it. expectedBcryptHash guards the write: it is the hash
	// the caller just verified the presented key against, so a rotation that
	// landed in between makes the UPDATE match no row rather than stamping a
	// digest of the superseded key onto the new one.
	SetAPIKeySHA256(ctx context.Context, agentID uuid.UUID, digest, expectedBcryptHash string) error
	// GetBySlug returns the agent with the given slug in a workspace, or (nil, nil) if not found.
	GetBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error)
	// ListByNameFold returns at most limit live agents homed in the workspace
	// whose name equals name case-insensitively. Callers that need a unique
	// match pass limit 2 and treat two rows as ambiguity.
	ListByNameFold(ctx context.Context, workspaceID uuid.UUID, name string, limit int) ([]domain.Agent, error)
	Update(ctx context.Context, agent *domain.Agent) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, workspaceID uuid.UUID, filter AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error)
	UpdateHeartbeat(ctx context.Context, id uuid.UUID, params *UpdateHeartbeatParams) error
	UpdateStatus(ctx context.Context, id uuid.UUID, status domain.AgentStatus) error
	// GetSubAgentTree returns all agents that are descendants of parentID using a recursive CTE
	// limited to 10 levels of depth, ordered by depth then created_at.
	GetSubAgentTree(ctx context.Context, parentID uuid.UUID) ([]domain.Agent, error)
	// ListWithProjects returns all agents in a workspace together with the project names
	// they are members of (via project_members JOIN projects).
	ListWithProjects(ctx context.Context, workspaceID uuid.UUID) ([]AgentWithProjects, error)
	// TouchLastSeenBatch bumps last_heartbeat and updated_at for the given agent
	// IDs without changing status. Used by the activity-tracker middleware.
	TouchLastSeenBatch(ctx context.Context, ids []uuid.UUID) error
	// SearchByPrefix returns agents in the workspace whose name or slug contain the prefix (ILIKE), sorted by exact-prefix match first then name, up to limit results.
	SearchByPrefix(ctx context.Context, workspaceID uuid.UUID, prefix string, limit int) ([]domain.Agent, error)
	// CreateWithHomeGrant inserts agent AND, in the SAME transaction, a home
	// agent_workspace_grants row for it (workspace_id == agent.WorkspaceID,
	// role "member", invited_by NULL, key material copied from agent —
	// exactly what U1's backfill would have produced had this agent existed
	// before the migration). Atomicity matters here specifically: Register
	// calling AgentWorkspaceGrantRepository.Create as a second, separate
	// write would leave a live-but-grantless agent on ANY
	// crash between the two — including a plain request timeout — not just
	// on a rare double failure.
	CreateWithHomeGrant(ctx context.Context, agent *domain.Agent) error
	// RotateHomeGrantKey updates agent's key material AND, in the SAME
	// transaction, the key material on its home agent_workspace_grants row
	// (agent_id = agent.ID, workspace_id = agent.WorkspaceID) — whichever row
	// the unique index (agent_id, workspace_id) currently holds, revoked or
	// not. Matching zero grant rows is NOT an error: an agent that predates
	// U1/U2 and was never backfilled or explicitly invited into its own
	// workspace has none yet, and that is the pre-existing legacy state, not
	// a fault this call introduces. Without the atomic grant-side update, the
	// grant row keeps the KEY MATERIAL that was just rotated away and
	// continues to authenticate under it forever (an internal ticket's second
	// half — the more dangerous one, since rotation is what you reach for
	// after a suspected leak).
	RotateHomeGrantKey(ctx context.Context, agent *domain.Agent) error
}

// MemoryRepository manages persistence for agent memories (knowledge base).
type MemoryRepository interface {
	// Upsert writes a memory and, in the same transaction, bumps its version and
	// appends a revision row. intent carries why the write is happening and, when
	// ExpectedVersion is set, what state it expects to overwrite — a conditional
	// write returns *domain.MemoryVersionConflictError if that state has moved.
	//
	// intent is a required argument so that a new write path into the memories
	// table has to state its intent rather than inheriting an unversioned,
	// unexplained default.
	Upsert(ctx context.Context, mem *domain.Memory, intent domain.MemoryWriteIntent) error
	// ListRevisions returns one memory's recorded history, newest version first.
	ListRevisions(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error)
	// AppendRevision records a revision row on its own, for the forget path,
	// which snapshots content it is about to delete.
	AppendRevision(ctx context.Context, rev domain.MemoryRevision) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Memory, error)
	GetByKey(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID, key string, scope domain.MemoryScope) (*domain.Memory, error)
	// FullTextSearch ranks memories by tsvector relevance (ts_rank_cd). When recencyWeight > 0
	// an exponential recency-decay factor (half-life ~30d) is blended into the ranking and
	// results are reordered by the blended score; recencyWeight == 0 preserves the legacy
	// FTS-only ordering byte-for-byte. Values outside [0,1] are clamped.
	FullTextSearch(ctx context.Context, query string, workspaceID uuid.UUID, projectID *uuid.UUID, scope string, tags []string, limit int, recencyWeight float64) ([]domain.ScoredMemory, error)
	FindByScope(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, scope string, limit int) ([]domain.Memory, error)
	// ListByWorkspaceProject returns non-expired memories for a workspace/project pair.
	// filter.Limit/Offset/MinImportance/TagsAny are applied to the workspace-tier when projectID is nil.
	// Limit=0 means no limit (used for export and project-scoped calls). Returns total count pre-limit.
	ListByWorkspaceProject(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error)
	// List executes a richly-filtered query with pagination, tag filters, ordering, and optional
	// recency-decay scoring. It is used by the extended Recall/List endpoints introduced in
	// the memory API extensions (Phase 2). Total is a separate COUNT query.
	List(ctx context.Context, filter domain.MemoryListFilter) (*domain.MemoryListResult, error)
	Delete(ctx context.Context, id uuid.UUID) error
	BoostRelevance(ctx context.Context, ids []uuid.UUID) error
	// VectorSearch performs application-level cosine similarity search using stored embeddings.
	// It returns up to limit memories ranked by cosine similarity to queryVec.
	// Results are filtered by workspace/project plus the shared scope/tags eligibility
	// filter — the SAME filter FullTextSearchRanked applies, so both arms of Recall draw
	// their candidate pool from the identical eligible set.
	// When no embeddings are stored, an empty slice is returned without error.
	VectorSearch(ctx context.Context, queryVec []float32, workspaceID uuid.UUID, projectID *uuid.UUID, filter domain.MemorySearchFilter, limit int) ([]domain.ScoredMemory, error)
	// UpdateEmbedding stores the embedding vector (encoded as JSON) for a single memory.
	// Also bumps updated_at — correct on a write path (the caller just changed the memory),
	// wrong on a repair path: see UpdateEmbeddingKeepUpdatedAt.
	UpdateEmbedding(ctx context.Context, id uuid.UUID, vec []float32, model string, dim int) error
	// UpdateEmbeddingKeepUpdatedAt stores the embedding exactly as UpdateEmbedding does but
	// leaves updated_at alone, for jobs that re-embed EXISTING memories nobody edited.
	//
	// updated_at is not a cosmetic column and re-embedding the corpus through UpdateEmbedding
	// would rewrite it irrecoverably for every row: MarkStaleByAge keys staleness off it (the
	// whole corpus would get a fresh staleness window), DecayRelevance keys its 30-day
	// threshold off it (agent-scope relevance decay would stall for a month), and
	// applyRecencyBlend computes Δt from it (the recency term collapses to uniform, though
	// only for callers passing recency_weight > 0). DecayRelevance already writes
	// `updated_at = updated_at` for exactly this reason; this method extends the same rule to
	// the embed path.
	UpdateEmbeddingKeepUpdatedAt(ctx context.Context, id uuid.UUID, vec []float32, model string, dim int) error
	// MarkEmbeddingModel sets embedding_model without touching embedding/embedding_dim.
	// NOT called by the chunked embed path — embedChunked uses UpdateEmbedding (see its doc).
	// An earlier revision used this alone as a watermark, on the belief that
	// ListNeedingEmbedding filtered on embedding_model only. It does not: the real predicate
	// is `embedding IS NULL OR embedding_model IS DISTINCT FROM $model` (note the OR), so
	// setting embedding_model while leaving embedding NULL clears one disjunct and leaves the
	// other true forever — the row is re-selected on every reindex run, and meanwhile it is
	// invisible to VectorSearch, which requires embedding IS NOT NULL. That was a live
	// regression. Kept as a general repo primitive; a future caller
	// must not repeat the embedding_model-only watermark against that predicate.
	MarkEmbeddingModel(ctx context.Context, id uuid.UUID, model string) error
	// DecayRelevance reduces relevance by 0.05 for agent-scope memories not updated in 30+ days,
	// capped at a floor of 0.1. Workspace and project scope memories are exempt.
	// Returns the number of rows updated.
	DecayRelevance(ctx context.Context) (int64, error)
	// CleanExpired deletes memories that have a non-null expires_at in the past.
	// Returns the number of rows deleted.
	CleanExpired(ctx context.Context) (int64, error)
	// ListNeedingEmbedding returns up to limit memories that need to be (re)embedded with
	// the currently configured model. A memory is excluded (does NOT need embedding) when
	// EITHER of these holds for the given model: (a) memories.embedding is populated and
	// memories.embedding_model matches, or (b) it already has a memory_chunks row whose
	// embedding_model matches — chunk freshness is checked independently of the
	// memories.embedding column so this stays correct even if a future write path stops
	// populating memories.embedding (ADR-0002 read-path, subtask 6/8) without needing a
	// matching change here. A memory with NEITHER is selected — no vector yet, or its
	// vector/chunks came from a DIFFERENT model (switching embedding provider/model is a
	// supported operation: vectors from another model live in another vector space, score 0
	// in cosineSimilarity via the dimension guard, and would otherwise stay invisible to
	// semantic recall forever because nothing re-embeds them).
	ListNeedingEmbedding(ctx context.Context, workspaceID uuid.UUID, model string, limit int) ([]domain.Memory, error)
	// ListNotYetChunked returns up to limit memories in workspaceID that have no memory_chunks
	// rows (ADR-0002 backfill). Deliberately independent of embedding_model: a memory
	// embedded through the pre-chunking single-vector path already carries the current model's
	// name in embedding_model, so ListNeedingEmbedding's filter would never select it — this
	// query selects on chunk existence instead, which is also what makes repeated calls
	// naturally resumable (a memory chunked by an earlier call is excluded by construction, no
	// separate cursor to track).
	ListNotYetChunked(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.Memory, error)
	// ListNeedingRechunk returns up to limit memories in workspaceID whose stored chunk
	// offsets no longer index their current content — the rows still embedded under the
	// pre-#494 scheme, where the composite `key + " " + content + " " + tags` was chunked as a
	// whole instead of content alone.
	//
	// A THIRD selection query rather than a tweak to either of the two above, because neither
	// can see these rows: they have chunks (ListNotYetChunked excludes them by construction)
	// and those chunks carry the current model's name (ListNeedingEmbedding's mismatch filter
	// never fires). Nothing about the damage is visible in a column the write path maintains,
	// which is why the predicate reads chunk offsets instead — see the implementation's doc
	// for what that proves and the one thing it does not.
	ListNeedingRechunk(ctx context.Context, workspaceID uuid.UUID, limit int) ([]domain.Memory, error)
	// CountNeedingRechunk returns the FULL remaining count of memories matching
	// ListNeedingRechunk's predicate, uncapped by any batch limit — so convergence can be
	// judged against the damaged population directly instead of against the repair job's own
	// processed-count, which is the number that lies when a selector misses its patients.
	CountNeedingRechunk(ctx context.Context, workspaceID uuid.UUID) (int, error)
	// FindByShortID returns the first memory in workspaceID whose UUID starts with prefix (6–12 lowercase hex chars).
	// Returns nil without error when no match is found.
	FindByShortID(ctx context.Context, workspaceID uuid.UUID, prefix string) (*domain.Memory, error)
	// SetArchived marks a memory as archived (true) or unarchived (false) by ID.
	SetArchived(ctx context.Context, id uuid.UUID, archived bool) error
	// SetArchivedWithRevision is the hand archive/unarchive: flips
	// archived, bumps version and records a revision with the reason in one
	// transaction. nil, nil when the memory does not exist.
	SetArchivedWithRevision(ctx context.Context, id uuid.UUID, archived bool, reason string, actorAgentID, actorUserID *uuid.UUID) (*domain.MemoryArchiveResult, error)
	// GetHandArchivedByKey returns the hand-archived memory at a natural key
	// (GetByKey identity), or nil.
	GetHandArchivedByKey(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID, key string, scope domain.MemoryScope) (*domain.Memory, error)
	// ListByKey returns every memory with exactly this key (exact-key read).
	ListByKey(ctx context.Context, lookup domain.MemoryKeyLookup) ([]domain.Memory, error)
	// FindByThreadID returns non-archived memories in workspaceID whose thread_id
	// matches, excluding the memory identified by excludeID (the calling memory).
	// Used by Amendment 2 to create same-thread relates_to edges.
	FindByThreadID(ctx context.Context, workspaceID uuid.UUID, threadID string, excludeID uuid.UUID) ([]domain.Memory, error)
	// FindBySourceTaskIDs returns non-archived memories in workspaceID whose
	// source_task_id is one of the given task UUIDs.
	// Used by Amendment 3 to create task-graph derived_from edges.
	FindBySourceTaskIDs(ctx context.Context, workspaceID uuid.UUID, sourceTaskIDs []uuid.UUID) ([]domain.Memory, error)
	// ArchiveStaleWorkspaceCheckpoints sets archived=true for workspace-scoped session-checkpoint
	// memories older than olderThan with importance_score < maxImportance.
	// Never archives entries tagged canonical/owner-decision/kind:decision/kind:incident.
	// Called from the 6h memory cleanup scheduler.
	ArchiveStaleWorkspaceCheckpoints(ctx context.Context, olderThan time.Duration, maxImportance float64) (int64, error)
	// FindPinned returns all non-archived memories tagged kind:pinned in the workspace.
	// If projectID is non-nil, both workspace-scoped and project-scoped pinned memories are returned.
	FindPinned(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]domain.Memory, error)
	// ExpireByValidUntil archives (status='archived', freshness_score=0.0) memories whose
	// valid_until is in the past and whose status is not already archived or superseded.
	// Batch cap: 500 rows per call (idempotent: safe to run multiple times).
	ExpireByValidUntil(ctx context.Context) (int64, error)
	// MarkStaleByAge marks active memories as stale (status='stale', freshness_score=0.25)
	// when they haven't been updated in staleAfter and were created after epoch.
	// The epoch gate prevents a mass-stale avalanche on first deploy.
	// Batch cap: 500 rows per call (idempotent).
	MarkStaleByAge(ctx context.Context, epoch time.Time, staleAfter time.Duration) (int64, error)
	// SetMemoryStatus updates the status, superseded_by, and freshness_score of a single memory.
	// freshness_score is derived from status.StatusFreshnessScore().
	SetMemoryStatus(ctx context.Context, id uuid.UUID, status domain.MemoryStatus, supersededBy *uuid.UUID) error
	// ListCreatedSince returns memories that have a stored embedding and were created at or after
	// since, ordered by created_at DESC, capped at limit. Used by the reconciler linker phase.
	ListCreatedSince(ctx context.Context, since time.Time, limit int) ([]domain.Memory, error)
	// FullTextSearchRanked performs BM25-style full-text search using the 'english' dictionary
	// and ts_rank_cd computed over (content || key). Unlike FullTextSearch (simple dictionary,
	// pre-built search_vector), this arm uses linguistic stemming and stopword removal for
	// higher recall precision. ExcludeSuperseded (status != 'superseded') is always enforced,
	// as is the shared scope/tags eligibility filter — the SAME filter VectorSearch applies.
	// Used as the sparse BM25 arm in the RRF fusion of service.Recall.
	FullTextSearchRanked(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, query string, filter domain.MemorySearchFilter, limit int) ([]domain.ScoredMemory, error)
	// ListReviewNeeded returns up to limit memories with status='review_needed', across all
	// workspaces, ordered by created_at ASC (oldest-waiting first). Used by the reconciler's
	// nightly review-triage phase (plan:1.11) to finally act on the backlog
	// nothing else revisits: runLinker's decision engine only ever looks at memories created
	// in the last 24h, so a memory it once parked at review_needed is never looked at again by
	// that phase, no matter how much newer evidence accumulates later.
	ListReviewNeeded(ctx context.Context, limit int) ([]domain.Memory, error)
	// FindNewerMatch returns the single most-recently-created memory in workspaceID that either
	// shares the exact same key, or (when contentSimhash is non-nil) the exact same
	// content_simhash AND the same content (whitespace-collapsed, trimmed), was created
	// strictly after after, is not excludeID itself, and is currently in a "settled" status
	// (active or stale — NOT archived, superseded, conflicted, or itself review_needed: an
	// undecided row is not a fit candidate to declare something else superseded by).
	// Returns nil, nil when no such row exists.
	//
	// An equal simhash alone is not proof of a duplicate: 64 bits collide for unrelated
	// texts (all short texts hash to 0, and the pre-fix hash clustered long texts), and a
	// match here supersedes the older row (#37d7268f).
	FindNewerMatch(ctx context.Context, workspaceID uuid.UUID, key string, contentSimhash *int64, content string, excludeID uuid.UUID, after time.Time) (*domain.Memory, error)
	// AppendTag adds tag to a memory's tags array if not already present (idempotent — a
	// second call with the same tag is a no-op), and bumps updated_at.
	AppendTag(ctx context.Context, id uuid.UUID, tag string) error
	// TouchAccessed batch-updates last_accessed_at (1-hour idempotency window, same as the
	// UpdatedAt convention elsewhere) for exactly the ids given — no-op on an empty slice.
	//
	// Callers MUST pass only rows that were actually delivered to whoever asked, not an
	// arm's own oversized candidate pool: last_accessed_at is the "no обращений" signal
	// runReviewTriage's stale branch keys off, and a row that was fetched
	// as a candidate but never made it into a response was never "accessed" in any sense
	// that should keep it out of stale — see memoryService.RecallWithStats, the sole caller,
	// which calls this alongside BoostRelevance on the final trimmed `merged` set.
	TouchAccessed(ctx context.Context, ids []uuid.UUID) error
}

// MemoryChunkRepository stores and retrieves per-chunk embeddings for long
// memories (ADR-0002) — see domain.MemoryChunk.
type MemoryChunkRepository interface {
	// ReplaceChunks atomically replaces every chunk for memoryID with chunks
	// (delete existing rows + insert the new batch in one transaction). This
	// is what makes re-embedding a memory idempotent: the chunker is
	// deterministic, so re-running it and replacing wholesale is always safe,
	// no content hashing needed. An empty chunks slice just clears the memory's
	// rows (e.g. if it shrank below the chunking threshold).
	ReplaceChunks(ctx context.Context, memoryID uuid.UUID, chunks []domain.MemoryChunk) error
	// ListByMemoryIDs returns every chunk row for the given memory IDs, in no
	// particular order. Never joins to memories.content — callers needing the
	// full memory (e.g. to hydrate top-N results) fetch that separately.
	ListByMemoryIDs(ctx context.Context, memoryIDs []uuid.UUID) ([]domain.MemoryChunk, error)
	// MemoryIDsWithChunks reports which of the given memory IDs have at least
	// one chunk row. Lets the read path fall back to memories.embedding for a
	// memory not yet migrated to chunked storage (mid-backfill, or a memory
	// short enough it was never chunked).
	MemoryIDsWithChunks(ctx context.Context, memoryIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

// MemoryEdgeRepository manages directed, typed edges in the memory Knowledge Graph.
type MemoryEdgeRepository interface {
	// UpsertEdge inserts a new edge or updates weight/last_traversed_at on conflict (from, to, type).
	UpsertEdge(ctx context.Context, edge *domain.MemoryEdge) error
	// ReinforceEdge increments weight by 0.1 (capped at 5.0) and sets last_traversed_at=NOW()
	// for the edge identified by (fromID, toID, relType). No-op if the edge does not exist.
	ReinforceEdge(ctx context.Context, fromID, toID uuid.UUID, relType domain.MemoryEdgeRelationshipType) error
	// DecayWeights applies geometric decay (×0.95) to edges not traversed in >30 days.
	DecayWeights(ctx context.Context) (int64, error)
	// PruneDeadEdges deletes edges with weight < 0.1.
	PruneDeadEdges(ctx context.Context) (int64, error)
	// GetNeighbors returns edges connected to any of the given memory IDs
	// (bidirectional: memory_from_id ∈ ids OR memory_to_id ∈ ids) with weight >= weightThreshold,
	// ordered by weight DESC and capped at limit rows (defaults to 200 when <= 0).
	// Confined to workspaceID so BFS expansion cannot hop out of the caller's tenant.
	// Used by RecallGraph BFS expansion across the KG.
	GetNeighbors(ctx context.Context, ids []uuid.UUID, workspaceID uuid.UUID, weightThreshold float64, limit int) ([]domain.MemoryEdge, error)
}
