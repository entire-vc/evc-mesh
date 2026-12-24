package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

func TestNamedResultArtifact_ImmutableEnvelopeAndIdentity_DB(t *testing.T) {
	f := newTypedOutcomeFixtureWithDB(t, namedResultTestDB(t))
	ctx := context.Background()
	repo := NewArtifactRepo(f.db)
	envelope := json.RawMessage(`{"mesh_named_result":{"version":1,"outcome":"approved","head_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","preview_ref":"https://preview.example/42","source_url":"https://decision.example/42"}}`)
	create := func(metadata json.RawMessage) *domain.Artifact {
		a := &domain.Artifact{ID: uuid.New(), TaskID: f.other, Name: "preview decision", ArtifactType: domain.ArtifactTypeData,
			MimeType: "text/plain", StorageKey: "test/" + uuid.NewString(), SizeBytes: 1, Metadata: metadata,
			UploadedBy: f.agent2, UploadedByType: domain.UploaderTypeAgent, CreatedAt: time.Now().UTC()}
		require.NoError(t, repo.Create(ctx, a))
		return a
	}
	a := create(envelope)
	for name, metadata := range map[string]json.RawMessage{
		"remove": json.RawMessage(`{}`), "null": json.RawMessage(`{"mesh_named_result":null}`),
		"rewrite": json.RawMessage(`{"mesh_named_result":{"version":1,"outcome":"rejected"}}`),
	} {
		t.Run(name, func(t *testing.T) { require.Error(t, repo.UpdateMetadata(ctx, a.ID, metadata)) })
	}
	legacy := create(json.RawMessage(`{"legacy":true}`))
	require.Error(t, repo.UpdateMetadata(ctx, legacy.ID, envelope), "no retroactive named result")
	for _, change := range []string{"id=gen_random_uuid()", "task_id='" + f.task.String() + "'", "name='other'",
		"uploaded_by='" + f.agent.String() + "'", "uploaded_by_type='user'", "artifact_type='report'", "created_at=created_at+interval '1 second'"} {
		_, err := f.db.ExecContext(ctx, `UPDATE artifacts SET `+change+` WHERE id=$1`, a.ID)
		require.Error(t, err, change)
	}
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(envelope, &metadata))
	metadata["tr_public_url"], metadata["tr_published"] = "https://relay.example/file", true
	merged, err := json.Marshal(metadata)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateMetadata(ctx, a.ID, merged), "async TR enrichment remains supported")
	stored, err := repo.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(merged), string(stored.Metadata))
	t.Log("reserved envelope add/remove/rewrite and identity changes rejected; unrelated TR enrichment roundtrips")
}
