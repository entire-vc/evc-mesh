package service

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// RFC 8628 Device Authorization Flow timing and format parameters.
const (
	DeviceAuthCodeTTL          = 10 * time.Minute
	DeviceAuthApprovedTTL      = 2 * time.Minute
	DeviceAuthDefaultInterval  = 5
	DeviceAuthSlowDownStep     = 5
	DeviceAuthMaxInterval      = 60
	DeviceAuthCleanupRetention = time.Hour

	deviceAuthSecretBytes    = 32
	deviceAuthMaxClientName  = 100
	deviceAuthMaxDeviceLabel = 100
	deviceAuthMaxTokenLabel  = 128
	deviceAuthUserCodeLen    = 8
	deviceAuthCipherPrefix   = "enc:v1:"
	deviceAuthCreateMaxTries = 3
)

// deviceAuthUserCodeAlphabet excludes visually ambiguous characters (0/O/1/I/L).
const deviceAuthUserCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

var (
	deviceAuthDigestDomain = []byte("evc-mesh/device-auth-code-digest/v1")
	deviceAuthCipherDomain = []byte("evc-mesh/device-auth-token-cipher/v1")

	// ErrDeviceCodeNotFound is returned when a user_code does not match any row.
	ErrDeviceCodeNotFound = errors.New("device code not found")
	// ErrDeviceCodeExpired is returned when a code is expired or already processed.
	ErrDeviceCodeExpired = errors.New("device code expired or already processed")
)

// NormalizeDeviceUserCode normalizes user input (case-insensitive, stripping
// spaces and hyphens) into canonical XXXX-XXXX form.
func NormalizeDeviceUserCode(raw string) (string, bool) {
	var b strings.Builder
	b.Grow(deviceAuthUserCodeLen)
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		switch {
		case r == '-' || r == ' ' || r == '\t' || r == '\r' || r == '\n':
			continue
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			return "", false
		}
	}
	cleaned := b.String()
	if len(cleaned) != deviceAuthUserCodeLen {
		return "", false
	}
	return cleaned[:4] + "-" + cleaned[4:], true
}

// DeviceAuthCipher holds two domain-separated server subkeys derived from the
// instance master key: an AES-256-GCM AEAD for short-lived approved PATs (bound
// to the row ID via AAD) and a secret HMAC-SHA256 key for device_code_sha256.
type DeviceAuthCipher struct {
	aead      cipher.AEAD
	digestKey []byte
}

func deriveSubkey(master, domainLabel []byte) []byte {
	mac := hmac.New(sha256.New, master)
	mac.Write(domainLabel)
	return mac.Sum(nil)
}

// NewDeviceAuthCipher constructs a DeviceAuthCipher from a 32-byte master key,
// deriving independent subkeys for AES-256-GCM encryption and keyed SHA-256 digests.
func NewDeviceAuthCipher(masterKey []byte) (*DeviceAuthCipher, error) {
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("device auth cipher: expected 32-byte key, got %d", len(masterKey))
	}
	encKey := deriveSubkey(masterKey, deviceAuthCipherDomain)
	digestKey := deriveSubkey(masterKey, deviceAuthDigestDomain)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("device auth cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("device auth cipher gcm: %w", err)
	}
	return &DeviceAuthCipher{aead: gcm, digestKey: digestKey}, nil
}

// DeriveDeviceAuthKey derives a 32-byte server master key from the instance's
// integration encryption key (base64 32 bytes) when configured, or from the
// server's JWT secret as a guaranteed non-plaintext fallback on self-hosted
// installs without a separate integration key. Fails closed if neither secret
// is present.
func DeriveDeviceAuthKey(integrationKeyB64, jwtSecret string) ([]byte, error) {
	if raw := strings.TrimSpace(integrationKeyB64); raw != "" {
		if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && len(decoded) == 32 {
			return deriveSubkey(decoded, []byte("evc-mesh/device-auth-master/v1")), nil
		}
	}
	if secret := strings.TrimSpace(jwtSecret); secret != "" {
		return deriveSubkey([]byte(secret), []byte("evc-mesh/device-auth-master/v1")), nil
	}
	return nil, errors.New("device auth cipher: no server key material configured")
}

// Digest returns the secret-keyed HMAC-SHA256 hex digest of a raw device_code.
func (c *DeviceAuthCipher) Digest(raw string) string {
	mac := hmac.New(sha256.New, c.digestKey)
	mac.Write([]byte(raw))
	return hex.EncodeToString(mac.Sum(nil))
}

// Seal encrypts plaintext with a fresh random nonce and row-ID AAD.
func (c *DeviceAuthCipher) Seal(rowID uuid.UUID, plaintext string) (string, error) {
	if c == nil || c.aead == nil {
		return "", errors.New("device auth cipher: not initialized")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("device auth cipher nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), []byte(rowID.String()))
	return deviceAuthCipherPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Open decrypts a ciphertext produced by Seal for the same row ID.
func (c *DeviceAuthCipher) Open(rowID uuid.UUID, stored string) (string, error) {
	if c == nil || c.aead == nil {
		return "", errors.New("device auth cipher: not initialized")
	}
	if !strings.HasPrefix(stored, deviceAuthCipherPrefix) {
		return "", errors.New("device auth cipher: missing enc:v1: prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, deviceAuthCipherPrefix))
	if err != nil {
		return "", fmt.Errorf("device auth cipher decode: %w", err)
	}
	ns := c.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("device auth cipher: ciphertext too short")
	}
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], []byte(rowID.String()))
	if err != nil {
		return "", fmt.Errorf("device auth cipher open: %w", err)
	}
	return string(plain), nil
}

// DeviceAuthRepository is the storage contract DeviceAuthService needs.
type DeviceAuthRepository interface {
	Create(ctx context.Context, code *domain.DeviceAuthCode) error
	GetByUserCode(ctx context.Context, userCode string) (*domain.DeviceAuthCode, error)
	Approve(
		ctx context.Context,
		id uuid.UUID,
		userID, workspaceID uuid.UUID,
		workspaceName, userEmail string,
		approvedScopes []string,
		tokenID uuid.UUID,
		encryptedToken string,
		now, approvedExpiry time.Time,
	) (bool, error)
	Deny(ctx context.Context, id, userID uuid.UUID, now time.Time) (bool, error)
	Poll(ctx context.Context, digest string, now time.Time, slowDownStep, maxInterval int) (*domain.DeviceAuthPollOutcome, error)
	ListUserWorkspaces(ctx context.Context, userID uuid.UUID) ([]domain.DeviceAuthWorkspace, error)
	CleanupExpired(ctx context.Context, now time.Time, retention time.Duration) (int64, error)
}

// DeviceAuthTokenIssuer is the slice of UserAPITokenService used during Approve.
type DeviceAuthTokenIssuer interface {
	Issue(ctx context.Context, in IssueUserAPITokenInput) (*IssuedUserAPIToken, error)
	Revoke(ctx context.Context, userID, tokenID uuid.UUID) error
}

// StartDeviceAuthInput is the input for POST /api/v1/auth/device/start.
type StartDeviceAuthInput struct {
	ClientName  string
	DeviceLabel string
	Scopes      []string
}

// StartDeviceAuthResult is the response payload for POST /api/v1/auth/device/start.
type StartDeviceAuthResult struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// DeviceAuthInfoResult is the response payload for GET /api/v1/auth/device/info.
type DeviceAuthInfoResult struct {
	UserCode    string                       `json:"user_code"`
	ClientName  string                       `json:"client_name"`
	DeviceLabel string                       `json:"device_label"`
	Scopes      []string                     `json:"scopes"`
	ExpiresAt   time.Time                    `json:"expires_at"`
	Workspaces  []domain.DeviceAuthWorkspace `json:"workspaces"`
}

// ApproveDeviceAuthInput is the input for POST /api/v1/auth/device/approve.
type ApproveDeviceAuthInput struct {
	UserID      uuid.UUID
	UserCode    string
	WorkspaceID uuid.UUID
	Scopes      []string
	Label       string
}

// ApproveDeviceAuthResult is the response payload for POST /api/v1/auth/device/approve.
type ApproveDeviceAuthResult struct {
	Status        string    `json:"status"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	WorkspaceName string    `json:"workspace_name"`
	TokenPrefix   string    `json:"token_prefix"`
}

// PollDeviceAuthResult is the outcome of POST /api/v1/auth/device/poll.
type PollDeviceAuthResult struct {
	Status        string     `json:"status"`
	Error         string     `json:"error,omitempty"`
	Interval      int        `json:"interval,omitempty"`
	Token         string     `json:"token,omitempty"`
	WorkspaceID   *uuid.UUID `json:"workspace_id,omitempty"`
	WorkspaceName string     `json:"workspace_name,omitempty"`
	UserEmail     string     `json:"user_email,omitempty"`
	Scopes        []string   `json:"scopes,omitempty"`
}

// DeviceAuthService implements RFC 8628 Device Authorization Flow backed by
// scoped User PATs (mpat_).
type DeviceAuthService struct {
	repo         DeviceAuthRepository
	tokens       DeviceAuthTokenIssuer
	users        UserAPITokenUserLookup
	activityRepo repository.ActivityLogRepository
	cipher       *DeviceAuthCipher
	baseURL      string
	now          func() time.Time
}

// NewDeviceAuthService builds a DeviceAuthService.
func NewDeviceAuthService(
	repo DeviceAuthRepository,
	tokens DeviceAuthTokenIssuer,
	users UserAPITokenUserLookup,
	activityRepo repository.ActivityLogRepository,
	tokenCipher *DeviceAuthCipher,
	baseURL string,
) *DeviceAuthService {
	return &DeviceAuthService{
		repo:         repo,
		tokens:       tokens,
		users:        users,
		activityRepo: activityRepo,
		cipher:       tokenCipher,
		baseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		now:          time.Now,
	}
}

// SetClock overrides the wall clock for deterministic tests.
func (s *DeviceAuthService) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

func normalizeRequestedDeviceScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{
			domain.UserTokenScopeRead,
			domain.UserTokenScopeWrite,
			domain.UserTokenScopeHumanGateAnswer,
		}, nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		sc := strings.TrimSpace(raw)
		if !domain.ValidUserTokenScope(sc) {
			return nil, apierror.ValidationError(map[string]string{"scopes": "unknown scope: " + sc})
		}
		if !seen[sc] {
			seen[sc] = true
			out = append(out, sc)
		}
	}
	return out, nil
}

func generateDeviceUserCode() (string, error) {
	alphabetSize := big.NewInt(int64(len(deviceAuthUserCodeAlphabet)))
	buf := make([]byte, deviceAuthUserCodeLen)
	for i := range buf {
		n, err := rand.Int(rand.Reader, alphabetSize)
		if err != nil {
			return "", err
		}
		buf[i] = deviceAuthUserCodeAlphabet[n.Int64()]
	}
	return string(buf[:4]) + "-" + string(buf[4:]), nil
}

func generateRawDeviceCode() (string, error) {
	b := make([]byte, deviceAuthSecretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func truncateDeviceLabel(s string, maxLen int) string {
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxLen])
}

// Start creates a new pending device authorization session.
func (s *DeviceAuthService) Start(ctx context.Context, in StartDeviceAuthInput) (*StartDeviceAuthResult, error) {
	clientName := strings.TrimSpace(in.ClientName)
	if clientName == "" || utf8.RuneCountInString(clientName) > deviceAuthMaxClientName {
		return nil, apierror.ValidationError(map[string]string{"client_name": "must be between 1 and 100 characters"})
	}
	deviceLabel := strings.TrimSpace(in.DeviceLabel)
	if utf8.RuneCountInString(deviceLabel) > deviceAuthMaxDeviceLabel {
		return nil, apierror.ValidationError(map[string]string{"device_label": "at most 100 characters"})
	}
	scopes, err := normalizeRequestedDeviceScopes(in.Scopes)
	if err != nil {
		return nil, err
	}

	if s.cipher == nil {
		return nil, apierror.InternalError("device auth encryption is not configured")
	}

	rawDeviceCode, err := generateRawDeviceCode()
	if err != nil {
		return nil, apierror.InternalError("device code generation failed")
	}
	digest := s.cipher.Digest(rawDeviceCode)
	now := s.now().UTC()
	expiresAt := now.Add(DeviceAuthCodeTTL)

	var userCode string
	for attempt := 0; attempt < deviceAuthCreateMaxTries; attempt++ {
		userCode, err = generateDeviceUserCode()
		if err != nil {
			return nil, apierror.InternalError("user code generation failed")
		}
		row := &domain.DeviceAuthCode{
			ID:               uuid.New(),
			DeviceCodeSHA256: digest,
			UserCode:         userCode,
			ClientName:       clientName,
			DeviceLabel:      deviceLabel,
			RequestedScopes:  scopes,
			Status:           domain.DeviceAuthStatusPending,
			IntervalSeconds:  DeviceAuthDefaultInterval,
			ExpiresAt:        expiresAt,
			CreatedAt:        now,
		}
		err = s.repo.Create(ctx, row)
		if err == nil {
			break
		}
		// Retry only on user_code unique collision (unlikely, ~1 in 8.5e11).
		if strings.Contains(err.Error(), "user_code collision") {
			continue
		}
		return nil, err
	}
	if err != nil {
		return nil, apierror.InternalError("could not allocate unique user code")
	}

	verificationURI := s.baseURL + "/connect"
	return &StartDeviceAuthResult{
		DeviceCode:              rawDeviceCode,
		UserCode:                userCode,
		VerificationURI:         verificationURI,
		VerificationURIComplete: verificationURI + "?code=" + userCode,
		ExpiresIn:               int(DeviceAuthCodeTTL.Seconds()),
		Interval:                DeviceAuthDefaultInterval,
	}, nil
}

// Info returns pending device authorization details and the caller's workspaces.
func (s *DeviceAuthService) Info(ctx context.Context, userID uuid.UUID, rawCode string) (*DeviceAuthInfoResult, error) {
	if userID == uuid.Nil {
		return nil, apierror.Unauthorized("user authentication required")
	}
	if strings.TrimSpace(rawCode) == "" {
		return nil, apierror.ValidationError(map[string]string{"code": "code is required"})
	}
	norm, ok := NormalizeDeviceUserCode(rawCode)
	if !ok {
		return nil, ErrDeviceCodeNotFound
	}
	row, err := s.repo.GetByUserCode(ctx, norm)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrDeviceCodeNotFound
	}
	now := s.now().UTC()
	if row.Status != domain.DeviceAuthStatusPending || !now.Before(row.ExpiresAt) {
		return nil, ErrDeviceCodeExpired
	}
	workspaces, err := s.repo.ListUserWorkspaces(ctx, userID)
	if err != nil {
		return nil, err
	}
	scopes := make([]string, len(row.RequestedScopes))
	copy(scopes, row.RequestedScopes)
	return &DeviceAuthInfoResult{
		UserCode:    row.UserCode,
		ClientName:  row.ClientName,
		DeviceLabel: row.DeviceLabel,
		Scopes:      scopes,
		ExpiresAt:   row.ExpiresAt,
		Workspaces:  workspaces,
	}, nil
}

// Approve validates membership/role in workspace_id, mints a scoped User PAT,
// encrypts it with AES-256-GCM, and atomically transitions pending -> approved.
func (s *DeviceAuthService) Approve(ctx context.Context, in ApproveDeviceAuthInput) (*ApproveDeviceAuthResult, error) {
	if in.UserID == uuid.Nil {
		return nil, apierror.Unauthorized("user authentication required")
	}
	if strings.TrimSpace(in.UserCode) == "" {
		return nil, apierror.ValidationError(map[string]string{"user_code": "user_code is required"})
	}
	if in.WorkspaceID == uuid.Nil {
		return nil, apierror.ValidationError(map[string]string{"workspace_id": "workspace_id is required"})
	}
	label := strings.TrimSpace(in.Label)
	if utf8.RuneCountInString(label) > deviceAuthMaxTokenLabel {
		return nil, apierror.ValidationError(map[string]string{"label": "at most 128 characters"})
	}
	norm, ok := NormalizeDeviceUserCode(in.UserCode)
	if !ok {
		return nil, ErrDeviceCodeNotFound
	}
	row, err := s.repo.GetByUserCode(ctx, norm)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrDeviceCodeNotFound
	}
	now := s.now().UTC()
	if row.Status != domain.DeviceAuthStatusPending || !now.Before(row.ExpiresAt) {
		return nil, ErrDeviceCodeExpired
	}

	rawScopes := in.Scopes
	if rawScopes == nil {
		rawScopes = []string(row.RequestedScopes)
	}
	scopes, err := normalizeScopes(rawScopes)
	if err != nil {
		return nil, err
	}
	// Consent boundary: approved scopes must be a subset of what the device
	// originally requested in /auth/device/start.
	requestedSet := make(map[string]bool, len(row.RequestedScopes))
	for _, rs := range row.RequestedScopes {
		requestedSet[rs] = true
	}
	for _, sc := range scopes {
		if !requestedSet[sc] {
			return nil, apierror.ValidationError(map[string]string{
				"scopes": "scope not requested by device: " + sc,
			})
		}
	}

	// Verify live membership and effective role in the chosen workspace.
	workspaces, err := s.repo.ListUserWorkspaces(ctx, in.UserID)
	if err != nil {
		return nil, err
	}
	var targetWS *domain.DeviceAuthWorkspace
	for i := range workspaces {
		if workspaces[i].ID == in.WorkspaceID {
			targetWS = &workspaces[i]
			break
		}
	}
	if targetWS == nil {
		return nil, apierror.Forbidden("workspace access denied")
	}
	if targetWS.Role == domain.RoleViewer {
		for _, sc := range scopes {
			if sc != domain.UserTokenScopeRead {
				return nil, apierror.Forbidden("viewer role can only authorize read scope")
			}
		}
	}

	user, err := s.users.GetByID(ctx, in.UserID)
	if err != nil {
		return nil, fmt.Errorf("device auth user lookup: %w", err)
	}
	if user == nil || !user.IsActive {
		return nil, apierror.Unauthorized("user authentication required")
	}

	if label == "" {
		if row.DeviceLabel != "" {
			label = truncateDeviceLabel(row.ClientName+" ("+row.DeviceLabel+")", deviceAuthMaxTokenLabel)
		} else {
			label = truncateDeviceLabel(row.ClientName, deviceAuthMaxTokenLabel)
		}
	}

	if s.cipher == nil {
		return nil, apierror.InternalError("device auth encryption is not configured")
	}

	issued, err := s.tokens.Issue(ctx, IssueUserAPITokenInput{
		UserID:      in.UserID,
		WorkspaceID: targetWS.ID,
		Label:       label,
		Scopes:      scopes,
	})
	if err != nil {
		return nil, err
	}

	revokeOrphan := func() {
		if revErr := s.tokens.Revoke(ctx, in.UserID, issued.Token.ID); revErr != nil {
			slog.Warn("device auth: failed to revoke orphan PAT after approve abort", "token_id", issued.Token.ID, "error", revErr)
		}
	}

	encToken, err := s.cipher.Seal(row.ID, issued.Raw)
	if err != nil {
		revokeOrphan()
		return nil, apierror.InternalError("failed to encrypt issued token")
	}

	approvedExpiry := now.Add(DeviceAuthApprovedTTL)
	updated, err := s.repo.Approve(
		ctx,
		row.ID,
		in.UserID,
		targetWS.ID,
		targetWS.Name,
		user.Email,
		issued.Token.Scopes,
		issued.Token.ID,
		encToken,
		now,
		approvedExpiry,
	)
	if err != nil {
		revokeOrphan()
		return nil, err
	}
	if !updated {
		revokeOrphan()
		return nil, ErrDeviceCodeExpired
	}

	s.recordAudit(ctx, targetWS.ID, row.ID, in.UserID, "device_auth_approved", map[string]any{
		"client_name":  row.ClientName,
		"device_label": row.DeviceLabel,
		"token_id":     issued.Token.ID,
		"token_prefix": issued.Token.TokenPrefix,
		"scopes":       issued.Token.Scopes,
	})

	return &ApproveDeviceAuthResult{
		Status:        "approved",
		WorkspaceID:   targetWS.ID,
		WorkspaceName: targetWS.Name,
		TokenPrefix:   issued.Token.TokenPrefix,
	}, nil
}

// Deny atomically transitions a pending device code to denied.
func (s *DeviceAuthService) Deny(ctx context.Context, userID uuid.UUID, rawCode string) error {
	if userID == uuid.Nil {
		return apierror.Unauthorized("user authentication required")
	}
	if strings.TrimSpace(rawCode) == "" {
		return apierror.ValidationError(map[string]string{"user_code": "user_code is required"})
	}
	norm, ok := NormalizeDeviceUserCode(rawCode)
	if !ok {
		return ErrDeviceCodeNotFound
	}
	row, err := s.repo.GetByUserCode(ctx, norm)
	if err != nil {
		return err
	}
	if row == nil {
		return ErrDeviceCodeNotFound
	}
	now := s.now().UTC()
	if row.Status != domain.DeviceAuthStatusPending || !now.Before(row.ExpiresAt) {
		return ErrDeviceCodeExpired
	}
	updated, err := s.repo.Deny(ctx, row.ID, userID, now)
	if err != nil {
		return err
	}
	if !updated {
		return ErrDeviceCodeExpired
	}
	return nil
}

// Poll checks the status of a device_code and delivers the approved PAT
// strictly once (consuming and erasing encrypted_token atomically).
func (s *DeviceAuthService) Poll(ctx context.Context, rawDeviceCode string) (*PollDeviceAuthResult, error) {
	if strings.TrimSpace(rawDeviceCode) == "" {
		return nil, apierror.ValidationError(map[string]string{"device_code": "device_code is required"})
	}
	if s.cipher == nil {
		return nil, apierror.InternalError("device auth encryption is not configured")
	}
	digest := s.cipher.Digest(rawDeviceCode)
	now := s.now().UTC()

	outcome, err := s.repo.Poll(ctx, digest, now, DeviceAuthSlowDownStep, DeviceAuthMaxInterval)
	if err != nil {
		return nil, err
	}

	switch outcome.State {
	case "authorization_pending":
		return &PollDeviceAuthResult{
			Status: "authorization_pending",
			Error:  "authorization_pending",
		}, nil
	case "slow_down":
		return &PollDeviceAuthResult{
			Status:   "slow_down",
			Error:    "slow_down",
			Interval: outcome.NextInterval,
		}, nil
	case "access_denied":
		return &PollDeviceAuthResult{
			Status: "access_denied",
			Error:  "access_denied",
		}, nil
	case "approved":
		rawToken, decErr := s.cipher.Open(outcome.ID, outcome.EncryptedToken)
		if decErr != nil {
			slog.Error("device auth: failed to decrypt approved token", "session_id", outcome.ID, "error", decErr)
			return nil, apierror.InternalError("failed to decrypt device token")
		}
		wsID := outcome.WorkspaceID
		return &PollDeviceAuthResult{
			Status:        "approved",
			Token:         rawToken,
			WorkspaceID:   &wsID,
			WorkspaceName: outcome.WorkspaceName,
			UserEmail:     outcome.UserEmail,
			Scopes:        outcome.ApprovedScopes,
		}, nil
	default:
		return &PollDeviceAuthResult{
			Status: "expired_token",
			Error:  "expired_token",
		}, nil
	}
}

// CleanupExpired scrubs ciphertext on expired rows and purges rows past retention.
func (s *DeviceAuthService) CleanupExpired(ctx context.Context) (int64, error) {
	return s.repo.CleanupExpired(ctx, s.now().UTC(), DeviceAuthCleanupRetention)
}

func (s *DeviceAuthService) recordAudit(ctx context.Context, workspaceID, entityID, actorID uuid.UUID, action string, details map[string]any) {
	if s.activityRepo == nil {
		return
	}
	changes, err := json.Marshal(details)
	if err != nil {
		return
	}
	if err := s.activityRepo.Create(ctx, &domain.ActivityLog{
		ID:          uuid.New(),
		WorkspaceID: workspaceID,
		EntityType:  "device_auth",
		EntityID:    entityID,
		Action:      action,
		ActorID:     actorID,
		ActorType:   domain.ActorTypeUser,
		Changes:     changes,
		CreatedAt:   s.now().UTC(),
	}); err != nil {
		slog.Warn("device auth: audit log failed", "action", action, "error", err)
	}
}
