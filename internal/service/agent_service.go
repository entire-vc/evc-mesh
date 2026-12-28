package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// legacyGrantRole is the workspace role assigned to a login that fell back to
// the pre-U2 agents-table path (no agent_workspace_grants connection exists
// yet for it). It matches the DEFAULT of agent_workspace_grants.role, so a
// not-yet-backfilled agent reads exactly as it would once a connection is
// created for it with no role specified.
const legacyGrantRole = "member"

// bcryptCost is the bcrypt work factor for hashing API keys. A var, not a
// const, so tests can override it — see its doc in main_test.go's TestMain.
// At cost 12 under -race, a single GenerateFromPassword
// or CompareHashAndPassword call measured ~2.2s (isolated: one Register +
// one Authenticate = 4.4s for TestAuthenticate_LegacyRowRejectsAWrongKeyAnd-
// BackfillsNothing, -race -count=3, ~4.4s every run). The package has ~91
// Register/Authenticate call sites across its tests — that alone plausibly
// accounts for most of the ~190s full-package -race runtime that was pushing
// the CI stall-watchdog's 180s silence threshold.
var bcryptCost = 12

const (
	// apiKeyRandomBytes is the number of random bytes for the API key suffix.
	apiKeyRandomBytes = 24
	// apiKeyPrefixLen is the length of the stored prefix (used for fast lookup).
	apiKeyPrefixLen = 8
	// agentKeyDefaultTTL is the lifetime granted to a newly registered or rotated key.
	agentKeyDefaultTTL = 365 * 24 * time.Hour
	// defaultMaxConcurrentTasks is applied when registration omits the field.
	// 0 reads as "takes no tasks" even though dispatch does not actually
	// enforce it yet — a freshly registered agent should not
	// start out looking parked.
	defaultMaxConcurrentTasks = 5
)

type agentService struct {
	// sponsors records agents.sponsor_user_id; nil = not recorded.
	sponsors        AgentSponsorRecorder
	agentRepo       repository.AgentRepository
	activityRepo    repository.ActivityLogRepository
	agentActLogRepo repository.AgentActivityLogRepository
	// workspaceRepo is used to resolve workspace slugs during authentication.
	workspaceRepo repository.WorkspaceRepository
	// userRepo backs the username↔slug collision guard in Register (task
	// fee35355) — optional, nil in tests that don't exercise it, in which case
	// the guard is a no-op (see the nil check in Register).
	userRepo repository.UserRepository
	// checkoutExtender is optional (nil until SetCheckoutHeartbeatExtender is
	// called); a nil value makes Heartbeat's checkout-extension step a no-op,
	// which is the pre-existing behavior for anyone who never wires it (tests
	// included).
	checkoutExtender CheckoutHeartbeatExtender
	// grantRepo is optional (nil until SetAgentWorkspaceGrantRepo is called);
	// a nil value makes Authenticate skip the connection lookup entirely and
	// always use the pre-U2 agents-table path (see SetAgentWorkspaceGrantRepo).
	grantRepo repository.AgentWorkspaceGrantRepository
	// keyRepo holds the additional keys issued through POST /agents/{id}/keys
	// (migration 20261014005). Optional: nil means every key is the agent's
	// original one, which is the behavior before that migration.
	keyRepo  repository.AgentAPIKeyRepository
	quotaSvc QuotaService
}

// SetQuotaService wires optional quota enforcement into agent registration.
func (s *agentService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// Compile-time proof that *agentService still satisfies GrantRevocationChecker
// — cachedAgentAuth's freshness re-check (agent_auth_cache.go) silently no-ops
// against any inner service that stops implementing this, which is exactly
// the AC4 hole this method exists to close.
var _ GrantRevocationChecker = (*agentService)(nil)

// Compile-time proof that *agentService still satisfies WorkspaceDeletionChecker
// — same silent-no-op risk as above, for the workspace-soft-delete freshness
// re-check.
var _ WorkspaceDeletionChecker = (*agentService)(nil)

// NewAgentService returns a new AgentService backed by the given repositories.
// userRepo may be nil — Register's username-collision guard is then skipped,
// which is fine for tests that don't touch it but means a caller wiring this
// for real (see cmd/api/main.go) must pass a real one for the guard to apply.
func NewAgentService(
	agentRepo repository.AgentRepository,
	activityRepo repository.ActivityLogRepository,
	workspaceRepo repository.WorkspaceRepository,
	userRepo repository.UserRepository,
) AgentService {
	return &agentService{
		agentRepo:     agentRepo,
		activityRepo:  activityRepo,
		workspaceRepo: workspaceRepo,
		userRepo:      userRepo,
	}
}

// AgentSponsorRecorder records agents.sponsor_user_id, the user who stands behind
// an agent (who registered it or issued its latest key).
type AgentSponsorRecorder interface {
	SetAgentSponsor(ctx context.Context, agentID, userID uuid.UUID) error
}

// SetAgentSponsorRecorder wires the optional sponsor recorder; nil (never called)
// leaves sponsor_user_id as the migration backfilled it.
func (s *agentService) SetAgentSponsorRecorder(r AgentSponsorRecorder) {
	s.sponsors = r
}

// recordSponsor stores who is behind the agent: the human who made the request,
// or, for a request not made by a human (a bootstrap script, another agent), the
// supervisor named in the input. Failing to record it never fails the registration.
func recordSponsor(ctx context.Context, r AgentSponsorRecorder, agentID uuid.UUID, fallback *uuid.UUID) {
	if r == nil {
		return
	}
	var sponsor uuid.UUID
	if id, typ := actorctx.FromContext(ctx); typ == domain.ActorTypeUser && id != uuid.Nil {
		sponsor = id
	} else if fallback != nil {
		sponsor = *fallback
	} else {
		return
	}
	_ = r.SetAgentSponsor(ctx, agentID, sponsor)
	// An explicit operator (named when the key was issued) overrides the default,
	// which SetAgentSponsor already set to the issuer.
	if op := OperatorUserFromContext(ctx); op != uuid.Nil {
		if setter, ok := r.(AgentOperatorRecorder); ok {
			_ = setter.SetAgentOperator(ctx, agentID, op)
		}
	}
}

// AgentOperatorRecorder is the optional operator side of the sponsor recorder.
type AgentOperatorRecorder interface {
	SetAgentOperator(ctx context.Context, agentID, userID uuid.UUID) error
	UserCanOperate(ctx context.Context, workspaceID, userID uuid.UUID) (bool, error)
}

type operatorCtxKey struct{}

// OperatorUserFromContext returns the operator named by WithOperatorUser, or
// uuid.Nil when none was named.
func OperatorUserFromContext(ctx context.Context) uuid.UUID {
	op, _ := ctx.Value(operatorCtxKey{}).(uuid.UUID)
	return op
}

// WithOperatorUser names the operator of the agent whose key is being issued.
func WithOperatorUser(ctx context.Context, userID uuid.UUID) context.Context {
	return context.WithValue(ctx, operatorCtxKey{}, userID)
}

// SetAgentActivityLogRepo wires the optional agent activity log repository.
func (s *agentService) SetAgentActivityLogRepo(repo repository.AgentActivityLogRepository) {
	s.agentActLogRepo = repo
}

// SetCheckoutHeartbeatExtender wires the optional checkout-lease extension hook.
func (s *agentService) SetCheckoutHeartbeatExtender(ext CheckoutHeartbeatExtender) {
	s.checkoutExtender = ext
}

// SetAgentWorkspaceGrantRepo wires the optional agent-workspace connection
// repository (task U2, migration 20260909001). See the field doc on
// agentService.grantRepo for what a nil value (never called) means.
func (s *agentService) SetAgentWorkspaceGrantRepo(repo repository.AgentWorkspaceGrantRepository) {
	s.grantRepo = repo
}

// SetAgentAPIKeyRepo wires the additional-key repository Authenticate consults.
func (s *agentService) SetAgentAPIKeyRepo(repo repository.AgentAPIKeyRepository) {
	s.keyRepo = repo
}

// IsAgentKeyRevoked implements AgentKeyRevocationChecker: the PK-keyed freshness
// check cachedAgentAuth runs on a cache hit for a login made with an additional
// key. keyRepo unwired reports false, like IsGrantRevoked.
func (s *agentService) IsAgentKeyRevoked(ctx context.Context, keyID uuid.UUID) (bool, error) {
	if s.keyRepo == nil {
		return false, nil
	}
	return s.keyRepo.IsRevoked(ctx, keyID)
}

// IsPrimaryKeyStale implements PrimaryKeyStaleChecker. A digest of "" (an agent
// that predates the keyed digest) or an unwired keyRepo is never stale.
func (s *agentService) IsPrimaryKeyStale(ctx context.Context, agentID uuid.UUID, digest string) (bool, error) {
	if s.keyRepo == nil || digest == "" {
		return false, nil
	}
	now, err := s.keyRepo.PrimaryDigest(ctx, agentID)
	if err != nil {
		return false, err
	}
	return now != digest, nil
}

// generateAPIKey creates a raw API key in the format: agk_{workspaceSlug}_{random_hex}.
func generateAPIKey(workspaceSlug string) (string, error) {
	b := make([]byte, apiKeyRandomBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}
	return fmt.Sprintf("agk_%s_%s", workspaceSlug, hex.EncodeToString(b)), nil
}

// extractPrefix returns the stored prefix from a raw API key.
// The prefix is the first apiKeyPrefixLen characters of the random part (after "agk_{slug}_").
func extractPrefix(rawKey, workspaceSlug string) string {
	prefix := "agk_" + workspaceSlug + "_"
	rest := strings.TrimPrefix(rawKey, prefix)
	if len(rest) > apiKeyPrefixLen {
		return rest[:apiKeyPrefixLen]
	}
	return rest
}

// slugify converts a name to a URL-safe slug.
func slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, " ", "-")
	// Remove characters that are not alphanumeric or hyphens.
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Register creates a new agent, generates an API key, hashes it, and returns
// the agent along with the raw key (shown only once).
func (s *agentService) Register(ctx context.Context, input RegisterAgentInput) (*RegisterAgentOutput, error) {
	if strings.TrimSpace(input.Name) == "" {
		return nil, apierror.ValidationError(map[string]string{
			"name": "name is required",
		})
	}

	// Look up the workspace to get its slug for the API key format.
	ws, err := s.workspaceRepo.GetByID(ctx, input.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, apierror.NotFound("Workspace")
	}

	slug := slugify(input.Name)

	// Task fee35355: agents.slug and users.username live in separate namespaces
	// that nothing else keeps disjoint. If a member of this workspace already
	// answers to this handle, a new agent taking the same slug would make
	// @<slug> in a comment here ambiguous between the two — the exact class of
	// collision task f4f47938 stopped from being a SILENT loss (both branches
	// now resolve and get their own delivery) without stopping it from being
	// created. Fail before spending a bcrypt hash on a request we're about to
	// reject. userRepo is nil in tests that don't care about this.
	if s.userRepo != nil {
		existingUser, userErr := s.userRepo.GetByUsername(ctx, input.WorkspaceID, slug)
		if userErr != nil {
			return nil, apierror.Wrap(userErr)
		}
		if existingUser != nil {
			return nil, apierror.Conflict(fmt.Sprintf(
				"this handle is already used by user %q in this workspace — choose a different agent name",
				existingUser.Username))
		}
	}

	rawKey, err := generateAPIKey(ws.Slug)
	if err != nil {
		return nil, apierror.InternalError("failed to generate API key")
	}

	hash, err := bcrypt.GenerateFromPassword(bcryptInput(rawKey), bcryptCost)
	if err != nil {
		return nil, apierror.InternalError("failed to hash API key")
	}

	prefix := extractPrefix(rawKey, ws.Slug)
	now := timeNow()
	expires := now.Add(agentKeyDefaultTTL)

	agent := &domain.Agent{
		ID:               uuid.New(),
		WorkspaceID:      input.WorkspaceID,
		ParentAgentID:    input.ParentAgentID,
		SupervisorUserID: input.SupervisorUserID,
		Name:             input.Name,
		Slug:             slug,
		AgentType:        input.AgentType,
		APIKeyHash:       string(hash),
		// Written at issue time, the one moment the plaintext exists, so a
		// freshly registered agent never pays bcrypt at all.
		APIKeySHA256: agentKeyDigest(rawKey),
		APIKeyPrefix: prefix,
		Status:       domain.AgentStatusOffline,
		ExpiresAt:    &expires,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if len(input.Capabilities) > 0 {
		capBytes, err := json.Marshal(input.Capabilities)
		if err != nil {
			return nil, apierror.BadRequest("invalid capabilities")
		}
		agent.Capabilities = capBytes
	}

	// Role/ResponsibilityZone/WorkingHours/MaxConcurrentTasks: omitted (nil
	// pointer) means "apply a sane default", not "leave the column's own
	// SQL default in place" — the INSERT always supplies an explicit value
	// for every one of these columns (see AgentRepo.Create), so a Go zero
	// value here would silently override the schema default instead of
	// falling back to it. This is what produced agents with an empty
	// responsibility_zone and max_concurrent_tasks=0 straight out of
	// registration.
	if input.Role != nil && strings.TrimSpace(*input.Role) != "" {
		agent.Role = strings.TrimSpace(*input.Role)
	} else {
		agent.Role = "developer"
	}
	if input.ResponsibilityZone != nil {
		agent.ResponsibilityZone = strings.TrimSpace(*input.ResponsibilityZone)
	}
	if input.WorkingHours != nil && strings.TrimSpace(*input.WorkingHours) != "" {
		agent.WorkingHours = strings.TrimSpace(*input.WorkingHours)
	} else {
		agent.WorkingHours = "24/7"
	}
	if input.MaxConcurrentTasks != nil {
		agent.MaxConcurrentTasks = *input.MaxConcurrentTasks
	} else {
		agent.MaxConcurrentTasks = defaultMaxConcurrentTasks
	}
	if input.EscalationTo != nil && strings.TrimSpace(*input.EscalationTo) != "" {
		escBytes, err := json.Marshal(strings.TrimSpace(*input.EscalationTo))
		if err != nil {
			return nil, apierror.BadRequest("invalid escalation_to")
		}
		raw := json.RawMessage(escBytes)
		agent.EscalationTo = &raw
	}
	// AcceptsFrom: nil is left as-is on purpose — AgentRepo.Create already
	// defaults a nil value to `["*"]` (explicit "accept from anyone"), which
	// is exactly what an omitted field should mean here.
	if input.AcceptsFrom != nil {
		agent.AcceptsFrom = input.AcceptsFrom
	}

	// CreateWithHomeGrant (not plain Create) — it also creates the agent's
	// home agent_workspace_grants row, atomically, so a newly registered
	// agent is visible through agent_workspace_grants immediately instead of
	// living on the legacy agents-table path indefinitely.
	if s.quotaSvc != nil {
		if err := s.quotaSvc.WithAddAgentQuota(ctx, input.WorkspaceID, agent.ReaderProjectID != nil, func(txCtx context.Context) error {
			return s.agentRepo.CreateWithHomeGrant(txCtx, agent)
		}); err != nil {
			return nil, err
		}
	} else if err := s.agentRepo.CreateWithHomeGrant(ctx, agent); err != nil {
		return nil, err
	}

	recordSponsor(ctx, s.sponsors, agent.ID, input.SupervisorUserID)

	return &RegisterAgentOutput{
		Agent:  agent,
		APIKey: rawKey,
	}, nil
}

// GetByID retrieves an agent by its ID.
func (s *agentService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Agent, error) {
	agent, err := s.agentRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, apierror.NotFound("Agent")
	}
	return agent, nil
}

// Update persists changes to an existing agent.
func (s *agentService) Update(ctx context.Context, agent *domain.Agent) error {
	existing, err := s.agentRepo.GetByID(ctx, agent.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Agent")
	}
	// Checked here rather than in the handlers so every path that writes an
	// agent is covered. Only on change: an unrelated edit to an agent that
	// still carries a pre-validation value must not start failing — delivery
	// re-checks that value and skips it anyway.
	if agent.CallbackURL != existing.CallbackURL {
		if err := ValidateAgentCallbackURL(agent.CallbackURL); err != nil {
			return err
		}
	}
	agent.UpdatedAt = timeNow()
	return s.agentRepo.Update(ctx, agent)
}

// Delete removes an agent after verifying it exists.
func (s *agentService) Delete(ctx context.Context, id uuid.UUID) error {
	existing, err := s.agentRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if existing == nil {
		return apierror.NotFound("Agent")
	}
	return s.agentRepo.Delete(ctx, id)
}

// List returns a paginated list of agents for the given workspace.
func (s *agentService) List(ctx context.Context, workspaceID uuid.UUID, filter repository.AgentFilter, pg pagination.Params) (*pagination.Page[domain.Agent], error) {
	pg.Normalize()
	return s.agentRepo.List(ctx, workspaceID, filter, pg)
}

// Heartbeat updates the agent's heartbeat timestamp and optionally stores status/message/metadata.
func (s *agentService) Heartbeat(ctx context.Context, agentID uuid.UUID, input *HeartbeatInput) error {
	var params *repository.UpdateHeartbeatParams
	if input != nil {
		params = &repository.UpdateHeartbeatParams{
			Status:    input.Status,
			Message:   input.Message,
			Metadata:  input.Metadata,
			AgentType: input.AgentType,
			Model:     input.Model,
		}
	}
	if err := s.agentRepo.UpdateHeartbeat(ctx, agentID, params); err != nil {
		return err
	}

	// Push checkout_expires forward for this agent's live checkouts, in
	// projects that opted into mid_pipeline.heartbeat_extends_checkout
	// (audit §1.2). Best-effort: never blocks or fails the heartbeat itself,
	// and a nil extender (not wired, e.g. in most tests) is a silent no-op.
	if s.checkoutExtender != nil {
		s.checkoutExtender.ExtendCheckoutsOnHeartbeat(ctx, agentID)
	}

	// Write to agent activity log (best-effort).
	if s.agentActLogRepo != nil {
		agent, err := s.agentRepo.GetByID(ctx, agentID)
		if err == nil && agent != nil {
			entry := &domain.AgentActivityLog{
				AgentID:     agentID,
				WorkspaceID: agent.WorkspaceID,
				EventType:   "heartbeat",
			}
			if input != nil {
				entry.Message = input.Message
				entry.Metadata = input.Metadata
				entry.TaskID = input.CurrentTaskID
			}
			_ = s.agentActLogRepo.Create(ctx, entry)
		}
	}

	return nil
}

// TouchLastSeen bumps last_heartbeat for the agent without changing status.
func (s *agentService) TouchLastSeen(ctx context.Context, agentID uuid.UUID) error {
	return s.agentRepo.TouchLastSeenBatch(ctx, []uuid.UUID{agentID})
}

// CreateActivityLog writes an entry to the agent activity log.
func (s *agentService) CreateActivityLog(ctx context.Context, entry *domain.AgentActivityLog) error {
	if s.agentActLogRepo == nil {
		return nil
	}
	return s.agentActLogRepo.Create(ctx, entry)
}

// ListActivityLog returns paginated activity log entries for a given agent.
func (s *agentService) ListActivityLog(ctx context.Context, agentID uuid.UUID, filter repository.AgentActivityLogFilter, pg pagination.Params) (*pagination.Page[domain.AgentActivityLog], error) {
	if s.agentActLogRepo == nil {
		return pagination.NewPage([]domain.AgentActivityLog{}, 0, pg), nil
	}
	pg.Normalize()
	return s.agentActLogRepo.List(ctx, agentID, filter, pg)
}

// Authenticate verifies an API key and resolves the caller's identity for the
// requested workspace.
//
// workspaceSlug is trusted only to BOOTSTRAP which workspace ID to search —
// it is a mutable string re-parsed from the presented key's own plaintext
// (agk_{slug}_{random}, fixed at issue time, never updated if the workspace
// is later renamed) and, since migration 20260911002 + WorkspaceRepo.Delete's
// rename-on-delete, a slug a deleted workspace once held can
// be reused by a completely unrelated new workspace. GetBySlug below always
// resolves to whichever workspace is LIVE under that slug right now — which,
// for a key issued before a deletion+reuse, is NOT the workspace the key was
// issued for. That is fine ONLY because every lookup that follows
// (GetByWorkspaceAndPrefix / GetByAPIKeyPrefix) re-scopes by that workspace's
// immutable id, never by the slug string again — a row that actually belongs
// to the original (now-deleted) workspace carries that workspace's own id
// forever and can never match a query scoped to some other workspace's id,
// no matter what slug either of them answers to. Do not "simplify" either
// lookup to filter by slug instead of workspace_id — that would resurrect
// exactly the hole an internal ticket audited this function for. Regression
// coverage against real Postgres (not mocks — the thing being proven is SQL
// scoping): agent_key_workspace_reuse_db_test.go.
//
// The lookup goes through agent_workspace_grants first (task U2): agent_id,
// workspace_id and workspace role all come from the CONNECTION that matched,
// never assumed from the agent's home row. Only when no connection exists at
// all for (workspace, prefix) — an agent that predates U1's backfill, or
// grantRepo not wired — does this fall back to the pre-U2 path against
// agents.* directly. A connection that DOES exist but is revoked is an
// outright denial, not a fallback: the whole point of a revoke is that the
// same underlying key must stop working immediately (see
// authenticateViaGrant / the AC4 red control on task U2).
func (s *agentService) Authenticate(ctx context.Context, workspaceSlug, apiKey string) (*domain.Agent, error) {
	ws, err := s.workspaceRepo.GetBySlug(ctx, workspaceSlug)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, apierror.Unauthorized("invalid API key")
	}

	prefix := extractPrefix(apiKey, workspaceSlug)

	// An additional key (POST /agents/{id}/keys) is looked up first: it has no
	// connection row, so without this it would fall through to the legacy lookup
	// and be denied. A prefix that is not one of these, or a digest that does not
	// match (a prefix collision with an original key), continues below.
	if agent, err := s.authenticateViaAgentKey(ctx, ws.ID, prefix, apiKey); err != nil || agent != nil {
		return agent, err
	}

	if s.grantRepo != nil {
		grant, err := s.grantRepo.GetByWorkspaceAndPrefix(ctx, ws.ID, prefix)
		if err != nil {
			return nil, err
		}
		if grant != nil {
			if grant.IsRevoked() {
				return nil, apierror.Unauthorized("invalid API key")
			}
			return s.authenticateViaGrant(ctx, grant, apiKey)
		}
		// Transitional: no connection row for this (workspace, prefix) at
		// all — fall back to the legacy path and log it, so the fallback can
		// be retired once this line stops firing (see task U2 description).
		slog.Info("agent auth fallback: no agent_workspace_grants connection, using legacy agents-table lookup", "workspace_id", ws.ID, "prefix", prefix)
	}

	return s.authenticateLegacy(ctx, ws.ID, prefix, apiKey)
}

// authenticateViaAgentKey resolves an additional agent key. (nil, nil) means "not
// one of these, keep looking"; a revoked or expired key that DID match is a
// denial, never a fall-through — the whole point of DELETE .../keys/{id} is that
// the key stops working.
func (s *agentService) authenticateViaAgentKey(ctx context.Context, workspaceID uuid.UUID, prefix, apiKey string) (*domain.Agent, error) {
	if s.keyRepo == nil {
		return nil, nil
	}
	key, err := s.keyRepo.GetByPrefix(ctx, workspaceID, prefix)
	if err != nil {
		return nil, err
	}
	if key == nil || !agentKeyDigestMatches(key.KeySHA256, apiKey) {
		return nil, nil
	}
	now := timeNow()
	if key.RevokedAt != nil || (key.ExpiresAt != nil && !now.Before(*key.ExpiresAt)) {
		return nil, apierror.Unauthorized("invalid API key")
	}
	agent, err := s.agentRepo.GetByID(ctx, key.AgentID)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, apierror.Unauthorized("invalid API key")
	}

	resolved := *agent
	resolved.WorkspaceID = key.WorkspaceID
	resolved.WorkspaceRole = legacyGrantRole
	// The agent's own ExpiresAt belongs to its ORIGINAL key. Carrying it over
	// would let revoking or expiring that key kill this one (and the cache's
	// own expiry re-check reads this field), so the key's expiry replaces it.
	resolved.ExpiresAt = key.ExpiresAt
	keyID := key.ID
	resolved.KeyID = &keyID
	if s.grantRepo != nil {
		if grant, gerr := s.grantRepo.GetByAgentAndWorkspace(ctx, agent.ID, key.WorkspaceID); gerr != nil {
			return nil, gerr
		} else if grant != nil {
			if grant.IsRevoked() {
				return nil, apierror.Unauthorized("invalid API key")
			}
			resolved.WorkspaceRole = grant.Role
			grantID := grant.ID
			resolved.GrantID = &grantID
		}
	}
	s.touchKeyUsed(ctx, &key.ID, nil)
	return &resolved, nil
}

// touchKeyUsed stamps last_used for GET /agents/{id}/keys; best effort, a
// failure never fails a login. Exactly one of keyID / primaryAgent is set.
func (s *agentService) touchKeyUsed(ctx context.Context, keyID, primaryAgent *uuid.UUID) {
	if s.keyRepo == nil {
		return
	}
	if keyID != nil {
		_ = s.keyRepo.TouchLastUsed(ctx, *keyID)
	} else if primaryAgent != nil {
		_ = s.keyRepo.TouchPrimaryLastUsed(ctx, *primaryAgent)
	}
}

// authenticateViaGrant verifies apiKey against an active connection's own key
// material and returns the agent with identity fields overridden from the
// connection — WorkspaceID and WorkspaceRole reflect where the caller just
// authenticated INTO, which is not necessarily the agent's home workspace.
func (s *agentService) authenticateViaGrant(ctx context.Context, grant *domain.AgentWorkspaceGrant, apiKey string) (*domain.Agent, error) {
	if err := s.verifyGrantKey(ctx, grant, apiKey); err != nil {
		return nil, err
	}

	agent, err := s.agentRepo.GetByID(ctx, grant.AgentID)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		// The connection points at an agent row that no longer exists (or is
		// soft-deleted). Same response as any other invalid key — don't leak
		// which half of the check failed.
		return nil, apierror.Unauthorized("invalid API key")
	}

	if agent.IsKeyExpiredAt(timeNow()) {
		return nil, apierror.Unauthorized("API key expired")
	}

	// Copy before mutating: agent came back from a repository whose contract
	// says nothing about whether the pointer is shared (the in-memory test
	// double hands back the very pointer it stores), so writing through it
	// would corrupt state the caller does not own.
	resolved := *agent
	resolved.WorkspaceID = grant.WorkspaceID
	resolved.WorkspaceRole = grant.Role
	grantID := grant.ID
	resolved.GrantID = &grantID
	if grant.WorkspaceID == agent.WorkspaceID {
		s.touchKeyUsed(ctx, nil, &agent.ID)
	}
	return &resolved, nil
}

// verifyGrantKey checks apiKey against a connection's stored credentials,
// preferring the keyed digest and falling back to bcrypt, exactly like
// verifyAPIKey does for the agents table. Without the digest every agent
// reconnecting to a freshly restarted API paid a ~163 ms bcrypt on a 2-core
// host, which queued into a burst of slow requests.
func (s *agentService) verifyGrantKey(ctx context.Context, grant *domain.AgentWorkspaceGrant, apiKey string) error {
	if grant.APIKeySHA256 != "" {
		if !agentKeyDigestMatches(grant.APIKeySHA256, apiKey) {
			return apierror.Unauthorized("invalid API key")
		}
		return nil
	}
	if err := bcrypt.CompareHashAndPassword([]byte(grant.APIKeyHash), bcryptInput(apiKey)); err != nil {
		return apierror.Unauthorized("invalid API key")
	}
	// Best effort: the key verified, so a failed write only costs one more bcrypt.
	_ = s.grantRepo.SetAPIKeySHA256(ctx, grant.ID, agentKeyDigest(apiKey), grant.APIKeyHash)
	return nil
}

// IsGrantRevoked implements GrantRevocationChecker: a fast PK-keyed
// revocation check for cachedAgentAuth to run on a cache hit (see that
// interface's doc for why this exists as a separate, cheaper path from
// Authenticate). grantRepo unwired reports false — the same "behave as if
// U2 never happened" default every other grantRepo-nil branch in this file
// uses.
func (s *agentService) IsGrantRevoked(ctx context.Context, grantID uuid.UUID) (bool, error) {
	if s.grantRepo == nil {
		return false, nil
	}
	return s.grantRepo.IsRevoked(ctx, grantID)
}

// GrantState implements GrantStateChecker (revocation + current role).
func (s *agentService) GrantState(ctx context.Context, grantID uuid.UUID) (revoked bool, role string, err error) {
	if s.grantRepo == nil {
		return false, "", nil
	}
	return s.grantRepo.GetState(ctx, grantID)
}

// IsWorkspaceDeleted implements WorkspaceDeletionChecker: reports whether
// workspaceID no longer resolves — soft-deleted or never existed, same
// question workspaceRepo.GetByID already answers for every other caller.
// See the interface doc for why cachedAgentAuth needs this on a cache hit:
// Authenticate itself always gets this right via
// GetBySlug/GetByID's own deleted_at filter, but a hit never reaches
// Authenticate at all.
func (s *agentService) IsWorkspaceDeleted(ctx context.Context, workspaceID uuid.UUID) (bool, error) {
	ws, err := s.workspaceRepo.GetByID(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	return ws == nil, nil
}

// authenticateLegacy is the pre-U2 lookup: find the agent directly by
// (workspace, prefix) in agents.* and verify against its own key material.
// WorkspaceRole is set to the same default a fresh connection would get
// (legacyGrantRole), so a caller reading it never has to special-case "no
// connection yet" as a third state.
func (s *agentService) authenticateLegacy(ctx context.Context, workspaceID uuid.UUID, prefix, apiKey string) (*domain.Agent, error) {
	agent, err := s.agentRepo.GetByAPIKeyPrefix(ctx, workspaceID, prefix)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, apierror.Unauthorized("invalid API key")
	}

	if err := s.verifyAPIKey(ctx, agent, apiKey); err != nil {
		return nil, err
	}

	if agent.IsKeyExpiredAt(timeNow()) {
		return nil, apierror.Unauthorized("API key expired")
	}

	// Same defensive copy as authenticateViaGrant — see its comment.
	resolved := *agent
	resolved.WorkspaceRole = legacyGrantRole
	s.touchKeyUsed(ctx, nil, &agent.ID)
	return &resolved, nil
}

// verifyAPIKey checks apiKey against the agent's stored credentials, preferring
// the keyed digest and falling back to bcrypt.
//
// The fallback is not a permanent second branch: it exists because bcrypt is
// one-way, so no migration could have backfilled api_key_sha256 — the plaintext
// only exists at the moment a key is issued or presented. A row therefore leaves
// the slow path the first time its key is used, and never returns to it.
//
// Note what the fast path also fixes: a WRONG key against an agent whose digest
// is populated now costs one HMAC instead of a full bcrypt comparison. Before
// this, presenting a valid prefix with a wrong secret burned ~163 ms of server
// CPU per attempt, from an unauthenticated caller.
func (s *agentService) verifyAPIKey(ctx context.Context, agent *domain.Agent, apiKey string) error {
	if agent.APIKeySHA256 != "" {
		if !agentKeyDigestMatches(agent.APIKeySHA256, apiKey) {
			return apierror.Unauthorized("invalid API key")
		}
		return nil
	}

	if err := bcrypt.CompareHashAndPassword([]byte(agent.APIKeyHash), bcryptInput(apiKey)); err != nil {
		return apierror.Unauthorized("invalid API key")
	}

	// Opportunistic write: the plaintext is in hand exactly here and nowhere
	// else. A failure is not the caller's problem — the key verified — so it
	// only costs this agent one more slow authentication.
	digest := agentKeyDigest(apiKey)
	if setErr := s.agentRepo.SetAPIKeySHA256(ctx, agent.ID, digest, agent.APIKeyHash); setErr == nil {
		agent.APIKeySHA256 = digest
	}
	return nil
}

// ListSubAgents returns direct children (recursive=false) or all descendants
// (recursive=true, depth limited to 10) of the given parent agent.
func (s *agentService) ListSubAgents(ctx context.Context, parentID uuid.UUID, recursive bool) ([]domain.Agent, error) {
	// Verify parent agent exists first.
	parent, err := s.agentRepo.GetByID(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if parent == nil {
		return nil, apierror.NotFound("Agent")
	}

	if recursive {
		return s.agentRepo.GetSubAgentTree(ctx, parentID)
	}

	// Non-recursive: list only direct children (ignore pagination limits — return all).
	filter := repository.AgentFilter{
		ParentAgentID: &parentID,
	}
	page, err := s.agentRepo.List(ctx, parent.WorkspaceID, filter, pagination.Params{Page: 1, PageSize: 1000})
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

// RotateAPIKey generates a new API key for the agent, replacing the old one.
// Returns the new raw key (shown only once).
func (s *agentService) RotateAPIKey(ctx context.Context, agentID uuid.UUID) (string, error) {
	agent, err := s.agentRepo.GetByID(ctx, agentID)
	if err != nil {
		return "", err
	}
	if agent == nil {
		return "", apierror.NotFound("Agent")
	}

	ws, err := s.workspaceRepo.GetByID(ctx, agent.WorkspaceID)
	if err != nil {
		return "", err
	}
	if ws == nil {
		return "", apierror.NotFound("Workspace")
	}

	rawKey, err := generateAPIKey(ws.Slug)
	if err != nil {
		return "", apierror.InternalError("failed to generate API key")
	}

	hash, err := bcrypt.GenerateFromPassword(bcryptInput(rawKey), bcryptCost)
	if err != nil {
		return "", apierror.InternalError("failed to hash API key")
	}

	now := timeNow()
	expires := now.Add(agentKeyDefaultTTL)

	agent.APIKeyHash = string(hash)
	agent.APIKeySHA256 = agentKeyDigest(rawKey)
	agent.APIKeyPrefix = extractPrefix(rawKey, ws.Slug)
	agent.LastRotatedAt = &now
	agent.ExpiresAt = &expires
	agent.UpdatedAt = now

	// RotateHomeGrantKey (not plain Update) — it also rewrites the key
	// material on the agent's home agent_workspace_grants row, atomically.
	// Without this the grant row keeps authenticating under the OLD key
	// forever: Authenticate looks a presented key up by its OWN prefix
	// through the grant table first, and a stale grant row still matches on
	// the old prefix even after agents.api_key_prefix has moved on (task
	// Rotation half).
	if err := s.agentRepo.RotateHomeGrantKey(ctx, agent); err != nil {
		return "", err
	}

	return rawKey, nil
}

// GetBySlug returns the agent a handle addresses in a workspace.
// Returns (nil, nil) when no matching agent exists.
//
// Lookup order, first hit wins:
//  1. a home agent with that slug;
//  2. an agent holding an ACTIVE grant into the workspace with that slug, so
//     @mentions reach guests; two guests sharing the slug is an ambiguity
//     reported as an error, never resolved by picking one (same rule as
//     taskService's assignee-by-slug lookup);
//  3. the one home agent whose name equals the handle case-insensitively;
//  4. the one granted agent whose name equals it.
//
// Steps 3 and 4 never take a handle that is a workspace member's username
// (see getByNameFold).
//
// Steps 3 and 4 exist because people address agents by name and a name is
// not always the slug. A slug always beats a name. Two agents sharing the name is no unique match and
// returns (nil, nil): the handle stays unresolved exactly as it was before the
// name fallback, so no caller starts refusing a comment over a duplicate name.
func (s *agentService) GetBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Agent, error) {
	agent, err := s.agentRepo.GetBySlug(ctx, workspaceID, slug)
	if err != nil || agent != nil {
		return agent, err
	}
	var grants []domain.AgentWorkspaceGrantWithAgent
	if s.grantRepo != nil {
		grants, err = s.grantRepo.ListActiveByWorkspace(ctx, workspaceID)
		if err != nil {
			return nil, err
		}
		var match *uuid.UUID
		for _, g := range grants {
			if g.Agent.Slug != slug {
				continue
			}
			if match != nil {
				return nil, fmt.Errorf("agent slug=%q is ambiguous: several granted agents share it", slug)
			}
			id := g.AgentID
			match = &id
		}
		if match != nil {
			return s.agentRepo.GetByID(ctx, *match)
		}
	}
	return s.getByNameFold(ctx, workspaceID, slug, grants)
}

// getByNameFold is GetBySlug's name fallback: the unique home agent named
// name, else the unique granted agent named name, else (nil, nil).
//
// A person's username outranks an agent's display name. Callers such as
// firstResolvedUserSlug and the gate-owner check use GetBySlug to tell an
// agent address from a human login; a name match on a handle that is also a
// workspace member's username would silently take the address away from the
// person (no blocking gate, no notification). So the fallback stays off when
// the handle is a username in the workspace, when that cannot be checked (no
// user repository) and when the check itself fails: each of those leaves the
// handle exactly as it resolved before the fallback existed.
func (s *agentService) getByNameFold(
	ctx context.Context, workspaceID uuid.UUID, name string, grants []domain.AgentWorkspaceGrantWithAgent,
) (*domain.Agent, error) {
	if strings.TrimSpace(name) == "" || s.userRepo == nil {
		return nil, nil
	}
	if u, err := s.userRepo.GetByUsername(ctx, workspaceID, name); err != nil || u != nil {
		return nil, nil //nolint:nilerr // an unverifiable handle keeps its pre-fallback resolution
	}
	homes, err := s.agentRepo.ListByNameFold(ctx, workspaceID, name, 2)
	if err != nil {
		return nil, err
	}
	switch len(homes) {
	case 1:
		a := homes[0]
		return &a, nil
	case 0:
	default:
		return nil, nil
	}
	var match *uuid.UUID
	for _, g := range grants {
		if !strings.EqualFold(g.Agent.Name, name) {
			continue
		}
		if match != nil && *match != g.AgentID {
			return nil, nil
		}
		id := g.AgentID
		match = &id
	}
	if match == nil {
		return nil, nil
	}
	return s.agentRepo.GetByID(ctx, *match)
}
