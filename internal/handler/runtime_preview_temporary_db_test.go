package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

// Every input traverses the real HTTP handler, repository and PostgreSQL. The
// capacity control acquires/releases an actual fenced reservation as well.
func TestRuntimeHTTPPreviewIndependentRouteTemporary(t *testing.T) {
	for _, cause := range []string{"quota", "binding", "capacity"} {
		t.Run(cause, func(t *testing.T) {
			f := newRuntimeHTTP(t)
			owner := map[string]string{"X-Test-User": f.ownerUser.String()}
			receiver := map[string]string{"X-Test-User": f.receiverUser.String()}
			reporter := map[string]string{"X-Test-Agent": f.reporter.String(), "X-Test-Agent-Workspace": f.owner.String()}
			worker := map[string]string{"X-Test-Agent": f.worker.String(), "X-Test-Agent-Workspace": f.receiver.String()}
			base := "/workspaces/" + f.owner.String() + "/runtime"
			query := "?resource_owner_workspace_id=" + f.owner.String()
			binding := "/workspaces/" + f.receiver.String() + "/runtime/bindings/worker-b"
			catalog, err := domain.ParseRuntimeCatalog(f.catalog)
			require.NoError(t, err)
			b := catalog.Bindings["worker-b"]
			b.PermittedProfiles = []string{"reserve"}
			b.Policy.PrimaryProfiles = []string{"reserve"}
			b.Policy.QuotaEdges = map[string][]string{}
			b.Policy.PreferredAccounts = map[string]string{}
			b.Policy.QA.Mode, b.Policy.QA.QuotaFallback = "strict", false
			catalog.Bindings["worker-b"] = b
			f.catalog, err = json.Marshal(catalog)
			require.NoError(t, err)
			code, _, body := f.do(http.MethodPut, base, `{"if_revision":0,"enabled":true,"config":`+string(f.catalog)+`}`, owner)
			require.Equal(t, http.StatusOK, code, body)
			code, _, body = f.do(http.MethodPut, binding+"/admission"+query, `{"if_revision":0,"enabled":true,"permitted_profiles":["reserve"]}`, receiver)
			require.Equal(t, http.StatusOK, code, body)
			code, view, body := f.do(http.MethodGet, binding+query, "", worker)
			require.Equal(t, http.StatusOK, code, body)

			report := func(pool domain.RuntimePoolObservation) {
				t.Helper()
				observed := time.Now().Add(-time.Second)
				pool.ObservedAt = observed
				r := domain.RuntimeReport{SchemaVersion: 2, Revision: 1, Digest: view["digest"].(string), Status: "applied", Capabilities: f.capabilities,
					Pools:    map[string]domain.RuntimePoolObservation{"reserve-window": pool},
					Profiles: map[string]domain.RuntimeModelObservation{"reserve": {Model: "model-b", ModelDeveloper: "developer-b", ModelFamily: "family-b", ObservedAt: observed}}}
				raw, marshalErr := json.Marshal(r)
				require.NoError(t, marshalErr)
				status, _, response := f.do(http.MethodPost, base+"/controllers/runner-a/report", string(raw), reporter)
				require.Equal(t, http.StatusOK, status, response)
			}
			ready := domain.RuntimePoolObservation{State: "available", Verified: true}
			report(ready)
			const head = "0123456789abcdef0123456789abcdef01234567"
			attestation := fmt.Sprintf(`{"controller_ref":"runner-a","artifact_revision":%q,"complete":true,"authors":[{"agent_id":%q,"model_developer":"developer-a","model_family":"family-a"}]}`, head, uuid.New())
			code, _, body = f.do(http.MethodPost, base+"/artifacts/"+f.artifact.String()+"/provenance", attestation, reporter)
			require.Equal(t, http.StatusOK, code, body)
			preview := fmt.Sprintf(`{"purpose":"new_launch","required_capabilities":["code"],"artifact_id":%q,"artifact_revision":%q}`, f.artifact, head)
			check := func(reason string) map[string]any {
				t.Helper()
				status, result, raw := f.do(http.MethodPost, binding+"/preview"+query, preview, worker)
				require.Equal(t, http.StatusOK, status, raw)
				require.Equal(t, reason, result["reason"], raw)
				require.Equal(t, head, result["artifact_revision"])
				require.Equal(t, false, result["launch_authorized"])
				require.Equal(t, false, result["qa_compromise"])
				return result
			}
			require.Equal(t, "reserve", check("independent_reviewer_available")["selected_profile_id"])
			var release func()
			var reservationID uuid.UUID
			switch cause {
			case "quota":
				report(domain.RuntimePoolObservation{State: "exhausted", Verified: true})
			case "binding":
				report(domain.RuntimePoolObservation{State: "unknown", ErrorKind: domain.RuntimePoolErrorCredentialStale})
			case "capacity":
				release, reservationID = occupyPreviewPool(t, f, binding, query, view, worker)
			}
			blocked := check("independent_route_temporarily_unavailable")
			require.NotContains(t, blocked, "selected_profile_id")
			require.NotContains(t, blocked, "selected_account_ref")
			if cause == "capacity" {
				// An expired durable claim needs reconciliation rather than an
				// inference that the occupying writer is temporarily busy.
				_, err = f.db.Exec(`UPDATE runtime_reservations SET expires_at=now()-interval '1 second' WHERE id=$1`, reservationID)
				require.NoError(t, err)
				require.NotContains(t, check("sibling_evidence_unknown"), "selected_profile_id")
				_, err = f.db.Exec(`UPDATE runtime_reservations SET expires_at=now()+interval '1 minute' WHERE id=$1`, reservationID)
				require.NoError(t, err)
			}
			// Changing only HEAD loses provenance, even with the same blocker.
			unknownHead := fmt.Sprintf(`{"purpose":"new_launch","required_capabilities":["code"],"artifact_id":%q,"artifact_revision":"1123456789abcdef0123456789abcdef01234567"}`, f.artifact)
			code, result, body := f.do(http.MethodPost, binding+"/preview"+query, unknownHead, worker)
			require.Equal(t, http.StatusOK, code, body)
			require.Equal(t, "exact_sha_provenance_unavailable", result["reason"])
			require.NotContains(t, result, "selected_profile_id")
			if release != nil {
				release()
			} else {
				report(ready)
			}
			recovered := check("independent_reviewer_available")
			require.Equal(t, "reserve", recovered["selected_profile_id"])
			require.Equal(t, blocked["revision"], recovered["revision"], "same catalog, admission, artifact and HEAD")
			t.Logf("%s: same artifact/HEAD, temporary without selection -> independent_reviewer_available; launch_authorized=false", cause)
		})
	}
}

func occupyPreviewPool(t *testing.T, f *runtimeHTTP, binding, query string, view map[string]any, worker map[string]string) (func(), uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	project := &domain.Project{ID: uuid.New(), WorkspaceID: f.receiver, Name: "Preview capacity", Slug: "preview-" + uuid.NewString(), DefaultAssigneeType: domain.DefaultAssigneeNone}
	require.NoError(t, postgres.NewProjectRepo(f.db).Create(ctx, project))
	status := &domain.TaskStatus{ID: uuid.New(), ProjectID: project.ID, Name: "Todo", Slug: "todo", Category: domain.StatusCategoryTodo, IsDefault: true, Color: "#000000"}
	require.NoError(t, postgres.NewTaskStatusRepo(f.db).Create(ctx, status))
	task := &domain.Task{ID: uuid.New(), ProjectID: project.ID, StatusID: status.ID, Title: "occupy pool", AssigneeType: domain.AssigneeTypeUnassigned, Priority: domain.PriorityMedium, CreatedBy: f.receiverUser, CreatedByType: domain.ActorTypeUser}
	require.NoError(t, postgres.NewTaskRepo(f.db).Create(ctx, task, nil))
	request := uuid.New()
	_, err := f.db.Exec(`UPDATE tasks SET checked_out_by=$2,checkout_token=$3,checkout_expires=now()+interval '1 hour',checkout_generation=1,checkout_request_id=$4 WHERE id=$1`, task.ID, f.worker, uuid.New(), request)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`UPDATE tasks SET checked_out_by=NULL,checkout_expires=NULL WHERE id=$1`, task.ID)
	})
	_, err = f.db.Exec(`UPDATE agents SET max_concurrent_tasks=2 WHERE id=$1`, f.worker)
	require.NoError(t, err)
	catalog, err := domain.ParseRuntimeCatalog(f.catalog)
	require.NoError(t, err)
	pools, ok := catalog.RuntimeProfilePools(f.owner, "reserve")
	require.True(t, ok)
	admission := view["admission"].(map[string]any)
	acquire := fmt.Sprintf(`{"idempotency_key":"temporary-preview","profile_id":"reserve","task_id":%q,"checkout_generation":1,"checkout_request_id":%q,"worker_ref":"temporary-slot","expected_catalog_revision":%v,"expected_catalog_digest":%q,"expected_admission_revision":%v,"expected_profile_revision":"rev-1","expected_pool_set_digest":%q,"ttl_seconds":60}`, task.ID, request, view["revision"], view["digest"], admission["revision"], domain.RuntimePoolSetDigest(pools))
	code, reservation, body := f.do(http.MethodPost, binding+"/reservations"+query, acquire, worker)
	require.Equal(t, http.StatusCreated, code, body)
	return func() {
		t.Helper()
		proof := fmt.Sprintf(`{"fence":%v,"checkout_request_id":%q,"checkout_generation":1,"stopped":true,"proof":{"kind":"no_child","evidence_ref":""}}`, reservation["fence"], request)
		code, released, raw := f.do(http.MethodPost, binding+"/reservations/"+reservation["reservation_id"].(string)+"/release"+query, proof, worker)
		require.Equal(t, http.StatusOK, code, raw)
		require.Equal(t, "released", released["state"])
	}, uuid.MustParse(reservation["reservation_id"].(string))
}
