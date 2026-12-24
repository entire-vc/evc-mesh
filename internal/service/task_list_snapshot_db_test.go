package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

func TestTaskListSnapshot_SurvivesConcurrentChanges_DB(t *testing.T) {
	x := newTypedCommandFixture(t)
	ctx := context.Background()
	svc := NewTaskService(x.repo, postgres.NewTaskStatusRepo(x.f.db), nil, nil,
		WithTaskListRevisionRepo(postgres.NewTaskListRevisionRepo(x.f.db)))
	create := func(title string) {
		t.Helper()
		task := &domain.Task{ID: uuid.New(), ProjectID: x.f.projectID, StatusID: x.f.statusID,
			Title: title, AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityMedium,
			CreatedByType: domain.ActorTypeSystem}
		require.NoError(t, x.svc.Create(actorctx.WithActor(ctx, uuid.Nil, domain.ActorTypeSystem), task))
	}
	for _, title := range []string{"B", "C", "D"} {
		create(title)
	}
	bind := func(query string) pagination.Params {
		t.Helper()
		var pg pagination.Params
		c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/?"+query, http.NoBody), httptest.NewRecorder())
		require.NoError(t, c.Bind(&pg))
		return pg
	}
	read := func(query string) (*pagination.Page[domain.Task], string) {
		t.Helper()
		pg := bind(query)
		page, err := svc.List(ctx, x.f.projectID, repository.TaskFilter{}, pg)
		require.NoError(t, err)
		raw, err := json.Marshal(page)
		require.NoError(t, err)
		var envelope struct {
			NextCursor string `json:"next_cursor"`
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		return page, envelope.NextCursor
	}
	baseline, err := svc.List(ctx, x.f.projectID, repository.TaskFilter{}, pagination.Params{PageSize: 50})
	require.NoError(t, err)
	first, cursor := read("snapshot=true&page_size=2")
	require.NotEmpty(t, cursor, "first page must offer a stable continuation")
	require.Equal(t, 4, first.TotalCount)
	// Change a card already emitted so a live OFFSET walk would skip another;
	// delete an unseen card, and insert a new card. The original snapshot is stable.
	_, err = x.f.db.Exec(`UPDATE tasks SET updated_at=now()+interval '1 hour',title='changed' WHERE id=$1`, first.Items[0].ID)
	require.NoError(t, err)
	_, err = x.f.db.Exec(`DELETE FROM tasks WHERE id=$1`, baseline.Items[3].ID)
	require.NoError(t, err)
	create("new")
	second, next := read("snapshot=true&page_size=2&cursor=" + url.QueryEscape(cursor))
	require.Empty(t, next)
	require.Equal(t, 4, second.TotalCount)
	got := slices.Concat(first.Items, second.Items)
	require.JSONEq(t, taskListJSON(t, baseline.Items), taskListJSON(t, got), "no duplicate, omission, new card or changed payload during the walk")
	// Replaying a cursor returns the same page, including after a fresh service instance.
	replay, _ := read("page_size=2&cursor=" + url.QueryEscape(cursor))
	require.Equal(t, second.Items, replay.Items)
	svc = NewTaskService(x.repo, postgres.NewTaskStatusRepo(x.f.db), nil, nil,
		WithTaskListRevisionRepo(postgres.NewTaskListRevisionRepo(x.f.db)))
	restarted, _ := read("page_size=2&cursor=" + url.QueryEscape(cursor))
	require.JSONEq(t, taskListJSON(t, second.Items), taskListJSON(t, restarted.Items))
	// A compact consumer may emit fewer rows than an API page. Continuations
	// can start inside that page without changing the original page size.
	partial, remaining := read("page_size=2&cursor=" + url.QueryEscape(strings.Split(cursor, ":")[0]+":1"))
	require.JSONEq(t, taskListJSON(t, baseline.Items[1:3]), taskListJSON(t, partial.Items))
	require.NotEmpty(t, remaining)
	last, end := read("page_size=2&cursor=" + url.QueryEscape(remaining))
	require.JSONEq(t, taskListJSON(t, baseline.Items[3:]), taskListJSON(t, last.Items))
	require.Empty(t, end)

	// Neither knowing a cursor nor changing the filter can widen access.
	continuation := bind("page_size=2&cursor=" + url.QueryEscape(cursor))
	otherSort, otherSize := continuation, continuation
	otherSort.SortBy = "title"
	otherSize.PageSize = 3
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		project uuid.UUID
		filter  repository.TaskFilter
		pg      pagination.Params
	}{
		{"other_project", ctx, uuid.New(), repository.TaskFilter{}, continuation},
		{"other_actor", actorctx.WithActor(ctx, uuid.New(), domain.ActorTypeAgent), x.f.projectID, repository.TaskFilter{}, continuation},
		{"other_filter", ctx, x.f.projectID, repository.TaskFilter{Search: "changed"}, continuation},
		{"other_sort", ctx, x.f.projectID, repository.TaskFilter{}, otherSort},
		{"other_size", ctx, x.f.projectID, repository.TaskFilter{}, otherSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, queryErr := svc.List(tc.ctx, tc.project, tc.filter, tc.pg)
			var apiErr *apierror.Error
			require.ErrorAs(t, queryErr, &apiErr)
			require.Equal(t, 410, apiErr.Code)
		})
	}
	for _, bad := range []string{"bad", uuid.NewString() + ":-1", uuid.NewString() + ":999999999999999999999", strings.Split(cursor, ":")[0] + ":4"} {
		badPG := bind("page_size=2&cursor=" + url.QueryEscape(bad))
		_, queryErr := svc.List(ctx, x.f.projectID, repository.TaskFilter{}, badPG)
		var apiErr *apierror.Error
		require.ErrorAs(t, queryErr, &apiErr)
		require.Equal(t, 400, apiErr.Code)
	}
	_, err = x.f.db.Exec(`UPDATE task_list_snapshots SET expires_at=now()-interval '1 second' WHERE id=$1`, strings.Split(cursor, ":")[0])
	require.NoError(t, err)
	_, err = svc.List(ctx, x.f.projectID, repository.TaskFilter{}, continuation)
	var apiErr *apierror.Error
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, "task_list_snapshot_expired", apiErr.ErrorCode)

}

func taskListJSON(t *testing.T, items []domain.Task) string {
	t.Helper()
	raw, err := json.Marshal(items)
	require.NoError(t, err)
	return string(raw)
}
