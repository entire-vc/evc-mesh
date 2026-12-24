package reconciler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

func ptrInt64(v int64) *int64 { return &v }

func TestHammingDistance(t *testing.T) {
	tests := []struct {
		name string
		a, b int64
		want int
	}{
		{"identical", 0, 0, 0},
		{"identical nonzero", 0x0F0F0F0F, 0x0F0F0F0F, 0},
		{"one bit", 0b0000, 0b0001, 1},
		{"two bits", 0b0000, 0b0011, 2},
		{"all bits low nibble", 0b0000, 0b1111, 4},
		{"negative xor high bit", -1, 0, 64},
		{"mixed", 0b1010, 0b0101, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hammingDistance(tc.a, tc.b); got != tc.want {
				t.Fatalf("hammingDistance(%d, %d) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestSameKeyPrefix(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		n    int
		want bool
	}{
		{"same two colon segments", "episode:gary:2026-07-04", "episode:gary:2026-07-05", 2, true},
		{"differ at second segment", "episode:gary:x", "episode:liam:y", 2, false},
		{"differ at first segment", "fact:gary:x", "episode:gary:y", 2, false},
		{"slash separator normalized", "episode/gary/a", "episode:gary:b", 2, true},
		{"mixed separators", "episode/gary:a", "episode:gary/b", 2, true},
		{"too few segments a", "episode", "episode:gary:z", 2, false},
		{"too few segments b", "episode:gary:z", "episode", 2, false},
		{"n=1 same", "episode:a", "episode:b", 1, true},
		{"n=1 differ", "fact:a", "episode:b", 1, false},
		{"empty keys", "", "", 2, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameKeyPrefix(tc.a, tc.b, tc.n); got != tc.want {
				t.Fatalf("sameKeyPrefix(%q, %q, %d) = %v, want %v", tc.a, tc.b, tc.n, got, tc.want)
			}
		})
	}
}

func TestTagOverlapRatio(t *testing.T) {
	tests := []struct {
		name string
		a, b []string
		want float64
	}{
		{"empty a", nil, []string{"x"}, 0},
		{"empty b", []string{"x"}, nil, 0},
		{"both empty", nil, nil, 0},
		{"full overlap same size", []string{"x", "y"}, []string{"x", "y"}, 1.0},
		{"no overlap", []string{"x", "y"}, []string{"a", "b"}, 0.0},
		{"half overlap", []string{"x", "y"}, []string{"x", "z"}, 0.5},
		{"smaller-set denominator", []string{"x"}, []string{"x", "y", "z"}, 1.0},
		{"partial with unequal sizes", []string{"x", "y", "z"}, []string{"x", "y"}, 1.0},
		{"one of three matches larger", []string{"x", "y", "z"}, []string{"x", "q", "r", "s"}, 1.0 / 3.0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tagOverlapRatio(tc.a, tc.b)
			if got != tc.want {
				t.Fatalf("tagOverlapRatio(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestComputeConfidence(t *testing.T) {
	base := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)

	// Helper to build a memory with the fields the confidence engine reads.
	mem := func(key string, tags []string, simhash *int64, created time.Time) domain.Memory {
		return domain.Memory{
			ID:             uuid.New(),
			Key:            key,
			Tags:           pq.StringArray(tags),
			ContentSimhash: simhash,
			CreatedAt:      created,
		}
	}

	tests := []struct {
		name        string
		older       domain.Memory
		newer       domain.Memory
		want        float64
		wantAtLeast bool // if true, assert got >= want (for capped/combined cases)
	}{
		{
			name:  "no signals",
			older: mem("a:b:c", []string{"p"}, nil, base),
			newer: mem("x:y:z", []string{"q"}, nil, base),
			want:  0.0,
		},
		{
			name:  "only key prefix",
			older: mem("episode:gary:1", []string{"p"}, nil, base),
			newer: mem("episode:gary:2", []string{"q"}, nil, base),
			want:  0.3,
		},
		{
			name:  "only tag overlap",
			older: mem("a:b:1", []string{"x", "y"}, nil, base),
			newer: mem("c:d:2", []string{"x", "y"}, nil, base),
			want:  0.2,
		},
		{
			name:  "only simhash close",
			older: mem("a:b:1", []string{"p"}, ptrInt64(0b0000), base),
			newer: mem("c:d:2", []string{"q"}, ptrInt64(0b0011), base), // 2 bits apart, <= 10
			want:  0.3,
		},
		{
			name:  "simhash too far no credit",
			older: mem("a:b:1", []string{"p"}, ptrInt64(0), base),
			newer: mem("c:d:2", []string{"q"}, ptrInt64(0x7FF), base), // 11 bits set, > 10
			want:  0.0,
		},
		{
			name:  "nil simhash no credit",
			older: mem("a:b:1", []string{"p"}, nil, base),
			newer: mem("c:d:2", []string{"q"}, ptrInt64(0), base),
			want:  0.0,
		},
		{
			name:  "only recency (>1h newer)",
			older: mem("a:b:1", []string{"p"}, nil, base),
			newer: mem("c:d:2", []string{"q"}, nil, base.Add(2*time.Hour)),
			want:  0.2,
		},
		{
			name:  "recency exactly 1h no credit",
			older: mem("a:b:1", []string{"p"}, nil, base),
			newer: mem("c:d:2", []string{"q"}, nil, base.Add(time.Hour)),
			want:  0.0,
		},
		{
			name:  "same timestamp no recency credit",
			older: mem("a:b:1", []string{"p"}, nil, base),
			newer: mem("c:d:2", []string{"q"}, nil, base),
			want:  0.0,
		},
		{
			name:  "key + tags",
			older: mem("episode:gary:1", []string{"x", "y"}, nil, base),
			newer: mem("episode:gary:2", []string{"x", "y"}, nil, base),
			want:  0.5,
		},
		{
			name:  "all four signals capped at 1.0",
			older: mem("episode:gary:1", []string{"x", "y"}, ptrInt64(0b0000), base),
			newer: mem("episode:gary:2", []string{"x", "y"}, ptrInt64(0b0001), base.Add(2*time.Hour)),
			want:  1.0, // sum of all four components equals one point zero
		},
		{
			name:  "key + simhash + recency = 0.8",
			older: mem("episode:gary:1", []string{"p"}, ptrInt64(0), base),
			newer: mem("episode:gary:2", []string{"q"}, ptrInt64(0b1), base.Add(2*time.Hour)),
			want:  0.8, // key prefix plus simhash plus recency components
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeConfidence(tc.older, tc.newer)
			if tc.wantAtLeast {
				if got < tc.want {
					t.Fatalf("computeConfidence = %v, want >= %v", got, tc.want)
				}
				return
			}
			// Float comparison with small epsilon for additive cases.
			if diff := got - tc.want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("computeConfidence = %v, want %v", got, tc.want)
			}
		})
	}
}

type fakeRecMemRepo struct {
	repository.MemoryRepository
	expireN      int64
	expireErr    error
	staleN       int64
	staleErr     error
	reviewNeeded []domain.Memory
	findNewerErr error
	createdSince []domain.Memory
	vecResults   []domain.ScoredMemory
	vecErr       error
	setStatusErr error
}

func (f *fakeRecMemRepo) ExpireByValidUntil(context.Context) (int64, error) {
	return f.expireN, f.expireErr
}
func (f *fakeRecMemRepo) MarkStaleByAge(context.Context, time.Time, time.Duration) (int64, error) {
	return f.staleN, f.staleErr
}
func (f *fakeRecMemRepo) ListReviewNeeded(context.Context, int) ([]domain.Memory, error) {
	return f.reviewNeeded, nil
}
func (f *fakeRecMemRepo) FindNewerMatch(context.Context, uuid.UUID, string, *int64, string, uuid.UUID, time.Time) (*domain.Memory, error) {
	return nil, f.findNewerErr
}
func (f *fakeRecMemRepo) ListCreatedSince(context.Context, time.Time, int) ([]domain.Memory, error) {
	return f.createdSince, nil
}
func (f *fakeRecMemRepo) VectorSearch(context.Context, []float32, uuid.UUID, *uuid.UUID, domain.MemorySearchFilter, int) ([]domain.ScoredMemory, error) {
	return f.vecResults, f.vecErr
}
func (f *fakeRecMemRepo) SetMemoryStatus(context.Context, uuid.UUID, domain.MemoryStatus, *uuid.UUID) error {
	return f.setStatusErr
}

type fakeRecEdgeRepo struct {
	repository.MemoryEdgeRepository
}

func (f *fakeRecEdgeRepo) UpsertEdge(context.Context, *domain.MemoryEdge) error { return nil }

type fakeRecEmbedder struct {
	vecs [][]float32
	err  error
}

func (f *fakeRecEmbedder) Embed(context.Context, string) ([]float32, error) { return nil, nil }
func (f *fakeRecEmbedder) EmbedBatch(context.Context, []string) ([][]float32, error) {
	return f.vecs, f.err
}
func (f *fakeRecEmbedder) Model() string   { return "test-model" }
func (f *fakeRecEmbedder) Dimensions() int { return 3 }

func TestMemoryReconciler_LogsLifecycleAndErrors(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ctx := context.Background()
	ws := uuid.New()
	now := time.Now().UTC()

	// 1. Monitor counts + linker supersede & review_needed.
	older := domain.Memory{
		ID: uuid.New(), WorkspaceID: ws, Key: "k:1:old", Tags: pq.StringArray{"a"},
		Status: domain.MemoryStatusActive, CreatedAt: now.Add(-2 * time.Hour),
	}
	newer := domain.Memory{
		ID: uuid.New(), WorkspaceID: ws, Key: "k:1:new", Tags: pq.StringArray{"a"},
		Status: domain.MemoryStatusActive, CreatedAt: now,
	}
	lowConf := domain.Memory{
		ID: uuid.New(), WorkspaceID: ws, Key: "other:key", Tags: pq.StringArray{"b"},
		Status: domain.MemoryStatusActive, CreatedAt: now.Add(-10 * time.Minute),
	}
	memRepo := &fakeRecMemRepo{
		expireN: 2, staleN: 3,
		createdSince: []domain.Memory{newer},
		vecResults: []domain.ScoredMemory{
			{Memory: older, Score: 0.95},
			{Memory: lowConf, Score: 0.90},
		},
	}
	rec := New(memRepo, &fakeRecEdgeRepo{}, &fakeRecEmbedder{vecs: [][]float32{{1, 0, 0}}}, Config{})
	require.NoError(t, rec.Run(ctx))

	out := buf.String()
	assert.Contains(t, out, "reconciler expired memories")
	assert.Contains(t, out, "reconciler marked memories stale")
	assert.Contains(t, out, "reconciler superseded memory")
	assert.Contains(t, out, "reconciler marked memory review_needed")

	// 2. Monitor error + linker embed error.
	buf.Reset()
	errRepo := &fakeRecMemRepo{expireErr: errors.New("expire boom"), createdSince: []domain.Memory{newer}}
	recErr := New(errRepo, &fakeRecEdgeRepo{}, &fakeRecEmbedder{err: errors.New("embed boom")}, Config{})
	require.NoError(t, recErr.Run(ctx))
	assert.Contains(t, buf.String(), "reconciler monitor phase error")
	assert.Contains(t, buf.String(), "reconciler linker phase error")

	// 3. Review triage error + summary.
	buf.Reset()
	triageRepo := &fakeRecMemRepo{reviewNeeded: []domain.Memory{older}, findNewerErr: errors.New("triage boom")}
	recTriage := New(triageRepo, &fakeRecEdgeRepo{}, nil, Config{})
	stats, err := recTriage.RunReviewTriage(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Errored)
	assert.Contains(t, buf.String(), "reconciler review-triage error")
	assert.Contains(t, buf.String(), "reconciler review-triage complete")

	// 4. processMemory error + decide pair error.
	buf.Reset()
	vecErrRepo := &fakeRecMemRepo{createdSince: []domain.Memory{newer}, vecErr: errors.New("vec boom")}
	recVecErr := New(vecErrRepo, &fakeRecEdgeRepo{}, &fakeRecEmbedder{vecs: [][]float32{{1, 0, 0}}}, Config{})
	require.NoError(t, recVecErr.Run(ctx))
	assert.Contains(t, buf.String(), "reconciler process memory error")

	buf.Reset()
	decideErrRepo := &fakeRecMemRepo{
		createdSince: []domain.Memory{newer},
		vecResults:   []domain.ScoredMemory{{Memory: lowConf, Score: 0.90}},
		setStatusErr: errors.New("status boom"),
	}
	recDecideErr := New(decideErrRepo, &fakeRecEdgeRepo{}, &fakeRecEmbedder{vecs: [][]float32{{1, 0, 0}}}, Config{})
	require.NoError(t, recDecideErr.Run(ctx))
	assert.Contains(t, buf.String(), "reconciler decide pair error")
}
