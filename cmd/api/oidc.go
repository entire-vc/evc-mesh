package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/entire-vc/evc-mesh/internal/config"
	"github.com/entire-vc/evc-mesh/internal/service"
)

// configureOIDC switches on Mesh as an OpenID Connect provider
// when MESH_OIDC_SIGNING_KEY_FILE is set. A configured but unusable
// key or client list stops the start: turning the provider off silently would
// leave every client's sign-in broken with nothing in the log saying why.
func configureOIDC(cfg *config.Config, oauthService service.OAuthService) {
	keys, err := service.LoadOIDCKeySet(cfg.OIDC.SigningKeyFile, cfg.OIDC.PublishedKeyFiles)
	if err != nil {
		slog.Error("[oidc] failed to load OIDC key set", "error", err)
		os.Exit(1) //nolint:gocritic // startup: a configured key must be usable
	}
	clients, err := service.ParseOIDCClients(cfg.OIDC.ClientsJSON)
	if err != nil {
		slog.Error("[oidc] failed to parse OIDC clients", "error", err)
		os.Exit(1)
	}
	configurable, ok := oauthService.(service.OIDCConfigurable)
	if !ok {
		slog.Error("[oidc] the OAuth service cannot be configured for OpenID Connect")
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = configurable.ConfigureOIDC(ctx, service.OIDCSettings{
		Issuer:  cfg.Email.BaseURL,
		Keys:    keys,
		Clients: clients,
	})
	cancel()
	if err != nil {
		slog.Error("[oidc] failed to configure OpenID Connect", "error", err)
		os.Exit(1)
	}
	if keys == nil {
		if len(clients) > 0 {
			slog.Warn("[oidc] MESH_OIDC_CLIENTS is set but MESH_OIDC_SIGNING_KEY_FILE is not set: OpenID Connect stays off", "clients", len(clients))
		}
		return
	}
	slog.Info("[oidc] OpenID Connect on",
		"issuer", cfg.Email.BaseURL,
		"signing_kid", keys.ActiveKID(),
		"published_keys", len(keys.JWKS().Keys),
		"static_clients", len(clients))
}
