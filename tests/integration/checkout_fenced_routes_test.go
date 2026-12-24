//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTaskRoutes_CheckoutFencedWrites(t *testing.T) {
	tn := newTenant(t, "checkout-fence")
	agentID, agentKey := tn.env.CreateAgent(t, tn.wsID, "checkout fence writer")
	enrollment := tn.env.Post(t, "/api/v1/projects/"+tn.projectID+"/members/agents",
		map[string]any{"agent_id": agentID, "role": "member"})
	require.Equal(t, http.StatusCreated, enrollment.StatusCode, string(tn.env.ReadBody(t, enrollment)))

	for _, endpoint := range []struct {
		suffix string
		body   map[string]any
		status int
	}{
		{"/wait", map[string]any{"on": "card", "target_task_id": tn.otherTask}, http.StatusCreated},
		{"/next", map[string]any{"note": "verified on the REST API"}, http.StatusOK},
		{"/vcs-links", map[string]any{"provider": "gitlab", "link_type": "pr", "external_id": "31",
			"url": "https://git.example/group/project/-/merge_requests/31"}, http.StatusCreated},
	} {
		t.Run(endpoint.suffix[1:], func(t *testing.T) {
			taskID := tn.createID(t, http.MethodPost, "/api/v1/projects/"+tn.projectID+"/tasks",
				map[string]any{"title": "checkout fence " + endpoint.suffix, "assignee_id": agentID, "assignee_type": "agent"})
			path := "/api/v1/tasks/" + taskID
			checkout := tn.env.PostWithAgentKey(t, path+"/checkout", agentKey, map[string]any{})
			require.Equal(t, http.StatusOK, checkout.StatusCode)
			var lease struct {
				Token string `json:"checkout_token"`
			}
			tn.env.DecodeJSON(t, checkout, &lease)
			require.NotEmpty(t, lease.Token)
			body, err := json.Marshal(endpoint.body)
			require.NoError(t, err)
			post := func(token, key string) (*http.Response, string) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tn.env.BaseURL+path+endpoint.suffix, bytes.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Agent-Key", agentKey)
				req.Header.Set("X-Mesh-Checkout-Token", token)
				req.Header.Set("Idempotency-Key", key)
				resp, err := tn.env.HTTPClient.Do(req)
				require.NoError(t, err)
				return resp, string(tn.env.ReadBody(t, resp))
			}

			key := uuid.NewString()
			refused, refusal := post(uuid.NewString(), key)
			require.Equal(t, http.StatusConflict, refused.StatusCode, refusal)
			var problem struct {
				Code string `json:"error_code"`
			}
			require.NoError(t, json.Unmarshal([]byte(refusal), &problem))
			require.Equal(t, "checkout_precondition_failed", problem.Code)

			first, written := post(lease.Token, key)
			require.Equal(t, endpoint.status, first.StatusCode, written)
			replay, repeated := post(lease.Token, key)
			require.Equal(t, endpoint.status, replay.StatusCode, repeated)
			require.Equal(t, "true", replay.Header.Get("Idempotent-Replayed"))
			require.JSONEq(t, written, repeated)
		})
	}
}
