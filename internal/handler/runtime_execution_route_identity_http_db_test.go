package handler

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func executionIdentityRequest(t *testing.T, f *execFixture, gen, seq int64, turn string, identity map[string]any) map[string]any {
	t.Helper()
	now := time.Now()
	model := ""
	if turn == "t1" {
		model = "old-model"
	}
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(f.reportBody("boot-1", gen, seq, now.Add(-time.Second), execAttempt{
		id: "a1", turn: turn, state: "running", model: model, observed: now.Add(-2 * time.Second),
	})), &payload))
	a := payload["attempts"].([]any)[0].(map[string]any)
	a["resolved_route"].(map[string]any)["harness"] = "pi"
	for k, v := range identity {
		a["resolved_route"].(map[string]any)[k] = v
	}
	if turn == "t1" {
		a["observed"].(map[string]any)["effort"] = "high"
	}
	return payload
}

func postExecutionIdentity(t *testing.T, f *execFixture, payload map[string]any) (code int, raw string) {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	code, _, raw = f.do(http.MethodPost, f.execBase+"/execution-reports", string(body), f.reporterHdrs)
	return code, raw
}

func TestExecutionReportHTTPRouteIdentityRoundTripAndResume(t *testing.T) {
	f := newExecFixture(t)
	code, gen := f.register("boot-1")
	require.Equal(t, http.StatusOK, code)
	for i, identity := range []map[string]any{
		{"provider": "anthropic", "account_ref": "anthropic/default", "route_generation": "185"},
		{"provider": "google", "account_ref": "google/gemini", "route_generation": "000185.0100"},
		{}, // A later legacy publisher clears the identity instead of inheriting it.
	} {
		turn := []string{"t1", "t2", "t3"}[i]
		payload := executionIdentityRequest(t, f, gen, int64(i+1), turn, identity)
		code, raw := postExecutionIdentity(t, f, payload)
		require.Equal(t, http.StatusOK, code, raw)
		code, out := f.read("", f.receiver)
		require.Equal(t, http.StatusOK, code)
		attempts := attemptsOf(t, out, 0)
		require.Len(t, attempts, 1)
		a := attempts[0]
		require.Equal(t, turn, a["turn_id"])
		route := a["resolved_route"].(map[string]any)
		for _, key := range []string{"provider", "account_ref", "route_generation"} {
			if identity[key] == nil {
				require.NotContains(t, route, key)
			} else {
				require.Equal(t, identity[key], route[key])
			}
		}
		observed := a["observed"].(map[string]any)
		if i == 0 {
			require.Equal(t, "old-model", observed["model"])
			require.Equal(t, "high", observed["effort"])
		} else {
			require.Nil(t, observed["model"], "selected model must not restore the previous observation")
			require.Nil(t, observed["effort"])
			require.Equal(t, "unknown", a["freshness"])
		}
		// The identity participates in replay hashing, not just validation/read.
		if i == 0 {
			payload["attempts"].([]any)[0].(map[string]any)["resolved_route"].(map[string]any)["route_generation"] = "186"
			code, raw = postExecutionIdentity(t, f, payload)
			require.Equal(t, http.StatusConflict, code, raw)
		}
	}
	var cleared bool
	require.NoError(t, f.db.Get(&cleared, `SELECT route_provider IS NULL AND route_account_ref IS NULL AND route_generation IS NULL FROM runtime_execution_attempts WHERE workspace_id=$1`, f.runtimeHTTP.receiver))
	require.True(t, cleared)
}

func TestExecutionReportHTTPRouteIdentityRejectsAtomically(t *testing.T) {
	f := newExecFixture(t)
	code, gen := f.register("boot-1")
	require.Equal(t, http.StatusOK, code)
	claude := map[string]any{"provider": "anthropic", "account_ref": "anthropic/default", "route_generation": "185"}
	gemini := map[string]any{"provider": "google", "account_ref": "google/gemini", "route_generation": "185.1"}
	code, raw := postExecutionIdentity(t, f, executionIdentityRequest(t, f, gen, 1, "t1", claude))
	require.Equal(t, http.StatusOK, code, raw)
	batch := func(overrides map[string]any) map[string]any {
		payload := executionIdentityRequest(t, f, gen, 2, "t2", gemini)
		second := executionIdentityRequest(t, f, gen, 2, "t2", gemini)["attempts"].([]any)[0].(map[string]any)
		second["attempt_id"] = "a2"
		for k, v := range overrides {
			second["resolved_route"].(map[string]any)[k] = v
		}
		payload["attempts"] = append(payload["attempts"].([]any), second)
		return payload
	}
	for name, invalid := range map[string]map[string]any{
		"unsafe account":       {"account_ref": "google/gemini/sk-test-secret"},
		"unsafe generation":    {"route_generation": "sk-test-secret"},
		"incompatible pair":    {"provider": "anthropic"},
		"unsupported provider": {"provider": "openai"},
		"numeric generation":   {"route_generation": 185.1},
		"zero generation":      {"route_generation": "00.0"},
		"multiline generation": {"route_generation": "185\n"},
	} {
		t.Run(name, func(t *testing.T) {
			rejectCode, rejectRaw := postExecutionIdentity(t, f, batch(invalid))
			require.Equal(t, http.StatusBadRequest, rejectCode, rejectRaw)
			require.NotContains(t, rejectRaw, "sk-test-secret")
			require.Equal(t, 1, f.storedAttempts(), "neither valid upsert nor invalid insert may take effect")
			readCode, out := f.read("", f.receiver)
			require.Equal(t, http.StatusOK, readCode)
			a := attemptsOf(t, out, 0)[0]
			require.Equal(t, "t1", a["turn_id"])
			require.Equal(t, "185", a["resolved_route"].(map[string]any)["route_generation"])
		})
	}
	// The exact same sequence and two-attempt batch succeeds once corrected.
	code, raw = postExecutionIdentity(t, f, batch(nil))
	require.Equal(t, http.StatusOK, code, raw)
	require.Equal(t, 2, f.storedAttempts())
	code, out := f.read("", f.receiver)
	require.Equal(t, http.StatusOK, code)
	for _, a := range attemptsOf(t, out, 0) {
		require.Equal(t, "google/gemini", a["resolved_route"].(map[string]any)["account_ref"])
		require.Nil(t, a["observed"].(map[string]any)["model"])
	}
}
