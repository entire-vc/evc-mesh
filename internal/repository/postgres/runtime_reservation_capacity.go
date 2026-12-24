package postgres

import (
	"context"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

func (t *runtimeAdmissionTarget) reservationPools(ctx context.Context, tx *sqlx.Tx, owner uuid.UUID, ref string, in domain.RuntimeAcquireInput, admissionRevision int64) ([]string, error) {
	pools, ok := t.catalog.RuntimeReservationPools(owner, ref, in.ProfileID)
	if !ok {
		return nil, runtimeReservationErr(http.StatusForbidden, "profile_not_admitted")
	}
	if in.ExpectedCatalogRevision != t.revision || in.ExpectedCatalogDigest != t.digest ||
		in.ExpectedAdmissionRevision != admissionRevision || in.ExpectedProfileRevision != domain.RuntimeProfileRevision(t.revision) ||
		in.ExpectedPoolSetDigest != domain.RuntimePoolSetDigest(pools) {
		return nil, runtimeReservationErr(http.StatusConflict, "stale_revision")
	}
	// A paused, stale or silent controller cannot admit new work.
	if err := t.checkReservationController(ctx, tx, in.ProfileID); err != nil {
		return nil, err
	}
	return pools, nil
}

func (t *runtimeAdmissionTarget) acquireCandidate(receiver uuid.UUID, ref string, in domain.RuntimeAcquireInput) *runtimeReservationRow {
	row := &runtimeReservationRow{
		TaskID: in.TaskID, WorkspaceID: receiver, AgentID: t.binding.Binding.AgentID, IntegrationID: t.connection.ID,
		BindingRef: ref, ProfileRef: in.ProfileID, CheckoutGeneration: in.CheckoutGeneration,
		CatalogRevision: t.revision, CatalogDigest: t.digest, GrantID: t.binding.Binding.GrantID,
		ControllerRef: t.catalog.Profiles[in.ProfileID].ControllerRef, WorkerRef: in.WorkerRef,
	}
	if in.CheckoutRequestID != nil {
		row.CheckoutRequestID = uuid.NullUUID{UUID: *in.CheckoutRequestID, Valid: true}
	}
	if in.W3WriterReservationID != nil {
		row.W3WriterReservationID = uuid.NullUUID{UUID: *in.W3WriterReservationID, Valid: true}
	}
	return row
}

// checkReservationCapacity uses the same occupancy rules for acquire and for a
// read-only snapshot. Acquire holds the agent lock and takes the sorted pool
// locks before choosing slots. The snapshot takes no reservation locks.
func (t *runtimeAdmissionTarget) checkReservationCapacity(ctx context.Context, tx *sqlx.Tx, owner uuid.UUID, row *runtimeReservationRow, pools []string, lock bool) (map[string]int, error) {
	var limit int
	err := tx.GetContext(ctx, &limit, `SELECT max_concurrent_tasks FROM agents WHERE id=$1 AND deleted_at IS NULL`, row.AgentID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, runtimeReservationErr(http.StatusLocked, "identity_cap_unset")
	}
	occupancy := runtimeActiveReservation
	if lock {
		occupancy = "r.state IN ('reserved','consumed')" // acquire already swept expired rows
	}
	var active int
	err = tx.GetContext(ctx, &active, `SELECT count(*) FROM runtime_reservations r WHERE r.agent_id=$1 AND `+occupancy, row.AgentID)
	if err != nil {
		return nil, err
	}
	if active >= limit {
		return nil, runtimeReservationErr(http.StatusConflict, "identity_cap_reached")
	}
	var busy struct {
		Task   bool `db:"task"`
		Worker bool `db:"worker"`
	}
	err = tx.GetContext(ctx, &busy, `SELECT
 (NOT $6::boolean AND EXISTS (SELECT 1 FROM runtime_reservations r WHERE r.task_id=$1 AND `+occupancy+`
         AND r.w3_writer_reservation_id IS NULL AND (r.ops_prechange_owner_id IS NOT NULL)=$5)) AS task,
 EXISTS (SELECT 1 FROM runtime_reservations r WHERE r.integration_id=$2 AND r.controller_ref=$3 AND r.worker_ref=$4 AND `+occupancy+`) AS worker`,
		row.TaskID, row.IntegrationID, row.ControllerRef, row.WorkerRef, row.OpsPrechangeOwnerID.Valid, row.W3WriterReservationID.Valid)
	if err != nil {
		return nil, err
	}
	if busy.Task {
		if row.OpsPrechangeOwnerID.Valid {
			return nil, runtimeReservationErr(http.StatusConflict, "ops_prechange_active")
		}
		return nil, runtimeTaskWriterActive(ctx, tx, row.TaskID)
	}
	if busy.Worker {
		return nil, runtimeReservationErr(http.StatusConflict, "worker_active")
	}
	return t.checkReservationPoolSlots(ctx, tx, owner, row, pools, lock)
}

func (t *runtimeAdmissionTarget) checkReservationPoolSlots(ctx context.Context, tx *sqlx.Tx, owner uuid.UUID, row *runtimeReservationRow, pools []string, lock bool) (map[string]int, error) {
	capacity := make(map[string]int, len(t.catalog.Pools)+1)
	for _, pool := range t.catalog.Pools {
		capacity[domain.RuntimeCanonicalPoolID(owner, pool)] = pool.MaxConcurrency
	}
	logicalPool := ""
	if limit, limited := t.binding.ReservationLimits[row.ProfileRef]; limited {
		logicalPool = domain.RuntimeBindingPoolID(owner, row.BindingRef, row.ProfileRef)
		capacity[logicalPool] = limit.MaxConcurrency
	}
	slots := make(map[string]int, len(pools))
	for _, pool := range pools {
		if lock {
			_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runtime-pool:'||$1, 0))`, pool)
			if err != nil {
				return nil, err
			}
		}
		var used []int
		query := `SELECT c.slot FROM runtime_reservation_pool_claims c WHERE c.pool_id=$1`
		if !lock {
			query += ` AND NOT EXISTS (SELECT 1 FROM runtime_reservations r
 WHERE r.id=c.reservation_id AND r.state='reserved' AND r.expires_at<=now())`
		}
		err := tx.SelectContext(ctx, &used, query, pool)
		if err != nil {
			return nil, err
		}
		occupied := len(used)
		if pool == logicalPool {
			legacy, occupancyErr := runtimePreLimitOccupancy(ctx, tx, row.IntegrationID, row.BindingRef, []string{row.ProfileRef}, uuid.Nil, lock)
			if occupancyErr != nil {
				return nil, occupancyErr
			}
			if len(legacy) > 0 {
				occupied += legacy[0].Used
			}
		}
		if occupied >= capacity[pool] {
			return nil, runtimeReservationErr(http.StatusConflict, "pool_exhausted")
		}
		if lock {
			slot := 1
			for slices.Contains(used, slot) {
				slot++
			}
			slots[pool] = slot
		}
	}
	return slots, nil
}
