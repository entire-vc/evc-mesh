package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

func TestSharedResultReconcileHintsAndReplicaRecoveryDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	g, req := sharedWaitRequest(t, f, false)
	ctx := t.Context()
	w, err := f.repo.Arm(ctx, f.agent, f.g.WorkspaceID, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	next, err := f.repo.ReconcileSharedResults(ctx, uuid.Nil, 1)
	require.NoError(t, err)
	require.Equal(t, w.Wait.ID, next)
	next, err = f.repo.ReconcileSharedResults(ctx, next, 1)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, next) // wrap, including permanently pending waits
	var count int
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_event_outbox WHERE task_id=$1`, f.task))
	require.Zero(t, count, "pending never wakes")
	_, err = f.repo.Activate(ctx, f.agent2, f.g.WorkspaceID, g.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{
		Version: 1, EnvelopeSHA256: g.EnvelopeSHA256, ScopeSHA256: g.ScopeSHA256, ExpectedAuthorizationEpoch: g.AuthorizationEpoch})
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = NewSharedResultRepo(f.db, true, true).ReconcileSharedResults(ctx, uuid.Nil, 100)
		}()
	}
	wg.Wait()
	for _, e := range errs {
		require.NoError(t, e)
	}
	action := fmt.Sprintf("shared_result.wait.%s.approved", w.Wait.ID)
	var message []byte
	require.NoError(t, f.db.Get(&message, `SELECT message FROM task_event_outbox WHERE task_id=$1 AND action=$2`, f.task, action))
	var hint domain.EventBusMessage
	require.NoError(t, json.Unmarshal(message, &hint))
	require.Nil(t, hint.AgentID)
	require.Equal(t, &f.task, hint.TaskID)
	require.Equal(t, "shared_result.changed", hint.Subject)
	var payload map[string]uuid.UUID
	require.NoError(t, json.Unmarshal(hint.Payload, &payload))
	require.Equal(t, map[string]uuid.UUID{"disclosure_id": g.DisclosureID}, payload)
	// Durable action identity survives a later task version and API restart.
	_, err = f.db.Exec(`UPDATE tasks SET version=version+1 WHERE id=$1`, f.task)
	require.NoError(t, err)
	_, err = NewSharedResultRepo(f.db, true, true).ReconcileSharedResults(ctx, uuid.Nil, 100)
	require.NoError(t, err)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_event_outbox WHERE task_id=$1 AND action=$2`, f.task, action))
	require.Equal(t, 1, count)
	// A hint cannot seal, release, resolve the common wait or clear its marker.
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
	require.Zero(t, count)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_waits WHERE id=$1 AND resolved_at IS NULL`, w.Wait.ID))
	require.Equal(t, 1, count)
	var runtime string
	require.NoError(t, f.db.Get(&runtime, `SELECT runtime_state->>'ref' FROM tasks WHERE id=$1`, f.task))
	require.Equal(t, "wait:"+w.Wait.ID.String(), runtime)
	ready, err := f.repo.WaitReceipt(ctx, f.agent, f.g.WorkspaceID, f.task, w.Wait.ID)
	require.NoError(t, err)
	require.Equal(t, "approved", ready.(*domain.SharedResultReceipt).Snapshot.State)
}

func TestSharedResultReconcileFencingWithoutReceiverReadDB(t *testing.T) {
	for _, mode := range []string{"disabled_pending", "disabled_sealed", "disabled_released", "authority_withdrawn", "generation", "new_runtime", "receiver_membership"} {
		t.Run(mode, func(t *testing.T) {
			f := newSharedPublicationFixture(t, namedResultTestDB(t))
			g, req := sharedWaitRequest(t, f, true)
			ctx, ws := t.Context(), f.g.WorkspaceID
			w, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
			require.NoError(t, err)
			var manifest *domain.SharedResultManifest
			if mode == "disabled_sealed" || mode == "disabled_released" {
				sealed, e := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedClaim(w.Wait))
				require.NoError(t, e)
				manifest = sealed.(*domain.SharedResultReceipt).Manifest
				if mode == "disabled_released" {
					d, e := f.repo.Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedDelivery(manifest))
					require.NoError(t, e)
					require.Equal(t, f.request.Files[0].ContentBase64, d.(*domain.SharedResultDelivery).Artifacts[0].ContentBase64)
				}
			}
			r := f.repo
			expected := "superseded"
			switch mode {
			case "disabled_pending", "disabled_sealed", "disabled_released":
				r = NewSharedResultRepo(f.db, false, false)
				expected = "cancelled"
			case "authority_withdrawn":
				_, err = f.db.Exec(`UPDATE project_result_disclosure_authorities SET revoked_at=now() WHERE actor_id=$1`, f.owner)
				expected = "revoked"
			case "generation", "new_runtime":
				_, err = f.db.Exec(`UPDATE tasks SET checkout_generation=checkout_generation+1 WHERE id=$1`, f.task)
				if mode == "new_runtime" {
					require.NoError(t, err)
					_, err = f.db.Exec(`UPDATE tasks SET runtime_state=jsonb_build_object('phase','waiting','ref','wait:new-owner') WHERE id=$1`, f.task)
				}
			case "receiver_membership":
				_, err = f.db.Exec(`DELETE FROM project_members WHERE agent_id=$1`, f.agent)
			}
			require.NoError(t, err)
			_, err = r.ReconcileSharedResults(ctx, uuid.Nil, 100)
			require.NoError(t, err)
			// Fresh process repeats only the same durable terminal transition/hint.
			_, err = NewSharedResultRepo(f.db, r.Enabled(), r.Enabled()).ReconcileSharedResults(ctx, uuid.Nil, 100)
			require.NoError(t, err)
			var state string
			require.NoError(t, f.db.Get(&state, `SELECT state FROM shared_result_registrations WHERE wait_id=$1`, w.Wait.ID))
			require.Equal(t, expected, state)
			var runtime *string
			require.NoError(t, f.db.Get(&runtime, `SELECT runtime_state->>'ref' FROM tasks WHERE id=$1`, f.task))
			if mode == "new_runtime" {
				require.NotNil(t, runtime)
				require.Equal(t, "wait:new-owner", *runtime)
			} else {
				require.Nil(t, runtime)
			}
			var count int
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_outbox WHERE wait_id=$1 AND suppressed_at IS NULL`, w.Wait.ID))
			require.Zero(t, count)
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
			if mode == "disabled_released" {
				require.Equal(t, 1, count)
			} else {
				require.Zero(t, count)
			}
			if manifest != nil {
				var canonical []byte
				require.NoError(t, f.db.Get(&canonical, `SELECT seal_manifest FROM shared_result_registrations WHERE wait_id=$1`, w.Wait.ID))
				var persisted domain.SharedResultManifest
				require.NoError(t, domain.DecodeSharedResultJSON(canonical, &persisted))
				require.Equal(t, *manifest, persisted)
				result, e := r.Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedDelivery(manifest))
				require.NoError(t, e)
				require.Equal(t, &domain.SharedResultTombstone{WaitID: w.Wait.ID, DisclosureID: g.DisclosureID, State: expected}, result)
			}
			action := fmt.Sprintf("shared_result.wait.%s.%s", w.Wait.ID, expected)
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_event_outbox WHERE task_id=$1 AND action=$2`, f.task, action))
			require.Equal(t, 1, count)
		})
	}
}

func TestSharedResultReconcileDatabaseFailureRemainsRetryableDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	_, req := sharedWaitRequest(t, f, true)
	w, err := f.repo.Arm(t.Context(), f.agent, f.g.WorkspaceID, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	// A real database row lock makes the reconciler's transaction time out.
	// It must not turn a transport/DB failure into a business rejection.
	tx, err := f.db.Beginx()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`SELECT id FROM tasks WHERE id=$1 FOR UPDATE`, f.task)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	next, err := f.repo.ReconcileSharedResults(ctx, uuid.Nil, 100)
	require.Error(t, err)
	require.Equal(t, uuid.Nil, next)
	require.NoError(t, tx.Rollback())
	var count int
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_waits WHERE id=$1 AND resolved_at IS NULL`, w.Wait.ID))
	require.Equal(t, 1, count)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_event_outbox WHERE task_id=$1 AND action LIKE 'shared_result.wait.%'`, f.task))
	require.Zero(t, count)
	_, err = NewSharedResultRepo(f.db, true, true).ReconcileSharedResults(t.Context(), next, 100)
	require.NoError(t, err)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM task_event_outbox WHERE task_id=$1 AND action LIKE 'shared_result.wait.%'`, f.task))
	require.Equal(t, 1, count)
}
