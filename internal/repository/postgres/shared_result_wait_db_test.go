package postgres

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

func sharedWaitRequest(t *testing.T, f *sharedPublicationFixture, active bool) (*domain.SharedResultDisclosure, domain.SharedResultWaitRequest) {
	t.Helper()
	f.provision(t)
	s := f.stage(t)
	g, err := f.repo.Authorize(t.Context(), f.owner, f.g.WorkspaceID, s.ExportID, uuid.New(), f.consent(s))
	require.NoError(t, err)
	if active {
		g, err = f.repo.Activate(t.Context(), f.agent2, f.g.WorkspaceID, g.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: s.EnvelopeSHA256, ScopeSHA256: s.ScopeSHA256, ExpectedAuthorizationEpoch: g.AuthorizationEpoch})
		require.NoError(t, err)
	}
	e := g.Envelope
	b := domain.SharedResultBinding{Version: 1, SourceTaskID: e.SourceTaskID, ExportID: e.ExportID, ResultName: e.ResultName, ResultRevision: e.ResultRevision,
		HeadSHA: e.HeadSHA, PreviewRef: e.PreviewRef, ScopeSHA256: g.ScopeSHA256, PublisherID: e.PublisherID, ReceiverID: g.ReceiverID, EnvelopeSHA256: g.EnvelopeSHA256}
	return g, domain.SharedResultWaitRequest{On: "shared_result", DisclosureID: g.DisclosureID, SharedResultBinding: b, SessionID: "synthetic receiver session", TurnID: "turn1"}
}

func sharedClaim(w domain.SharedResultReceipt) domain.SharedResultClaim {
	return domain.SharedResultClaim{Version: 1, DisclosureID: w.DisclosureID, IntentID: uuid.New(), ExpectedRevision: w.Snapshot.Revision,
		ExpectedAuthorizationEpoch: w.Snapshot.AuthorizationEpoch, ReceiverSessionID: w.ReceiverSessionID, CheckoutGeneration: w.CheckoutGeneration, Binding: w.Binding}
}

func sharedDelivery(m *domain.SharedResultManifest) domain.SharedResultDeliveryRequest {
	return domain.SharedResultDeliveryRequest{Version: 1, IntentID: m.IntentID, ReceiverSessionID: m.ReceiverSessionID, CheckoutGeneration: m.CheckoutGeneration,
		ExpectedAuthorizationEpoch: m.AuthorizationEpoch, OutboxEventID: m.OutboxEventID}
}

func requireSharedConflict(t *testing.T, err error) {
	t.Helper()
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusConflict, ae.Code)
}

func TestSharedResultWaitSealReleaseRecoveryDB(t *testing.T) {
	db := namedResultTestDB(t)
	f := newSharedPublicationFixture(t, db)
	g, req := sharedWaitRequest(t, f, false)
	ctx, ws, key := t.Context(), f.g.WorkspaceID, uuid.New()
	w, err := f.repo.Arm(ctx, f.agent, ws, f.task, key, req, nil)
	require.NoError(t, err)
	require.NoError(t, w.Validate())
	require.Equal(t, "pending", w.Wait.Snapshot.State)
	var count int
	var held bool
	require.NoError(t, db.Get(&held, `SELECT checked_out_by IS NOT NULL FROM tasks WHERE id=$1`, f.task))
	require.False(t, held)
	_, err = f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedClaim(w.Wait))
	requireSharedConflict(t, err)
	// Replaying an arm never releases a checkout acquired by a subsequent turn.
	_, err = db.Exec(`UPDATE tasks SET checked_out_by=$2,checkout_expires=now()+interval '1 hour' WHERE id=$1`, f.task, f.agent)
	require.NoError(t, err)
	repeated, err := NewSharedResultRepo(db, true, true).Arm(ctx, f.agent, ws, f.task, key, req, nil)
	require.NoError(t, err)
	require.Equal(t, w.Outcome.ID, repeated.Outcome.ID)
	_, err = f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	require.NoError(t, db.Get(&held, `SELECT checked_out_by IS NOT NULL FROM tasks WHERE id=$1`, f.task))
	require.True(t, held)
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM turn_outcomes WHERE task_id=$1`, f.task))
	require.Equal(t, 1, count)
	changed := req
	changed.SessionID = "another session"
	_, err = f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), changed, nil)
	requireSharedConflict(t, err)
	mutation := domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: g.EnvelopeSHA256, ScopeSHA256: g.ScopeSHA256, ExpectedAuthorizationEpoch: g.AuthorizationEpoch}
	_, err = f.repo.Activate(ctx, f.agent2, ws, g.DisclosureID, uuid.New(), mutation)
	require.NoError(t, err)
	ready, err := f.repo.WaitReceipt(ctx, f.agent, ws, f.task, w.Wait.ID)
	require.NoError(t, err)
	receipt := ready.(*domain.SharedResultReceipt)
	require.Equal(t, "approved", receipt.Snapshot.State)
	require.Nil(t, receipt.Manifest)
	claim := sharedClaim(*receipt)
	claimKey := uuid.New()
	// Seal and outbox survive a rollback and a fresh repository instance.
	tx, err := db.Beginx()
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE shared_result_registrations SET state='error' WHERE wait_id=$1`, w.Wait.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	sealed, err := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, claimKey, claim)
	require.NoError(t, err)
	seal := sealed.(*domain.SharedResultReceipt)
	require.NotNil(t, seal.Manifest)
	var runtime *string
	require.NoError(t, db.Get(&runtime, `SELECT runtime_state->>'ref' FROM tasks WHERE id=$1`, f.task))
	require.Nil(t, runtime)
	require.NoError(t, seal.Validate())
	again, err := NewSharedResultRepo(db, true, true).Claim(ctx, f.agent, ws, f.task, w.Wait.ID, claimKey, claim)
	require.NoError(t, err)
	require.Equal(t, sealed, again)
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM shared_result_outbox WHERE wait_id=$1`, w.Wait.ID))
	require.Equal(t, 1, count)
	_, err = f.repo.Cancel(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New())
	requireSharedConflict(t, err)
	deliveryReq := sharedDelivery(seal.Manifest)
	// Separate instances race on durable storage. All release the same logical event.
	var wg sync.WaitGroup
	results := make([]any, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = NewSharedResultRepo(db, true, true).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), deliveryReq)
		}()
	}
	wg.Wait()
	var event uuid.UUID
	for i, result := range results {
		require.NoError(t, errs[i])
		d := result.(*domain.SharedResultDelivery)
		require.NoError(t, d.Validate())
		require.Equal(t, f.request.Files[0].ContentBase64, d.Artifacts[0].ContentBase64)
		if i == 0 {
			event = d.DeliveryEventID
		}
		require.Equal(t, event, d.DeliveryEventID)
	}
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger WHERE export_id=$1`, g.ExportID))
	require.Equal(t, 1, count)
	var persistedEvent uuid.UUID
	require.NoError(t, db.Get(&persistedEvent, `SELECT delivery_event_id FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
	require.Equal(t, event, persistedEvent)
	var cached []byte
	require.NoError(t, db.Get(&cached, `SELECT response FROM shared_result_idempotency WHERE operation=$1 LIMIT 1`, "delivery:"+w.Wait.ID.String()))
	var keys map[string]any
	require.NoError(t, json.Unmarshal(cached, &keys))
	require.Len(t, keys, 1)
	require.Contains(t, keys, "delivery_event_id")
	_, err = f.repo.Revoke(ctx, f.owner, ws, g.DisclosureID, uuid.New(), mutation)
	require.NoError(t, err)
	tomb, err := NewSharedResultRepo(db, true, true).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), deliveryReq)
	require.NoError(t, err)
	require.Equal(t, &domain.SharedResultTombstone{WaitID: w.Wait.ID, DisclosureID: g.DisclosureID, State: "revoked"}, tomb)
	// Lost response recovery after revoke receives no previously cached bytes.
	tomb, err = f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, claimKey, claim)
	require.NoError(t, err)
	require.IsType(t, &domain.SharedResultTombstone{}, tomb)
	require.NoError(t, db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
	require.Equal(t, 1, count)
	var sealBytes []byte
	require.NoError(t, db.Get(&sealBytes, `SELECT seal_manifest FROM shared_result_registrations WHERE wait_id=$1`, w.Wait.ID))
	var persisted domain.SharedResultManifest
	require.NoError(t, domain.DecodeSharedResultJSON(sealBytes, &persisted))
	require.Equal(t, *seal.Manifest, persisted)
}

// Change every field while retaining valid syntax, so rejection tests binding
// equality instead of merely exercising the JSON parser.
func mutateSharedBinding(t *testing.T, b domain.SharedResultBinding, field int) domain.SharedResultBinding {
	t.Helper()
	v := reflect.ValueOf(&b).Elem()
	f := v.Field(field)
	switch f.Kind() {
	case reflect.Int, reflect.Int64:
		f.SetInt(f.Int() + 1)
	case reflect.String:
		switch v.Type().Field(field).Name {
		case "HeadSHA":
			f.SetString(strings.Repeat("b", 40))
		case "ScopeSHA256", "EnvelopeSHA256":
			f.SetString(strings.Repeat("b", 64))
		case "PreviewRef":
			f.SetString("https://preview.invalid/other")
		default:
			f.SetString("another synthetic result")
		}
	case reflect.Array:
		f.Set(reflect.ValueOf(uuid.New()))
	default:
		t.Fatalf("unhandled binding field %s", v.Type().Field(field).Name)
	}
	return b
}

func TestSharedResultWaitBindingSessionAndEpochMutationsDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	_, req := sharedWaitRequest(t, f, true)
	ctx, ws := t.Context(), f.g.WorkspaceID
	for i := range reflect.TypeFor[domain.SharedResultBinding]().NumField() {
		t.Run("arm_"+reflect.TypeFor[domain.SharedResultBinding]().Field(i).Name, func(t *testing.T) {
			bad := req
			bad.SharedResultBinding = mutateSharedBinding(t, req.SharedResultBinding, i)
			_, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), bad, nil)
			require.Error(t, err)
		})
	}
	_, err := f.repo.Arm(ctx, f.agent2, ws, f.task, uuid.New(), req, nil)
	requireSharedDenied(t, err)
	wrong := req
	wrong.DisclosureID = uuid.New()
	_, err = f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), wrong, nil)
	requireSharedDenied(t, err)
	w, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	claim := sharedClaim(w.Wait)
	for i := range reflect.TypeFor[domain.SharedResultBinding]().NumField() {
		t.Run("claim_"+reflect.TypeFor[domain.SharedResultBinding]().Field(i).Name, func(t *testing.T) {
			bad := claim
			bad.Binding = mutateSharedBinding(t, claim.Binding, i)
			_, err = f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), bad)
			require.Error(t, err)
		})
	}
	for _, change := range []func(*domain.SharedResultClaim){func(c *domain.SharedResultClaim) { c.Version++ }, func(c *domain.SharedResultClaim) { c.DisclosureID = uuid.New() }, func(c *domain.SharedResultClaim) { c.ReceiverSessionID += "x" }, func(c *domain.SharedResultClaim) { c.CheckoutGeneration++ }, func(c *domain.SharedResultClaim) { c.ExpectedRevision++ }, func(c *domain.SharedResultClaim) { c.ExpectedAuthorizationEpoch++ }} {
		bad := claim
		change(&bad)
		_, err = f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), bad)
		require.Error(t, err)
	}
	_, err = f.repo.Claim(ctx, f.agent2, ws, f.task, w.Wait.ID, uuid.New(), claim)
	requireSharedDenied(t, err)
	sealed, err := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), claim)
	require.NoError(t, err)
	d := sharedDelivery(sealed.(*domain.SharedResultReceipt).Manifest)
	for _, change := range []func(*domain.SharedResultDeliveryRequest){func(d *domain.SharedResultDeliveryRequest) { d.Version++ }, func(d *domain.SharedResultDeliveryRequest) { d.IntentID = uuid.New() }, func(d *domain.SharedResultDeliveryRequest) { d.OutboxEventID = uuid.New() }, func(d *domain.SharedResultDeliveryRequest) { d.ReceiverSessionID += "x" }, func(d *domain.SharedResultDeliveryRequest) { d.CheckoutGeneration++ }, func(d *domain.SharedResultDeliveryRequest) { d.ExpectedAuthorizationEpoch++ }} {
		bad := d
		change(&bad)
		_, err = f.repo.Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), bad)
		require.Error(t, err)
	}
	_, err = f.repo.Deliver(ctx, f.agent2, ws, f.task, w.Wait.ID, uuid.New(), d)
	requireSharedDenied(t, err)
	var count int
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger`))
	require.Zero(t, count)
	delivered, err := f.repo.Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), d)
	require.NoError(t, err)
	require.NoError(t, delivered.(*domain.SharedResultDelivery).Validate())
}

func TestSharedResultWaitRevokeBeforeSealAndReleaseDB(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before_seal", true: "before_release"}[sealed], func(t *testing.T) {
			f := newSharedPublicationFixture(t, namedResultTestDB(t))
			g, req := sharedWaitRequest(t, f, true)
			ctx, ws := t.Context(), f.g.WorkspaceID
			w, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
			require.NoError(t, err)
			claim := sharedClaim(w.Wait)
			var delivery domain.SharedResultDeliveryRequest
			if sealed {
				res, e := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), claim)
				require.NoError(t, e)
				delivery = sharedDelivery(res.(*domain.SharedResultReceipt).Manifest)
			}
			_, err = f.repo.Revoke(ctx, f.owner, ws, g.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: g.EnvelopeSHA256, ScopeSHA256: g.ScopeSHA256, ExpectedAuthorizationEpoch: g.AuthorizationEpoch})
			require.NoError(t, err)
			var result any
			if sealed {
				result, err = f.repo.Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), delivery)
			} else {
				result, err = f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), claim)
			}
			require.NoError(t, err)
			require.Equal(t, &domain.SharedResultTombstone{WaitID: w.Wait.ID, DisclosureID: g.DisclosureID, State: "revoked"}, result)
			var count int
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger`))
			require.Zero(t, count)
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_outbox WHERE suppressed_at IS NULL`))
			require.Zero(t, count)
		})
	}
}

func TestSharedResultWaitDisableCancelAndOrdinarySupersedeDB(t *testing.T) {
	for _, mode := range []string{"disabled_pending", "disabled_sealed", "cancel", "ordinary_supersede", "generic_invalid"} {
		t.Run(mode, func(t *testing.T) {
			f := newSharedPublicationFixture(t, namedResultTestDB(t))
			g, req := sharedWaitRequest(t, f, true)
			ctx, ws := t.Context(), f.g.WorkspaceID
			w, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
			require.NoError(t, err)
			var result any
			expected := "cancelled"
			switch mode {
			case "disabled_pending":
				result, err = NewSharedResultRepo(f.db, false, false).WaitReceipt(ctx, f.agent, ws, f.task, w.Wait.ID)
			case "disabled_sealed":
				sealed, e := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedClaim(w.Wait))
				require.NoError(t, e)
				result, err = NewSharedResultRepo(f.db, true, false).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedDelivery(sealed.(*domain.SharedResultReceipt).Manifest))
			case "cancel":
				result, err = f.repo.Cancel(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New())
			case "ordinary_supersede":
				tx, e := f.db.Beginx()
				require.NoError(t, e)
				require.NoError(t, declareWaitWithIDTx(ctx, tx, &domain.TaskWait{ID: uuid.New(), TaskID: f.task, AgentID: f.agent, Kind: domain.TaskWaitManual}))
				require.NoError(t, tx.Commit())
				result, err = f.repo.WaitReceipt(ctx, f.agent, ws, f.task, w.Wait.ID)
				expected = "superseded"
			case "generic_invalid":
				// The ordinary resolver cannot manufacture met without a sealed intent.
				_, e := f.db.Exec(`UPDATE task_waits SET resolved_at=now(),resolution='met' WHERE id=$1`, w.Wait.ID)
				require.Error(t, e)
				_, e = f.db.Exec(`UPDATE task_waits SET resolved_at=now(),resolution='invalid' WHERE id=$1`, w.Wait.ID)
				require.NoError(t, e)
				result, err = f.repo.WaitReceipt(ctx, f.agent, ws, f.task, w.Wait.ID)
				expected = "error"
			}
			require.NoError(t, err)
			require.Equal(t, &domain.SharedResultTombstone{WaitID: w.Wait.ID, DisclosureID: g.DisclosureID, State: expected}, result)
			_, err = f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
			requireSharedConflict(t, err)
			var count int
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger`))
			require.Zero(t, count)
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_outbox WHERE suppressed_at IS NULL`))
			require.Zero(t, count)
			if mode == "disabled_sealed" {
				require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_registrations WHERE seal_manifest IS NOT NULL`))
				require.Equal(t, 1, count)
			}
		})
	}
}

func TestSharedResultWaitReconsentGenerationAndOneLifetimeWaitDB(t *testing.T) {
	f := newSharedPublicationFixture(t, namedResultTestDB(t))
	g1, req := sharedWaitRequest(t, f, true)
	ctx, ws := t.Context(), f.g.WorkspaceID
	w1, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE tasks SET checkout_generation=8,checked_out_by=$2,checkout_expires=now()+interval '1 hour' WHERE id=$1`, f.task, f.agent)
	require.NoError(t, err)
	_, err = f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	requireSharedConflict(t, err)
	tomb, err := f.repo.WaitReceipt(ctx, f.agent, ws, f.task, w1.Wait.ID)
	require.NoError(t, err)
	require.Equal(t, "superseded", tomb.(*domain.SharedResultTombstone).State)
	_, err = f.db.Exec(`UPDATE project_result_disclosure_authorities SET revoked_at=now() WHERE actor_id=$1 AND generation=1`, f.owner)
	require.NoError(t, err)
	decision := uuid.New()
	_, err = f.db.Exec(`INSERT INTO project_result_disclosure_authorities(project_id,actor_id,generation,owner_decision_id) VALUES($1,$2,2,$3)`, g1.Envelope.SourceProjectID, f.owner, decision)
	require.NoError(t, err)
	consent := domain.SharedResultConsentRequest{Version: 1, EnvelopeSHA256: g1.EnvelopeSHA256, ScopeSHA256: g1.ScopeSHA256, ReceiverID: f.agent, ReceiverTaskID: f.task, ExpectedReceiverGeneration: 8, OwnerDecisionID: decision, SupersedesGrantID: &g1.DisclosureID}
	g2, err := f.repo.Authorize(ctx, f.owner, ws, g1.ExportID, uuid.New(), consent)
	require.NoError(t, err)
	req.DisclosureID = g2.DisclosureID
	req.SessionID = "new receiver session"
	w2, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	require.NotEqual(t, w1.Wait.ID, w2.Wait.ID)
	require.Equal(t, "pending", w2.Wait.Snapshot.State)
	require.EqualValues(t, 8, w2.Wait.CheckoutGeneration)
	_, err = f.repo.Activate(ctx, f.agent2, ws, g2.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: g2.EnvelopeSHA256, ScopeSHA256: g2.ScopeSHA256, ExpectedAuthorizationEpoch: g2.AuthorizationEpoch})
	require.NoError(t, err)
	ready, err := f.repo.WaitReceipt(ctx, f.agent, ws, f.task, w2.Wait.ID)
	require.NoError(t, err)
	sealed, err := f.repo.Claim(ctx, f.agent, ws, f.task, w2.Wait.ID, uuid.New(), sharedClaim(*ready.(*domain.SharedResultReceipt)))
	require.NoError(t, err)
	_, err = f.repo.Deliver(ctx, f.agent, ws, f.task, w2.Wait.ID, uuid.New(), sharedDelivery(sealed.(*domain.SharedResultReceipt).Manifest))
	require.NoError(t, err)
	// The old wait and intent cannot be adopted by a replacement session or grant.
	_, err = f.repo.Claim(ctx, f.agent, ws, f.task, w2.Wait.ID, uuid.New(), sharedClaim(w1.Wait))
	requireSharedDenied(t, err)
	var count int
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_registrations WHERE disclosure_id IN ($1,$2)`, g1.DisclosureID, g2.DisclosureID))
	require.Equal(t, 2, count)
	_, err = f.repo.Revoke(ctx, f.owner, ws, g2.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: g2.EnvelopeSHA256, ScopeSHA256: g2.ScopeSHA256, ExpectedAuthorizationEpoch: g2.AuthorizationEpoch})
	require.NoError(t, err)
	consent.SupersedesGrantID = &g2.DisclosureID
	_, err = f.repo.Authorize(ctx, f.owner, ws, g1.ExportID, uuid.New(), consent)
	requireSharedConflict(t, err)
	require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM shared_result_release_ledger WHERE export_id=$1`, g1.ExportID))
	require.Equal(t, 1, count)
}

func TestSharedResultReleaseRecoversAfterConnectionCrashDB(t *testing.T) {
	db := namedResultTestDB(t)
	f := newSharedPublicationFixture(t, db)
	g, req := sharedWaitRequest(t, f, true)
	ctx, ws := t.Context(), f.g.WorkspaceID
	w, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	sealed, err := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedClaim(w.Wait))
	require.NoError(t, err)
	m := sealed.(*domain.SharedResultReceipt).Manifest
	conn, err := db.Connx(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var pid int
	require.NoError(t, tx.GetContext(ctx, &pid, `SELECT pg_backend_pid()`))
	_, err = tx.ExecContext(ctx, `INSERT INTO shared_result_release_ledger(receiver_task_id,receiver_id,export_id,wait_id,disclosure_id,
 outbox_event_id,delivery_event_id,authorization_epoch) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, f.task, f.agent, g.ExportID, w.Wait.ID, g.DisclosureID, m.OutboxEventID, uuid.New(), m.AuthorizationEpoch)
	require.NoError(t, err)
	// Terminate only this test's disposable transaction, before COMMIT. No mock
	// substitutes for PostgreSQL rollback or the next process's durable readback.
	var killed bool
	require.NoError(t, db.GetContext(ctx, &killed, `SELECT pg_terminate_backend($1)`, pid))
	require.True(t, killed)
	require.Error(t, tx.Commit())
	var count int
	require.NoError(t, db.GetContext(ctx, &count, `SELECT count(*) FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
	require.Zero(t, count)
	key := uuid.New()
	delivery := sharedDelivery(m)
	result, err := NewSharedResultRepo(db, true, true).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, key, delivery)
	require.NoError(t, err)
	event := result.(*domain.SharedResultDelivery).DeliveryEventID
	// The response can be lost after COMMIT; a fresh instance still returns the
	// same event, then a later revoke fences even this exact idempotency key.
	again, err := NewSharedResultRepo(db, true, true).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, key, delivery)
	require.NoError(t, err)
	require.Equal(t, event, again.(*domain.SharedResultDelivery).DeliveryEventID)
	_, err = f.repo.Revoke(ctx, f.owner, ws, g.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: g.EnvelopeSHA256, ScopeSHA256: g.ScopeSHA256, ExpectedAuthorizationEpoch: g.AuthorizationEpoch})
	require.NoError(t, err)
	tomb, err := NewSharedResultRepo(db, true, true).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, key, delivery)
	require.NoError(t, err)
	require.IsType(t, &domain.SharedResultTombstone{}, tomb)
	require.NoError(t, db.GetContext(ctx, &count, `SELECT count(*) FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
	require.Equal(t, 1, count)
}

func TestSharedResultReleaseRevokeRaceDB(t *testing.T) {
	db := namedResultTestDB(t)
	f := newSharedPublicationFixture(t, db)
	g, req := sharedWaitRequest(t, f, true)
	ctx, ws := t.Context(), f.g.WorkspaceID
	w, err := f.repo.Arm(ctx, f.agent, ws, f.task, uuid.New(), req, nil)
	require.NoError(t, err)
	sealed, err := f.repo.Claim(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), sharedClaim(w.Wait))
	require.NoError(t, err)
	delivery := sharedDelivery(sealed.(*domain.SharedResultReceipt).Manifest)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var result any
	var releaseErr, revokeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		result, releaseErr = NewSharedResultRepo(db, true, true).Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), delivery)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, revokeErr = NewSharedResultRepo(db, true, true).Revoke(ctx, f.owner, ws, g.DisclosureID, uuid.New(), domain.SharedResultGrantMutation{Version: 1, EnvelopeSHA256: g.EnvelopeSHA256, ScopeSHA256: g.ScopeSHA256, ExpectedAuthorizationEpoch: g.AuthorizationEpoch})
	}()
	close(start)
	wg.Wait()
	require.NoError(t, releaseErr)
	require.NoError(t, revokeErr)
	var count int
	require.NoError(t, db.GetContext(ctx, &count, `SELECT count(*) FROM shared_result_release_ledger WHERE wait_id=$1`, w.Wait.ID))
	switch d := result.(type) {
	case *domain.SharedResultDelivery:
		require.NoError(t, d.Validate())
		require.Equal(t, 1, count)
	case *domain.SharedResultTombstone:
		require.Equal(t, "revoked", d.State)
		require.Zero(t, count)
	default:
		t.Fatalf("unexpected release projection %T", result)
	}
	retry, err := f.repo.Deliver(ctx, f.agent, ws, f.task, w.Wait.ID, uuid.New(), delivery)
	require.NoError(t, err)
	require.IsType(t, &domain.SharedResultTombstone{}, retry)
	var suppressed bool
	require.NoError(t, db.GetContext(ctx, &suppressed, `SELECT suppressed_at IS NOT NULL FROM shared_result_outbox WHERE wait_id=$1`, w.Wait.ID))
	require.True(t, suppressed)
}
