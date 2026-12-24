//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// createTestTaskForComments inserts a task under a fresh workspace/project so
// comment-ordering tests don't share rows with other tests' threads.
func createTestTaskForComments(t *testing.T, taskRepo *TaskRepo, projID, statusID uuid.UUID) uuid.UUID {
	t.Helper()
	ctx := context.Background()

	task := &domain.Task{
		ID:            uuid.New(),
		ProjectID:     projID,
		StatusID:      statusID,
		Title:         "Comment order test task",
		AssigneeType:  domain.AssigneeTypeUnassigned,
		Priority:      domain.PriorityMedium,
		CustomFields:  json.RawMessage(`{}`),
		CreatedBy:     uuid.New(),
		CreatedByType: domain.ActorTypeUser,
		CreatedAt:     time.Now().UTC().Truncate(time.Microsecond),
		UpdatedAt:     time.Now().UTC().Truncate(time.Microsecond),
	}
	require.NoError(t, taskRepo.Create(ctx, task, nil))
	return task.ID
}

// createTestComment inserts a comment with an explicit created_at so ordering
// is deterministic regardless of how fast the test runs.
func createTestComment(t *testing.T, repo *CommentRepo, taskID uuid.UUID, body string, createdAt time.Time) uuid.UUID {
	t.Helper()
	c := &domain.Comment{
		ID:         uuid.New(),
		TaskID:     taskID,
		AuthorID:   uuid.New(),
		AuthorType: domain.ActorTypeUser,
		Body:       body,
		IsInternal: false,
		CreatedAt:  createdAt,
		UpdatedAt:  createdAt,
	}
	require.NoError(t, repo.Create(context.Background(), c))
	return c.ID
}

// TestCommentRepo_ListByTask_SortDir is the regression + negative-control test
// for D3 (task 4222c17d): comment_repo.go used to hardcode `ORDER BY
// c.created_at ASC` regardless of the sort_dir the handler already correctly
// bound from the query string — a syntactically valid, silently ignored
// parameter (the exact "vacuous green probe" class named in the task).
func TestCommentRepo_ListByTask_SortDir(t *testing.T) {
	db := testDB(t)
	_, proj, status := createTestProject(t, db)
	taskRepo := NewTaskRepo(db)
	commentRepo := NewCommentRepo(db)
	ctx := context.Background()

	taskID := createTestTaskForComments(t, taskRepo, proj.ID, status.ID)

	base := time.Now().UTC().Truncate(time.Microsecond)
	oldest := createTestComment(t, commentRepo, taskID, "oldest", base)
	middle := createTestComment(t, commentRepo, taskID, "middle", base.Add(time.Minute))
	newest := createTestComment(t, commentRepo, taskID, "newest", base.Add(2*time.Minute))

	t.Run("regression: unparameterized request stays created_at ASC (REST default must not move)", func(t *testing.T) {
		page, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{})
		require.NoError(t, err)
		require.Equal(t, 3, page.TotalCount)
		require.Len(t, page.Items, 3)
		assert.Equal(t, oldest, page.Items[0].ID, "default order: oldest first")
		assert.Equal(t, middle, page.Items[1].ID)
		assert.Equal(t, newest, page.Items[2].ID, "default order: newest last")
		assert.False(t, page.HasMore)
	})

	t.Run("explicit sort_dir=asc matches the default (documents the default rather than merely matching it)", func(t *testing.T) {
		page, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{SortDir: "asc"})
		require.NoError(t, err)
		require.Len(t, page.Items, 3)
		assert.Equal(t, oldest, page.Items[0].ID)
		assert.Equal(t, newest, page.Items[2].ID)
	})

	t.Run("sort_dir=desc is honored, not silently dropped", func(t *testing.T) {
		page, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{SortDir: "desc"})
		require.NoError(t, err)
		require.Equal(t, 3, page.TotalCount)
		require.Len(t, page.Items, 3)
		assert.Equal(t, newest, page.Items[0].ID, "sort_dir=desc: newest first")
		assert.Equal(t, middle, page.Items[1].ID)
		assert.Equal(t, oldest, page.Items[2].ID, "sort_dir=desc: oldest last")
	})

	t.Run("sort_dir=desc with page_size honors has_more and total_count together", func(t *testing.T) {
		page, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{SortDir: "desc", PageSize: 2})
		require.NoError(t, err)
		require.Equal(t, 3, page.TotalCount)
		require.Len(t, page.Items, 2)
		assert.True(t, page.HasMore)
		assert.Equal(t, newest, page.Items[0].ID)
		assert.Equal(t, middle, page.Items[1].ID, "page 1 of sort_dir=desc must NOT include the oldest comment")
	})
}

// TestCommentRepo_ListByTask_ManyComments_TailIsReachable is the negative
// control for the incident this task fixes: on a thread with more than
// DefaultPageSize comments, sort_dir=desc must be able to reach the true tail
// (the newest comment) — pre-fix, this request silently returned the SAME
// oldest-first page regardless of sort_dir, so this test would have failed
// against the unfixed repository with the newest comment absent from items.
func TestCommentRepo_ListByTask_ManyComments_TailIsReachable(t *testing.T) {
	db := testDB(t)
	_, proj, status := createTestProject(t, db)
	taskRepo := NewTaskRepo(db)
	commentRepo := NewCommentRepo(db)
	ctx := context.Background()

	taskID := createTestTaskForComments(t, taskRepo, proj.ID, status.ID)

	const total = pagination.DefaultPageSize + 5
	base := time.Now().UTC().Truncate(time.Microsecond)
	var newestID uuid.UUID
	for i := 0; i < total; i++ {
		id := createTestComment(t, commentRepo, taskID, "c", base.Add(time.Duration(i)*time.Second))
		if i == total-1 {
			newestID = id
		}
	}

	// Unparameterized (what a naive caller sends): oldest DefaultPageSize, tail unreachable.
	oldestPage, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{})
	require.NoError(t, err)
	require.Equal(t, total, oldestPage.TotalCount)
	require.Len(t, oldestPage.Items, pagination.DefaultPageSize)
	assert.True(t, oldestPage.HasMore)
	for _, c := range oldestPage.Items {
		assert.NotEqual(t, newestID, c.ID, "default request must not accidentally include the newest comment")
	}

	// sort_dir=desc must reach it.
	newestPage, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{SortDir: "desc"})
	require.NoError(t, err)
	require.Equal(t, total, newestPage.TotalCount)
	require.Len(t, newestPage.Items, pagination.DefaultPageSize)
	assert.True(t, newestPage.HasMore)
	require.NotEmpty(t, newestPage.Items)
	assert.Equal(t, newestID, newestPage.Items[0].ID, "sort_dir=desc page 1 must contain the newest comment first")
}

// TestCommentRepo_ListByTask_AuthorNameJSONShape is the regression + negative
// control: a system-authored comment's author_name CASE branch
// (commentEnrichedSelect in comment_repo.go) falls to its ELSE NULL arm, and
// domain.Comment.AuthorName used to carry `json:"author_name,omitempty"` — a
// nil *string is "empty" under Go's omitempty rule, so the key vanished from
// the response entirely instead of serializing as `"author_name":null` like
// every other unresolved branch of the same CASE. Pre-fix this test's first
// subtest fails on `_, ok := raw["author_name"]` (ok=false); post-fix the key
// is present with a JSON null value.
func TestCommentRepo_ListByTask_AuthorNameJSONShape(t *testing.T) {
	db := testDB(t)
	_, proj, status := createTestProject(t, db)
	taskRepo := NewTaskRepo(db)
	commentRepo := NewCommentRepo(db)
	ctx := context.Background()

	taskID := createTestTaskForComments(t, taskRepo, proj.ID, status.ID)

	t.Run("system-authored comment: author_name key present, value null", func(t *testing.T) {
		sysComment := &domain.Comment{
			ID:         uuid.New(),
			TaskID:     taskID,
			AuthorID:   uuid.Nil,
			AuthorType: domain.ActorTypeSystem,
			Body:       "🔓 Auto: system comment",
			IsInternal: false,
			CreatedAt:  time.Now().UTC().Truncate(time.Microsecond),
			UpdatedAt:  time.Now().UTC().Truncate(time.Microsecond),
		}
		require.NoError(t, commentRepo.Create(ctx, sysComment))

		fetched, err := commentRepo.GetByID(ctx, sysComment.ID)
		require.NoError(t, err)
		require.NotNil(t, fetched)
		assert.Nil(t, fetched.AuthorName, "Go-side value stays nil — only the JSON wire shape changes")

		b, err := json.Marshal(fetched)
		require.NoError(t, err)
		var raw map[string]interface{}
		require.NoError(t, json.Unmarshal(b, &raw))

		val, ok := raw["author_name"]
		assert.True(t, ok, "author_name key must be PRESENT in the JSON body, not omitted")
		assert.Nil(t, val, "author_name value must be JSON null for a system-authored comment")
	})

	t.Run("negative control: agent/user comment with a valid author still returns the real name", func(t *testing.T) {
		userID := createTestUser(t, db, "author-name-shape")
		var displayName string
		require.NoError(t, db.GetContext(ctx, &displayName, "SELECT display_name FROM users WHERE id = $1", userID))

		userComment := &domain.Comment{
			ID:         uuid.New(),
			TaskID:     taskID,
			AuthorID:   userID,
			AuthorType: domain.ActorTypeUser,
			Body:       "a real user comment",
			IsInternal: false,
			CreatedAt:  time.Now().UTC().Truncate(time.Microsecond),
			UpdatedAt:  time.Now().UTC().Truncate(time.Microsecond),
		}
		require.NoError(t, commentRepo.Create(ctx, userComment))

		fetched, err := commentRepo.GetByID(ctx, userComment.ID)
		require.NoError(t, err)
		require.NotNil(t, fetched)
		require.NotNil(t, fetched.AuthorName)
		assert.Equal(t, displayName, *fetched.AuthorName)

		b, err := json.Marshal(fetched)
		require.NoError(t, err)
		var raw map[string]interface{}
		require.NoError(t, json.Unmarshal(b, &raw))

		val, ok := raw["author_name"]
		assert.True(t, ok, "author_name key must be present")
		assert.Equal(t, displayName, val, "a valid author's real name must be untouched by the null-key fix")
	})
}

// TestCommentRepo_EnrichedAuthorName_AllAuthorTypes verifies that the LEFT JOIN
// implementation of commentEnrichedSelect preserves identical author_name
// resolution across every actor_type (agent, soft-deleted agent, user with/without
// display_name, extension with/without display_name, missing author, system)
// across GetByID, ListByTask, and ListReplies with zero row duplication.
func TestCommentRepo_EnrichedAuthorName_AllAuthorTypes(t *testing.T) {
	db := testDB(t)
	ws, proj, status := createTestProject(t, db)
	taskRepo := NewTaskRepo(db)
	agentRepo := NewAgentRepo(db)
	commentRepo := NewCommentRepo(db)
	ctx := context.Background()

	taskID := createTestTaskForComments(t, taskRepo, proj.ID, status.ID)
	base := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Live agent and soft-deleted agent.
	liveAgent := &domain.Agent{
		ID: uuid.New(), WorkspaceID: ws.ID, Name: "Live Comment Agent",
		Slug: "live-ca-" + uuid.NewString()[:8], AgentType: domain.AgentTypeCustom,
		Status: domain.AgentStatusOnline, APIKeyHash: "hash1", APIKeyPrefix: "pref1",
	}
	require.NoError(t, agentRepo.Create(ctx, liveAgent))

	deletedAgent := &domain.Agent{
		ID: uuid.New(), WorkspaceID: ws.ID, Name: "Deleted Comment Agent",
		Slug: "del-ca-" + uuid.NewString()[:8], AgentType: domain.AgentTypeCustom,
		Status: domain.AgentStatusOffline, APIKeyHash: "hash2", APIKeyPrefix: "pref2",
	}
	require.NoError(t, agentRepo.Create(ctx, deletedAgent))
	require.NoError(t, agentRepo.Delete(ctx, deletedAgent.ID))

	// 2. User with display_name, and user with empty display_name (falls back to email prefix).
	namedUserID := createTestUser(t, db, "named-author")
	var namedUserDisplay string
	require.NoError(t, db.GetContext(ctx, &namedUserDisplay, "SELECT display_name FROM users WHERE id = $1", namedUserID))

	blankUserID := createTestUser(t, db, "blank-author")
	blankEmail := "localpart-" + uuid.NewString()[:8] + "@example.test"
	_, err := db.ExecContext(ctx, "UPDATE users SET display_name = '', email = $1 WHERE id = $2", blankEmail, blankUserID)
	require.NoError(t, err)
	wantEmailPrefix := blankEmail[:len(blankEmail)-len("@example.test")]

	// 3. Extension actors: one with display_name, one with empty display_name (falls back to extension_id).
	extWithNameActor := uuid.New()
	extNoNameActor := uuid.New()
	var conn1, conn2 uuid.UUID
	require.NoError(t, db.GetContext(ctx, &conn1, `
		INSERT INTO integration_configs (workspace_id, provider, config, is_active)
		VALUES ($1, $2, '{}', true) RETURNING id`, ws.ID, "ext-a-"+uuid.NewString()[:8]))
	require.NoError(t, db.GetContext(ctx, &conn2, `
		INSERT INTO integration_configs (workspace_id, provider, config, is_active)
		VALUES ($1, $2, '{}', true) RETURNING id`, ws.ID, "ext-b-"+uuid.NewString()[:8]))
	_, err = db.ExecContext(ctx, `
		INSERT INTO extension_actors (connection_id, workspace_id, actor_id, extension_id, display_name, token_hash, capabilities)
		VALUES ($1, $2, $3, 'ext-named', 'Named Extension', $4, '{}'),
		       ($5, $2, $6, 'ext-fallback-id', '', $7, '{}')`,
		conn1, ws.ID, extWithNameActor, fmt.Sprintf("%064x", conn1[:8]),
		conn2, extNoNameActor, fmt.Sprintf("%064x", conn2[:8]),
	)
	require.NoError(t, err)

	strPtr := func(s string) *string { return &s }
	cases := []struct {
		name       string
		authorID   uuid.UUID
		authorType domain.ActorType
		wantName   *string
	}{
		{"live agent", liveAgent.ID, domain.ActorTypeAgent, strPtr("Live Comment Agent")},
		{"deleted agent -> nil", deletedAgent.ID, domain.ActorTypeAgent, nil},
		{"user with display_name", namedUserID, domain.ActorTypeUser, strPtr(namedUserDisplay)},
		{"user with blank display_name -> email prefix", blankUserID, domain.ActorTypeUser, strPtr(wantEmailPrefix)},
		{"missing user -> nil", uuid.New(), domain.ActorTypeUser, nil},
		{"extension with display_name", extWithNameActor, domain.ActorTypeExtension, strPtr("Named Extension")},
		{"extension with blank display_name -> extension_id", extNoNameActor, domain.ActorTypeExtension, strPtr("ext-fallback-id")},
		{"missing extension -> nil", uuid.New(), domain.ActorTypeExtension, nil},
		{"system -> nil", uuid.Nil, domain.ActorTypeSystem, nil},
	}

	var rootID uuid.UUID
	idsByCase := make(map[string]uuid.UUID, len(cases))
	for i, tc := range cases {
		var parentID *uuid.UUID
		if i > 0 {
			parentID = &rootID
		}
		c := &domain.Comment{
			ID:              uuid.New(),
			TaskID:          taskID,
			ParentCommentID: parentID,
			AuthorID:        tc.authorID,
			AuthorType:      tc.authorType,
			Body:            tc.name,
			CreatedAt:       base.Add(time.Duration(i) * time.Second),
			UpdatedAt:       base.Add(time.Duration(i) * time.Second),
		}
		require.NoError(t, commentRepo.Create(ctx, c))
		if i == 0 {
			rootID = c.ID
		}
		idsByCase[tc.name] = c.ID
	}

	// Verify GetByID for every case.
	for _, tc := range cases {
		got, gerr := commentRepo.GetByID(ctx, idsByCase[tc.name])
		require.NoError(t, gerr, tc.name)
		require.NotNil(t, got, tc.name)
		assert.Equal(t, tc.wantName, got.AuthorName, "GetByID: %s", tc.name)
	}

	// Verify ListByTask returns exact count (no join duplication) and matching names.
	page, err := commentRepo.ListByTask(ctx, taskID, repository.CommentFilter{}, pagination.Params{PageSize: 50})
	require.NoError(t, err)
	require.Equal(t, len(cases), page.TotalCount)
	require.Len(t, page.Items, len(cases))
	byID := make(map[uuid.UUID]domain.Comment, len(page.Items))
	for _, item := range page.Items {
		byID[item.ID] = item
	}
	for _, tc := range cases {
		assert.Equal(t, tc.wantName, byID[idsByCase[tc.name]].AuthorName, "ListByTask: %s", tc.name)
	}

	// Verify ListReplies returns exact count and matching names.
	replies, err := commentRepo.ListReplies(ctx, rootID)
	require.NoError(t, err)
	require.Len(t, replies, len(cases)-1)
	replyByID := make(map[uuid.UUID]domain.Comment, len(replies))
	for _, r := range replies {
		replyByID[r.ID] = r
	}
	for _, tc := range cases[1:] {
		assert.Equal(t, tc.wantName, replyByID[idsByCase[tc.name]].AuthorName, "ListReplies: %s", tc.name)
	}
}
