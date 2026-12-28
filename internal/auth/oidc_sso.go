package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
)

const (
	oidcDiscoveryCacheTTL  = time.Hour
	oidcJWKSCacheTTL       = time.Hour
	oidcJWKSMinRefreshWait = 10 * time.Second
	oidcHTTPTimeout        = 10 * time.Second
	oidcMaxResponseBytes   = 1 << 20 // 1 MiB cap for discovery/JWKS/token bodies
	oidcTxTTL              = 10 * time.Minute
	oidcTxKeyDomain        = "evc-mesh:oidc-sso-tx:v1"
	oidcMaxSubjectLen      = 255
	oidcMaxInviteLen       = 256
	oidcMaxNextLen         = 2048
)

// Errors returned by the inbound OIDC SSO service.
var (
	ErrOIDCInvalidNext     = errors.New("invalid redirect path")
	ErrOIDCInvalidInvite   = errors.New("invalid invite token")
	ErrOIDCInvalidState    = errors.New("invalid or expired oidc state")
	ErrOIDCExchangeFailed  = errors.New("oidc authorization code exchange failed")
	ErrOIDCInvalidToken    = errors.New("invalid oidc id token")
	ErrOIDCMissingEmail    = errors.New("oidc id token missing email claim")
	ErrOIDCEmailConflict   = errors.New("oidc email conflicts with existing account")
	ErrOIDCOwnerNotAllowed = errors.New("oidc id token owner not allowed")
)

// OIDCSSOConfig holds the runtime parameters for generic inbound OIDC SSO.
type OIDCSSOConfig struct {
	DefaultLocale string
	Issuer        string
	ClientID      string
	ClientSecret  string
	RedirectURL   string
	Scopes        []string
	DisplayName   string
	JWTSecret     string
	AllowedOwner  string
}

// OIDCTxPayload is stored in the short-lived HMAC-signed transaction cookie.
type OIDCTxPayload struct {
	State        string `json:"state"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"code_verifier"`
	InviteToken  string `json:"invite_token,omitempty"`
	Next         string `json:"next"`
	ExpiresAt    int64  `json:"expires_at"`
}

// OIDCDiscoveryDoc holds the subset of OpenID Provider metadata we consume.
type OIDCDiscoveryDoc struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type jwkDocument struct {
	Keys []jwkKey `json:"keys"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type cachedJWK struct {
	kid string
	alg string
	key any // *rsa.PublicKey or *ecdsa.PublicKey
}

type oidcIDTokenClaims struct {
	jwt.RegisteredClaims
	Nonce             string `json:"nonce"`
	Email             string `json:"email"`
	EmailVerified     any    `json:"email_verified"`
	Name              string `json:"name"`
	DisplayName       string `json:"displayName"`
	GivenName         string `json:"given_name"`
	FamilyName        string `json:"family_name"`
	FirstName         string `json:"firstName"`
	LastName          string `json:"lastName"`
	PreferredUsername string `json:"preferred_username"`
	AZP               string `json:"azp"`
	Owner             string `json:"owner"`
	ownerNonStr       bool
}

func (c *oidcIDTokenClaims) UnmarshalJSON(data []byte) error {
	// Decode ordinary claims once, keeping the owner claim's type check separate.
	type claimsAlias oidcIDTokenClaims
	var raw struct {
		claimsAlias
		Owner json.RawMessage `json:"owner"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = oidcIDTokenClaims(raw.claimsAlias)
	if len(raw.Owner) > 0 && string(raw.Owner) != "null" {
		var s string
		if err := json.Unmarshal(raw.Owner, &s); err == nil {
			c.Owner = s
		} else {
			c.ownerNonStr = true
		}
	}
	return nil
}

func resolveOIDCDisplayName(claims *oidcIDTokenClaims, email string) string {
	if display := strings.TrimSpace(claims.DisplayName); display != "" {
		return display
	}
	name := strings.TrimSpace(claims.Name)
	if name != "" && !strings.EqualFold(name, email) {
		return name
	}
	for _, parts := range [][2]string{{claims.GivenName, claims.FamilyName}, {claims.FirstName, claims.LastName}} {
		full := strings.TrimSpace(strings.TrimSpace(parts[0]) + " " + strings.TrimSpace(parts[1]))
		if full != "" {
			return full
		}
	}
	if preferred := strings.TrimSpace(claims.PreferredUsername); preferred != "" && !strings.EqualFold(preferred, email) {
		return preferred
	}
	if name != "" {
		return name
	}
	return email
}

// OIDCSSOOption customizes OIDCSSOService behavior (mainly for tests).
type OIDCSSOOption func(*OIDCSSOService)

// WithOIDCHTTPClient overrides the HTTP client used for discovery, JWKS, and
// token exchange.
func WithOIDCHTTPClient(client *http.Client) OIDCSSOOption {
	return func(s *OIDCSSOService) {
		if client != nil {
			s.httpClient = client
		}
	}
}

// WithOIDCJWKSMinRefresh overrides the cooldown between kid-miss JWKS refreshes.
func WithOIDCJWKSMinRefresh(d time.Duration) OIDCSSOOption {
	return func(s *OIDCSSOService) {
		s.jwksMinRefresh = d
	}
}

// WithOIDCClock overrides the clock used for cache TTLs and cookie expiry.
func WithOIDCClock(fn func() time.Time) OIDCSSOOption {
	return func(s *OIDCSSOService) {
		if fn != nil {
			s.now = fn
		}
	}
}

// OIDCSSOService implements generic OpenID Connect authorization-code + PKCE
// (S256) login with strict discovery/JWKS/ID-token verification and JIT user
// provisioning.
type OIDCSSOService struct {
	defaultLocale  string
	issuer         string
	clientID       string
	clientSecret   string
	redirectURL    string
	scopes         []string
	displayName    string
	allowedOwner   string
	txKey          []byte
	httpClient     *http.Client
	authService    *Service
	provisioner    repository.OIDCProvisioner
	now            func() time.Time
	jwksMinRefresh time.Duration

	discMu          sync.Mutex
	discovery       *OIDCDiscoveryDoc
	discoveryExpiry time.Time

	jwksMu          sync.Mutex
	jwks            []cachedJWK
	jwksExpiry      time.Time
	jwksLastRefresh time.Time
}

// NewOIDCSSOService creates a new inbound OIDC SSO service.
func NewOIDCSSOService(cfg OIDCSSOConfig, authService *Service, provisioner repository.OIDCProvisioner, opts ...OIDCSSOOption) *OIDCSSOService {
	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	displayName := strings.TrimSpace(cfg.DisplayName)
	if displayName == "" {
		displayName = "SSO"
	}
	mac := hmac.New(sha256.New, []byte(cfg.JWTSecret))
	_, _ = mac.Write([]byte(oidcTxKeyDomain))

	s := &OIDCSSOService{
		defaultLocale: cfg.DefaultLocale,
		issuer:        cfg.Issuer,
		clientID:      strings.TrimSpace(cfg.ClientID),
		clientSecret:  strings.TrimSpace(cfg.ClientSecret),
		redirectURL:   strings.TrimSpace(cfg.RedirectURL),
		scopes:        scopes,
		displayName:   displayName,
		allowedOwner:  strings.TrimSpace(cfg.AllowedOwner),
		txKey:         mac.Sum(nil),
		httpClient: &http.Client{
			Timeout: oidcHTTPTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		authService:    authService,
		provisioner:    provisioner,
		now:            time.Now,
		jwksMinRefresh: oidcJWKSMinRefreshWait,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// DisplayName returns the configured user-facing SSO provider label.
func (s *OIDCSSOService) DisplayName() string {
	return s.displayName
}

// BuildAuthorizationURL fetches discovery metadata, generates PKCE/state/nonce,
// signs the transaction cookie payload, and returns the IdP authorization URL.
func (s *OIDCSSOService) BuildAuthorizationURL(ctx context.Context, inviteToken, nextPath string) (authURL, cookieValue string, err error) {
	safeNext, ok := SanitizeNextPath(nextPath)
	if !ok {
		return "", "", ErrOIDCInvalidNext
	}
	trimmedInvite := strings.TrimSpace(inviteToken)
	if trimmedInvite != "" && !ValidInviteToken(trimmedInvite) {
		return "", "", ErrOIDCInvalidInvite
	}

	doc, err := s.getDiscovery(ctx)
	if err != nil {
		return "", "", err
	}

	state, err := randomBase64URL(32)
	if err != nil {
		return "", "", err
	}
	nonce, err := randomBase64URL(32)
	if err != nil {
		return "", "", err
	}
	codeVerifier, err := randomBase64URL(32)
	if err != nil {
		return "", "", err
	}
	challengeSum := sha256.Sum256([]byte(codeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])

	tx := OIDCTxPayload{
		State:        state,
		Nonce:        nonce,
		CodeVerifier: codeVerifier,
		InviteToken:  trimmedInvite,
		Next:         safeNext,
		ExpiresAt:    s.now().Add(oidcTxTTL).Unix(),
	}
	cookieValue, err = s.signTx(tx)
	if err != nil {
		return "", "", err
	}

	u, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", "", fmt.Errorf("invalid authorization endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", s.clientID)
	q.Set("redirect_uri", s.redirectURL)
	q.Set("scope", strings.Join(s.scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()

	return u.String(), cookieValue, nil
}

// CompleteLogin validates the callback state against the signed transaction
// cookie, exchanges the authorization code with PKCE, verifies the ID token,
// resolves/provisions the Mesh user (and at most one personal workspace when no
// invite token is present), and mints a Mesh TokenPair.
func (s *OIDCSSOService) CompleteLogin(ctx context.Context, code, returnedState, cookieValue string) (*domain.User, *TokenPair, *OIDCTxPayload, error) {
	tx, err := s.verifyTx(cookieValue)
	if err != nil {
		return nil, nil, nil, ErrOIDCInvalidState
	}
	if returnedState == "" || subtle.ConstantTimeCompare([]byte(returnedState), []byte(tx.State)) != 1 {
		return nil, nil, tx, ErrOIDCInvalidState
	}
	if strings.TrimSpace(code) == "" {
		return nil, nil, tx, ErrOIDCExchangeFailed
	}

	doc, err := s.getDiscovery(ctx)
	if err != nil {
		return nil, nil, tx, fmt.Errorf("%w: %v", ErrOIDCExchangeFailed, err)
	}

	idTokenRaw, err := s.exchangeCode(ctx, doc.TokenEndpoint, code, tx.CodeVerifier)
	if err != nil {
		return nil, nil, tx, fmt.Errorf("%w: %v", ErrOIDCExchangeFailed, err)
	}

	claims, err := s.verifyIDToken(ctx, doc, idTokenRaw, tx.Nonce)
	if err != nil {
		return nil, nil, tx, err
	}

	email := NormalizeEmail(claims.Email)
	if email == "" || validateEmail(email) != nil {
		return nil, nil, tx, ErrOIDCMissingEmail
	}
	emailVerified, _ := claims.EmailVerified.(bool)

	if s.provisioner == nil {
		return nil, nil, tx, fmt.Errorf("oidc provisioner not configured")
	}
	res, err := s.provisioner.ProvisionOIDCUser(ctx, repository.OIDCProvisionInput{
		Issuer:                  s.issuer,
		Subject:                 claims.Subject,
		Email:                   email,
		EmailVerified:           emailVerified,
		Name:                    resolveOIDCDisplayName(claims, email),
		DefaultLocale:           s.defaultLocale,
		CreatePersonalWorkspace: tx.InviteToken == "",
		Now:                     s.now(),
		GeneratePasswordHash:    GenerateUnusablePasswordHash,
		UsernameCandidate: func(attempt int) string {
			return FormatUsernameCandidate(email, attempt)
		},
	})
	if err != nil {
		if errors.Is(err, repository.ErrOIDCEmailConflict) {
			return nil, nil, tx, ErrOIDCEmailConflict
		}
		if errors.Is(err, repository.ErrOIDCUserInactive) {
			return nil, nil, tx, ErrUserInactive
		}
		return nil, nil, tx, err
	}
	if res == nil || res.User == nil {
		return nil, nil, tx, fmt.Errorf("oidc provisioner returned empty user")
	}

	tokens, err := s.authService.IssueTokensForUser(ctx, res.User)
	if err != nil {
		return nil, nil, tx, err
	}
	return res.User, tokens, tx, nil
}

// SanitizeNextPath accepts "" (mapped to "/") or a relative path starting with
// a single '/'. It rejects absolute URLs, protocol-relative URLs ("//..."),
// backslashes, and control characters to prevent open redirects.
func SanitizeNextPath(raw string) (string, bool) {
	if raw == "" {
		return "/", true
	}
	if len(raw) > oidcMaxNextLen {
		return "/", false
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "/", false
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch < 0x20 || ch == 0x7f || ch == '\\' {
			return "/", false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return "/", false
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.Contains(u.Path, "\\") {
		return "/", false
	}
	return raw, true
}

// ValidInviteToken checks that an invite token passed through OIDC state
// contains only safe URL path characters.
func ValidInviteToken(token string) bool {
	if token == "" || len(token) > oidcMaxInviteLen {
		return false
	}
	for i := 0; i < len(token); i++ {
		ch := token[i]
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if !isAlpha && !isDigit && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func (s *OIDCSSOService) signTx(tx OIDCTxPayload) (string, error) {
	payloadBytes, err := json.Marshal(tx)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, s.txKey)
	_, _ = mac.Write([]byte(encoded))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + sig, nil
}

func (s *OIDCSSOService) verifyTx(cookieValue string) (*OIDCTxPayload, error) {
	encoded, sigB64, ok := strings.Cut(cookieValue, ".")
	if !ok || encoded == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return nil, ErrOIDCInvalidState
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, ErrOIDCInvalidState
	}
	mac := hmac.New(sha256.New, s.txKey)
	_, _ = mac.Write([]byte(encoded))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, ErrOIDCInvalidState
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, ErrOIDCInvalidState
	}
	var tx OIDCTxPayload
	if err := json.Unmarshal(payloadBytes, &tx); err != nil {
		return nil, ErrOIDCInvalidState
	}
	if tx.State == "" || tx.Nonce == "" || tx.CodeVerifier == "" {
		return nil, ErrOIDCInvalidState
	}
	if s.now().Unix() > tx.ExpiresAt {
		return nil, ErrOIDCInvalidState
	}
	return &tx, nil
}

func (s *OIDCSSOService) getDiscovery(ctx context.Context) (*OIDCDiscoveryDoc, error) {
	s.discMu.Lock()
	defer s.discMu.Unlock()
	if s.discovery != nil && s.now().Before(s.discoveryExpiry) {
		doc := *s.discovery
		return &doc, nil
	}

	allowLoopback := s.allowLoopbackHTTP()
	if err := validateOIDCURL(s.issuer, allowLoopback); err != nil {
		return nil, fmt.Errorf("invalid oidc issuer: %w", err)
	}
	// Only the discovery URL drops the trailing slash. It is part of the issuer identity.
	discoveryURL := strings.TrimSuffix(s.issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch oidc discovery: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch oidc discovery: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read oidc discovery: %w", err)
	}

	var doc OIDCDiscoveryDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parse oidc discovery: %w", err)
	}
	if doc.Issuer != s.issuer {
		return nil, fmt.Errorf("oidc discovery issuer mismatch")
	}
	for name, endpoint := range map[string]string{
		"authorization_endpoint": doc.AuthorizationEndpoint,
		"token_endpoint":         doc.TokenEndpoint,
		"jwks_uri":               doc.JWKSURI,
	} {
		if err := validateOIDCURL(endpoint, allowLoopback); err != nil {
			return nil, fmt.Errorf("invalid oidc %s: %w", name, err)
		}
	}

	s.discovery = &doc
	s.discoveryExpiry = s.now().Add(oidcDiscoveryCacheTTL)

	copyDoc := doc
	return &copyDoc, nil
}

func (s *OIDCSSOService) exchangeCode(ctx context.Context, tokenEndpoint, code, codeVerifier string) (string, error) {
	if err := validateOIDCURL(tokenEndpoint, s.allowLoopbackHTTP()); err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", s.redirectURL)
	form.Set("client_id", s.clientID)
	form.Set("code_verifier", codeVerifier)
	if s.clientSecret != "" {
		form.Set("client_secret", s.clientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxResponseBytes))
	if err != nil {
		return "", err
	}
	var tokenResp struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", err
	}
	if strings.TrimSpace(tokenResp.IDToken) == "" {
		return "", fmt.Errorf("missing id_token in token response")
	}
	return tokenResp.IDToken, nil
}

func (s *OIDCSSOService) verifyIDToken(ctx context.Context, doc *OIDCDiscoveryDoc, rawToken, expectedNonce string) (*oidcIDTokenClaims, error) {
	parse := func(keys []cachedJWK) (*jwt.Token, *oidcIDTokenClaims, error) {
		claims := &oidcIDTokenClaims{}
		tok, err := jwt.ParseWithClaims(rawToken, claims, func(t *jwt.Token) (any, error) {
			alg := t.Method.Alg()
			if alg != "RS256" && alg != "ES256" {
				return nil, fmt.Errorf("unsupported signing algorithm: %s", alg)
			}
			kid, _ := t.Header["kid"].(string)
			return selectJWK(keys, kid, alg)
		},
			jwt.WithValidMethods([]string{"RS256", "ES256"}),
			jwt.WithAudience(s.clientID),
			jwt.WithExpirationRequired(),
			jwt.WithLeeway(30*time.Second),
			jwt.WithTimeFunc(s.now),
		)
		return tok, claims, err
	}

	keys, refreshedNow, err := s.getJWKS(ctx, doc.JWKSURI, false)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOIDCInvalidToken, err)
	}
	tok, claims, err := parse(keys)
	if err != nil && !refreshedNow && errors.Is(err, errOIDCJWKSKeyNotFound) {
		if freshKeys, didRefresh, rerr := s.getJWKS(ctx, doc.JWKSURI, true); rerr == nil && didRefresh {
			tok, claims, err = parse(freshKeys)
		}
	}
	if err != nil || tok == nil || !tok.Valid {
		return nil, ErrOIDCInvalidToken
	}

	if claims.Issuer != s.issuer {
		return nil, ErrOIDCInvalidToken
	}
	if len(claims.Audience) > 1 && claims.AZP != s.clientID {
		return nil, ErrOIDCInvalidToken
	}
	if claims.AZP != "" && claims.AZP != s.clientID {
		return nil, ErrOIDCInvalidToken
	}
	if claims.Subject == "" || len(claims.Subject) > oidcMaxSubjectLen {
		return nil, ErrOIDCInvalidToken
	}
	if expectedNonce == "" || subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(expectedNonce)) != 1 {
		return nil, ErrOIDCInvalidToken
	}
	if s.allowedOwner != "" {
		actualOwner := strings.TrimSpace(claims.Owner)
		if claims.ownerNonStr || actualOwner != s.allowedOwner {
			loggedActual := actualOwner
			if claims.ownerNonStr {
				loggedActual = "<non-string>"
			}
			slog.Warn("oidc id token owner not allowed",
				"expected_owner", s.allowedOwner,
				"actual_owner", loggedActual,
			)
			return nil, ErrOIDCOwnerNotAllowed
		}
	}
	return claims, nil
}

var errOIDCJWKSKeyNotFound = errors.New("matching jwk not found")

func selectJWK(keys []cachedJWK, kid, alg string) (any, error) {
	if kid != "" {
		for _, k := range keys {
			if k.kid == kid {
				if k.alg != "" && k.alg != alg {
					return nil, fmt.Errorf("jwk alg mismatch")
				}
				return k.key, nil
			}
		}
		return nil, errOIDCJWKSKeyNotFound
	}
	var match any
	matches := 0
	for _, k := range keys {
		if k.alg != "" && k.alg != alg {
			continue
		}
		switch k.key.(type) {
		case *rsa.PublicKey:
			if alg == "RS256" {
				match = k.key
				matches++
			}
		case *ecdsa.PublicKey:
			if alg == "ES256" {
				match = k.key
				matches++
			}
		}
	}
	if matches == 1 {
		return match, nil
	}
	return nil, errOIDCJWKSKeyNotFound
}

func (s *OIDCSSOService) getJWKS(ctx context.Context, jwksURI string, forceRefresh bool) (keys []cachedJWK, refreshed bool, err error) {
	s.jwksMu.Lock()
	defer s.jwksMu.Unlock()
	now := s.now()
	hasValidCache := len(s.jwks) > 0 && now.Before(s.jwksExpiry)
	if hasValidCache && !forceRefresh {
		return append([]cachedJWK(nil), s.jwks...), false, nil
	}
	if forceRefresh && !s.jwksLastRefresh.IsZero() && now.Sub(s.jwksLastRefresh) < s.jwksMinRefresh {
		return append([]cachedJWK(nil), s.jwks...), false, nil
	}

	if valErr := validateOIDCURL(jwksURI, s.allowLoopbackHTTP()); valErr != nil {
		return nil, false, valErr
	}
	// Record refresh attempt before I/O so failing or slow endpoints cannot
	// bypass the unknown-kid cooldown.
	s.jwksLastRefresh = now
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, http.NoBody)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("jwks endpoint returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcMaxResponseBytes))
	if err != nil {
		return nil, false, err
	}

	var doc jwkDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false, err
	}
	parsed := make([]cachedJWK, 0, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, perr := parseJWKPublicKey(k)
		if perr != nil {
			continue
		}
		parsed = append(parsed, cachedJWK{
			kid: k.Kid,
			alg: k.Alg,
			key: pub,
		})
	}
	if len(parsed) == 0 {
		return nil, false, fmt.Errorf("jwks contains no supported signing keys")
	}

	s.jwks = parsed
	s.jwksExpiry = s.now().Add(oidcJWKSCacheTTL)
	s.jwksLastRefresh = s.now()
	return append([]cachedJWK(nil), s.jwks...), true, nil
}

func parseJWKPublicKey(k jwkKey) (any, error) {
	switch k.Kty {
	case "RSA":
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(nb) == 0 {
			return nil, fmt.Errorf("invalid rsa modulus")
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(eb) == 0 {
			return nil, fmt.Errorf("invalid rsa exponent")
		}
		eBig := new(big.Int).SetBytes(eb)
		if !eBig.IsInt64() {
			return nil, fmt.Errorf("invalid rsa exponent value")
		}
		eInt := eBig.Int64()
		if eInt <= 1 || eInt > (1<<31)-1 || eInt%2 == 0 {
			return nil, fmt.Errorf("invalid rsa exponent value")
		}
		n := new(big.Int).SetBytes(nb)
		if n.BitLen() < 2048 {
			return nil, fmt.Errorf("rsa key shorter than 2048 bits")
		}
		return &rsa.PublicKey{N: n, E: int(eInt)}, nil
	case "EC":
		if k.Crv != "P-256" {
			return nil, fmt.Errorf("unsupported ec curve")
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(xb) == 0 {
			return nil, fmt.Errorf("invalid ec x coordinate")
		}
		yb, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil || len(yb) == 0 {
			return nil, fmt.Errorf("invalid ec y coordinate")
		}
		if len(xb) > 32 || len(yb) > 32 {
			return nil, fmt.Errorf("invalid ec coordinate length")
		}
		sec1 := make([]byte, 65)
		sec1[0] = 0x04
		copy(sec1[33-len(xb):33], xb)
		copy(sec1[65-len(yb):65], yb)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), sec1)
		if err != nil {
			return nil, fmt.Errorf("ec point not on P-256 curve")
		}
		return pub, nil
	default:
		return nil, fmt.Errorf("unsupported jwk kty")
	}
}

func (s *OIDCSSOService) allowLoopbackHTTP() bool {
	return isLoopbackHTTPURL(s.issuer)
}

func isLoopbackHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func validateOIDCURL(raw string, allowLoopbackHTTP bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("must be a valid absolute URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if !allowLoopbackHTTP {
			return fmt.Errorf("plain http is not allowed for an https issuer")
		}
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("plain http is only allowed for loopback hosts")
	default:
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
}

func randomBase64URL(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
