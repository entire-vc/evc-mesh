package apierror

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaErrorsAndCatalog(t *testing.T) {
	qErr := QuotaExceeded("agents", 10, 10, "starter", "https://billing.example.com/upgrade")
	assert.Equal(t, http.StatusPaymentRequired, qErr.StatusCode())
	assert.Equal(t, CodeQuotaExceeded, qErr.ErrorCode)
	raw, err := json.Marshal(qErr)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"code": 402,
		"error_code": "quota_exceeded",
		"message": "quota exceeded for agents (10/10)",
		"context": {
			"resource": "agents",
			"current": 10,
			"limit": 10,
			"plan_id": "starter",
			"upgrade_url": "https://billing.example.com/upgrade"
		}
	}`, string(raw))

	for _, tc := range []*Error{
		PaymentRequired(""),
		qErr,
		WorkspaceCreationDisabled(),
		WorkspaceDeletionDisabled(),
		WorkspaceReadOnly("expired"),
	} {
		_, ok := Lookup(tc.ErrorCode, "en")
		assert.True(t, ok, "missing catalog entry for %q", tc.ErrorCode)
	}

	ro := WorkspaceReadOnly("expired")
	assert.Equal(t, http.StatusForbidden, ro.StatusCode())
	assert.Equal(t, CodeWorkspaceReadOnly, ro.ErrorCode)
	assert.Equal(t, map[string]any{"reason": "expired"}, ro.Context)

	direct402, err := json.Marshal(&Error{Code: http.StatusPaymentRequired, Message: "upgrade"})
	require.NoError(t, err)
	assert.Contains(t, string(direct402), `"error_code":"payment_required"`)
}
