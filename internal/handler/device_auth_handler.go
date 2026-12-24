package handler

import (
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/redis/go-redis/v9"

	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// DeviceAuthRateLimits configures per-IP (or global fallback when the client IP
// is untrusted) budgets for the two public Device Authorization endpoints.
type DeviceAuthRateLimits struct {
	Enabled   bool
	IPTrusted bool
	Redis     *redis.Client
	StartRPM  int
	PollRPM   int
}

func deviceAuthStartGlobalKey(echo.Context) string { return "global:device-auth-start" }
func deviceAuthPollGlobalKey(echo.Context) string  { return "global:device-auth-poll" }

// StartLimiter builds the mw.RateLimitConfig for POST /api/v1/auth/device/start.
// Every call creates a row in device_auth_codes, so when IPTrusted is false it
// falls back to a bounded global bucket rather than disabling protection.
func (l DeviceAuthRateLimits) StartLimiter() mw.RateLimitConfig {
	keyFunc := mw.RateLimitKeyByIP
	if !l.IPTrusted {
		keyFunc = deviceAuthStartGlobalKey
	}
	return mw.RateLimitConfig{
		Enabled:     l.Enabled,
		RPM:         l.StartRPM,
		KeyFunc:     keyFunc,
		RedisClient: l.Redis,
		Name:        "device-auth-start",
	}
}

// PollLimiter builds the mw.RateLimitConfig for POST /api/v1/auth/device/poll.
// Per-device slow_down is enforced in Postgres on top of this HTTP budget.
// When IPTrusted is false it falls back to a bounded global bucket rather than
// leaving the public endpoint unthrottled.
func (l DeviceAuthRateLimits) PollLimiter() mw.RateLimitConfig {
	keyFunc := mw.RateLimitKeyByIP
	if !l.IPTrusted {
		keyFunc = deviceAuthPollGlobalKey
	}
	return mw.RateLimitConfig{
		Enabled:     l.Enabled,
		RPM:         l.PollRPM,
		KeyFunc:     keyFunc,
		RedisClient: l.Redis,
		Name:        "device-auth-poll",
	}
}

// DeviceAuthHandler serves the RFC 8628 Device Authorization Flow endpoints:
//   - public: POST /api/v1/auth/device/start, POST /api/v1/auth/device/poll
//   - interactive JWT (mw.RequireUserAuth()): GET /api/v1/auth/device/info,
//     POST /api/v1/auth/device/approve, POST /api/v1/auth/device/deny
type DeviceAuthHandler struct {
	svc *service.DeviceAuthService
}

// NewDeviceAuthHandler builds a DeviceAuthHandler.
func NewDeviceAuthHandler(svc *service.DeviceAuthService) *DeviceAuthHandler {
	return &DeviceAuthHandler{svc: svc}
}

type startDeviceAuthRequest struct {
	ClientName  string   `json:"client_name"`
	Scopes      []string `json:"scopes"`
	DeviceLabel string   `json:"device_label"`
}

type approveDeviceAuthRequest struct {
	UserCode    string    `json:"user_code"`
	WorkspaceID uuid.UUID `json:"workspace_id"`
	Scopes      []string  `json:"scopes"`
	Label       string    `json:"label"`
}

type denyDeviceAuthRequest struct {
	UserCode string `json:"user_code"`
}

type pollDeviceAuthRequest struct {
	DeviceCode string `json:"device_code"`
}

func setNoStoreHeaders(c echo.Context) {
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Response().Header().Set("Pragma", "no-cache")
}

func writeDeviceAuthError(c echo.Context, err error) error {
	switch {
	case errors.Is(err, service.ErrDeviceCodeNotFound):
		return c.JSON(http.StatusNotFound, apierror.NotFound("device code"))
	case errors.Is(err, service.ErrDeviceCodeExpired):
		return c.JSON(http.StatusGone, map[string]any{
			"code":       http.StatusGone,
			"error_code": "expired_token",
			"error":      "expired_token",
			"message":    "device code has expired or was already used",
		})
	default:
		return handleError(c, err)
	}
}

// Start handles POST /api/v1/auth/device/start.
func (h *DeviceAuthHandler) Start(c echo.Context) error {
	setNoStoreHeaders(c)
	var req startDeviceAuthRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	res, err := h.svc.Start(c.Request().Context(), service.StartDeviceAuthInput{
		ClientName:  req.ClientName,
		DeviceLabel: req.DeviceLabel,
		Scopes:      req.Scopes,
	})
	if err != nil {
		return writeDeviceAuthError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// Info handles GET /api/v1/auth/device/info?code=<user_code>.
func (h *DeviceAuthHandler) Info(c echo.Context) error {
	setNoStoreHeaders(c)
	userID, err := mw.GetUserID(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("user authentication required"))
	}
	res, err := h.svc.Info(c.Request().Context(), userID, c.QueryParam("code"))
	if err != nil {
		return writeDeviceAuthError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// Approve handles POST /api/v1/auth/device/approve.
func (h *DeviceAuthHandler) Approve(c echo.Context) error {
	setNoStoreHeaders(c)
	userID, err := mw.GetUserID(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("user authentication required"))
	}
	var req approveDeviceAuthRequest
	if bindErr := c.Bind(&req); bindErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	res, err := h.svc.Approve(c.Request().Context(), service.ApproveDeviceAuthInput{
		UserID:      userID,
		UserCode:    req.UserCode,
		WorkspaceID: req.WorkspaceID,
		Scopes:      req.Scopes,
		Label:       req.Label,
	})
	if err != nil {
		return writeDeviceAuthError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// Deny handles POST /api/v1/auth/device/deny.
func (h *DeviceAuthHandler) Deny(c echo.Context) error {
	setNoStoreHeaders(c)
	userID, err := mw.GetUserID(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("user authentication required"))
	}
	var req denyDeviceAuthRequest
	if bindErr := c.Bind(&req); bindErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	if denyErr := h.svc.Deny(c.Request().Context(), userID, req.UserCode); denyErr != nil {
		return writeDeviceAuthError(c, denyErr)
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "denied"})
}

// Poll handles POST /api/v1/auth/device/poll.
func (h *DeviceAuthHandler) Poll(c echo.Context) error {
	setNoStoreHeaders(c)
	var req pollDeviceAuthRequest
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}
	res, err := h.svc.Poll(c.Request().Context(), req.DeviceCode)
	if err != nil {
		return writeDeviceAuthError(c, err)
	}
	switch res.Status {
	case "approved":
		return c.JSON(http.StatusOK, res)
	case "authorization_pending":
		return c.JSON(http.StatusAccepted, res)
	case "slow_down":
		return c.JSON(http.StatusTooManyRequests, res)
	case "access_denied":
		return c.JSON(http.StatusForbidden, res)
	default:
		return c.JSON(http.StatusGone, res)
	}
}
