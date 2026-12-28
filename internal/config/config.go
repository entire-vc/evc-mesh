package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// Config holds all application configuration, loaded from environment variables.
type Config struct {
	DefaultLocale string
	Server        ServerConfig
	Database      DatabaseConfig
	Redis         RedisConfig
	NATS          NATSConfig
	S3            S3Config
	Auth          AuthConfig
	CORS          CORSConfig
	RateLimit     RateLimitConfig
	Spark         SparkConfig
	// ExtensionRetention configures purging of removed extensions' ext_<id>_* data.
	ExtensionRetention          ExtensionRetentionConfig
	Webhook                     WebhookConfig
	Embedding                   EmbeddingConfig
	VAPID                       VAPIDConfig
	Email                       EmailConfig
	TeamRelay                   TeamRelayConfig
	HumanGate                   HumanGateConfig
	Telegram                    TelegramConfig
	Runtime                     RuntimeConfig
	Memory                      MemoryPolicyConfig
	BacklogPromotion            BacklogPromotionConfig
	Prechange                   PrechangeConfig
	LeadAccept                  LeadAcceptConfig
	GateIntake                  GateIntakeConfig
	Extensions                  ExtensionsConfig
	RunnerPrivateAdmission      RunnerPrivateAdmissionConfig
	SharedResult                SharedResultConfig
	Checkout                    CheckoutConfig
	OIDC                        OIDCConfig
	SSOOIDC                     SSOOIDCConfig
	OTel                        OTelConfig
	InstanceAdminWorkspaceID    uuid.UUID
	instanceAdminWorkspaceIDErr error
	Quota                       QuotaConfig

	// DocBodySoftLimit / DocBodyHardLimit are Mesh Doc body size limits in bytes:
	// over soft a write succeeds with a warning, over hard it is refused.
	DocBodySoftLimit int
	DocBodyHardLimit int

	// ArtifactMaxBytes caps one uploaded artifact; ArtifactTaskMaxBytes caps
	// the sum of artifacts on one task. Over either the upload is
	// refused with 413 and nothing reaches object storage.
	ArtifactMaxBytes     int64
	ArtifactTaskMaxBytes int64

	// MemoryReadLog (MEMORY_READ_LOG, default on) writes the memory read
	// journal memory_read_events and the daily counters agent_tool_calls_daily.
	// Off stops both writers; responses are the same either way.
	MemoryReadLog bool
}

// RunnerPrivateAdmissionConfig gates the scoped private bootstrap admission API
// (Mesh Doc 577f22cf). Default OFF; an incomplete policy fails closed.
type RunnerPrivateAdmissionConfig struct {
	Enabled    bool
	PolicyJSON string
}

// SharedResultConfig requires both independent deployment opt-ins. API support
// alone never enables disclosure or the separately gated consumer prompts.
type SharedResultConfig struct {
	CapabilityEnabled bool
	ExposureEnabled   bool
}

// TelegramConfig holds the per-INSTANCE switch for the Telegram notification
// channel. It is not a per-workspace setting: a workspace already opts in by
// having (or not having) an `integration_configs` row with its own bot, and
// that stays the mechanism. This flag answers a different question — whether
// this DEPLOYMENT offers the channel at all.
// Why it exists: multi-instance deployments share one binary, and instances
// where the channel is not used must be able to switch it off without deleting
// the channel or breaking instances where Telegram is active.
type TelegramConfig struct {
	// Enabled controls whether the Telegram channel is wired up on this
	// instance at all: the notification dispatch fan-out, the bot manager's
	// getUpdates poller, and the Integrations page's ability to connect a bot.
	//
	// Default TRUE — the flag is a deliberate opt-OUT. A default of false would
	// silently disable a working channel on any deployment that has not yet
	// learned the variable exists, which is exactly the instance (prototypes)
	// this change must not touch. Disabling is the thing you have to ask for.
	Enabled bool
}

// HumanGateConfig holds the server-side default-on-timeout policy for
// non-hard human gates (kept configurable so policy adjustments are a config
// edit rather than a code change).
type HumanGateConfig struct {
	// DefaultTimeoutHours is how long a non-hard gate with a stated
	// recommended_default waits before that default is auto-applied.
	// Hard-classed gates never get an auto-deadline regardless of this value
	// (see ArmHumanGate's own CASE) — this only governs soft/unclassified
	// gates that carry a real fallback.
	DefaultTimeoutHours int
	// CommentTextParsing switches the comment-text gate door: a
	// "❓ Blocking @user" marker arming human_gate, and a human reply or a
	// negator word ("снят", "resolved"…) clearing it. Env
	// COMMENT_TEXT_GATE_PARSING, default "on" (prod unchanged); "off" leaves
	// set_human_gate / clear_human_gate as the only way to arm or clear a gate.
	CommentTextParsing bool
}

// TeamRelayConfig holds the INSTANCE-WIDE fallback for the Team Relay
// CONNECTION layer (where the relay lives). As of the fix for the two
// tr_*_handler.go call sites that used to read MESH_TEAMRELAY_RELAY_URL via
// os.Getenv directly (§4/§C1 of specsintegration-provider-contract),
// the team-relay extension provider (wired in cmd/api/main.go) checks a
// workspace's own active `team_relay` connection FIRST on every call, and only
// falls back to RelayURL below when that workspace has none configured. This is the CONNECTION layer only — the per-project BINDING
// (which share, which subfolder, the sync agent key) lives in
// project_integrations and is untouched by this config.
type TeamRelayConfig struct {
	// RelayURL is the Team Relay instance's base URL (e.g.
	// "https://relay.example.com") used when no workspace has configured its
	// own team_relay connection — see the type doc comment.
	RelayURL string
}

// OIDCConfig switches on Mesh as an OpenID Connect provider for people signing
// in to other company products. Off unless SigningKeyFile is
// set; the API refuses to start when it is set but unusable.
type OIDCConfig struct {
	// SigningKeyFile (MESH_OIDC_SIGNING_KEY_FILE): PEM RSA private key of at
	// least 2048 bits; id_tokens are signed with it.
	SigningKeyFile string
	// PublishedKeyFiles (MESH_OIDC_PUBLISHED_KEY_FILES, comma-separated): PEM
	// RSA keys of earlier signing keys, published in the JWKS only, so a key
	// rotates without breaking id_tokens already issued.
	PublishedKeyFiles []string
	// ClientsJSON (MESH_OIDC_CLIENTS): JSON array of
	// {"client_id","client_name","redirect_uris"}, the static clients allowed
	// to use the identity flow, upserted into oauth_clients at start.
	ClientsJSON string
}

// QuotaConfig configures instance-level workspace/user quotas and admin API
// access. All numeric limits default to 0 (unlimited) and create/delete default
// to true so self-hosted deployments keep their existing unbounded behavior.
type QuotaConfig struct {
	AllowWorkspaceCreate                bool
	AllowWorkspaceDelete                bool
	MaxOwnedWorkspacesPerUser           int
	DefaultMaxUsersPerWorkspace         int
	DefaultMaxAgentsPerWorkspace        int
	DefaultMaxProjectsPerWorkspace      int
	DefaultMaxTotalProjectsPerWorkspace int
	DefaultMaxStorageBytes              int64
	DefaultMaxTasksPerWorkspace         int
	DefaultMaxDocsPerWorkspace          int
	DefaultMaxMemoriesPerWorkspace      int
	UpgradeURL                          string
	AdminAPIToken                       string
}

// SSOOIDCConfig configures generic inbound OpenID Connect SSO (authorization
// code + PKCE S256). Off by default unless Issuer, ClientID, and RedirectURL
// are all configured.
type SSOOIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       string
	DisplayName  string
	SSOOnly      bool
	AllowedOwner string
}

// Enabled reports whether inbound OIDC SSO is configured and active.
func (c SSOOIDCConfig) Enabled() bool {
	return strings.TrimSpace(c.Issuer) != "" &&
		strings.TrimSpace(c.ClientID) != "" &&
		strings.TrimSpace(c.RedirectURL) != ""
}

// ScopeList returns the configured OIDC scopes split on whitespace.
func (c SSOOIDCConfig) ScopeList() []string {
	fields := strings.Fields(c.Scopes)
	if len(fields) == 0 {
		return []string{"openid", "profile", "email"}
	}
	return fields
}

func validateSSOEndpointURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("must be a valid absolute URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("plain http is only allowed for loopback hosts")
	default:
		return fmt.Errorf("scheme must be https (or http for loopback)")
	}
}

// OTelConfig holds opt-in OpenTelemetry distributed tracing settings.
// Tracing is disabled (no-op) whenever Endpoint is empty.
type OTelConfig struct {
	Endpoint    string
	ServiceName string
	Insecure    bool
	SampleRatio float64
}

// Enabled reports whether OpenTelemetry tracing is enabled.
func (c OTelConfig) Enabled() bool {
	return strings.TrimSpace(c.Endpoint) != ""
}

// EmailConfig holds SMTP settings for outbound email (workspace invites, notifications).
// When Host is empty, email sending is disabled and invite links are logged to stdout instead.
type EmailConfig struct {
	Host    string
	Port    int
	User    string
	Pass    string
	From    string
	BaseURL string // e.g. https://mesh.example.com — used to build invite accept links
}

// EmbeddingConfig holds configuration for the optional text embedding provider.
// When Provider is "none" (the default), all vector search operations are skipped
// and recall falls back to keyword-only search.
type EmbeddingConfig struct {
	// Provider selects the embedding backend: "ollama", "openai", or "none" (default).
	Provider string
	// Model is the embedding model identifier (e.g. "nomic-embed-text", "text-embedding-3-small").
	Model string
	// Endpoint is the base URL for the embedding API.
	// Defaults to "http://localhost:11434" for Ollama, "https://api.openai.com" for OpenAI.
	Endpoint string
	// APIKey is the authentication token for providers that require it (e.g. OpenAI).
	APIKey string
	// Dimensions is the expected output vector length (e.g. 768, 1536).
	Dimensions int
	// BatchSize controls how many texts are embedded in a single batch call (default: 32).
	BatchSize int
	// MaxInputTokens is the server's input window, used to detect silent truncation.
	// Embedding servers truncate oversized input by default and report it nowhere in
	// the response, so a response whose prompt_tokens lands exactly on this value is
	// the only client-visible sign that content was dropped. 0 disables the check.
	MaxInputTokens int
	// Concurrency bounds how many embed calls (write + recall + backfill combined —
	// see memoryService.acquireEmbedSem) may run against the embedder at once.
	// Default: 4. A CPU-bound self-hosted embedder (TEI, e5-small on 8 cores) gets
	// SLOWER past its core count — an unbounded stampede thrashes it into timeouts
	// rather than serving more throughput (measured live 2026-08-19:
	// throughput +60% after capping in-flight requests from ~40 to 4). 0 restores
	// the old unbounded behavior; only use that against a horizontally-scaled or
	// hosted embedding API that can actually absorb unbounded concurrency.
	Concurrency int
	// HTTPTimeoutSecs is the timeout, in seconds, for the embedder's HTTP client (default: 30).
	HTTPTimeoutSecs int
}

// RuntimeConfig holds instance switches of the Runner runtime API.
type RuntimeConfig struct {
	// StrictWorkspaceIsolation refuses catalog bindings of another workspace on
	// save and leaves them, and bindings of a workspace whose Runner is off or
	// not connected, out of what controllers run (default: false, rollback =
	// set it back to false).
	StrictWorkspaceIsolation bool
	// Exact, distinct owner-workspace grant IDs. Empty disables the source.
	GoogleStageNativeGrantID string
	GoogleStageSpendGrantID  string
	GeminiAPIProfile         string
	GeminiAPIAccount         string
	GeminiNativeAccount      string
	AnthropicAccountRef      string
	GoogleAccountRef         string

	// Exact receiving-workspace agent grant for the protected native worker.
	OpsPrechangeCompletionWriterGrantID string
}

// MemoryPolicyConfig holds deployment-specific memory slug aliases and archive protection tags.
type MemoryPolicyConfig struct {
	ProjectSlugAliases    map[string]string
	projectSlugAliasesErr error
	ArchiveProtectedTags  []string
}

// BacklogPromotionConfig holds deployment-specific backlog promotion scope and gate label overrides.
type BacklogPromotionConfig struct {
	AdvisoryEnabled     bool
	WorkspaceID         uuid.UUID
	workspaceIDErr      error
	HumanGateLabels     []string
	HumanGateAddressees []string
	PassiveWaitLabels   []string
	NoPromoteLabels     []string
}

// PrechangeConfig holds deployment-specific prechange verification settings.
type PrechangeConfig struct {
	// CommitBaseURL prefixes valid prechange commit handback links (empty fails closed).
	CommitBaseURL string
}

// LeadAcceptConfig holds deployment-specific lead-accept policy scoping (empty defaults fail closed).
type LeadAcceptConfig struct {
	Project              string
	WorkspaceID          uuid.UUID
	workspaceIDErr       error
	EvidenceProjectID    uuid.UUID
	evidenceProjectIDErr error
}

// Enabled reports whether any lead-accept deployment policy setting is configured.
func (c LeadAcceptConfig) Enabled() bool {
	return c.Project != "" || c.WorkspaceID != uuid.Nil || c.EvidenceProjectID != uuid.Nil
}

// GateIntakeConfig holds deployment-specific gate intake article/project checks (empty defaults fail closed).
type GateIntakeConfig struct {
	ArticlePrefix string
	ProjectID     int64
	projectIDErr  error
}

// Enabled reports whether any gate-intake deployment policy setting is configured.
func (c GateIntakeConfig) Enabled() bool {
	return c.ArticlePrefix != "" || c.ProjectID > 0
}

// ExtensionsConfig holds deployment-level extension defaults.
type ExtensionsConfig struct {
	InstallCounter bool
}

// CheckoutConfig holds instance switches of task checkout (the lock a worker
// takes on a card).
type CheckoutConfig struct {
	// ReassignReleases ends the previous holder's lock when a card is
	// reassigned or unassigned (MESH_REASSIGN_RELEASES_CHECKOUT, default false).
	// Turn it on only where every Runner that takes locks on this instance sends
	// the result-write fence and stops a turn whose lock is gone; rollback = set
	// it back to false.
	ReassignReleases bool
}

// SparkConfig holds configuration for the Spark agent catalog integration.
type SparkConfig struct {
	// URL is the base URL of the Spark catalog API.
	URL string
	// Enabled controls whether Spark catalog routes are registered.
	Enabled bool
	// RunnerCatalogSyncAgentID authorizes one agent key for Runner catalog sync.
	// The zero UUID disables the endpoint for all callers.
	RunnerCatalogSyncAgentID uuid.UUID
	runnerCatalogSyncIDErr   error
}

// ExtensionRetentionConfig controls the job that deletes the rows of a removed
// extension's ext_<id>_* tables once its retention period has passed.
type ExtensionRetentionConfig struct {
	// PurgeEnabled turns the job on (default: false, rollback = set it back to false).
	PurgeEnabled bool
	// Retention is how long a removed extension's data is kept (default: 30 days).
	Retention time.Duration
	// Interval is how often the job looks for expired extensions (default: 1h).
	Interval time.Duration
}

// CORSConfig holds cross-origin resource sharing settings.
type CORSConfig struct {
	// AllowOrigins is a comma-separated list of allowed origins.
	// Use "*" to allow all origins (development default).
	AllowOrigins []string
}

// RateLimitConfig holds rate limiting settings.
type RateLimitConfig struct {
	// Enabled controls whether rate limiting is active.
	Enabled bool
	// AuthRPM is the maximum requests per minute for login/register (per IP).
	// Kept tight (default 5) as brute-force protection for credential endpoints.
	AuthRPM int
	// RefreshRPM is the maximum requests per minute for /auth/refresh (per IP).
	// Higher than AuthRPM: a valid refresh token is required, so credential
	// brute-force is not a concern. Must accommodate a fleet of agents on a
	// shared egress IP all refreshing around the same time.
	RefreshRPM int
	// APIRPM is the maximum requests per minute for API endpoints (per actor).
	APIRPM int
	// APIRPMOverrides gives individual actors their own API budget instead of
	// APIRPM, keyed exactly as middleware.RateLimitKeyByActor keys them
	// ("user:<uuid>", "agent:<uuid>", "ext:<uuid>"). Read from
	// MESH_RATE_LIMIT_API_RPM_OVERRIDES as "user:<uuid>=<rpm>,agent:<uuid>=<rpm>".
	// Unset or empty → empty map, every actor stays on APIRPM. A malformed
	// value is not skipped: it is kept in APIRPMOverridesErr and Validate
	// refuses to start, so a typo cannot silently leave the CI account on the
	// default limit.
	APIRPMOverrides map[string]int
	// APIRPMOverridesErr is the parse error of MESH_RATE_LIMIT_API_RPM_OVERRIDES,
	// reported by Config.Validate.
	APIRPMOverridesErr error
	// OAuthTokenRPM is the per-IP budget for POST /oauth/token and
	// POST /oauth/revoke. A hosted MCP client exchanges and refreshes for all
	// of its users from a handful of egress IPs, so this is tuned on its own
	// rather than riding on APIRPM. Unset → follows APIRPM (the value both
	// endpoints used before this setting existed).
	OAuthTokenRPM int
	// ExtAuthorizeRPM is the per-extension-actor budget for POST
	// /ext/me/authorize.
	ExtAuthorizeRPM int
	// TrustedProxies is a list of CIDR ranges, in addition to the
	// loopback/link-local/private-net ranges Echo trusts by default, whose
	// X-Forwarded-For entries are trusted when resolving the client's real
	// IP (echo.ExtractIPFromXFFHeader). Empty (the default) means mesh-api
	// does not trust ANY additional hop's X-Forwarded-For — c.RealIP() (and
	// therefore RateLimitKeyByIP) falls back to Echo's untouched default
	// behavior, and the per-IP limiter on /auth/login is disabled outright
	// rather than pretending to have per-client granularity it cannot
	// verify. See RateLimitKeyByIP's doc comment (internal/middleware/
	// ratelimit.go) for the incident this exists to prevent.
	TrustedProxies []string
	// AuthMaxFailures is the number of failed /auth/login attempts a single
	// account identifier (normalized email, from the request body — not an
	// IP) may accrue within AuthLockoutWindow before further WRONG-password
	// attempts against that identifier are rejected with 429. A request
	// carrying the CORRECT password is never blocked by this counter,
	// regardless of how many prior failures were recorded — see
	// internal/handler/auth_handler.go Login. This is the primary
	// brute-force defense for login: unlike per-IP limiting, it works
	// identically no matter what the reverse-proxy topology does to
	// X-Forwarded-For. <= 0 disables the lockout.
	AuthMaxFailures int
	// AuthLockoutWindow is the sliding window AuthMaxFailures is counted over.
	AuthLockoutWindow time.Duration
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Host         string
	Port         int
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	// ReadHeaderTimeout bounds how long the server waits for the request
	// headers (SERVER_READ_HEADER_TIMEOUT, default 10s). Unlike ReadTimeout /
	// WriteTimeout, which are deliberately NOT applied to the http.Server
	// (they would cut SSE /agents/me/events/stream, /ws and the runner chat
	// long-poll), this one only covers the header phase.
	ReadHeaderTimeout time.Duration
	// MetricsToken, when set, gates GET /metrics behind a matching
	// `Authorization: Bearer <token>` header. Empty (the default) leaves the
	// endpoint open — that's the existing behavior for deployments that
	// front it with their own network control (e.g. Caddy on the internal
	// prod install).
	//
	// Sourced from MESH_METRICS_TOKEN, or from the file named by
	// MESH_METRICS_TOKEN_FILE when that variable is empty. The self-host
	// docker-compose.prod.yml uses the file form so it can generate a token
	// the operator never has to set, and hand the same file to prometheus.
	MetricsToken string
	// LogFormat selects the process log format ("text" or "json", LOG_FORMAT,
	// default "text").
	LogFormat string
	// LogLevel selects the minimum log severity ("debug", "info", "warn",
	// "error", LOG_LEVEL, default "info").
	LogLevel string
}

// DatabaseConfig holds PostgreSQL connection settings.
type DatabaseConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	Name     string
	SSLMode  string

	// Optional non-owner/non-superuser app role settings for the tenant-scoped
	// DB pool (Dual-Pool RLS). When unset, AppDSN() returns "" and tenantDB
	// shares the primary DB pool.
	AppURL      string
	AppUser     string
	AppPassword string
}

// DSN returns a PostgreSQL connection string.
func (c DatabaseConfig) DSN() string {
	return fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		c.Host, c.Port, c.User, c.Password, c.Name, c.SSLMode,
	)
}

// AppDSN returns a PostgreSQL connection URI for the optional tenant app role,
// or "" when no app role is configured. DATABASE_APP_URL takes precedence over
// DB_APP_USER / DB_APP_PASSWORD.
func (c DatabaseConfig) AppDSN() string {
	if appURL := strings.TrimSpace(c.AppURL); appURL != "" {
		return appURL
	}
	appUser := strings.TrimSpace(c.AppUser)
	if appUser == "" {
		return ""
	}

	var userInfo *url.Userinfo
	if c.AppPassword != "" {
		userInfo = url.UserPassword(appUser, c.AppPassword)
	} else {
		userInfo = url.User(appUser)
	}

	u := url.URL{
		Scheme: "postgres",
		User:   userInfo,
	}
	q := url.Values{}

	host := strings.TrimSpace(c.Host)
	switch {
	case strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@"):
		// net/url.Parse rejects %2F in Host; pass unix-socket directories via ?host=.
		q.Set("host", host)
		if c.Port > 0 {
			q.Set("port", strconv.Itoa(c.Port))
		}
	case host != "":
		switch {
		case c.Port > 0:
			u.Host = net.JoinHostPort(host, strconv.Itoa(c.Port))
		case strings.Contains(host, ":") && !strings.HasPrefix(host, "["):
			u.Host = "[" + host + "]"
		default:
			u.Host = host
		}
	case c.Port > 0:
		q.Set("port", strconv.Itoa(c.Port))
	}

	if dbName := strings.TrimSpace(c.Name); dbName != "" {
		u.Path = "/" + dbName
	}
	if sslMode := strings.TrimSpace(c.SSLMode); sslMode != "" {
		q.Set("sslmode", sslMode)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// RedisConfig holds Redis connection settings.
type RedisConfig struct {
	Host     string
	Port     int
	Password string
	DB       int
}

// Addr returns the Redis address in host:port format.
func (c RedisConfig) Addr() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// NATSConfig holds NATS connection settings, including the JetStream
// MESH_EVENTS stream's storage limits. StreamMaxBytes/StreamMaxAge/
// MaxMsgSize/Replicas mirror eventbus.DefaultConfig()'s hardcoded values as
// their defaults below — env vars override per-deployment (e.g. a smaller
// disk needs a smaller NATS_STREAM_MAX_BYTES than the 10 GB default).
type NATSConfig struct {
	URL string
	// MonitorURL is the NATS monitoring HTTP endpoint (started via
	// nats-server's --http_port), used only to discover the server's real
	// storage limit when the configured StreamMaxBytes is rejected as
	// insufficient — see internal/eventbus/nats.go ensureStream(). Distinct
	// from URL (the client protocol port) because nats-server exposes them
	// on two different ports/addresses, and — inside the prod compose
	// network — under different defaults than local dev.
	MonitorURL     string
	StreamMaxBytes int64         // NATS_STREAM_MAX_BYTES, default 10 GB
	StreamMaxAge   time.Duration // NATS_STREAM_MAX_AGE, default 30 days
	MaxMsgSize     int32         // NATS_MAX_MSG_SIZE, default 256 KB
	Replicas       int           // NATS_REPLICAS, default 1
}

// S3Config holds S3-compatible storage settings (MinIO or AWS S3).
type S3Config struct {
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	Bucket          string
	Region          string
	UseSSL          bool
	PublicURL       string // Optional: public base URL for presigned URLs (e.g. https://mesh.example.com/s3)
}

// AuthConfig holds authentication settings.
type AuthConfig struct {
	JWTSecret       string
	CasdoorEndpoint string
	CasdoorClientID string
	AgentKeyPrefix  string
	// AgentKeyPepper is an OPTIONAL server-side secret mixed into the fast
	// API-key digest (MESH_AGENT_KEY_PEPPER). Leaving it unset is the supported
	// default and is safe: agent keys are 192 bits of crypto/rand, so the digest
	// has nothing to stretch. Setting it means a database dump alone cannot be
	// used to forge a digest. Rotating it is self-healing — every key falls back
	// to its bcrypt hash once and the new digest is written on the way through.
	AgentKeyPepper string
	// AllowRegistration gates POST /auth/register once the instance already has
	// at least one user. Defaults to true so existing installs keep working
	// unchanged. The first user on a fresh install can always register
	// regardless of this setting (see auth.Service.RegistrationOpen).
	AllowRegistration bool
	// AllowWorkspaceCreate controls whether non-admin users may create new
	// workspaces (MESH_ALLOW_WORKSPACE_CREATE, default true). Surfaced in
	// GET /api/v1/auth/config; enforcement lives in the workspace service.
	AllowWorkspaceCreate bool
	// RefreshReuseGraceWindow is how long after an ordinary refresh-token
	// rotation a replay of the token that rotation just retired is treated
	// as a client that never saw the rotation response (dropped mobile
	// connection, closed tab, proxy timeout) rather than theft — see
	// auth.Service.WithRefreshReuseGraceWindow. Default 10s; 0 disables the
	// grace window (every such replay is theft, the earlier behavior).
	RefreshReuseGraceWindow time.Duration
}

// WebhookConfig holds the INSTANCE-WIDE fallback for GitHub/GitLab —
// webhook validation secrets, plus the token used for the done-evidence
// gate's live PR/MR-status re-check. As of an internal ticket (§C1/§4 of
// specsintegration-provider-contract) these fields are no longer the sole
// source of truth: service.VCSIntegrationResolver (wired in cmd/api/main.go)
// checks a workspace's own active `github`/`gitlab` integration_configs row
// FIRST on every call, and only falls back to the values here when that
// workspace has none configured — the "one instance, one GitHub org, one
// GitLab install" behavior these fields originally implemented is now the
// fallback, not the only mode. See VCSIntegrationResolver's doc comment for
// the full resolution order.
type WebhookConfig struct {
	// GitHubSecret is the HMAC-SHA256 secret validating GitHub webhook
	// payloads when no workspace has its own — see the type doc comment.
	GitHubSecret string
	// GitHubToken authenticates the done-evidence gate's live PR-status
	// check against the GitHub REST API when no workspace has its own —
	// see the type doc comment. Anonymous GitHub reads are rate-limited to
	// 60/hour and cannot see private repos, so an empty token isn't a
	// usable "read-only anonymous" mode for a private org.
	GitHubToken string
	// GitLabURL is the base URL of the self-hosted GitLab instance (e.g.
	// "https://gitlab.example.com") used when no workspace has its own GitLab
	// connection configured — see the type doc comment. Unlike GitHub,
	// GitLab is self-hosted here, so there is no fixed default; both this
	// and GitLabToken are required together for the env fallback to apply.
	GitLabURL string
	// GitLabToken authenticates the env-fallback live MR-status check
	// against the GitLab REST API (a read-only PAT/project token) — see the
	// type doc comment. Our self-hosted GitLab has no public-anonymous-read
	// equivalent to GitHub's rate-limited path — every project here is
	// private, so an empty token isn't a usable degraded mode.
	GitLabToken string
	// GitLabSecret is the env-fallback shared secret GitLab sends verbatim
	// in the X-Gitlab-Token header on webhook deliveries (GitLab's webhook
	// auth is a plain token compare, unlike GitHub's HMAC-signed body) —
	// see the type doc comment.
	GitLabSecret string
}

// VAPIDConfig holds Web Push VAPID key material.
// When PublicKey or PrivateKey is empty, browser push is silently disabled.
type VAPIDConfig struct {
	PublicKey  string
	PrivateKey string
	Subject    string // mailto: contact address sent in VAPID JWT
}

// Load reads configuration from environment variables with sensible defaults.
// Values that cannot be parsed are reported by Validate, which the API calls
// before opening anything.
func Load() *Config {
	cfg := load()
	cfg.RateLimit.APIRPMOverrides, cfg.RateLimit.APIRPMOverridesErr =
		ParseRPMOverrides(os.Getenv("MESH_RATE_LIMIT_API_RPM_OVERRIDES"))
	if raw := strings.TrimSpace(os.Getenv("MESH_RUNNER_CATALOG_SYNC_AGENT_ID")); raw != "" {
		cfg.Spark.RunnerCatalogSyncAgentID, cfg.Spark.runnerCatalogSyncIDErr = uuid.Parse(raw)
	}
	cfg.Memory.ProjectSlugAliases, cfg.Memory.projectSlugAliasesErr =
		ParseProjectSlugAliases(os.Getenv("MESH_PROJECT_SLUG_ALIASES"))
	if raw := strings.TrimSpace(os.Getenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID")); raw != "" {
		cfg.BacklogPromotion.WorkspaceID, cfg.BacklogPromotion.workspaceIDErr = uuid.Parse(raw)
	}
	if raw := strings.TrimSpace(os.Getenv("MESH_LEAD_ACCEPT_WORKSPACE_ID")); raw != "" {
		cfg.LeadAccept.WorkspaceID, cfg.LeadAccept.workspaceIDErr = uuid.Parse(raw)
	}
	if raw := strings.TrimSpace(os.Getenv("MESH_LEAD_ACCEPT_EVIDENCE_PROJECT_ID")); raw != "" {
		cfg.LeadAccept.EvidenceProjectID, cfg.LeadAccept.evidenceProjectIDErr = uuid.Parse(raw)
	}
	if raw := strings.TrimSpace(os.Getenv("MESH_INSTANCE_ADMIN_WORKSPACE_ID")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			cfg.instanceAdminWorkspaceIDErr = fmt.Errorf("must be a single non-nil UUID")
		} else {
			cfg.InstanceAdminWorkspaceID = parsed
		}
	}
	if raw := strings.TrimSpace(os.Getenv("MESH_GATE_INTAKE_PROJECT_ID")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			cfg.GateIntake.projectIDErr = fmt.Errorf("must be a positive integer")
		} else {
			cfg.GateIntake.ProjectID = id
		}
	}
	return cfg
}

// Validate reports configuration that Load read but could not accept.
func (c *Config) Validate() error {
	if !domain.IsSupportedLocale(c.DefaultLocale) {
		return fmt.Errorf("MESH_DEFAULT_LOCALE must be en or ru")
	}
	if c.RateLimit.APIRPMOverridesErr != nil {
		return fmt.Errorf("MESH_RATE_LIMIT_API_RPM_OVERRIDES: %w", c.RateLimit.APIRPMOverridesErr)
	}
	if c.Spark.runnerCatalogSyncIDErr != nil {
		return fmt.Errorf("MESH_RUNNER_CATALOG_SYNC_AGENT_ID must be a single UUID")
	}
	if c.Memory.projectSlugAliasesErr != nil {
		return fmt.Errorf("MESH_PROJECT_SLUG_ALIASES: %w", c.Memory.projectSlugAliasesErr)
	}
	if c.BacklogPromotion.workspaceIDErr != nil {
		return fmt.Errorf("MESH_BACKLOG_PROMOTION_WORKSPACE_ID must be a single UUID")
	}
	if c.LeadAccept.workspaceIDErr != nil {
		return fmt.Errorf("MESH_LEAD_ACCEPT_WORKSPACE_ID must be a single UUID")
	}
	if c.LeadAccept.evidenceProjectIDErr != nil {
		return fmt.Errorf("MESH_LEAD_ACCEPT_EVIDENCE_PROJECT_ID must be a single UUID")
	}
	if c.instanceAdminWorkspaceIDErr != nil {
		return fmt.Errorf("MESH_INSTANCE_ADMIN_WORKSPACE_ID must be a single non-nil UUID")
	}
	issuer := strings.TrimSpace(c.SSOOIDC.Issuer)
	clientID := strings.TrimSpace(c.SSOOIDC.ClientID)
	clientSecret := strings.TrimSpace(c.SSOOIDC.ClientSecret)
	redirectURL := strings.TrimSpace(c.SSOOIDC.RedirectURL)
	if issuer != "" || clientID != "" || clientSecret != "" || redirectURL != "" {
		if issuer == "" {
			return fmt.Errorf("MESH_SSO_OIDC_ISSUER is required when OIDC SSO settings are configured")
		}
		if len(issuer) > 500 {
			return fmt.Errorf("MESH_SSO_OIDC_ISSUER must be at most 500 characters")
		}
		if err := validateSSOEndpointURL(issuer); err != nil {
			return fmt.Errorf("MESH_SSO_OIDC_ISSUER: %w", err)
		}
		if clientID == "" {
			return fmt.Errorf("MESH_SSO_OIDC_CLIENT_ID is required when MESH_SSO_OIDC_ISSUER is set")
		}
		if redirectURL == "" {
			return fmt.Errorf("MESH_SSO_OIDC_REDIRECT_URL is required when MESH_SSO_OIDC_ISSUER is set")
		}
		if err := validateSSOEndpointURL(redirectURL); err != nil {
			return fmt.Errorf("MESH_SSO_OIDC_REDIRECT_URL: %w", err)
		}
	}
	if c.SSOOIDC.SSOOnly && !c.SSOOIDC.Enabled() {
		return fmt.Errorf("MESH_SSO_ONLY requires MESH_SSO_OIDC_ISSUER, MESH_SSO_OIDC_CLIENT_ID, and MESH_SSO_OIDC_REDIRECT_URL")
	}
	for _, r := range c.SSOOIDC.AllowedOwner {
		if unicode.IsControl(r) {
			return fmt.Errorf("MESH_SSO_OIDC_ALLOWED_OWNER must not contain control characters")
		}
	}
	c.SSOOIDC.AllowedOwner = strings.TrimSpace(c.SSOOIDC.AllowedOwner)
	if c.GateIntake.projectIDErr != nil {
		return fmt.Errorf("MESH_GATE_INTAKE_PROJECT_ID: %w", c.GateIntake.projectIDErr)
	}
	if c.Quota.MaxOwnedWorkspacesPerUser < 0 {
		return fmt.Errorf("MESH_MAX_OWNED_WORKSPACES_PER_USER must be non-negative")
	}
	if c.Quota.DefaultMaxUsersPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_USERS_PER_WORKSPACE must be non-negative")
	}
	if c.Quota.DefaultMaxAgentsPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_AGENTS_PER_WORKSPACE must be non-negative")
	}
	if c.Quota.DefaultMaxProjectsPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE must be non-negative")
	}
	if c.Quota.DefaultMaxTotalProjectsPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_TOTAL_PROJECTS_PER_WORKSPACE must be non-negative")
	}
	if c.Quota.DefaultMaxStorageBytes < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_STORAGE_BYTES must be non-negative")
	}
	if c.Quota.DefaultMaxTasksPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_TASKS_PER_WORKSPACE must be non-negative")
	}
	if c.Quota.DefaultMaxDocsPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_DOCS_PER_WORKSPACE must be non-negative")
	}
	if c.Quota.DefaultMaxMemoriesPerWorkspace < 0 {
		return fmt.Errorf("MESH_DEFAULT_MAX_MEMORIES_PER_WORKSPACE must be non-negative")
	}
	return nil
}

// ParseProjectSlugAliases parses project slug alias mappings from either a JSON
// object or comma-separated "alias=canonical" pairs. Blank input yields an empty map.
func ParseProjectSlugAliases(raw string) (map[string]string, error) {
	out := map[string]string{}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return out, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return nil, fmt.Errorf("invalid json: %w", err)
		}
		for k, v := range parsed {
			alias := strings.ToLower(strings.TrimSpace(k))
			target := strings.ToLower(strings.TrimSpace(v))
			if alias == "" || target == "" {
				return nil, fmt.Errorf("empty alias or target in json map")
			}
			out[alias] = target
		}
		return out, nil
	}
	for _, part := range strings.Split(trimmed, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("entry %q: want alias=canonical", entry)
		}
		alias := strings.ToLower(strings.TrimSpace(k))
		target := strings.ToLower(strings.TrimSpace(v))
		if alias == "" || target == "" {
			return nil, fmt.Errorf("entry %q: empty alias or canonical slug", entry)
		}
		if _, dup := out[alias]; dup {
			return nil, fmt.Errorf("entry %q: duplicate alias %q", entry, alias)
		}
		out[alias] = target
	}
	return out, nil
}

// ParseRPMOverrides parses "user:<uuid>=<rpm>,agent:<uuid>=<rpm>" into a map
// keyed like middleware.RateLimitKeyByActor ("user:", "agent:" or "ext:" plus
// the canonical lower-case UUID). Blank input yields an empty map. Any entry
// that is not kind:uuid=positive-int, or a key listed twice, is an error.
func ParseRPMOverrides(raw string) (map[string]int, error) {
	out := map[string]int{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("entry %q: want <kind>:<uuid>=<rpm>", entry)
		}
		kind, id, ok := strings.Cut(strings.TrimSpace(key), ":")
		if !ok || (kind != "user" && kind != "agent" && kind != "ext") {
			return nil, fmt.Errorf("entry %q: key must be user:<uuid>, agent:<uuid> or ext:<uuid>", entry)
		}
		parsed, err := uuid.Parse(strings.TrimSpace(id))
		if err != nil {
			return nil, fmt.Errorf("entry %q: invalid uuid: %w", entry, err)
		}
		rpm, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || rpm <= 0 {
			return nil, fmt.Errorf("entry %q: rpm must be a positive integer", entry)
		}
		k := kind + ":" + parsed.String()
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("entry %q: %s is listed twice", entry, k)
		}
		out[k] = rpm
	}
	return out, nil
}

func load() *Config {
	return &Config{
		DefaultLocale: strings.ToLower(strings.TrimSpace(getEnv("MESH_DEFAULT_LOCALE", domain.DefaultLocale))),
		Server: ServerConfig{
			Host:              getEnv("SERVER_HOST", "0.0.0.0"),
			Port:              getEnvInt("SERVER_PORT", 8005),
			ReadTimeout:       getEnvDuration("SERVER_READ_TIMEOUT", 30*time.Second),
			WriteTimeout:      getEnvDuration("SERVER_WRITE_TIMEOUT", 30*time.Second),
			ReadHeaderTimeout: getEnvDuration("SERVER_READ_HEADER_TIMEOUT", 10*time.Second),
			MetricsToken:      getEnvOrFile("MESH_METRICS_TOKEN", "MESH_METRICS_TOKEN_FILE"),
			LogFormat:         getEnv("LOG_FORMAT", "text"),
			LogLevel:          getEnv("LOG_LEVEL", "info"),
		},
		Database: DatabaseConfig{
			Host:        getEnv("DB_HOST", "localhost"),
			Port:        getEnvInt("DB_PORT", 5437),
			User:        getEnv("DB_USER", "mesh"),
			Password:    getEnv("DB_PASSWORD", "mesh"),
			Name:        getEnv("DB_NAME", "mesh"),
			SSLMode:     getEnv("DB_SSL_MODE", "disable"),
			AppURL:      strings.TrimSpace(getEnv("DATABASE_APP_URL", "")),
			AppUser:     strings.TrimSpace(getEnv("DB_APP_USER", "")),
			AppPassword: getEnv("DB_APP_PASSWORD", ""),
		},
		Redis: RedisConfig{
			Host:     getEnv("REDIS_HOST", "localhost"),
			Port:     getEnvInt("REDIS_PORT", 6383),
			Password: getEnv("REDIS_PASSWORD", ""),
			DB:       getEnvInt("REDIS_DB", 0),
		},
		NATS: NATSConfig{
			URL:            getEnv("NATS_URL", "nats://localhost:4223"),
			MonitorURL:     getEnv("NATS_MONITOR_URL", "http://localhost:8223"),
			StreamMaxBytes: getEnvInt64("NATS_STREAM_MAX_BYTES", 10*1024*1024*1024), // 10 GB
			StreamMaxAge:   getEnvDuration("NATS_STREAM_MAX_AGE", 30*24*time.Hour),  // 30 days
			MaxMsgSize:     getEnvInt32("NATS_MAX_MSG_SIZE", 256*1024),              // 256 KB
			Replicas:       getEnvInt("NATS_REPLICAS", 1),
		},
		DocBodySoftLimit:     getEnvInt("DOC_BODY_SOFT_LIMIT_BYTES", 30<<10),
		DocBodyHardLimit:     getEnvInt("DOC_BODY_HARD_LIMIT_BYTES", 120<<10),
		ArtifactMaxBytes:     getEnvInt64InRange("ARTIFACT_MAX_BYTES", 25<<20, 1, maxArtifactBytesLimit),       // 25 MB
		ArtifactTaskMaxBytes: getEnvInt64InRange("ARTIFACT_TASK_MAX_BYTES", 250<<20, 1, maxArtifactBytesLimit), // 250 MB
		MemoryReadLog:        getEnvOnOff("MEMORY_READ_LOG", true),
		S3: S3Config{
			Endpoint:        getEnv("S3_ENDPOINT", "localhost:9002"),
			AccessKeyID:     getEnv("S3_ACCESS_KEY_ID", "minioadmin"),
			SecretAccessKey: getEnv("S3_SECRET_ACCESS_KEY", "minioadmin"),
			Bucket:          getEnv("S3_BUCKET", "mesh-artifacts"),
			Region:          getEnv("S3_REGION", "us-east-1"),
			UseSSL:          getEnvBool("S3_USE_SSL", false),
			PublicURL:       getEnv("S3_PUBLIC_URL", ""),
		},
		Auth: AuthConfig{
			JWTSecret:               getEnv("JWT_SECRET", "change-me-in-production"),
			CasdoorEndpoint:         getEnv("CASDOOR_ENDPOINT", ""),
			CasdoorClientID:         getEnv("CASDOOR_CLIENT_ID", ""),
			AgentKeyPrefix:          getEnv("AGENT_KEY_PREFIX", "agk"),
			AllowRegistration:       getEnvBool("MESH_ALLOW_REGISTRATION", true),
			AllowWorkspaceCreate:    getEnvBool("MESH_ALLOW_WORKSPACE_CREATE", true),
			RefreshReuseGraceWindow: getEnvDuration("MESH_AUTH_REFRESH_REUSE_GRACE_WINDOW", 10*time.Second),
		},
		CORS: CORSConfig{
			AllowOrigins: getEnvStringSlice("MESH_CORS_ORIGINS", []string{"*"}),
		},
		RateLimit: RateLimitConfig{
			Enabled:           getEnvBool("MESH_RATE_LIMIT_ENABLED", true),
			AuthRPM:           getEnvInt("MESH_RATE_LIMIT_AUTH_RPM", 5),
			RefreshRPM:        getEnvInt("MESH_RATE_LIMIT_REFRESH_RPM", 60),
			APIRPM:            getEnvInt("MESH_RATE_LIMIT_API_RPM", 600),
			OAuthTokenRPM:     getEnvInt("MESH_RATE_LIMIT_OAUTH_TOKEN_RPM", getEnvInt("MESH_RATE_LIMIT_API_RPM", 600)),
			ExtAuthorizeRPM:   getEnvInt("MESH_RATE_LIMIT_EXT_AUTHORIZE_RPM", 300),
			TrustedProxies:    getEnvStringSlice("MESH_TRUSTED_PROXIES", nil),
			AuthMaxFailures:   getEnvInt("MESH_RATE_LIMIT_AUTH_MAX_FAILURES", 10),
			AuthLockoutWindow: getEnvDuration("MESH_RATE_LIMIT_AUTH_LOCKOUT_WINDOW", 15*time.Minute),
		},
		Spark: SparkConfig{
			URL:     getEnv("MESH_SPARK_URL", ""),
			Enabled: getEnvBool("MESH_SPARK_ENABLED", false),
		},
		ExtensionRetention: ExtensionRetentionConfig{
			PurgeEnabled: getEnvBool("MESH_EXTENSION_DATA_PURGE_ENABLED", false),
			Retention:    getEnvDuration("MESH_EXTENSION_DATA_RETENTION", 30*24*time.Hour),
			Interval:     getEnvDuration("MESH_EXTENSION_DATA_PURGE_INTERVAL", time.Hour),
		},
		Telegram: TelegramConfig{
			Enabled: getEnvBool("MESH_TELEGRAM_ENABLED", true),
		},
		Runtime: RuntimeConfig{
			StrictWorkspaceIsolation: getEnvBool("RUNTIME_STRICT_WORKSPACE_ISOLATION", false),
			GoogleStageNativeGrantID: os.Getenv("MESH_RUNTIME_STAGE_NATIVE_GRANT_ID"),
			GoogleStageSpendGrantID:  os.Getenv("MESH_RUNTIME_STAGE_SPEND_GRANT_ID"),
			GeminiAPIProfile:         getEnv("MESH_RUNTIME_GEMINI_API_PROFILE", "google/gemini/api"),
			GeminiAPIAccount:         getEnv("MESH_RUNTIME_GEMINI_API_ACCOUNT", "google/gemini"),
			GeminiNativeAccount:      getEnv("MESH_RUNTIME_GEMINI_NATIVE_ACCOUNT", "google-native"),
			AnthropicAccountRef:      getEnv("MESH_RUNTIME_ANTHROPIC_ACCOUNT_REF", "anthropic/default"),
			GoogleAccountRef:         getEnv("MESH_RUNTIME_GOOGLE_ACCOUNT_REF", "google/gemini"),

			OpsPrechangeCompletionWriterGrantID: os.Getenv("MESH_RUNTIME_OPS_PRECHANGE_COMPLETION_WRITER_GRANT_ID"),
		},
		Memory: MemoryPolicyConfig{
			ArchiveProtectedTags: splitCommaList(getEnv("MESH_MEMORY_ARCHIVE_PROTECTED_TAGS", "")),
		},
		BacklogPromotion: BacklogPromotionConfig{
			AdvisoryEnabled:     getEnvBool("MESH_BACKLOG_PROMOTION_ADVISORY_ENABLED", false),
			HumanGateLabels:     splitCommaList(getEnv("MESH_BACKLOG_HUMAN_GATE_LABELS", "")),
			HumanGateAddressees: splitCommaList(getEnv("MESH_BACKLOG_HUMAN_GATE_ADDRESSEES", "")),
			PassiveWaitLabels:   splitCommaList(getEnv("MESH_BACKLOG_PASSIVE_WAIT_LABELS", "")),
			NoPromoteLabels:     splitCommaList(getEnv("MESH_BACKLOG_NO_PROMOTE_LABELS", "")),
		},
		Prechange: PrechangeConfig{
			CommitBaseURL: strings.TrimSpace(getEnv("MESH_PRECHANGE_COMMIT_BASE_URL", "")),
		},
		LeadAccept: LeadAcceptConfig{
			Project: strings.TrimSpace(getEnv("MESH_LEAD_ACCEPT_PROJECT", "")),
		},
		GateIntake: GateIntakeConfig{
			ArticlePrefix: strings.TrimSpace(getEnv("MESH_GATE_INTAKE_ARTICLE_PREFIX", "")),
		},
		Extensions: ExtensionsConfig{
			InstallCounter: getEnvBool("MESH_EXTENSION_INSTALL_COUNTER", false),
		},
		RunnerPrivateAdmission: RunnerPrivateAdmissionConfig{
			Enabled:    getEnvBool("MESH_RUNNER_PRIVATE_ADMISSION_ENABLED", false),
			PolicyJSON: getEnvOrFile("MESH_RUNNER_PRIVATE_ADMISSION_POLICY", "MESH_RUNNER_PRIVATE_ADMISSION_POLICY_FILE"),
		},
		SharedResult: SharedResultConfig{
			CapabilityEnabled: getEnvBool("MESH_SHARED_RESULT_CAPABILITY_ENABLED", false),
			ExposureEnabled:   getEnvBool("MESH_SHARED_RESULT_EXPOSURE_ENABLED", false),
		},
		Checkout: CheckoutConfig{
			ReassignReleases: getEnvBool("MESH_REASSIGN_RELEASES_CHECKOUT", false),
		},
		Webhook: WebhookConfig{
			GitHubSecret: getEnv("MESH_GITHUB_WEBHOOK_SECRET", ""),
			GitHubToken:  getEnvOrFile("MESH_GITHUB_TOKEN", "MESH_GITHUB_TOKEN_FILE"),
			GitLabURL:    getEnv("MESH_GITLAB_URL", ""),
			GitLabToken:  getEnvOrFile("MESH_GITLAB_TOKEN", "MESH_GITLAB_TOKEN_FILE"),
			GitLabSecret: getEnv("MESH_GITLAB_WEBHOOK_SECRET", ""),
		},
		TeamRelay: TeamRelayConfig{
			RelayURL: getEnv("MESH_TEAMRELAY_RELAY_URL", ""),
		},
		HumanGate: HumanGateConfig{
			DefaultTimeoutHours: getEnvInt("HUMAN_GATE_DEFAULT_TIMEOUT_H", 24),
			CommentTextParsing:  getEnvOnOff("COMMENT_TEXT_GATE_PARSING", true),
		},
		Embedding: EmbeddingConfig{
			Provider:        getEnv("EMBEDDING_PROVIDER", "none"),
			Model:           getEnv("EMBEDDING_MODEL", ""),
			Endpoint:        getEnv("EMBEDDING_ENDPOINT", ""),
			APIKey:          getEnv("EMBEDDING_API_KEY", ""),
			Dimensions:      getEnvInt("EMBEDDING_DIMENSIONS", 0),
			BatchSize:       getEnvInt("EMBEDDING_BATCH_SIZE", 32),
			Concurrency:     getEnvInt("EMBEDDING_CONCURRENCY", 4),
			HTTPTimeoutSecs: getEnvInt("EMBEDDING_HTTP_TIMEOUT_SECS", 30),
			MaxInputTokens:  getEnvInt("EMBEDDING_MAX_INPUT_TOKENS", 0),
		},
		VAPID: VAPIDConfig{
			PublicKey:  getEnv("MESH_VAPID_PUBLIC_KEY", ""),
			PrivateKey: getEnv("MESH_VAPID_PRIVATE_KEY", ""),
			Subject:    getEnv("MESH_VAPID_SUBJECT", ""),
		},
		Email: EmailConfig{
			Host:    getEnv("SMTP_HOST", ""),
			Port:    getEnvInt("SMTP_PORT", 587),
			User:    getEnv("SMTP_USER", ""),
			Pass:    getEnv("SMTP_PASSWORD", ""),
			From:    getEnv("SMTP_FROM", ""),
			BaseURL: getEnv("MESH_BASE_URL", DefaultBaseURL),
		},
		OIDC: OIDCConfig{
			SigningKeyFile:    getEnv("MESH_OIDC_SIGNING_KEY_FILE", ""),
			PublishedKeyFiles: splitCommaList(getEnv("MESH_OIDC_PUBLISHED_KEY_FILES", "")),
			ClientsJSON:       getEnv("MESH_OIDC_CLIENTS", ""),
		},
		SSOOIDC: SSOOIDCConfig{
			Issuer:       strings.TrimSpace(getEnv("MESH_SSO_OIDC_ISSUER", "")),
			ClientID:     strings.TrimSpace(getEnv("MESH_SSO_OIDC_CLIENT_ID", "")),
			ClientSecret: strings.TrimSpace(getEnv("MESH_SSO_OIDC_CLIENT_SECRET", "")),
			RedirectURL:  strings.TrimSpace(getEnv("MESH_SSO_OIDC_REDIRECT_URL", "")),
			Scopes:       getEnvNonEmpty("MESH_SSO_OIDC_SCOPES", "openid profile email"),
			DisplayName:  getEnvNonEmpty("MESH_SSO_OIDC_DISPLAY_NAME", "SSO"),
			SSOOnly:      getEnvBool("MESH_SSO_ONLY", false),
			AllowedOwner: strings.Trim(getEnv("MESH_SSO_OIDC_ALLOWED_OWNER", ""), " "),
		},
		OTel: OTelConfig{
			Endpoint:    strings.TrimSpace(getEnv("OTEL_EXPORTER_OTLP_ENDPOINT", "")),
			ServiceName: getEnvNonEmpty("OTEL_SERVICE_NAME", "evc-mesh-api"),
			Insecure:    getEnvBool("OTEL_EXPORTER_OTLP_INSECURE", false),
			SampleRatio: getEnvFloat64Clamped("OTEL_TRACES_SAMPLER_ARG", 1.0, 0.0, 1.0),
		},
		Quota: QuotaConfig{
			AllowWorkspaceCreate:                getEnvBool("MESH_ALLOW_WORKSPACE_CREATE", true),
			AllowWorkspaceDelete:                getEnvBool("MESH_ALLOW_WORKSPACE_DELETE", true),
			MaxOwnedWorkspacesPerUser:           getEnvInt("MESH_MAX_OWNED_WORKSPACES_PER_USER", 0),
			DefaultMaxUsersPerWorkspace:         getEnvInt("MESH_DEFAULT_MAX_USERS_PER_WORKSPACE", 0),
			DefaultMaxAgentsPerWorkspace:        getEnvInt("MESH_DEFAULT_MAX_AGENTS_PER_WORKSPACE", 0),
			DefaultMaxProjectsPerWorkspace:      getEnvInt("MESH_DEFAULT_MAX_PROJECTS_PER_WORKSPACE", 0),
			DefaultMaxTotalProjectsPerWorkspace: getEnvInt("MESH_DEFAULT_MAX_TOTAL_PROJECTS_PER_WORKSPACE", 0),
			DefaultMaxStorageBytes:              getEnvInt64("MESH_DEFAULT_MAX_STORAGE_BYTES", 0),
			DefaultMaxTasksPerWorkspace:         getEnvInt("MESH_DEFAULT_MAX_TASKS_PER_WORKSPACE", 0),
			DefaultMaxDocsPerWorkspace:          getEnvInt("MESH_DEFAULT_MAX_DOCS_PER_WORKSPACE", 0),
			DefaultMaxMemoriesPerWorkspace:      getEnvInt("MESH_DEFAULT_MAX_MEMORIES_PER_WORKSPACE", 0),
			UpgradeURL:                          strings.TrimSpace(getEnv("MESH_QUOTA_UPGRADE_URL", "")),
			AdminAPIToken:                       strings.TrimSpace(getEnv("MESH_ADMIN_API_TOKEN", "")),
		},
	}
}

// splitCommaList splits a comma-separated env value, dropping empty items.
func splitCommaList(v string) []string {
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// DefaultBaseURL is where MESH_BASE_URL lands when nobody sets it: the Vite dev
// server. It is the right default for a developer running the frontend locally
// and the wrong one for every deployed instance — invite links built from it
// point at the invitee's own machine. Callers use BaseURLIsDefault to say so out
// loud at startup rather than mailing out links that quietly go nowhere.
const DefaultBaseURL = "http://localhost:5173"

// BaseURLIsDefault reports whether invite links will be built from the
// development fallback rather than a configured public URL.
func (c EmailConfig) BaseURLIsDefault() bool {
	return c.BaseURL == DefaultBaseURL
}

// --- Helper functions ---

func getEnv(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	return defaultVal
}

func getEnvNonEmpty(key, defaultVal string) string {
	if val, ok := os.LookupEnv(key); ok {
		if trimmed := strings.TrimSpace(val); trimmed != "" {
			return trimmed
		}
	}
	return defaultVal
}

func getEnvFloat64Clamped(key string, defaultVal, minVal, maxVal float64) float64 {
	val, ok := os.LookupEnv(key)
	if !ok {
		return defaultVal
	}
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return defaultVal
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) {
		return defaultVal
	}
	if f < minVal {
		return minVal
	}
	if f > maxVal {
		return maxVal
	}
	return f
}

// getEnvOnOff reads an on/off switch. Only an explicit "off" (or "false",
// "0", "no") turns it off; unset or any other value keeps defaultVal, so a
// typo never silently disables a default-on behavior.
func getEnvOnOff(key string, defaultVal bool) bool {
	val, ok := os.LookupEnv(key)
	if !ok {
		return defaultVal
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "off", "false", "0", "no":
		return false
	case "on", "true", "1", "yes":
		return true
	}
	return defaultVal
}

// getEnvOrFile returns the value of key, falling back to the contents of the
// file named by fileKey when key is unset or empty. Trailing newlines are
// trimmed so a file written with `echo` behaves like one written with
// `printf`. An unreadable file yields the empty string: the caller treats
// that as "not configured", which for the metrics token means the endpoint
// keeps its historical open behavior rather than the API refusing to boot
// over a monitoring knob.
func getEnvOrFile(key, fileKey string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	path := os.Getenv(fileKey)
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func getEnvInt(key string, defaultVal int) int {
	if val, ok := os.LookupEnv(key); ok {
		if i, err := strconv.Atoi(val); err == nil {
			return i
		}
	}
	return defaultVal
}

func getEnvInt64(key string, defaultVal int64) int64 {
	if val, ok := os.LookupEnv(key); ok {
		if i, err := strconv.ParseInt(val, 10, 64); err == nil {
			return i
		}
	}
	return defaultVal
}

// maxArtifactBytesLimit is the ceiling for the artifact size env vars: 1 TiB,
// far above any real cap and low enough that "limit+1" and base64 sizing
// arithmetic downstream cannot overflow int64.
const maxArtifactBytesLimit int64 = 1 << 40

// getEnvInt64InRange is getEnvInt64 that falls back to the default when the
// parsed value is outside [minVal, maxVal], like any other malformed input.
func getEnvInt64InRange(key string, defaultVal, minVal, maxVal int64) int64 {
	v := getEnvInt64(key, defaultVal)
	if v < minVal || v > maxVal {
		return defaultVal
	}
	return v
}

// getEnvInt32 parses directly into int32's own range, unlike
// int32(getEnvInt(...)) — that cast truncates silently on a value outside
// int32 bounds (e.g. a typo'd NATS_MAX_MSG_SIZE) instead of falling back to
// the default the way every other malformed-input case in this file does.
func getEnvInt32(key string, defaultVal int32) int32 {
	if val, ok := os.LookupEnv(key); ok {
		if i, err := strconv.ParseInt(val, 10, 32); err == nil {
			return int32(i)
		}
	}
	return defaultVal
}

func getEnvBool(key string, defaultVal bool) bool {
	if val, ok := os.LookupEnv(key); ok {
		if b, err := strconv.ParseBool(val); err == nil {
			return b
		}
	}
	return defaultVal
}

func getEnvDuration(key string, defaultVal time.Duration) time.Duration {
	if val, ok := os.LookupEnv(key); ok {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return defaultVal
}

// getEnvStringSlice reads a comma-separated env var and returns a slice of trimmed strings.
// Falls back to defaultVal if the variable is not set or empty.
func getEnvStringSlice(key string, defaultVal []string) []string {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return defaultVal
	}
	parts := strings.Split(val, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return defaultVal
	}
	return result
}
