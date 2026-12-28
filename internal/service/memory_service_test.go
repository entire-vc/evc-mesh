// Editing this file does not redeploy prod, and that is deliberate.
//
// `deploy-backend.yml` used to trigger on `internal/**` with no exclusion, so a
// merge touching only this file redeployed the backend — PR #407 did exactly
// that (deploy run 30339003119; /api/version moved 5d2cda8 -> ba7deae). The
// binary was identical either side of it, because the Go toolchain never
// compiles `_test.go` into a non-test build. The deploy changed nothing and
// destroyed an in-flight `memory-bench --update-baseline` capture, which spans
// two shas and must therefore refuse to score.
//
// #408 appended `'!**/*_test.go'` last in that trigger's `paths:`. PR-time
// Lint/Test/Build coverage is untouched — `ci.yml` runs on every PR and every
// push to main independently of this filter.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	dto "github.com/prometheus/client_model/go"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// ---------------------------------------------------------------------------
// mockMemoryRepo
// ---------------------------------------------------------------------------

type mockMemoryRepo struct {
	// guards embeddedWithModel/embeddedDim, written by UpdateEmbedding — the concurrency
	// tests below call it from many goroutines at once, unlike the rest of this mock's
	// single-threaded callers.
	mu sync.Mutex
	// set by ListNeedingEmbedding: the model BatchEmbed asked for (the SQL filter keys on it)
	embedModelAsked string
	// rows the fake repo hands back as "needs (re)embedding"
	needEmbedding []domain.Memory
	// rows the fake repo hands back as "not yet chunked" (ListNotYetChunked)
	notYetChunked []domain.Memory
	// rows the fake repo hands back as "chunk offsets no longer index content"
	// (ListNeedingRechunk), plus the population size CountNeedingRechunk reports and the
	// IDs written through the updated_at-preserving embedding write-back
	needRechunk            []domain.Memory
	rechunkRemaining       int
	listNeedingRechunkErr  error
	countNeedingRechunkErr error
	keptUpdatedAtIDs       []uuid.UUID
	// captured by UpdateEmbedding
	embeddedWithModel  string
	embeddedDim        int
	embeddedID         uuid.UUID
	embeddedVec        []float32
	updateEmbeddingErr error
	// captured by MarkEmbeddingModel (the chunked-embed watermark)
	markedEmbeddingModelID             uuid.UUID
	markedEmbeddingModelValue          string
	markEmbeddingModelErr              error
	listNotYetChunkedErr               error
	upsertFn                           func(ctx context.Context, mem *domain.Memory) error
	getByIDFn                          func(ctx context.Context, id uuid.UUID) (*domain.Memory, error)
	getByKeyFn                         func(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, agentID *uuid.UUID, key string, scope domain.MemoryScope) (*domain.Memory, error)
	fullTextSearchFn                   func(ctx context.Context, query string, wsID uuid.UUID, projID *uuid.UUID, scope string, tags []string, limit int, recencyWeight float64) ([]domain.ScoredMemory, error)
	fullTextSearchRankedFn             func(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, query string, filter domain.MemorySearchFilter, limit int) ([]domain.ScoredMemory, error)
	findByScopeFn                      func(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, scope string, limit int) ([]domain.Memory, error)
	listByWorkspaceProjectFn           func(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error)
	deleteFn                           func(ctx context.Context, id uuid.UUID) error
	boostRelevanceFn                   func(ctx context.Context, ids []uuid.UUID) error
	touchAccessedFn                    func(ctx context.Context, ids []uuid.UUID) error
	findByShortIDFn                    func() (*domain.Memory, error)
	setArchivedFn                      func() error
	setArchivedWithRevisionFn          func(ctx context.Context, id uuid.UUID, archived bool, reason string, actor, user *uuid.UUID) (*domain.MemoryArchiveResult, error)
	getHandArchivedByKeyFn             func(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, agentID *uuid.UUID, key string, scope domain.MemoryScope) (*domain.Memory, error)
	listByKeyFn                        func(ctx context.Context, lookup domain.MemoryKeyLookup) ([]domain.Memory, error)
	findByThreadIDFn                   func(ctx context.Context, wsID uuid.UUID, threadID string, excludeID uuid.UUID) ([]domain.Memory, error)
	findBySourceTaskIDsFn              func(ctx context.Context, wsID uuid.UUID, taskIDs []uuid.UUID) ([]domain.Memory, error)
	archiveStaleWorkspaceCheckpointsFn func(ctx context.Context, olderThan time.Duration, maxImportance float64) (int64, error)
	vectorSearchFn                     func(ctx context.Context, vec []float32, wsID uuid.UUID, projID *uuid.UUID, filter domain.MemorySearchFilter, limit int) ([]domain.ScoredMemory, error)
	findPinnedFn                       func(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID) ([]domain.Memory, error)

	// Versioning/history hooks. lastUpsertIntent and appendedRevisions are
	// captured rather than hooked so a test can assert on what the service
	// asked for without having to supply a stub first.
	lastUpsertIntent  domain.MemoryWriteIntent
	upsertCalls       int
	appendedRevisions []domain.MemoryRevision
	appendRevisionFn  func(ctx context.Context, rev domain.MemoryRevision) error
	listRevisionsFn   func(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error)
}

func (m *mockMemoryRepo) Upsert(ctx context.Context, mem *domain.Memory, intent domain.MemoryWriteIntent) error {
	m.lastUpsertIntent = intent
	m.upsertCalls++
	if m.upsertFn != nil {
		return m.upsertFn(ctx, mem)
	}
	return nil
}

func (m *mockMemoryRepo) AppendRevision(ctx context.Context, rev domain.MemoryRevision) error {
	m.appendedRevisions = append(m.appendedRevisions, rev)
	if m.appendRevisionFn != nil {
		return m.appendRevisionFn(ctx, rev)
	}
	return nil
}

func (m *mockMemoryRepo) ListRevisions(ctx context.Context, memoryID uuid.UUID, limit int) ([]domain.MemoryRevision, error) {
	if m.listRevisionsFn != nil {
		return m.listRevisionsFn(ctx, memoryID, limit)
	}
	return nil, nil
}

func (m *mockMemoryRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Memory, error) {
	if m.getByIDFn != nil {
		return m.getByIDFn(ctx, id)
	}
	return nil, nil
}

func (m *mockMemoryRepo) GetByKey(ctx context.Context, wsID uuid.UUID, projID, agentID *uuid.UUID, key string, scope domain.MemoryScope) (*domain.Memory, error) {
	if m.getByKeyFn != nil {
		return m.getByKeyFn(ctx, wsID, projID, agentID, key, scope)
	}
	return nil, nil
}

func (m *mockMemoryRepo) FullTextSearch(ctx context.Context, query string, wsID uuid.UUID, projID *uuid.UUID, scope string, tags []string, limit int, recencyWeight float64) ([]domain.ScoredMemory, error) {
	if m.fullTextSearchFn != nil {
		return m.fullTextSearchFn(ctx, query, wsID, projID, scope, tags, limit, recencyWeight)
	}
	return nil, nil
}

func (m *mockMemoryRepo) FindByScope(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, scope string, limit int) ([]domain.Memory, error) {
	if m.findByScopeFn != nil {
		return m.findByScopeFn(ctx, wsID, projID, scope, limit)
	}
	return nil, nil
}

func (m *mockMemoryRepo) ListByWorkspaceProject(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error) {
	if m.listByWorkspaceProjectFn != nil {
		return m.listByWorkspaceProjectFn(ctx, wsID, projID, filter)
	}
	return nil, 0, nil
}

func (m *mockMemoryRepo) Delete(ctx context.Context, id uuid.UUID) error {
	if m.deleteFn != nil {
		return m.deleteFn(ctx, id)
	}
	return nil
}

func (m *mockMemoryRepo) BoostRelevance(ctx context.Context, ids []uuid.UUID) error {
	if m.boostRelevanceFn != nil {
		return m.boostRelevanceFn(ctx, ids)
	}
	return nil
}

func (m *mockMemoryRepo) TouchAccessed(ctx context.Context, ids []uuid.UUID) error {
	if m.touchAccessedFn != nil {
		return m.touchAccessedFn(ctx, ids)
	}
	return nil
}

func (m *mockMemoryRepo) VectorSearch(ctx context.Context, vec []float32, wsID uuid.UUID, projID *uuid.UUID, filter domain.MemorySearchFilter, limit int) ([]domain.ScoredMemory, error) {
	if m.vectorSearchFn != nil {
		return m.vectorSearchFn(ctx, vec, wsID, projID, filter, limit)
	}
	return nil, nil
}

func (m *mockMemoryRepo) UpdateEmbedding(_ context.Context, id uuid.UUID, vec []float32, model string, dim int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updateEmbeddingErr != nil {
		return m.updateEmbeddingErr
	}
	m.embeddedWithModel = model
	m.embeddedDim = dim
	m.embeddedID = id
	m.embeddedVec = vec
	return nil
}

func (m *mockMemoryRepo) MarkEmbeddingModel(_ context.Context, id uuid.UUID, model string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.markEmbeddingModelErr != nil {
		return m.markEmbeddingModelErr
	}
	m.markedEmbeddingModelID = id
	m.markedEmbeddingModelValue = model
	return nil
}

func (m *mockMemoryRepo) DecayRelevance(_ context.Context) (int64, error) {
	return 0, nil
}

func (m *mockMemoryRepo) CleanExpired(_ context.Context) (int64, error) {
	return 0, nil
}

func (m *mockMemoryRepo) ListNeedingEmbedding(_ context.Context, _ uuid.UUID, model string, _ int) ([]domain.Memory, error) {
	m.embedModelAsked = model
	out := m.needEmbedding
	m.needEmbedding = nil // one batch, then drained — mirrors the real paging loop
	return out, nil
}

func (m *mockMemoryRepo) ListNotYetChunked(_ context.Context, _ uuid.UUID, _ int) ([]domain.Memory, error) {
	if m.listNotYetChunkedErr != nil {
		return nil, m.listNotYetChunkedErr
	}
	out := m.notYetChunked
	m.notYetChunked = nil // one batch, then drained — mirrors the real resumable-by-exclusion loop
	return out, nil
}

func (m *mockMemoryRepo) ListNeedingRechunk(_ context.Context, _ uuid.UUID, _ int) ([]domain.Memory, error) {
	if m.listNeedingRechunkErr != nil {
		return nil, m.listNeedingRechunkErr
	}
	out := m.needRechunk
	m.needRechunk = nil // one batch, then drained — mirrors the resumable-by-exclusion loop
	return out, nil
}

func (m *mockMemoryRepo) CountNeedingRechunk(_ context.Context, _ uuid.UUID) (int, error) {
	if m.countNeedingRechunkErr != nil {
		return 0, m.countNeedingRechunkErr
	}
	return m.rechunkRemaining, nil
}

// UpdateEmbeddingKeepUpdatedAt records the ID separately from UpdateEmbedding's capture so a
// test can assert WHICH write-back a path chose — the difference between them (does
// updated_at move) is invisible in the stored vector itself.
func (m *mockMemoryRepo) UpdateEmbeddingKeepUpdatedAt(ctx context.Context, id uuid.UUID, vec []float32, model string, dim int) error {
	if err := m.UpdateEmbedding(ctx, id, vec, model, dim); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keptUpdatedAtIDs = append(m.keptUpdatedAtIDs, id)
	return nil
}

func (m *mockMemoryRepo) List(_ context.Context, _ domain.MemoryListFilter) (*domain.MemoryListResult, error) {
	return &domain.MemoryListResult{}, nil
}

func (m *mockMemoryRepo) FindByShortID(_ context.Context, _ uuid.UUID, _ string) (*domain.Memory, error) {
	if m.findByShortIDFn != nil {
		return m.findByShortIDFn()
	}
	return nil, nil
}

func (m *mockMemoryRepo) SetArchivedWithRevision(ctx context.Context, id uuid.UUID, archived bool, reason string, actor, user *uuid.UUID) (*domain.MemoryArchiveResult, error) {
	if m.setArchivedWithRevisionFn != nil {
		return m.setArchivedWithRevisionFn(ctx, id, archived, reason, actor, user)
	}
	return nil, nil
}

func (m *mockMemoryRepo) GetHandArchivedByKey(ctx context.Context, wsID uuid.UUID, projID, agentID *uuid.UUID, key string, scope domain.MemoryScope) (*domain.Memory, error) {
	if m.getHandArchivedByKeyFn != nil {
		return m.getHandArchivedByKeyFn(ctx, wsID, projID, agentID, key, scope)
	}
	return nil, nil
}

func (m *mockMemoryRepo) ListByKey(ctx context.Context, lookup domain.MemoryKeyLookup) ([]domain.Memory, error) {
	if m.listByKeyFn != nil {
		return m.listByKeyFn(ctx, lookup)
	}
	return nil, nil
}

func (m *mockMemoryRepo) SetArchived(_ context.Context, _ uuid.UUID, _ bool) error {
	if m.setArchivedFn != nil {
		return m.setArchivedFn()
	}
	return nil
}

func (m *mockMemoryRepo) FindByThreadID(ctx context.Context, wsID uuid.UUID, threadID string, excludeID uuid.UUID) ([]domain.Memory, error) {
	if m.findByThreadIDFn != nil {
		return m.findByThreadIDFn(ctx, wsID, threadID, excludeID)
	}
	return nil, nil
}

func (m *mockMemoryRepo) FindBySourceTaskIDs(ctx context.Context, wsID uuid.UUID, taskIDs []uuid.UUID) ([]domain.Memory, error) {
	if m.findBySourceTaskIDsFn != nil {
		return m.findBySourceTaskIDsFn(ctx, wsID, taskIDs)
	}
	return nil, nil
}

func (m *mockMemoryRepo) ArchiveStaleWorkspaceCheckpoints(ctx context.Context, olderThan time.Duration, maxImportance float64) (int64, error) {
	if m.archiveStaleWorkspaceCheckpointsFn != nil {
		return m.archiveStaleWorkspaceCheckpointsFn(ctx, olderThan, maxImportance)
	}
	return 0, nil
}

func (m *mockMemoryRepo) FindPinned(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID) ([]domain.Memory, error) {
	if m.findPinnedFn != nil {
		return m.findPinnedFn(ctx, wsID, projID)
	}
	return nil, nil
}

func (m *mockMemoryRepo) ExpireByValidUntil(ctx context.Context) (int64, error) {
	return 0, nil
}

func (m *mockMemoryRepo) MarkStaleByAge(ctx context.Context, epoch time.Time, staleAfter time.Duration) (int64, error) {
	return 0, nil
}

func (m *mockMemoryRepo) SetMemoryStatus(ctx context.Context, id uuid.UUID, status domain.MemoryStatus, supersededBy *uuid.UUID) error {
	return nil
}

func (m *mockMemoryRepo) ListCreatedSince(ctx context.Context, since time.Time, limit int) ([]domain.Memory, error) {
	return nil, nil
}

func (m *mockMemoryRepo) FullTextSearchRanked(ctx context.Context, wsID uuid.UUID, projID *uuid.UUID, query string, filter domain.MemorySearchFilter, limit int) ([]domain.ScoredMemory, error) {
	if m.fullTextSearchRankedFn != nil {
		return m.fullTextSearchRankedFn(ctx, wsID, projID, query, filter, limit)
	}
	return nil, nil
}

func (m *mockMemoryRepo) ListReviewNeeded(_ context.Context, _ int) ([]domain.Memory, error) {
	return nil, nil
}

func (m *mockMemoryRepo) FindNewerMatch(_ context.Context, _ uuid.UUID, _ string, _ *int64, _ string, _ uuid.UUID, _ time.Time) (*domain.Memory, error) {
	return nil, nil
}

func (m *mockMemoryRepo) AppendTag(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}

// Verify mockMemoryRepo satisfies the interface at compile time.
var _ repository.MemoryRepository = (*mockMemoryRepo)(nil)

// ---------------------------------------------------------------------------
// mockMemoryEdgeRepo
// ---------------------------------------------------------------------------

type mockMemoryEdgeRepo struct {
	upsertEdgeFn func(edge *domain.MemoryEdge) error
	// neighbors maps a frontier memory ID to the edges radiating from it. Used by
	// RecallGraph BFS tests; nil means "no edges", matching the default behaviour.
	neighbors map[uuid.UUID][]domain.MemoryEdge
}

func (m *mockMemoryEdgeRepo) UpsertEdge(_ context.Context, edge *domain.MemoryEdge) error {
	if m.upsertEdgeFn != nil {
		return m.upsertEdgeFn(edge)
	}
	return nil
}

func (m *mockMemoryEdgeRepo) ReinforceEdge(_ context.Context, _, _ uuid.UUID, _ domain.MemoryEdgeRelationshipType) error {
	return nil
}
func (m *mockMemoryEdgeRepo) GetNeighbors(_ context.Context, ids []uuid.UUID, _ uuid.UUID, threshold float64, _ int) ([]domain.MemoryEdge, error) {
	if m.neighbors == nil {
		return nil, nil
	}
	var out []domain.MemoryEdge
	for _, id := range ids {
		for _, e := range m.neighbors[id] {
			if float64(e.Weight) >= threshold {
				out = append(out, e)
			}
		}
	}
	return out, nil
}
func (m *mockMemoryEdgeRepo) DecayWeights(_ context.Context) (int64, error)   { return 0, nil }
func (m *mockMemoryEdgeRepo) PruneDeadEdges(_ context.Context) (int64, error) { return 0, nil }

// Verify mockMemoryEdgeRepo satisfies the interface at compile time.
var _ repository.MemoryEdgeRepository = (*mockMemoryEdgeRepo)(nil)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newMemoryService(repo *mockMemoryRepo) MemoryService {
	return newMemoryServiceWithEdges(repo, &mockMemoryEdgeRepo{})
}

func newMemoryServiceWithEdges(repo *mockMemoryRepo, edgeRepo *mockMemoryEdgeRepo) MemoryService {
	return NewMemoryService(repo, edgeRepo, nil) // nil embedder → NoopEmbedder (keyword-only)
}

func baseMemory(wsID uuid.UUID) *domain.Memory {
	return &domain.Memory{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Key:         "test-key",
		Content:     "some content",
		Scope:       domain.ScopeProject,
	}
}

// ---------------------------------------------------------------------------
// TestRemember_CreateNew
// ---------------------------------------------------------------------------

func TestRemember_CreateNew(t *testing.T) {
	wsID := uuid.New()
	repo := &mockMemoryRepo{
		// GetByKey returns nil — no existing entry.
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil
		},
		upsertFn: func(_ context.Context, _ *domain.Memory) error {
			return nil
		},
	}

	svc := newMemoryService(repo)
	mem := baseMemory(wsID)

	result, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.NoError(t, err)
	assert.Equal(t, "created", result.Outcome)
}

// ---------------------------------------------------------------------------
// TestRemember_UpdateExisting
// ---------------------------------------------------------------------------

func TestRemember_UpdateExisting(t *testing.T) {
	wsID := uuid.New()
	existingID := uuid.New()

	existing := &domain.Memory{
		ID:          existingID,
		WorkspaceID: wsID,
		Key:         "my-key",
		Content:     "old content",
		Scope:       domain.ScopeProject,
	}

	repo := &mockMemoryRepo{
		// GetByKey returns the existing entry.
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return existing, nil
		},
		upsertFn: func(_ context.Context, _ *domain.Memory) error {
			return nil
		},
	}

	svc := newMemoryService(repo)
	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "my-key",
		Content:     "new content",
		Scope:       domain.ScopeProject,
	}

	result, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.NoError(t, err)
	assert.Equal(t, "updated", result.Outcome)
	// The service must copy the existing ID onto mem so the DB upsert targets the correct row.
	assert.Equal(t, existingID, mem.ID)
}

// ---------------------------------------------------------------------------
// TestRemember_SetsSimhash
// ---------------------------------------------------------------------------

func TestRemember_SetsSimhash(t *testing.T) {
	wsID := uuid.New()
	var capturedMem *domain.Memory
	repo := &mockMemoryRepo{
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil
		},
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			capturedMem = mem
			return nil
		},
	}

	svc := newMemoryService(repo)
	mem := baseMemory(wsID)
	mem.Content = "this is a longer content that will get a valid simhash fingerprint"

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	require.NotNil(t, capturedMem)
	assert.NotNil(t, capturedMem.ContentSimhash, "ContentSimhash must be set after Remember()")
	assert.NotEqual(t, int64(0), *capturedMem.ContentSimhash, "ContentSimhash should be non-zero for substantial text")
}

// ---------------------------------------------------------------------------
// TestRemember_SetsStatusActive
// ---------------------------------------------------------------------------

func TestRemember_SetsStatusActive(t *testing.T) {
	wsID := uuid.New()
	var capturedMem *domain.Memory
	repo := &mockMemoryRepo{
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil
		},
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			capturedMem = mem
			return nil
		},
	}

	svc := newMemoryService(repo)
	mem := baseMemory(wsID)

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	require.NotNil(t, capturedMem)
	assert.Equal(t, domain.MemoryStatusActive, capturedMem.Status)
	assert.Equal(t, float32(1.0), capturedMem.FreshnessScore)
}

// ---------------------------------------------------------------------------
// TestApplyExtendedFilters_ExcludeSuperseded
// ---------------------------------------------------------------------------

func TestApplyExtendedFilters_ExcludeSuperseded(t *testing.T) {
	items := []domain.ScoredMemory{
		{Memory: domain.Memory{ID: uuid.New(), Status: domain.MemoryStatusActive}, Score: 1.0},
		{Memory: domain.Memory{ID: uuid.New(), Status: domain.MemoryStatusSuperseded}, Score: 0.9},
		{Memory: domain.Memory{ID: uuid.New(), Status: domain.MemoryStatusStale}, Score: 0.8},
	}

	opts := domain.RecallOpts{ExcludeSuperseded: true}
	result := applyExtendedFilters(items, opts)

	assert.Len(t, result, 2, "superseded memory should be excluded")
	for _, m := range result {
		assert.NotEqual(t, domain.MemoryStatusSuperseded, m.Status)
	}
}

// ---------------------------------------------------------------------------
// TestApplyExtendedFilters_StatusFilter
// ---------------------------------------------------------------------------

func TestApplyExtendedFilters_StatusFilter(t *testing.T) {
	items := []domain.ScoredMemory{
		{Memory: domain.Memory{ID: uuid.New(), Status: domain.MemoryStatusActive}, Score: 1.0},
		{Memory: domain.Memory{ID: uuid.New(), Status: domain.MemoryStatusSuperseded}, Score: 0.9},
		{Memory: domain.Memory{ID: uuid.New(), Status: domain.MemoryStatusStale}, Score: 0.8},
	}

	opts := domain.RecallOpts{StatusFilter: []domain.MemoryStatus{domain.MemoryStatusActive, domain.MemoryStatusStale}}
	result := applyExtendedFilters(items, opts)

	assert.Len(t, result, 2)
	for _, m := range result {
		assert.NotEqual(t, domain.MemoryStatusSuperseded, m.Status)
	}
}

// ---------------------------------------------------------------------------
// TestRemember_InvalidKey
// ---------------------------------------------------------------------------

func TestRemember_InvalidKey(t *testing.T) {
	tests := []struct {
		name string
		key  string
	}{
		{"spaces", "hello world"},
		{"uppercase", "Hello-World"},
		{"special chars", "key!@#"},
		{"single char", "a"}, // regex requires at least two chars
		{"starts with hyphen", "-bad-key"},
		{"ends with hyphen", "bad-key-"},
		{"empty", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &mockMemoryRepo{}
			svc := newMemoryService(repo)

			mem := &domain.Memory{
				WorkspaceID: uuid.New(),
				Key:         tt.key,
				Content:     "content",
				Scope:       domain.ScopeProject,
			}

			_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

			require.Error(t, err)
			var apiErr *apierror.Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		})
	}
}

// ---------------------------------------------------------------------------
// TestRemember_ReservedTags
// ---------------------------------------------------------------------------

// newMemoryServiceWithWorkspaceRepo wires the reserved-tag guard the way
// production does (MemoryWithWorkspaceRepo). Tests that omit this option
// entirely (there is no "nil repo" variant of the option) exercise the other
// fail-closed branch: no workspace repo configured at all.
func newMemoryServiceWithWorkspaceRepo(repo *mockMemoryRepo, wsRepo *MockWorkspaceRepository) MemoryService {
	return NewMemoryService(repo, &mockMemoryEdgeRepo{}, nil, MemoryWithWorkspaceRepo(wsRepo))
}

func TestRemember_ReservedTag_RejectedOutsideBenchWorkspace(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: false}))

	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	mem := baseMemory(wsID)
	mem.Tags = []string{"lme-bench"}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Contains(t, apiErr.Validation["tags"], "lme-bench")
	assert.Contains(t, apiErr.Validation["tags"], "reserved")
	assert.Equal(t, 0, repo.upsertCalls, "a reserved-tag write must not reach the repo")
}

func TestRemember_ReservedTag_AllowedInBenchWorkspace(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: true}))

	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	mem := baseMemory(wsID)
	mem.Tags = []string{"lme-bench", "bench-abcd1234-q1"}

	result, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.NoError(t, err)
	assert.Equal(t, "created", result.Outcome)
	assert.Equal(t, 1, repo.upsertCalls)
}

// TestRemember_ReservedTag_FailsClosedWithoutWorkspaceRepo covers production
// wiring dropping the option entirely — e.g. a future cmd/ binary that
// constructs MemoryService without MemoryWithWorkspaceRepo. The absence of a
// way to confirm a workspace is privileged must reject the write, not admit
// it: this is the same "disarm by omission" class the DB-flag design (vs. an
// env var) exists to close at the workspace layer, applied to the service's
// own wiring.
func TestRemember_ReservedTag_FailsClosedWithoutWorkspaceRepo(t *testing.T) {
	repo := &mockMemoryRepo{}
	svc := newMemoryService(repo) // no MemoryWithWorkspaceRepo option at all

	mem := baseMemory(uuid.New())
	mem.Tags = []string{"lme-bench"}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Equal(t, 0, repo.upsertCalls)
}

// TestRemember_ReservedTag_FailsClosedOnUnknownWorkspace covers acceptance
// criterion 6: a workspace with no is_bench row (never migrated, or deleted)
// must reject, not be treated as "flag not found, skip the check".
func TestRemember_ReservedTag_FailsClosedOnUnknownWorkspace(t *testing.T) {
	wsRepo := NewMockWorkspaceRepository() // empty — GetByID finds nothing
	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	mem := baseMemory(uuid.New())
	mem.Tags = []string{"lme-bench"}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
}

// TestRemember_ReservedTag_FleetTagsUnaffected covers acceptance criterion 5:
// the real agent tags `memory-bench` / `bench-*` (genuine notes about the
// bench, not fixtures) are NOT in reservedMemoryTags and must pass through
// exactly as before, including outside the bench workspace.
func TestRemember_ReservedTag_FleetTagsUnaffected(t *testing.T) {
	wsID := uuid.New() // NOT flagged is_bench
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: false}))

	for _, tag := range []string{"memory-bench", "bench-recap-2026-09-06"} {
		t.Run(tag, func(t *testing.T) {
			repo := &mockMemoryRepo{}
			svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

			mem := baseMemory(wsID)
			mem.Key = "test-key-" + tag
			mem.Tags = []string{tag}

			result, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

			require.NoError(t, err)
			assert.Equal(t, "created", result.Outcome)
			assert.Equal(t, 1, repo.upsertCalls)
		})
	}
}

// ---------------------------------------------------------------------------
// TestReservedTag_OtherWritePaths. enforceReservedTags was
// wired to Remember only; ExtractFromEvent and ImportMemories are
// the other two internal callers of memRepo.Upsert and were bypassing it
// entirely. Same red/green shape as the Remember tests above, on the other
// two paths.
// ---------------------------------------------------------------------------

func TestExtractFromEvent_ReservedTag_DroppedOutsideBenchWorkspace(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: false}))

	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	event := &domain.EventBusMessage{ID: uuid.New(), WorkspaceID: wsID, ProjectID: uuid.New()}
	hint := &domain.MemoryHint{Persist: true, Key: "smuggled-note", Scope: domain.ScopeProject, Tags: []string{"lme-bench"}}

	err := svc.ExtractFromEvent(context.Background(), event, hint)

	require.NoError(t, err, "a reserved-tag hint must be dropped, not fail the event")
	assert.Equal(t, 0, repo.upsertCalls, "a reserved-tag write must not reach the repo")
}

func TestExtractFromEvent_ReservedTag_AllowedInBenchWorkspace(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: true}))

	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	event := &domain.EventBusMessage{ID: uuid.New(), WorkspaceID: wsID, ProjectID: uuid.New()}
	hint := &domain.MemoryHint{Persist: true, Key: "bench-fixture", Scope: domain.ScopeProject, Tags: []string{"lme-bench"}}

	err := svc.ExtractFromEvent(context.Background(), event, hint)

	require.NoError(t, err)
	assert.Equal(t, 1, repo.upsertCalls, "a bench-workspace write must still reach the repo")
}

func TestImportMemories_ReservedTag_SkippedOutsideBenchWorkspace(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: false}))

	var writtenKeys []string
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			writtenKeys = append(writtenKeys, mem.Key)
			return nil
		},
	}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	blob := []byte(`memories:
  - key: clean-note
    content: "regular workspace note"
    scope: workspace
  - key: smuggled-fixture
    content: "bench fixture smuggled into a non-bench workspace"
    scope: workspace
    tags: ["lme-bench"]
`)

	count, err := svc.ImportMemories(context.Background(), wsID, blob)

	require.NoError(t, err, "one bad item must not fail the whole import")
	assert.Equal(t, 1, count)
	assert.Equal(t, []string{"clean-note"}, writtenKeys, "the reserved-tag item must not be imported outside the bench workspace")
}

func TestImportMemories_ReservedTag_AllowedInBenchWorkspace(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: true}))

	var writtenKeys []string
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			writtenKeys = append(writtenKeys, mem.Key)
			return nil
		},
	}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	blob := []byte(`memories:
  - key: bench-fixture
    content: "restored bench fixture"
    scope: workspace
    tags: ["lme-bench"]
`)

	count, err := svc.ImportMemories(context.Background(), wsID, blob)

	require.NoError(t, err)
	assert.Equal(t, 1, count, "an lme-bench-tagged item must still import into the actual bench workspace")
	assert.Equal(t, []string{"bench-fixture"}, writtenKeys)
}

// TestEnforceReservedTags_CaseInsensitiveMatch covers the second half of
// The map lookup used to be an exact match, so `LME-Bench` passed
// straight through outside the bench workspace. The comparison is now
// case-insensitive on the lookup key only.
func TestEnforceReservedTags_CaseInsensitiveMatch(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: false}))

	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	for i, tag := range []string{"LME-Bench", "Lme-Bench", "LME-BENCH"} {
		t.Run(tag, func(t *testing.T) {
			mem := baseMemory(wsID)
			mem.Key = fmt.Sprintf("test-key-%d", i) // tag itself may contain uppercase, invalid in a key
			mem.Tags = []string{tag}

			_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

			require.Error(t, err, "a differently-cased reserved tag must be caught too")
			var apiErr *apierror.Error
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Validation["tags"], tag, "the error should name the tag as the caller wrote it")
		})
	}
}

// TestEnforceReservedTags_FleetTagsCaseUnaffected pins the other direction of
// the case-insensitive change: ordinary fleet tags must not start matching
// reservedMemoryTags just because casing is no longer compared exactly —
// only the one literal entry ("lme-bench", case-insensitively) is reserved.
func TestEnforceReservedTags_FleetTagsCaseUnaffected(t *testing.T) {
	wsID := uuid.New()
	wsRepo := NewMockWorkspaceRepository()
	require.NoError(t, wsRepo.Create(context.Background(), &domain.Workspace{ID: wsID, IsBench: false}))

	repo := &mockMemoryRepo{}
	svc := newMemoryServiceWithWorkspaceRepo(repo, wsRepo)

	for i, tag := range []string{"Memory-Bench", "BENCH-recap", "kind:Decision"} {
		t.Run(tag, func(t *testing.T) {
			mem := baseMemory(wsID)
			mem.Key = fmt.Sprintf("test-key-%d", i) // tag itself may contain uppercase/colon, invalid in a key
			mem.Tags = []string{tag}

			result, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

			require.NoError(t, err)
			assert.Equal(t, "created", result.Outcome)
		})
	}
}

// ---------------------------------------------------------------------------
// TestRecall_BasicSearch
// ---------------------------------------------------------------------------

func TestRecall_BasicSearch(t *testing.T) {
	wsID := uuid.New()
	results := []domain.ScoredMemory{
		{Memory: domain.Memory{ID: uuid.New(), Key: "decision-one", Content: "we decided X", ImportanceScore: 0.8}, Score: 0.9},
		{Memory: domain.Memory{ID: uuid.New(), Key: "decision-two", Content: "we decided Y", ImportanceScore: 0.8}, Score: 0.7},
	}

	boostCalled := false
	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			return results, nil
		},
		boostRelevanceFn: func(_ context.Context, ids []uuid.UUID) error {
			boostCalled = true
			assert.Len(t, ids, 2)
			return nil
		},
	}

	svc := newMemoryService(repo)
	opts := domain.RecallOpts{
		Query:       "decision",
		WorkspaceID: wsID,
		Limit:       10,
	}

	scored, _, err := svc.Recall(context.Background(), opts)

	require.NoError(t, err)
	assert.Len(t, scored, 2)
	assert.True(t, boostCalled, "BoostRelevance should be called after a successful search")
}

// ---------------------------------------------------------------------------
// TestRecall_TouchAccessed_OnlyFinalTrimmedSet
//
// Regression test: TouchAccessed (the last_accessed_at
// signal runReviewTriage's 60-day stale branch keys off) used to run INSIDE
// FullTextSearchRanked, over that arm's own oversized pre-fusion candidate
// pool (poolSize = limit*candidateMultiplier). That counted "was a candidate"
// as "accessed" even for rows the caller's requested Limit later trimmed away
// — which is why the stale branch never fired in production. TouchAccessed
// must now be called by RecallWithStats itself, on the SAME ids as
// BoostRelevance: the final merged/filtered/trimmed set, never the raw arm
// output.
// ---------------------------------------------------------------------------

func TestRecall_TouchAccessed_OnlyFinalTrimmedSet(t *testing.T) {
	wsID := uuid.New()

	// The arm returns MORE rows than the caller's requested limit — mirrors
	// production, where each arm fetches limit*candidateMultiplier candidates.
	candidatePool := []domain.ScoredMemory{
		{Memory: domain.Memory{ID: uuid.New(), Key: "k1", Content: "c1", ImportanceScore: 0.8}, Score: 0.9},
		{Memory: domain.Memory{ID: uuid.New(), Key: "k2", Content: "c2", ImportanceScore: 0.8}, Score: 0.8},
		{Memory: domain.Memory{ID: uuid.New(), Key: "k3", Content: "c3", ImportanceScore: 0.8}, Score: 0.7},
		{Memory: domain.Memory{ID: uuid.New(), Key: "k4", Content: "c4", ImportanceScore: 0.8}, Score: 0.6},
	}
	const requestedLimit = 2

	var touchedIDs []uuid.UUID
	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			return candidatePool, nil
		},
		touchAccessedFn: func(_ context.Context, ids []uuid.UUID) error {
			touchedIDs = ids
			return nil
		},
	}

	svc := newMemoryService(repo)
	scored, _, err := svc.Recall(context.Background(), domain.RecallOpts{
		Query:       "c",
		WorkspaceID: wsID,
		Limit:       requestedLimit,
	})

	require.NoError(t, err)
	require.Len(t, scored, requestedLimit, "Recall must honor the requested limit")
	require.Len(t, touchedIDs, requestedLimit,
		"TouchAccessed must be called with exactly the rows returned to the caller, not the arm's larger candidate pool")

	returnedIDs := make(map[uuid.UUID]bool, len(scored))
	for _, m := range scored {
		returnedIDs[m.ID] = true
	}
	for _, id := range touchedIDs {
		assert.True(t, returnedIDs[id], "TouchAccessed touched an id (%s) that was not in the response", id)
	}
}

// ---------------------------------------------------------------------------
// TestRecall_RecencyWeightPassthrough — the recency_weight param is clamped to [0,1]
// before use. Recall must not return an error for any RecencyWeight value.
// ---------------------------------------------------------------------------

func TestRecall_RecencyWeightPassthrough(t *testing.T) {
	cases := []struct {
		name  string
		input float64
	}{
		{"default zero", 0},
		{"mid", 0.5},
		{"one", 1},
		{"above one clamps", 1.7},
		{"negative clamps", -0.3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &mockMemoryRepo{}
			svc := newMemoryService(repo)
			_, _, err := svc.Recall(context.Background(), domain.RecallOpts{
				Query:         "q",
				WorkspaceID:   uuid.New(),
				Limit:         10,
				RecencyWeight: tc.input,
			})
			require.NoError(t, err, "any RecencyWeight value must not cause an error")
		})
	}
}

// ---------------------------------------------------------------------------
// TestRecall_EmptyQuery
// ---------------------------------------------------------------------------

func TestRecall_EmptyQuery(t *testing.T) {
	repo := &mockMemoryRepo{}
	svc := newMemoryService(repo)

	opts := domain.RecallOpts{
		Query:       "",
		WorkspaceID: uuid.New(),
	}

	_, _, err := svc.Recall(context.Background(), opts)

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
}

// ---------------------------------------------------------------------------
// TestGetProjectKnowledge
// ---------------------------------------------------------------------------

func TestGetProjectKnowledge(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	stored := []domain.Memory{
		{ID: uuid.New(), WorkspaceID: wsID, Key: "arch-decision", Content: "use postgres"},
		{ID: uuid.New(), WorkspaceID: wsID, Key: "team-rule", Content: "code review required"},
	}

	repo := &mockMemoryRepo{
		listByWorkspaceProjectFn: func(_ context.Context, gotWsID uuid.UUID, gotProjID *uuid.UUID, _ domain.MemoryListFilter) ([]domain.Memory, int64, error) {
			assert.Equal(t, wsID, gotWsID)
			require.NotNil(t, gotProjID)
			assert.Equal(t, projID, *gotProjID)
			return stored, int64(len(stored)), nil
		},
	}

	svc := newMemoryService(repo)

	memories, _, err := svc.GetProjectKnowledge(context.Background(), wsID, &projID, domain.MemoryListFilter{})

	require.NoError(t, err)
	assert.Len(t, memories, 2)
}

// ---------------------------------------------------------------------------
// TestGetProjectKnowledge_WorkspacePagination — filter is forwarded to repo
// ---------------------------------------------------------------------------

func TestGetProjectKnowledge_WorkspacePagination(t *testing.T) {
	wsID := uuid.New()
	ws := make([]domain.Memory, 150)
	for i := range ws {
		ws[i] = domain.Memory{ID: uuid.New(), WorkspaceID: wsID, Key: fmt.Sprintf("key-%d", i), Scope: domain.ScopeWorkspace}
	}

	var capturedFilter domain.MemoryListFilter
	repo := &mockMemoryRepo{
		listByWorkspaceProjectFn: func(_ context.Context, _ uuid.UUID, projID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error) {
			if projID == nil {
				capturedFilter = filter
				// Simulate pagination: return first filter.Limit entries.
				end := filter.Limit
				if end > len(ws) {
					end = len(ws)
				}
				return ws[:end], int64(len(ws)), nil
			}
			return nil, 0, nil
		},
	}

	svc := newMemoryService(repo)

	f := domain.MemoryListFilter{Limit: 50, Offset: 0}
	memories, total, err := svc.GetProjectKnowledge(context.Background(), wsID, nil, f)

	require.NoError(t, err)
	assert.Equal(t, 50, len(memories))
	assert.Equal(t, int64(150), total)
	assert.Equal(t, 50, capturedFilter.Limit)
}

// ---------------------------------------------------------------------------
// TestDefaultExpiresAt_KindSessionCheckpointTag — TTL fix: "kind:session-checkpoint"
// ---------------------------------------------------------------------------

func TestDefaultExpiresAt_KindSessionCheckpointTag(t *testing.T) {
	// "kind:session-checkpoint" should trigger the 7d TTL just like "session-checkpoint".
	wsID := uuid.New()
	var capturedMem *domain.Memory
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, m *domain.Memory) error {
			capturedMem = m
			return nil
		},
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil // new entry
		},
	}

	svc := newMemoryService(repo)
	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "test-checkpoint",
		Content:     "session data",
		Scope:       domain.ScopeWorkspace,
		Tags:        []string{"kind:session-checkpoint", "owner:liam"},
	}
	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	require.NotNil(t, capturedMem)
	require.NotNil(t, capturedMem.ExpiresAt, "kind:session-checkpoint must get expires_at TTL")
	// TTL should be approximately 7 days.
	delta := time.Until(*capturedMem.ExpiresAt)
	assert.True(t, delta > 6*24*time.Hour && delta <= 7*24*time.Hour+time.Minute,
		"expected ~7d TTL, got %v", delta)
}

// ---------------------------------------------------------------------------
// TestGetProjectKnowledge_ProjectMemoriesNotLimited — project tier always unlimited
// ---------------------------------------------------------------------------

func TestGetProjectKnowledge_ProjectMemoriesNotLimited(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	stored := make([]domain.Memory, 200)
	for i := range stored {
		stored[i] = domain.Memory{ID: uuid.New(), WorkspaceID: wsID, Scope: domain.ScopeProject}
	}

	repo := &mockMemoryRepo{
		listByWorkspaceProjectFn: func(_ context.Context, _ uuid.UUID, pID *uuid.UUID, filter domain.MemoryListFilter) ([]domain.Memory, int64, error) {
			if pID != nil {
				// Project tier: filter.Limit should be 0 (no limit).
				assert.Equal(t, 0, filter.Limit, "project tier must not be limited")
				return stored, int64(len(stored)), nil
			}
			return nil, 0, nil
		},
	}

	svc := newMemoryService(repo)
	memories, total, err := svc.GetProjectKnowledge(context.Background(), wsID, &projID, domain.MemoryListFilter{})
	require.NoError(t, err)
	assert.Equal(t, 200, len(memories))
	assert.Equal(t, int64(200), total)
}

// ---------------------------------------------------------------------------
// TestForget_OwnAgentScope
// ---------------------------------------------------------------------------

func TestForget_OwnAgentScope(t *testing.T) {
	agentID := uuid.New()
	memID := uuid.New()

	mem := &domain.Memory{
		ID:      memID,
		Scope:   domain.ScopeAgent,
		AgentID: &agentID,
	}

	deleteCalled := false
	repo := &mockMemoryRepo{
		getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Memory, error) {
			assert.Equal(t, memID, id)
			return mem, nil
		},
		deleteFn: func(_ context.Context, id uuid.UUID) error {
			deleteCalled = true
			assert.Equal(t, memID, id)
			return nil
		},
	}

	svc := newMemoryService(repo)

	err := svc.Forget(context.Background(), memID, &agentID, false, "")

	require.NoError(t, err)
	assert.True(t, deleteCalled)
}

// ---------------------------------------------------------------------------
// TestForget_OtherAgentScope
// ---------------------------------------------------------------------------

func TestForget_OtherAgentScope(t *testing.T) {
	ownerAgentID := uuid.New()
	otherAgentID := uuid.New()
	memID := uuid.New()

	mem := &domain.Memory{
		ID:      memID,
		Scope:   domain.ScopeAgent,
		AgentID: &ownerAgentID,
	}

	repo := &mockMemoryRepo{
		getByIDFn: func(_ context.Context, _ uuid.UUID) (*domain.Memory, error) {
			return mem, nil
		},
	}

	svc := newMemoryService(repo)

	// A different agent attempts to delete the memory.
	err := svc.Forget(context.Background(), memID, &otherAgentID, false, "")

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.Code)
}

// ---------------------------------------------------------------------------
// TestForget_AdminCanDeleteAny
// ---------------------------------------------------------------------------

func TestForget_AdminCanDeleteAny(t *testing.T) {
	ownerAgentID := uuid.New()
	memID := uuid.New()

	mem := &domain.Memory{
		ID:      memID,
		Scope:   domain.ScopeAgent,
		AgentID: &ownerAgentID,
	}

	deleteCalled := false
	repo := &mockMemoryRepo{
		getByIDFn: func(_ context.Context, _ uuid.UUID) (*domain.Memory, error) {
			return mem, nil
		},
		deleteFn: func(_ context.Context, id uuid.UUID) error {
			deleteCalled = true
			assert.Equal(t, memID, id)
			return nil
		},
	}

	svc := newMemoryService(repo)

	// Admin (isAdmin=true, actorAgentID unrelated) can delete any memory.
	someOtherID := uuid.New()
	err := svc.Forget(context.Background(), memID, &someOtherID, true, "")

	require.NoError(t, err)
	assert.True(t, deleteCalled)
}

// ---------------------------------------------------------------------------
// TestExtractFromEvent_ExplicitHint
// ---------------------------------------------------------------------------

func TestExtractFromEvent_ExplicitHint(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	agentID := uuid.New()
	eventID := uuid.New()

	event := &domain.EventBusMessage{
		ID:          eventID,
		WorkspaceID: wsID,
		ProjectID:   projID,
		AgentID:     &agentID,
		EventType:   domain.EventTypeSummary,
		Subject:     "agent completed the task",
	}

	hint := &domain.MemoryHint{
		Persist: true,
		Key:     "task-completion-note",
		Scope:   domain.ScopeProject,
		Tags:    []string{"important"},
	}

	upsertCalled := false
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			upsertCalled = true
			assert.Equal(t, "task-completion-note", mem.Key)
			assert.Equal(t, domain.ScopeProject, mem.Scope)
			assert.Equal(t, wsID, mem.WorkspaceID)
			assert.Equal(t, domain.SourceAgent, mem.SourceType)
			assert.Equal(t, &eventID, mem.SourceEventID)
			return nil
		},
	}

	svc := newMemoryService(repo)

	err := svc.ExtractFromEvent(context.Background(), event, hint)

	require.NoError(t, err)
	assert.True(t, upsertCalled)
}

// ---------------------------------------------------------------------------
// TestExtractFromEvent_AutoExtractDecision
// ---------------------------------------------------------------------------

func TestExtractFromEvent_AutoExtractDecision(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()
	eventID := uuid.New()

	payload, _ := json.Marshal(map[string]interface{}{
		"context_type": "decision",
		"details":      "use postgres for storage",
	})

	event := &domain.EventBusMessage{
		ID:          eventID,
		WorkspaceID: wsID,
		ProjectID:   projID,
		EventType:   domain.EventTypeContextUpdate,
		Subject:     "storage decision made",
		Payload:     payload,
	}

	upsertCalled := false
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			upsertCalled = true
			assert.Equal(t, "storage-decision-made", mem.Key)
			assert.Equal(t, domain.ScopeProject, mem.Scope)
			assert.Equal(t, domain.SourceSystem, mem.SourceType)
			assert.Equal(t, wsID, mem.WorkspaceID)
			assert.Equal(t, &eventID, mem.SourceEventID)
			return nil
		},
	}

	svc := newMemoryService(repo)

	err := svc.ExtractFromEvent(context.Background(), event, nil)

	require.NoError(t, err)
	assert.True(t, upsertCalled)
}

// ---------------------------------------------------------------------------
// TestExtractFromEvent_NoAutoExtractSummary
// ---------------------------------------------------------------------------

func TestExtractFromEvent_NoAutoExtractSummary(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()

	payload, _ := json.Marshal(map[string]interface{}{
		"context_type": "summary",
	})

	event := &domain.EventBusMessage{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		ProjectID:   projID,
		EventType:   domain.EventTypeContextUpdate,
		Subject:     "daily standup summary",
		Payload:     payload,
	}

	upsertCalled := false
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, _ *domain.Memory) error {
			upsertCalled = true
			return nil
		},
	}

	svc := newMemoryService(repo)

	// summary context_type is NOT in the auto-extract whitelist.
	err := svc.ExtractFromEvent(context.Background(), event, nil)

	require.NoError(t, err)
	assert.False(t, upsertCalled, "summary events without hint should not create a memory")
}

// ---------------------------------------------------------------------------
// applyExtendedFilters — source_type
// ---------------------------------------------------------------------------

func scored(srcType domain.MemorySourceType) domain.ScoredMemory {
	return domain.ScoredMemory{
		Memory: domain.Memory{ID: uuid.New(), SourceType: srcType},
	}
}

// freshItems returns a new backing array each call. applyExtendedFilters reuses
// the input slice's backing array (items[:0]), so tests must not share one.
func freshItems() []domain.ScoredMemory {
	return []domain.ScoredMemory{
		scored(domain.SourceAgent),
		scored(domain.SourceHuman),
		scored(domain.SourceSystem),
		scored(domain.SourceAgent),
	}
}

func TestApplyExtendedFilters_SourceType(t *testing.T) {
	t.Run("filters to a single source type", func(t *testing.T) {
		out := applyExtendedFilters(freshItems(), domain.RecallOpts{SourceType: domain.SourceAgent})
		require.Len(t, out, 2)
		for _, m := range out {
			assert.Equal(t, domain.SourceAgent, m.SourceType)
		}
	})

	t.Run("human filter keeps only human-sourced", func(t *testing.T) {
		out := applyExtendedFilters(freshItems(), domain.RecallOpts{SourceType: domain.SourceHuman})
		require.Len(t, out, 1)
		assert.Equal(t, domain.SourceHuman, out[0].SourceType)
	})

	t.Run("empty source type leaves all items", func(t *testing.T) {
		items := freshItems()
		out := applyExtendedFilters(items, domain.RecallOpts{})
		assert.Len(t, out, len(items))
	})
}

func TestMemorySourceType_IsValid(t *testing.T) {
	assert.True(t, domain.SourceAgent.IsValid())
	assert.True(t, domain.SourceHuman.IsValid())
	assert.True(t, domain.SourceSystem.IsValid())
	assert.False(t, domain.MemorySourceType("").IsValid())
	assert.False(t, domain.MemorySourceType("bogus").IsValid())
}

// ---------------------------------------------------------------------------
// TestComputeImportanceScore — scoring rule engine
// ---------------------------------------------------------------------------

func TestComputeImportanceScore_BaseByKind(t *testing.T) {
	cases := []struct {
		tag  string
		want float32
	}{
		{"kind:pinned", 1.00},
		{"kind:incident", 0.85},
		{"kind:decision", 0.80},
		{"kind:preference", 0.80},
		{"kind:learning", 0.70},
		{"kind:fact", 0.60},
		{"kind:session-checkpoint", 0.30},
		// Not a recognised kind: it falls through to the 0.50 default. Pinned
		// because <ops-repo>/CLAUDE-memory.md documented it at 0.80 for months and
		// nothing contradicted the claim.
		{"kind:canonical-decision", 0.50},
	}
	for _, tc := range cases {
		got := computeImportanceScore([]string{tc.tag}, "some content")
		assert.InDelta(t, tc.want, got, 0.001, "tag=%s", tc.tag)
	}
}

func TestComputeImportanceScore_DefaultNoKindTag(t *testing.T) {
	got := computeImportanceScore([]string{"team:backend"}, "plain content")
	assert.InDelta(t, 0.5, got, 0.001)
}

func TestComputeImportanceScore_EntityKeywordBoost(t *testing.T) {
	// "architecture" in content → +0.1 boost on top of 0.5 default
	got := computeImportanceScore([]string{}, "this affects the architecture of the system")
	assert.InDelta(t, 0.6, got, 0.001)
}

func TestComputeImportanceScore_RelevanceTagOverride(t *testing.T) {
	// relevance:0.9 tag → +0.1 boost
	got := computeImportanceScore([]string{"relevance:0.9"}, "some content")
	assert.InDelta(t, 0.6, got, 0.001)
}

func TestComputeImportanceScore_RelevanceTagBelowThreshold(t *testing.T) {
	// relevance:0.7 → not >= 0.8, no boost
	got := computeImportanceScore([]string{"relevance:0.7"}, "some content")
	assert.InDelta(t, 0.5, got, 0.001)
}

func TestComputeImportanceScore_CappedAt1(t *testing.T) {
	// incident (0.85) + entity keyword (money) + relevance:0.9 = 1.05 → capped to 1.0
	got := computeImportanceScore([]string{"kind:incident", "relevance:0.9"}, "involves a money transfer and security risk")
	assert.InDelta(t, 1.0, got, 0.001)
}

func TestComputeImportanceScore_HighestKindWins(t *testing.T) {
	// incident (0.85) takes precedence over decision (0.80)
	s1 := computeImportanceScore([]string{"kind:decision", "kind:incident"}, "content")
	assert.InDelta(t, 0.85, s1, 0.001)
}

func TestComputeImportanceScore_SessionCheckpointNotUpgraded(t *testing.T) {
	// session-checkpoint is a downgrade that always overrides positive kind: tags.
	// The result must be 0.30 regardless of tag ordering.
	tags1 := []string{"kind:session-checkpoint", "kind:decision"}
	tags2 := []string{"kind:decision", "kind:session-checkpoint"}
	s1 := computeImportanceScore(tags1, "content")
	s2 := computeImportanceScore(tags2, "content")
	assert.Equal(t, s1, s2, "score must be order-independent")
	assert.InDelta(t, float32(0.30), s1, 0.001, "session-checkpoint overrides decision")
}

// ---------------------------------------------------------------------------
// TestTagOverlapRatio
// ---------------------------------------------------------------------------

func TestTagOverlapRatio(t *testing.T) {
	t.Run("full overlap", func(t *testing.T) {
		assert.InDelta(t, 1.0, tagOverlapRatio([]string{"a", "b"}, []string{"a", "b"}), 0.001)
	})
	t.Run("no overlap", func(t *testing.T) {
		assert.InDelta(t, 0.0, tagOverlapRatio([]string{"a", "b"}, []string{"c", "d"}), 0.001)
	})
	t.Run("80pct overlap", func(t *testing.T) {
		// 4 of 5 new tags match existing
		exist := []string{"kind:decision", "team:mesh", "project:evc", "sprint:12"}
		incoming := []string{"kind:decision", "team:mesh", "project:evc", "sprint:12", "new-tag"}
		assert.InDelta(t, 0.8, tagOverlapRatio(exist, incoming), 0.001)
	})
	t.Run("empty new tags returns 0", func(t *testing.T) {
		assert.InDelta(t, 0.0, tagOverlapRatio([]string{"a"}, nil), 0.001)
	})
}

// ---------------------------------------------------------------------------
// TestIsGenericTag / TestFilterSemanticTags
// ---------------------------------------------------------------------------

func TestIsGenericTag(t *testing.T) {
	generic := []string{
		"kind:incident", "kind:decision", "owner:bill", "project:app-one",
		"phase:execute", "fleet", "infra", "bug", "feature", "wip", "p0", "p2",
	}
	for _, tag := range generic {
		assert.True(t, isGenericTag(tag), "expected %q to be generic", tag)
	}
	semantic := []string{
		"auth-migration", "postgres-upgrade", "relay-upload", "sparse-index",
		"billing", "memory-kg", "cost-limit",
	}
	for _, tag := range semantic {
		assert.False(t, isGenericTag(tag), "expected %q to be semantic", tag)
	}
}

func TestFilterSemanticTags(t *testing.T) {
	in := []string{"kind:incident", "owner:liam", "project:app-main", "auth-migration", "postgres-upgrade"}
	got := filterSemanticTags(in)
	assert.Equal(t, []string{"auth-migration", "postgres-upgrade"}, got)

	assert.Empty(t, filterSemanticTags([]string{"kind:fact", "owner:robin", "phase:execute"}))
	assert.Empty(t, filterSemanticTags(nil))
}

// ---------------------------------------------------------------------------
// TestRemember_SetsImportanceScore — scoring wired into Remember
// ---------------------------------------------------------------------------

func TestRemember_SetsImportanceScore(t *testing.T) {
	wsID := uuid.New()
	var upserted *domain.Memory
	repo := &mockMemoryRepo{
		upsertFn: func(_ context.Context, m *domain.Memory) error {
			upserted = m
			return nil
		},
	}
	svc := newMemoryService(repo)

	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "my-decision",
		Content:     "we chose postgres",
		Scope:       domain.ScopeProject,
		Tags:        []string{"kind:decision"},
	}
	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	assert.InDelta(t, 0.8, upserted.ImportanceScore, 0.001, "kind:decision should score 0.8")
}

func TestRemember_ReinforcementBoost(t *testing.T) {
	wsID := uuid.New()
	existingID := uuid.New()
	existing := &domain.Memory{
		ID:              existingID,
		WorkspaceID:     wsID,
		Key:             "arch-decision",
		Content:         "original content",
		Scope:           domain.ScopeProject,
		Tags:            []string{"kind:decision", "team:backend"},
		ImportanceScore: 0.8,
	}

	var upserted *domain.Memory
	repo := &mockMemoryRepo{
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return existing, nil
		},
		upsertFn: func(_ context.Context, m *domain.Memory) error {
			upserted = m
			return nil
		},
	}
	svc := newMemoryService(repo)

	// Same tags → full overlap → reinforcement +0.1 (capped at 1.0)
	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "arch-decision",
		Content:     "updated content",
		Scope:       domain.ScopeProject,
		Tags:        []string{"kind:decision", "team:backend"},
	}
	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
	require.NoError(t, err)
	// base 0.8 (decision) + 0.1 reinforcement = 0.9
	assert.InDelta(t, 0.9, upserted.ImportanceScore, 0.001)
}

// ---------------------------------------------------------------------------
// TestApplyExtendedFilters_MinImportance
// ---------------------------------------------------------------------------

func TestApplyExtendedFilters_MinImportance(t *testing.T) {
	minVal := float32(0.5)
	items := []domain.ScoredMemory{
		{Memory: domain.Memory{ImportanceScore: 0.3}},
		{Memory: domain.Memory{ImportanceScore: 0.6}},
		{Memory: domain.Memory{ImportanceScore: 0.9}},
	}
	out := applyExtendedFilters(items, domain.RecallOpts{MinImportance: &minVal})
	require.Len(t, out, 2)
	for _, m := range out {
		assert.GreaterOrEqual(t, m.ImportanceScore, minVal)
	}
}

func TestApplyExtendedFilters_MinImportanceZeroPassesAll(t *testing.T) {
	zero := float32(0.0)
	items := []domain.ScoredMemory{
		{Memory: domain.Memory{ImportanceScore: 0.0}},
		{Memory: domain.Memory{ImportanceScore: 0.3}},
		{Memory: domain.Memory{ImportanceScore: 0.9}},
	}
	out := applyExtendedFilters(items, domain.RecallOpts{MinImportance: &zero})
	assert.Len(t, out, 3, "min_importance=0 should pass everything including low-score entries")
}

// ---------------------------------------------------------------------------
// TestRemember_Hook1_RelatesTo
// ---------------------------------------------------------------------------

func TestRemember_Hook1_RelatesTo(t *testing.T) {
	wsID := uuid.New()
	// existing memory with 3 matching tags → overlap = 3/3 = 100% ≥ 60%
	existingID := uuid.New()
	existing := domain.Memory{
		ID:          existingID,
		WorkspaceID: wsID,
		Key:         "existing-mem",
		Scope:       domain.ScopeProject,
		Tags:        []string{"arch", "decision", "postgres"},
	}

	var capturedEdge *domain.MemoryEdge
	edgeRepo := &mockMemoryEdgeRepo{
		upsertEdgeFn: func(e *domain.MemoryEdge) error {
			capturedEdge = e
			return nil
		},
	}

	repo := &mockMemoryRepo{
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil // new memory
		},
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			mem.ID = uuid.New()
			return nil
		},
		findByScopeFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]domain.Memory, error) {
			return []domain.Memory{existing}, nil
		},
	}

	svc := newMemoryServiceWithEdges(repo, edgeRepo)
	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "new-mem",
		Content:     "uses postgres for architecture decisions",
		Scope:       domain.ScopeProject,
		Tags:        []string{"arch", "decision", "postgres"},
	}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.NoError(t, err)
	require.NotNil(t, capturedEdge, "relates_to edge should be created on ≥60%% tag overlap")
	assert.Equal(t, domain.EdgeRelatesTo, capturedEdge.RelationshipType)
	assert.Equal(t, float32(0.5), capturedEdge.Weight)
	assert.Equal(t, existingID, capturedEdge.MemoryToID)
}

// ---------------------------------------------------------------------------
// TestRemember_Hook1_NoEdgeBelowThreshold
// ---------------------------------------------------------------------------

func TestRemember_Hook1_NoEdgeBelowThreshold(t *testing.T) {
	wsID := uuid.New()
	// only 1 of 5 tags match → 20% < 60%
	existing := domain.Memory{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Key:         "unrelated-mem",
		Scope:       domain.ScopeProject,
		Tags:        []string{"unrelated", "other", "stuff", "here", "nope"},
	}

	edgeCalled := false
	edgeRepo := &mockMemoryEdgeRepo{
		upsertEdgeFn: func(_ *domain.MemoryEdge) error {
			edgeCalled = true
			return nil
		},
	}

	repo := &mockMemoryRepo{
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil
		},
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			mem.ID = uuid.New()
			return nil
		},
		findByScopeFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]domain.Memory, error) {
			return []domain.Memory{existing}, nil
		},
	}

	svc := newMemoryServiceWithEdges(repo, edgeRepo)
	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "different-mem",
		Content:     "content about something else entirely",
		Scope:       domain.ScopeProject,
		Tags:        []string{"arch"},
	}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.NoError(t, err)
	assert.False(t, edgeCalled, "no edge should be created when tag overlap is below 60%%")
}

// ---------------------------------------------------------------------------
// TestRemember_Hook3_DerivedFrom
// ---------------------------------------------------------------------------

func TestRemember_Hook3_DerivedFrom(t *testing.T) {
	wsID := uuid.New()
	referencedID := uuid.New()
	// Build a short_id prefix from the referenced ID (first 8 hex chars of UUID string)
	shortIDPrefix := referencedID.String()[:8]

	referenced := &domain.Memory{
		ID:          referencedID,
		WorkspaceID: wsID,
		Key:         "original-incident",
	}

	var capturedEdge *domain.MemoryEdge
	edgeRepo := &mockMemoryEdgeRepo{
		upsertEdgeFn: func(e *domain.MemoryEdge) error {
			capturedEdge = e
			return nil
		},
	}

	repo := &mockMemoryRepo{
		getByKeyFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemoryScope) (*domain.Memory, error) {
			return nil, nil
		},
		upsertFn: func(_ context.Context, mem *domain.Memory) error {
			mem.ID = uuid.New()
			return nil
		},
		findByScopeFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]domain.Memory, error) {
			return nil, nil
		},
		findByShortIDFn: func() (*domain.Memory, error) {
			return referenced, nil
		},
	}

	svc := newMemoryServiceWithEdges(repo, edgeRepo)
	mem := &domain.Memory{
		WorkspaceID: wsID,
		Key:         "followup-incident",
		Content:     "this incident is related to " + shortIDPrefix + " root cause",
		Scope:       domain.ScopeProject,
		Tags:        []string{"kind:incident"},
	}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.NoError(t, err)
	require.NotNil(t, capturedEdge, "derived_from edge should be created for incident referencing another memory")
	assert.Equal(t, domain.EdgeDerivedFrom, capturedEdge.RelationshipType)
	assert.Equal(t, referencedID, capturedEdge.MemoryToID)
}

// ---------------------------------------------------------------------------
// TestSupersede_CreatesEdgeAndArchives
// ---------------------------------------------------------------------------

func TestSupersede_CreatesEdgeAndArchives(t *testing.T) {
	wsID := uuid.New()
	oldID := uuid.New()
	newID := uuid.New()

	oldMem := &domain.Memory{ID: oldID, WorkspaceID: wsID, Key: "old-decision"}
	newMem := &domain.Memory{ID: newID, WorkspaceID: wsID, Key: "new-decision"}

	getCallCount := 0
	archivedCalled := false
	var capturedEdge *domain.MemoryEdge

	edgeRepo := &mockMemoryEdgeRepo{
		upsertEdgeFn: func(e *domain.MemoryEdge) error {
			capturedEdge = e
			return nil
		},
	}

	repo := &mockMemoryRepo{
		getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Memory, error) {
			getCallCount++
			if id == oldID {
				return oldMem, nil
			}
			return newMem, nil
		},
		setArchivedFn: func() error {
			archivedCalled = true
			return nil
		},
	}

	svc := newMemoryServiceWithEdges(repo, edgeRepo)

	err := svc.Supersede(context.Background(), oldID, newID)

	require.NoError(t, err)
	assert.Equal(t, 2, getCallCount, "should fetch both old and new memories")
	require.NotNil(t, capturedEdge, "supersedes edge must be created")
	assert.Equal(t, domain.EdgeSupersedes, capturedEdge.RelationshipType)
	assert.Equal(t, newID, capturedEdge.MemoryFromID)
	assert.Equal(t, oldID, capturedEdge.MemoryToID)
	assert.True(t, archivedCalled, "old memory must be archived")
}

// ---------------------------------------------------------------------------
// TestSupersede_NotFoundOld
// ---------------------------------------------------------------------------

func TestSupersede_NotFoundOld(t *testing.T) {
	repo := &mockMemoryRepo{
		getByIDFn: func(_ context.Context, _ uuid.UUID) (*domain.Memory, error) {
			return nil, nil // not found
		},
	}

	svc := newMemoryServiceWithEdges(repo, &mockMemoryEdgeRepo{})

	err := svc.Supersede(context.Background(), uuid.New(), uuid.New())

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.Code)
}

// ---------------------------------------------------------------------------
// mockProjectRepo — minimal stub satisfying repository.ProjectRepository
// ---------------------------------------------------------------------------

type mockProjectRepo struct {
	getBySlugFn func(ctx context.Context, wsID uuid.UUID, slug string) (*domain.Project, error)
}

func (m *mockProjectRepo) Create(_ context.Context, _ *domain.Project) error { return nil }
func (m *mockProjectRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.Project, error) {
	return nil, nil
}
func (m *mockProjectRepo) GetBySlug(ctx context.Context, wsID uuid.UUID, slug string) (*domain.Project, error) {
	if m.getBySlugFn != nil {
		return m.getBySlugFn(ctx, wsID, slug)
	}
	return nil, nil
}
func (m *mockProjectRepo) Update(_ context.Context, _ *domain.Project) error { return nil }
func (m *mockProjectRepo) Delete(_ context.Context, _ uuid.UUID) error       { return nil }
func (m *mockProjectRepo) List(_ context.Context, _ uuid.UUID, _ repository.ProjectFilter, _ pagination.Params) (*pagination.Page[domain.Project], error) {
	return nil, nil
}

var _ repository.ProjectRepository = (*mockProjectRepo)(nil)

// ---------------------------------------------------------------------------
// TestResolveProjectSlug
// ---------------------------------------------------------------------------

func TestResolveProjectSlug(t *testing.T) {
	t.Run("unset env fails closed", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "")
		_, ok := resolveProjectSlug([]string{"project:app-main"})
		assert.False(t, ok)
	})
	t.Run("malformed env fails closed", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "not-an-equals-pair")
		_, ok := resolveProjectSlug([]string{"project:app-main"})
		assert.False(t, ok)
	})

	t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app-main=app-main,app=app-main,acme-app=app-main,service-b=service-b,acme-b=service-b,bot=bot-svc,bot-svc=bot-svc")

	t.Run("canonical slug resolves", func(t *testing.T) {
		slug, ok := resolveProjectSlug([]string{"kind:decision", "project:app-main"})
		require.True(t, ok)
		assert.Equal(t, "app-main", slug)
	})
	t.Run("alias app resolves to app-main", func(t *testing.T) {
		slug, ok := resolveProjectSlug([]string{"project:app", "kind:fact"})
		require.True(t, ok)
		assert.Equal(t, "app-main", slug)
	})
	t.Run("alias acme-app resolves to app-main", func(t *testing.T) {
		slug, ok := resolveProjectSlug([]string{"project:acme-app"})
		require.True(t, ok)
		assert.Equal(t, "app-main", slug)
	})
	t.Run("two aliases for same project count as one", func(t *testing.T) {
		// project:app and project:acme-app both map to app-main → unique → resolves
		slug, ok := resolveProjectSlug([]string{"project:app", "project:acme-app"})
		require.True(t, ok)
		assert.Equal(t, "app-main", slug)
	})
	t.Run("two distinct projects → no resolve", func(t *testing.T) {
		_, ok := resolveProjectSlug([]string{"project:app-main", "project:service-b"})
		assert.False(t, ok)
	})
	t.Run("unknown slug → no resolve", func(t *testing.T) {
		_, ok := resolveProjectSlug([]string{"project:nonexistent"})
		assert.False(t, ok)
	})
	t.Run("no project tag → no resolve", func(t *testing.T) {
		_, ok := resolveProjectSlug([]string{"kind:decision", "owner:robin"})
		assert.False(t, ok)
	})
	t.Run("acme-b alias resolves to service-b", func(t *testing.T) {
		slug, ok := resolveProjectSlug([]string{"project:acme-b"})
		require.True(t, ok)
		assert.Equal(t, "service-b", slug)
	})
	t.Run("bot alias resolves to bot-svc", func(t *testing.T) {
		slug, ok := resolveProjectSlug([]string{"project:bot"})
		require.True(t, ok)
		assert.Equal(t, "bot-svc", slug)
	})
}

// ---------------------------------------------------------------------------
// TestRemember_SlugResolution
// ---------------------------------------------------------------------------

func TestRemember_SlugResolution(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()

	t.Run("sets project_id from project:app tag on scope=project", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app-main=app-main,app=app-main,service-b=service-b")
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{
			getBySlugFn: func(_ context.Context, wsID uuid.UUID, slug string) (*domain.Project, error) {
				if slug == "app-main" {
					return &domain.Project{ID: projID}, nil
				}
				return nil, nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithProjectRepo(projRepo))

		mem := &domain.Memory{
			WorkspaceID: wsID,
			Key:         "checkpoint-app",
			Content:     "session end",
			Scope:       domain.ScopeProject,
			Tags:        []string{"kind:session-checkpoint", "project:app", "owner:gary"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, upserted.ProjectID, "project_id must be set when project:mesh tag resolves on scope=project")
		assert.Equal(t, projID, *upserted.ProjectID)
	})

	// Regression guard for the scope-identity fix: slug
	// resolution must NOT populate project_id on scope=workspace, even when
	// the tag resolves cleanly — 544 of 1186 active workspace-scoped rows had
	// exactly this shape (a workspace-wide record incoherently carrying a
	// project_id) before this fix, because the old code ran resolveProjectSlug
	// unconditionally regardless of the memory's declared scope.
	t.Run("does NOT set project_id from project:app tag on scope=workspace", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app-main=app-main,app=app-main")
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{
			getBySlugFn: func(_ context.Context, wsID uuid.UUID, slug string) (*domain.Project, error) {
				if slug == "app-main" {
					return &domain.Project{ID: projID}, nil
				}
				return nil, nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithProjectRepo(projRepo))

		mem := &domain.Memory{
			WorkspaceID: wsID,
			Key:         "checkpoint-app-ws",
			Content:     "session end",
			Scope:       domain.ScopeWorkspace,
			Tags:        []string{"kind:session-checkpoint", "project:app", "owner:gary"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID, "scope=workspace must never get an auto-populated project_id")
	})

	// Same guard for scope=agent — the resolver must be a strict project-scope
	// opt-in, not project-scope-or-anything-without-an-explicit-project_id.
	t.Run("does NOT set project_id from project:app tag on scope=agent", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app-main=app-main,app=app-main")
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{
			getBySlugFn: func(_ context.Context, wsID uuid.UUID, slug string) (*domain.Project, error) {
				if slug == "app-main" {
					return &domain.Project{ID: projID}, nil
				}
				return nil, nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithProjectRepo(projRepo))

		agentID := uuid.New()
		mem := &domain.Memory{
			WorkspaceID: wsID,
			AgentID:     &agentID,
			Key:         "checkpoint-app-agent",
			Content:     "session end",
			Scope:       domain.ScopeAgent,
			Tags:        []string{"kind:session-checkpoint", "project:app", "owner:gary"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID, "scope=agent must never get an auto-populated project_id")
	})

	t.Run("leaves project_id nil when already set", func(t *testing.T) {
		existingProjID := uuid.New()
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{} // should never be called
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithProjectRepo(projRepo))

		mem := &domain.Memory{
			WorkspaceID: wsID,
			ProjectID:   &existingProjID,
			Key:         "explicit-proj",
			Content:     "content",
			Scope:       domain.ScopeProject,
			Tags:        []string{"project:mesh"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, upserted.ProjectID)
		assert.Equal(t, existingProjID, *upserted.ProjectID, "explicit project_id must not be overwritten")
	})

	t.Run("leaves project_id nil when no project repo wired", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil) // no MemoryWithProjectRepo

		mem := &domain.Memory{
			WorkspaceID: wsID,
			Key:         "no-proj-repo",
			Content:     "content",
			Scope:       domain.ScopeWorkspace,
			Tags:        []string{"project:mesh"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID)
	})

	t.Run("leaves project_id nil when multiple distinct project tags", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{} // should not be called for cross-project entries
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithProjectRepo(projRepo))

		mem := &domain.Memory{
			WorkspaceID: wsID,
			Key:         "cross-project",
			Content:     "content",
			Scope:       domain.ScopeWorkspace,
			Tags:        []string{"project:app-main", "project:service-b"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID)
	})

	t.Run("leaves project_id nil when slug lookup returns nothing", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{
			getBySlugFn: func(_ context.Context, _ uuid.UUID, _ string) (*domain.Project, error) {
				return nil, nil // project deleted or workspace mismatch
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithProjectRepo(projRepo))

		mem := &domain.Memory{
			WorkspaceID: wsID,
			Key:         "missing-project",
			Content:     "content",
			Scope:       domain.ScopeWorkspace,
			Tags:        []string{"project:app-main"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID)
	})
}

// ---------------------------------------------------------------------------
// TestRemember_SourceTaskIDProjectInference
//
// an internal ticket (plan:1.11): 4484/5161 memories carried no project_id.
// TestRemember_SlugResolution above covers the pre-existing project:<slug>
// tag path; this covers the new fallback added alongside it — inferring
// project_id from the source task when the write carries source_task_id but
// no resolvable project tag. This is the dominant real-world shape: the MCP
// client's active-task auto-populate (mesh-mcp#44) stamps source_task_id,
// not a project:<slug> tag.
// ---------------------------------------------------------------------------

func TestRemember_SourceTaskIDProjectInference(t *testing.T) {
	wsID := uuid.New()
	taskID := uuid.New()
	taskProjID := uuid.New()

	t.Run("infers project_id from source_task_id when no project tag resolves", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				require.Equal(t, taskID, id)
				return &domain.Task{ID: taskID, ProjectID: taskProjID}, nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithTaskRepo(taskRepo))

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "checkpoint-from-task",
			Content:      "session end",
			Scope:        domain.ScopeProject,
			Tags:         []string{"kind:session-checkpoint", "owner:gary"},
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, upserted.ProjectID, "project_id must be inferred from source_task_id when scope=project and no tag resolves")
		assert.Equal(t, taskProjID, *upserted.ProjectID)
	})

	t.Run("tag resolution takes priority over source_task_id", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app-main=app-main,app=app-main")
		tagProjID := uuid.New()
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		projRepo := &mockProjectRepo{
			getBySlugFn: func(_ context.Context, _ uuid.UUID, slug string) (*domain.Project, error) {
				if slug == "app-main" {
					return &domain.Project{ID: tagProjID}, nil
				}
				return nil, nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				// Deliberately a DIFFERENT project than the tag resolves to, so the
				// assertion can tell which source actually won.
				return &domain.Task{ID: taskID, ProjectID: taskProjID}, nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil,
			MemoryWithProjectRepo(projRepo),
			MemoryWithTaskRepo(taskRepo),
		)

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "checkpoint-both-signals",
			Content:      "session end",
			Scope:        domain.ScopeProject,
			Tags:         []string{"project:app", "kind:session-checkpoint"},
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, upserted.ProjectID)
		assert.Equal(t, tagProjID, *upserted.ProjectID, "an explicit resolvable project:<slug> tag must win over the source_task_id fallback")
	})

	// Same scope guard as the slug path (TestRemember_SlugResolution) — project_id
	// is meaningless outside scope=project (see the unconditional-nil normalization
	// in Remember()), so the fallback must never populate it there either.
	t.Run("does NOT infer project_id from source_task_id on scope=workspace", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: taskID, ProjectID: taskProjID}, nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithTaskRepo(taskRepo))

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "checkpoint-ws-scope",
			Content:      "session end",
			Scope:        domain.ScopeWorkspace,
			Tags:         []string{"kind:session-checkpoint"},
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID, "scope=workspace must never get an auto-populated project_id, even via source_task_id")
	})

	t.Run("leaves project_id nil when task lookup errors", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, _ uuid.UUID) (*domain.Task, error) {
				return nil, fmt.Errorf("task not found")
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithTaskRepo(taskRepo))

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "checkpoint-task-lookup-fails",
			Content:      "session end",
			Scope:        domain.ScopeProject,
			Tags:         []string{"kind:session-checkpoint"},
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID, "a failed task lookup must not error the write — it just skips the inference")
	})

	t.Run("leaves project_id nil when task repo not wired", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil) // no MemoryWithTaskRepo

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "checkpoint-no-task-repo",
			Content:      "session end",
			Scope:        domain.ScopeProject,
			Tags:         []string{"kind:session-checkpoint"},
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID)
	})

	t.Run("leaves project_id nil when source_task_id is nil", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		taskRepo := &mockTaskRepo{} // should never be called
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithTaskRepo(taskRepo))

		mem := &domain.Memory{
			WorkspaceID: wsID,
			Key:         "checkpoint-no-source-task",
			Content:     "session end",
			Scope:       domain.ScopeProject,
			Tags:        []string{"kind:session-checkpoint"},
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID)
	})
}

// ---------------------------------------------------------------------------
// TestResolveProjectSlugForTags_MatchesUnexported
//
// ResolveProjectSlugForTags is the exported entry point cmd/backfill-memory-
// project-id uses to reuse the exact same slug/alias table as Remember() —
// see the comment on the function. This test is the guard that the export is
// a pure passthrough, not a second implementation that could drift.
// ---------------------------------------------------------------------------

func TestResolveProjectSlugForTags_MatchesUnexported(t *testing.T) {
	t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app-main=app-main,app=app-main,acme-app=app-main,service-b=service-b")
	cases := [][]string{
		{"project:app"},
		{"project:acme-app", "kind:fact"},
		{"project:app-main", "project:service-b"},
		{"project:nonexistent"},
		{"owner:robin"},
	}
	for _, tags := range cases {
		wantSlug, wantOK := resolveProjectSlug(tags)
		gotSlug, gotOK := ResolveProjectSlugForTags(tags)
		assert.Equal(t, wantOK, gotOK, "tags=%v", tags)
		assert.Equal(t, wantSlug, gotSlug, "tags=%v", tags)
	}
}

// ---------------------------------------------------------------------------
// TestRemember_ExplicitProjectIDNormalizedByScope
//
// F3 gated BOTH known project_id auto-stamp sources (server
// resolveProjectSlug, MCP client active-task auto-populate) to scope=project
// only. Neither gate stops a CALLER from passing project_id explicitly
// alongside scope=workspace/agent — measured live: 4 fresh rows got exactly
// that shape within ~1h of both gates being deployed. This is the fix for
// that gap: normalize unconditionally at the Remember() boundary.
// ---------------------------------------------------------------------------

func TestRemember_ExplicitProjectIDNormalizedByScope(t *testing.T) {
	wsID := uuid.New()
	explicitProjID := uuid.New()

	t.Run("explicit project_id is stripped on scope=workspace", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil)

		mem := &domain.Memory{
			WorkspaceID: wsID,
			ProjectID:   &explicitProjID, // caller passed it explicitly, not via slug/auto-populate
			Key:         "explicit-ws-proj",
			Content:     "content",
			Scope:       domain.ScopeWorkspace,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID, "an explicit project_id must not survive on scope=workspace")
	})

	t.Run("explicit project_id is stripped on scope=agent", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil)

		agentID := uuid.New()
		mem := &domain.Memory{
			WorkspaceID: wsID,
			AgentID:     &agentID,
			ProjectID:   &explicitProjID,
			Key:         "explicit-agent-proj",
			Content:     "content",
			Scope:       domain.ScopeAgent,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.Nil(t, upserted.ProjectID, "an explicit project_id must not survive on scope=agent")
	})

	// Regression/mutation-control guard: scope=project is the one case where an
	// explicit project_id IS the caller's actual intent and must survive.
	t.Run("explicit project_id survives on scope=project", func(t *testing.T) {
		var upserted *domain.Memory
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upserted = m
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil)

		mem := &domain.Memory{
			WorkspaceID: wsID,
			ProjectID:   &explicitProjID,
			Key:         "explicit-proj-proj",
			Content:     "content",
			Scope:       domain.ScopeProject,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, upserted.ProjectID, "scope=project must keep a caller-supplied project_id")
		assert.Equal(t, explicitProjID, *upserted.ProjectID)
	})
}

// ---------------------------------------------------------------------------
// mockTaskRepo — minimal stub satisfying repository.TaskRepository
// ---------------------------------------------------------------------------

type mockTaskRepo struct {
	getByIDFn func(ctx context.Context, id uuid.UUID) (*domain.Task, error)
}

func (m *mockTaskRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Task, error) {
	if m.getByIDFn != nil {
		return m.getByIDFn(ctx, id)
	}
	return nil, nil
}

func (m *mockTaskRepo) Create(_ context.Context, _ *domain.Task, _ *domain.ActivityLog) error {
	return nil
}
func (m *mockTaskRepo) GetByShortID(_ context.Context, _ string) (*domain.Task, error) {
	return nil, nil
}
func (m *mockTaskRepo) Update(_ context.Context, _ *domain.Task) error { return nil }
func (m *mockTaskRepo) Delete(_ context.Context, _ uuid.UUID) error    { return nil }
func (m *mockTaskRepo) List(_ context.Context, _ uuid.UUID, _ repository.TaskFilter, _ pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (m *mockTaskRepo) Search(_ context.Context, _ uuid.UUID, _ repository.TaskFilter, _ pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (m *mockTaskRepo) ListByAssignee(_ context.Context, _, _ uuid.UUID, _ domain.AssigneeType, _ repository.AssigneeTaskFilter) ([]domain.Task, int, error) {
	return nil, 0, nil
}
func (m *mockTaskRepo) ListByUserActive(_ context.Context, _, _ uuid.UUID, _ pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (m *mockTaskRepo) ListSubtasks(_ context.Context, _ uuid.UUID) ([]domain.Task, error) {
	return nil, nil
}
func (m *mockTaskRepo) CountByStatus(_ context.Context, _ uuid.UUID) (map[uuid.UUID]int, error) {
	return nil, nil
}
func (m *mockTaskRepo) CountByStatusCategory(_ context.Context, _ uuid.UUID) (map[domain.StatusCategory]int, error) {
	return nil, nil
}
func (m *mockTaskRepo) ListByStatusCategory(_ context.Context, _ uuid.UUID, _ domain.StatusCategory, _ pagination.Params) (*pagination.Page[domain.Task], error) {
	return nil, nil
}
func (m *mockTaskRepo) ListAllBacklogTasks(_ context.Context) ([]domain.Task, error) {
	return nil, nil
}
func (m *mockTaskRepo) AtomicCheckout(_ context.Context, _, _, _ uuid.UUID, _ time.Time) error {
	return nil
}
func (m *mockTaskRepo) ReleaseCheckout(_ context.Context, _, _ uuid.UUID) error { return nil }
func (m *mockTaskRepo) ExtendCheckout(_ context.Context, _, _ uuid.UUID, _ time.Time) error {
	return nil
}
func (m *mockTaskRepo) ExtendCheckoutsOnHeartbeat(_ context.Context, _ uuid.UUID) (int64, error) {
	return 0, nil
}
func (m *mockTaskRepo) ForceReleaseCheckout(_ context.Context, _ uuid.UUID) error { return nil }
func (m *mockTaskRepo) ReleaseExpiredCheckouts(_ context.Context) (int64, error)  { return 0, nil }
func (m *mockTaskRepo) FindExpiredInProgressCheckouts(_ context.Context) ([]domain.Task, error) {
	return nil, nil
}
func (m *mockTaskRepo) FindStaleUnleasedInProgress(_ context.Context, _ time.Duration) ([]domain.Task, error) {
	return nil, nil
}
func (m *mockTaskRepo) FindDueBacklogTasks(_ context.Context) ([]domain.Task, error) {
	return nil, nil
}
func (m *mockTaskRepo) MoveToProject(_ context.Context, _, _, _ uuid.UUID) error { return nil }
func (m *mockTaskRepo) ListOpenByRecurringScheduleID(_ context.Context, _, _ uuid.UUID) ([]domain.Task, error) {
	return nil, nil
}

func (m *mockTaskRepo) ArmHumanGate(_ context.Context, _ domain.ArmHumanGateInput) error { return nil }
func (m *mockTaskRepo) SetHumanGate(_ context.Context, _ uuid.UUID, _ bool) error        { return nil }
func (m *mockTaskRepo) SetHumanGateClass(_ context.Context, _ uuid.UUID, _ domain.HumanGateClass) error {
	return nil
}
func (m *mockTaskRepo) FindSoftTimedOutGates(_ context.Context, _ time.Time) ([]domain.HumanGateSoftTimeoutCandidate, error) {
	return nil, nil
}
func (m *mockTaskRepo) FindExpiredDefaultGates(_ context.Context, _ time.Time) ([]domain.HumanGateDefaultTimeoutCandidate, error) {
	return nil, nil
}
func (m *mockTaskRepo) SetShipped(_ context.Context, _ uuid.UUID, _ bool) error { return nil }
func (m *mockTaskRepo) SetRuntimeState(_ context.Context, _ uuid.UUID, _ *domain.RuntimeState) error {
	return nil
}
func (m *mockTaskRepo) SetDodCheck(_ context.Context, _ uuid.UUID, _, _, _ string) error {
	return nil
}
func (m *mockTaskRepo) TouchUpdatedAt(_ context.Context, _ uuid.UUID) error { return nil }

var _ repository.TaskRepository = (*mockTaskRepo)(nil)

// ---------------------------------------------------------------------------
// mockTaskDepRepo — minimal stub satisfying repository.TaskDependencyRepository
// ---------------------------------------------------------------------------

type mockTaskDepRepo struct {
	listByTaskFn func(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error)
}

func (m *mockTaskDepRepo) ListByTask(ctx context.Context, taskID uuid.UUID) ([]domain.TaskDependency, error) {
	if m.listByTaskFn != nil {
		return m.listByTaskFn(ctx, taskID)
	}
	return nil, nil
}

func (m *mockTaskDepRepo) Create(_ context.Context, _ *domain.TaskDependency) error { return nil }
func (m *mockTaskDepRepo) Delete(_ context.Context, _ uuid.UUID) error              { return nil }
func (m *mockTaskDepRepo) DeleteIfGeneration(_ context.Context, _, _ uuid.UUID, _ int64) error {
	return nil
}
func (m *mockTaskDepRepo) DeleteIfOwned(_ context.Context, _, _ uuid.UUID, _ int64, _ uuid.UUID) error {
	return nil
}
func (m *mockTaskDepRepo) GetByID(_ context.Context, _ uuid.UUID) (*domain.TaskDependency, error) {
	return nil, nil
}
func (m *mockTaskDepRepo) HasActiveAgentWaiters(_ context.Context, _ uuid.UUID, _ domain.StatusCategory) (bool, error) {
	return false, nil
}

func (m *mockTaskDepRepo) ListDependents(_ context.Context, _ uuid.UUID) ([]domain.TaskDependency, error) {
	return nil, nil
}
func (m *mockTaskDepRepo) UpdateCondition(_ context.Context, _ uuid.UUID, _ domain.DependencyConditionUpdate) (*domain.TaskDependency, error) {
	return nil, nil
}
func (m *mockTaskDepRepo) Exists(_ context.Context, _, _ uuid.UUID) (bool, error) { return false, nil }
func (m *mockTaskDepRepo) DeployedTasks(_ context.Context, _ []uuid.UUID) (map[uuid.UUID]bool, error) {
	return map[uuid.UUID]bool{}, nil
}

var _ repository.TaskDependencyRepository = (*mockTaskDepRepo)(nil)

// ---------------------------------------------------------------------------
// TestRemember_Amendment2_ThreadIDEdges
// ---------------------------------------------------------------------------

func TestRemember_Amendment2_ThreadIDEdges(t *testing.T) {
	wsID := uuid.New()
	threadID := "thread-abc123"
	taskID := uuid.New()

	t.Run("creates relates_to edge weight=1.0 for same-thread memory", func(t *testing.T) {
		existingMemID := uuid.New()
		var createdEdge *domain.MemoryEdge

		memRepo := &mockMemoryRepo{
			findByThreadIDFn: func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID) ([]domain.Memory, error) {
				return []domain.Memory{
					{ID: existingMemID, WorkspaceID: wsID, ThreadID: &threadID},
				}, nil
			},
		}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeRelatesTo && edge.Weight == 1.0 {
					createdEdge = edge
				}
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: id, ThreadID: &threadID}, nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil,
			MemoryWithTaskRepo(taskRepo),
		)

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "new-thread-mem",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, createdEdge, "relates_to edge must be created for same-thread candidate")
		assert.Equal(t, existingMemID, createdEdge.MemoryToID)
		assert.Equal(t, float32(1.0), createdEdge.Weight)
		assert.Equal(t, domain.EdgeRelatesTo, createdEdge.RelationshipType)
	})

	t.Run("propagates thread_id from task when not explicitly set", func(t *testing.T) {
		var upsertedMem *domain.Memory

		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				upsertedMem = m
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: id, ThreadID: &threadID}, nil
			},
		}

		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil,
			MemoryWithTaskRepo(taskRepo),
		)

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "propagate-thread",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, upsertedMem.ThreadID, "thread_id must be propagated from source task")
		assert.Equal(t, threadID, *upsertedMem.ThreadID)
	})

	t.Run("no edge when thread_id is nil", func(t *testing.T) {
		edgeCalled := false
		memRepo := &mockMemoryRepo{}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeRelatesTo && edge.Weight == 1.0 {
					edgeCalled = true
				}
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: id, ThreadID: nil}, nil // no thread
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil, MemoryWithTaskRepo(taskRepo))

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "no-thread",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.False(t, edgeCalled, "no weight=1.0 edge when task has no thread_id")
	})

	t.Run("no edge when task_repo not wired", func(t *testing.T) {
		edgeCalled := false
		memRepo := &mockMemoryRepo{}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.Weight == 1.0 && edge.RelationshipType == domain.EdgeRelatesTo {
					edgeCalled = true
				}
				return nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil) // no MemoryWithTaskRepo

		tid := threadID
		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "no-task-repo",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
			ThreadID:     &tid,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		// FindByThreadID is still called when ThreadID is pre-set on mem (even w/o taskRepo)
		// — the edge repo is the gate; this test verifies no panic / no crash.
		_ = edgeCalled
	})
}

// ---------------------------------------------------------------------------
// TestRemember_Amendment3_TaskGraphBridge
// ---------------------------------------------------------------------------

func TestRemember_Amendment3_TaskGraphBridge(t *testing.T) {
	wsID := uuid.New()
	taskID := uuid.New()
	parentTaskID := uuid.New()
	depTaskID := uuid.New()

	t.Run("creates derived_from edge for parent task memory", func(t *testing.T) {
		parentMemID := uuid.New()
		var createdEdge *domain.MemoryEdge

		memRepo := &mockMemoryRepo{
			findBySourceTaskIDsFn: func(_ context.Context, _ uuid.UUID, taskIDs []uuid.UUID) ([]domain.Memory, error) {
				for _, id := range taskIDs {
					if id == parentTaskID {
						return []domain.Memory{{ID: parentMemID, WorkspaceID: wsID}}, nil
					}
				}
				return nil, nil
			},
		}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeDerivedFrom {
					createdEdge = edge
				}
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: id, ParentTaskID: &parentTaskID}, nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil, MemoryWithTaskRepo(taskRepo))

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "child-task-mem",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, createdEdge, "derived_from edge must be created for parent task memory")
		assert.Equal(t, parentMemID, createdEdge.MemoryToID)
		assert.Equal(t, float32(0.7), createdEdge.Weight)
		assert.Equal(t, domain.EdgeDerivedFrom, createdEdge.RelationshipType)
	})

	t.Run("creates derived_from edge for depends_on task memory", func(t *testing.T) {
		depMemID := uuid.New()
		var createdEdge *domain.MemoryEdge

		memRepo := &mockMemoryRepo{
			findBySourceTaskIDsFn: func(_ context.Context, _ uuid.UUID, taskIDs []uuid.UUID) ([]domain.Memory, error) {
				for _, id := range taskIDs {
					if id == depTaskID {
						return []domain.Memory{{ID: depMemID, WorkspaceID: wsID}}, nil
					}
				}
				return nil, nil
			},
		}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeDerivedFrom {
					createdEdge = edge
				}
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: id, ParentTaskID: nil}, nil // no parent
			},
		}
		depRepo := &mockTaskDepRepo{
			listByTaskFn: func(_ context.Context, _ uuid.UUID) ([]domain.TaskDependency, error) {
				return []domain.TaskDependency{
					{TaskID: taskID, DependsOnTaskID: depTaskID},
				}, nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil,
			MemoryWithTaskRepo(taskRepo),
			MemoryWithDepRepo(depRepo),
		)

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "dep-task-mem",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		require.NotNil(t, createdEdge, "derived_from edge must be created for depends_on task memory")
		assert.Equal(t, depMemID, createdEdge.MemoryToID)
		assert.Equal(t, float32(0.7), createdEdge.Weight)
	})

	t.Run("no edge when task has no parent and no depends_on", func(t *testing.T) {
		edgeCalled := false
		memRepo := &mockMemoryRepo{}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeDerivedFrom && edge.Weight == 0.7 {
					edgeCalled = true
				}
				return nil
			},
		}
		taskRepo := &mockTaskRepo{
			getByIDFn: func(_ context.Context, id uuid.UUID) (*domain.Task, error) {
				return &domain.Task{ID: id, ParentTaskID: nil}, nil
			},
		}
		depRepo := &mockTaskDepRepo{} // returns empty list

		svc := NewMemoryService(memRepo, edgeRepo, nil,
			MemoryWithTaskRepo(taskRepo),
			MemoryWithDepRepo(depRepo),
		)

		mem := &domain.Memory{
			WorkspaceID:  wsID,
			Key:          "root-task-mem",
			Content:      "content",
			Scope:        domain.ScopeWorkspace,
			SourceTaskID: &taskID,
		}
		_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})
		require.NoError(t, err)
		assert.False(t, edgeCalled, "no derived_from edge when task has no related tasks")
	})
}

// ---------------------------------------------------------------------------
// TestSetProjectKnowledge_Amendment4_CanonicalSupersede
// ---------------------------------------------------------------------------

func TestSetProjectKnowledge_Amendment4_CanonicalSupersede(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()

	t.Run("supersedes low-importance stale memory with overlapping semantic tags", func(t *testing.T) {
		staleID := uuid.New()
		newMemID := uuid.New()
		var supersededEdge *domain.MemoryEdge
		archivedID := uuid.Nil

		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				m.ID = newMemID // assign ID so Amendment 4 guard passes
				return nil
			},
			findByScopeFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]domain.Memory, error) {
				// return a stale memory with overlapping semantic tags
				return []domain.Memory{
					{
						ID:              staleID,
						WorkspaceID:     wsID,
						Tags:            []string{"auth-middleware", "session-token", "compliance"},
						ImportanceScore: 0.3, // low — eligible for supersede
						Archived:        false,
					},
				}, nil
			},
			setArchivedFn: func() error {
				archivedID = staleID
				return nil
			},
		}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeSupersedes {
					supersededEdge = edge
				}
				return nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil)

		input := SetProjectKnowledgeInput{
			WorkspaceID: wsID,
			ProjectID:   projID,
			Key:         "auth-rewrite-canonical",
			Value:       "Auth middleware rewritten for compliance — old session token storage removed.",
			Tags:        []string{"auth-middleware", "session-token", "compliance"},
		}
		_, _, err := svc.SetProjectKnowledge(context.Background(), input)
		require.NoError(t, err)
		require.NotNil(t, supersededEdge, "supersedes edge must be created for stale overlapping memory")
		assert.Equal(t, staleID, supersededEdge.MemoryToID)
		assert.Equal(t, domain.EdgeSupersedes, supersededEdge.RelationshipType)
		assert.Equal(t, staleID, archivedID, "stale memory must be archived")
	})

	t.Run("does not supersede high-importance memory (>=0.75)", func(t *testing.T) {
		highImportanceID := uuid.New()
		supersedeCalled := false

		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				m.ID = uuid.New()
				return nil
			},
			findByScopeFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]domain.Memory, error) {
				return []domain.Memory{
					{
						ID:              highImportanceID,
						WorkspaceID:     wsID,
						Tags:            []string{"auth-middleware", "canonical-decision"},
						ImportanceScore: 0.80, // high — must NOT be superseded
						Archived:        false,
					},
				}, nil
			},
		}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeSupersedes {
					supersedeCalled = true
				}
				return nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil)

		input := SetProjectKnowledgeInput{
			WorkspaceID: wsID,
			ProjectID:   projID,
			Key:         "auth-canonical-v2",
			Value:       "New canonical auth spec.",
			Tags:        []string{"auth-middleware"},
		}
		_, _, err := svc.SetProjectKnowledge(context.Background(), input)
		require.NoError(t, err)
		assert.False(t, supersedeCalled, "high-importance memory must not be superseded")
	})

	t.Run("does not supersede when generic-only tag overlap", func(t *testing.T) {
		genericOnlyID := uuid.New()
		supersedeCalled := false

		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				m.ID = uuid.New()
				return nil
			},
			findByScopeFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]domain.Memory, error) {
				return []domain.Memory{
					{
						ID:              genericOnlyID,
						WorkspaceID:     wsID,
						Tags:            []string{"kind:fact", "project:app-main", "owner:liam"},
						ImportanceScore: 0.3,
						Archived:        false,
					},
				}, nil
			},
		}
		edgeRepo := &mockMemoryEdgeRepo{
			upsertEdgeFn: func(edge *domain.MemoryEdge) error {
				if edge.RelationshipType == domain.EdgeSupersedes {
					supersedeCalled = true
				}
				return nil
			},
		}

		svc := NewMemoryService(memRepo, edgeRepo, nil)

		input := SetProjectKnowledgeInput{
			WorkspaceID: wsID,
			ProjectID:   projID,
			Key:         "generic-only-test",
			Value:       "A canonical fact.",
			Tags:        []string{"kind:fact", "project:app-main"},
		}
		_, _, err := svc.SetProjectKnowledge(context.Background(), input)
		require.NoError(t, err)
		assert.False(t, supersedeCalled, "generic-only overlap must not create supersedes edge")
	})
}

// ---------------------------------------------------------------------------
// TestSetProjectKnowledge_KeyLimitIsBytesNotCharacters, same
// class of fix as the value limit below, applied to the 80-byte key cap.
// ---------------------------------------------------------------------------

func TestSetProjectKnowledge_KeyLimitIsBytesNotCharacters(t *testing.T) {
	key := strings.Repeat("a", 81) // regex-legal charset, only length is at issue here
	svc := NewMemoryService(&mockMemoryRepo{}, &mockMemoryEdgeRepo{}, nil)

	_, _, err := svc.SetProjectKnowledge(context.Background(), SetProjectKnowledgeInput{
		WorkspaceID: uuid.New(),
		ProjectID:   uuid.New(),
		Key:         key,
		Value:       "value",
	})

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	msg := apiErr.Validation["key"]
	assert.Contains(t, msg, "bytes", "error must name the unit actually enforced")
	assert.Contains(t, msg, fmt.Sprintf("%d bytes", len(key)), "error must print the actual byte size")
}

// ---------------------------------------------------------------------------
// TestRemember_TagLimitIsBytesNotCharacters, same class of
// fix applied to the 64-byte-per-tag cap.
// ---------------------------------------------------------------------------

func TestRemember_TagLimitIsBytesNotCharacters(t *testing.T) {
	// 'ю' is 2 bytes in UTF-8: 33 runes = 66 bytes (>64), well under 64 characters.
	tag := strings.Repeat("ю", 33)
	repo := &mockMemoryRepo{}
	svc := newMemoryService(repo)

	mem := &domain.Memory{
		WorkspaceID: uuid.New(),
		Key:         "valid-key",
		Content:     "content",
		Scope:       domain.ScopeProject,
		Tags:        []string{tag},
	}

	_, err := svc.Remember(context.Background(), mem, domain.MemoryWriteIntent{})

	require.Error(t, err)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	msg := apiErr.Validation["tags"]
	assert.Contains(t, msg, "bytes", "error must name the unit actually enforced")
	assert.Contains(t, msg, fmt.Sprintf("%d bytes", len(tag)), "error must print the actual byte size")
}

// ---------------------------------------------------------------------------
// TestSetProjectKnowledge_ValueLimitIsBytesNotCharacters
//
// The limit is enforced on len(input.Value), i.e. UTF-8 bytes. The error
// message used to say "characters", which is wrong on any non-ASCII text
// (Cyrillic is 2 bytes/char) and sends the caller trimming by the wrong unit.
// ---------------------------------------------------------------------------

func TestSetProjectKnowledge_ValueLimitIsBytesNotCharacters(t *testing.T) {
	wsID := uuid.New()
	projID := uuid.New()

	newInput := func(value string) SetProjectKnowledgeInput {
		return SetProjectKnowledgeInput{
			WorkspaceID: wsID,
			ProjectID:   projID,
			Key:         "byte-limit-test",
			Value:       value,
		}
	}

	t.Run("red: ~2700 Cyrillic chars (>4000 bytes) is rejected and error names bytes + actual size", func(t *testing.T) {
		// Each 'ю' is 2 bytes in UTF-8 → 2700 runes = 5400 bytes, well over the 4000-byte limit,
		// while comfortably under 4000 *characters* — exactly the case that used to confuse callers.
		value := strings.Repeat("ю", 2700)
		require.Less(t, len([]rune(value)), 4000, "test fixture must stay under 4000 characters")
		require.Greater(t, len(value), 4000, "test fixture must exceed 4000 bytes")

		svc := NewMemoryService(&mockMemoryRepo{}, &mockMemoryEdgeRepo{}, nil)
		_, _, err := svc.SetProjectKnowledge(context.Background(), newInput(value))

		require.Error(t, err)
		var apiErr *apierror.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		msg := apiErr.Validation["value"]
		assert.Contains(t, msg, "bytes", "error must name the unit actually enforced")
		assert.Contains(t, msg, fmt.Sprintf("%d bytes", len(value)), "error must print the actual byte size")
	})

	t.Run("green: value just under the 4000-byte limit is accepted and readable back", func(t *testing.T) {
		// 1999 'ю' (2 bytes each) = 3998 bytes — under the limit despite being far under
		// 4000 characters too, so this is a clean accept, not an edge-of-both-units case.
		value := strings.Repeat("ю", 1999)
		require.Less(t, len(value), 4000)

		upserted := false
		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				m.ID = uuid.New()
				upserted = true
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil)
		_, _, err := svc.SetProjectKnowledge(context.Background(), newInput(value))

		require.NoError(t, err)
		assert.True(t, upserted, "value under the byte limit must be persisted, not silently dropped")
	})

	t.Run("unit control: 3999 ASCII bytes (== 3999 characters) is accepted", func(t *testing.T) {
		// Distinguishes "limit is bytes" from "limit got stricter": if the fix had
		// accidentally tightened the bound, this ASCII case (bytes == chars) would fail too.
		value := strings.Repeat("a", 3999)

		memRepo := &mockMemoryRepo{
			upsertFn: func(_ context.Context, m *domain.Memory) error {
				m.ID = uuid.New()
				return nil
			},
		}
		svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil)
		_, _, err := svc.SetProjectKnowledge(context.Background(), newInput(value))

		require.NoError(t, err)
	})
}

// ---------------------------------------------------------------------------
// P1-D: Recency-aware recall — decay formula + freshness_score + RecencyScore
// ---------------------------------------------------------------------------

// TestRecall_DecayScoreFormula verifies that a 1-day-old memory scores higher
// than a 60-day-old memory when ApplyDecay=true with a 30-day half-life.
func TestRecall_DecayScoreFormula(t *testing.T) {
	now := time.Now()
	fresh := domain.ScoredMemory{
		Memory: domain.Memory{
			ID:              uuid.New(),
			Key:             "fresh-mem",
			CreatedAt:       now.Add(-24 * time.Hour),
			FreshnessScore:  1.0,
			ImportanceScore: 0.8,
		},
		Score: 1.0,
	}
	old := domain.ScoredMemory{
		Memory: domain.Memory{
			ID:              uuid.New(),
			Key:             "old-mem",
			CreatedAt:       now.Add(-60 * 24 * time.Hour),
			FreshnessScore:  1.0,
			ImportanceScore: 0.8,
		},
		Score: 1.0,
	}

	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			return []domain.ScoredMemory{fresh, old}, nil
		},
	}

	svc := newMemoryService(repo)
	results, _, err := svc.Recall(context.Background(), domain.RecallOpts{
		Query:        "test",
		WorkspaceID:  uuid.New(),
		Limit:        10,
		ApplyDecay:   true,
		HalfLifeDays: 30,
	})

	require.NoError(t, err)
	require.Len(t, results, 2)

	// find by key
	var freshResult, oldResult domain.ScoredMemory
	for _, r := range results {
		if r.Key == "fresh-mem" {
			freshResult = r
		} else {
			oldResult = r
		}
	}

	assert.Greater(t, freshResult.Score, oldResult.Score,
		"1d-old memory must outscore 60d-old memory with 30d half-life")
	// at 30d half-life: 60d old → factor ≈ 0.25; 1d old → factor ≈ 0.977
	assert.InDelta(t, 0.977, freshResult.RecencyScore, 0.02,
		"RecencyScore for 1d-old memory should be ~0.977 with 30d half-life")
	assert.InDelta(t, 0.25, oldResult.RecencyScore, 0.02,
		"RecencyScore for 60d-old memory should be ~0.25 with 30d half-life")
}

// TestRecall_FreshnessScoreMultiplied verifies that FreshnessScore is always
// multiplied into the recall score even when ApplyDecay is false.
func TestRecall_FreshnessScoreMultiplied(t *testing.T) {
	now := time.Now()
	active := domain.ScoredMemory{
		Memory: domain.Memory{
			ID:              uuid.New(),
			Key:             "active-mem",
			CreatedAt:       now,
			FreshnessScore:  1.0,
			ImportanceScore: 0.8,
		},
		Score: 1.0,
	}
	stale := domain.ScoredMemory{
		Memory: domain.Memory{
			ID:              uuid.New(),
			Key:             "stale-mem",
			CreatedAt:       now,
			FreshnessScore:  0.25,
			ImportanceScore: 0.8,
		},
		Score: 1.0,
	}

	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			return []domain.ScoredMemory{active, stale}, nil
		},
	}

	svc := newMemoryService(repo)
	results, _, err := svc.Recall(context.Background(), domain.RecallOpts{
		Query:       "test",
		WorkspaceID: uuid.New(),
		Limit:       10,
		ApplyDecay:  false, // no time decay — only freshness_score
	})

	require.NoError(t, err)
	require.Len(t, results, 2)

	var activeResult, staleResult domain.ScoredMemory
	for _, r := range results {
		if r.Key == "active-mem" {
			activeResult = r
		} else {
			staleResult = r
		}
	}

	assert.Greater(t, activeResult.Score, staleResult.Score,
		"active memory (freshness=1.0) must outscore stale memory (freshness=0.25)")
	// RRF ranks differ by 1 position so the ratio is ≈ 4 * (rank0_rrf/rank1_rrf) ≈ 4.06.
	// Assert the ratio is in [3.5, 4.5] — captures the 4× freshness multiplier.
	ratio := activeResult.Score / staleResult.Score
	assert.True(t, ratio > 3.5 && ratio < 4.5,
		"score ratio must be ~4 (freshness 1.0 vs 0.25), got %.3f", ratio)
	// RecencyScore must be 1.0 when decay is not applied.
	assert.InDelta(t, 1.0, activeResult.RecencyScore, 0.001,
		"RecencyScore must be 1.0 when ApplyDecay=false")
	assert.InDelta(t, 1.0, staleResult.RecencyScore, 0.001,
		"RecencyScore must be 1.0 when ApplyDecay=false")
}

// TestRecall_HalfLifeOverride verifies that a shorter HalfLifeDays results in
// a larger penalty for the same memory age compared to a longer half-life.
func TestRecall_HalfLifeOverride(t *testing.T) {
	now := time.Now()
	mem := domain.ScoredMemory{
		Memory: domain.Memory{
			ID:              uuid.New(),
			Key:             "test-mem",
			CreatedAt:       now.Add(-30 * 24 * time.Hour), // 30 days old
			FreshnessScore:  1.0,
			ImportanceScore: 0.8,
		},
		Score: 1.0,
	}

	makeRepo := func() *mockMemoryRepo {
		return &mockMemoryRepo{
			fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
				return []domain.ScoredMemory{mem}, nil
			},
		}
	}

	// Short half-life (10d): at age 30d, score ≈ exp(-ln2/10*30) = exp(-2.08) ≈ 0.125
	repoA := makeRepo()
	svcA := newMemoryService(repoA)
	resA, _, err := svcA.Recall(context.Background(), domain.RecallOpts{
		Query:        "test",
		WorkspaceID:  uuid.New(),
		Limit:        10,
		ApplyDecay:   true,
		HalfLifeDays: 10,
	})
	require.NoError(t, err)
	require.Len(t, resA, 1)

	// Long half-life (90d): at age 30d, score ≈ exp(-ln2/90*30) = exp(-0.231) ≈ 0.794
	repoB := makeRepo()
	svcB := newMemoryService(repoB)
	resB, _, err := svcB.Recall(context.Background(), domain.RecallOpts{
		Query:        "test",
		WorkspaceID:  uuid.New(),
		Limit:        10,
		ApplyDecay:   true,
		HalfLifeDays: 90,
	})
	require.NoError(t, err)
	require.Len(t, resB, 1)

	assert.Less(t, resA[0].Score, resB[0].Score,
		"shorter half-life must give lower score for same age")
	// 30d-old, half-life 10d: exp(-ln2/10*30) = 2^-3 ≈ 0.125
	assert.InDelta(t, 0.125, resA[0].RecencyScore, 0.02,
		"30d-old memory with 10d half-life should have RecencyScore ≈ 0.125")
}

// ---------------------------------------------------------------------------
// BM25 sparse arm + RRF fusion tests (P2-a)
// ---------------------------------------------------------------------------

// TestRecall_BM25Arm_NonZeroScore verifies that when FullTextSearchRanked returns
// a hit with a positive ts_rank score, Recall surfaces it in results.
func TestRecall_BM25Arm_NonZeroScore(t *testing.T) {
	wsID := uuid.New()
	memID := uuid.New()
	hit := domain.Memory{
		ID:              memID,
		WorkspaceID:     wsID,
		Content:         "BM25 ranked recall test",
		Key:             "bm25-test",
		Status:          domain.MemoryStatusActive,
		FreshnessScore:  1.0,
		ImportanceScore: 0.5,
		Scope:           domain.ScopeWorkspace,
	}

	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, query string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			// Return a non-zero ts_rank_cd score for the query term.
			return []domain.ScoredMemory{{Memory: hit, Score: 0.75}}, nil
		},
	}
	svc := NewMemoryService(repo, nil, nil)

	results, _, err := svc.Recall(context.Background(), domain.RecallOpts{
		Query:       "bm25",
		WorkspaceID: wsID,
		Limit:       10,
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, memID, results[0].ID)
	assert.Greater(t, results[0].Score, 0.0, "RRF score must be positive for a BM25 hit")
}

// TestRRF_DualArmScoresHigher verifies that a candidate appearing in both the BM25 arm
// and the vector arm accumulates a higher RRF score than a candidate in only one arm.
func TestRRF_DualArmScoresHigher(t *testing.T) {
	makeMemory := func() domain.Memory {
		return domain.Memory{ID: uuid.New(), WorkspaceID: uuid.New()}
	}
	onlyFTS := makeMemory()
	onlyVec := makeMemory()
	both := makeMemory()

	ftsResults := []domain.ScoredMemory{
		{Memory: both, Score: 0.9},
		{Memory: onlyFTS, Score: 0.6},
	}
	vecResults := []domain.ScoredMemory{
		{Memory: both, Score: 0.8},
		{Memory: onlyVec, Score: 0.7},
	}

	merged := reciprocalRankFusion(ftsResults, vecResults, defaultRRFTextWeight, defaultRRFVectorWeight)

	// Collect scores by ID.
	scoreFor := func(id uuid.UUID) float64 {
		for _, m := range merged {
			if m.ID == id {
				return m.Score
			}
		}
		return 0
	}

	bothScore := scoreFor(both.ID)
	ftsScore := scoreFor(onlyFTS.ID)
	vecScore := scoreFor(onlyVec.ID)

	assert.Greater(t, bothScore, ftsScore,
		"dual-arm candidate must outrank FTS-only candidate")
	assert.Greater(t, bothScore, vecScore,
		"dual-arm candidate must outrank vector-only candidate")
}

// TestRRF_ResultCountAtMostLimit verifies that reciprocalRankFusion never returns
// more candidates than the union of both arms (dedup is correct).
func TestRRF_ResultCountAtMostLimit(t *testing.T) {
	makeMemories := func(n int) []domain.ScoredMemory {
		out := make([]domain.ScoredMemory, n)
		for i := range out {
			out[i] = domain.ScoredMemory{Memory: domain.Memory{ID: uuid.New()}, Score: float64(n - i)}
		}
		return out
	}

	fts := makeMemories(5)
	vec := makeMemories(5)

	merged := reciprocalRankFusion(fts, vec, defaultRRFTextWeight, defaultRRFVectorWeight)

	// 10 unique IDs across 5+5 = at most 10.
	assert.LessOrEqual(t, len(merged), 10, "result count must not exceed union size")

	// If we add duplicates, they should be deduped.
	shared := fts[0]
	fts2 := append(makeMemories(3), shared)
	vec2 := append(makeMemories(3), shared)
	merged2 := reciprocalRankFusion(fts2, vec2, defaultRRFTextWeight, defaultRRFVectorWeight)
	seenIDs := make(map[uuid.UUID]bool)
	for _, m := range merged2 {
		assert.False(t, seenIDs[m.ID], "each ID must appear at most once in merged results")
		seenIDs[m.ID] = true
	}
}

// TestRecall_BM25Fallback_VectorOnly verifies that when FullTextSearchRanked errors,
// Recall logs and continues with vector-only results (no error returned to caller).
func TestRecall_BM25Fallback_VectorOnly(t *testing.T) {
	wsID := uuid.New()
	vecMem := domain.Memory{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		Content:         "vector only result",
		Key:             "vec-only",
		Status:          domain.MemoryStatusActive,
		FreshnessScore:  1.0,
		ImportanceScore: 0.5,
		Scope:           domain.ScopeWorkspace,
	}

	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			return nil, fmt.Errorf("simulated bm25 timeout")
		},
		// VectorSearch stub not provided — NoopEmbedder means it is never called.
		// We exercise the BM25-fallback path where kwErr != nil.
		// To also test vector results we would need a real embedder; this covers the
		// graceful-degradation branch (kwErr → kwResults = nil → RRF on empty kw arm).
	}
	svc := NewMemoryService(repo, nil, nil) // noop embedder

	// With both arms returning nothing useful (BM25 errors, no vector embedder),
	// Recall must return an empty slice without error.
	results, _, err := svc.Recall(context.Background(), domain.RecallOpts{
		Query:       "test fallback",
		WorkspaceID: wsID,
		Limit:       10,
	})
	require.NoError(t, err, "BM25 failure must not propagate as an error to callers")
	_ = vecMem // used for documentation; actual vec path requires non-noop embedder
	assert.Empty(t, results, "with BM25 error and noop embedder, results should be empty")
}

// A memory embedded by a DIFFERENT model must be re-embedded when the configured embedder
// changes — otherwise switching embedding provider/model silently strands the whole corpus:
// vectors from the old model live in another space, score 0 in cosineSimilarity (dimension
// guard), and nothing would ever rewrite them. This is the regression guard for that.
func TestBatchEmbed_ReembedsMemoriesFromAnotherModel(t *testing.T) {
	repo := &mockMemoryRepo{
		needEmbedding: []domain.Memory{
			{ID: uuid.New(), Key: "k", Content: "content", EmbeddingModel: "text-embedding-3-small", EmbeddingDim: 1536},
		},
	}
	svc := NewMemoryService(repo, nil, &switchModelEmbedder{model: "bge-m3", dim: 1024})

	n, err := svc.BatchEmbed(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected the stale-model memory to be re-embedded, got n=%d", n)
	}
	// The repo filter keys on the model BatchEmbed asks for — it must be the CURRENT one,
	// not the one already stored, or the stale rows would never be selected.
	if repo.embedModelAsked != "bge-m3" {
		t.Fatalf("BatchEmbed must ask the repo for the currently configured model, asked %q", repo.embedModelAsked)
	}
	if repo.embeddedWithModel != "" && repo.embeddedWithModel != "bge-m3" {
		t.Fatalf("re-embedded vector stored under the wrong model: %q", repo.embeddedWithModel)
	}
}

// switchModelEmbedder is a deterministic non-noop embedder for the model-switch test above.
type switchModelEmbedder struct {
	model string
	dim   int
}

func (s *switchModelEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	return make([]float32, s.dim), nil
}
func (s *switchModelEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, s.dim)
	}
	return out, nil
}
func (s *switchModelEmbedder) Model() string   { return s.model }
func (s *switchModelEmbedder) Dimensions() int { return s.dim }

// ---------------------------------------------------------------------------
// Chunked embed path (ADR-0002, an internal ticket subtask 5)
// ---------------------------------------------------------------------------

// mockMemoryChunkRepo is an in-memory repository.MemoryChunkRepository. ReplaceChunks
// overwrites wholesale, matching the real delete+reinsert transaction's observable behavior.
type mockMemoryChunkRepo struct {
	mu         sync.Mutex
	chunks     map[uuid.UUID][]domain.MemoryChunk
	replaceErr error
	// replaceCalls counts ReplaceChunks invocations — used to prove a failed embed call
	// never reaches ReplaceChunks at all (partial writes must never happen).
	replaceCalls int
}

func newMockMemoryChunkRepo() *mockMemoryChunkRepo {
	return &mockMemoryChunkRepo{chunks: make(map[uuid.UUID][]domain.MemoryChunk)}
}

func (m *mockMemoryChunkRepo) ReplaceChunks(_ context.Context, memoryID uuid.UUID, chunks []domain.MemoryChunk) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replaceCalls++
	if m.replaceErr != nil {
		return m.replaceErr
	}
	cp := append([]domain.MemoryChunk(nil), chunks...)
	m.chunks[memoryID] = cp
	return nil
}

func (m *mockMemoryChunkRepo) ListByMemoryIDs(_ context.Context, memoryIDs []uuid.UUID) ([]domain.MemoryChunk, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MemoryChunk
	for _, id := range memoryIDs {
		out = append(out, m.chunks[id]...)
	}
	return out, nil
}

func (m *mockMemoryChunkRepo) MemoryIDsWithChunks(_ context.Context, memoryIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[uuid.UUID]bool)
	for _, id := range memoryIDs {
		if len(m.chunks[id]) > 0 {
			result[id] = true
		}
	}
	return result, nil
}

// failsFirstMemoryEmbedder fails every attempt for the first memory it is asked about
// (all embedMaxAttempts retries), then succeeds for everything after. Models a memory
// that genuinely cannot be embedded while its neighbours can — which is what
// "one memory's failure must not abort the batch" needs. A fail-once mock cannot express
// this any more: embedWithRetry recovers transient failures by design.
type failsFirstMemoryEmbedder struct {
	dim   int
	calls atomic.Int64
}

func (e *failsFirstMemoryEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (e *failsFirstMemoryEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	if e.calls.Add(1) <= int64(embedMaxAttempts) {
		return nil, fmt.Errorf("simulated permanent failure for the first memory")
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
	}
	return out, nil
}
func (e *failsFirstMemoryEmbedder) Model() string   { return "fails-first-memory" }
func (e *failsFirstMemoryEmbedder) Dimensions() int { return e.dim }

// alwaysFailsEmbedder fails every call — a dead embedder, not a blip. Distinct from
// failsFirstMemoryEmbedder, which lets later memories through.
type alwaysFailsEmbedder struct{ dim int }

func (alwaysFailsEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	return nil, fmt.Errorf("simulated permanent embed failure")
}
func (alwaysFailsEmbedder) EmbedBatch(_ context.Context, _ []string) ([][]float32, error) {
	return nil, fmt.Errorf("simulated permanent embed failure")
}
func (alwaysFailsEmbedder) Model() string     { return "always-fails" }
func (e alwaysFailsEmbedder) Dimensions() int { return e.dim }

// emptyVecEmbedder always succeeds but returns a zero-length vector — the shape a
// noop or degraded embedder can return without erroring. Used to test embedChunked's
// "skip this chunk, don't fabricate a row" and "nothing embedded, leave existing
// chunks alone" branches.
type emptyVecEmbedder struct{}

func (emptyVecEmbedder) Embed(_ context.Context, _ string) ([]float32, error) { return nil, nil }
func (emptyVecEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	return make([][]float32, len(texts)), nil
}
func (emptyVecEmbedder) Model() string   { return "empty-vec" }
func (emptyVecEmbedder) Dimensions() int { return 0 }

func TestEmbedAndStore_Chunked_AllEmptyVectorsLeavesExistingChunksAlone(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, emptyVecEmbedder{}, MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	require.NoError(t, ms.embedChunked(context.Background(), id, longTranscript(30), ""))

	assert.Zero(t, chunkRepo.replaceCalls, "every chunk embedding empty must skip ReplaceChunks entirely")
	assert.Zero(t, memRepo.embeddedID, "must not touch memories.embedding for a memory nothing was actually embedded for")
}

func TestEmbedChunked_ReplaceChunksError_IsReturned(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	chunkRepo.replaceErr = errors.New("simulated db failure")
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	err := ms.embedChunked(context.Background(), uuid.New(), "some content", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "simulated db failure")
	assert.Zero(t, memRepo.embeddedID, "a failed ReplaceChunks must not be followed by an embedding write")
}

// embedChunked writes memories.embedding as a stopgap (VectorSearch's read path hasn't been
// rewired onto memory_chunks yet — see the STOPGAP comment on embedChunked). This exercises
// the failure of that write.
func TestEmbedChunked_UpdateEmbeddingError_IsWrappedAndReturned(t *testing.T) {
	memRepo := &mockMemoryRepo{updateEmbeddingErr: errors.New("simulated db failure")}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	err := ms.embedChunked(context.Background(), id, "some content", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "update embedding")
	assert.Contains(t, err.Error(), "simulated db failure")
	// ReplaceChunks itself must still have succeeded — only the stopgap embedding write failed.
	got, listErr := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, listErr)
	assert.NotEmpty(t, got)
}

func TestBatchEmbed_Chunked_EmbedChunkedErrorLogsAndContinuesRatherThanAborting(t *testing.T) {
	ok := uuid.New()
	failing := uuid.New()
	memRepo := &mockMemoryRepo{
		needEmbedding: []domain.Memory{
			{ID: failing, Key: "k", Content: "content"},
			{ID: ok, Key: "k", Content: "content"},
		},
	}
	chunkRepo := newMockMemoryChunkRepo()
	// Fails every attempt for the first memory, succeeds after — see the mock's doc for
	// why "fails once" no longer expresses a memory that cannot be embedded.
	failer := &failsFirstMemoryEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, failer, MemoryWithChunkRepo(chunkRepo))

	n, err := svc.BatchEmbed(context.Background(), uuid.New())
	require.NoError(t, err, "one memory's embed failure must not fail the whole batch")
	assert.Equal(t, 1, n, "only the memory that embedded successfully is counted")

	gotFailing, listErr := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{failing})
	require.NoError(t, listErr)
	assert.Empty(t, gotFailing, "the failing memory must have no chunks written")

	gotOK, listErr := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{ok})
	require.NoError(t, listErr)
	assert.NotEmpty(t, gotOK)
}

func TestBackfillChunks_ListNotYetChunkedError_IsWrappedAndReturned(t *testing.T) {
	memRepo := &mockMemoryRepo{listNotYetChunkedErr: errors.New("simulated db failure")}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))

	n, err := svc.BackfillChunks(context.Background(), uuid.New(), 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backfill chunks: list")
	assert.Zero(t, n)
}

func TestBackfillChunks_EmbedChunkedError_SkipsThatMemoryButContinues(t *testing.T) {
	ok := uuid.New()
	failing := uuid.New()
	memRepo := &mockMemoryRepo{
		notYetChunked: []domain.Memory{
			{ID: failing, Key: "k", Content: "content"},
			{ID: ok, Key: "k", Content: "content"},
		},
	}
	chunkRepo := newMockMemoryChunkRepo()
	failer := &failsFirstMemoryEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, failer, MemoryWithChunkRepo(chunkRepo))

	n, err := svc.BackfillChunks(context.Background(), uuid.New(), 0)
	require.NoError(t, err, "one memory's embed failure must not fail the whole backfill pass")
	assert.Equal(t, 1, n)
}

func longTranscript(turns int) string {
	var b strings.Builder
	for i := 0; i < turns; i++ {
		fmt.Fprintf(&b, "User: this is turn %d of a transcript long enough to force multiple chunks in the test fixture.\n", i)
		fmt.Fprintf(&b, "Assistant: acknowledged turn %d, replying with enough padding text to matter for chunk sizing.\n", i)
	}
	return b.String()
}

func TestEmbedAndStore_Chunked_WritesMultipleChunksAndWatermarksModel(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	text := longTranscript(30) // well over defaultChunkSize
	ms.embedAndStore(id, text, "")

	got, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	require.Greater(t, len(got), 1, "a long transcript must produce more than one chunk")

	for i, c := range got {
		assert.Equal(t, "e5-small", c.EmbeddingModel, "chunk %d", i)
		assert.Equal(t, 384, c.EmbeddingDim, "chunk %d — must come from len(vec), not config", i)
		assert.NotEmpty(t, c.Embedding, "chunk %d embedding must be encoded", i)
	}

	// STOPGAP (until VectorSearch reads memory_chunks directly, see embedChunked's doc):
	// memories.embedding must still be populated — with the first chunk's vector — so the
	// memory stays visible to the legacy dense-search path and BatchEmbed doesn't re-select it.
	assert.Equal(t, id, memRepo.embeddedID)
	assert.Equal(t, "e5-small", memRepo.embeddedWithModel)
	assert.Equal(t, 384, memRepo.embeddedDim)
	assert.Len(t, memRepo.embeddedVec, 384)
}

func TestEmbedAndStore_Chunked_ReembedReplacesRatherThanAccumulates(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	ms.embedAndStore(id, longTranscript(30), "")
	first, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	firstCount := len(first)
	require.Greater(t, firstCount, 0)

	// Re-embed with much shorter content — a real re-embed after the memory's
	// content changed. Old chunks must be gone, not left alongside the new ones.
	ms.embedAndStore(id, "a short memory now", "")
	second, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	assert.Len(t, second, 1, "shorter re-embedded content must fully replace the old chunk set, not accumulate")
}

func TestEmbedAndStore_Chunked_PartialEmbedFailureNeverWritesPartialChunks(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	// Long enough to chunk into several pieces; fail EVERY attempt. Permanent, not
	// transient: embedWithRetry legitimately recovers a transient failure,
	// so a fail-once mock would exercise the retry path, not the abort path this test
	// is about. The property under test is unchanged — a memory that cannot be fully
	// embedded must leave no partial chunk set behind.
	failer := &alwaysFailsEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, failer, MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	ms.embedAndStore(id, longTranscript(30), "")

	assert.Equal(t, 0, chunkRepo.replaceCalls, "a failed embed call must abort before ReplaceChunks is ever called — no partial chunk set")
	got, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Zero(t, memRepo.embeddedID, "must not touch memories.embedding for a memory that failed to fully embed")
}

func TestBatchEmbed_Chunked_RoutesThroughChunkRepoAndWatermarks(t *testing.T) {
	id := uuid.New()
	memRepo := &mockMemoryRepo{
		needEmbedding: []domain.Memory{
			{ID: id, Key: "k", Content: longTranscript(30)},
		},
	}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))

	n, err := svc.BatchEmbed(context.Background(), uuid.New())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "BatchEmbed counts one memory embedded, regardless of its chunk count")

	got, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	assert.Greater(t, len(got), 1)
	assert.Equal(t, id, memRepo.embeddedID, "BatchEmbed's chunked path must write memories.embedding (stopgap) so this memory is not re-selected next run and stays visible to dense search")
}

// BackfillChunks selects independently of embedding_model — a memory already carrying the
// current model's watermark from the pre-chunking single-vector path (the normal state of
// every existing row before this feature ships) must still be picked up by ListNotYetChunked.
// This is the exact scenario BatchEmbed's own filter would silently skip.
func TestBackfillChunks_SelectsOnMissingChunksNotEmbeddingModel(t *testing.T) {
	id := uuid.New()
	memRepo := &mockMemoryRepo{
		notYetChunked: []domain.Memory{
			{ID: id, Key: "k", Content: longTranscript(30), EmbeddingModel: "e5-small"}, // already watermarked
		},
	}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384},
		MemoryWithChunkRepo(chunkRepo))

	n, err := svc.BackfillChunks(context.Background(), uuid.New(), 0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	got, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	assert.Greater(t, len(got), 1, "long content must still produce multiple chunks even though embedding_model already matched")
}

func TestBackfillChunks_NoopWithoutChunkRepo(t *testing.T) {
	memRepo := &mockMemoryRepo{
		notYetChunked: []domain.Memory{{ID: uuid.New(), Key: "k", Content: "x"}},
	}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 384})
	// no MemoryWithChunkRepo

	n, err := svc.BackfillChunks(context.Background(), uuid.New(), 0)
	require.NoError(t, err, "must be a no-op, not an error, matching BatchEmbed's noop-embedder convention")
	assert.Equal(t, 0, n)
}

func TestBackfillChunks_NoopWithNoopEmbedder(t *testing.T) {
	memRepo := &mockMemoryRepo{
		notYetChunked: []domain.Memory{{ID: uuid.New(), Key: "k", Content: "x"}},
	}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, nil, MemoryWithChunkRepo(chunkRepo)) // nil → noop embedder

	n, err := svc.BackfillChunks(context.Background(), uuid.New(), 0)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

// TestEmbedConcurrencyBound verifies that MemoryWithEmbedConcurrency caps how many
// embedAndStore calls run at once. Without a bound, a burst of memory writes fires one
// goroutine per write straight at the embedder — against a slow, CPU-bound backend (e.g.
// a self-hosted TEI server) that stampede exhausts the embedder's own concurrency limit,
// survivors queue, and the embed HTTP client's timeout trips before any response arrives.
func TestEmbedConcurrencyBound(t *testing.T) {
	repo := &mockMemoryRepo{}
	tracker := &concurrencyTrackingEmbedder{dim: 4, sleep: 20 * time.Millisecond}
	const limit = 2
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, tracker, MemoryWithEmbedConcurrency(limit))
	ms, ok := svc.(*memoryService)
	require.True(t, ok, "NewMemoryService must return *memoryService")

	const calls = 10
	var wg sync.WaitGroup
	wg.Add(calls)
	for i := 0; i < calls; i++ {
		go func() {
			defer wg.Done()
			ms.embedAndStore(uuid.New(), "some memory content", "")
		}()
	}
	wg.Wait()

	if got := tracker.calls.Load(); got != calls {
		t.Fatalf("expected all %d embed calls to complete, got %d", calls, got)
	}
	if got := tracker.maxInFlight.Load(); got > int64(limit) {
		t.Fatalf("observed max in-flight embeds = %d, want <= %d (concurrency limit)", got, limit)
	}
}

// TestEmbedConcurrencyUnboundedByDefault verifies that omitting MemoryWithEmbedConcurrency
// preserves today's behavior exactly: embeds run with no artificial serialization imposed
// by the new semaphore.
func TestEmbedConcurrencyUnboundedByDefault(t *testing.T) {
	repo := &mockMemoryRepo{}
	tracker := &concurrencyTrackingEmbedder{dim: 4, sleep: 30 * time.Millisecond}
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, tracker) // no MemoryWithEmbedConcurrency
	ms, ok := svc.(*memoryService)
	require.True(t, ok, "NewMemoryService must return *memoryService")

	const calls = 8
	var wg sync.WaitGroup
	wg.Add(calls)
	for i := 0; i < calls; i++ {
		go func() {
			defer wg.Done()
			ms.embedAndStore(uuid.New(), "some memory content", "")
		}()
	}
	wg.Wait()

	// Unbounded means every goroutine can be in flight at once; require strictly more
	// than the bounded test's limit above to prove no cap was introduced.
	if got := tracker.maxInFlight.Load(); got <= 2 {
		t.Fatalf("expected unbounded concurrency (observed max in-flight = %d), the semaphore must not gate when concurrency is unconfigured", got)
	}
}

// TestRecallEmbedConcurrencyBound is the regression guard: the recall
// query-embed call (RecallWithStats' vector-arm goroutine) previously ignored
// embedSem entirely, so EMBEDDING_CONCURRENCY bounded only embedAndStore and every
// concurrent recall fired its own unbounded embed call straight at the embedder.
// N concurrent recalls against a slow embedder must now observe the same
// EMBEDDING_CONCURRENCY cap embedAndStore already respected.
func TestRecallEmbedConcurrencyBound(t *testing.T) {
	repo := &mockMemoryRepo{}
	tracker := &concurrencyTrackingEmbedder{dim: 4, sleep: 20 * time.Millisecond}
	const limit = 2
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, tracker, MemoryWithEmbedConcurrency(limit))

	const calls = 10
	var wg sync.WaitGroup
	wg.Add(calls)
	for i := 0; i < calls; i++ {
		go func() {
			defer wg.Done()
			_, _, err := svc.Recall(context.Background(), domain.RecallOpts{
				Query:       "some recall query",
				WorkspaceID: uuid.New(),
				Limit:       10,
			})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	if got := tracker.calls.Load(); got != calls {
		t.Fatalf("expected all %d recall query embeds to complete, got %d", calls, got)
	}
	if got := tracker.maxInFlight.Load(); got > int64(limit) {
		t.Fatalf("observed max in-flight recall embeds = %d, want <= %d (concurrency limit)", got, limit)
	}
}

// TestRecallEmbedConcurrencyUnboundedByDefault mirrors TestEmbedConcurrencyUnboundedByDefault
// for the recall query-embed call site: omitting MemoryWithEmbedConcurrency must not impose
// any artificial serialization on concurrent recalls.
func TestRecallEmbedConcurrencyUnboundedByDefault(t *testing.T) {
	repo := &mockMemoryRepo{}
	tracker := &concurrencyTrackingEmbedder{dim: 4, sleep: 30 * time.Millisecond}
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, tracker) // no MemoryWithEmbedConcurrency

	const calls = 8
	var wg sync.WaitGroup
	wg.Add(calls)
	for i := 0; i < calls; i++ {
		go func() {
			defer wg.Done()
			_, _, err := svc.Recall(context.Background(), domain.RecallOpts{
				Query:       "some recall query",
				WorkspaceID: uuid.New(),
				Limit:       10,
			})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	if got := tracker.maxInFlight.Load(); got <= 2 {
		t.Fatalf("expected unbounded concurrency (observed max in-flight = %d), the semaphore must not gate when concurrency is unconfigured", got)
	}
}

// TestBatchEmbedConcurrencyBound verifies BatchEmbed also acquires embedSem (an internal ticket
// call site :1775) — it shares the budget with embedAndStore/RecallWithStats even though
// its own loop is sequential, so a manual backfill run concurrently with live write/recall
// traffic counts against the same cap instead of adding an unbounded extra caller.
func TestBatchEmbedConcurrencyBound(t *testing.T) {
	memories := make([]domain.Memory, 5)
	for i := range memories {
		memories[i] = domain.Memory{ID: uuid.New(), Key: "k", Content: "content"}
	}
	repo := &mockMemoryRepo{needEmbedding: memories}
	tracker := &concurrencyTrackingEmbedder{dim: 4, sleep: 5 * time.Millisecond}
	const limit = 2
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, tracker, MemoryWithEmbedConcurrency(limit))

	n, err := svc.BatchEmbed(context.Background(), uuid.New())
	require.NoError(t, err)
	assert.Equal(t, len(memories), n)
	if got := tracker.maxInFlight.Load(); got > int64(limit) {
		t.Fatalf("observed max in-flight batch embeds = %d, want <= %d (concurrency limit)", got, limit)
	}
}

// concurrencyTrackingEmbedder is a fake Embedder for concurrency tests. Embed sleeps to
// simulate a slow, CPU-bound embedding backend and atomically tracks the current and peak
// number of in-flight calls, plus a total completed-calls counter.
type concurrencyTrackingEmbedder struct {
	dim         int
	sleep       time.Duration
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	calls       atomic.Int64
}

func (e *concurrencyTrackingEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	cur := e.inFlight.Add(1)
	defer e.inFlight.Add(-1)
	for {
		peak := e.maxInFlight.Load()
		if cur <= peak || e.maxInFlight.CompareAndSwap(peak, cur) {
			break
		}
	}
	time.Sleep(e.sleep)
	e.calls.Add(1)
	return make([]float32, e.dim), nil
}

func (e *concurrencyTrackingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec, err := e.Embed(ctx, text)
		if err != nil {
			return nil, err
		}
		out[i] = vec
	}
	return out, nil
}

func (e *concurrencyTrackingEmbedder) Model() string   { return "concurrency-tracker" }
func (e *concurrencyTrackingEmbedder) Dimensions() int { return e.dim }

// countingBatchEmbedder records how many EmbedBatch round trips it served and how many
// texts each one carried — the quantity that actually caused an internal ticket.
type countingBatchEmbedder struct {
	dim         int
	batchCalls  atomic.Int64
	singleCalls atomic.Int64
	maxBatch    atomic.Int64
}

func (e *countingBatchEmbedder) Embed(_ context.Context, _ string) ([]float32, error) {
	e.singleCalls.Add(1)
	return make([]float32, e.dim), nil
}

func (e *countingBatchEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	e.batchCalls.Add(1)
	if n := int64(len(texts)); n > e.maxBatch.Load() {
		e.maxBatch.Store(n)
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
	}
	return out, nil
}
func (e *countingBatchEmbedder) Model() string   { return "counting-batch" }
func (e *countingBatchEmbedder) Dimensions() int { return e.dim }

// TestEmbedAndStore_Chunked_UsesOneBatchedCallNotOnePerChunk is the load half of
// Before the fix a memory of N chunks issued N sequential embedder calls
// inside one flat 30s budget, so under concurrent load the budget ran out mid-document
// (538 deadline failures at chunk 12-15 of 18-24) and the memory was lost entirely —
// silently, because the goroutine only logs.
//
// Asserting the call COUNT rather than a wall-clock timeout keeps this test fast and
// deterministic while pinning the mechanism that made the timeout reachable at all.
func TestEmbedAndStore_Chunked_UsesOneBatchedCallNotOnePerChunk(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	emb := &countingBatchEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, emb, MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	ms.embedAndStore(uuid.New(), longTranscript(30), "")

	stored, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{})
	require.NoError(t, err)
	_ = stored

	require.Greater(t, int(emb.maxBatch.Load()), 1, "test is meaningless unless the content actually chunked into several pieces")
	assert.Equal(t, int64(1), emb.batchCalls.Load(), "a multi-chunk memory must cost ONE batched round trip, not one per chunk")
	assert.Zero(t, emb.singleCalls.Load(), "the chunked path must not fall back to per-chunk Embed calls")
}

// transientThenOKEmbedder fails its first EmbedBatch and succeeds afterwards — the shape
// of a shared embedder briefly saturated by concurrent load.
type transientThenOKEmbedder struct {
	dim   int
	calls atomic.Int64
}

func (e *transientThenOKEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (e *transientThenOKEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	if e.calls.Add(1) == 1 {
		return nil, fmt.Errorf("simulated transient saturation")
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
	}
	return out, nil
}
func (e *transientThenOKEmbedder) Model() string   { return "transient-then-ok" }
func (e *transientThenOKEmbedder) Dimensions() int { return e.dim }

// TestEmbedAndStore_Chunked_TransientEmbedFailureIsRetried is the retry half of
// Before the fix there was no retry at all, so one blip against the shared
// embedder lost the memory permanently — the goroutine logged and exited, and nothing
// re-embeds it until someone runs reindex by hand. RED on the pre-fix code.
func TestEmbedAndStore_Chunked_TransientEmbedFailureIsRetried(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	emb := &transientThenOKEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, emb, MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	ms.embedAndStore(id, longTranscript(30), "")

	got, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	assert.NotEmpty(t, got, "a memory whose first embed attempt hit a transient failure must still end up embedded, not silently lost")
	assert.Equal(t, id, memRepo.embeddedID, "the stopgap embedding write must still happen after a retried success")
}

func TestEmbedBudget_ScalesWithRoundTripsAndIsCapped(t *testing.T) {
	// One round trip (<=32 chunks) gets the per-call budget times the retry allowance.
	assert.Equal(t, embedBudgetPerCall*embedMaxAttempts, embedBudget(1))
	assert.Equal(t, embedBudgetPerCall*embedMaxAttempts, embedBudget(embedBatchSize))

	// A second round trip must buy more budget — the pre-fix bug was precisely that it
	// did not, making the flat budget a hidden cap on document length.
	assert.Greater(t, embedBudget(embedBatchSize+1), embedBudget(embedBatchSize))

	// Never unbounded: a pathological document must not pin a goroutine forever.
	assert.Equal(t, embedBudgetCap, embedBudget(100000))

	// Defensive: a zero/negative chunk count still yields a usable budget.
	assert.Equal(t, embedBudget(1), embedBudget(0))
}

// fkViolationChunkRepo fails ReplaceChunks with a Postgres FK violation — the shape of
// "the memory row was deleted while this goroutine was still embedding it".
type fkViolationChunkRepo struct {
	*mockMemoryChunkRepo
}

func (r *fkViolationChunkRepo) ReplaceChunks(_ context.Context, _ uuid.UUID, _ []domain.MemoryChunk) error {
	return &pq.Error{Code: "23503", Constraint: "memory_chunks_memory_id_fkey"}
}

// TestEmbedAndStore_Chunked_ForeignKeyViolationIsNotAnEmbedFailure pins the distinction
// that kept the real errors hidden: 34 FK races appeared alongside 538 genuine deadline
// failures in the window, and counting the races as embedding failures is what
// makes the counter useless for alerting.
func TestEmbedAndStore_Chunked_ForeignKeyViolationIsNotAnEmbedFailure(t *testing.T) {
	before := testutilCounterValue(t, "store")

	memRepo := &mockMemoryRepo{}
	chunkRepo := &fkViolationChunkRepo{mockMemoryChunkRepo: newMockMemoryChunkRepo()}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, &switchModelEmbedder{model: "e5-small", dim: 4},
		MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	ms.embedAndStore(uuid.New(), longTranscript(30), "")

	assert.Equal(t, before, testutilCounterValue(t, "store"),
		"a memory deleted mid-embed is a race with the deleter, not an embedding failure — counting it masks the real ones")
}

// TestEmbedAndStore_Chunked_EmbedFailureIncrementsCounter is the positive half of the
// chunked path's failure accounting, and it was the missing one: deleting the
// Inc() on the chunked branch left the whole suite green, because the only test touching
// that counter here asserts it does NOT move (the FK race). A negative assertion without
// its positive twin pins nothing — the counter can silently return to "declared and always
// zero", which is the state that let 538 real failures go unseen, and every one of those
// was on THIS path.
//
// The embedder must fail permanently: embedWithRetry survives a fail-once embedder by
// design, so a transient mock would exercise the retry and never reach the counter.
func TestEmbedAndStore_Chunked_EmbedFailureIncrementsCounter(t *testing.T) {
	before := testutilCounterValue(t, "store")

	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, alwaysFailsEmbedder{dim: 4},
		MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	ms.embedAndStore(uuid.New(), longTranscript(30), "")

	assert.Greater(t, testutilCounterValue(t, "store"), before,
		"a chunked-path embed failure must increment mesh_memory_embed_failures_total — this is the path all 538 failures in an internal ticket took, and its visibility is half the point of the fix")
	assert.Zero(t, chunkRepo.replaceCalls, "a failed embed must not write chunks")
}

// TestEmbedAndStore_Legacy_EmbedFailureIncrementsCounter covers the non-chunked path's
// failure accounting. Before this change mesh_memory_embed_failures_total was declared
// and never incremented anywhere, so a dead embedder read as "no failures".
func TestEmbedAndStore_Legacy_EmbedFailureIncrementsCounter(t *testing.T) {
	before := testutilCounterValue(t, "store")

	memRepo := &mockMemoryRepo{}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, alwaysFailsEmbedder{dim: 4})
	ms := svc.(*memoryService)

	ms.embedAndStore(uuid.New(), "short text, single vector path", "")

	assert.Greater(t, testutilCounterValue(t, "store"), before,
		"an embedder failure must be visible as a metric, not only as a log line")
}

// TestRecall_EmbedFailureIncrementsCounter is the recall-path sibling of the two
// EmbedFailureIncrementsCounter tests above — and it was the missing one:
// mesh_memory_embed_failures_total{op="recall"} has two call sites in RecallWithStats
// (memory_service.go, semaphore-wait and Embed() error) and neither had a test proving
// either one actually moves the counter. A Grafana alert was about to be built on top of
// a label nothing had ever verified fires.
func TestRecall_EmbedFailureIncrementsCounter(t *testing.T) {
	before := testutilCounterValue(t, "recall")

	repo := &mockMemoryRepo{
		fullTextSearchRankedFn: func(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ domain.MemorySearchFilter, _ int) ([]domain.ScoredMemory, error) {
			return nil, nil // bm25 arm succeeds with zero rows — isolates the failure to the embed call
		},
	}
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, alwaysFailsEmbedder{dim: 4})

	_, mode, err := svc.Recall(context.Background(), domain.RecallOpts{
		Query:       "a query the dense arm cannot embed",
		WorkspaceID: uuid.New(),
		Limit:       10,
	})

	require.NoError(t, err, "an embedder failure on recall must fail OPEN to bm25, not surface as an error")
	assert.Equal(t, domain.SearchModeBM25Only, mode, "the dense arm did not run — the served mode must say so")
	assert.Greater(t, testutilCounterValue(t, "recall"), before,
		"a recall-path embed failure must increment mesh_memory_embed_failures_total{op=\"recall\"} — this is the exact counter the Grafana alert watches")
}

// TestRecall_EmbedSemaphoreTimeoutIncrementsCounter covers the OTHER recall-path call
// site: a recall queued behind a full embedSem (PR #611) whose own context
// deadline expires before a slot frees. acquireEmbedSem returns ctx.Err() WITHOUT ever
// calling Embed — a distinct code path from the one above, and the one #611's fix
// actually introduced. Reuses concurrencyTrackingEmbedder (already used by the
// TestRecallEmbedConcurrencyBound family) rather than adding a third embedder mock.
func TestRecall_EmbedSemaphoreTimeoutIncrementsCounter(t *testing.T) {
	before := testutilCounterValue(t, "recall")

	repo := &mockMemoryRepo{}
	tracker := &concurrencyTrackingEmbedder{dim: 4, sleep: 200 * time.Millisecond}
	svc := NewMemoryService(repo, &mockMemoryEdgeRepo{}, tracker, MemoryWithEmbedConcurrency(1))

	// Occupy the single semaphore slot with a call that will not finish for 200ms.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = svc.Recall(context.Background(), domain.RecallOpts{
			Query: "occupies the only slot", WorkspaceID: uuid.New(), Limit: 10,
		})
	}()
	time.Sleep(20 * time.Millisecond) // let the goroutine above actually acquire the slot first

	// A second call whose deadline is far shorter than the slot-holder's remaining
	// sleep — it must time out WAITING for the semaphore, never reaching Embed at all.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, mode, err := svc.Recall(ctx, domain.RecallOpts{
		Query: "queued behind the slot", WorkspaceID: uuid.New(), Limit: 10,
	})
	wg.Wait()

	require.NoError(t, err, "a semaphore-queue timeout must fail OPEN to bm25, not surface as an error")
	assert.Equal(t, domain.SearchModeBM25Only, mode)
	assert.Greater(t, testutilCounterValue(t, "recall"), before,
		"a recall stuck behind a full embed semaphore past its own context deadline must increment mesh_memory_embed_failures_total{op=\"recall\"} — the PR #611 queue-timeout path, untested until now")
}

// ---------------------------------------------------------------------------
// B2 key+tags-per-chunk prefix fix (an internal ticket measurement, task e11fe15e)
// ---------------------------------------------------------------------------

// capturingPrefixEmbedder records every text handed to EmbedBatch/Embed, across calls,
// in call order — so a test can assert what was actually SENT to the embedder, not just
// what ended up stored.
type capturingPrefixEmbedder struct {
	mu    sync.Mutex
	dim   int
	calls [][]string
}

func (e *capturingPrefixEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	e.mu.Lock()
	e.calls = append(e.calls, []string{text})
	e.mu.Unlock()
	return make([]float32, e.dim), nil
}

func (e *capturingPrefixEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.calls = append(e.calls, append([]string(nil), texts...))
	e.mu.Unlock()
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = make([]float32, e.dim)
	}
	return out, nil
}

func (e *capturingPrefixEmbedder) Model() string   { return "capturing-model" }
func (e *capturingPrefixEmbedder) Dimensions() int { return e.dim }

// allTexts flattens every recorded call's texts into one slice, in call order.
func (e *capturingPrefixEmbedder) allTexts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, c := range e.calls {
		out = append(out, c...)
	}
	return out
}

// TestEmbedChunked_KeyTagsPrefix_PresentInEveryChunk is AC1 of the B2 fix (task
// e11fe15e, measurement closed): before this fix, `key + " " + content +
// " " + tags` was built as ONE composite string and THAT was chunked — so the key
// survived only in chunk 0 and tags only in the last chunk. On a multi-chunk memory,
// ~94% of chunks were searchable without the memory's own key. B2 chunks content alone
// and prepends the key+tags prefix to every chunk's embedded text, so the prefix must
// appear in the text sent to the embedder for EVERY chunk, not just the first.
//
// Mutation check (AC3): reverting `texts[i] = prefix + p.Text` back to `texts[i] =
// p.Text` (or reintroducing it only for i==0 — the pre-fix/B1 shape) reds this test on
// every chunk index >= 1, verified by hand. That is what makes this a regression test
// for the fix rather than a restatement of it.
func TestEmbedChunked_KeyTagsPrefix_PresentInEveryChunk(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	embedder := &capturingPrefixEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, embedder, MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	content := longTranscript(30) // well over defaultChunkSize, forces multiple chunks
	key := "keytags-prefix-marker-9f3a"
	tags := []string{"tag-alpha", "tag-beta"}
	prefix := key + " " + strings.Join(tags, " ") + " "

	require.NoError(t, ms.embedChunked(context.Background(), id, content, prefix))

	texts := embedder.allTexts()
	require.Greater(t, len(texts), 1, "fixture must actually produce multiple chunks or this test proves nothing")

	for i, text := range texts {
		assert.True(t, strings.HasPrefix(text, prefix),
			"chunk %d's embedded text must start with the key+tags prefix — got a text that does not, meaning this chunk would be unsearchable by its own memory's key", i)
	}
}

// longCyrillicText returns long, plain (no speaker-turn markers) Cyrillic text so
// chunkText falls back to slidingWindow — the path that computes ChunkStart/ChunkEnd
// via runeOffsetToByteOffset. Cyrillic characters are 2 bytes in UTF-8, so an offset
// bug (rune offsets stored as-is, or offsets computed against prefix+content instead
// of content alone) is invisible on an ASCII-only fixture, where rune and byte offsets
// coincide, and only surfaces once multi-byte runes precede the offset in question.
func longCyrillicText(repeats int) string {
	const para = "это тестовый текст для проверки чанкования не-ASCII содержимого. "
	return strings.Repeat(para, repeats)
}

// TestEmbedChunked_NonASCIIContent_ByteOffsetsMatchContentSlices is AC2 of the B2 fix
// (task e11fe15e): chunk_start/chunk_end must remain BYTE offsets into content alone
// (ADR-0002) and stay internally consistent — in particular the last chunk must reach
// content's end — now that chunking runs on content alone instead of the composite
// key+content+tags string. This is deliberately a non-ASCII fixture: on ASCII content,
// rune and byte offsets are numerically identical, so a bug that stores rune offsets,
// or computes offsets against prefix+content instead of content, would pass silently.
func TestEmbedChunked_NonASCIIContent_ByteOffsetsMatchContentSlices(t *testing.T) {
	memRepo := &mockMemoryRepo{}
	chunkRepo := newMockMemoryChunkRepo()
	embedder := &capturingPrefixEmbedder{dim: 4}
	svc := NewMemoryService(memRepo, &mockMemoryEdgeRepo{}, embedder, MemoryWithChunkRepo(chunkRepo))
	ms := svc.(*memoryService)

	id := uuid.New()
	content := longCyrillicText(40) // over defaultChunkSize runes, multi-byte throughout
	prefix := "somekey some-tag some-other-tag "

	require.NoError(t, ms.embedChunked(context.Background(), id, content, prefix))

	got, err := chunkRepo.ListByMemoryIDs(context.Background(), []uuid.UUID{id})
	require.NoError(t, err)
	require.Greater(t, len(got), 1, "fixture must actually produce multiple chunks or this test proves nothing")

	sort.Slice(got, func(i, j int) bool { return got[i].ChunkIdx < got[j].ChunkIdx })

	// Ground truth: the same chunk boundaries chunkText computed (rune offsets),
	// converted to byte offsets the same way embedChunked does.
	pieces := chunkText(content, defaultChunkSize, defaultChunkOverlap)
	require.Equal(t, len(pieces), len(got), "one stored chunk per chunkText piece")

	contentBytes := []byte(content)
	require.NotEqual(t, len([]rune(content)), len(contentBytes),
		"fixture must contain multi-byte runes, or this test cannot distinguish a byte-offset bug from a rune-offset bug")

	for i, c := range got {
		require.LessOrEqual(t, c.ChunkEnd, len(contentBytes), "chunk %d: chunk_end must not exceed content's byte length", i)
		slice := string(contentBytes[c.ChunkStart:c.ChunkEnd])
		assert.Equal(t, pieces[i].Text, slice,
			"chunk %d: byte-slicing content[chunk_start:chunk_end] must reproduce chunkText's piece verbatim — a wrong offset (rune-as-byte, or an offset into prefix+content instead of content) corrupts this slice", i)
	}

	assert.Equal(t, 0, got[0].ChunkStart, "first chunk must start at content's beginning")
	assert.Equal(t, len(contentBytes), got[len(got)-1].ChunkEnd, "last chunk must reach content's end")
}

func TestIsForeignKeyViolation(t *testing.T) {
	assert.True(t, isForeignKeyViolation(&pq.Error{Code: "23503"}))
	assert.True(t, isForeignKeyViolation(fmt.Errorf("wrapped: %w", &pq.Error{Code: "23503"})))
	assert.False(t, isForeignKeyViolation(&pq.Error{Code: "23505"}), "unique violation is not an FK race")
	assert.False(t, isForeignKeyViolation(fmt.Errorf("plain error")))
	assert.False(t, isForeignKeyViolation(nil))
}

// testutilCounterValue reads the current value of mesh_memory_embed_failures_total{op=...}.
func testutilCounterValue(t *testing.T, op string) float64 {
	t.Helper()
	m := &dto.Metric{}
	c, err := pkgmetrics.MemoryEmbedFailuresTotal.GetMetricWithLabelValues(op)
	require.NoError(t, err)
	require.NoError(t, c.Write(m))
	return m.GetCounter().GetValue()
}

func (r *mockTaskRepo) AcquireCheckout(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time, domain.CheckoutScope) (*domain.CheckoutLease, error) {
	return nil, nil
}
func (r *mockTaskRepo) CompareReleaseCheckout(context.Context, uuid.UUID, domain.CheckoutExpectation) (*domain.CheckoutLease, error) {
	return nil, nil
}
func (r *mockTaskRepo) ExtendScopedCheckout(context.Context, uuid.UUID, domain.CheckoutExpectation, time.Time) (*domain.CheckoutLease, error) {
	return nil, nil
}
