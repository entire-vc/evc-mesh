package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/embedding"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type memoryService struct {
	memRepo     repository.MemoryRepository
	edgeRepo    repository.MemoryEdgeRepository
	embedder    embedding.Embedder
	projectRepo repository.ProjectRepository // optional; nil → slug resolution skipped
	// workspaceRepo backs enforceReservedTags. Unlike the other optional repos
	// above, nil here does NOT skip the check it backs — a reserved-tag write
	// is refused when there is no way to confirm the workspace is privileged,
	// exactly as when the workspace IS resolved but is_bench is false. See
	// enforceReservedTags.
	workspaceRepo repository.WorkspaceRepository
	taskRepo      repository.TaskRepository           // optional; nil → Amendments 2 & 3 skipped
	depRepo       repository.TaskDependencyRepository // optional; nil → depends_on bridge skipped
	docRepo       repository.DocumentChunkRepository  // optional; nil or docRecall=false → recall ignores Mesh Docs
	docRecall     bool                                // DOC_INDEX_RECALL
	chunkRepo     repository.MemoryChunkRepository    // optional; nil → legacy single-vector embed path (memories.embedding)
	halfLifeDays  float64                             // half-life for exp decay; default defaultHalfLifeDays
	embedSem      chan struct{}                       // optional bound on concurrent embed goroutines; nil = unbounded (default)

	// RRF arm weights, resolved once at construction. Held per-service rather than as
	// package globals so a weight sweep cannot race across concurrently-built services
	// and so tests can set them without mutating process state.
	rrfVectorWeight float64
	rrfTextWeight   float64
	quotaSvc        QuotaService
}

// SetQuotaService wires optional quota enforcement into memory creation.
func (s *memoryService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// MemoryServiceOption configures a MemoryService.
type MemoryServiceOption func(*memoryService)

// MemoryWithProjectRepo enables automatic project-tag resolution. When a memory is written
// with a project:<slug> tag but no explicit project_id, Remember() looks up the project
// by canonical slug and sets project_id. Pass nil to disable (default when omitted).
func MemoryWithProjectRepo(pr repository.ProjectRepository) MemoryServiceOption {
	return func(s *memoryService) {
		s.projectRepo = pr
	}
}

// MemoryWithWorkspaceRepo enables the reserved-tag guard (enforceReservedTags):
// a write carrying a reserved tag (e.g. `lme-bench`) is only accepted into a
// workspace flagged is_bench. Omitting this option does NOT disable the guard
// — it makes every reserved-tag write fail closed, since there is then no way
// to confirm any workspace is privileged. Production wiring always sets this.
func MemoryWithWorkspaceRepo(wr repository.WorkspaceRepository) MemoryServiceOption {
	return func(s *memoryService) {
		s.workspaceRepo = wr
	}
}

// MemoryWithTaskRepo enables Amendment 2 (thread_id edges) and Amendment 3 (task-graph
// bridge) by allowing the memory service to look up source task metadata.
func MemoryWithTaskRepo(tr repository.TaskRepository) MemoryServiceOption {
	return func(s *memoryService) {
		s.taskRepo = tr
	}
}

// MemoryWithDepRepo enables the depends_on part of Amendment 3. When set, the memory
// service also creates derived_from edges for tasks in the depends_on set of the source task.
func MemoryWithDepRepo(dr repository.TaskDependencyRepository) MemoryServiceOption {
	return func(s *memoryService) {
		s.depRepo = dr
	}
}

// MemoryWithDocIndex lets Recall also search chunks of Mesh Docs.
// recall=false (the default, DOC_INDEX_RECALL unset) leaves Recall byte-for-byte
// as it was: the doc arms never run.
func MemoryWithDocIndex(repo repository.DocumentChunkRepository, recall bool) MemoryServiceOption {
	return func(s *memoryService) {
		s.docRepo = repo
		s.docRecall = recall && repo != nil
	}
}

// MemoryWithChunkRepo switches the embed write path (embedAndStore, BatchEmbed) from
// the legacy single-vector memories.embedding column to per-chunk storage in
// memory_chunks (ADR-0002). Without this option, a memory longer than the embedder's
// input window (~2000 chars / 512 tokens for the prod TEI endpoint) only ever gets
// embedded from its first ~15%. Omit only in tests exercising the
// legacy path directly; production wiring always sets this.
func MemoryWithChunkRepo(cr repository.MemoryChunkRepository) MemoryServiceOption {
	return func(s *memoryService) {
		s.chunkRepo = cr
	}
}

// MemoryWithEmbedConcurrency bounds how many embedAndStore goroutines may call the
// embedder concurrently. A burst of writes against a slow, CPU-bound embedder (e.g. a
// self-hosted TEI server) can otherwise stampede it: every write fires its own goroutine
// with no limit, the embedder's own concurrency semaphore starts rejecting requests,
// survivors queue, and the embed HTTP client's timeout trips before a response arrives.
// n <= 0 leaves embedding unbounded (today's exact behavior, and the default when this
// option is omitted).
func MemoryWithEmbedConcurrency(n int) MemoryServiceOption {
	return func(s *memoryService) {
		if n > 0 {
			s.embedSem = make(chan struct{}, n)
		}
	}
}

// NewMemoryService returns a new MemoryService.
// embedder may be embedding.NewNoopEmbedder() when vector search is not configured;
// all vector operations are skipped gracefully in that case.
// Optional MemoryServiceOption values (e.g. MemoryWithProjectRepo) extend behaviour.
func NewMemoryService(memRepo repository.MemoryRepository, edgeRepo repository.MemoryEdgeRepository, embedder embedding.Embedder, opts ...MemoryServiceOption) MemoryService {
	if embedder == nil {
		embedder = embedding.NewNoopEmbedder()
	}
	halfLife := defaultHalfLifeDays
	if v := os.Getenv("MEMORY_RECALL_HALF_LIFE_DAYS"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			halfLife = f
		}
	}
	s := &memoryService{
		memRepo:         memRepo,
		edgeRepo:        edgeRepo,
		embedder:        embedder,
		halfLifeDays:    halfLife,
		rrfVectorWeight: envFloatOrDefault("MEMORY_RECALL_RRF_VECTOR_WEIGHT", defaultRRFVectorWeight),
		rrfTextWeight:   envFloatOrDefault("MEMORY_RECALL_RRF_TEXT_WEIGHT", defaultRRFTextWeight),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Remember upserts a memory entry. It returns "created" if the key did not exist before,
// or "updated" if an existing entry was overwritten.
// After a successful upsert, it asynchronously embeds the content when an embedder is configured.
func (s *memoryService) Remember(ctx context.Context, mem *domain.Memory, intent domain.MemoryWriteIntent, checks ...MemoryProjectWriteCheck) (RememberResult, error) {
	if mem.Key == "" {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"key": "key is required",
		})
	}
	if !keySlugRegex.MatchString(mem.Key) {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"key": "key must match pattern ^[a-z0-9][a-z0-9-]*[a-z0-9]$ (lowercase alphanumeric with hyphens)",
		})
	}
	if mem.Content == "" {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"content": "content is required",
		})
	}

	// A memory with no stated reason is the cheapest thing to write and the
	// most expensive thing to read later: the next agent gets an assertion with
	// no way to judge why it was made or whether it still holds.
	//
	// Two measurements three weeks apart (2026-08-21 and 2026-09-14)
	// found fleet-wide compliance plateaued at 38-64% with no upward trend — the
	// tool-schema hint alone ("optional today, about to become required") does
	// not move agent behaviour. Flipping straight to enforce at that compliance
	// would reject the majority of fleet remember() calls the moment the flag
	// changed, so enforce stays reserved for a later, separately-decided task
	// warn is the intermediate step: the write still succeeds, but
	// the caller is told, and the omission is logged so per-agent compliance can
	// be tracked (see requireMemoryReasonMode's doc and memory_revisions.reason).
	reasonMode := requireMemoryReasonMode()
	reasonMissing := strings.TrimSpace(intent.Reason) == ""
	if reasonMode == memoryReasonEnforce && reasonMissing {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"reason": "reason is required: say what this memory is for, so a future thread can judge whether it still applies; memory was not written",
		})
	}
	var reasonWarning string
	if reasonMode == memoryReasonWarn && reasonMissing {
		reasonWarning = "reason missing — this will be required soon (MESH_MEMORY_REQUIRE_REASON=enforce); write succeeded, but say what this memory is for next time"
		// Grep-able signal for per-agent compliance tracking independent of the
		// memory_revisions table (which already carries reason=NULL + actor_agent_id
		// for the same event, but isn't something a log-based alert can watch).
		slog.Warn("memory: missing reason in warn mode", "agent_id", slogUUID(intent.ActorAgentID), "workspace_id", mem.WorkspaceID, "key", mem.Key)
	}

	// Write-path sanitizer. Memory written here is injected into other agents'
	// context on their next recall, so content that carries an instruction or a
	// live credential is refused with a named reason rather than stored. Runs
	// before any repository work so a refused write touches nothing, and covers
	// SetProjectKnowledge too — that path builds a domain.Memory and calls
	// straight through here. See memory_sanitizer.go for what this does NOT
	// catch; it is a partial control and must not be sold as more than that.
	if v := scanMemoryContent(mem.Content); v != nil {
		if memorySanitizerDisabled() {
			slog.Warn("memory: sanitizer disabled, allowing violating write", "env", memorySanitizerDisabledEnv, "key", mem.Key, "violation", v.Label)
		} else {
			return RememberResult{}, apierror.ValidationError(map[string]string{
				"content": v.Error(),
			})
		}
	}

	if mem.WorkspaceID == uuid.Nil {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"workspace_id": "workspace_id is required",
		})
	}

	// Validate relevance ∈ [0, 1].
	if mem.Relevance < 0 || mem.Relevance > 1 {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"relevance": "relevance must be between 0 and 1",
		})
	}
	// Default relevance for new memories.
	if mem.Relevance == 0 {
		mem.Relevance = 1.0
	}

	// Validate tags.
	if len(mem.Tags) > 20 {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"tags": "maximum 20 tags allowed",
		})
	}
	for _, tag := range mem.Tags {
		if len(tag) > 64 {
			return RememberResult{}, apierror.ValidationError(map[string]string{
				"tags": fmt.Sprintf("each tag must be 64 bytes or fewer (got %d bytes / %d characters)", len(tag), utf8.RuneCountInString(tag)),
			})
		}
	}
	if err := s.enforceReservedTags(ctx, mem); err != nil {
		return RememberResult{}, err
	}

	// Validate expires_at: if provided it must be in the future.
	if mem.ExpiresAt != nil && !mem.ExpiresAt.After(time.Now()) {
		return RememberResult{}, apierror.ValidationError(map[string]string{
			"expires_at": "expires_at must be in the future",
		})
	}

	// Apply default expires_at policy when not explicitly provided.
	if mem.ExpiresAt == nil {
		mem.ExpiresAt = defaultExpiresAt(mem.Scope, mem.Tags)
	}

	// A caller-supplied project_id only means something when scope=project:
	// GetByKey's identity for workspace/agent scope never includes it, and the
	// project-scoped recall filter (project_id = $N, no OR scope='workspace')
	// makes a stray project_id on a workspace-scope row silently invisible to
	// any agent recalling from a DIFFERENT project than the one it happened to
	// carry. Both known auto-stamp sources (resolveProjectSlug below, and the
	// MCP client's active-task auto-populate, evc-mesh-mcp#44) were already
	// gated to scope==project — but neither gate stops a caller from passing
	// project_id EXPLICITLY alongside scope=workspace/agent. Measured live
	// 2026-07-30: 4 new such rows landed within ~1h of both auto-stamp fixes
	// being deployed (an internal ticket cleanup regressing again, F3).
	// Normalize unconditionally, before identity lookup, so no future caller
	// or code path can reintroduce the drift the cleanup already paid for once.
	if mem.Scope != domain.ScopeProject {
		mem.ProjectID = nil
	}

	// Cache the source-task lookup — used by the project_id inference fallback
	// right below, by thread_id propagation, and by the Amendment 2/3 edge hooks
	// further down. One query, three consumers. Moved up from its original spot
	// (just before Upsert) so the project_id fallback can use it; the two other
	// consumers are unaffected since this is a read-only lookup.
	var sourceTask *domain.Task
	if mem.SourceTaskID != nil && s.taskRepo != nil {
		if task, taskErr := s.taskRepo.GetByID(ctx, *mem.SourceTaskID); taskErr == nil && task != nil {
			sourceTask = task
		}
	}

	// ── Slug resolution: if no project_id given but tags contain exactly one
	// resolvable project:<slug>, look up the project and populate project_id. ──
	// Scoped to scope=project only: identity for workspace/agent scope does not
	// include project_id (see GetByKey), so auto-populating it there would just
	// re-create the "workspace record incoherently carries a project_id" bug
	// this fix removes — 544 of 1186 active workspace-scoped rows had exactly
	// that shape before the scope-identity fix.
	if mem.Scope == domain.ScopeProject && mem.ProjectID == nil && s.projectRepo != nil {
		if slug, ok := resolveProjectSlug(mem.Tags); ok {
			if proj, lookupErr := s.projectRepo.GetBySlug(ctx, mem.WorkspaceID, slug); lookupErr == nil && proj != nil {
				mem.ProjectID = &proj.ID
			}
		}
	}

	// ── source_task_id fallback: if the tag resolution above didn't resolve a
	// project_id, but the write carries a source_task_id, inherit the task's
	// project. an internal ticket (plan:1.11): 87% of memories were missing
	// project_id, and the dominant write shape is the MCP client's active-task
	// auto-populate (evc-mesh-mcp#44), which stamps source_task_id — not a
	// project:<slug> tag. Tag resolution alone only ever covered writes an
	// agent tagged by hand. Same scope=project gate as the slug path above, for
	// the same reason (project_id is meaningless outside scope=project — see
	// the unconditional-nil normalization right above this block).
	if mem.Scope == domain.ScopeProject && mem.ProjectID == nil && sourceTask != nil && sourceTask.ProjectID != uuid.Nil {
		pid := sourceTask.ProjectID
		mem.ProjectID = &pid
	}

	// The destination may have been inferred from a project tag or a source task.
	if mem.ProjectID != nil {
		for _, check := range checks {
			if err := check(*mem.ProjectID); err != nil {
				return RememberResult{}, err
			}
		}
	}

	// Determine whether this is a create or update by checking for an existing entry.
	existing, err := s.memRepo.GetByKey(ctx, mem.WorkspaceID, mem.ProjectID, mem.AgentID, mem.Key, mem.Scope)
	if err != nil {
		return RememberResult{}, fmt.Errorf("memory remember: lookup existing: %w", err)
	}

	// A hand-archived row is not "current" for GetByKey, yet it IS this key: a
	// remember must update it in place and leave it archived, not create a live
	// duplicate beside it. Bringing it back is a separate, recorded decision
	// (POST /memories/:id/unarchive), never a side effect of a write.
	archivedTarget := false
	if existing == nil {
		archived, archErr := s.memRepo.GetHandArchivedByKey(ctx, mem.WorkspaceID, mem.ProjectID, mem.AgentID, mem.Key, mem.Scope)
		if archErr != nil {
			return RememberResult{}, fmt.Errorf("memory remember: lookup archived: %w", archErr)
		}
		if archived != nil {
			existing = archived
			archivedTarget = true
		}
	}

	outcome := "created"
	if existing != nil {
		outcome = "updated"
		// Preserve the original ID so the upsert constraint matches.
		mem.ID = existing.ID
		// Upsert never writes the archived column; report what is stored.
		mem.Archived = existing.Archived
	}

	// Compute importance_score when not explicitly set by the caller.
	if mem.ImportanceScore == 0 {
		mem.ImportanceScore = computeImportanceScore(mem.Tags, mem.Content)
	}
	// Reinforcement: if re-asserting a known memory (≥80% tag overlap), boost the score.
	if existing != nil && tagOverlapRatio(existing.Tags, mem.Tags) >= 0.8 {
		mem.ImportanceScore += 0.1
		if mem.ImportanceScore > 1.0 {
			mem.ImportanceScore = 1.0
		}
	}

	// Set health lifecycle defaults for new memories written via Remember().
	if mem.Status == "" {
		mem.Status = domain.MemoryStatusActive
	}
	if mem.FreshnessScore == 0 && mem.Status == domain.MemoryStatusActive {
		mem.FreshnessScore = 1.0
	}

	// ── Simhash: compute and store the 64-bit fingerprint ──────────────────────
	// Stored for the 6-hourly reconciler's consolidation pass. It is no longer
	// consulted at write time; see the note below.
	hash := ComputeSimhash(mem.Content)
	mem.ContentSimhash = &hash

	// Write-time near-duplicate reporting was REMOVED here on 2026-08-20
	// after measuring it against 100 live memories: at the shipped
	// threshold of 10 bits it fired on 19.7% of unrelated prose pairs, gave 91%
	// of memories at least one "near-duplicate" partner, and carried 7.6%
	// precision. No threshold fixes it — real duplicates span 1..12 bits and
	// unrelated prose spans 2..28, so the ranges overlap across almost the whole
	// useful band, and returning the distance alongside the key would not help a
	// caller decide either. A field that is wrong 92% of the time does not just
	// fail to inform; it teaches its readers to skip that part of the response,
	// and the next signal put there inherits the habit.
	//
	// The simhash itself is still computed and stored above: the 6-hourly
	// reconciler uses it for consolidation, which is a different question asked
	// over a different population, and is not affected by this removal.

	// Propagate thread_id from the source task when the caller has not set it explicitly.
	// (sourceTask was already looked up above, for the project_id inference fallback.)
	if sourceTask != nil && mem.ThreadID == nil {
		mem.ThreadID = sourceTask.ThreadID
	}

	if s.quotaSvc != nil {
		if err := s.quotaSvc.WithMemoryWriteQuota(ctx, mem.WorkspaceID, func(txCtx context.Context) (bool, error) {
			// Re-check inside the workspace lock so concurrent upserts on the
			// same key update in place instead of hitting a false 402 at cap.
			cur, lookupErr := s.memRepo.GetByKey(txCtx, mem.WorkspaceID, mem.ProjectID, mem.AgentID, mem.Key, mem.Scope)
			if lookupErr != nil {
				return false, fmt.Errorf("memory remember: lookup existing: %w", lookupErr)
			}
			curArchived := false
			if cur == nil {
				arch, archErr := s.memRepo.GetHandArchivedByKey(txCtx, mem.WorkspaceID, mem.ProjectID, mem.AgentID, mem.Key, mem.Scope)
				if archErr != nil {
					return false, fmt.Errorf("memory remember: lookup archived: %w", archErr)
				}
				if arch != nil {
					cur = arch
					curArchived = true
				}
			}
			if cur != nil {
				existing = cur
				archivedTarget = curArchived
				outcome = "updated"
				mem.ID = cur.ID
				mem.Archived = cur.Archived
				return false, nil
			}
			existing = nil
			archivedTarget = false
			outcome = "created"
			mem.ID = uuid.Nil
			mem.Archived = false
			return true, nil
		}, func(txCtx context.Context) error {
			return s.memRepo.Upsert(txCtx, mem, intent)
		}); err != nil {
			var conflict *domain.MemoryVersionConflictError
			var apiErr *apierror.Error
			if errors.As(err, &conflict) || errors.As(err, &apiErr) {
				return RememberResult{}, err
			}
			return RememberResult{}, fmt.Errorf("memory remember: upsert: %w", err)
		}
	} else if err := s.memRepo.Upsert(ctx, mem, intent); err != nil {
		// A lost conditional write is the caller's answer, not an internal
		// failure: it is returned unwrapped so the handler can map it to 409
		// and hand the caller both version numbers.
		var conflict *domain.MemoryVersionConflictError
		if errors.As(err, &conflict) {
			return RememberResult{}, err
		}
		return RememberResult{}, fmt.Errorf("memory remember: upsert: %w", err)
	}

	// Async embedding — fire and forget, non-fatal. The row is invisible to the
	// dense recall arm until this goroutine lands (see EmbeddingPending's doc);
	// embeddingPending is reported to the caller below regardless of how long
	// the goroutine actually takes.
	embeddingPending := !embedding.IsNoop(s.embedder)
	if embeddingPending {
		memID := mem.ID
		prefix := mem.Key + " " + strings.Join(mem.Tags, " ") + " "
		go s.embedAndStore(memID, mem.Content, prefix)
	}

	// ── Hook 1: relates_to edge on semantic tag overlap ≥60% ─────────────────
	// Only non-generic tags are compared: kind:*, owner:*, project:*, phase:*
	// prefixes and common utility words are excluded to prevent all memories in
	// the same project from becoming a fully-connected clique.
	if s.edgeRepo != nil && len(mem.Tags) > 0 {
		semanticTags := filterSemanticTags(mem.Tags)
		if len(semanticTags) > 0 {
			if candidates, scanErr := s.memRepo.FindByScope(ctx, mem.WorkspaceID, mem.ProjectID, string(mem.Scope), 200); scanErr == nil {
				for _, candidate := range candidates {
					if candidate.ID == mem.ID {
						continue
					}
					candidateSemantic := filterSemanticTags([]string(candidate.Tags))
					if len(candidateSemantic) == 0 {
						continue
					}
					if tagOverlapRatio(candidateSemantic, semanticTags) >= 0.6 {
						edge := &domain.MemoryEdge{
							MemoryFromID:     mem.ID,
							MemoryToID:       candidate.ID,
							RelationshipType: domain.EdgeRelatesTo,
							Weight:           0.5,
							WorkspaceID:      mem.WorkspaceID,
						}
						_ = s.edgeRepo.UpsertEdge(ctx, edge)
					}
				}
			}
		}
	}

	// ── Hook 3: derived_from edge when kind:incident memory references another memory ──
	if s.edgeRepo != nil {
		hasIncidentTag := false
		for _, t := range mem.Tags {
			if t == "kind:incident" || t == "incident" {
				hasIncidentTag = true
				break
			}
		}
		if hasIncidentTag {
			for _, ref := range extractShortIDs(mem.Content) {
				target, findErr := s.memRepo.FindByShortID(ctx, mem.WorkspaceID, ref)
				if findErr != nil || target == nil || target.ID == mem.ID {
					continue
				}
				edge := &domain.MemoryEdge{
					MemoryFromID:     mem.ID,
					MemoryToID:       target.ID,
					RelationshipType: domain.EdgeDerivedFrom,
					Weight:           1.0,
					WorkspaceID:      mem.WorkspaceID,
				}
				_ = s.edgeRepo.UpsertEdge(ctx, edge)
			}
		}
	}

	// ── Amendment 2: same-thread relates_to edges (weight=1.0) ───────────────────
	// Memories created during the same fiddler thread share a thread_id propagated
	// from the source task. They are strongly related (same work session) so get
	// a higher weight than the tag-overlap Hook 1.
	if s.edgeRepo != nil && mem.ThreadID != nil && *mem.ThreadID != "" {
		if threadMems, tErr := s.memRepo.FindByThreadID(ctx, mem.WorkspaceID, *mem.ThreadID, mem.ID); tErr == nil {
			for _, candidate := range threadMems {
				edge := &domain.MemoryEdge{
					MemoryFromID:     mem.ID,
					MemoryToID:       candidate.ID,
					RelationshipType: domain.EdgeRelatesTo,
					Weight:           1.0,
					WorkspaceID:      mem.WorkspaceID,
				}
				_ = s.edgeRepo.UpsertEdge(ctx, edge)
			}
		}
	}

	// ── Amendment 3: task-graph bridge derived_from edges (weight=0.7) ───────────
	// The Mesh task graph (parent_task / depends_on) is a ready-made skeleton:
	// if memory A was produced while working on task X and task X depends on (or is
	// a subtask of) task Y, then memories from task Y are "ancestors" of memory A.
	if s.edgeRepo != nil && sourceTask != nil {
		var relatedTaskIDs []uuid.UUID
		if sourceTask.ParentTaskID != nil {
			relatedTaskIDs = append(relatedTaskIDs, *sourceTask.ParentTaskID)
		}
		if s.depRepo != nil {
			if deps, depErr := s.depRepo.ListByTask(ctx, *mem.SourceTaskID); depErr == nil {
				for _, dep := range deps {
					relatedTaskIDs = append(relatedTaskIDs, dep.DependsOnTaskID)
				}
			}
		}
		if len(relatedTaskIDs) > 0 {
			if relatedMems, findErr := s.memRepo.FindBySourceTaskIDs(ctx, mem.WorkspaceID, relatedTaskIDs); findErr == nil {
				for _, candidate := range relatedMems {
					if candidate.ID == mem.ID {
						continue
					}
					edge := &domain.MemoryEdge{
						MemoryFromID:     mem.ID,
						MemoryToID:       candidate.ID,
						RelationshipType: domain.EdgeDerivedFrom,
						Weight:           0.7,
						WorkspaceID:      mem.WorkspaceID,
					}
					_ = s.edgeRepo.UpsertEdge(ctx, edge)
				}
			}
		}
	}

	result := RememberResult{Outcome: outcome, Version: mem.Version, EmbeddingPending: embeddingPending, Warning: reasonWarning}
	if archivedTarget {
		result.Archived = true
		result.Hint = fmt.Sprintf("memory %s is archived: this write updated it, and it stays out of recall and get_memory "+
			"(include_archived=true still reads it); to restore it call archive_memory memory_id=%s archived=false reason=<why>", mem.ID, mem.ID)
	}
	return result, nil
}

// ExtractFromEvent inspects an event and its optional hint to decide whether to
// persist a memory. When hint.Persist is true, memory fields come from the hint.
// For auto-extract: context_update events whose payload contains context_type of
// "decision", "instruction", or "reference" are automatically stored.
func (s *memoryService) ExtractFromEvent(ctx context.Context, event *domain.EventBusMessage, hint *domain.MemoryHint) error {
	if event == nil {
		return nil
	}

	var mem *domain.Memory

	if hint != nil && hint.Persist {
		// Explicit persist request from hint.
		expiresAt, _ := parseDuration(hint.ExpiresIn)

		mem = &domain.Memory{
			WorkspaceID:   event.WorkspaceID,
			ProjectID:     &event.ProjectID,
			AgentID:       event.AgentID,
			Key:           hint.Key,
			Content:       event.Subject,
			Scope:         hint.Scope,
			Tags:          hint.Tags,
			SourceType:    domain.SourceAgent,
			SourceEventID: &event.ID,
			Relevance:     0.5,
			ExpiresAt:     expiresAt,
		}

		// Auto-generate key from subject if not provided.
		if mem.Key == "" {
			mem.Key = memorySlugify(event.Subject)
		}
	} else if string(event.EventType) == "context_update" {
		// Auto-extract from context_update events.
		mem = s.autoExtractFromContextUpdate(event)
	}

	if mem == nil {
		return nil
	}

	if mem.Key == "" {
		mem.Key = memorySlugify(event.Subject)
	}
	if mem.Key == "" || !keySlugRegex.MatchString(mem.Key) {
		// Cannot produce a valid key — skip silently.
		return nil
	}

	// Same sanitizer as the Remember path — this writes into the same table and
	// feeds the same recall, so leaving it uncovered would be a bypass of the
	// guard rather than an exemption from it. If anything this path needs it
	// MORE: the content is derived from an event payload, not authored by an
	// agent, so an injected instruction can arrive here without anyone having
	// typed it.
	//
	// Dropped rather than returned as an error, unlike Remember: there is no
	// caller to show a reason to, and failing the event would let one poisoned
	// event stall extraction for everything behind it.
	if v := scanMemoryContent(mem.Content); v != nil && !memorySanitizerDisabled() {
		slog.Warn("memory extract from event: dropping sanitized memory", "key", mem.Key, "error", v.Error())
		return nil
	}

	// hint.Tags is caller-supplied (an explicit persist request), so this is a
	// fourth write path into the same table and needs the same reserved-tag
	// screen as Remember/ImportMemories — see enforceReservedTags's own doc.
	// Dropped rather than returned as an error, matching the sanitizer check
	// just above: there is no caller here to show a validation error to.
	if err := s.enforceReservedTags(ctx, mem); err != nil {
		slog.Warn("memory extract from event: dropping reserved-tag memory", "key", mem.Key, "error", err)
		return nil
	}

	if s.quotaSvc != nil {
		if err := s.quotaSvc.WithMemoryWriteQuota(ctx, mem.WorkspaceID, func(txCtx context.Context) (bool, error) {
			cur, lookupErr := s.memRepo.GetByKey(txCtx, mem.WorkspaceID, mem.ProjectID, mem.AgentID, mem.Key, mem.Scope)
			if lookupErr != nil {
				return false, fmt.Errorf("memory extract from event: lookup existing: %w", lookupErr)
			}
			if cur != nil {
				mem.ID = cur.ID
				return false, nil
			}
			return true, nil
		}, func(txCtx context.Context) error {
			return s.memRepo.Upsert(txCtx, mem, domain.MemoryWriteIntent{
				Reason: "extracted from event payload",
			})
		}); err != nil {
			var apiErr *apierror.Error
			if errors.As(err, &apiErr) {
				return err
			}
			return fmt.Errorf("memory extract from event: upsert: %w", err)
		}
	} else if err := s.memRepo.Upsert(ctx, mem, domain.MemoryWriteIntent{
		Reason: "extracted from event payload",
	}); err != nil {
		return fmt.Errorf("memory extract from event: upsert: %w", err)
	}

	// Async embedding for auto-extracted memories.
	if mem.ID != uuid.Nil && !embedding.IsNoop(s.embedder) {
		memID := mem.ID
		prefix := mem.Key + " " + strings.Join(mem.Tags, " ") + " "
		go s.embedAndStore(memID, mem.Content, prefix)
	}

	return nil
}

// autoExtractFromContextUpdate auto-creates a memory when a context_update event
// has a payload with context_type = decision | instruction | reference.
func (s *memoryService) autoExtractFromContextUpdate(event *domain.EventBusMessage) *domain.Memory {
	if len(event.Payload) == 0 {
		return nil
	}

	var payload map[string]interface{}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return nil
	}

	contextType, _ := payload["context_type"].(string)
	switch contextType {
	case "decision", "instruction", "reference":
		// Valid auto-extract type.
	default:
		return nil
	}

	key := memorySlugify(event.Subject)
	if key == "" || !keySlugRegex.MatchString(key) {
		return nil
	}

	return &domain.Memory{
		WorkspaceID:   event.WorkspaceID,
		ProjectID:     &event.ProjectID,
		AgentID:       event.AgentID,
		Key:           key,
		Content:       event.Subject,
		Scope:         domain.ScopeProject,
		SourceType:    domain.SourceSystem,
		SourceEventID: &event.ID,
		Relevance:     0.3,
	}
}

// ImportMemories parses a YAML export document and upserts each memory entry.
// Returns the count of successfully imported memories.
func (s *memoryService) ImportMemories(ctx context.Context, workspaceID uuid.UUID, data []byte, checks ...MemoryProjectWriteCheck) (int, error) {
	var doc memoryExportDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return 0, apierror.BadRequest("invalid YAML: " + err.Error())
	}

	// Authorize the project destinations before importing any rows.
	projects := make(map[string]uuid.UUID)
	for _, item := range doc.Memories {
		if item.ProjectID == "" {
			continue
		}
		if _, seen := projects[item.ProjectID]; seen {
			continue
		}
		pid, err := uuid.Parse(item.ProjectID)
		if err != nil {
			continue
		}
		for _, check := range checks {
			if err := check(pid); err != nil {
				return 0, err
			}
		}
		projects[item.ProjectID] = pid
	}

	count := 0
	for _, item := range doc.Memories {
		if item.Key == "" || item.Content == "" {
			continue
		}
		if !keySlugRegex.MatchString(item.Key) {
			continue
		}

		scope := domain.MemoryScope(item.Scope)
		if scope == "" {
			scope = domain.ScopeWorkspace
		}

		var projID *uuid.UUID
		if pid, ok := projects[item.ProjectID]; ok {
			projID = &pid
		}

		sourceType := domain.MemorySourceType(item.SourceType)
		if sourceType == "" {
			sourceType = domain.SourceHuman
		}

		mem := &domain.Memory{
			WorkspaceID: workspaceID,
			ProjectID:   projID,
			Key:         item.Key,
			Content:     item.Content,
			Scope:       scope,
			Tags:        item.Tags,
			SourceType:  sourceType,
			Relevance:   0.5,
		}

		// Third write path into the same table, so the same guard applies. An
		// import blob is wholly caller-supplied and lands in every agent's
		// recall, which makes it the cheapest way to plant content in the
		// fleet's context if it were exempt.
		//
		// Skipped and counted out rather than failing the whole import: one bad
		// item should not discard a good blob, and the log line names the key
		// and the rule so the caller can find it.
		if v := scanMemoryContent(item.Content); v != nil && !memorySanitizerDisabled() {
			slog.Warn("memory import: skipping sanitized item", "key", item.Key, "error", v.Error())
			continue
		}

		// Reserved-tag screen, same as Remember/ExtractFromEvent. Does not risk
		// breaking a bench-workspace restore: enforceReservedTags is scoped to
		// the memory's OWN WorkspaceID (set two lines above from this call's
		// workspaceID parameter), so an import carrying `lme-bench`-tagged items
		// INTO the actual bench workspace (is_bench=true) passes through
		// unchanged — only landing such a tag in a NON-bench workspace is
		// rejected, which is the leak this guard exists to close. (The one
		// concrete restore artifact on file, <ops-repo>/docs/audit-2026-09/lme-bench-
		// purged.jsonl, is a raw per-row DB dump — id/workspace_id/.../version —
		// not this function's `memories:` YAML shape, so it was never actually
		// going to go through ImportMemories; this comment is about what THIS
		// function does to any YAML blob that does carry the tag, not a claim
		// about how that specific file gets restored.)
		// Skipped and counted out, matching the sanitizer check above.
		if err := s.enforceReservedTags(ctx, mem); err != nil {
			slog.Warn("memory import: skipping reserved-tag item", "key", item.Key, "error", err)
			continue
		}

		if s.quotaSvc != nil {
			if err := s.quotaSvc.WithMemoryWriteQuota(ctx, workspaceID, func(txCtx context.Context) (bool, error) {
				cur, lookupErr := s.memRepo.GetByKey(txCtx, workspaceID, mem.ProjectID, mem.AgentID, mem.Key, mem.Scope)
				if lookupErr != nil {
					return false, lookupErr
				}
				if cur != nil {
					mem.ID = cur.ID
					return false, nil
				}
				return true, nil
			}, func(txCtx context.Context) error {
				return s.memRepo.Upsert(txCtx, mem, domain.MemoryWriteIntent{
					Reason: "bulk import",
				})
			}); err != nil {
				var apiErr *apierror.Error
				if errors.As(err, &apiErr) && apiErr.ErrorCode == apierror.CodeQuotaExceeded {
					return count, err
				}
				slog.Warn("memory import: upsert failed", "key", item.Key, "error", err)
				continue
			}
		} else if err := s.memRepo.Upsert(ctx, mem, domain.MemoryWriteIntent{
			Reason: "bulk import",
		}); err != nil {
			slog.Warn("memory import: upsert failed", "key", item.Key, "error", err)
			continue
		}
		count++
	}

	return count, nil
}
