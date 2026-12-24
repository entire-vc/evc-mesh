package service

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextCacheService_NilSafe(t *testing.T) {
	var nilCache *ContextCacheService
	id := uuid.New()
	got, ok := nilCache.Get(context.Background(), id)
	assert.False(t, ok)
	assert.Nil(t, got)
	nilCache.Set(context.Background(), id, []byte("x"))
	nilCache.Invalidate(context.Background(), id)
}

func TestContextCacheService_HitMissAndRedisErrors(t *testing.T) {
	mr, err := miniredis.Run()
	require.NoError(t, err)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	cache := NewContextCacheService(rdb)
	ctx := context.Background()
	id := uuid.New()

	_, ok := cache.Get(ctx, id)
	assert.False(t, ok)

	cache.Set(ctx, id, []byte(`{"ok":true}`))
	got, ok := cache.Get(ctx, id)
	assert.True(t, ok)
	assert.Equal(t, []byte(`{"ok":true}`), got)

	cache.Invalidate(ctx, id)
	_, ok = cache.Get(ctx, id)
	assert.False(t, ok)

	// Closing miniredis surfaces non-redis.Nil transport errors on Get/Set/Invalidate.
	mr.Close()
	_, ok = cache.Get(ctx, id)
	assert.False(t, ok)
	cache.Set(ctx, id, []byte("x"))
	cache.Invalidate(ctx, id)
}
