package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// A caller-supplied cause is not proof of an atomic named-result delivery.
// Generic resolution must remain available for cancellation, but cannot turn
// an unresolved observer into a delivered approval without a server seal.
func TestNamedResultSeal_LegacyMetCannotDeliver_DB(t *testing.T) {
	f := resultParentFixture(t)
	declared := f.post(f.agent, "/wait", namedResultBody(f))
	require.Equal(t, http.StatusCreated, declared.Code, declared.Body.String())
	var response struct {
		Wait domain.TaskWait `json:"wait"`
	}
	require.NoError(t, json.Unmarshal(declared.Body.Bytes(), &response))
	before := f.counts(t)
	var workspaceID uuid.UUID
	require.NoError(t, f.db.Get(&workspaceID, `SELECT workspace_id FROM agents WHERE id=$1`, f.agent))
	waits := postgres.NewTaskWaitRepo(f.db)
	h := NewTypedOutcomeHandler(service.NewTypedOutcomeService(waits, postgres.NewTurnOutcomeRepo(f.db)), nil)
	f.e.POST("/api/v1/tasks/:task_id/waits/:wait_id/resolve", func(c echo.Context) error {
		c.Set(mw.ContextKeyAgentID, f.agent)
		c.Set(mw.ContextKeyAgentAuthWorkspaceID, workspaceID)
		return h.ResolveWait(c)
	})
	resolved := f.post(f.agent, "/waits/"+response.Wait.ID.String()+"/resolve", map[string]string{
		"resolution": "met", "cause": "approved observed in an earlier scan",
	})
	require.Equal(t, http.StatusBadRequest, resolved.Code, resolved.Body.String())
	stored, _, err := waits.GetForTask(t.Context(), f.task, response.Wait.ID)
	require.NoError(t, err)
	require.Nil(t, stored.ResolvedAt, "missing proof leaves the wait active")
	require.Nil(t, stored.Resolution)
	require.Equal(t, before, f.counts(t), "no new outcome or comment on refusal")
	t.Log("legacy result met/cause refused without a durable server seal; wait remains active")
}

func TestNamedResultSeal_HTTPInspectClaimAndRetry_DB(t *testing.T) {
	f := resultParentFixture(t)
	_, err := f.db.Exec(`UPDATE tasks SET assignee_id=$2,assignee_type='agent' WHERE id=$1`, f.task, f.agent)
	require.NoError(t, err)
	body := namedResultBody(f)
	body["session_id"] = "receiver-session"
	declared := f.post(f.agent, "/wait", body)
	require.Equal(t, http.StatusCreated, declared.Code, declared.Body.String())
	var response struct {
		Wait domain.TaskWait `json:"wait"`
	}
	require.NoError(t, json.Unmarshal(declared.Body.Bytes(), &response))
	var ws uuid.UUID
	require.NoError(t, f.db.Get(&ws, `SELECT workspace_id FROM agents WHERE id=$1`, f.agent))
	waits := postgres.NewTaskWaitRepo(f.db)
	h := NewTypedOutcomeHandler(service.NewTypedOutcomeService(waits, postgres.NewTurnOutcomeRepo(f.db)), nil)
	f.e.GET("/api/v1/tasks/:task_id/wait", h.GetActiveWait)
	f.e.POST("/api/v1/tasks/:task_id/waits/:wait_id/resolve", func(c echo.Context) error {
		c.Set(mw.ContextKeyAgentID, f.agent)
		c.Set(mw.ContextKeyAgentAuthWorkspaceID, ws)
		return h.ResolveWait(c)
	})
	binding, ok := response.Wait.NamedResultBinding()
	require.True(t, ok)
	metadata, err := json.Marshal(map[string]any{"mesh_named_result": map[string]any{
		"version": 1, "outcome": "approved", "head_sha": binding.ResultHeadSHA, "preview_ref": binding.ResultPreviewRef, "source_url": "https://decision.example/42"}})
	require.NoError(t, err)
	a := &domain.Artifact{ID: uuid.New(), TaskID: f.other, Name: binding.ResultName, ArtifactType: domain.ArtifactTypeData,
		MimeType: "text/plain", StorageKey: "test/" + uuid.NewString(), SizeBytes: 1, Metadata: metadata, UploadedBy: f.agent2, UploadedByType: domain.UploaderTypeAgent, CreatedAt: time.Now().UTC()}
	require.NoError(t, postgres.NewArtifactRepo(f.db).Create(t.Context(), a))
	inspect := func() domain.TaskWait {
		rec := httptest.NewRecorder()
		f.e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+f.task.String()+"/wait?wait_id="+response.Wait.ID.String(), http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var w domain.TaskWait
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &w))
		return w
	}
	observed := inspect()
	require.NotNil(t, observed.ResultSnapshot)
	require.Equal(t, "approved", observed.ResultSnapshot.Outcome)
	claim := domain.NamedResultClaim{Version: 1, IntentID: uuid.New(), ExpectedRevision: observed.ResultSnapshot.Revision, ReceiverSessionID: response.Wait.SessionID, Binding: binding}
	resolvePath := "/waits/" + response.Wait.ID.String() + "/resolve"
	// Reserved proof fields are strict, including explicit null and fields
	// that would otherwise be silently dropped by a permissive JSON decoder.
	claimJSON, err := json.Marshal(claim)
	require.NoError(t, err)
	var missingSession map[string]any
	require.NoError(t, json.Unmarshal(claimJSON, &missingSession))
	delete(missingSession, "receiver_session_id")
	for _, badClaim := range []any{nil, map[string]any{"version": 1, "unknown": "ignored?"}, missingSession} {
		rec := f.post(f.agent, resolvePath, map[string]any{"resolution": "met", "cause": "claim", "result_claim": badClaim})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}
	request := map[string]any{"resolution": "met", "cause": "named result claimed", "result_claim": claim}
	var proof json.RawMessage
	for i := 0; i < 2; i++ {
		rec := f.post(f.agent, resolvePath, request)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var sealed struct {
			Wait     domain.TaskWait `json:"wait"`
			Resolved bool            `json:"resolved"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &sealed))
		require.Equal(t, i == 0, sealed.Resolved)
		require.NotEmpty(t, sealed.Wait.ResultManifest)
		if i == 0 {
			proof = *sealed.Wait.ResultManifest
		} else {
			require.JSONEq(t, string(proof), string(*sealed.Wait.ResultManifest))
		}
	}
	stored := inspect()
	require.JSONEq(t, string(proof), string(*stored.ResultManifest))
	require.Nil(t, stored.ResultSnapshot, "resolved receipt returns the committed proof instead of a new scan")
	cancelled := f.post(f.agent, resolvePath, map[string]string{"resolution": "cancelled", "cause": "late cancellation"})
	require.Equal(t, http.StatusConflict, cancelled.Code, cancelled.Body.String())
	registration, registrationRef := "queue", uuid.NewString()
	registered := &domain.TaskWait{TaskID: f.task, AgentID: f.agent, Kind: domain.TaskWaitRegistered, Registration: &registration, RegistrationRef: &registrationRef}
	require.NoError(t, waits.Declare(t.Context(), registered))
	foreign := f.post(f.agent, "/waits/"+registered.ID.String()+"/resolve", request)
	require.Equal(t, http.StatusBadRequest, foreign.Code, foreign.Body.String())
	stillActive, _, err := waits.GetForTask(t.Context(), f.task, registered.ID)
	require.NoError(t, err)
	require.Nil(t, stillActive.ResolvedAt, "foreign claim cannot resolve another kind")
	t.Log("HTTP inspect exposes revision; strict claim returns immutable manifest; retry resolved=false; cancellation after seal conflicts")
}
