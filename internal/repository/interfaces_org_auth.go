package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// WorkspaceRepository manages persistence for workspaces.
type WorkspaceRepository interface {
	Create(ctx context.Context, workspace *domain.Workspace) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Workspace, error)
	GetBySlug(ctx context.Context, slug string) (*domain.Workspace, error)
	Update(ctx context.Context, workspace *domain.Workspace) error
	Delete(ctx context.Context, id uuid.UUID) error
	ListByOwner(ctx context.Context, ownerID uuid.UUID) ([]domain.Workspace, error)
	// ListForUser returns workspaces the user is a member of, plus the ones
	// they own (legacy owners may have no workspace_members row).
	ListForUser(ctx context.Context, userID uuid.UUID) ([]domain.Workspace, error)
}

// ProjectFilter defines filtering options for listing projects.
type ProjectFilter struct {
	IsArchived    *bool
	Search        string
	MemberUserID  *uuid.UUID // Filter to projects where this user is a member.
	MemberAgentID *uuid.UUID // Filter to projects where this agent is a member.
	// ExtensionConnectionID filters to the projects this extension connection
	// may reach (see ExtensionProjectScopeRepository). Nil: no such filter.
	ExtensionConnectionID *uuid.UUID
}

// ProjectRepository manages persistence for projects.
type ProjectRepository interface {
	Create(ctx context.Context, project *domain.Project) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.Project, error)
	GetBySlug(ctx context.Context, workspaceID uuid.UUID, slug string) (*domain.Project, error)
	Update(ctx context.Context, project *domain.Project) error
	Delete(ctx context.Context, id uuid.UUID) error
	List(ctx context.Context, workspaceID uuid.UUID, filter ProjectFilter, pg pagination.Params) (*pagination.Page[domain.Project], error)
}

// ProjectCreateTransactor runs project creation and workflow initialization in a
// single workspace-scoped transaction when no quota lock is required.
type ProjectCreateTransactor interface {
	RunProjectCreate(ctx context.Context, workspaceID uuid.UUID, fn func(context.Context) error) error
}

// ProjectReaderRepository issues project readers (docs/project-reader.md).
type ProjectReaderRepository interface {
	// CreateProjectReader inserts agent (ReaderProjectID set), its home grant
	// with role viewer and its viewer membership of that project in ONE
	// transaction. The project must be live and in agent.WorkspaceID, else
	// apierror NotFound("Project") and nothing is written.
	CreateProjectReader(ctx context.Context, agent *domain.Agent) error
}

// UserRepository manages persistence for users.
type UserRepository interface {
	Create(ctx context.Context, user *domain.User) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.User, error)
	GetByEmail(ctx context.Context, email string) (*domain.User, error)
	Update(ctx context.Context, user *domain.User) error
	// UsernameExists reports whether any user already holds the given username (case-insensitive, global).
	UsernameExists(ctx context.Context, username string) (bool, error)
	// SearchAddableUsers returns users the caller may be shown while looking for
	// someone to add to a workspace: an exact address match anywhere on the
	// instance, plus loose matches restricted to people the caller already shares
	// a workspace with. Pass uuid.Nil for callerID when the caller is not a user
	// (agent key), which leaves only the exact-address rule. It replaced an
	// instance-wide substring search that let any workspace owner enumerate the
	// whole user directory — see the implementation for the full note.
	SearchAddableUsers(ctx context.Context, callerID uuid.UUID, query string, limit int) ([]domain.User, error)
	// GetByUsername returns the user with the given username in the workspace, or (nil, nil) if not found.
	GetByUsername(ctx context.Context, workspaceID uuid.UUID, username string) (*domain.User, error)
	// SearchInWorkspace returns users who are workspace members and whose display_name, username, or email match the query (ILIKE), up to limit results.
	SearchInWorkspace(ctx context.Context, workspaceID uuid.UUID, query string, limit int) ([]domain.User, error)
	// GetByUsernameGlobal returns the user with the given username across all workspaces, or (nil, nil) if not found.
	// Used for global uniqueness checks (ix_users_username is a global unique index, not workspace-scoped).
	GetByUsernameGlobal(ctx context.Context, username string) (*domain.User, error)
	// Count returns the total number of users on the instance. Used to detect a
	// fresh install (zero users) so the first registration can bypass a closed
	// registration policy — otherwise a closed self-host instance could never
	// be bootstrapped.
	Count(ctx context.Context) (int, error)
	// UpdateEmail rewrites the login address. Returns ErrEmailTaken when another
	// account already holds it (unique index on lower(email)).
	UpdateEmail(ctx context.Context, userID uuid.UUID, email string) error
	// UpdatePasswordHash replaces the stored bcrypt hash.
	UpdatePasswordHash(ctx context.Context, userID uuid.UUID, hash string) error
}

// ErrEmailTaken is returned by UserRepository.UpdateEmail when the address
// already belongs to another account.
var ErrEmailTaken = errors.New("email already belongs to another account")

// ErrOIDCEmailConflict is returned when an inbound OIDC identity cannot be
// linked to an existing local user with the same email (unverified email or
// conflicting identity already linked for the same issuer).
var ErrOIDCEmailConflict = errors.New("oidc identity conflicts with existing account")

// ErrOIDCUserInactive is returned when an inbound OIDC login matches a
// deactivated user account.
var ErrOIDCUserInactive = errors.New("oidc user account is inactive")

// UserIdentityRepository manages persistence for external OIDC user identities.
type UserIdentityRepository interface {
	GetByIssuerSubject(ctx context.Context, issuer, subject string) (*domain.UserIdentity, error)
	Create(ctx context.Context, identity *domain.UserIdentity) error
	TouchLastLogin(ctx context.Context, id uuid.UUID, emailAtLogin string, at time.Time) error
	ListByUserID(ctx context.Context, userID uuid.UUID) ([]domain.UserIdentity, error)
}

// OIDCProvisionInput holds verified identity claims for transactional JIT user
// provisioning or linking on OIDC callback.
type OIDCProvisionInput struct {
	DefaultLocale           string
	Issuer                  string
	Subject                 string
	Email                   string
	EmailVerified           bool
	Name                    string
	CreatePersonalWorkspace bool
	Now                     time.Time
	GeneratePasswordHash    func() (string, error)
	UsernameCandidate       func(attempt int) string
}

// OIDCProvisionResult reports the resolved Mesh user and whether it was created.
type OIDCProvisionResult struct {
	User    *domain.User
	Created bool
}

// OIDCProvisioner atomically resolves, links, or provisions a Mesh user (and at
// most one personal workspace when CreatePersonalWorkspace is true) for a
// verified external OIDC identity.
type OIDCProvisioner interface {
	ProvisionOIDCUser(ctx context.Context, in OIDCProvisionInput) (*OIDCProvisionResult, error)
}

// RefreshToken represents a stored refresh token record.
type RefreshToken struct {
	ID        uuid.UUID  `db:"id"`
	UserID    uuid.UUID  `db:"user_id"`
	TokenHash string     `db:"token_hash"`
	ExpiresAt time.Time  `db:"expires_at"`
	CreatedAt time.Time  `db:"created_at"`
	RevokedAt *time.Time `db:"revoked_at"`
	// ReplacedByHash is the hash of the token that succeeded this one in an
	// ORDINARY rotation, set by the same winning RevokeByHash that revoked it.
	// Nil means either this token is still live, or it died some other way —
	// an explicit RevokeByUserID call (logout, theft detection) never touches
	// this column.
	//
	// This is what lets auth.Service tell "this token died in a rotation
	// whose response the client may never have seen" from "this token died
	// because someone declared the session compromised or logged out" —
	// see auth.Service.RefreshTokens / handleTokenReuse.
	ReplacedByHash *string `db:"replaced_by_hash"`
}

// RefreshTokenRepository manages persistence for refresh tokens.
type RefreshTokenRepository interface {
	Create(ctx context.Context, userID uuid.UUID, tokenHash string, expiresAt time.Time) error
	GetByHash(ctx context.Context, tokenHash string) (*RefreshToken, error)
	RevokeByUserID(ctx context.Context, userID uuid.UUID) error
	// RevokeByHash atomically revokes the token with this hash if and only if it is
	// still un-revoked, recording successorHash as its ReplacedByHash in the same
	// write. It reports whether THIS call performed the revocation, which is the
	// sole authority on who won a concurrent one-shot rotation: exactly one caller
	// can ever observe true for a given token. A false with a nil error means the
	// token was already consumed (by a racing request or an earlier one) — the
	// caller must treat it as reuse, never as success.
	//
	// Revoke and successor are one write so no reader can ever see the token
	// revoked but not yet linked: a replay landing while the winner is still
	// minting the successor is classified exactly like one landing after it.
	RevokeByHash(ctx context.Context, tokenHash, successorHash string) (bool, error)
	DeleteExpired(ctx context.Context) error
}

// HumanWithProjects pairs a workspace member with their project affiliation names.
type HumanWithProjects struct {
	domain.WorkspaceMemberWithUser
	Projects []string
}

// WorkspaceMemberRepository manages persistence for workspace members.
type WorkspaceMemberRepository interface {
	Create(ctx context.Context, member *domain.WorkspaceMember) error
	GetByWorkspaceAndUser(ctx context.Context, workspaceID, userID uuid.UUID) (*domain.WorkspaceMember, error)
	// GetRole returns the role string for a given workspace + user combination.
	// Returns an error if the membership does not exist.
	GetRole(ctx context.Context, workspaceID, userID uuid.UUID) (string, error)
	// List returns all members of a workspace with user details joined.
	List(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceMemberWithUser, error)
	// ListWithProjects returns all workspace members with their project affiliations.
	ListWithProjects(ctx context.Context, workspaceID uuid.UUID) ([]HumanWithProjects, error)
	// UpdateRole changes the role for a given workspace + user.
	UpdateRole(ctx context.Context, workspaceID, userID uuid.UUID, role string) error
	// UpdateProfile applies a partial team-profile update (nil field = keep);
	// false when the user is not a member of the workspace.
	UpdateProfile(ctx context.Context, workspaceID, userID uuid.UUID, upd domain.MemberProfileUpdate) (bool, error)
	// Delete removes the workspace membership for the given user.
	Delete(ctx context.Context, workspaceID, userID uuid.UUID) error
	// CountOwners returns the number of members with the "owner" role in the workspace.
	CountOwners(ctx context.Context, workspaceID uuid.UUID) (int, error)
}

// ProjectMemberRepository manages persistence for project-level members.
type ProjectMemberRepository interface {
	Create(ctx context.Context, member *domain.ProjectMember) error
	GetByProjectAndUser(ctx context.Context, projectID, userID uuid.UUID) (*domain.ProjectMember, error)
	GetByProjectAndAgent(ctx context.Context, projectID, agentID uuid.UUID) (*domain.ProjectMember, error)
	// List returns all members of a project with user and agent details joined.
	List(ctx context.Context, projectID uuid.UUID) ([]domain.ProjectMemberWithUser, error)
	// UpdateRole changes the role for a given project + user.
	UpdateRole(ctx context.Context, projectID, userID uuid.UUID, role string) error
	// Delete removes the project membership for the given user.
	Delete(ctx context.Context, projectID, userID uuid.UUID) error
	// DeleteAgent removes the project membership for the given agent.
	DeleteAgent(ctx context.Context, projectID, agentID uuid.UUID) error
	// DeleteByWorkspaceAndUser removes and returns a user's project memberships in a workspace.
	DeleteByWorkspaceAndUser(ctx context.Context, workspaceID, userID uuid.UUID) ([]domain.ProjectMember, error)
	// ExistsMember returns true if the given user or agent is a member of the project.
	ExistsMember(ctx context.Context, projectID uuid.UUID, userID, agentID *uuid.UUID) (bool, error)
	// ListByWorkspaceAndUser returns every project membership row userID holds
	// across projects in workspaceID. Used to mirror a human's own project
	// access onto a newly registered identity acting on their behalf (task
	// ec0bc566: a fresh OAuth connector agent).
	ListByWorkspaceAndUser(ctx context.Context, workspaceID, userID uuid.UUID) ([]domain.ProjectMember, error)
	// ListByWorkspaceAndAgent is ListByWorkspaceAndUser's connector-agent
	// counterpart: every project membership row agentID holds across projects
	// in workspaceID. Used to diff a connector agent's mirrored access
	// against its supervisor's CURRENT access (task cf226500).
	ListByWorkspaceAndAgent(ctx context.Context, workspaceID, agentID uuid.UUID) ([]domain.ProjectMember, error)
	// UpdateRoleAgent is UpdateRole's connector-agent counterpart: changes the
	// role for a given project + agent.
	UpdateRoleAgent(ctx context.Context, projectID, agentID uuid.UUID, role string) error
}

// WorkspaceInviteRepository manages persistence for pending workspace invitations.
type WorkspaceInviteRepository interface {
	Create(ctx context.Context, invite *domain.WorkspaceInvite) error
	GetByID(ctx context.Context, id uuid.UUID) (*domain.WorkspaceInvite, error)
	// GetByToken looks up a pending invite by its signed token. Returns nil if not found.
	GetByToken(ctx context.Context, token string) (*domain.WorkspaceInvite, error)
	// ListByWorkspace returns all non-expired, unaccepted invites for a workspace.
	ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.WorkspaceInvite, error)
	// Accept marks the invite as accepted (sets accepted_at = NOW()).
	Accept(ctx context.Context, id uuid.UUID) error
	Delete(ctx context.Context, id uuid.UUID) error
	// DeleteExpired removes expired unaccepted invites. Returns rows deleted.
	DeleteExpired(ctx context.Context) (int64, error)
}

// PushSubscriptionRepository manages persistence for Web Push subscriptions.
type PushSubscriptionRepository interface {
	Upsert(ctx context.Context, sub *domain.PushSubscription) error
	Delete(ctx context.Context, id uuid.UUID) error
	DeleteByEndpoint(ctx context.Context, userID uuid.UUID, endpoint string) error
	ListByUser(ctx context.Context, userID uuid.UUID) ([]domain.PushSubscription, error)
	GetByEndpoint(ctx context.Context, endpoint string) (*domain.PushSubscription, error)
}

// SecretRepository manages the write-only secrets store.
// Every method here returns or accepts domain.Secret, which has no field
// capable of carrying a value — that is what makes "no read path returns
// plaintext or ciphertext" a property the compiler can help enforce, not
// just something a test happens to check.
type SecretRepository interface {
	// Create stores input.Value in Keep and inserts a new current row. Returns
	// apierror.Conflict if a current (unrotated) secret already exists for
	// the same workspace/scope/name — callers must Rotate instead.
	Create(ctx context.Context, input domain.CreateSecretInput) (domain.Secret, error)
	// Rotate stamps the current row's rotated_at and inserts a new current
	// row with the new value, in one transaction. Returns apierror.NotFound
	// if there is no current secret to rotate.
	Rotate(ctx context.Context, workspaceID uuid.UUID, scope domain.SecretScope, projectID, agentID *uuid.UUID, name string, input domain.CreateSecretInput) (domain.Secret, error)
	// Delete stamps rotated_at on the current row without inserting a
	// replacement, ending materialization for that name. History is kept,
	// not hard-deleted — same audit-trail posture as activity_log.
	Delete(ctx context.Context, workspaceID uuid.UUID, scope domain.SecretScope, projectID, agentID *uuid.UUID, name string, deletedBy uuid.UUID, deletedByType domain.ActorType) error
	// ListCurrent returns the masked metadata (never a value) for every
	// current secret in scope for the given resolution: all workspace-scope
	// secrets in workspaceID, plus project-scope ones for projectID (if
	// given), plus agent-scope ones for agentID (if given).
	ListCurrent(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID) ([]domain.Secret, error)
	// GetByID returns the masked metadata for one row by id, scoped to
	// workspaceID. It exists so the API can address a secret the way a UI
	// list hands it back — by id — while Rotate and Delete keep operating on
	// the (scope, name) identity that the partial unique indexes are built
	// on. The returned Secret carries RotatedAt, so a caller can tell a
	// current row from a superseded one and refuse to act on the latter
	// rather than silently redirecting the write to whichever row is current
	// now. Returns apierror.NotFound when the id names nothing in this
	// workspace — same answer for "no such row" and "another tenant's row",
	// so the two stay indistinguishable.
	GetByID(ctx context.Context, workspaceID, id uuid.UUID) (domain.Secret, error)
	// AssertScopeRefInWorkspace reports whether the project_id / agent_id a
	// caller supplied actually belong to workspaceID. The DB cannot answer
	// this on its own: secrets.project_id and secrets.agent_id are foreign
	// keys to projects(id) and agents(id) with no workspace predicate, so a
	// row naming ANOTHER tenant's project satisfies every constraint on the
	// table. Returns apierror.ValidationError naming the offending field,
	// with the same message for "no such project" and "not your project" so
	// the endpoint cannot be used to enumerate another tenant's projects.
	// A nil id is not checked — absent is not the same as foreign.
	AssertScopeRefInWorkspace(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID) error
}

// SecretMaterializer reads current secret values from Keep for spawn-time env-file
// materialization (S4). This is a SEPARATE interface from
// SecretRepository on purpose: SecretRepository is what the public secrets
// API (S3) is built on, and it has no method that can return a value at all.
// Wire this interface into exactly one caller — the spawn-hook endpoint —
// never into anything a browser session or a general agent tool reaches.
type SecretMaterializer interface {
	// ResolveCurrentValues reads every CURRENT secret in scope for the
	// given resolution and reports each one's expiry state explicitly — an
	// expired entry is returned WITH Expired=true and an empty Value, so the
	// caller can name it in a loud spawn error rather than silently omit the
	// variable (the task explicitly rejects a silent empty var as worse than
	// a loud failure).
	ResolveCurrentValues(ctx context.Context, workspaceID uuid.UUID, projectID, agentID *uuid.UUID) ([]domain.MaterializedSecret, error)
}

// OAuthRepository persists OAuth 2.0 Authorization Server state (task
// MCP-OAuth 1/5, migration 20260924004): registered clients, one-time
// authorization codes, standing user grants, and opaque access/refresh
// tokens. Bundled into one interface, unlike most other tables in this file,
// because internal/service/oauth_service.go is the only caller and every one
// of its operations touches more than one of these four tables at once.
type OAuthRepository interface {
	// --- Clients (table oauth_clients) ---

	// CreateClient inserts a newly registered (DCR) or first-seen (CIMD)
	// client. Callers must have already confirmed no row exists for
	// c.ClientID — the unique index rejects a duplicate as a raw constraint
	// error.
	CreateClient(ctx context.Context, c *domain.OAuthClient) error
	// GetClientByClientID returns (nil, nil) when no such client_id is
	// registered.
	GetClientByClientID(ctx context.Context, clientID string) (*domain.OAuthClient, error)
	// UpdateClientMetadata refreshes a CIMD client's cached document fields
	// (redirect_uris, client_name, grant_types, metadata,
	// metadata_fetched_at) in place, by ID. Never called for a DCR client —
	// there is no document to refetch.
	UpdateClientMetadata(ctx context.Context, c *domain.OAuthClient) error

	// --- Authorization codes (table oauth_authorization_codes) ---

	CreateCode(ctx context.Context, code *domain.OAuthAuthorizationCode) error
	// GetCodeByHash returns (nil, nil) when no such code exists at all —
	// distinct from a code that exists but IsUsable(now) reports false.
	GetCodeByHash(ctx context.Context, codeHash string) (*domain.OAuthAuthorizationCode, error)
	// MarkCodeUsed atomically sets used_at=now and issued_family_id=familyID,
	// guarded by `used_at IS NULL` — returns ok=false (not an error) when the
	// code was already used, so the caller can tell "lost a redemption race /
	// genuine replay" (deny with invalid_grant, and see §oauth.go's replay
	// handling for why it then re-reads the row) apart from a real DB
	// failure.
	MarkCodeUsed(ctx context.Context, id uuid.UUID, now time.Time, familyID uuid.UUID) (ok bool, err error)
	// RedeemCode consumes an authorization code and inserts the token rows it
	// produces in ONE transaction: the used_at/issued_family_id guard (same
	// contract as MarkCodeUsed — ok=false, no error, when the code was
	// already used) and every tokens[i] INSERT commit together or not at all.
	// Without this a failed insert after MarkCodeUsed burns the code and hands
	// the client nothing, and a crash between the two leaves a used code whose
	// family holds no tokens.
	RedeemCode(ctx context.Context, codeID uuid.UUID, now time.Time, familyID uuid.UUID, tokens []*domain.OAuthToken) (ok bool, err error)
	// DeleteExpiredCodes removes codes with expires_at before the given time
	// and returns how many rows were removed. Best-effort housekeeping, not
	// load-bearing for correctness (an expired code is already rejected by
	// IsUsable regardless of whether the row still exists).
	DeleteExpiredCodes(ctx context.Context, before time.Time) (int64, error)
	// DeleteExpiredTokens removes tokens (access and refresh, revoked or not)
	// whose expires_at is before the given time and returns how many rows were
	// removed. Keyed on expires_at, never on revoked_at: a revoked-but-unexpired
	// refresh token has to stay so that presenting it again is still recognised
	// as reuse (RefreshTokenGrant revokes the whole family on it) rather than
	// reading as an unknown token. Best-effort housekeeping like
	// DeleteExpiredCodes — an expired token is already rejected by IsUsable.
	DeleteExpiredTokens(ctx context.Context, before time.Time) (int64, error)

	// --- Grants (table oauth_grants) ---

	CreateGrant(ctx context.Context, g *domain.OAuthGrant) error
	GetGrantByID(ctx context.Context, id uuid.UUID) (*domain.OAuthGrant, error)
	// GetGrantByUserClientWorkspace returns (nil, nil) when the user has no
	// standing grant for this (client, workspace) pair yet — the "create a
	// new connector agent" branch of consent. A REVOKED grant is still
	// returned (not nil) so consent can re-activate it under the same
	// connector agent instead of creating a duplicate one.
	GetGrantByUserClientWorkspace(ctx context.Context, userID uuid.UUID, clientID string, workspaceID uuid.UUID) (*domain.OAuthGrant, error)
	// RetargetGrant points an existing grant at a different connector agent
	// and clears revoked_at, in place (same row, so uq_oauth_grant is not
	// violated). Used by re-consent when the connector agent a grant pointed
	// at was deleted: the grant is the user's standing decision, the agent is
	// only its executor, and a grant that keeps pointing at a dead executor
	// can never authenticate again.
	//
	// It is a compare-and-swap on oldAgentID, and in the same transaction
	// revokes every token and deletes every unredeemed code of the grant.
	// swapped=false (no error) means another consent retargeted the grant
	// first — the caller must discard the agent it registered and use the
	// grant as it now stands.
	RetargetGrant(ctx context.Context, id, oldAgentID, newAgentID uuid.UUID, now time.Time) (swapped bool, err error)
	// ReactivateGrant clears revoked_at on an existing grant row in place —
	// the re-consent path for a previously revoked (client, workspace) pair,
	// so it does not collide with the uq_oauth_grant unique index the way a
	// second CreateGrant would. In the same transaction it revokes the
	// grant's tokens and deletes its unredeemed codes, so anything minted
	// while the grant was revoked cannot come back to life.
	ReactivateGrant(ctx context.Context, id uuid.UUID, now time.Time) error
	// HasAdminRevokedConnector reports whether the workspace holds a live
	// connector agent supervised by userID, named baseName (or "baseName
	// (xxxx)"), whose workspace connection an admin revoked. Consent uses it to
	// keep an admin's revoke binding across a re-registered client_id.
	HasAdminRevokedConnector(ctx context.Context, workspaceID, userID uuid.UUID, baseName string) (bool, error)
	// ListGrantsByUser returns every grant (active or revoked) the user
	// holds, joined with client/agent/workspace brief info — the GET
	// /api/v1/oauth/grants listing ("your connected apps").
	ListGrantsByUser(ctx context.Context, userID uuid.UUID) ([]domain.OAuthGrantWithDetails, error)
	// ListActiveGrants returns every non-revoked grant system-wide. Used by
	// the periodic connector-membership resync job (task cf226500) to find
	// every connector agent whose mirrored project access might have drifted
	// from its supervisor's current one — housekeeping-scale (one sweep),
	// never per-request.
	ListActiveGrants(ctx context.Context) ([]domain.OAuthGrant, error)
	// RevokeGrant sets revoked_at=now if not already set. Idempotent: revoking
	// an already-revoked grant is not an error.
	RevokeGrant(ctx context.Context, id uuid.UUID, now time.Time) error
	// RevokeGrantWithCredentials is RevokeGrant plus revocation of every token
	// and deletion of every unredeemed code of the grant, in one transaction.
	RevokeGrantWithCredentials(ctx context.Context, id uuid.UUID, now time.Time) error

	// --- Tokens (table oauth_tokens) ---

	CreateToken(ctx context.Context, t *domain.OAuthToken) error
	// GetTokenByHash returns (nil, nil) when no such token exists at all —
	// distinct from a token that exists but IsUsable(now) reports false
	// (expired or already revoked). Callers need that distinction: a
	// REVOKED refresh token being presented again is reuse (revoke the
	// family), a token that never existed is just invalid_grant.
	GetTokenByHash(ctx context.Context, tokenHash string) (*domain.OAuthToken, error)
	// RevokeToken marks a single token revoked — used for the single-use
	// refresh-token consumption step of a normal (non-reuse) rotation.
	// Guarded by `revoked_at IS NULL`, same shape as MarkCodeUsed: returns
	// ok=false (not an error) when a concurrent request already revoked this
	// exact row first — the caller MUST treat that as lost-the-race and
	// refuse to also issue a new token pair, or two concurrent refreshes of
	// the same token both succeed and fork the family without either being
	// detected as reuse.
	RevokeToken(ctx context.Context, id uuid.UUID, now time.Time) (ok bool, err error)
	// RotateRefreshToken performs one refresh rotation atomically: revokes the
	// presented refresh token (guarded by `revoked_at IS NULL`, ok=false and
	// nothing written when a concurrent request already claimed it) and
	// inserts the replacement pair, in ONE transaction. A failed insert rolls
	// the revocation back, so the client's presented token is still good for
	// a retry — the alternative (revoke, then insert, no transaction) turns a
	// transient DB error into a permanently dead token that the client's
	// retry then reads as reuse and answers by killing the whole family.
	RotateRefreshToken(ctx context.Context, oldTokenID uuid.UUID, now time.Time, tokens []*domain.OAuthToken) (ok bool, err error)
	// RevokeFamily marks every token sharing familyID revoked — both the
	// reuse-detected response (kill the whole refresh chain a stolen token
	// was rotated through) and a replayed authorization code's response (kill
	// the family that code already produced).
	RevokeFamily(ctx context.Context, familyID uuid.UUID, now time.Time) error
	// RevokeTokensByGrant marks every still-active token under grantID
	// revoked. Used when a grant itself is revoked (POST
	// /api/v1/oauth/grants/:id/revoke) so live tokens die immediately rather
	// than merely failing their next refresh.
	RevokeTokensByGrant(ctx context.Context, grantID uuid.UUID, now time.Time) error

	// --- OpenID Connect identity flow ---

	// UpsertStaticClient creates or refreshes an operator-configured client
	// (registration_type 'static') by client_id. It never takes over a row
	// registered another way: a DCR or CIMD client with the same client_id
	// leaves the row untouched and returns ok=false.
	UpsertStaticClient(ctx context.Context, c *domain.OAuthClient) (ok bool, err error)
	// CreateIdentityCode inserts a one-time identity-flow code.
	CreateIdentityCode(ctx context.Context, code *domain.OAuthIdentityCode) error
	// GetIdentityCodeByHash returns (nil, nil) when no such code exists.
	GetIdentityCodeByHash(ctx context.Context, codeHash string) (*domain.OAuthIdentityCode, error)
	// MarkIdentityCodeUsed sets used_at guarded by `used_at IS NULL`;
	// ok=false means the code was already used (a replay or a lost race).
	MarkIdentityCodeUsed(ctx context.Context, id uuid.UUID, now time.Time) (ok bool, err error)
	// DeleteExpiredIdentityCodes deletes identity codes that expired before
	// the cutoff, returning how many.
	DeleteExpiredIdentityCodes(ctx context.Context, before time.Time) (int64, error)
}

// ThemeRepository is the persistence of theme choices: the instance default
// and one optional row per workspace. Reads return (nil, nil) when nothing was
// ever chosen.
type ThemeRepository interface {
	GetInstance(ctx context.Context) (*domain.ThemeSelection, error)
	// SetInstance stores the choice and bumps its version.
	//
	// Every mutation below takes an optional journal entry (nil: none) and writes
	// it in the mutation's own transaction, so the state and its record commit or
	// fail together. For Set* the stored version is added to the entry's details.
	SetInstance(ctx context.Context, themeID *string, settings json.RawMessage, by uuid.UUID, journal *domain.InstanceExtensionJournalEntry) (*domain.ThemeSelection, error)
	GetWorkspace(ctx context.Context, workspaceID uuid.UUID) (*domain.ThemeSelection, error)
	SetWorkspace(ctx context.Context, workspaceID uuid.UUID, themeID *string, settings json.RawMessage, by uuid.UUID, journal *domain.InstanceExtensionJournalEntry) (*domain.ThemeSelection, error)
	// InstallBuiltin is InstalledExtensionRepository.UpsertBuiltin plus the journal
	// entry in one transaction.
	InstallBuiltin(ctx context.Context, ext *domain.InstalledExtension, journal *domain.InstanceExtensionJournalEntry) error
	// DeleteTheme resets every selection (instance and workspaces) that points at
	// the installed extension to "no theme, no settings" and removes its
	// installed_extensions row, in one transaction. It reports false when there
	// was no such row.
	DeleteTheme(ctx context.Context, extensionID string, journal *domain.InstanceExtensionJournalEntry) (bool, error)
}

// ErrKeepMetadataNotFound is the single answer of the Keep metadata probe's
// secret lookup for every reason there is nothing to probe (absent, another
// workspace, not a current workspace-scoped row, unusable keep_ref).
var ErrKeepMetadataNotFound = errors.New("secret has no keep metadata")
