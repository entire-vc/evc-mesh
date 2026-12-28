package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/auth"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const (
	oidcTxCookieName = "oidc_tx"
	oidcTxCookiePath = "/api/v1/auth/oidc"
	oidcTxMaxAgeSecs = 600
)

// OIDCSSOHandler serves the generic inbound OIDC SSO login and callback routes.
type OIDCSSOHandler struct {
	ssoService  *auth.OIDCSSOService
	authService *auth.Service
}

// NewOIDCSSOHandler creates a new OIDCSSOHandler.
func NewOIDCSSOHandler(ssoService *auth.OIDCSSOService, authService *auth.Service) *OIDCSSOHandler {
	return &OIDCSSOHandler{
		ssoService:  ssoService,
		authService: authService,
	}
}

func setOIDCTxCookie(c echo.Context, value string) {
	c.SetCookie(&http.Cookie{ // nosemgrep: go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure — Secure IS set via isRequestSecure(c.Request()); the rule only recognises a literal `true`
		Name:     oidcTxCookieName,
		Value:    value,
		Path:     oidcTxCookiePath,
		MaxAge:   oidcTxMaxAgeSecs,
		HttpOnly: true,
		Secure:   isRequestSecure(c.Request()),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearOIDCTxCookie(c echo.Context) {
	c.SetCookie(&http.Cookie{ // nosemgrep: go.lang.security.audit.net.cookie-missing-secure.cookie-missing-secure — Secure IS set via isRequestSecure(c.Request()); the rule only recognises a literal `true`
		Name:     oidcTxCookieName,
		Value:    "",
		Path:     oidcTxCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isRequestSecure(c.Request()),
		SameSite: http.SameSiteLaxMode,
	})
}

// Login handles GET /api/v1/auth/oidc/login.
func (h *OIDCSSOHandler) Login(c echo.Context) error {
	if h.ssoService == nil {
		return c.JSON(http.StatusNotFound, apierror.NotFound("SSO"))
	}
	inviteToken := c.QueryParam("invite")
	nextPath := c.QueryParam("next")

	authURL, cookieValue, err := h.ssoService.BuildAuthorizationURL(c.Request().Context(), inviteToken, nextPath)
	if err != nil {
		if errors.Is(err, auth.ErrOIDCInvalidNext) || errors.Is(err, auth.ErrOIDCInvalidInvite) {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest(err.Error()))
		}
		slog.Error("oidc login: failed to build authorization URL", "error", err)
		return c.JSON(http.StatusBadGateway, apierror.ServiceUnavailable("SSO provider unavailable"))
	}

	setOIDCTxCookie(c, cookieValue)
	return c.Redirect(http.StatusFound, authURL)
}

// Callback handles GET /api/v1/auth/oidc/callback.
func (h *OIDCSSOHandler) Callback(c echo.Context) error {
	clearOIDCTxCookie(c)

	if h.ssoService == nil {
		return c.Redirect(http.StatusFound, "/login?error=sso_unavailable")
	}
	if c.QueryParam("error") != "" {
		return c.Redirect(http.StatusFound, "/login?error=sso_denied")
	}

	cookie, err := c.Cookie(oidcTxCookieName)
	if err != nil || cookie.Value == "" {
		return c.Redirect(http.StatusFound, "/login?error=sso_invalid_state")
	}

	code := c.QueryParam("code")
	state := c.QueryParam("state")

	_, tokens, tx, err := h.ssoService.CompleteLogin(c.Request().Context(), code, state, cookie.Value)
	if err != nil {
		codeParam := mapOIDCCallbackError(err)
		if codeParam == "sso_failed" || codeParam == "sso_exchange_failed" {
			slog.Warn("oidc callback failed", "code", codeParam, "error", err)
		}
		return c.Redirect(http.StatusFound, "/login?error="+codeParam)
	}

	setRefreshCookie(c, tokens.RefreshToken, h.authService.RefreshTokenTTL())

	target := "/"
	if tx != nil {
		if tx.InviteToken != "" && auth.ValidInviteToken(tx.InviteToken) {
			target = "/accept-invite/" + url.PathEscape(tx.InviteToken)
		} else if safeNext, ok := auth.SanitizeNextPath(tx.Next); ok {
			target = safeNext
		}
	}
	return c.Redirect(http.StatusFound, target)
}

func mapOIDCCallbackError(err error) string {
	switch {
	case errors.Is(err, auth.ErrOIDCInvalidState):
		return "sso_invalid_state"
	case errors.Is(err, auth.ErrOIDCExchangeFailed):
		return "sso_exchange_failed"
	case errors.Is(err, auth.ErrOIDCInvalidToken), errors.Is(err, auth.ErrOIDCMissingEmail):
		return "sso_invalid_token"
	case errors.Is(err, auth.ErrOIDCEmailConflict):
		return "sso_email_conflict"
	case errors.Is(err, auth.ErrOIDCOwnerNotAllowed):
		return "sso_owner_not_allowed"
	case errors.Is(err, auth.ErrUserInactive):
		return "sso_account_inactive"
	default:
		return "sso_failed"
	}
}
