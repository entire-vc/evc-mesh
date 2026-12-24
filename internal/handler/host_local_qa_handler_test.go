package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	mw "github.com/entire-vc/evc-mesh/internal/middleware"
)

func TestHostLocalQAHandler_NilPolicyFailsClosed(t *testing.T) {
	h := NewHostLocalQAHandler(nil, nil, nil, true)
	e := echo.New()
	deliveryID := uuid.NewString()

	for _, tc := range []struct {
		name   string
		fn     echo.HandlerFunc
		method string
		params map[string]string
	}{
		{"send", h.SendDelivery, http.MethodPost, nil},
		{"get", h.GetDelivery, http.MethodGet, map[string]string{"delivery_id": deliveryID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/", strings.NewReader("{}"))
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
			c.Set(mw.ContextKeyAgentID, uuid.New())
			c.Set(mw.ContextKeyWorkspaceID, uuid.New())
			for k, v := range tc.params {
				c.SetParamNames(k)
				c.SetParamValues(v)
			}
			require.NoError(t, tc.fn(c))
			require.Equal(t, http.StatusForbidden, rec.Code)
			var errResp struct {
				Details string `json:"details"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			require.Equal(t, "host_local_qa_disabled", errResp.Details)
		})
	}
	require.Error(t, h.disabled())
}
