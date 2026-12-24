// Package gitlab is the GitLab extension: manifest, typed settings, Resolve and
// the inbound webhook route. The webhook handler itself lives with the VCS
// link service and is handed in by main, so this package stays below it.
package gitlab

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/secretstore"
	"github.com/entire-vc/evc-mesh/internal/netutil"
)

//go:embed mesh-extension.json
var manifestJSON []byte

// ID is the extension id (manifest id, integration_configs.provider).
const ID = "gitlab"

// WebhookPath is the canonical inbound route. /webhooks/gitlab (what every
// configured GitLab project points at) stays registered as an alias of it.
const WebhookPath = "/webhooks/gitlab/gitlab"

// Settings is the typed form of the connection settings of one level. The token and secret
// are stored encrypted; use Config for the decrypted values.
type Settings struct {
	BaseURL       string `json:"base_url"`
	Token         string `json:"token"`
	WebhookSecret string `json:"webhook_secret"`
}

// Config is what the GitLab runtime needs: the instance URL and API token of the live MR check
// and the secrets that may sign a webhook delivery, already decrypted.
type Config struct {
	BaseURL       string
	Token         string
	WebhookSecret string
	// Degraded is why a stored secret could not be opened (secret store down);
	// Token and WebhookSecret are then empty and must not be used.
	Degraded string
}

// Provider implements extensions.Provider for GitLab.
type Provider struct {
	extensions.BaseProvider
	// WebhookHandler serves the inbound route. Set before RegisterRoutes.
	WebhookHandler echo.HandlerFunc
}

// New builds the GitLab provider over the shared stores.
func New(d extensions.Deps) *Provider {
	m, err := extensions.ParseManifest(manifestJSON)
	if err != nil {
		panic(fmt.Sprintf("gitlab: embedded manifest: %v", err))
	}
	return &Provider{BaseProvider: extensions.BaseProvider{Man: m, Conns: d.Conns, Inst: d.Inst, Allow: d.Allow}}
}

// Validate checks the settings of a level. A connection must carry a token or a
// webhook secret (a row with neither governs nothing); the project level names
// the repository.
func (p *Provider) Validate(level extensions.Level, settings map[string]any) error {
	switch level {
	case extensions.LevelInstance, extensions.LevelWorkspace:
		s, err := extensions.DecodeSettings[Settings](settings)
		if err != nil {
			return err
		}
		if strings.TrimSpace(s.BaseURL) == "" && s.Token == "" && s.WebhookSecret == "" {
			return errors.New("base_url, token or webhook_secret is required")
		}
		if s.BaseURL != "" {
			if _, err := netutil.ValidateHTTPURL(s.BaseURL); err != nil {
				return fmt.Errorf("base_url is not an http(s) URL: %w", err)
			}
		}
		return nil
	case extensions.LevelProject:
		path, _ := settings["repo_path"].(string)
		parts := strings.Split(path, "/")
		if len(parts) < 2 {
			return fmt.Errorf("repo_path %q is not group/project", path)
		}
		for _, part := range parts {
			if part == "" {
				return fmt.Errorf("repo_path %q is not group/project", path)
			}
		}
		return nil
	}
	return fmt.Errorf("gitlab has no %s-level settings", level)
}

func hasConnection(r extensions.Resolved) bool {
	s, err := extensions.DecodeSettings[Settings](r.Settings)
	return err == nil && (s.BaseURL != "" || s.Token != "" || s.WebhookSecret != "")
}

// Resolve is the shared order with one GitLab rule on top: an enabled
// configuration that carries no base_url, token or webhook secret governs
// nothing. A placeholder workspace row falls through to the instance level; an
// instance entry without either is off. An explicit is_active=false workspace
// row still switches GitLab off for that workspace, whatever the instance says.
func (p *Provider) Resolve(ctx context.Context, workspaceID uuid.UUID) (extensions.Resolved, error) {
	res, err := p.BaseProvider.Resolve(ctx, workspaceID)
	if err != nil {
		return extensions.Resolved{}, err
	}
	if !res.Enabled || hasConnection(res) {
		return res, nil
	}
	if res.Source == extensions.SourceWorkspace {
		return extensions.ResolveSettings(ctx, nil, p.Inst, p.Allow, workspaceID, p.Man.ID)
	}
	return extensions.Resolved{ExtensionID: p.Man.ID, Source: extensions.SourceNone}, nil
}

// Health only says whether a connection is configured: a live call per status
// read is not worth it.
func (p *Provider) Health(_ context.Context, r extensions.Resolved) extensions.HealthReport {
	s, err := extensions.DecodeSettings[Settings](r.Settings)
	if err != nil || (s.BaseURL == "" && s.Token == "" && s.WebhookSecret == "") {
		return extensions.HealthReport{Message: "no base_url, token or webhook secret configured"}
	}
	return extensions.HealthReport{OK: true}
}

// Hooks registers the canonical webhook route once main has set the handler.
func (p *Provider) Hooks() extensions.Hooks {
	if p.WebhookHandler == nil {
		return extensions.Hooks{}
	}
	return extensions.Hooks{Routes: []extensions.Route{{Method: http.MethodPost, Path: WebhookPath, Handler: p.WebhookHandler}}}
}

func decode(r extensions.Resolved) Config {
	s, err := extensions.DecodeSettings[Settings](r.Settings)
	if err != nil {
		return Config{}
	}
	c := Config{BaseURL: s.BaseURL}
	if s.Token != "" {
		plain, reason := secretstore.Open(context.Background(), s.Token)
		if reason != "" {
			slog.Warn("gitlab token unavailable", "reason", reason)
			c.Degraded = reason
		}
		c.Token = plain
	}
	if s.WebhookSecret != "" {
		plain, reason := secretstore.Open(context.Background(), s.WebhookSecret)
		if reason != "" {
			slog.Warn("gitlab webhook_secret unavailable", "reason", reason)
			c.Degraded = reason
		}
		c.WebhookSecret = plain
	}
	return c
}

// ResolveConfig returns the full settings and source ("workspace" or
// "instance"). A failed workspace lookup falls back to the instance level.
func (p *Provider) ResolveConfig(ctx context.Context, workspaceID uuid.UUID) (baseURL, token, webhookSecret, source string, ok bool) {
	res, err := p.Resolve(ctx, workspaceID)
	if errors.Is(err, extensions.ErrConnectionLookup) {
		slog.Warn("gitlab resolve failed for workspace, trying instance level", "workspace_id", workspaceID, "error", err)
		res, err = extensions.ResolveSettings(ctx, nil, p.Inst, p.Allow, workspaceID, p.Man.ID)
	}
	if err != nil {
		slog.Warn("gitlab resolve failed for workspace", "workspace_id", workspaceID, "error", err)
		return "", "", "", "", false
	}
	if !res.Enabled {
		return "", "", "", "", false
	}
	c := decode(res)
	if c.Degraded != "" {
		return "", "", "", "", false
	}
	if c.BaseURL == "" && c.Token == "" && c.WebhookSecret == "" {
		return "", "", "", "", false
	}
	return c.BaseURL, c.Token, c.WebhookSecret, string(res.Source), true
}

// ResolveAPIConfig opens only the GitLab API token. An unavailable token
// is an error, and empty values mean the workspace has no API credentials.
func (p *Provider) ResolveAPIConfig(ctx context.Context, workspaceID uuid.UUID) (baseURL, token string, err error) {
	res, err := p.ResolveLiveConnection(ctx, workspaceID, hasConnection)
	if err != nil || !res.Enabled {
		return "", "", err
	}
	cfg, err := extensions.DecodeSettings[Settings](res.Settings)
	if err != nil {
		return "", "", err
	}
	if cfg.BaseURL == "" || cfg.Token == "" {
		return "", "", nil
	}
	token, reason := secretstore.Open(ctx, cfg.Token)
	if reason != "" {
		return "", "", fmt.Errorf("open %s API token: %s", ID, reason)
	}
	return cfg.BaseURL, token, nil
}

// InstanceWebhookSecret is the webhook secret of the instance level alone, ""
// when the instance level is off or has none.
func (p *Provider) InstanceWebhookSecret(ctx context.Context) string {
	res, err := extensions.ResolveSettings(ctx, nil, p.Inst, p.Allow, uuid.Nil, p.Man.ID)
	if err != nil || !res.Enabled {
		return ""
	}
	return decode(res).WebhookSecret
}
