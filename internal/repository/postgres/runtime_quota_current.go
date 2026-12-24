package postgres

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

type CurrentQuotaPool = repository.CurrentQuotaPool

type CurrentQuotaWindow = repository.CurrentQuotaWindow

// QuotaCurrent reads a consistent snapshot of the workspace's catalog, reporter
// grants, and latest observations. Access is the same as for QuotaAnalytics.
func (r *RuntimeRepo) QuotaCurrent(ctx context.Context, ws uuid.UUID, actor RuntimeActor) ([]CurrentQuotaPool, error) {
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = runtimeCatalogEditor(ctx, tx, ws, actor); err != nil {
		return nil, err
	}
	connection, err := runtimeConnection(ctx, tx, ws, false)
	if err != nil {
		return nil, err
	}
	out := []CurrentQuotaPool{}
	if connection == nil {
		return out, nil
	}
	catalog, err := domain.ParseRuntimeCatalog(connection.Config)
	if err != nil {
		return nil, err
	}
	var latest map[string]map[string]domain.RuntimeQuotaView
	if connection.IsActive {
		latest, err = currentQuotaObservations(ctx, tx, connection.ID, ws, catalog, time.Now())
		if err != nil {
			return nil, err
		}
	}
	for _, pool := range slices.Sorted(maps.Keys(catalog.Pools)) {
		windows := make([]CurrentQuotaWindow, 0, len(latest[pool]))
		for _, window := range slices.Sorted(maps.Keys(latest[pool])) {
			o := latest[pool][window]
			windows = append(windows, CurrentQuotaWindow{
				Window: o.Window, Unit: o.Unit, UsedFraction: o.UsedFraction, Remaining: o.Remaining,
				Status: o.Status, ObservedAt: o.ObservedAt, ResetAt: o.ResetAt, Stale: o.Stale, ErrorKind: o.ErrorKind,
			})
		}
		out = append(out, CurrentQuotaPool{QuotaPoolRef: QuotaPoolRef{Pool: pool, Provider: catalog.Pools[pool].Provider}, Windows: windows})
	}
	return out, nil
}

func currentQuotaObservations(ctx context.Context, q sqlx.QueryerContext, integration, ws uuid.UUID, catalog *domain.RuntimeCatalog, now time.Time) (map[string]map[string]domain.RuntimeQuotaView, error) {
	latest := make(map[string]map[string]domain.RuntimeQuotaView)
	// At equal observed_at, the lexically first controller wins.
	for _, ref := range slices.Sorted(maps.Keys(catalog.Controllers)) {
		controller := catalog.Controllers[ref]
		if !controller.Enabled {
			continue
		}
		pools := controllerPoolSet(catalog, ref)
		if len(pools) == 0 {
			continue
		}
		fingerprint, err := quotaReporterFingerprint(ctx, q, ws, controller.ReporterGrantID)
		if err != nil {
			return nil, err
		}
		if fingerprint == "" {
			continue
		}
		list, err := quotaList(ctx, q, integration, ref, controller.ReporterGrantID, fingerprint, now)
		if err != nil {
			return nil, err
		}
		for _, o := range list.Observations {
			if !pools[o.Pool] || o.Provider != catalog.Pools[o.Pool].Provider {
				continue
			}
			windows := latest[o.Pool]
			if windows == nil {
				windows = make(map[string]domain.RuntimeQuotaView)
				latest[o.Pool] = windows
			}
			if previous, ok := windows[o.Window]; !ok || o.ObservedAt.After(previous.ObservedAt) {
				windows[o.Window] = o
			}
		}
	}
	return latest, nil
}
