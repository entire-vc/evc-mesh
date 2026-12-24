package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// vcs_links.title is nullable (20260226021_create_vcs_links.sql). One row with
// title NULL must not break any reader built on vcsLinkSelectCols:
// ListByExternalID is not scoped to a workspace, so a single such row anywhere
// used to fail the GitLab webhook secondary sync for every tenant with the same
// (provider, link_type, external_id) — "converting NULL to string is
// unsupported".
func TestVCSLinkRepo_NullTitleRowIsReadable_DB(t *testing.T) {
	db := vcsLinkUpsertTestDB(t)
	ctx := context.Background()
	repo := NewVCSLinkRepo(db)
	// Two tasks in two workspaces: the webhook lookup crosses tenants.
	nullTask, titledTask := vcsLinkTestTask(t, db), vcsLinkTestTask(t, db)
	externalID := "null-title-" + uuid.New().String()[:8]

	nullID := uuid.New()
	_, err := db.ExecContext(ctx, `INSERT INTO vcs_links (id, task_id, provider, link_type, external_id, url, metadata)
		VALUES ($1, $2, 'gitlab', 'pr', $3, 'https://git.example/null-title/-/merge_requests/1', '{}')`,
		nullID, nullTask, externalID)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM vcs_links WHERE external_id = $1`, externalID)
	})
	var stored *string
	require.NoError(t, db.GetContext(ctx, &stored, `SELECT title FROM vcs_links WHERE id = $1`, nullID))
	require.Nil(t, stored, "precondition: the row really stores title NULL")

	titled := &domain.VCSLink{ID: uuid.New(), TaskID: titledTask, Provider: domain.VCSProviderGitLab, LinkType: domain.VCSLinkTypePR,
		ExternalID: externalID, URL: "https://git.example/titled/-/merge_requests/1", Title: "titled MR",
		Status: domain.VCSLinkStatusOpen, CreatedAt: time.Now()}
	_, err = repo.Upsert(ctx, titled)
	require.NoError(t, err)

	links, err := repo.ListByExternalID(ctx, domain.VCSProviderGitLab, domain.VCSLinkTypePR, externalID)
	require.NoError(t, err, "a title NULL row must not fail the cross-tenant webhook lookup")
	require.Len(t, links, 2)
	titles := map[uuid.UUID]string{}
	for _, l := range links {
		titles[l.ID] = l.Title
	}
	assert.Equal(t, map[uuid.UUID]string{nullID: "", titled.ID: "titled MR"}, titles)

	got, err := repo.GetByID(ctx, nullID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "", got.Title)

	byTask, err := repo.ListByTask(ctx, nullTask)
	require.NoError(t, err)
	require.Len(t, byTask, 1)
	assert.Equal(t, "", byTask[0].Title)

	// RETURNING shares the column list.
	patched, err := repo.MergeMetadata(ctx, nullTask, nullID, json.RawMessage(`{"role":"primary"}`))
	require.NoError(t, err)
	require.NotNil(t, patched)
	assert.Equal(t, "", patched.Title)
	assert.JSONEq(t, `{"role":"primary"}`, string(patched.Metadata))
}
