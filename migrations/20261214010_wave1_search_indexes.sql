-- +goose NO TRANSACTION
-- +goose Up
-- Expression btree indexes with text_pattern_ops for UUID-prefix lookups
-- (id::text LIKE '...') in TaskRepo.GetByShortID, TaskRepo.Search, and
-- MemoryRepo.FindByShortID. CONCURRENTLY avoids blocking writes on live tables.
--
-- Note: pg_trgm GIN indexes for substring ILIKE searches are omitted here
-- because CREATE EXTENSION pg_trgm may require elevated privileges depending
-- on the target PostgreSQL role; they belong in a dedicated follow-up if needed.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_tasks_id_text_pattern
    ON tasks ((id::text) text_pattern_ops);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_memories_id_text_pattern
    ON memories ((id::text) text_pattern_ops);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_memories_id_text_pattern;
DROP INDEX CONCURRENTLY IF EXISTS idx_tasks_id_text_pattern;
