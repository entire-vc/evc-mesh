package main

import (
	"github.com/entire-vc/evc-mesh/internal/handler"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
)

// registerUserTokenRoutes mounts the scoped personal API tokens (mpat_) of the
// signed-in user. Issue, list and revoke-by-id are interactive-only
// (mw.RequireUserAuth refuses agents, connectors and personal API tokens);
// /me/tokens/self (GET and DELETE) introspects or revokes strictly the token
// the request authenticated with.
func registerUserTokenRoutes(deps *apiDeps) {
	api := deps.api
	deps.userAPITokenService.WithActivityLog(deps.activityLogRepo)
	h := handler.NewUserAPITokenHandler(deps.userAPITokenService)

	api.POST("/me/tokens", h.Issue, mw.RequireUserAuth())
	api.GET("/me/tokens", h.List, mw.RequireUserAuth())
	api.GET("/me/tokens/self", h.Self)
	api.DELETE("/me/tokens/self", h.RevokeSelf)
	api.DELETE("/me/tokens/:token_id", h.Revoke, mw.RequireUserAuth())
}
