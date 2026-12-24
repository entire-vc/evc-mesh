package service

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// FindRelated returns memories related to the given memory by performing a full-text
// search using the memory's key and tags as the query. The source memory itself is excluded.
func (s *memoryService) FindRelated(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.ScoredMemory, error) {
	if limit <= 0 {
		limit = 5
	}

	mem, err := s.memRepo.GetByID(ctx, memoryID)
	if err != nil {
		return nil, fmt.Errorf("memory find related: get by id: %w", err)
	}
	if mem == nil {
		return nil, apierror.NotFound("Memory")
	}

	// Build query from key and tags.
	parts := []string{mem.Key}
	parts = append(parts, mem.Tags...)
	query := strings.Join(parts, " ")

	var projID *uuid.UUID
	if mem.ProjectID != nil {
		projID = mem.ProjectID
	}

	// Fetch slightly more than limit to account for excluding the source memory.
	// recencyWeight=0: this related-memory path keeps legacy FTS-only ordering.
	results, err := s.memRepo.FullTextSearch(ctx, query, mem.WorkspaceID, projID, "", nil, limit+1, 0)
	if err != nil {
		return nil, fmt.Errorf("memory find related: search: %w", err)
	}

	// Exclude the source memory.
	filtered := make([]domain.ScoredMemory, 0, len(results))
	for _, r := range results {
		if r.ID == memoryID {
			continue
		}
		filtered = append(filtered, r)
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}

	return filtered, nil
}

// Supersede creates a 'supersedes' edge from newID → oldID and marks oldID as archived.
// Hook 2 of the F1-s2 automatic edge-creation spec.
func (s *memoryService) Supersede(ctx context.Context, oldID, newID uuid.UUID) error {
	old, err := s.memRepo.GetByID(ctx, oldID)
	if err != nil {
		return fmt.Errorf("memory supersede: get old: %w", err)
	}
	if old == nil {
		return apierror.NotFound("Memory")
	}
	newMem, err := s.memRepo.GetByID(ctx, newID)
	if err != nil {
		return fmt.Errorf("memory supersede: get new: %w", err)
	}
	if newMem == nil {
		return apierror.NotFound("Memory")
	}

	edge := &domain.MemoryEdge{
		MemoryFromID:     newID,
		MemoryToID:       oldID,
		RelationshipType: domain.EdgeSupersedes,
		Weight:           1.0,
		WorkspaceID:      old.WorkspaceID,
	}
	if err := s.edgeRepo.UpsertEdge(ctx, edge); err != nil {
		return fmt.Errorf("memory supersede: create edge: %w", err)
	}

	if err := s.memRepo.SetArchived(ctx, oldID, true); err != nil {
		return fmt.Errorf("memory supersede: archive old: %w", err)
	}

	return nil
}

// ── RecallGraph ───────────────────────────────────────────────────────────────

// recallGraphCacheTTL is the in-process TTL for RecallGraph results.
const recallGraphCacheTTL = 5 * time.Minute

// recallGraphCacheEntry holds a cached RecallGraph result with its expiry time.
type recallGraphCacheEntry struct {
	results   []domain.RecallGraphResult
	expiresAt time.Time
}

// recallGraphCache is a package-level in-process cache for RecallGraph results.
// Key: "<taskID>:<queryHash>" — see recallGraphCacheKey.
var recallGraphCache sync.Map //nolint:gochecknoglobals // intentional package-level cache

// recallGraphCacheKey builds the cache key from the optional taskID and the SHA-256
// of the serialised RecallGraphOpts fields that affect query results.
func recallGraphCacheKey(opts domain.RecallGraphOpts) string {
	taskPart := "notask"
	if opts.TaskID != nil {
		taskPart = opts.TaskID.String()
	}
	// Scope/Tags/TagsAny are part of the key: they change WHICH rows are eligible, so two
	// calls differing only in scope have genuinely different results. Omitting them would
	// let a scope-less call populate the entry that a scope='agent' call then reads —
	// serving exactly the leak the filter exists to prevent, from cache.
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%d|%f|%s|%v|%v",
		opts.Query,
		opts.WorkspaceID.String(),
		func() string {
			if opts.ProjectID != nil {
				return opts.ProjectID.String()
			}
			return ""
		}(),
		opts.Hops,
		opts.WeightThreshold,
		opts.Scope,
		opts.Tags,
		opts.TagsAny,
	)
	return taskPart + ":" + hex.EncodeToString(h.Sum(nil))
}

// graphMinImportance is the minimum importance_score required for graph-expanded (non-seed) memories.
const graphMinImportance float32 = 0.4

// recallGraphSeedLimit is the number of seeds fetched from hybrid recall.
const recallGraphSeedLimit = 10

// RecallGraph performs a multi-hop knowledge-graph traversal.
//
// Algorithm:
//  1. Seed: hybrid recall (keyword + optional vector) → top recallGraphSeedLimit memories.
//  2. BFS: expand along memory_edges bidirectionally for up to opts.Hops levels,
//     only following edges with weight >= opts.WeightThreshold.
//  3. Deduplicate by memory ID (seeds take priority).
//  4. Rank by composite score: seed_score × Π(edge_weight along the chain from seed).
//  5. Drop graph-expanded memories (provenance="via:graph") with importance_score < 0.4.
//  6. Cache results for recallGraphCacheTTL keyed by (taskID, queryHash).
func (s *memoryService) RecallGraph(ctx context.Context, opts domain.RecallGraphOpts) ([]domain.RecallGraphResult, error) {
	if opts.Query == "" {
		return nil, apierror.ValidationError(map[string]string{
			"query": "query is required",
		})
	}
	if opts.Hops <= 0 {
		opts.Hops = 2
	}
	if opts.Hops > 5 {
		opts.Hops = 5 // safety cap
	}
	if opts.WeightThreshold <= 0 {
		opts.WeightThreshold = 0.1
	}

	cacheKey := recallGraphCacheKey(opts)
	now := time.Now()

	// Check cache.
	if raw, ok := recallGraphCache.Load(cacheKey); ok {
		entry := raw.(recallGraphCacheEntry)
		if now.Before(entry.expiresAt) {
			return entry.results, nil
		}
		recallGraphCache.Delete(cacheKey)
	}

	// ── Step 1: Seed via hybrid recall ─────────────────────────────────────────
	var projID *uuid.UUID
	if opts.ProjectID != nil && *opts.ProjectID != uuid.Nil {
		projID = opts.ProjectID
	}

	graphFilter := opts.SearchFilter()

	seedOpts := domain.RecallOpts{
		Query:       opts.Query,
		WorkspaceID: opts.WorkspaceID,
		Limit:       recallGraphSeedLimit,
		Scope:       domain.MemoryScope(opts.Scope),
		Tags:        opts.Tags,
		TagsAny:     opts.TagsAny,
	}
	if projID != nil {
		seedOpts.ProjectID = *projID
	}

	// NOTE: the seed recall's SearchMode is deliberately dropped here. RecallGraph
	// memoises its results in recallGraphCache, so a mode surfaced from this path
	// could be served from a cache entry filled while the embedder was healthy —
	// i.e. it would report "hybrid" for a call that never touched an embedder.
	// A stale mode is worse than no mode for anything that gates on it, so the
	// recall_graph envelope stays mode-free; use /memories/search for the signal.
	seedResults, _, err := s.Recall(ctx, seedOpts)
	if err != nil {
		return nil, fmt.Errorf("recall graph: seed recall: %w", err)
	}

	if len(seedResults) == 0 {
		return nil, nil
	}

	// Build result map keyed by memory ID. Seeds are "via:recall" at hop 0.
	type nodeInfo struct {
		result         domain.RecallGraphResult
		compositeScore float64
	}
	nodes := make(map[uuid.UUID]*nodeInfo, len(seedResults)*4)

	for _, sm := range seedResults {
		nodes[sm.ID] = &nodeInfo{
			result: domain.RecallGraphResult{
				ID:              sm.ID,
				Source:          domain.ReadSourceOf(sm.SourceType, sm.Scope),
				Status:          sm.Status,
				Key:             sm.Key,
				Scope:           sm.Scope,
				Tags:            []string(sm.Tags),
				Content:         sm.Content,
				ImportanceScore: sm.ImportanceScore,
				CompositeScore:  sm.Score,
				Provenance:      domain.ProvenanceRecall,
				HopDistance:     0,
			},
			compositeScore: sm.Score,
		}
	}

	// ── Step 2: BFS expansion ──────────────────────────────────────────────────
	// frontier holds the IDs processed in the current BFS level.
	frontier := make([]uuid.UUID, 0, len(seedResults))
	for id := range nodes {
		frontier = append(frontier, id)
	}

	for hop := 1; hop <= opts.Hops && len(frontier) > 0; hop++ {
		edges, edgeErr := s.edgeRepo.GetNeighbors(ctx, frontier, opts.WorkspaceID, opts.WeightThreshold, 200)
		if edgeErr != nil {
			return nil, fmt.Errorf("recall graph: get neighbors hop %d: %w", hop, edgeErr)
		}

		nextFrontier := make([]uuid.UUID, 0)

		for _, edge := range edges {
			// Determine which end is the known node and which is the new neighbor.
			var knownID, neighborID uuid.UUID
			for _, fid := range frontier {
				if fid == edge.MemoryFromID {
					knownID = fid
					neighborID = edge.MemoryToID
					break
				}
				if fid == edge.MemoryToID {
					knownID = fid
					neighborID = edge.MemoryFromID
					break
				}
			}
			if knownID == uuid.Nil {
				continue
			}

			known, ok := nodes[knownID]
			if !ok {
				continue
			}

			// Composite score = parent composite × this edge weight.
			newScore := known.compositeScore * float64(edge.Weight)

			if existing, seen := nodes[neighborID]; seen {
				// Already reached: update composite score if this path is better.
				if newScore > existing.compositeScore {
					existing.compositeScore = newScore
					existing.result.CompositeScore = newScore
					existing.result.HopDistance = hop
				}
				continue
			}

			// New node: fetch the memory to get content and importance_score.
			mem, fetchErr := s.memRepo.GetByID(ctx, neighborID)
			if fetchErr != nil || mem == nil {
				continue // skip unreachable or deleted memories
			}

			// GetByID is a primary-key lookup with no workspace predicate, so an
			// edge pointing out of the tenant would surface a foreign memory here.
			// GetNeighbors already confines edges to opts.WorkspaceID; this is the
			// second lock on the same door — the node itself must also belong to it.
			if mem.WorkspaceID != opts.WorkspaceID {
				continue
			}

			// Drop low-importance graph-expanded memories.
			if mem.ImportanceScore < graphMinImportance {
				continue
			}

			// Edges are scope-blind, so an in-scope seed can be adjacent to an
			// out-of-scope memory. Expanded neighbours must satisfy the same
			// eligibility filter the seed recall applied, or graph expansion becomes
			// a way around it.
			if !graphFilter.Allows(*mem) {
				continue
			}

			nodes[neighborID] = &nodeInfo{
				result: domain.RecallGraphResult{
					ID:              mem.ID,
					Source:          domain.ReadSourceOf(mem.SourceType, mem.Scope),
					Status:          mem.Status,
					Key:             mem.Key,
					Scope:           mem.Scope,
					Tags:            []string(mem.Tags),
					Content:         mem.Content,
					ImportanceScore: mem.ImportanceScore,
					CompositeScore:  newScore,
					Provenance:      domain.ProvenanceGraph,
					HopDistance:     hop,
				},
				compositeScore: newScore,
			}
			nextFrontier = append(nextFrontier, neighborID)
		}

		frontier = nextFrontier
	}

	// ── Step 3: Collect and sort ───────────────────────────────────────────────
	results := make([]domain.RecallGraphResult, 0, len(nodes))
	for _, n := range nodes {
		n.result.CompositeScore = n.compositeScore
		results = append(results, n.result)
	}

	// nodes is a map, so equal composite scores would otherwise come out in a
	// different order on every call; break ties by ID to keep the result stable.
	slices.SortFunc(results, func(a, b domain.RecallGraphResult) int {
		if c := cmp.Compare(b.CompositeScore, a.CompositeScore); c != 0 {
			return c
		}
		return bytes.Compare(a.ID[:], b.ID[:])
	})

	// ── Step 4: Cache and return ───────────────────────────────────────────────
	recallGraphCache.Store(cacheKey, recallGraphCacheEntry{
		results:   results,
		expiresAt: now.Add(recallGraphCacheTTL),
	})

	return results, nil
}
