package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/embedding"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
)

// embedAndStore embeds text and persists the resulting vector(s) for the given memory ID.
// Called asynchronously from Remember; errors are logged but never surfaced to callers.
// When embedSem is configured (MemoryWithEmbedConcurrency), it caps how many embed calls
// run concurrently; otherwise embedding remains unbounded. embedSem is shared with the
// query-embed call in RecallWithStats and with BatchEmbed (see acquireEmbedSem) — it is
// a bound on the whole memoryService's embedder client, not just this write path
// (EMBEDDING_CONCURRENCY looked like a global bound but originally only gated this one call
// site, leaving the recall query embed to stampede the embedder unbounded).
//
// When chunkRepo is configured (MemoryWithChunkRepo), text is split into chunks (see
// The prod embedder silently truncates past ~2000 chars, so a memory longer
// than that needs more than one vector to be fully searchable) and each chunk's vector is
// stored in memory_chunks — memories.embedding is left untouched for that memory. Without
// chunkRepo, the legacy single-vector path applies unchanged.
// embedAndStore embeds a memory's content and persists the resulting vector(s).
// prefix (the memory's key + tags, space-joined) is prepended to every embedded
// unit — the whole content in the single-vector path below, and every chunk in
// embedChunked — but is never itself chunked and never shifts chunk_start/
// chunk_end, which stay byte offsets into content alone (see embedChunked's doc
// and an internal ticket: prefixing only chunk 0 of a composite pre-chunked string left
// ~94% of a multi-chunk memory's chunks searchable without its own key).
// acquireEmbedSem blocks until an embedSem slot is free, or ctx is done — in which
// case it returns ctx.Err() and holds no slot. A nil embedSem (the default,
// EMBEDDING_CONCURRENCY unset) always succeeds immediately, so every call site can
// use this unconditionally regardless of whether a limit is configured.
//
// Pass context.Background() (never the call's own ctx) at a site that establishes
// its OWN embed-budget deadline immediately after acquiring — embedAndStore's
// chunked and single-vector paths both do this via embedBudget() — so time spent
// queued for a slot is never charged against that budget; see embedAndStore's doc
// for why that matters. Pass the caller's own ctx at a site with no such invented
// budget (RecallWithStats, BatchEmbed) — there, honoring the caller's deadline
// while queued is correct: a recall stuck behind a full semaphore should fail open
// to BM25 like any other embed failure, not outlive the request that asked for it.
func (s *memoryService) acquireEmbedSem(ctx context.Context) (release func(), err error) {
	if s.embedSem == nil {
		return func() {}, nil
	}
	select {
	case s.embedSem <- struct{}{}:
		return func() { <-s.embedSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *memoryService) embedAndStore(id uuid.UUID, content, prefix string) {
	// Counted from the moment this goroutine starts, before it ever queues for
	// embedSem — see MemoryEmbedInFlight's doc: a caller needs the backlog
	// depth, not just active-slot occupancy.
	pkgmetrics.StartMemoryEmbedInFlight()
	defer pkgmetrics.FinishMemoryEmbedInFlight()

	release, _ := s.acquireEmbedSem(context.Background()) // never errors on a Background ctx
	defer release()

	if s.chunkRepo != nil {
		// Budget scales with the number of embedder ROUND TRIPS this memory needs, not
		// with the memory itself. A flat 30s per memory was a hidden "no longer than
		// ~12 chunks under load" limit: chunking multiplied the calls by N while the
		// budget stayed constant, so long documents died mid-document (538 deadline
		// failures at chunk 12-15 of 18-24 in one loaded window) — silently,
		// since the goroutine only logs. Batching makes it one round trip for almost
		// every memory; this scaling is the insurance for when it isn't.
		pieces := chunkText(content, defaultChunkSize, defaultChunkOverlap)
		ctx, cancel := context.WithTimeout(context.Background(), embedBudget(len(pieces)))
		defer cancel()
		if err := s.embedChunked(ctx, id, content, prefix); err != nil {
			if isForeignKeyViolation(err) {
				// The memory was deleted while this goroutine was still embedding it
				// (bench fixtures are created and swept within seconds). Not an
				// embedding failure — counting it as one masks the real ones.
				return
			}
			pkgmetrics.MemoryEmbedFailuresTotal.WithLabelValues("store").Inc()
			slog.Warn("memory embed: chunked embed failed", "memory_id", id, "chunks", len(pieces), "error", err)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), embedBudget(1))
	defer cancel()

	vec, err := s.embedder.Embed(ctx, prefix+content)
	if err != nil {
		pkgmetrics.MemoryEmbedFailuresTotal.WithLabelValues("store").Inc()
		slog.Warn("memory embed: embed failed", "memory_id", id, "error", err)
		return
	}
	if len(vec) == 0 {
		return
	}
	if err := s.memRepo.UpdateEmbedding(ctx, id, vec, s.embedder.Model(), s.embedder.Dimensions()); err != nil {
		slog.Warn("memory embed: store failed", "memory_id", id, "error", err)
	}
}

// embedChunked splits content into chunks, embeds each one (with prefix prepended)
// individually, and atomically replaces the memory's chunk rows (ReplaceChunks —
// delete+reinsert in one transaction, which is what makes re-embedding idempotent:
// chunkText is deterministic, so re-running this on the same content always produces
// the same rows).
//
// prefix (key + tags, space-joined — see embedAndStore) is prepended to EVERY chunk's
// embedded text, never chunked itself and never part of the stored chunk_start/
// chunk_end. Before this, the composite key+content+tags string was chunked as a
// whole, so the key landed only in chunk 0 and tags only in the last chunk — ~94% of
// a multi-chunk memory's chunks were searchable without the memory's own key
// Measured fix (variant B2, not the naive "prefix the existing composite
// chunks" B1, which failed its own single-chunk control): +0.058 MRR on the live query
// distribution, +0.112 on multi-chunk memories specifically, and a genuine ~0 on the
// single-chunk control where the mechanism cannot apply.
//
// embedding_dim is taken from len(vec) — the actual returned vector — never from
// s.embedder.Dimensions() (the configured value). Trusting the config is exactly the bug
// that left embedding_dim=0 on every row before EMBEDDING_DIMENSIONS was set (see an internal ticket
// subtask 4): a misconfigured or zero-value config would propagate through every chunk
// instead of surfacing as a mismatch.
//
// A chunk whose embed call fails aborts the whole memory's replace (returns early without
// calling ReplaceChunks) rather than writing a partial set — a memory with 3 of 4 chunks
// embedded would look chunked but silently drop content, the same class of failure this
// entire fix exists to close.
func (s *memoryService) embedChunked(ctx context.Context, id uuid.UUID, content, prefix string) error {
	return s.embedChunkedStoring(ctx, id, content, prefix, s.memRepo.UpdateEmbedding)
}

// embedChunkedStoring is embedChunked with the memories.embedding write-back injected, so a
// repair path can re-embed an existing memory without the `updated_at = NOW()` bump that
// UpdateEmbedding carries (RechunkStale passes UpdateEmbeddingKeepUpdatedAt). Only the
// write-back differs — chunking, prefixing and ReplaceChunks are shared, so the two paths
// cannot drift into producing different chunks for the same memory.
func (s *memoryService) embedChunkedStoring(
	ctx context.Context,
	id uuid.UUID,
	content, prefix string,
	storeVector func(context.Context, uuid.UUID, []float32, string, int) error,
) error {
	pieces := chunkText(content, defaultChunkSize, defaultChunkOverlap)
	if len(pieces) == 0 {
		return nil
	}
	texts := make([]string, len(pieces))
	for i, p := range pieces {
		texts[i] = prefix + p.Text
	}

	// ONE batched call (per 32 chunks) instead of one call per chunk. Sequential
	// per-chunk calls put ~20x the load on a shared embedder instance and made the
	// failure probability grow with document length — i.e. chunking failed hardest on
	// exactly the long documents it exists to serve.
	vecs, err := embedWithRetry(ctx, s.embedder, texts)
	if err != nil {
		return fmt.Errorf("embed %d chunks: %w", len(pieces), err)
	}
	if len(vecs) != len(pieces) {
		return fmt.Errorf("embed %d chunks: embedder returned %d vectors", len(pieces), len(vecs))
	}

	runes := []rune(content)
	chunks := make([]domain.MemoryChunk, 0, len(pieces))
	var firstVec []float32
	for i, p := range pieces {
		vec := vecs[i]
		if len(vec) == 0 {
			continue
		}
		if firstVec == nil {
			firstVec = vec
		}
		chunks = append(chunks, domain.MemoryChunk{
			ChunkIdx:       i,
			ChunkStart:     runeOffsetToByteOffset(runes, p.Start),
			ChunkEnd:       runeOffsetToByteOffset(runes, p.End),
			Embedding:      domain.EncodeEmbedding(vec),
			EmbeddingModel: s.embedder.Model(),
			EmbeddingDim:   len(vec),
		})
	}
	if len(chunks) == 0 {
		// Every chunk's embed call returned an empty vector (e.g. the embedder
		// is a noop or degraded) — leave any existing rows alone rather than
		// wiping a memory's searchable chunks because of a transient failure.
		return nil
	}
	if err := s.chunkRepo.ReplaceChunks(ctx, id, chunks); err != nil {
		return err
	}
	// STOPGAP (live regression caught in an internal ticket verify): VectorSearch's
	// read path has not been rewired onto memory_chunks yet (that's subtask 6/8,
	// still open) — it still requires memories.embedding IS NOT NULL. Writing only
	// the chunks, as the original design intended once read-path lands, made every
	// memory embedded through this path invisible to dense search: brand-new memories
	// never had memories.embedding populated at all (~200/hour after deploy). Until
	// VectorSearch reads memory_chunks directly, keep memories.embedding populated too
	// — the first chunk's vector, not the whole document, so this stays proportionate
	// to what a single embed call already produced (no extra embedder round trip).
	// UpdateEmbedding also sets embedding_model/embedding_dim, so it subsumes the old
	// MarkEmbeddingModel-only watermark this replaced.
	if err := storeVector(ctx, id, firstVec, s.embedder.Model(), len(firstVec)); err != nil {
		return fmt.Errorf("update embedding (chunked stopgap): %w", err)
	}
	return nil
}

// runeOffsetToByteOffset converts a rune index into runes (as produced by chunkText,
// which operates on runes to never split a multi-byte character) into the equivalent
// byte offset into the original string — the unit memory_chunks.chunk_start/chunk_end
// are stored in (ADR-0002), matching how Postgres substring() and most tooling index text.
func runeOffsetToByteOffset(runes []rune, runeOffset int) int {
	return len(string(runes[:runeOffset]))
}

// BatchEmbed finds all memories that need (re)embedding with the configured embedder —
// those with no vector, AND those whose vector was produced by a different model — and
// embeds them. It is a no-op when the embedder is the noop variant. Returns the count of
// memories successfully embedded.
//
// Including the different-model case is what makes switching embedding provider/model a
// supported operation: a vector from another model sits in another vector space, scores 0
// in cosineSimilarity (dimension guard), and would otherwise remain invisible to semantic
// recall forever. Call this repeatedly (it works in batches) after changing the provider.
//
// Both branches write through UpdateEmbeddingKeepUpdatedAt, not UpdateEmbedding: every row
// this selects is an EXISTING memory nobody edited — only its embedding representation is
// catching up (to the current model, or, via the chunked branch, to the current chunking
// scheme). Bumping updated_at here would be the same defect RechunkStale was built to avoid
// (see its doc and an internal ticket): MarkStaleByAge and DecayRelevance key off that column, and a
// provider switch selects the WHOLE corpus into this loop, silently resetting both clocks in
// one run with the original timestamps recoverable from nowhere.
func (s *memoryService) BatchEmbed(ctx context.Context, workspaceID uuid.UUID) (int, error) {
	if embedding.IsNoop(s.embedder) {
		return 0, nil
	}

	const batchSize = 100
	memories, err := s.memRepo.ListNeedingEmbedding(ctx, workspaceID, s.embedder.Model(), batchSize)
	if err != nil {
		return 0, fmt.Errorf("memory batch embed: list: %w", err)
	}

	count := 0
	for _, m := range memories {
		prefix := m.Key + " " + strings.Join(m.Tags, " ") + " "

		// This loop is already sequential (one memory at a time), so the semaphore
		// never gates BatchEmbed against itself. It still needs a slot: BatchEmbed
		// shares s.embedder with embedAndStore and RecallWithStats, and a manual
		// backfill run concurrently with live write/recall traffic must count
		// against the same budget rather than adding an extra unbounded caller.
		release, semErr := s.acquireEmbedSem(ctx)
		if semErr != nil {
			slog.Warn("memory batch embed: semaphore wait aborted", "error", semErr)
			break // ctx is dead; every remaining acquire would fail identically
		}

		if s.chunkRepo != nil {
			embedErr := s.embedChunkedStoring(ctx, m.ID, m.Content, prefix, s.memRepo.UpdateEmbeddingKeepUpdatedAt)
			release()
			if embedErr != nil {
				slog.Warn("memory batch embed: chunked embed failed", "memory_id", m.ID, "error", embedErr)
				continue
			}
			count++
			continue
		}

		vec, embedErr := s.embedder.Embed(ctx, prefix+m.Content)
		release()
		if embedErr != nil {
			slog.Warn("memory batch embed: embed failed", "memory_id", m.ID, "error", embedErr)
			continue
		}
		if len(vec) == 0 {
			continue
		}
		if storeErr := s.memRepo.UpdateEmbeddingKeepUpdatedAt(ctx, m.ID, vec, s.embedder.Model(), s.embedder.Dimensions()); storeErr != nil {
			slog.Warn("memory batch embed: store failed", "memory_id", m.ID, "error", storeErr)
			continue
		}
		count++
	}

	return count, nil
}

// BackfillChunks finds memories in workspaceID with no memory_chunks rows yet and embeds
// them through the chunked path — see the interface doc for why this needs its own
// selection query rather than reusing BatchEmbed's model-switch filter. A no-op (0, nil)
// when chunked embedding isn't configured or the embedder is a noop, matching BatchEmbed's
// convention: this is a normal "nothing to do yet" state, not an error.
//
// Writes through UpdateEmbeddingKeepUpdatedAt for the same reason as BatchEmbed above: this
// is chunking a memory that already existed with content nobody is editing right now, not a
// write to the memory itself.
func (s *memoryService) BackfillChunks(ctx context.Context, workspaceID uuid.UUID, limit int) (int, error) {
	if s.chunkRepo == nil || embedding.IsNoop(s.embedder) {
		return 0, nil
	}
	if limit <= 0 {
		limit = 100
	}

	memories, err := s.memRepo.ListNotYetChunked(ctx, workspaceID, limit)
	if err != nil {
		return 0, fmt.Errorf("backfill chunks: list: %w", err)
	}

	count := 0
	for _, m := range memories {
		prefix := m.Key + " " + strings.Join(m.Tags, " ") + " "
		if embedErr := s.embedChunkedStoring(ctx, m.ID, m.Content, prefix, s.memRepo.UpdateEmbeddingKeepUpdatedAt); embedErr != nil {
			slog.Warn("memory backfill chunks: embed failed", "memory_id", m.ID, "error", embedErr)
			continue
		}
		count++
	}

	return count, nil
}

// RechunkStale re-embeds memories whose chunk offsets no longer index their content — the
// pre-#494 corpus, chunked as the composite key+content+tags rather than content alone. See
// the interface doc for the contract and ListNeedingRechunk's doc for why the selection reads
// chunk offsets instead of a version column.
//
// `remaining` is re-counted from the database AFTER the batch, never derived from
// `processed`. The two are independent on purpose: a repair job that reports how many rows it
// touched cannot tell "healed them all" from "never selected the sick ones", and the second
// is what actually happened in an internal ticket. When rows fail to re-embed, `processed` falls
// behind the batch size while `remaining` stops dropping — visible, instead of a confident
// count and a corpus that never converges.
func (s *memoryService) RechunkStale(ctx context.Context, workspaceID uuid.UUID, limit int) (processed, remaining int, err error) {
	if s.chunkRepo == nil || embedding.IsNoop(s.embedder) {
		// Not an error: same "nothing to do in this configuration" convention as
		// BackfillChunks. Still report `remaining` — an operator running this against a
		// deployment with chunking switched off deserves to see the population is there
		// and untouched, rather than a bare 0 that reads like "already converged".
		idle, countErr := s.memRepo.CountNeedingRechunk(ctx, workspaceID)
		if countErr != nil {
			return 0, 0, fmt.Errorf("rechunk stale: count: %w", countErr)
		}
		return 0, idle, nil
	}
	if limit <= 0 {
		limit = 100
	}

	memories, listErr := s.memRepo.ListNeedingRechunk(ctx, workspaceID, limit)
	if listErr != nil {
		return 0, 0, fmt.Errorf("rechunk stale: list: %w", listErr)
	}

	for _, m := range memories {
		prefix := m.Key + " " + strings.Join(m.Tags, " ") + " "
		// UpdateEmbeddingKeepUpdatedAt, not UpdateEmbedding: this is a repair of how an
		// existing memory was indexed, not an edit of the memory. Bumping updated_at here
		// would irreversibly reset staleness (MarkStaleByAge) and relevance decay
		// (DecayRelevance) for the entire corpus in one run.
		if embedErr := s.embedChunkedStoring(ctx, m.ID, m.Content, prefix, s.memRepo.UpdateEmbeddingKeepUpdatedAt); embedErr != nil {
			slog.Warn("memory rechunk stale: embed failed", "memory_id", m.ID, "error", embedErr)
			continue
		}
		processed++
	}

	remaining, countErr := s.memRepo.CountNeedingRechunk(ctx, workspaceID)
	if countErr != nil {
		return processed, 0, fmt.Errorf("rechunk stale: count remaining: %w", countErr)
	}
	return processed, remaining, nil
}

// embedBudgetPerCall is the wall-clock budget for a single embedder round trip. It was
// previously the budget for an entire memory, which silently became a cap on document
// length once chunking multiplied the calls per memory.
const embedBudgetPerCall = 30 * time.Second

// embedBudgetCap bounds the scaled budget so a pathologically long document cannot pin
// a goroutine (and its embedSem slot) indefinitely.
const embedBudgetCap = 5 * time.Minute

// embedMaxAttempts is the number of tries for one embed call. Under concurrent load the
// shared TEI instance returns context-deadline/5xx transiently, which is retryable — the
// pre-fix code had no retry at all, so a single blip lost the memory permanently (the
// goroutine logs and exits; nothing re-embeds it until a manual reindex).
const embedMaxAttempts = 3

// embedBudget returns the total budget for embedding a memory split into n chunks. Chunks
// are sent in batches of up to maxClientBatchSize per round trip, so the budget scales
// with the number of ROUND TRIPS, plus retry headroom — not with the chunk count directly.
func embedBudget(chunks int) time.Duration {
	if chunks < 1 {
		chunks = 1
	}
	roundTrips := (chunks + embedBatchSize - 1) / embedBatchSize
	budget := time.Duration(roundTrips) * embedBudgetPerCall * embedMaxAttempts
	if budget > embedBudgetCap {
		return embedBudgetCap
	}
	return budget
}

// embedBatchSize mirrors the embedder's client batch limit. Kept in sync with
// embedding.maxClientBatchSize; a mismatch only affects budget arithmetic, never correctness.
const embedBatchSize = 32

// embedRetryBackoff computes the wait before retry attempt N (N>=1) — 1s, then 2s,
// for the two backoffs embedMaxAttempts=3 allows. A package-level var, not a pure
// function, so tests can override it — see its doc in main_test.go's TestMain.
// Production behavior (the real formula below) is the default; nothing in the
// production build ever reassigns it.
var embedRetryBackoff = func(attempt int) time.Duration {
	return time.Duration(1<<(attempt-1)) * time.Second
}

// embedWithRetry calls EmbedBatch with bounded exponential backoff. It gives up
// immediately when the caller's context is done — retrying against an expired deadline
// burns the remaining budget for nothing.
func embedWithRetry(ctx context.Context, embedder embedding.Embedder, texts []string) ([][]float32, error) {
	var lastErr error
	for attempt := 0; attempt < embedMaxAttempts; attempt++ {
		if attempt > 0 {
			backoff := embedRetryBackoff(attempt)
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("embed retry aborted: %w", ctx.Err())
			case <-time.After(backoff):
			}
		}
		vecs, err := embedder.EmbedBatch(ctx, texts)
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			// Budget exhausted — further attempts cannot succeed.
			return nil, fmt.Errorf("embed after %d attempt(s): %w", attempt+1, err)
		}
	}
	return nil, fmt.Errorf("embed after %d attempts: %w", embedMaxAttempts, lastErr)
}
