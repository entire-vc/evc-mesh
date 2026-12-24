package postgres

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

const taskAdmissionProfile = "acme/kimi/api"

func seedTaskAdmission(t *testing.T) (fix reservationFixture, binding *RuntimeBindingView) {
	t.Helper()
	f := seedReservation(t, func(c *domain.RuntimeCatalog) {
		account := c.Accounts["reserve"]
		account.QuotaPoolsByMode["api"] = account.QuotaPoolsByMode["subscription"]
		c.Accounts["reserve"] = account
		profile := c.Profiles["reserve"]
		profile.ExecutionMode, profile.Model = "api", "kimi-for-coding"
		c.Profiles[taskAdmissionProfile] = profile
		c.Profiles["owner-only-api"] = profile
		binding := c.Bindings["worker-b"]
		binding.PermittedProfiles = append(binding.PermittedProfiles, taskAdmissionProfile)
		c.Bindings["worker-b"] = binding
	})
	ctx := context.Background()
	enabled := true
	_, err := f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{
		IfRevision: 1, Enabled: &enabled, PermittedProfiles: []string{"preferred", "reserve", "preferred-b"},
	})
	require.NoError(t, err)
	view, err := f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	return f, view
}

func TestRuntimeTaskAdmissionSingleReservationAndCAS(t *testing.T) {
	ctx := context.Background()
	f, ordinary := seedTaskAdmission(t)
	task, lease := f.checkedOutTask(t)
	otherTask, otherLease := f.checkedOutTask(t)
	read := func(actor RuntimeActor, id uuid.UUID) (*RuntimeTaskAdmission, error) {
		return f.repo.TaskAdmission(ctx, f.owner, f.receiver, "worker-b", actor, taskAdmissionProfile, id)
	}
	baseline, err := read(f.receiverActor, task)
	require.NoError(t, err)
	require.Zero(t, baseline.Revision)
	require.False(t, baseline.Available)
	require.Equal(t, "worker-b", baseline.BindingRef)
	require.Equal(t, f.worker.AgentID, baseline.AgentID)
	require.Equal(t, task, baseline.TaskID)
	require.Equal(t, taskAdmissionProfile, baseline.ProfileID)
	require.Equal(t, "kimi-for-coding", baseline.Model)
	require.NotEmpty(t, baseline.Lane)
	require.Equal(t, f.catalog.Controllers["runner-a"].Host, baseline.Host)
	require.Equal(t, ordinary.Revision, baseline.CatalogRevision)
	require.Equal(t, ordinary.Digest, baseline.CatalogDigest)
	_, err = read(f.worker, task)
	requireReason(t, err, http.StatusNotFound, "")

	enabled, disabled := true, false
	set := func(in RuntimeTaskAdmissionInput) (*RuntimeTaskAdmission, error) {
		return f.repo.SetTaskAdmission(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, in)
	}
	in := RuntimeTaskAdmissionInput{IfCatalogRevision: baseline.CatalogRevision, AgentID: baseline.AgentID,
		TaskID: task, ProfileID: taskAdmissionProfile, Model: baseline.Model, Enabled: &enabled}
	_, err = f.repo.SetTaskAdmission(ctx, f.owner, f.receiver, "worker-b", f.worker, in)
	requireReason(t, err, http.StatusForbidden, "")
	wrong := in
	wrong.Model = "different-model"
	_, err = set(wrong)
	requireReason(t, err, http.StatusConflict, "")
	wrong = in
	wrong.IfCatalogRevision++
	_, err = set(wrong)
	requireReason(t, err, http.StatusConflict, "")
	wrong = in
	wrong.ProfileID = "owner-only-api"
	_, err = set(wrong)
	requireReason(t, err, http.StatusConflict, "")
	_, err = f.repo.TaskAdmission(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, wrong.ProfileID, task)
	requireReason(t, err, http.StatusNotFound, "")

	applied, err := set(in)
	require.NoError(t, err)
	require.EqualValues(t, 1, applied.Revision)
	require.True(t, applied.Enabled)
	require.True(t, applied.Available)
	persisted, err := read(f.worker, task)
	require.NoError(t, err)
	require.Equal(t, applied, persisted)
	_, err = set(in)
	requireReason(t, err, http.StatusConflict, "")
	wrong = in
	wrong.TaskID = otherTask
	_, err = set(wrong)
	requireReason(t, err, http.StatusConflict, "")
	_, err = read(f.worker, otherTask)
	requireReason(t, err, http.StatusNotFound, "")
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{
		IfRevision: ordinary.Admission.Revision, Enabled: &enabled, PermittedProfiles: []string{"preferred", taskAdmissionProfile},
	})
	requireReason(t, err, http.StatusConflict, "")
	current, err := f.repo.Binding(ctx, f.owner, f.receiver, "worker-b", f.worker)
	require.NoError(t, err)
	require.Equal(t, ordinary, current, "scoped apply leaves the normal projection unchanged")

	acquire := f.acquireInput(t, taskAdmissionProfile, task, lease, "kimi", "kimi-1")
	acquire.ExpectedAdmissionRevision = applied.Revision
	require.Equal(t, applied.PoolSetDigest, acquire.ExpectedPoolSetDigest)
	refused := acquire
	refused.TaskID, refused.CheckoutRequestID, refused.IdempotencyKey = otherTask, &otherLease, "other-kimi"
	_, _, err = f.acquire(refused)
	requireReason(t, err, http.StatusForbidden, "profile_not_admitted")
	control, created, err := f.acquire(f.acquireInput(t, "preferred", otherTask, otherLease, "control", "control"))
	require.NoError(t, err)
	require.True(t, created, "the other task has a valid lease and can use ordinary admission")
	require.Equal(t, otherTask, control.TaskID)
	badLease := acquire
	badLease.CheckoutGeneration++
	_, _, err = f.acquire(badLease)
	requireReason(t, err, http.StatusConflict, "writer_lease_mismatch")
	stale := acquire
	stale.ExpectedAdmissionRevision++
	_, _, err = f.acquire(stale)
	requireReason(t, err, http.StatusConflict, "stale_revision")

	type outcome struct {
		result  *domain.RuntimeReservation
		created bool
		err     error
	}
	var attempts [2]outcome
	var wg sync.WaitGroup
	for i, key := range []string{"kimi-1", "kimi-2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			request := acquire
			request.IdempotencyKey = key
			attempts[i].result, attempts[i].created, attempts[i].err = f.acquire(request)
		}()
	}
	wg.Wait()
	winner := 0
	if !attempts[0].created {
		winner = 1
	}
	require.True(t, attempts[winner].created)
	require.NoError(t, attempts[winner].err)
	requireReason(t, attempts[1-winner].err, http.StatusConflict, "task_admission_already_reserved")
	reservation := attempts[winner].result
	stored, err := read(f.worker, task)
	require.NoError(t, err)
	require.Equal(t, &reservation.ReservationID, stored.ReservationID)
	require.False(t, stored.Available)

	replay := acquire
	if winner == 1 {
		replay.IdempotencyKey = "kimi-2"
	}
	same, created, err := f.acquire(replay)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, reservation.ReservationID, same.ReservationID)
	consume := domain.RuntimeConsumeInput{Fence: reservation.Fence, CheckoutGeneration: 1, RunLeaseSeconds: 120}
	first, err := f.repo.ConsumeReservation(ctx, f.owner, f.receiver, "worker-b", reservation.ReservationID, f.worker, consume)
	require.NoError(t, err)
	require.Equal(t, domain.RuntimeReservationConsumed, first.State)
	same, err = f.repo.ConsumeReservation(ctx, f.owner, f.receiver, "worker-b", reservation.ReservationID, f.worker, consume)
	require.NoError(t, err)
	require.Equal(t, first.ConsumeReceipt, same.ConsumeReceipt)
	released, err := f.repo.ReleaseReservation(ctx, f.owner, f.receiver, "worker-b", reservation.ReservationID, f.worker,
		domain.RuntimeReleaseInput{Fence: reservation.Fence, CheckoutRequestID: &lease, CheckoutGeneration: 1, Stopped: true,
			Proof: domain.RuntimeReleaseProof{Kind: domain.RuntimeProofNoChild}})
	require.NoError(t, err)
	require.Equal(t, domain.RuntimeReservationReleased, released.State)
	acquire.IdempotencyKey = "kimi-new"
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusConflict, "task_admission_already_reserved")

	in.Enabled = &disabled
	_, err = set(in)
	requireReason(t, err, http.StatusConflict, "")
	in.IfRevision = applied.Revision
	rollback, err := set(in)
	require.NoError(t, err)
	require.EqualValues(t, 2, rollback.Revision)
	require.False(t, rollback.Enabled)
	persisted, err = read(f.receiverActor, task)
	require.NoError(t, err)
	require.Equal(t, rollback, persisted)
	_, _, err = f.acquire(acquire)
	requireReason(t, err, http.StatusForbidden, "profile_not_admitted")
	in.Enabled, in.IfRevision = &enabled, rollback.Revision
	_, err = set(in)
	requireReason(t, err, http.StatusConflict, "")
}

func TestRuntimeTaskAdmissionRollbackFencesPendingConsume(t *testing.T) {
	ctx := context.Background()
	f, ordinary := seedTaskAdmission(t)
	task, lease := f.checkedOutTask(t)
	enabled, disabled := true, false
	in := RuntimeTaskAdmissionInput{IfCatalogRevision: ordinary.Revision, AgentID: f.worker.AgentID,
		TaskID: task, ProfileID: taskAdmissionProfile, Model: "kimi-for-coding", Enabled: &enabled}
	applied, err := f.repo.SetTaskAdmission(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, in)
	require.NoError(t, err)
	request := f.acquireInput(t, taskAdmissionProfile, task, lease, "kimi", "kimi")
	request.ExpectedAdmissionRevision = applied.Revision
	reservation, created, err := f.acquire(request)
	require.NoError(t, err)
	require.True(t, created)
	in.IfRevision, in.Enabled = applied.Revision, &disabled
	_, err = f.repo.SetTaskAdmission(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, in)
	require.NoError(t, err)

	// A later binding-wide approval must never revive the revoked reservation.
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{
		IfRevision: ordinary.Admission.Revision, Enabled: &enabled, PermittedProfiles: []string{"preferred", taskAdmissionProfile},
	})
	require.NoError(t, err)
	_, err = f.repo.ConsumeReservation(ctx, f.owner, f.receiver, "worker-b", reservation.ReservationID, f.worker,
		domain.RuntimeConsumeInput{Fence: reservation.Fence, CheckoutGeneration: 1, RunLeaseSeconds: 120})
	requireReason(t, err, http.StatusForbidden, "task_admission_inactive")
	stored, err := f.repo.GetReservation(ctx, f.owner, f.receiver, "worker-b", reservation.ReservationID, f.worker)
	require.NoError(t, err)
	require.Equal(t, domain.RuntimeReservationReserved, stored.State)
	require.Nil(t, stored.ConsumeReceipt)
}
