package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/metrics"
)

// defaultRefreshReuseGraceWindow is how long after an ordinary rotation a
// replay of the just-retired refresh token is given the benefit of the
// doubt. See WithRefreshReuseGraceWindow and handleTokenReuse.
const defaultRefreshReuseGraceWindow = 10 * time.Second

// rotationWriteTimeout bounds the refresh-rotation writes RefreshTokens runs
// detached from the request context, so a stuck DB still cannot hold them
// open forever.
const rotationWriteTimeout = 5 * time.Second

const (
	// bcryptCost is the bcrypt work factor for hashing user passwords.
	bcryptCost = 10

	// jwtIssuer is the issuer claim value for JWT tokens.
	jwtIssuer = "evc-mesh"

	// refreshTokenRandomBytes is the number of random bytes for the refresh token.
	refreshTokenRandomBytes = 32
)

// timeNow is a package-level variable so tests can override the clock.
var timeNow = time.Now

// bcryptCompare is a package-level variable wrapping bcrypt.CompareHashAndPassword
// so tests can substitute a counting/recording fake and assert on the FACT that a
// comparison happened, rather than on how long it took (a timing-based test would
// flake in CI — see the constant-time note on Login below). Production always uses
// the real bcrypt implementation; only tests override this var.
var bcryptCompare = bcrypt.CompareHashAndPassword

// dummyPasswordHash is a bcrypt hash of a fixed, non-secret placeholder password,
// computed once at package init at bcryptCost — the SAME cost Register uses for
// every real user's password (see bcrypt.GenerateFromPassword call in Register).
// Login compares against this hash whenever the looked-up account does not exist,
// so the "no such account" branch cost the same CPU as the "account exists, wrong
// password" branch (see Login's timing-channel doc comment). As of this fix there
// is exactly ONE hashing cost anywhere in this service — bcryptCost — so reusing
// that constant here cannot drift from production hashes. If a future migration
// ever introduces a second, different cost for some subset of users (e.g. a
// cheaper cost for legacy rows pending rehash), this constant must be revisited:
// it would then need to match whichever cost gives the WORST-CASE (highest)
// latency, or the timing channel reopens for the cheaper cohort.
var dummyPasswordHash = mustGenerateDummyHash()

// mustGenerateDummyHash computes dummyPasswordHash at package init. Panics on
// failure (bcrypt.GenerateFromPassword only errors on a cost outside its valid
// range or a >72-byte password, neither of which can happen here — bcryptCost is
// a repo constant and the literal below is 33 bytes) rather than silently leaving
// dummyPasswordHash nil, which would make every nonexistent-account Login panic
// instead at CompareHashAndPassword — better to fail loudly at startup.
func mustGenerateDummyHash() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("not-a-real-password-used-only-for-timing"), bcryptCost)
	if err != nil {
		panic(fmt.Sprintf("auth: failed to precompute dummy bcrypt hash: %v", err))
	}
	return hash
}

var (
	usernameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)
	nonSlugRe   = regexp.MustCompile(`[^a-z0-9-]`)
	multiDashRe = regexp.MustCompile(`-{2,}`)
)

// Errors returned by the auth service.
var (
	ErrPasswordTooShort       = apierror.BadRequest("password must be at least 8 characters")
	ErrPasswordTooLong        = apierror.BadRequest("password must be at most 72 bytes")
	ErrPasswordWeakComplexity = apierror.BadRequest("password must contain at least one uppercase letter, one lowercase letter, and one digit")
	ErrInvalidEmail           = apierror.BadRequest("invalid email address")
	ErrEmailAlreadyExists     = apierror.Conflict("a user with this email already exists")
	ErrInvalidCredentials     = apierror.Unauthorized("invalid email or password")
	ErrInvalidRefreshToken    = apierror.Unauthorized("invalid refresh token")
	ErrRefreshTokenExpired    = apierror.Unauthorized("refresh token has expired")
	ErrRefreshTokenRevoked    = apierror.Unauthorized("refresh token has been revoked")
	ErrTokenReused            = apierror.Unauthorized("refresh token reuse detected; all sessions revoked")
	ErrInvalidAccessToken     = apierror.Unauthorized("invalid or expired access token")
	ErrUserInactive           = apierror.Unauthorized("user account is inactive")
	ErrUsernameConflict       = apierror.Conflict("username is already taken")
	ErrInvalidUsername        = apierror.BadRequest("username must be 2-40 characters: lowercase letters, digits, hyphens; no leading/trailing hyphens")
	ErrRegistrationClosed     = apierror.Forbidden("registration is closed on this instance — ask an admin for an invite")
)

// Claims represents the JWT claims for an access token.
type Claims struct {
	jwt.RegisteredClaims
	Email string `json:"email"`
	Name  string `json:"name"`
}

// TokenPair holds an access token and a refresh token returned to the client.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"` // seconds until access token expiry
}

// Service provides authentication business logic: registration, login,
// token generation and validation, and refresh token rotation.
type Service struct {
	userRepo            repository.UserRepository
	refreshTokenRepo    repository.RefreshTokenRepository
	workspaceRepo       repository.WorkspaceRepository
	workspaceMemberRepo repository.WorkspaceMemberRepository
	// agentRepo is optional (nil in tests that don't exercise it) — set via
	// WithAgentRepo. It backs usernameCollidesWithAgentSlug, the only reason
	// this package needs to know about agents at all.
	agentRepo         repository.AgentRepository
	jwtSecret         []byte
	accessTokenTTL    time.Duration
	refreshTokenTTL   time.Duration
	allowRegistration bool
	defaultLocale     string
	// refreshReuseGraceWindow — see WithRefreshReuseGraceWindow.
	refreshReuseGraceWindow time.Duration
}

// Option configures optional Service behavior.
type Option func(*Service)

// WithDefaultLocale sets the initial locale for new registrations.
func WithDefaultLocale(locale string) Option {
	return func(s *Service) { s.defaultLocale = locale }
}

func (s *Service) DefaultLocale() string { return s.defaultLocale }

// WithAllowRegistration controls whether Register accepts new signups once the
// instance already has at least one user. Defaults to true. The very first
// user on a fresh install (zero rows in users) can always register regardless
// of this setting — otherwise a closed self-host instance could never be
// bootstrapped. See docs/self-hosting.md#closing-registration.
func WithAllowRegistration(allow bool) Option {
	return func(s *Service) { s.allowRegistration = allow }
}

// WithAgentRepo enables the username↔agent-slug collision guard on
// UpdateProfile/CheckUsername (task fee35355). Without it (nil, the default —
// most tests never call this), the guard is a no-op: usernameCollidesWithAgentSlug
// short-circuits on a nil agentRepo before touching anything.
func WithAgentRepo(agentRepo repository.AgentRepository) Option {
	return func(s *Service) { s.agentRepo = agentRepo }
}

// WithRefreshReuseGraceWindow sets how long, after an ordinary refresh-token
// rotation, a replay of the token that rotation just retired is treated as a
// benign retry instead of theft — see handleTokenReuse's doc comment for the
// exact rule and which of the two reuse branches it applies to. Defaults to
// 10s (an internal ticket's spec). Pass 0 to disable the grace window entirely: every
// replay of an already-revoked token is theft, matching behavior before this
// option existed — the fastest rollback lever if the window ever needs to
// come out without a deploy (MESH_AUTH_REFRESH_REUSE_GRACE_WINDOW=0).
func WithRefreshReuseGraceWindow(d time.Duration) Option {
	return func(s *Service) { s.refreshReuseGraceWindow = d }
}

// NewService creates a new auth Service with the given dependencies.
func NewService(
	userRepo repository.UserRepository,
	refreshTokenRepo repository.RefreshTokenRepository,
	workspaceRepo repository.WorkspaceRepository,
	workspaceMemberRepo repository.WorkspaceMemberRepository,
	jwtSecret string,
	opts ...Option,
) *Service {
	s := &Service{
		userRepo:                userRepo,
		refreshTokenRepo:        refreshTokenRepo,
		workspaceRepo:           workspaceRepo,
		workspaceMemberRepo:     workspaceMemberRepo,
		jwtSecret:               []byte(jwtSecret),
		accessTokenTTL:          15 * time.Minute,
		refreshTokenTTL:         7 * 24 * time.Hour,
		allowRegistration:       true,
		defaultLocale:           domain.DefaultLocale,
		refreshReuseGraceWindow: defaultRefreshReuseGraceWindow,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// RegistrationOpen reports whether a new user may self-register right now. It
// mirrors the exact policy Register enforces — the configured flag, with the
// zero-users bootstrap exception — so callers (e.g. the frontend's
// GET /auth/config) never drift out of sync with what Register actually does.
func (s *Service) RegistrationOpen(ctx context.Context) (bool, error) {
	if s.allowRegistration {
		return true, nil
	}
	count, err := s.userRepo.Count(ctx)
	if err != nil {
		return false, apierror.Wrap(err)
	}
	return count == 0, nil
}

// Register creates a new user account, a default workspace, and returns a token pair.
func (s *Service) Register(ctx context.Context, email, password, name string) (*domain.User, *TokenPair, error) {
	open, openErr := s.RegistrationOpen(ctx)
	if openErr != nil {
		return nil, nil, openErr
	}
	if !open {
		return nil, nil, ErrRegistrationClosed
	}

	// Canonicalize before validating, storing, or checking uniqueness so that
	// "  Carol@Example.COM " and "carol@example.com" are one and the same
	// account. See NormalizeEmail.
	email = NormalizeEmail(email)

	if err := validateEmail(email); err != nil {
		return nil, nil, err
	}
	if err := ValidatePassword(password); err != nil {
		return nil, nil, err
	}

	// Check email uniqueness.
	existing, err := s.userRepo.GetByEmail(ctx, email)
	if err != nil {
		return nil, nil, apierror.Wrap(err)
	}
	if existing != nil {
		return nil, nil, ErrEmailAlreadyExists
	}

	// Hash password.
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return nil, nil, apierror.InternalError("failed to hash password")
	}

	username, err := s.deriveUniqueUsername(ctx, email)
	if err != nil {
		return nil, nil, apierror.Wrap(err)
	}

	now := timeNow()
	user := &domain.User{
		ID:           uuid.New(),
		Email:        email,
		PasswordHash: string(hash),
		Name:         name,
		Locale:       s.defaultLocale,
		Username:     username,
		IsActive:     true,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	err = s.userRepo.Create(ctx, user)
	if err != nil {
		return nil, nil, err
	}

	ws := &domain.Workspace{
		ID:        uuid.New(),
		Name:      domain.PersonalWorkspaceName(name, email, s.defaultLocale),
		Slug:      fmt.Sprintf("ws-%s", user.ID.String()[:8]),
		OwnerID:   user.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	err = s.workspaceRepo.Create(ctx, ws)
	if err != nil {
		return nil, nil, err
	}

	// Create workspace member with owner role.
	member := &domain.WorkspaceMember{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		UserID:      user.ID,
		Role:        domain.RoleOwner,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	err = s.workspaceMemberRepo.Create(ctx, member)
	if err != nil {
		return nil, nil, err
	}

	// Generate tokens.
	tokens, err := s.generateTokenPair(context.Background(), user)
	if err != nil {
		return nil, nil, err
	}

	return user, tokens, nil
}

// Login authenticates a user by email and password and returns a token pair.
//
// The password check runs BEFORE the IsActive check, deliberately. The
// previous order (IsActive first) let anyone probe whether a deactivated
// account exists at a given email in a single request, with no guessing
// involved: a garbage password against a deactivated account returned
// ErrUserInactive, while the identical garbage password against a
// nonexistent (or active) account returned ErrInvalidCredentials — a
// distinguishable body for free, no rate limit or brute force needed. On
// our prod, where self-registration is closed, "an account exists here"
// is itself the sensitive fact.
//
// Checking the password first closes that: a WRONG password against a
// deactivated account now returns the same ErrInvalidCredentials as a
// nonexistent account, indistinguishable from it. Only the CORRECT
// password on a deactivated account still surfaces ErrUserInactive — which
// is correct and intentional: at that point the caller has already proven
// they own the credential, so telling them plainly that the account is
// deactivated is not a leak, it's the account owner learning what actually
// happened to their own account.
//
// This does mean bcrypt now runs unconditionally for a deactivated
// account's login attempts too (previously short-circuited before it) —
// negligible cost next to a normal login, and irrelevant next to the
// oracle it closes.
//
// Side effect callers must know about: a wrong password against a
// deactivated account now returns ErrInvalidCredentials instead of
// ErrUserInactive, so it now counts against mw.LoginLockout's per-account
// failure budget in internal/handler/auth_handler.go (which keys off
// errors.Is(err, ErrInvalidCredentials)) — it did not before. That is
// correct: someone submitting wrong passwords against a deactivated
// account is still a brute-force attempt and must consume the budget like
// any other wrong guess. See
// TestAuthHandler_Login_InactiveAccount_WrongPassword_CountsAgainstLockoutBudget.
//
// Second, ORTHOGONAL timing side-channel this function must also close
// (found on the review): before this fix, the
// user==nil branch returned ErrInvalidCredentials immediately, BEFORE
// bcrypt ever ran, while the found-user branch always ran bcrypt in full
// (cost=bcryptCost, ~45ms measured). That made a nonexistent account
// ~950ns and an existing one ~45ms — a ~4.5-order-of-magnitude gap an
// attacker can use to enumerate which emails have accounts purely from
// response LATENCY, independent of the response body/headers (which the
// Above already made identical). It is a different channel
// than the one that fix closed: that one distinguished "deactivated" from
// "active or none" in the response body; this one distinguishes "exists"
// from "doesn't", for every account state and every password, in time.
//
// Fixed the same way TLS/crypto libraries close this class generally: the
// missing branch now does equivalent work instead of skipping it. When no
// user is found, Login still runs one bcrypt comparison — against
// dummyPasswordHash, a fixed hash at the same cost as real user rows (see
// its doc comment) — and discards the result. The comparison's result MUST
// be assigned to something (not simply invoked and ignored via a bare
// statement) so a future refactor cannot accidentally turn this into a
// dead call that a compiler or linter strips; it is intentionally unused
// beyond that, since the branch's outcome (ErrInvalidCredentials) does not
// and must not depend on whether a password picked at random happens to
// match a placeholder hash nobody is ever issued.
//
// Cost of this fix, stated explicitly per the task's acceptance criteria:
// a login attempt against a NONEXISTENT account now costs the same CPU as
// one against a real account (one bcrypt comparison, cost=bcryptCost)
// instead of being ~4.5 orders of magnitude cheaper. Naively that widens
// the DoS surface of this endpoint — flooding it with garbage emails used
// to be nearly free to reject and now is not. But the endpoint's PRIMARY
// brute-force defense, mw.LoginLockout wired in
// internal/handler/auth_handler.go, was deliberately built to
// key its failure budget on the SUBMITTED identifier string (via
// AuthHandler.Login's `identifier := auth.NormalizeEmail(req.Email)`), not
// on the account row this function resolves — so it already throttles
// repeated attempts against ANY single identifier, existing or not,
// unaffected by this change (see
// TestAuthHandler_Login_LockoutRecordFailureError_FallsThroughTo401 and
// this package's TestLogin_NonExistentEmail — the nonexistent branch has
// always returned ErrInvalidCredentials, so it has always tripped that
// same errors.Is(err, auth.ErrInvalidCredentials) lockout branch). What the
// per-identifier lockout does NOT cover — before or after this change — is
// an attacker spreading load across many DISTINCT nonexistent identifiers
// to burn CPU rather than to guess one account's password; that is a
// volumetric concern, not a credential-guessing one, and this endpoint's
// answer to it is the secondary per-IP limiter (loginGroup in
// cmd/api/main.go, active only when MESH_TRUSTED_PROXIES is configured).
// That gap is not new — an attacker could already burn a full bcrypt
// comparison per request against any REAL email before this fix — this
// change only removes the free ride nonexistent emails previously got.
func (s *Service) Login(ctx context.Context, email, password string) (*domain.User, *TokenPair, error) {
	user, err := s.userRepo.GetByEmail(ctx, NormalizeEmail(email))
	if err != nil {
		return nil, nil, apierror.Wrap(err)
	}
	if user == nil {
		// Burn the same bcrypt cost the found-user branch below pays, against a
		// fixed dummy hash, so this branch is not distinguishable by response
		// time. The comparison always fails (no real password will match a
		// placeholder hash derived from a different, fixed password) — the
		// error is intentionally not the branch's return value.
		_ = bcryptCompare(dummyPasswordHash, []byte(password))
		return nil, nil, ErrInvalidCredentials
	}

	err = bcryptCompare([]byte(user.PasswordHash), []byte(password))
	if err != nil {
		return nil, nil, ErrInvalidCredentials
	}

	if !user.IsActive {
		return nil, nil, ErrUserInactive
	}

	tokens, err := s.generateTokenPair(context.Background(), user)
	if err != nil {
		return nil, nil, err
	}

	return user, tokens, nil
}

// RefreshTokens validates a refresh token and returns a new token pair.
// Implements refresh token rotation: the old token is revoked and a new one is issued.
// If a revoked token is reused, all tokens for the user are revoked (theft detection) —
// unless handleTokenReuse decides the replay is a benign post-rotation retry inside the
// grace window (see its doc comment and WithRefreshReuseGraceWindow).
func (s *Service) RefreshTokens(ctx context.Context, refreshToken string) (*TokenPair, error) {
	tokenHash := hashRefreshToken(refreshToken)

	stored, err := s.refreshTokenRepo.GetByHash(ctx, tokenHash)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if stored == nil {
		return nil, ErrInvalidRefreshToken
	}

	// Token theft detection, sequential case: this token was ALREADY revoked
	// before this request even started reading it — nothing is racing this
	// call. handleTokenReuse decides whether it is a benign post-rotation
	// retry (grace window) or theft.
	if stored.RevokedAt != nil {
		return s.handleTokenReuse(ctx, stored, "already_revoked")
	}

	if stored.ExpiresAt.Before(timeNow()) {
		return nil, ErrRefreshTokenExpired
	}

	// Revoke the old refresh token. The conditional revoke — not the RevokedAt read
	// above — is what actually decides the winner: the read is only an early-out, and
	// between it and this line another request can consume the same one-shot token.
	// Exactly one request wins; a loser read the token as live and arrived while the
	// winner was rotating it — a page reload whose new page sends the cookie while the
	// old page's refresh is still in flight. By the time the loser's UPDATE matches
	// nothing, the winner's write (revoked_at and replaced_by_hash together) is
	// committed, so the loser re-reads the row and gets exactly the verdict a
	// sequential replay a moment later would: grace inside the window, theft outside
	// it or with the window switched off. Holding it to a stricter rule would buy
	// nothing — a thief who loses the race only has to replay sequentially.
	//
	// The successor's hash is generated before the revoke and recorded by the same
	// UPDATE, so the token is never visible as revoked-but-unlinked: a page reload
	// that replays the old cookie while this request is still minting the new pair
	// already finds the successor and gets the grace window instead of a sweep of
	// every session the user has.
	//
	// From the revoke on, the rotation's writes run detached from the request: a
	// client that disconnects mid-request (page reload, closed tab, dropped mobile
	// network) must not leave the successor row uninserted behind a token it
	// cannot reuse.
	plainRefreshToken, newHash, err := generateRefreshToken()
	if err != nil {
		return nil, apierror.InternalError("failed to generate refresh token")
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rotationWriteTimeout)
	defer cancel()
	revoked, err := s.refreshTokenRepo.RevokeByHash(wctx, tokenHash, newHash)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if !revoked {
		current, rereadErr := s.refreshTokenRepo.GetByHash(wctx, tokenHash)
		if rereadErr == nil && current != nil && current.RevokedAt != nil {
			return s.handleTokenReuse(wctx, current, "lost_conditional_revoke")
		}
		_ = s.refreshTokenRepo.RevokeByUserID(wctx, stored.UserID)
		slog.Warn("refresh token reuse detected", "user_id", stored.UserID, "reason", "lost_conditional_revoke", "grace", false)
		metrics.RecordRefreshTokenReuse("lost_conditional_revoke", false)
		return nil, ErrTokenReused
	}

	// Look up the user to generate new tokens.
	user, err := s.userRepo.GetByID(wctx, stored.UserID)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if user == nil || !user.IsActive {
		return nil, ErrUserInactive
	}

	return s.issueTokenPair(wctx, user, plainRefreshToken, newHash)
}

// handleTokenReuse decides what happens when a refresh token is presented
// that is already revoked: either RefreshTokens read it that way (a sequential
// replay), or the request lost the conditional revoke to a concurrent rotation
// and re-read the winner's row (see that call site's comment).
//
// stored.ReplacedByHash tells us WHY the token was revoked:
//
//   - set: an earlier request won the rotation (RevokeByHash records the
//     successor in the same UPDATE, so this holds even while that request is
//     still minting the new pair). A replay within the grace window is most
//     likely the client that made THAT request never seeing its response — a dropped mobile connection,
//     a closed tab, a proxy timeout — retrying with the only token it has.
//     Mint a fresh pair; do not touch the account's other sessions. A replay
//     past the window gets no benefit of the doubt and falls through to the
//     same full revoke as the case below.
//   - nil: the token died some other way — an explicit logout or an earlier
//     theft detection on this account. Nothing vouches for the replay: always
//     theft.
//
// reason labels the metric/log for observability.
func (s *Service) handleTokenReuse(ctx context.Context, stored *repository.RefreshToken, reason string) (*TokenPair, error) {
	age := timeNow().Sub(*stored.RevokedAt)
	graceEligible := stored.ReplacedByHash != nil && age >= 0 && age <= s.refreshReuseGraceWindow

	slog.Warn("refresh token reuse detected", "user_id", stored.UserID, "reason", reason, "age_s", age.Seconds(), "grace", graceEligible)
	metrics.RecordRefreshTokenReuse(reason, graceEligible)

	if !graceEligible {
		_ = s.refreshTokenRepo.RevokeByUserID(ctx, stored.UserID)
		return nil, ErrTokenReused
	}

	user, err := s.userRepo.GetByID(ctx, stored.UserID)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if user == nil || !user.IsActive {
		return nil, ErrUserInactive
	}
	pair, err := s.generateTokenPair(context.Background(), user)
	return pair, err
}

// ValidateAccessToken parses and validates a JWT access token string.
// Returns the claims if the token is valid.
func (s *Service) ValidateAccessToken(tokenString string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenString, &Claims{},
		func(t *jwt.Token) (interface{}, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			return s.jwtSecret, nil
		},
		jwt.WithIssuer(jwtIssuer),
		jwt.WithValidMethods([]string{"HS256"}),
	)
	if err != nil {
		return nil, ErrInvalidAccessToken
	}

	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, ErrInvalidAccessToken
	}

	return claims, nil
}

// generateTokenPair creates a new JWT access token and an opaque refresh
// token. ctx governs the refresh-token insert.
func (s *Service) generateTokenPair(ctx context.Context, user *domain.User) (*TokenPair, error) {
	plainRefreshToken, tokenHash, err := generateRefreshToken()
	if err != nil {
		return nil, apierror.InternalError("failed to generate refresh token")
	}
	return s.issueTokenPair(ctx, user, plainRefreshToken, tokenHash)
}

// issueTokenPair signs an access token and stores an already-generated refresh
// token. RefreshTokens' rotation path calls it directly because it needs the
// new refresh token's hash before the pair exists (see RevokeByHash there).
func (s *Service) issueTokenPair(ctx context.Context, user *domain.User, plainRefreshToken, tokenHash string) (*TokenPair, error) {
	now := timeNow()

	// Generate JWT access token.
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   user.ID.String(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.accessTokenTTL)),
			Issuer:    jwtIssuer,
			ID:        uuid.New().String(),
		},
		Email: user.Email,
		Name:  user.Name,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	accessToken, err := token.SignedString(s.jwtSecret)
	if err != nil {
		return nil, apierror.InternalError("failed to sign access token")
	}

	// Store refresh token hash in the database.
	if err := s.refreshTokenRepo.Create(
		ctx,
		user.ID,
		tokenHash,
		now.Add(s.refreshTokenTTL),
	); err != nil {
		return nil, apierror.Wrap(err)
	}

	return &TokenPair{
		AccessToken:  accessToken,
		RefreshToken: plainRefreshToken,
		ExpiresIn:    int(s.accessTokenTTL.Seconds()),
	}, nil
}

// generateRefreshToken creates a random refresh token and its SHA-256 hash.
// Format: rt_{64_hex_chars}
func generateRefreshToken() (plainToken, tokenHash string, err error) {
	b := make([]byte, refreshTokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}

	plainToken = "rt_" + hex.EncodeToString(b)
	hash := sha256.Sum256([]byte(plainToken))
	tokenHash = hex.EncodeToString(hash[:])

	return plainToken, tokenHash, nil
}

// hashRefreshToken computes the SHA-256 hash of a plain refresh token.
func hashRefreshToken(plainToken string) string {
	hash := sha256.Sum256([]byte(plainToken))
	return hex.EncodeToString(hash[:])
}

// ValidatePassword checks that a password meets complexity requirements.
func ValidatePassword(password string) error {
	if len(password) < 8 {
		return ErrPasswordTooShort
	}
	// bcrypt refuses anything longer than 72 bytes, so a longer password
	// would pass here and then fail to hash with a 500.
	if len(password) > 72 {
		return ErrPasswordTooLong
	}

	var hasUpper, hasLower, hasDigit bool
	for _, r := range password {
		switch {
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		}
	}

	if !hasUpper || !hasLower || !hasDigit {
		return ErrPasswordWeakComplexity
	}
	return nil
}

// Logout revokes all refresh tokens for the given user.
// The access token will expire naturally (15 min TTL).
func (s *Service) Logout(ctx context.Context, userID uuid.UUID) error {
	return s.refreshTokenRepo.RevokeByUserID(ctx, userID)
}

// RefreshTokenTTL returns the configured lifetime of a refresh token. Callers
// that mirror the token's lifetime onto a client-side artifact (the refresh
// cookie's Max-Age) read it from here rather than hardcoding a second copy
// that would silently drift if this service's TTL ever changed.
func (s *Service) RefreshTokenTTL() time.Duration {
	return s.refreshTokenTTL
}

// usernameCollidesWithAgentSlug reports whether username matches an existing
// agent's slug in any workspace userID is a member of, as an apierror.Conflict
// naming the agent and workspace — or nil if it's free.
//
// agents.slug is unique per-workspace (uq_agents_workspace_slug); users.username
// is unique globally (ix_users_username). Nothing before task fee35355 kept the
// two namespaces disjoint, so a workspace could end up with an agent and a human
// both answering to the same @-mention — task f4f47938 stopped that from being
// a SILENT loss (both branches now resolve and both get their own delivery row),
// but did nothing to stop the collision from being created in the first place.
//
// Scoped to the user's OWN workspaces, not global: a slug taken by an agent in a
// workspace this user has never joined can never actually collide with them —
// their @-mentions are only ever resolved inside workspaces they belong to.
func (s *Service) usernameCollidesWithAgentSlug(ctx context.Context, userID uuid.UUID, username string) error {
	if s.agentRepo == nil || s.workspaceRepo == nil {
		return nil
	}
	workspaces, err := s.workspaceRepo.ListForUser(ctx, userID)
	if err != nil {
		return apierror.Wrap(err)
	}
	for _, ws := range workspaces {
		agent, err := s.agentRepo.GetBySlug(ctx, ws.ID, username)
		if err != nil {
			return apierror.Wrap(err)
		}
		if agent != nil {
			return apierror.Conflict(fmt.Sprintf(
				"this handle is already used by agent %q in workspace %q — choose a different username",
				agent.Slug, ws.Name))
		}
	}
	return nil
}

// UpdateProfile updates the display_name, username (optional), and avatar_url for the given user.
// name is trimmed and must be non-empty, max 100 runes. username is validated and checked for global uniqueness.
func (s *Service) UpdateProfile(ctx context.Context, userID uuid.UUID, name, username, avatarURL string) (*domain.User, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apierror.ValidationError(map[string]string{"name": "name is required"})
	}
	if len([]rune(name)) > 100 {
		return nil, apierror.ValidationError(map[string]string{"name": "name must be at most 100 characters"})
	}

	if username != "" {
		if !usernameRe.MatchString(username) {
			return nil, ErrInvalidUsername
		}
		existing, err := s.userRepo.GetByUsernameGlobal(ctx, username)
		if err != nil {
			return nil, apierror.Wrap(err)
		}
		if existing != nil && existing.ID != userID {
			return nil, ErrUsernameConflict
		}
		if conflictErr := s.usernameCollidesWithAgentSlug(ctx, userID, username); conflictErr != nil {
			return nil, conflictErr
		}
	}

	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if user == nil {
		return nil, apierror.NotFound("User")
	}

	user.Name = name
	// The subject of the change is also its author, so from here on the name
	// belongs to this account: SetMemberDisplayName refuses to overwrite it, and
	// a workspace admin can no longer decide how this person appears to the other
	// workspaces they are in.
	user.DisplayNameSelfSet = true
	if username != "" {
		user.Username = username
	}
	if avatarURL != "" {
		user.AvatarURL = avatarURL
	}

	if err := s.userRepo.Update(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

// SetLocale stores the user's interface language. An unsupported code is a
// validation error (HTTP 400); a valid one also marks the choice as explicit,
// so the client stops suggesting a language from the browser settings.
func (s *Service) SetLocale(ctx context.Context, userID uuid.UUID, locale string) (*domain.User, error) {
	if !domain.IsSupportedLocale(locale) {
		return nil, apierror.ValidationError(map[string]string{"locale": "unsupported locale"})
	}
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if user == nil {
		return nil, apierror.NotFound("User")
	}
	user.Locale = locale
	user.LocaleSetExplicitly = true
	if err := s.userRepo.Update(ctx, user); err != nil {
		return nil, err
	}
	return user, nil
}

// CheckUsername reports whether a username is available for the given user.
// Returns false (not available) for invalid format; no error is returned in that case.
func (s *Service) CheckUsername(ctx context.Context, userID uuid.UUID, username string) (bool, error) {
	if !usernameRe.MatchString(username) {
		return false, nil
	}
	existing, err := s.userRepo.GetByUsernameGlobal(ctx, username)
	if err != nil {
		return false, apierror.Wrap(err)
	}
	if existing != nil && existing.ID != userID {
		return false, nil
	}
	if conflictErr := s.usernameCollidesWithAgentSlug(ctx, userID, username); conflictErr != nil {
		return false, nil
	}
	return true, nil
}

// GetUserByID retrieves a user by ID. Used by the /auth/me endpoint.
func (s *Service) GetUserByID(ctx context.Context, id uuid.UUID) (*domain.User, error) {
	user, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	if user == nil {
		return nil, apierror.NotFound("User")
	}
	return user, nil
}

// IssueTokensForUser mints an access and refresh token pair for an already
// authenticated active user (for example after OIDC SSO login or passwordless
// invite acceptance). Returns ErrUserInactive if the user is missing or inactive.
func (s *Service) IssueTokensForUser(ctx context.Context, user *domain.User) (*TokenPair, error) {
	if user == nil || !user.IsActive {
		return nil, ErrUserInactive
	}
	return s.generateTokenPair(ctx, user)
}

// GenerateUnusablePasswordHash returns a bcrypt hash of random high-entropy
// bytes so password_hash satisfies NOT NULL while preventing password login on
// SSO-provisioned accounts.
func GenerateUnusablePasswordHash() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// 32 random bytes encoded as 64 hex chars fits within bcrypt's 72-byte limit.
	hash, err := bcrypt.GenerateFromPassword([]byte(hex.EncodeToString(b)), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// FormatUsernameCandidate returns the attempt-th username candidate derived
// from an email address (attempt 0 is the bare slug; attempts >= 1 append the
// numeric suffix). Shared by Register, Invite, and OIDC JIT provisioning so all
// paths enforce the same chk_users_username rule.
func FormatUsernameCandidate(email string, attempt int) string {
	prefix := strings.ToLower(strings.SplitN(NormalizeEmail(email), "@", 2)[0])
	base := strings.Trim(multiDashRe.ReplaceAllString(nonSlugRe.ReplaceAllString(prefix, "-"), "-"), "-")
	if len(base) < 2 {
		base += "0"
	}
	if len(base) < 2 {
		base = "u0"
	}
	if len(base) > 38 {
		base = base[:38]
	}
	if attempt <= 0 {
		return base
	}
	suffix := fmt.Sprintf("%d", attempt)
	trimmed := base
	if len(trimmed)+len(suffix) > 40 {
		trimmed = trimmed[:40-len(suffix)]
	}
	return trimmed + suffix
}

// deriveUniqueUsername generates a unique username from an email address.
// Mirrors the backfill logic in migration 20260520046_add_users_username:
// strip domain, lowercase, replace non-slug chars with "-", deduplicate dashes,
// trim edges, clamp to 38 chars, append numeric suffix to resolve conflicts.
func (s *Service) deriveUniqueUsername(ctx context.Context, email string) (string, error) {
	for i := 0; ; i++ {
		candidate := FormatUsernameCandidate(email, i)
		exists, err := s.userRepo.UsernameExists(ctx, candidate)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
}

// DeriveUsername returns a unique username derived from an email address using
// exactly the same rules as self-registration (see deriveUniqueUsername). Other
// packages that create users outside Register — invite acceptance, for example —
// must call this rather than reimplementing the derivation, otherwise the two
// implementations drift and one of them starts emitting usernames that violate
// chk_users_username.
func (s *Service) DeriveUsername(ctx context.Context, email string) (string, error) {
	return s.deriveUniqueUsername(ctx, NormalizeEmail(email))
}

// ValidUsername reports whether username has the shape users.username accepts
// (chk_users_username): 2-40 characters, lowercase letters, digits and inner
// hyphens. It checks format only, not availability.
func ValidUsername(username string) bool {
	return usernameRe.MatchString(username)
}

// ValidEmail reports whether email parses as a single address.
func ValidEmail(email string) bool {
	return validateEmail(email) == nil
}

// NormalizeEmail canonicalizes an email address for storage and comparison:
// surrounding whitespace is trimmed and the address is lowercased. Every entry
// point that accepts an email from user input must funnel it through here so
// that "Carol@Example.COM", " carol@example.com " and "carol@example.com" all
// resolve to a single account. The database backs this with a unique index on
// lower(email) (migration 20260728083).
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// validateEmail checks that an email address is syntactically valid.
func validateEmail(email string) error {
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return ErrInvalidEmail
	}
	return nil
}
