package handler

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatEmit_LogsWarningOnlyOnError(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	chatEmit("chat.message", nil)
	assert.Empty(t, buf.String())

	chatEmit("chat.message", errors.New("publish failed"))
	logs := buf.String()
	assert.Contains(t, logs, "chat event publish failed")
	assert.Contains(t, logs, "event=chat.message")
}

func TestKeepMetadataHandler_GetBadRequestLogsFailure(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	e := echo.New()
	h := NewKeepMetadataHandler(nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/ws/secrets/s/keep-metadata?bad=1", http.NoBody)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.Get(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, buf.String(), "keep metadata failed")
	assert.Contains(t, buf.String(), "why=bad_request")
}
