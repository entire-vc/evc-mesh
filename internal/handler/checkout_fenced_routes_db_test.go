package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func checkoutSnapshot(t *testing.T, f *turnFixture, id uuid.UUID) domain.CheckoutLease {
	t.Helper()
	var lease domain.CheckoutLease
	require.NoError(t, f.db.Get(&lease, `SELECT checked_out_by, checkout_token, checkout_expires,
		checkout_acquired_at, checkout_session_id, checkout_request_id, checkout_generation FROM tasks WHERE id=$1`, id))
	return lease
}

type fencedRouteSnapshot struct {
	Turns turnCounts
	Links []domain.VCSLink
	Lease domain.CheckoutLease
}

func fencedRouteState(t *testing.T, f *turnFixture) fencedRouteSnapshot {
	t.Helper()
	links, err := postgres.NewVCSLinkRepo(f.db).ListByTask(t.Context(), f.task)
	require.NoError(t, err)
	return fencedRouteSnapshot{Turns: f.counts(t), Links: links, Lease: checkoutSnapshot(t, f, f.task)}
}

func TestCheckoutFencedRoutes_DB(t *testing.T) {
	for _, path := range []string{"/wait", "/next", "/vcs-links"} {
		t.Run(path[1:], func(t *testing.T) {
			f := newTurnFixture(t)
			ctx := t.Context()
			taskRepo := postgres.NewTaskRepo(f.db)
			var body map[string]any
			wantStatus := http.StatusCreated
			switch path {
			case "/wait":
				body = map[string]any{"on": "card", "target_task_id": f.other}
			case "/next":
				body = map[string]any{"note": "integration test"}
				wantStatus = http.StatusOK
			case "/vcs-links":
				body = map[string]any{"provider": "gitlab", "link_type": "pr", "external_id": "31",
					"url": "https://git.example/g/p/-/merge_requests/31"}
			}
			refuse := func(actor, token uuid.UUID) {
				t.Helper()
				before := fencedRouteState(t, f)
				res := f.postWithHeaders(ctx, actor, path, body, map[string]string{HeaderCheckoutToken: token.String()})
				require.Equal(t, http.StatusConflict, res.Code, res.Body.String())
				require.Equal(t, "checkout_precondition_failed", errorCode(t, res))
				require.Equal(t, before, fencedRouteState(t, f))
			}

			previous := checkoutSnapshot(t, f, f.task)
			_, err := taskRepo.CompareReleaseCheckout(ctx, f.task, domain.CheckoutExpectation{Token: previous.Token})
			require.NoError(t, err)
			require.Nil(t, checkoutSnapshot(t, f, f.task).Token)
			refuse(f.agent, *previous.Token)

			f.checkout(t, f.task, f.agent)
			current := checkoutSnapshot(t, f, f.task)
			require.Greater(t, current.Generation, previous.Generation)
			refuse(f.agent, *previous.Token)
			f.checkout(t, f.other, f.agent)
			foreign := checkoutSnapshot(t, f, f.other)
			refuse(f.agent, *foreign.Token)
			require.Equal(t, foreign, checkoutSnapshot(t, f, f.other))
			refuse(f.agent2, *current.Token)

			// A takeover holds the actual tasks row while the old request arrives.
			// Observe the database lock wait before committing the new generation.
			before := fencedRouteState(t, f)
			tx, err := f.db.BeginTxx(ctx, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback() })
			var takeoverPID int
			require.NoError(t, tx.Get(&takeoverPID, "SELECT pg_backend_pid()"))
			newToken := uuid.New()
			_, err = tx.Exec(`UPDATE tasks SET checkout_token=$2, checkout_generation=checkout_generation+1,
				checkout_expires=now()+interval '5 minutes' WHERE id=$1`, f.task, newToken)
			require.NoError(t, err)
			raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			raced := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				raced <- f.postWithHeaders(raceCtx, f.agent, path, body, map[string]string{HeaderCheckoutToken: current.Token.String()})
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				err := f.db.GetContext(raceCtx, &waiting, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
					WHERE $1=ANY(pg_blocking_pids(pid)))`, takeoverPID)
				return err == nil && waiting
			}, 5*time.Second, 10*time.Millisecond)
			require.NoError(t, tx.Commit())
			select {
			case res := <-raced:
				require.Equal(t, http.StatusConflict, res.Code, res.Body.String())
				require.Equal(t, "checkout_precondition_failed", errorCode(t, res))
			case <-raceCtx.Done():
				t.Fatal(raceCtx.Err())
			}
			afterRace := fencedRouteState(t, f)
			require.Equal(t, before.Turns, afterRace.Turns)
			require.Equal(t, before.Links, afterRace.Links)
			require.Equal(t, &newToken, afterRace.Lease.Token)
			require.Equal(t, before.Lease.Generation+1, afterRace.Lease.Generation)
			require.Equal(t, before.Lease.Holder, afterRace.Lease.Holder)

			key := uuid.NewString()
			headers := map[string]string{HeaderCheckoutToken: newToken.String(), mw.HeaderIdempotencyKey: key}
			first := f.postWithHeaders(ctx, f.agent, path, body, headers)
			require.Equal(t, wantStatus, first.Code, first.Body.String())
			written := fencedRouteState(t, f)
			switch path {
			case "/wait", "/next":
				var res domain.TurnCommandResult
				require.NoError(t, json.Unmarshal(first.Body.Bytes(), &res))
				require.NotNil(t, res.Outcome)
				var outcomeKind domain.TurnOutcomeKind
				require.NoError(t, f.db.Get(&outcomeKind, "SELECT kind FROM turn_outcomes WHERE id=$1 AND task_id=$2", res.Outcome.ID, f.task))
				require.Equal(t, before.Turns.Outcomes+1, written.Turns.Outcomes)
				if path == "/wait" {
					require.Equal(t, domain.TurnOutcomeWait, outcomeKind)
					require.True(t, res.Released)
					require.Nil(t, written.Lease.Token)
					require.NotNil(t, res.Wait)
					var target uuid.UUID
					require.NoError(t, f.db.Get(&target, "SELECT target_task_id FROM task_waits WHERE id=$1 AND task_id=$2", res.Wait.ID, f.task))
					require.Equal(t, f.other, target)
					require.Equal(t, before.Turns.Waits+1, written.Turns.Waits)
				} else {
					require.Equal(t, domain.TurnOutcomeNext, outcomeKind)
					require.False(t, res.Released)
					require.Equal(t, &newToken, written.Lease.Token)
					require.True(t, written.Lease.ExpiresAt.After(*afterRace.Lease.ExpiresAt))
				}
			case "/vcs-links":
				var res domain.VCSLink
				require.NoError(t, json.Unmarshal(first.Body.Bytes(), &res))
				require.Len(t, written.Links, 1)
				require.Equal(t, res.ID, written.Links[0].ID)
				require.Equal(t, body["url"], written.Links[0].URL)
				require.Equal(t, afterRace.Lease, written.Lease)
			}

			// Only the database receipt survives a lost response. Retry after
			// the checkout has already moved to its successor.
			f.checkout(t, f.task, f.agent)
			successor := fencedRouteState(t, f)
			replay := f.postWithHeaders(ctx, f.agent, path, body, headers)
			require.Equal(t, wantStatus, replay.Code, replay.Body.String())
			require.Equal(t, "true", replay.Header().Get(mw.HeaderIdempotentReplayed))
			require.JSONEq(t, first.Body.String(), replay.Body.String())
			require.Equal(t, successor, fencedRouteState(t, f))
			refuse(f.agent, newToken)
			if path == "/vcs-links" {
				body["status"] = "merged"
				refuse(f.agent, newToken)
				upsert := f.postWithHeaders(ctx, f.agent, path, body, map[string]string{
					HeaderCheckoutToken: successor.Lease.Token.String(), mw.HeaderIdempotencyKey: uuid.NewString(),
				})
				require.Equal(t, http.StatusOK, upsert.Code, upsert.Body.String())
				updated := fencedRouteState(t, f)
				require.Len(t, updated.Links, 1)
				require.Equal(t, successor.Links[0].ID, updated.Links[0].ID)
				require.EqualValues(t, "merged", updated.Links[0].Status)
				require.Equal(t, successor.Lease, updated.Lease)
			}
		})
	}
}
