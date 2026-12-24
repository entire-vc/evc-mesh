package service

import (
	"cmp"
	"context"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/embedding"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
)

// rrfK is the Reciprocal Rank Fusion constant. 60 is the standard value.
const rrfK = 60

// defaultRRFVectorWeight and defaultRRFTextWeight control the relative contribution of the
// dense (vector) and sparse (BM25) arms in the RRF merge: score += weight/(rrfK+rank).
//
// ⚠️ These values are NOT validated. They were set while the dense arm was dead — the
// embedder was returning HTTP 402 and recall was in practice serving bm25-only — so the
// tilt was dead code for weeks. It first took effect on 2026-07-15 and immediately cost
// the benchmark two questions: every bm25-only run scores single-session-user 1.000,
// every hybrid run 0.500, split by MODE rather than by date, on an unchanged dataset.
//
// What the arithmetic implies, given score = weight/(rrfK+rank):
//
//	a dense-arm hit at rank r outranks the BM25 arm's rank-1 hit whenever
//	    0.7/(60+r) > 0.3/61   ⟺   r ≤ 82
//
// With poolSize = limit × candidateMultiplier, up to 82 dense-only rows can sit above
// BM25's best hit — i.e. on any query where BM25 is the arm that discriminates, BM25 is
// decorative. This was observed live, twice independently: gold scored exactly 0.3/63
// (BM25 rank 3, no dense term at all) and was displaced by a dense-only row from the
// deep tail (rank 77 in one run, 84 in another).
//
// Overridable at runtime via MEMORY_RECALL_RRF_VECTOR_WEIGHT / MEMORY_RECALL_RRF_TEXT_WEIGHT
// so the weights can be swept against the recall gate WITHOUT a rebuild — the sweep is
// tracked, and re-weighting is deliberately NOT done here: changing
// these numbers without a measurement would repeat the mistake that produced them.
// Defaults therefore stay at the current production values until that sweep runs.
const (
	defaultRRFVectorWeight = 0.7
	defaultRRFTextWeight   = 0.3
)

// defaultHalfLifeDays is the default half-life for the universal exponential decay.
// Override at runtime via MEMORY_RECALL_HALF_LIFE_DAYS env var or the per-call HalfLifeDays opt.
const defaultHalfLifeDays = 30.0

// candidateMultiplier controls how many extra candidates are fetched for re-ranking.
// FullTextSearch and VectorSearch each fetch limit * candidateMultiplier results.
const candidateMultiplier = 3

// pinnedSentinelScore is the synthetic score injected pinned rows carry (see
// RecallWithStats Step 6): strictly above any fused retrieval score (theoretical
// max 1/61 after freshness), so pinned rows always sort to the front. It doubles
// as the discriminator mesh_memory_recall_top_score uses to skip them.
const pinnedSentinelScore = 2.0

// docRRFFactor damps doc chunks' RRF contribution relative to memories (0.8 -> 0.7 on the
// paired measurement of 20.09: at 0.8 a doc beat the 5th memory in 7 of 10 queries even
// without the heading bonus, at 0.7 in 4), and
// docMaxShare caps how much of the page they may fill (0.4 -> 0.2 after the first
// production measurement: at limit 5 two slots displaced 11 of 50 memories in the
// top-5, and about half of the docs that did so were noise). Docs are long, plentiful
// and uncurated; memories are short and deliberately written, so a doc must be
// clearly the better match to displace one. Applies only to doc hits.
const (
	docRRFFactor = 0.7
	docMaxShare  = 0.2
)

// docMaxSlots is how many doc chunks may sit in a page of `limit` results. The epsilon
// keeps float noise from adding a slot: 15 * 0.2 is 3.0000000000000004, and a bare Ceil
// would answer 4.
func docMaxSlots(limit int) int { return int(math.Ceil(float64(limit)*docMaxShare - 1e-9)) }

// RecallResult holds the paginated recall response with metadata.
type RecallResult struct {
	Items        []domain.ScoredMemory
	Total        int
	Limit        int
	Offset       int
	DecayApplied bool
}

// Recall is the thin, stats-dropping wrapper over RecallWithStats. It exists so
// the mode-only signature — which every caller but the REST handler uses, and
// which ~25 tests are written against — stays exactly as it was; the arm counts
// are additive, and a caller that does not need them should not have to say so.
func (s *memoryService) Recall(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.SearchMode, error) {
	items, stats, err := s.RecallWithStats(ctx, opts)
	return items, stats.Mode, err
}

// RecallWithStats performs a hybrid search (keyword + optional vector) and returns
// ranked results together with the domain.RecallStats describing how they were
// actually SERVED — the mode, plus how many rows each arm returned.
//
// The second return value is load-bearing: step 2 below FAILS OPEN. If the
// embedder is down (or unconfigured), the dense arm silently contributes
// nothing and the caller still gets a 200 with BM25-only results. Returning the
// mode is what lets callers — the REST envelope, the Prometheus counters, and
// the CI recall gate — tell "memory got worse" apart from "the embedder died".
// Without it, a cross-mode score drop is indistinguishable from a code
// regression, which is how an infra outage turns into a repo-wide merge wedge.
//
// Mode has its own blind spot, which is why the row counts travel with it: it
// reports that the dense arm RAN, not that it FOUND anything. See
// domain.RecallStats — a corpus with no embeddings at all serves "hybrid",
// "degraded: false", and zero vector candidates.
//
// Algorithm:
//  1. Always: full-text keyword search via tsvector (ts_rank_cd).
//  2. If embedder configured: embed query → vector similarity search.
//  3. Merge both result sets using Reciprocal Rank Fusion (RRF).
//  4. Apply freshness multiplier (always) and temporal exp decay (when ApplyDecay or decayed_relevance).
//     Decay formula: score *= freshness_score × exp(-Δt·ln2/half_life). All scopes affected.
//  5. Boost relevance of returned memories as positive feedback (non-fatal).
//
// When extended filter params are present (TagsAny, CreatedBy, Since, Until, etc.),
// the repository List method is used instead of FullTextSearch for precise SQL filtering.
func (s *memoryService) RecallWithStats(ctx context.Context, opts domain.RecallOpts) ([]domain.ScoredMemory, domain.RecallStats, error) {
	return s.recallCandidates(ctx, opts, true)
}

// recallCandidates is internal: only the canonical final selection may suppress
// feedback. There is deliberately no client-supplied ID acknowledgement endpoint.
func (s *memoryService) recallCandidates(ctx context.Context, opts domain.RecallOpts, feedback bool) ([]domain.ScoredMemory, domain.RecallStats, error) {
	if opts.Query == "" {
		return nil, domain.RecallStats{}, apierror.ValidationError(map[string]string{
			"q": "search query is required",
		})
	}
	if opts.Limit <= 0 {
		opts.Limit = 20
	}

	var projID *uuid.UUID
	if opts.ProjectID != uuid.Nil {
		projID = &opts.ProjectID
	}

	poolSize := opts.Limit * candidateMultiplier

	// ── Steps 1+2: BM25 sparse arm + vector arm in parallel ──────────────────
	// Both arms fetch candidateMultiplier × limit results. The BM25 arm uses the
	// 'english' dictionary (stemming + stopwords) for higher linguistic precision;
	// the vector arm ranks by cosine similarity. Both contribute to the RRF merge.
	//
	// bm25FTSTimeout prevents a slow FTS query from stalling Recall; on timeout the
	// BM25 arm is dropped and Recall degrades gracefully to vector-only. k=60 is the
	// standard RRF constant used in reciprocalRankFusion.
	const bm25FTSTimeout = 3 * time.Second

	// Eligibility predicates (scope, tags, tags_any) go INTO both arms, not after them.
	// Each arm truncates to poolSize; a row this filter would keep but which ranked below
	// an arm's cut is unrecoverable downstream, so post-filtering both narrows the result
	// AND leaves the pool sized by ineligible rows. Pre-filtering makes poolSize a budget
	// over the eligible set instead.
	searchFilter := opts.SearchFilter()
	// Both read paths honour include_expired/include_archived in the arms. The
	// legacy search (feedback=true) used to drop them, so get_memory and
	// /memories/search could never see an expired or archived row whatever the
	// caller asked for. Superseded stays final-recall only: the
	// legacy path decides it in applyExtendedFilters.
	searchFilter.IncludeExpired = opts.IncludeExpired
	searchFilter.IncludeArchived = opts.IncludeArchived
	if !feedback {
		searchFilter.IncludeSuperseded = !opts.ExcludeSuperseded
	}

	var (
		kwResults  []domain.ScoredMemory
		vecResults []domain.ScoredMemory
		kwErr      error
		// denseArmRan is set by the vector goroutine only when the dense arm
		// completed end-to-end (embed OK, non-empty vector, VectorSearch OK).
		// Written before wg.Wait() returns and read after — the WaitGroup is the
		// happens-before edge, so no extra synchronisation is needed.
		denseArmRan bool
	)

	ftsCtx, ftsCancel := context.WithTimeout(ctx, bm25FTSTimeout)
	defer ftsCancel()

	var wg sync.WaitGroup

	var docKw, docVec []domain.ScoredMemory
	if s.docRecall && !opts.DocViewer.IsZero() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if docKw, err = s.docRepo.FullTextSearch(ftsCtx, opts.WorkspaceID, projID, opts.Query, opts.DocViewer, max(poolSize, docArmPool)); err != nil {
				slog.Warn("memory recall: doc fts failed, skipping docs", "error", err)
				docKw = nil
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		kwResults, kwErr = s.memRepo.FullTextSearchRanked(ftsCtx, opts.WorkspaceID, projID, opts.Query, searchFilter, poolSize)
	}()

	if !embedding.IsNoop(s.embedder) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Counted alongside embedAndStore's writes (same embedSem, same
			// backlog) so MemoryEmbedInFlight reflects total queue depth, not
			// just the write side.
			pkgmetrics.StartMemoryEmbedInFlight()
			defer pkgmetrics.FinishMemoryEmbedInFlight()

			// Query embed shares embedAndStore's embedSem — without this,
			// EMBEDDING_CONCURRENCY bounded only the write path, and every concurrent
			// recall fired its own unbounded embed call straight at the embedder. Wait
			// on the caller's own ctx (not context.Background()): a recall stuck behind
			// a full semaphore should fail open to BM25 like any other embed failure,
			// not hold a goroutine open past the request's own deadline.
			release, semErr := s.acquireEmbedSem(ctx)
			if semErr != nil {
				slog.Warn("memory recall: embed semaphore wait aborted, using bm25-only", "error", semErr)
				pkgmetrics.RecordMemoryEmbedFailure("recall")
				return
			}
			defer release()

			queryVec, embedErr := s.embedder.Embed(ctx, opts.Query)
			if embedErr != nil {
				// FAIL OPEN: recall still succeeds, but on BM25 alone. This is the
				// silent degradation — count it so it is alertable, and report it
				// via SearchMode so callers can see it.
				slog.Warn("memory recall: embedding failed, using bm25-only", "error", embedErr)
				pkgmetrics.RecordMemoryEmbedFailure("recall")
				return
			}
			if len(queryVec) == 0 {
				return
			}
			var docWG sync.WaitGroup
			if s.docRecall && !opts.DocViewer.IsZero() {
				docWG.Add(1)
				go func() {
					defer docWG.Done()
					var err error
					if docVec, err = s.docRepo.VectorSearch(ctx, queryVec, opts.WorkspaceID, projID, opts.DocViewer, max(poolSize, docArmPool)); err != nil {
						slog.Warn("memory recall: doc vector search failed, skipping docs", "error", err)
						docVec = nil
					}
				}()
			}
			defer docWG.Wait()
			var vecErr error
			vecResults, vecErr = s.memRepo.VectorSearch(ctx, queryVec, opts.WorkspaceID, projID, searchFilter, poolSize)
			if vecErr != nil {
				slog.Warn("memory recall: vector search failed", "error", vecErr)
				return
			}
			denseArmRan = true
		}()
	}

	wg.Wait()

	// The mode a recall was SERVED in — not the one it was configured for.
	// A noop embedder, an embedder error, an empty vector and a failed
	// VectorSearch all land in the same place: BM25 alone.
	searchMode := domain.SearchModeBM25Only
	if denseArmRan {
		searchMode = domain.SearchModeHybrid
	}
	pkgmetrics.RecordMemoryRecall(string(searchMode))

	if kwErr != nil {
		slog.Warn("memory recall: bm25 fts failed, using vector-only", "error", kwErr)
		kwResults = nil
	}

	// Counted HERE — after both arms have finished and after the FTS-error reset
	// above, but before the RRF merge and every post-filter below. These report
	// what each ARM produced, not what survived downstream: a dense arm that
	// returned 300 candidates of which none passed the tag filter is a healthy
	// arm and a narrow query, while a dense arm that returned 0 is not an arm at
	// all. Collapsing those two into one number is the blindness this exists to
	// remove, so the count must not move below the merge.
	stats := domain.RecallStats{
		Mode:       searchMode,
		DenseRows:  len(vecResults),
		SparseRows: len(kwResults),
	}

	// ── Step 3: RRF merge ─────────────────────────────────────────────────────
	merged := reciprocalRankFusion(kwResults, vecResults, s.rrfTextWeight, s.rrfVectorWeight)

	// ── Step 4: Apply extended filters (TagsAny, CreatedBy, Since, Until, etc.) ─
	// Apply the default importance_score threshold when the caller hasn't overridden it.
	if opts.MinImportance == nil {
		def := defaultMinImportance
		opts.MinImportance = &def
	}
	// Default: exclude superseded memories unless the caller explicitly opts in.
	// ExcludeSuperseded=false means "let me see superseded" — zero value = false so
	// the caller must pass true to get the default behaviour; we flip the default here.
	if feedback && !opts.ExcludeSuperseded {
		// Only skip the default when the caller explicitly passed a StatusFilter that
		// includes superseded, signalling they want to see those memories.
		wantSuperseded := false
		for _, s := range opts.StatusFilter {
			if s == domain.MemoryStatusSuperseded {
				wantSuperseded = true
				break
			}
		}
		if !wantSuperseded {
			opts.ExcludeSuperseded = true
		}
	}
	// Always apply extended filters (handles importance, status, tags, etc.).
	merged = applyExtendedFilters(merged, opts)

	// Mesh Docs join AFTER memories are filtered and ranked, fused on their own
	// with a damped weight and a hard cap on their share of the page, so nothing
	// in the memories path above changes when the doc arms are off or empty.
	if len(docKw)+len(docVec) > 0 {
		docMerged := reciprocalRankFusion(docKw, docVec, s.rrfTextWeight*docRRFFactor, s.rrfVectorWeight*docRRFFactor)
		docMerged = applyExtendedFilters(docMerged, opts)
		// A heading that repeats the query's words decides WHICH docs take the few
		// doc slots (a stable sort on score+bonus); it is not added to the score a doc
		// carries into the merge. Measured 20.09: with the bonus in the score, docs
		// outranked the 5th memory in 9 of 10 queries (41/50 memories kept, 45 required),
		// because 0.02 is larger than a memory's whole RRF score (~0.010-0.016). Whether a
		// doc beats a memory is decided by the damped arm score alone.
		slices.SortStableFunc(docMerged, func(a, b domain.ScoredMemory) int {
			as := a.Score + docHeadingBonus*headingMatchFraction(opts.Query, a.DocHeading)
			bs := b.Score + docHeadingBonus*headingMatchFraction(opts.Query, b.DocHeading)
			return cmp.Compare(bs, as)
		})
		if maxDocs := docMaxSlots(opts.Limit); len(docMerged) > maxDocs {
			docMerged = docMerged[:maxDocs]
		}
		merged = append(merged, docMerged...)
	}

	// ── Step 5: Freshness and universal temporal decay ────────────────────────
	// Decay is applied uniformly to ALL memory scopes when requested
	// (ApplyDecay=true or decayed_relevance ordering).
	// FreshnessScore is always multiplied in to penalise stale/superseded memories
	// regardless of the time-decay flag.
	now := time.Now()
	halfLife := s.halfLifeDays
	if opts.HalfLifeDays > 0 {
		halfLife = opts.HalfLifeDays
	}
	lambda := math.Log(2) / halfLife
	// Was `opts.OrderBy == "decayed_relevance"` — a strict compare against a form
	// nothing produces. Every caller sends the suffixed
	// "decayed_relevance:desc": the REST handler substitutes it, the MCP temporal
	// profile hard-codes it, and the SQL switch matches only it. So the right-hand
	// side never fired, and decay on this path came exclusively from ApplyDecay.
	// It stayed invisible because the one profile that asks for this ordering
	// (temporal) also sets ApplyDecay=true, so the intended behaviour happened for
	// the wrong reason — a caller passing order_by ALONE, exactly as the tool
	// description and the RecallOpts doc comment invite, silently got no decay.
	applyTimeDecay := opts.ApplyDecay || domain.IsDecayedRelevanceOrder(opts.OrderBy)

	for i := range merged {
		m := &merged[i]

		// Temporal recency factor: exp(-Δt·ln2/half_life).
		var recencyFactor float64
		if applyTimeDecay {
			ageDays := now.Sub(m.CreatedAt).Hours() / 24
			recencyFactor = math.Exp(-lambda * ageDays)
		} else {
			recencyFactor = 1.0
		}
		m.RecencyScore = recencyFactor

		// FreshnessScore health-based multiplier: always applied.
		// Pre-P1-A memories default to 0; treat them as active (1.0).
		freshnessScore := float64(m.FreshnessScore)
		if freshnessScore == 0 {
			freshnessScore = 1.0
		}
		m.Score *= freshnessScore * recencyFactor
	}

	// Re-sort after freshness/decay adjustment.
	slices.SortFunc(merged, func(a, b domain.ScoredMemory) int {
		return cmp.Compare(b.Score, a.Score)
	})

	// ── Step 6: Inject pinned memories (kind:pinned always surfaced) ─────────
	// Pinned memories bypass retrieval entirely — they are always prepended to
	// the result, regardless of relevance score or min_importance threshold.
	//
	// What they do NOT bypass is eligibility: a pinned memory still has to satisfy
	// scope/tags. "Pinned" means "do not let ranking bury this", not "show this to a
	// caller who asked for a different scope" — otherwise a caller asking for
	// scope='agent' gets workspace rows back and the isolation contract is broken by
	// the one path that is exempt from every other check.
	//
	// Nor do they bypass `limit`. Injection happens BEFORE the trim below, so a
	// pinned row DISPLACES the weakest retrieval hit rather than being handed to
	// the caller on top of a full page. Prepending after the trim (as this did
	// until that fix) returned limit+len(pinned) rows: `limit` stopped being a
	// bound the caller could rely on, and the overflow was invisible because the
	// response still echoed the requested limit.
	var pinnedProjID *uuid.UUID
	if opts.ProjectID != uuid.Nil {
		pinnedProjID = &opts.ProjectID
	}
	if pinned, pinnedErr := s.memRepo.FindPinned(ctx, opts.WorkspaceID, pinnedProjID); pinnedErr == nil && len(pinned) > 0 {
		seenIDs := make(map[uuid.UUID]struct{}, len(merged))
		for _, m := range merged {
			seenIDs[m.ID] = struct{}{}
		}
		var pinnedScored []domain.ScoredMemory
		for _, p := range pinned {
			if _, seen := seenIDs[p.ID]; seen {
				continue // already in results via retrieval
			}
			if !searchFilter.Allows(p) {
				continue // pinned still has to be eligible for THIS query
			}
			pinnedScored = append(pinnedScored, domain.ScoredMemory{Memory: p, Score: pinnedSentinelScore})
		}
		merged = append(pinnedScored, merged...)
	}

	if !feedback {
		merged = finalEligible(merged, opts, time.Now())
	}

	// ── Step 7: Trim to requested limit — LAST, after every injection ────────
	// Everything that can add rows must run above this line. `limit` is a
	// contract with the caller, not a hint applied midway through the pipeline.
	if len(merged) > opts.Limit {
		merged = merged[:opts.Limit]
	}

	// Top-1 of the FINAL page, for mesh_memory_recall_top_score — captured after
	// the trim, from the rows the caller actually receives. Pinned rows are
	// skipped via their sentinel score: a synthetic 2.0 no retrieval score can
	// reach, and counting one would let a page saved entirely by pinning report
	// a perfect top score. Displacement counts too: when eligible pinned rows
	// fill the limit and the trim discards every retrieval row, the served page
	// is pinned-only and the pre-injection retrieval score must NOT be observed
	// (review P1) — that would be the same non-empty-but-useless
	// blindness the metric exists to remove. merged is sorted descending and
	// pinned rows sort first, so the first non-sentinel row IS the top retrieval
	// score; 0.0 when the page holds none, which is what an empty or pinned-only
	// page observes into the lowest bucket.
	topScore := 0.0
	for _, m := range merged {
		if m.Score >= pinnedSentinelScore {
			continue
		}
		topScore = m.Score
		break
	}

	// ── Boost relevance + touch last_accessed_at as positive feedback (non-fatal) ──
	// Both only on what the caller actually receives — rows trimmed above were never
	// seen and must not be treated as a hit. TouchAccessed used to run inside each
	// arm's own repo method, over its own oversized pre-fusion candidate pool
	// (poolSize = limit*candidateMultiplier); that counted "was a candidate before
	// RRF/filters/trim" as "accessed", which is why runReviewTriage's 60-day stale
	// branch never fired in production — almost any review_needed
	// row surfaces in SOME recall's candidate pool sooner or later. Moved here to
	// match BoostRelevance's existing, correct scope.
	if feedback && len(merged) > 0 {
		ids := make([]uuid.UUID, len(merged))
		for i, r := range merged {
			ids[i] = r.ID
		}
		_ = s.memRepo.BoostRelevance(ctx, ids)
		_ = s.memRepo.TouchAccessed(ctx, ids)
	}

	if feedback && len(merged) == 0 {
		pkgmetrics.RecordMemoryRecallEmpty(string(searchMode))
	}
	// Unconditional — including empty and pinned-only pages (topScore 0.0), and
	// excluding only the validation-error early returns that never ran the arms.
	// That keeps _count equal to mesh_memory_recall_total, so a bucket's share
	// of _count reads directly as "share of all recalls this useless".
	if feedback {
		pkgmetrics.ObserveMemoryRecallTopScore(string(searchMode), topScore)
	}

	return merged, stats, nil
}

// applyExtendedFilters filters a slice of ScoredMemory using the extended RecallOpts fields
// (CreatedBy, Since, Until, RelevanceMin, ExcludeSuperseded, StatusFilter, MinImportance).
//
// Scope/Tags/TagsAny are ALSO re-checked here, via the same MemorySearchFilter both arms
// use as SQL. That is deliberate redundancy, not the enforcement point: the arms are the
// enforcement point, because only they can keep an eligible row from being cut. This pass
// is the second lock — it catches any row reaching the client through a path that did not
// pre-filter, and it makes scope isolation hold even if an arm is later changed to ignore
// the filter. Before an internal ticket there was no scope branch here at all and the BM25 arm was
// never given scope, so scope was unenforced on every BM25 row and unenforced entirely in
// bm25-only mode — the fail-open path taken whenever the embedder is down.
func applyExtendedFilters(items []domain.ScoredMemory, opts domain.RecallOpts) []domain.ScoredMemory {
	searchFilter := opts.SearchFilter()
	out := items[:0]
	for _, m := range items {
		if !searchFilter.Allows(m.Memory) {
			continue
		}
		if opts.ExcludeSuperseded && m.Status == domain.MemoryStatusSuperseded {
			continue
		}
		if len(opts.StatusFilter) > 0 {
			match := false
			for _, s := range opts.StatusFilter {
				if m.Status == s {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		if opts.CreatedBy != nil {
			if m.AgentID == nil || *m.AgentID != *opts.CreatedBy {
				continue
			}
		}
		if opts.SourceType != "" && m.SourceType != opts.SourceType {
			continue
		}
		if opts.Since != nil && m.CreatedAt.Before(*opts.Since) {
			continue
		}
		if opts.Until != nil && m.CreatedAt.After(*opts.Until) {
			continue
		}
		if opts.RelevanceMin != nil && m.Relevance < *opts.RelevanceMin {
			continue
		}
		if opts.MinImportance != nil && m.ImportanceScore < *opts.MinImportance {
			continue
		}
		// NB: Scope/Tags/TagsAny are handled by searchFilter.Allows at the top of the loop.
		out = append(out, m)
	}
	return out
}

// reciprocalRankFusion merges keyword and vector result lists using RRF scoring.
// The formula is: score(d) = kwW/(k+rank_kw) + vecW/(k+rank_vec)
// where k=60 is the standard RRF constant.
func reciprocalRankFusion(kw, vec []domain.ScoredMemory, textWeight, vectorWeight float64) []domain.ScoredMemory {
	type entry struct {
		mem   domain.Memory
		score float64
		// dense is the vector arm's raw cosine for this item, nil when the arm
		// did not score it. Carried through the merge untouched (see
		// ScoredMemory.DenseScore): the fused score below is rank-only.
		dense *float64
	}
	scores := make(map[uuid.UUID]*entry)

	for rank, m := range kw {
		id := m.ID
		if _, ok := scores[id]; !ok {
			mc := m.Memory
			scores[id] = &entry{mem: mc}
		}
		scores[id].score += textWeight * (1.0 / (float64(rrfK) + float64(rank+1)))
	}

	for rank, m := range vec {
		id := m.ID
		if _, ok := scores[id]; !ok {
			mc := m.Memory
			scores[id] = &entry{mem: mc}
		}
		scores[id].score += vectorWeight * (1.0 / (float64(rrfK) + float64(rank+1)))
		// In the vector arm Score IS the cosine; snapshot it now because the
		// fused score overwrites it below. Fresh take per iteration so each
		// entry points at its own value.
		cos := m.Score
		scores[id].dense = &cos
	}

	result := make([]domain.ScoredMemory, 0, len(scores))
	for _, e := range scores {
		result = append(result, domain.ScoredMemory{
			Memory:     e.mem,
			Score:      e.score,
			DenseScore: e.dense,
		})
	}
	slices.SortFunc(result, func(a, b domain.ScoredMemory) int {
		return cmp.Compare(b.Score, a.Score)
	})
	return result
}
