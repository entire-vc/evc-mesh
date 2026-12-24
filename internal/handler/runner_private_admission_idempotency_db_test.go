package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/privateadmission"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestRunnerPrivateAdmission_ConcurrentSubmitIdempotencyDB(t *testing.T) {
	for _, samePayload := range []bool{false, true} {
		name := "different-payload"
		if samePayload {
			name = "same-payload"
		}
		t.Run(name, func(t *testing.T) {
			f := newPAFixture(t, privateadmission.PolicyModeTest)
			secondGO := uuid.New()
			_, err := f.db.Exec(`INSERT INTO comments (id, task_id, author_id, author_type, body)
				SELECT $1, task_id, author_id, author_type, body FROM comments WHERE id = $2`, secondGO, f.goCommID)
			require.NoError(t, err)
			payloads := []string{f.submitPayload(nil), f.submitPayload(nil)}
			if !samePayload {
				payloads[1] = f.submitPayload(func(m map[string]any) {
					m["install_authorization_comment_id"] = secondGO.String()
				})
			}

			// Dedicated real DB connections let the observer identify exactly
			// which transaction holds the lock and which one is waiting for it.
			newHandler := func() (*RunnerPrivateAdmissionHandler, int) {
				db, err := sqlx.Connect("postgres", os.Getenv("DATABASE_URL"))
				require.NoError(t, err)
				db.SetMaxOpenConns(1)
				db.SetMaxIdleConns(1)
				t.Cleanup(func() { _ = db.Close() })
				var pid int
				require.NoError(t, db.Get(&pid, `SELECT pg_backend_pid()`))
				repo := postgres.NewRunnerPrivateAdmissionRepo(db, f.policy, f.store).WithClock(f.now)
				return NewRunnerPrivateAdmissionHandler(repo), pid
			}
			first, firstPID := newHandler()
			second, secondPID := newHandler()
			reachedRead := make(chan struct{}, 2)
			releaseRead := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseRead) }) }
			defer release()
			f.store.mu.Lock()
			f.store.onRead = func(key string) {
				if key == f.archKey {
					reachedRead <- struct{}{}
					<-releaseRead
				}
			}
			f.store.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			results := make([]*httptest.ResponseRecorder, 2)
			var requests sync.WaitGroup
			defer func() {
				release()
				requests.Wait()
			}()
			start := func(index int, h *RunnerPrivateAdmissionHandler, body string) {
				requests.Add(1)
				go func() {
					defer requests.Done()
					results[index] = f.call(h, h.Submit, http.MethodPost, "/", body, "concurrent-key", f.issuer, nil, func(c echo.Context) {
						c.SetRequest(c.Request().WithContext(ctx))
					})
				}()
			}
			start(0, first, payloads[0])
			select {
			case <-reachedRead:
			case <-ctx.Done():
				t.Fatal("first Submit did not reach artifact read")
			}
			start(1, second, payloads[1])
			// On the buggy code the second transaction reaches artifact read
			// after an empty key lookup. With serialization it must instead be
			// waiting on the first transaction's real PostgreSQL advisory lock.
			require.Eventually(t, func() bool {
				select {
				case <-reachedRead:
					return true
				default:
				}
				var blocked bool
				err := f.db.GetContext(ctx, &blocked, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity WHERE pid = $1 AND wait_event = 'advisory'
					AND $2 = ANY(pg_blocking_pids(pid)))`, secondPID, firstPID)
				return err == nil && blocked
			}, 5*time.Second, 5*time.Millisecond, "second Submit must be executing concurrently")
			release()
			requests.Wait()
			f.store.mu.Lock()
			f.store.onRead = nil
			f.store.mu.Unlock()
			a, b := results[0], results[1]
			var admissions, keys, receipts int
			require.NoError(t, f.db.Get(&admissions, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id = $1`, f.wsID))
			require.NoError(t, f.db.Get(&keys, `SELECT count(*) FROM runner_private_admission_idempotency WHERE workspace_id = $1`, f.wsID))
			require.NoError(t, f.db.Get(&receipts, `SELECT count(*) FROM runner_private_admission_receipts WHERE workspace_id = $1`, f.wsID))
			t.Logf("concurrent statuses=%d,%d durable admissions=%d keys=%d receipts=%d", a.Code, b.Code, admissions, keys, receipts)

			// Both payloads are valid independently; the conflicting request
			// succeeds with its own key and can then be replayed and re-read.
			for i, body := range payloads {
				key := []string{"control-a", "control-b"}[i]
				rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", body, key, f.issuer, nil, nil)
				require.Contains(t, []int{http.StatusOK, http.StatusCreated}, rec.Code, rec.Body.String())
				var admitted privateadmission.AdmissionResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &admitted))
				replay := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", body, key, f.issuer, nil, nil)
				require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
				var replayed privateadmission.AdmissionResponse
				require.NoError(t, json.Unmarshal(replay.Body.Bytes(), &replayed))
				require.True(t, replayed.Replayed)
				require.Equal(t, admitted.AdmissionID, replayed.AdmissionID)
				require.Equal(t, admitted.ReceiptID, replayed.ReceiptID)
				get := f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.issuer, map[string]string{"admission_id": admitted.AdmissionID.String()}, nil)
				require.Equal(t, http.StatusOK, get.Code, get.Body.String())
				var got privateadmission.AdmissionGetResponse
				require.NoError(t, json.Unmarshal(get.Body.Bytes(), &got))
				require.Equal(t, admitted.AdmissionID, got.AdmissionID)
				require.Equal(t, admitted.AdmissionSHA256, got.AdmissionSHA256)
			}
			if samePayload {
				require.Equal(t, http.StatusCreated, a.Code, a.Body.String())
				require.Equal(t, http.StatusOK, b.Code, b.Body.String())
			} else {
				require.Equal(t, http.StatusCreated, a.Code, a.Body.String())
				require.Equal(t, http.StatusConflict, b.Code, b.Body.String())
				require.Equal(t, privateadmission.CodeIdempotencyConflict, errCodeOf(t, b))
			}
			require.Equal(t, 1, admissions)
			require.Equal(t, 1, keys)
			require.Equal(t, 1, receipts)
		})
	}
}
