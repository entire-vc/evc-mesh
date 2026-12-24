package service

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions/secretstore"
	githubapi "github.com/entire-vc/evc-mesh/internal/integration/github"
	gitlabapi "github.com/entire-vc/evc-mesh/internal/integration/gitlab"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

// GitHubIntegrationConfig is the shape stored in IntegrationConfig.Config
// for provider="github". Token and WebhookSecret are AES-256-GCM ciphertext
// from pkg/encryption when non-empty (never the bare secret) — mirrors
// TelegramIntegrationConfig's contract (telegram_bot_manager.go), safe to
// round-trip through the database and, with both fields stripped, through
// an API response.
type GitHubIntegrationConfig struct {
	Token         string `json:"token,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
}

// GitLabIntegrationConfig is the shape stored in IntegrationConfig.Config
// for provider="gitlab". BaseURL is plaintext (it is not a secret — it is
// the self-hosted instance's URL, e.g. "https://git.example.invalid"); Token and
// WebhookSecret are encrypted the same way GitHubIntegrationConfig's are.
type GitLabIntegrationConfig struct {
	BaseURL       string `json:"base_url,omitempty"`
	Token         string `json:"token,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
}

// decodeGitHubIntegration extracts a usable GitHubIntegrationConfig (token
// and webhook secret already decrypted) from an integration row. Three
// outcomes a caller needs to tell apart:
//   - usable=true: the row governs, use `parsed`.
//   - usable=false, disabled=true: the row EXISTS and says `is_active=false`
//     — the provider is explicitly turned off for this row's scope. The
//     caller MUST NOT fall through to env; doing so is the exact bug
//     AC2 exists to close (a workspace turning its GitHub/GitLab
//     integration off must actually turn it off, not silently keep working
//     off the instance-wide fallback).
//   - usable=false, disabled=false: nil row, wrong provider, unparseable
//     config, or an ACTIVE row with neither a token nor a webhook secret
//     (a placeholder row — e.g. the earlier prod row, active=true,
//     config={} — carries no information, so treating it as "governs, with
//     empty values" would let it silently shadow a working env secret). The
//     caller falls through to env for all of these.
func decodeGitHubIntegration(cfg *domain.IntegrationConfig) (parsed GitHubIntegrationConfig, usable, disabled bool) {
	if cfg == nil || cfg.Provider != domain.IntegrationProviderGitHub {
		return GitHubIntegrationConfig{}, false, false
	}
	if !cfg.IsActive {
		return GitHubIntegrationConfig{}, false, true
	}
	if len(cfg.Config) > 0 {
		if err := json.Unmarshal(cfg.Config, &parsed); err != nil {
			return GitHubIntegrationConfig{}, false, false
		}
	}
	if parsed.Token == "" && parsed.WebhookSecret == "" {
		return GitHubIntegrationConfig{}, false, false
	}
	if parsed.Token != "" {
		plain, reason := secretstore.Open(context.Background(), parsed.Token)
		if reason != "" {
			// A degraded store is not "no secret": refuse the row instead of
			// handing out an empty credential as a usable config. disabled=true
			// makes callers refuse rather than fall through to env.
			slog.Warn("vcs integration: token unavailable", "provider", "github", "reason", reason)
			return GitHubIntegrationConfig{}, false, true
		}
		parsed.Token = plain
	}
	if parsed.WebhookSecret != "" {
		plain, reason := secretstore.Open(context.Background(), parsed.WebhookSecret)
		if reason != "" {
			// A degraded store is not "no secret": refuse the row instead of
			// handing out an empty credential as a usable config.
			slog.Warn("vcs integration: webhook secret unavailable", "provider", "github", "reason", reason)
			return GitHubIntegrationConfig{}, false, true
		}
		parsed.WebhookSecret = plain
	}
	return parsed, true, false
}

// decodeGitLabIntegration is decodeGitHubIntegration's GitLab counterpart —
// same three-outcome contract (usable / disabled / neither). BaseURL is not
// encrypted (it is not a secret) so it round-trips as-is; Token and
// WebhookSecret follow the same decrypt-or-drop rule.
func decodeGitLabIntegration(cfg *domain.IntegrationConfig) (parsed GitLabIntegrationConfig, usable, disabled bool) {
	if cfg == nil || cfg.Provider != domain.IntegrationProviderGitLab {
		return GitLabIntegrationConfig{}, false, false
	}
	if !cfg.IsActive {
		return GitLabIntegrationConfig{}, false, true
	}
	if len(cfg.Config) > 0 {
		if err := json.Unmarshal(cfg.Config, &parsed); err != nil {
			return GitLabIntegrationConfig{}, false, false
		}
	}
	if parsed.BaseURL == "" && parsed.Token == "" && parsed.WebhookSecret == "" {
		return GitLabIntegrationConfig{}, false, false
	}
	if parsed.Token != "" {
		plain, reason := secretstore.Open(context.Background(), parsed.Token)
		if reason != "" {
			// A degraded store is not "no secret": refuse the row instead of
			// handing out an empty credential as a usable config.
			slog.Warn("vcs integration: token unavailable", "provider", "gitlab", "reason", reason)
			return GitLabIntegrationConfig{}, false, true
		}
		parsed.Token = plain
	}
	if parsed.WebhookSecret != "" {
		plain, reason := secretstore.Open(context.Background(), parsed.WebhookSecret)
		if reason != "" {
			// A degraded store is not "no secret": refuse the row instead of
			// handing out an empty credential as a usable config.
			slog.Warn("vcs integration: webhook secret unavailable", "provider", "gitlab", "reason", reason)
			return GitLabIntegrationConfig{}, false, true
		}
		parsed.WebhookSecret = plain
	}
	return parsed, true, false
}

// VCSEnvFallback carries the instance-wide env values (MESH_GITHUB_*,
// MESH_GITLAB_*) that govern GitHub/GitLab when no workspace has configured
// its own connection — the "одноинстальная установка" branch of §4's
// resolution order. Read once at process start (env doesn't change without
// a restart anyway) and handed to VCSIntegrationResolver as a plain value.
type VCSEnvFallback struct {
	GitHubToken         string
	GitHubWebhookSecret string
	GitLabBaseURL       string
	GitLabToken         string
	GitLabWebhookSecret string
}

// VCSIntegrationResolver resolves GitHub/GitLab connection details fresh on
// every call (§C1 of specsintegration-provider-contract) instead of once at
// process start, honoring the three-tier order §4 of that spec defines for
// every provider: an active, meaningfully-configured workspace row wins
// wholly; otherwise the instance-wide env value wins wholly; otherwise the
// provider is disabled. "Wins wholly" — never smeared with env for the
// fields the row left empty — is deliberate (§4: "не смешивать уровни
// внутри одного провайдера").
//
// GitHub/GitLab differ from Telegram in one respect this resolver has
// to account for: both are reached through a SINGLE shared webhook endpoint
// (/webhooks/github, /webhooks/gitlab) with no workspace_id in the URL, so
// which workspace's config should validate an inbound delivery isn't known
// until after the payload names a task. The workspace-scoped Resolve*
// methods below are for callers that DO already know the workspace (the
// done-evidence gate's live re-check, once it has resolved the link's task
// and project); the *WebhookSecrets methods are for the webhook receiver,
// which validates against every currently-active workspace's secret (each
// workspace still gets a working channel) rather than guessing one.
//
// KNOWN LIMITATION, named rather than hidden: with more than one workspace
// simultaneously configuring ITS OWN GitHub/GitLab connection, the webhook
// receiver has no way to route an inbound delivery to "the" workspace it
// belongs to (that would need a repo→project→workspace mapping this
// codebase does not have yet) — it can only accept-if-any-secret-matches.
// True per-repo routing is out of scope for this change; see the parent
// spec's §7 for what's deliberately not covered here.
type VCSIntegrationResolver struct {
	repo repository.IntegrationRepository
	env  VCSEnvFallback
	gh   GitHubExtension
	gl   GitLabExtension
}

// GitHubExtension is the GitHub extension's view of its own configuration. When
// set, it decides what governs GitHub (workspace row, instance level, off) and
// the env fallback stops being read here.
type GitHubExtension interface {
	ResolveAPIConfig(ctx context.Context, workspaceID uuid.UUID) (token string, err error)
	// ResolveConfig returns the decrypted token and webhook secret governing
	// workspaceID and their source ("workspace" | "instance").
	ResolveConfig(ctx context.Context, workspaceID uuid.UUID) (token, webhookSecret, source string, ok bool)
	// InstanceWebhookSecret is the instance level's webhook secret alone.
	InstanceWebhookSecret(ctx context.Context) string
}

// GitLabExtension is the GitLab extension's view of its own configuration; the
// GitLab counterpart of GitHubExtension.
type GitLabExtension interface {
	ResolveAPIConfig(ctx context.Context, workspaceID uuid.UUID) (baseURL, token string, err error)
	// ResolveConfig returns the decrypted base URL, token and webhook secret
	// governing workspaceID and their source ("workspace" | "instance").
	ResolveConfig(ctx context.Context, workspaceID uuid.UUID) (baseURL, token, webhookSecret, source string, ok bool)
	// InstanceWebhookSecret is the instance level's webhook secret alone.
	InstanceWebhookSecret(ctx context.Context) string
}

// WithGitLabExtension routes GitLab resolution through the extension registry.
func (r *VCSIntegrationResolver) WithGitLabExtension(e GitLabExtension) *VCSIntegrationResolver {
	r.gl = e
	return r
}

// WithGitHubExtension routes GitHub resolution through the extension registry.
func (r *VCSIntegrationResolver) WithGitHubExtension(e GitHubExtension) *VCSIntegrationResolver {
	r.gh = e
	return r
}

// NewVCSIntegrationResolver creates a VCSIntegrationResolver. repo may be
// nil (falls straight through to env every time, useful for tests that
// don't care about workspace overrides).
func NewVCSIntegrationResolver(repo repository.IntegrationRepository, env VCSEnvFallback) *VCSIntegrationResolver {
	return &VCSIntegrationResolver{repo: repo, env: env}
}

// GitHubWaitChecker builds a live PR checker from API credentials only.
func (r *VCSIntegrationResolver) GitHubWaitChecker(ctx context.Context, workspaceID uuid.UUID) (githubapi.PullRequestChecker, error) {
	var token string
	var err error
	if r.gh != nil {
		token, err = r.gh.ResolveAPIConfig(ctx, workspaceID)
	} else {
		cfg, _, _ := r.ResolveGitHub(ctx, workspaceID)
		token = cfg.Token
	}
	if err != nil || token == "" {
		return nil, err
	}
	return githubapi.NewClient(token), nil
}

// GitLabWaitChecker is the GitLab counterpart of GitHubWaitChecker.
func (r *VCSIntegrationResolver) GitLabWaitChecker(ctx context.Context, workspaceID uuid.UUID) (gitlabapi.MergeRequestChecker, error) {
	var baseURL, token string
	var err error
	if r.gl != nil {
		baseURL, token, err = r.gl.ResolveAPIConfig(ctx, workspaceID)
	} else {
		cfg, _, _ := r.ResolveGitLab(ctx, workspaceID)
		baseURL, token = cfg.BaseURL, cfg.Token
	}
	if err != nil || baseURL == "" || token == "" {
		return nil, err
	}
	return gitlabapi.NewClient(baseURL, token), nil
}

// ResolveGitHub returns the GitHub config governing workspaceID right now,
// and where it came from ("workspace" | "env"), or ok=false when neither a
// workspace row nor env supplies anything usable — the provider is
// disabled for this workspace.
func (r *VCSIntegrationResolver) ResolveGitHub(ctx context.Context, workspaceID uuid.UUID) (cfg GitHubIntegrationConfig, source string, ok bool) {
	if r.gh != nil {
		token, secret, src, found := r.gh.ResolveConfig(ctx, workspaceID)
		if !found {
			return GitHubIntegrationConfig{}, "", false
		}
		if src == "instance" {
			// The Integrations screen and the gate still speak "env" for the
			// instance level.
			src = "env"
		}
		return GitHubIntegrationConfig{Token: token, WebhookSecret: secret}, src, true
	}
	if r.repo != nil {
		row, err := r.repo.GetByProvider(ctx, workspaceID, domain.IntegrationProviderGitHub)
		if err != nil {
			slog.Warn("vcs integration: github lookup failed, falling back to env", "workspace_id", workspaceID, "error", err)
		} else if parsed, usable, disabled := decodeGitHubIntegration(row); usable {
			return parsed, "workspace", true
		} else if disabled {
			// The workspace has a row and it says is_active=false — that is
			// this workspace's explicit decision and env does not override
			// it, however env is configured.
			return GitHubIntegrationConfig{}, "", false
		}
	}
	if r.env.GitHubToken != "" || r.env.GitHubWebhookSecret != "" {
		return GitHubIntegrationConfig{Token: r.env.GitHubToken, WebhookSecret: r.env.GitHubWebhookSecret}, "env", true
	}
	return GitHubIntegrationConfig{}, "", false
}

// ResolveGitLab is ResolveGitHub's GitLab counterpart.
func (r *VCSIntegrationResolver) ResolveGitLab(ctx context.Context, workspaceID uuid.UUID) (cfg GitLabIntegrationConfig, source string, ok bool) {
	if r.gl != nil {
		baseURL, token, secret, src, found := r.gl.ResolveConfig(ctx, workspaceID)
		if !found {
			return GitLabIntegrationConfig{}, "", false
		}
		if src == "instance" {
			// The Integrations screen and the gate still speak "env" for the
			// instance level.
			src = "env"
		}
		return GitLabIntegrationConfig{BaseURL: baseURL, Token: token, WebhookSecret: secret}, src, true
	}
	if r.repo != nil {
		row, err := r.repo.GetByProvider(ctx, workspaceID, domain.IntegrationProviderGitLab)
		if err != nil {
			slog.Warn("vcs integration: gitlab lookup failed, falling back to env", "workspace_id", workspaceID, "error", err)
		} else if parsed, usable, disabled := decodeGitLabIntegration(row); usable {
			return parsed, "workspace", true
		} else if disabled {
			return GitLabIntegrationConfig{}, "", false
		}
	}
	if r.env.GitLabBaseURL != "" && r.env.GitLabToken != "" {
		return GitLabIntegrationConfig{BaseURL: r.env.GitLabBaseURL, Token: r.env.GitLabToken, WebhookSecret: r.env.GitLabWebhookSecret}, "env", true
	}
	return GitLabIntegrationConfig{}, "", false
}

// WebhookSecret pairs a secret value that may currently validate an inbound
// webhook with the workspace it belongs to. WorkspaceID is uuid.Nil for the
// env fallback (source="env") — an instance-wide secret is not owned by any
// one workspace, so a match against it deliberately does NOT scope task
// resolution (see lookupRef's workspaceID==uuid.Nil branch). This carries
// the fix: before this type existed, the webhook receiver
// authenticated a request against the UNION of every workspace's secret but
// then threw away which one actually matched, so a validated request could
// resolve and mutate a task in ANY workspace, not just the one whose secret
// it presented.
type WebhookSecret struct {
	Secret      string
	WorkspaceID uuid.UUID
}

// GitHubWebhookSecrets returns every secret that should currently validate
// an inbound GitHub webhook on the single shared endpoint: every active
// workspace's configured webhook_secret, or — only when NO workspace has
// one — the env fallback. An empty, "" source result means the provider is
// disabled entirely: the caller MUST refuse the request, not accept it
// unvalidated (the pre-C2 behavior this replaces treated an empty secret as
// "validation off", which is exactly the silently-open door §2 of the
// parent spec's comments flagged).
func (r *VCSIntegrationResolver) GitHubWebhookSecrets(ctx context.Context) (secrets []WebhookSecret, source string) {
	if r.repo != nil {
		rows, err := r.repo.ListByProvider(ctx, domain.IntegrationProviderGitHub)
		if err != nil {
			slog.Warn("vcs integration: github list failed, falling back to env", "error", err)
		} else {
			// A row only takes the provider away from env if it is
			// informative — usable (governs it, contributes its secret) or
			// explicitly disabled (governs it, contributes nothing, on
			// purpose: env acting as a fallback here is exactly what let a
			// disabled row keep validating webhooks via the instance-wide
			// secret, an internal ticket AC2). A row that is neither — the
			// active=true/config={} placeholder shape ResolveGitHub itself
			// falls through to env for — does not claim ownership: existing,
			// uninformative rows must not be able to permanently blind every
			// workspace's webhook validation to a perfectly good env secret.
			owned := false
			for i := range rows {
				cfg, usable, disabled := decodeGitHubIntegration(&rows[i])
				switch {
				case usable:
					owned = true
					if cfg.WebhookSecret != "" {
						secrets = append(secrets, WebhookSecret{Secret: cfg.WebhookSecret, WorkspaceID: rows[i].WorkspaceID})
					}
				case disabled:
					owned = true
				}
			}
			if owned {
				if len(secrets) > 0 {
					return secrets, "workspace"
				}
				return nil, ""
			}
		}
	}
	if r.gh != nil {
		if secret := r.gh.InstanceWebhookSecret(ctx); secret != "" {
			return []WebhookSecret{{Secret: secret, WorkspaceID: uuid.Nil}}, "env"
		}
		return nil, ""
	}
	if r.env.GitHubWebhookSecret != "" {
		return []WebhookSecret{{Secret: r.env.GitHubWebhookSecret, WorkspaceID: uuid.Nil}}, "env"
	}
	return nil, ""
}

// GitLabWebhookSecrets is GitHubWebhookSecrets's GitLab counterpart.
func (r *VCSIntegrationResolver) GitLabWebhookSecrets(ctx context.Context) (secrets []WebhookSecret, source string) {
	if r.repo != nil {
		rows, err := r.repo.ListByProvider(ctx, domain.IntegrationProviderGitLab)
		if err != nil {
			slog.Warn("vcs integration: gitlab list failed, falling back to env", "error", err)
		} else {
			owned := false
			for i := range rows {
				cfg, usable, disabled := decodeGitLabIntegration(&rows[i])
				switch {
				case usable:
					owned = true
					if cfg.WebhookSecret != "" {
						secrets = append(secrets, WebhookSecret{Secret: cfg.WebhookSecret, WorkspaceID: rows[i].WorkspaceID})
					}
				case disabled:
					owned = true
				}
			}
			if owned {
				if len(secrets) > 0 {
					return secrets, "workspace"
				}
				return nil, ""
			}
		}
	}
	if r.gl != nil {
		if secret := r.gl.InstanceWebhookSecret(ctx); secret != "" {
			return []WebhookSecret{{Secret: secret, WorkspaceID: uuid.Nil}}, "env"
		}
		return nil, ""
	}
	if r.env.GitLabWebhookSecret != "" {
		return []WebhookSecret{{Secret: r.env.GitLabWebhookSecret, WorkspaceID: uuid.Nil}}, "env"
	}
	return nil, ""
}
