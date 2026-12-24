package reconciler

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/embedding"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

const (
	monitorBatchCap  = 500
	linkerWindowH    = 24 * time.Hour
	linkerMaxBatch   = 50 // max memories to process per linker run
	linkerCandidates = 20
	simThreshold     = 0.85
	autoActThreshold = 0.70
	highImportance   = float32(0.8)

	// LinkerSimhashMaxBits is the content simhash distance at which the linker
	// grants its +0.3 "same text" signal. On the #37d7268f corpus (50 unrelated
	// ru/en texts, 1225 pairs) 4 pairs (0.33%) fall within it and every 1–2 word
	// edit does (worst 8); TestLinkerSimhashMaxBits_Corpus pins both. The
	// post-deploy repair of supersedes decided on the old hash uses the same
	// value (MemoryRepo.RepairLinkerSimhashSupersedes).
	LinkerSimhashMaxBits = 10
	defaultStaleAfter    = 30 * 24 * time.Hour

	// reviewTriageBatchCap bounds one nightly runReviewTriage pass, mirroring the
	// existing monitorBatchCap style: a backlog bigger than the cap drains over
	// multiple nightly runs rather than in one go.
	reviewTriageBatchCap = 500
	// defaultReviewStaleAfter is the "no обращений" window from an internal ticket
	// (plan:1.11) — a review_needed memory untouched (no recall hit, no update)
	// for this long with no newer match is marked stale rather than active.
	defaultReviewStaleAfter = 60 * 24 * time.Hour
	// autoReviewedTag marks a review_needed row the nightly job resolved to
	// active on its own, so a later reader can tell it was auto-triaged rather
	// than written active in the first place.
	autoReviewedTag = "auto-reviewed"
)

// Config holds runtime configuration for MemoryReconciler.
type Config struct {
	// Epoch is the cold-start gate: only memories created after Epoch are eligible
	// for stale marking. Zero value means "use time.Now() on first run" (safe default).
	Epoch time.Time
	// StaleAfter is the inactivity window before a memory is marked stale.
	// Defaults to 30 days when zero.
	StaleAfter time.Duration
	// ReviewStaleAfter is the inactivity window used by the nightly review-triage
	// phase (runReviewTriage) to decide stale vs. active for a review_needed
	// memory with no newer match. Defaults to 60 days when zero.
	ReviewStaleAfter time.Duration
}

// MemoryReconciler runs the monitor, linker, and decision-engine phases for the
// memory freshness lifecycle. It plugs into the existing 6h scheduler in cmd/api/main.go.
type MemoryReconciler struct {
	memRepo          repository.MemoryRepository
	edgeRepo         repository.MemoryEdgeRepository
	embedder         embedding.Embedder
	epoch            time.Time
	staleAfter       time.Duration
	reviewStaleAfter time.Duration
}

// New creates a MemoryReconciler. If cfg.Epoch is zero, the current time is used
// (safe default: only future memories are eligible for stale marking).
// If cfg.StaleAfter is zero, defaults to 30 days. If cfg.ReviewStaleAfter is zero,
// defaults to 60 days.
// embedder may be nil (or embedding.NewNoopEmbedder()); linker phase is skipped when it is a noop.
func New(memRepo repository.MemoryRepository, edgeRepo repository.MemoryEdgeRepository, embedder embedding.Embedder, cfg Config) *MemoryReconciler {
	epoch := cfg.Epoch
	if epoch.IsZero() {
		epoch = time.Now()
	}
	staleAfter := cfg.StaleAfter
	if staleAfter == 0 {
		staleAfter = defaultStaleAfter
	}
	reviewStaleAfter := cfg.ReviewStaleAfter
	if reviewStaleAfter == 0 {
		reviewStaleAfter = defaultReviewStaleAfter
	}
	if embedder == nil {
		embedder = embedding.NewNoopEmbedder()
	}
	return &MemoryReconciler{
		memRepo:          memRepo,
		edgeRepo:         edgeRepo,
		embedder:         embedder,
		epoch:            epoch,
		staleAfter:       staleAfter,
		reviewStaleAfter: reviewStaleAfter,
	}
}

// Run executes the monitor and linker phases sequentially. Errors in one phase are
// logged but do not abort subsequent phases (monitor failure should not block linker).
// Plugs into the existing 6h scheduler in cmd/api/main.go.
func (r *MemoryReconciler) Run(ctx context.Context) error {
	if err := r.runMonitor(ctx); err != nil {
		slog.Error("reconciler monitor phase error", "error", err)
	}
	if !embedding.IsNoop(r.embedder) {
		if err := r.runLinker(ctx); err != nil {
			slog.Error("reconciler linker phase error", "error", err)
		}
	}
	return nil
}

// RunReviewTriage runs the nightly review_needed triage phase
// (plan:1.11) and returns its stats — see runReviewTriage's doc for the decision
// rules. Deliberately a separate entry point from Run(), on its own ~24h ticker in
// cmd/api/main.go, rather than folded into the 6-hourly Run(): the two answer
// different questions over different populations (Run() looks at recently-created
// memories; this walks the whole review_needed backlog) and a caller who wants to
// know "how did last night's triage go" should not have to disentangle it from
// Run()'s expire/stale/link counts.
func (r *MemoryReconciler) RunReviewTriage(ctx context.Context) (ReviewTriageStats, error) {
	return r.runReviewTriage(ctx)
}

// runMonitor executes the two bulk UPDATE steps (expire + stale detection).
func (r *MemoryReconciler) runMonitor(ctx context.Context) error {
	n, err := r.memRepo.ExpireByValidUntil(ctx)
	if err != nil {
		return fmt.Errorf("expire valid_until: %w", err)
	}
	if n > 0 {
		slog.Info("reconciler expired memories", "count", n)
	}

	n, err = r.memRepo.MarkStaleByAge(ctx, r.epoch, r.staleAfter)
	if err != nil {
		return fmt.Errorf("mark stale by age: %w", err)
	}
	if n > 0 {
		slog.Info("reconciler marked memories stale", "count", n, "stale_after", r.staleAfter)
	}
	return nil
}

// ReviewTriageStats reports the disposition of one runReviewTriage pass — the
// "статистика джоба в лог" requirement from an internal ticket (plan:1.11).
type ReviewTriageStats struct {
	// Considered is how many review_needed rows this run looked at (bounded by
	// reviewTriageBatchCap — a backlog larger than the cap needs more than one
	// nightly run to fully drain; that is a rate-limit, not a bug).
	Considered int
	Superseded int
	Stale      int
	Active     int
	// Errored counts rows this run could NOT classify (a repository call
	// failed). These rows are left exactly as they were — still
	// review_needed — and are retried on the next run. This is a distinct
	// bucket from Active on purpose: "processed and judged current" and
	// "not processed at all" must never be collapsed into the same number,
	// or a run that fails halfway looks identical in the log to a quiet
	// night with nothing to do (CLAUDE-workflow §0x — "не смог посмотреть"
	// must never read the same as "посмотрел, чисто").
	Errored int
}

// runReviewTriage is the nightly job for an internal ticket (plan:1.11): the reconciler's
// existing linker phase (runLinker, below) only ever compares memories created in the
// last 24h against similar history — a memory it parks at review_needed is never
// revisited by that phase once the 24h window passes, no matter what newer evidence
// piles up later. This phase closes that gap by walking the review_needed backlog
// itself, on its own cadence (see the caller in cmd/api/main.go for why this is wired
// as its own ~24h ticker rather than folded into the 6-hourly Run()).
//
// Per review_needed memory M, in order:
//  1. A newer memory sharing the same key, or the same content_simhash AND the same
//     content (an equal 64-bit hash alone is not a duplicate, #37d7268f), in a settled
//     status (active/stale) → M is superseded by it (reuses the same supersede() path
//     runLinker's decision engine uses, at confidence 1.0 — this is a direct match, not
//     a probabilistic one).
//  2. Otherwise, no access (recall hit) or update in reviewStaleAfter (60 days, per the
//     task) → M is marked stale.
//  3. Otherwise → M is marked active and tagged auto-reviewed, so a later reader can
//     tell this row was resolved by the nightly job rather than written that way.
//
// A repository error on one row is logged and counted in Stats.Errored; it does not
// abort the run — one bad row must not stall the whole backlog (same principle as
// Run()'s phase isolation above).
func (r *MemoryReconciler) runReviewTriage(ctx context.Context) (ReviewTriageStats, error) {
	var stats ReviewTriageStats

	mems, err := r.memRepo.ListReviewNeeded(ctx, reviewTriageBatchCap)
	if err != nil {
		// Deliberately NOT swallowed into stats.Errored=0/silence: a failure to even
		// LIST the backlog must surface as an error to the caller, not as "0 rows to
		// review_needed today" — those two states must never look the same in the log.
		return stats, fmt.Errorf("list review_needed: %w", err)
	}
	stats.Considered = len(mems)

	for _, mem := range mems {
		if err := r.triageOne(ctx, mem, &stats); err != nil {
			stats.Errored++
			slog.Error("reconciler review-triage error", "memory_id", mem.ID, "error", err)
		}
	}

	slog.Info("reconciler review-triage complete",
		"considered", stats.Considered,
		"superseded", stats.Superseded,
		"stale", stats.Stale,
		"active", stats.Active,
		"errored", stats.Errored)
	return stats, nil
}

// triageOne applies the three-way decision above to a single review_needed memory and
// bumps the matching counter in stats on success. On error, stats is left untouched —
// the caller is responsible for counting the row as errored.
func (r *MemoryReconciler) triageOne(ctx context.Context, mem domain.Memory, stats *ReviewTriageStats) error {
	newer, err := r.memRepo.FindNewerMatch(ctx, mem.WorkspaceID, mem.Key, mem.ContentSimhash, mem.Content, mem.ID, mem.CreatedAt)
	if err != nil {
		return fmt.Errorf("find newer match: %w", err)
	}
	if newer != nil {
		if err := r.supersede(ctx, mem, *newer, 1.0); err != nil {
			return fmt.Errorf("supersede: %w", err)
		}
		stats.Superseded++
		return nil
	}

	// "No обращений" (no accesses) reads off last_accessed_at when present; a
	// review_needed row that was never recalled at all falls back to created_at —
	// it has had exactly zero chances to be touched since it was written.
	reference := mem.CreatedAt
	if mem.LastAccessedAt != nil {
		reference = *mem.LastAccessedAt
	}
	if time.Since(reference) > r.reviewStaleAfter {
		if err := r.memRepo.SetMemoryStatus(ctx, mem.ID, domain.MemoryStatusStale, nil); err != nil {
			return fmt.Errorf("set stale status: %w", err)
		}
		stats.Stale++
		return nil
	}

	if err := r.memRepo.SetMemoryStatus(ctx, mem.ID, domain.MemoryStatusActive, nil); err != nil {
		return fmt.Errorf("set active status: %w", err)
	}
	if err := r.memRepo.AppendTag(ctx, mem.ID, autoReviewedTag); err != nil {
		return fmt.Errorf("append auto-reviewed tag: %w", err)
	}
	stats.Active++
	return nil
}

// runLinker fetches recently created embedded memories and runs the decision engine
// on semantically similar pairs.
func (r *MemoryReconciler) runLinker(ctx context.Context) error {
	since := time.Now().Add(-linkerWindowH)
	mems, err := r.memRepo.ListCreatedSince(ctx, since, linkerMaxBatch)
	if err != nil {
		return fmt.Errorf("list created since: %w", err)
	}
	if len(mems) == 0 {
		return nil
	}

	// Batch-embed all memory contents in one API call. Deliberately NOT gated by
	// memoryService's embedSem: this reconciler holds its own embedder
	// reference (constructed alongside, not through, memoryService) with no shared
	// semaphore plumbed in, it runs on a 6h ticker over at most linkerMaxBatch=50
	// memories, and it is already one round trip rather than one call per memory.
	// If this ever needs the same bound, share memoryService's *embedding.Semaphore
	// (or equivalent) at construction in cmd/api/main.go rather than duplicating a
	// second unbounded-by-default limit here.
	texts := make([]string, len(mems))
	for i, m := range mems {
		texts[i] = m.Content
	}
	vecs, err := r.embedder.EmbedBatch(ctx, texts)
	if err != nil {
		return fmt.Errorf("embed batch: %w", err)
	}

	for i, mem := range mems {
		if i >= len(vecs) || len(vecs[i]) == 0 {
			continue
		}
		if err := r.processMemory(ctx, mem, vecs[i]); err != nil {
			slog.Error("reconciler process memory error", "memory_id", mem.ID, "error", err)
		}
	}
	return nil
}

// processMemory runs the decision engine for a single memory against its top-20
// similar neighbours in the same workspace.
func (r *MemoryReconciler) processMemory(ctx context.Context, mem domain.Memory, queryVec []float32) error {
	// Zero filter on purpose: the linker looks for near-duplicates and relations across
	// the whole workspace, so it must see every scope — unlike Recall, which is answering
	// a caller who asked for a specific one.
	candidates, err := r.memRepo.VectorSearch(ctx, queryVec, mem.WorkspaceID, nil, domain.MemorySearchFilter{}, linkerCandidates)
	if err != nil {
		return fmt.Errorf("vector search: %w", err)
	}

	for _, c := range candidates {
		if c.ID == mem.ID {
			continue // skip self
		}
		if c.Score < simThreshold {
			continue // skip low-similarity pairs
		}
		// Already handled — skip memories already superseded or archived.
		if c.Status == domain.MemoryStatusSuperseded || c.Status == domain.MemoryStatusArchived {
			continue
		}
		if err := r.decide(ctx, mem, c.Memory, c.Score); err != nil {
			slog.Error("reconciler decide pair error", "memory_id", mem.ID, "candidate_id", c.ID, "error", err)
		}
	}
	return nil
}

// decide applies the confidence-based decision engine to a (query, candidate) pair.
// It determines which is newer/older and routes to supersede or markReviewNeeded.
func (r *MemoryReconciler) decide(ctx context.Context, a, b domain.Memory, _ float64) error {
	var older, newer domain.Memory
	if a.CreatedAt.After(b.CreatedAt) {
		newer, older = a, b
	} else {
		newer, older = b, a
	}

	// Protect high-importance memories from automatic supersession.
	if older.ImportanceScore >= highImportance {
		return nil
	}

	conf := computeConfidence(older, newer)
	if conf >= autoActThreshold {
		return r.supersede(ctx, older, newer, conf)
	}
	return r.markReviewNeeded(ctx, older)
}

// supersede marks older as superseded by newer, sets superseded_by, and creates a KG edge.
func (r *MemoryReconciler) supersede(ctx context.Context, older, newer domain.Memory, confidence float64) error {
	newID := newer.ID
	if err := r.memRepo.SetMemoryStatus(ctx, older.ID, domain.MemoryStatusSuperseded, &newID); err != nil {
		return fmt.Errorf("set superseded status: %w", err)
	}
	edge := &domain.MemoryEdge{
		ID:               uuid.New(),
		MemoryFromID:     newer.ID,
		MemoryToID:       older.ID,
		RelationshipType: domain.EdgeSupersedes,
		Weight:           float32(confidence),
		WorkspaceID:      newer.WorkspaceID,
	}
	if err := r.edgeRepo.UpsertEdge(ctx, edge); err != nil {
		return fmt.Errorf("upsert supersedes edge: %w", err)
	}
	slog.Info("reconciler superseded memory", "memory_id", older.ID, "superseded_by", newer.ID, "confidence", confidence)
	return nil
}

// markReviewNeeded sets the memory status to review_needed without creating a KG edge.
func (r *MemoryReconciler) markReviewNeeded(ctx context.Context, mem domain.Memory) error {
	if mem.Status == domain.MemoryStatusReviewNeeded {
		return nil // already set, idempotent
	}
	if err := r.memRepo.SetMemoryStatus(ctx, mem.ID, domain.MemoryStatusReviewNeeded, nil); err != nil {
		return fmt.Errorf("set review_needed status: %w", err)
	}
	slog.Info("reconciler marked memory review_needed (below auto-act threshold)", "memory_id", mem.ID)
	return nil
}

// computeConfidence returns a rule-based confidence score [0.0, 1.0] that older
// is superseded by newer. Higher = more certain.
func computeConfidence(older, newer domain.Memory) float64 {
	var conf float64

	// Same key prefix (first 2 segments, e.g. "episode:gary"): +0.3
	if sameKeyPrefix(older.Key, newer.Key, 2) {
		conf += 0.3
	}

	// Tag overlap >= 50%: +0.2
	if tagOverlapRatio(older.Tags, newer.Tags) >= 0.5 {
		conf += 0.2
	}

	// Content simhash Hamming distance <= LinkerSimhashMaxBits: +0.3
	if older.ContentSimhash != nil && newer.ContentSimhash != nil {
		if hammingDistance(*older.ContentSimhash, *newer.ContentSimhash) <= LinkerSimhashMaxBits {
			conf += 0.3
		}
	}

	// Newer was created at least 1 hour after older: +0.2
	if newer.CreatedAt.After(older.CreatedAt.Add(time.Hour)) {
		conf += 0.2
	}

	if conf > 1.0 {
		conf = 1.0
	}
	return conf
}

// sameKeyPrefix returns true if a and b share the same first n slash/colon-separated segments.
func sameKeyPrefix(a, b string, n int) bool {
	segsA := splitKey(a)
	segsB := splitKey(b)
	if len(segsA) < n || len(segsB) < n {
		return false
	}
	for i := 0; i < n; i++ {
		if segsA[i] != segsB[i] {
			return false
		}
	}
	return true
}

// splitKey splits a memory key on ":" or "/" separators.
func splitKey(key string) []string {
	key = strings.ReplaceAll(key, "/", ":")
	return strings.Split(key, ":")
}

// tagOverlapRatio returns the fraction of tags in the smaller set that appear in the larger set.
func tagOverlapRatio(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	setA := make(map[string]struct{}, len(a))
	for _, t := range a {
		setA[t] = struct{}{}
	}
	matches := 0
	for _, t := range b {
		if _, ok := setA[t]; ok {
			matches++
		}
	}
	// Use the smaller set as denominator.
	denom := len(a)
	if len(b) < denom {
		denom = len(b)
	}
	return float64(matches) / float64(denom)
}

// hammingDistance returns the number of differing bits between two int64 SimHash values.
func hammingDistance(a, b int64) int {
	x := uint64(a ^ b)
	count := 0
	for x != 0 {
		count += int(x & 1)
		x >>= 1
	}
	return count
}
