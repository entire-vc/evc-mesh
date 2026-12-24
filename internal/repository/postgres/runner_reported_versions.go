package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const runnerReportDeadlineSQL = `rep.received_at + make_interval(secs => COALESCE(NULLIF((ctrl.config->>'heartbeat_max_age_seconds')::int, 0), 120))`

// reportedRunnerVersionsSQL lists the distinct non-empty versions in this
// instance's fresh controller reports. A report is fresh for the controller's
// heartbeat_max_age_seconds in the latest catalog revision of its integration
// (120 s when missing), the same window effectiveControllerSQL gives a derived
// lease. agent_controllers.version is not read: a lease is renewed without its
// announced version, so it keeps a long-gone release alive.
const reportedRunnerVersionsSQL = `SELECT DISTINCT rep.report->>'version'
	FROM runtime_controller_reports rep
	LEFT JOIN LATERAL (SELECT config->'controllers'->rep.controller_ref AS config FROM runtime_catalog_revisions
		WHERE integration_id = rep.integration_id ORDER BY revision DESC LIMIT 1) ctrl ON true
	WHERE NULLIF(rep.report->>'version', '') IS NOT NULL
		AND ` + runnerReportDeadlineSQL + ` > now()`

// ReportedRunnerVersions is the Agent Runner versions the controllers of this
// instance report running now, in no particular order.
func (r *InstalledExtensionRepo) ReportedRunnerVersions(ctx context.Context) ([]string, error) {
	var out []string
	if err := r.db.SelectContext(ctx, &out, reportedRunnerVersionsSQL); err != nil {
		return nil, fmt.Errorf("reported runner versions: %w", err)
	}
	return out, nil
}

const runnerAdoptionFloorConflict = "every enabled Runner controller must have a fresh current report at target_version"

const runnerAdoptionLatestSQL = `SELECT DISTINCT ON (integration_id) integration_id, revision, digest, config, enabled
	FROM runtime_catalog_revisions ORDER BY integration_id, revision DESC`

// The runtime liveness checks run under locks before the catalog UPDATE. Recheck
// the version and heartbeat against the UPDATE's own statement time.
const runnerAdoptionFloorSQL = `WITH latest AS (` + runnerAdoptionLatestSQL + `), controllers AS (
		SELECT latest.integration_id, c.key AS ref, c.value AS config
		FROM latest CROSS JOIN LATERAL jsonb_each(NULLIF(latest.config->'controllers', 'null'::jsonb)) c
		WHERE latest.enabled AND c.value->>'enabled' = 'true'
	)
	SELECT COALESCE(bool_and(COALESCE(
		rep.report->>'version' = $2 AND rep.received_at <= statement_timestamp()
		AND rep.received_at + make_interval(secs => (ctrl.config->>'heartbeat_max_age_seconds')::int)
		    > statement_timestamp(), false)), false)
	FROM controllers ctrl LEFT JOIN runtime_controller_reports rep
	ON rep.integration_id = ctrl.integration_id AND rep.controller_ref = ctrl.ref`

func verifyRunnerAdoptionFloor(ctx context.Context, tx *sqlx.Tx) error {
	err := checkRunnerAdoptionReports(ctx, tx)
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return apierror.Conflict("Runner reports, runtime catalog or reporter grants are changing; verify the live floor again")
	}
	return err
}

func checkRunnerAdoptionReports(ctx context.Context, tx *sqlx.Tx) error {
	// The floor spans all controllers. A row lock would miss inserts and new
	// catalog revisions. Block writes to both inputs until the metadata CAS
	// commits, and fail closed if a writer already holds either relation.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE runtime_catalog_revisions, runtime_controller_reports IN SHARE MODE NOWAIT`); err != nil {
		return err
	}

	var revisions []struct {
		ID          uuid.UUID `db:"id"`
		WorkspaceID uuid.UUID `db:"workspace_id"`
		Revision    int64     `db:"revision"`
		Digest      string    `db:"digest"`
		Config      []byte    `db:"config"`
	}
	const enabledRevisions = `WITH latest AS (` + runnerAdoptionLatestSQL + `)
		SELECT conn.id, conn.workspace_id, latest.revision, latest.digest, latest.config
		FROM latest JOIN integration_configs conn ON conn.id = latest.integration_id
		WHERE latest.enabled ORDER BY conn.id FOR SHARE OF conn NOWAIT`
	if err := tx.SelectContext(ctx, &revisions, enabledRevisions); err != nil {
		return err
	}

	const lockReporter = `SELECT g.id FROM agent_workspace_grants g
		JOIN agents a ON a.id = g.agent_id JOIN workspaces w ON w.id = g.workspace_id
		WHERE g.id = $1 AND w.id = $2 FOR SHARE OF g, a, w NOWAIT`
	for _, revision := range revisions {
		var catalog domain.RuntimeCatalog
		if err := json.Unmarshal(revision.Config, &catalog); err != nil {
			return apierror.Conflict(runnerAdoptionFloorConflict)
		}
		connection := domain.IntegrationConfig{ID: revision.ID, WorkspaceID: revision.WorkspaceID}
		for ref, controller := range catalog.Controllers {
			if !controller.Enabled {
				continue
			}
			// Pin the reporter's scope and lifecycle through commit. The
			// ordinary liveness check validates the exact grant and fingerprint.
			var grantID uuid.UUID
			lockErr := tx.GetContext(ctx, &grantID, lockReporter, controller.ReporterGrantID, connection.WorkspaceID)
			if errors.Is(lockErr, sql.ErrNoRows) {
				return apierror.Conflict(runnerAdoptionFloorConflict)
			}
			if lockErr != nil {
				return lockErr
			}
			state, err := runtimeControllerLiveness(ctx, tx, &connection, &catalog, ref, revision.Revision, revision.Digest)
			if err != nil {
				return err
			}
			if state != domain.RuntimeControllerCurrent {
				return apierror.Conflict(runnerAdoptionFloorConflict)
			}
		}
	}
	return nil
}
