package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions/extsig"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	pkgmetrics "github.com/entire-vc/evc-mesh/pkg/metrics"
)

const (
	// webhookMaxFailures is the number of consecutive failures before a webhook is auto-deactivated.
	webhookMaxFailures = 10
	// webhookMaxAttempts is the maximum number of delivery attempts per event.
	webhookMaxAttempts = 3
	// webhookDefaultDeliveryLimit is the default number of deliveries returned in ListDeliveries.
	webhookDefaultDeliveryLimit = 50
	// webhookDialTimeout bounds the TCP connect to a webhook receiver.
	webhookDialTimeout = 5 * time.Second
	// webhookRequestTimeout bounds one whole delivery attempt.
	webhookRequestTimeout = 10 * time.Second
)

// sigScheme picks how a delivery is signed.
type sigScheme int

const (
	// sigWebhook is the webhook_configs scheme: "sha256=" + HMAC(body).
	sigWebhook sigScheme = iota
	// sigExtensionV1 is the documented extension scheme, HMAC("{ts}.{body}").
	sigExtensionV1
	// sigExtensionV2 also authenticates delivery id and event type.
	sigExtensionV2
)

// webhookService implements WebhookService.
type webhookService struct {
	repo   repository.WebhookRepository
	client *http.Client
	// backoffs is the wait before attempt 2, 3, ...; nil means the production
	// schedule (1s, 5s, 25s). Tests shorten it.
	backoffs []time.Duration
	// ext delivers public events to extension subscriptions; nil when the
	// extensions feature is not wired.
	ext *extensionDelivery
	// extScope limits deliveries of a project-bound extension connection to
	// its bound projects; nil leaves bound connections without project events.
	extScope repository.ExtensionProjectScopeRepository
}

// WebhookServiceOption configures optional dependencies for webhookService.
type WebhookServiceOption func(*webhookService)

// NewWebhookService returns a new WebhookService backed by the given repository.
func NewWebhookService(repo repository.WebhookRepository, opts ...WebhookServiceOption) WebhookService {
	s := &webhookService{
		repo:   repo,
		client: newWebhookHTTPClient(isPubliclyRoutable),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// newWebhookHTTPClient builds the client used for outbound webhook delivery.
// The URL check at write time (validateWebhookURL) can only see what the name
// resolves to today, so it is not what keeps the server out of its own
// network: this client is. It dials only addresses allow accepts, checked on
// the exact IP right before connect (closes DNS rebinding between the write and
// any later delivery or retry), and never follows a redirect (a 30x is
// returned as-is and recorded as a failed delivery, not retried).
//
// allow is isPubliclyRoutable in production; tests pass a predicate that
// admits their loopback httptest server.
//
// Proxy is deliberately left nil: an HTTP(S)_PROXY from the environment would
// make the dial check see the proxy's address, not the receiver's.
// NewExtensionHTTPClient is the SSRF-guarded client for calls to an external
// extension's service (health, install handshake): same dial guard and no
// redirects as webhook deliveries.
func NewExtensionHTTPClient() *http.Client { return newWebhookHTTPClient(extensionDialAllow) }

// extensionDialAllow is the address policy of NewExtensionHTTPClient. It is
// isPubliclyRoutable in every normal build; only the e2eloopback build tag (the
// disposable e2e-connect stack, never a release) swaps it.
var extensionDialAllow = isPubliclyRoutable

func newWebhookHTTPClient(allow func(net.IP) bool) *http.Client {
	return &http.Client{
		Timeout: webhookRequestTimeout,
		// Hand the 30x back as the response instead of following it: the
		// Location is chosen by whoever runs the receiver, and the delivery log
		// then shows the status the receiver actually answered.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			DialContext:         guardedDialContext(webhookDialTimeout, allow),
			TLSHandshakeTimeout: webhookDialTimeout,
			// Receivers are chosen by tenants and deliveries are sporadic:
			// pooling idle connections per host would only leak descriptors.
			DisableKeepAlives: true,
		},
	}
}

// isPermanentWebhookError reports whether a delivery error is our own guard
// refusing the address, or a name that does not exist.
// Retrying cannot change the outcome, and the retry schedule sleeps 1s+5s+25s
// per event. Temporary resolver failures and ordinary network errors still
// retry.
func isPermanentWebhookError(err error) bool {
	if errors.Is(err, errDialAddressRefused) {
		return true
	}
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

// Create generates a random secret and persists the webhook configuration.
func (s *webhookService) Create(ctx context.Context, input domain.CreateWebhookInput) (*domain.WebhookConfig, error) {
	if strings.TrimSpace(input.Name) == "" {
		return nil, apierror.ValidationError(map[string]string{
			"name": "name is required",
		})
	}
	if err := validateWebhookURL(input.URL); err != nil {
		return nil, err
	}
	if len(input.Events) == 0 {
		return nil, apierror.ValidationError(map[string]string{
			"events": "at least one event type is required",
		})
	}

	secret, err := generateSecret()
	if err != nil {
		return nil, fmt.Errorf("generate webhook secret: %w", err)
	}

	now := time.Now()
	wh := &domain.WebhookConfig{
		ID:          uuid.New(),
		WorkspaceID: input.WorkspaceID,
		Name:        input.Name,
		URL:         input.URL,
		Secret:      secret,
		Events:      input.Events,
		IsActive:    true,
		CreatedBy:   input.CreatedBy,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	if err := s.repo.Create(ctx, wh); err != nil {
		return nil, err
	}
	return wh, nil
}

// GetByID retrieves a webhook configuration by its ID.
func (s *webhookService) GetByID(ctx context.Context, id uuid.UUID) (*domain.WebhookConfig, error) {
	wh, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if wh == nil {
		return nil, apierror.NotFound("Webhook")
	}
	return wh, nil
}

// Update applies a partial update to a webhook configuration.
func (s *webhookService) Update(ctx context.Context, id uuid.UUID, input domain.UpdateWebhookInput) (*domain.WebhookConfig, error) {
	if input.URL != nil {
		if err := validateWebhookURL(*input.URL); err != nil {
			return nil, err
		}
	}
	wh, err := s.repo.Update(ctx, id, input)
	if err != nil {
		return nil, err
	}
	return wh, nil
}

// Delete removes a webhook configuration.
func (s *webhookService) Delete(ctx context.Context, id uuid.UUID) error {
	return s.repo.Delete(ctx, id)
}

// ListByWorkspace returns all webhook configurations for a workspace.
func (s *webhookService) ListByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]domain.WebhookConfig, error) {
	return s.repo.ListByWorkspace(ctx, workspaceID)
}

// ListDeliveries returns recent delivery records for a webhook.
func (s *webhookService) ListDeliveries(ctx context.Context, webhookID uuid.UUID, limit int) ([]domain.WebhookDelivery, error) {
	if limit <= 0 {
		limit = webhookDefaultDeliveryLimit
	}
	return s.repo.ListDeliveries(ctx, webhookID, limit)
}

// Dispatch finds active webhooks subscribed to eventType and fires HTTP POSTs asynchronously.
// This method never blocks the caller.
func (s *webhookService) Dispatch(ctx context.Context, workspaceID uuid.UUID, eventType string, payload any) {
	webhooks, err := s.repo.ListActiveByEvent(ctx, workspaceID, eventType)
	if err != nil {
		slog.Warn("webhook: failed to list active webhooks", "event_type", eventType, "error", err)
	}

	if len(webhooks) == 0 && s.ext == nil {
		return
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("webhook: failed to marshal payload", "event_type", eventType, "error", err)
		return
	}
	// One id per event, minted here and nowhere else: every subscriber, every
	// retry and every transport (webhook body, X-Mesh-Event-Id, NATS envelope)
	// carries the same value, so a receiver dedups on it.
	eventID := newEventID()
	payloadBytes = withEventID(payloadBytes, eventID)
	for i := range webhooks {
		wh := webhooks[i]
		go s.dispatchOne(wh, eventType, eventID, payloadBytes)
	}
	s.dispatchExtensions(context.WithoutCancel(ctx), workspaceID, eventType, eventID, payloadBytes)
}

// newEventID returns a time-ordered UUID v7 for one event. v7 fails only when
// the system random source does, which uuid.New would panic on as well.
func newEventID() uuid.UUID {
	return uuid.Must(uuid.NewV7())
}

// withEventID returns the payload with event_id set to id, as docs/webhooks.md
// promises every receiver. Any event_id the payload already carries is
// overwritten: the id is minted once per Dispatch, so body, header and NATS
// envelope never disagree and two events never share an identity. A payload
// that is not a JSON object is sent as is (the id still travels in
// X-Mesh-Event-Id).
func withEventID(payloadBytes []byte, id uuid.UUID) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payloadBytes, &m); err != nil || m == nil {
		return payloadBytes
	}
	m["event_id"], _ = json.Marshal(id)
	out, err := json.Marshal(m)
	if err != nil {
		return payloadBytes
	}
	return out
}

// TestDelivery fetches the webhook by ID and fires a single test HTTP POST directly
// to its URL, bypassing event subscription filtering. The call is asynchronous.
func (s *webhookService) TestDelivery(ctx context.Context, webhookID uuid.UUID) {
	wh, err := s.repo.GetByID(ctx, webhookID)
	if err != nil || wh == nil {
		slog.Warn("webhook: TestDelivery webhook not found", "webhook_id", webhookID, "error", err)
		return
	}

	payload := map[string]any{
		"event":      "webhook.test",
		"webhook_id": wh.ID.String(),
		"message":    "This is a test delivery from evc-mesh",
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("webhook: TestDelivery marshal payload failed", "error", err)
		return
	}
	eventID := newEventID()
	payloadBytes = withEventID(payloadBytes, eventID)

	go s.dispatchOne(*wh, "webhook.test", eventID, payloadBytes)
}

// webhookAttempt is the outcome of one delivery: up to webhookMaxAttempts HTTP
// POSTs, the last one's answer.
type webhookAttempt struct {
	deliveryID uuid.UUID
	status     *int
	body       *string
	durationMs *int
	success    bool
	attempts   int
}

// deliver POSTs the signed payload to targetURL with the 1s/5s/25s retry schedule.
// It records nothing: callers own the delivery log and failure bookkeeping.
// owner names the webhook or subscription in log lines. A wait precedes every
// attempt after the first, so maxAttempts-1 entries of the schedule are used.
func (s *webhookService) deliver(owner uuid.UUID, targetURL, secret, eventType string, eventID uuid.UUID, payloadBytes []byte, maxAttempts int, sig sigScheme) webhookAttempt {
	res := webhookAttempt{deliveryID: uuid.New()}
	backoffs := s.backoffs
	if backoffs == nil {
		backoffs = []time.Duration{1 * time.Second, 5 * time.Second, 25 * time.Second}
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(backoffs[attempt-2])
		}

		res.attempts = attempt
		status, body, duration, err := s.sendSignedWith(sig, targetURL, secret, eventType, eventID, res.deliveryID, payloadBytes)
		res.durationMs = &duration
		if err == nil {
			res.status = &status
			bodyStr := body
			res.body = &bodyStr
			if status >= 200 && status < 300 {
				res.success = true
				break
			}
			if status >= 300 && status < 400 {
				// Not followed, and a retry will not change the answer.
				slog.Warn("webhook: receiver returned redirect, redirects are not followed", "owner_id", owner, "event_type", eventType, "status_code", status)
				break
			}
		} else {
			slog.Warn("webhook: delivery attempt failed", "attempt", attempt, "max_attempts", maxAttempts, "owner_id", owner, "event_type", eventType, "error", err)
			if isPermanentWebhookError(err) {
				break
			}
		}
	}
	return res
}

// dispatchOne sends a single webhook delivery with up to webhookMaxAttempts retries.
func (s *webhookService) dispatchOne(wh domain.WebhookConfig, eventType string, eventID uuid.UUID, payloadBytes []byte) {
	res := s.deliver(wh.ID, wh.URL, wh.Secret, eventType, eventID, payloadBytes, webhookMaxAttempts, sigWebhook)
	deliveryID, lastStatus, lastBody, lastDuration, success, lastAttempt :=
		res.deliveryID, res.status, res.body, res.durationMs, res.success, res.attempts

	// Record delivery.
	delivery := &domain.WebhookDelivery{
		ID:             deliveryID,
		WebhookID:      wh.ID,
		EventType:      eventType,
		Payload:        payloadBytes,
		ResponseStatus: lastStatus,
		ResponseBody:   lastBody,
		DurationMs:     lastDuration,
		Success:        success,
		Attempt:        lastAttempt,
		CreatedAt:      time.Now(),
	}

	// Use a background context so that recording isn't cancelled when the original request ends.
	bgCtx := context.Background()
	if err := s.repo.CreateDelivery(bgCtx, delivery); err != nil {
		slog.Warn("webhook: failed to record delivery", "webhook_id", wh.ID, "error", err)
	}

	pkgmetrics.RecordWebhookDispatch(eventType, success)

	if success {
		if err := s.repo.ResetFailure(bgCtx, wh.ID); err != nil {
			slog.Warn("webhook: failed to reset failure count", "webhook_id", wh.ID, "error", err)
		}
	} else {
		if err := s.repo.IncrementFailure(bgCtx, wh.ID); err != nil {
			slog.Warn("webhook: failed to increment failure count", "webhook_id", wh.ID, "error", err)
		}
		// Auto-deactivate after too many consecutive failures.
		updated, err := s.repo.GetByID(bgCtx, wh.ID)
		if err == nil && updated != nil && updated.FailureCount >= webhookMaxFailures {
			if err := s.repo.Deactivate(bgCtx, wh.ID); err != nil {
				slog.Warn("webhook: failed to deactivate", "webhook_id", wh.ID, "error", err)
			} else {
				slog.Warn("webhook: auto-deactivated after consecutive failures", "webhook_id", wh.ID, "failure_count", updated.FailureCount)
			}
		}
	}
}

// sendSignedWith performs a single HTTP POST to targetURL with HMAC-SHA256
// signature headers and returns (status, body, duration_ms, error). Webhook
// configs and extension subscriptions share it, so both get the same guarded
// client; the signature scheme differs. Webhook
// configs keep "sha256=" + HMAC(body) and an RFC 3339 timestamp. Extension
// deliveries (sigExtensionV1) follow docs/webhooks.md: X-Mesh-Timestamp is Unix
// seconds and X-Mesh-Signature is hex HMAC-SHA256 of "{timestamp}.{body}", so a
// receiver written from the docs (mesh-ext-hello) verifies them and a replayed
// body with a stale timestamp is refused. sigExtensionV2 (opt-in per extension
// manifest, internal/extensions/extsig) also covers the delivery id and event.
func (s *webhookService) sendSignedWith(sig sigScheme, targetURL, secret, eventType string, eventID, deliveryID uuid.UUID, payloadBytes []byte) (statusCode int, respBody string, durationMS int, err error) {
	start := time.Now()

	timestamp := time.Now().UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, []byte(secret))
	var signature string
	switch sig {
	case sigExtensionV2:
		timestamp = strconv.FormatInt(time.Now().Unix(), 10)
		signature, err = extsig.Sign(secret, timestamp, deliveryID.String(), eventType, payloadBytes)
		if err != nil {
			return 0, "", 0, fmt.Errorf("sign: %w", err)
		}
	case sigExtensionV1:
		timestamp = strconv.FormatInt(time.Now().Unix(), 10)
		mac.Write([]byte(timestamp + "."))
		mac.Write(payloadBytes)
		signature = hex.EncodeToString(mac.Sum(nil))
	default:
		mac.Write(payloadBytes)
		signature = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return 0, "", 0, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Mesh-Signature", signature)
	if sig == sigExtensionV2 {
		req.Header.Set(extsig.HeaderVersion, strconv.Itoa(extsig.Version))
	}
	req.Header.Set("X-Mesh-Event", eventType)
	req.Header.Set("X-Mesh-Event-Id", eventID.String())
	req.Header.Set("X-Mesh-Delivery", deliveryID.String())
	req.Header.Set("X-Mesh-Timestamp", timestamp)
	req.Header.Set("User-Agent", "evc-mesh-webhook/1.0")

	resp, err := s.client.Do(req)
	duration := int(time.Since(start).Milliseconds())
	if err != nil {
		return 0, "", duration, fmt.Errorf("http post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(bodyBytes), duration, nil
}

// validateWebhookURL refuses a webhook URL that is visibly wrong at write
// time: wrong scheme, a literal non-public IP, localhost, a numeric host that a
// libc resolver would read as an IP, or a name that resolves to a non-public
// address. It uses the same predicate as the delivery dial guard
// (isPubliclyRoutable).
//
// This is a courtesy to the person configuring the webhook (fast, readable
// error), not the security boundary: the answer for a name can change after
// this check. The boundary is newWebhookHTTPClient.
func validateWebhookURL(rawURL string) error {
	fail := func(msg string) error {
		return apierror.ValidationError(map[string]string{"url": msg})
	}
	if strings.TrimSpace(rawURL) == "" {
		return fail("url is required")
	}
	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil {
		return fail("url is not a valid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fail("url must use http or https scheme")
	}

	hostname := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if hostname == "" {
		return fail("url must have a host")
	}
	const privateMsg = "url must not point to a private or internal address"
	if ip := net.ParseIP(hostname); ip != nil {
		if !isPubliclyRoutable(ip) {
			return fail(privateMsg)
		}
		return nil
	}
	// 2130706433, 0x7f000001, 127.1: not canonical IPs, so ParseIP says no, yet
	// a libc resolver reads each as 127.0.0.1. No real DNS name ends in a
	// numeric label, so refuse the whole shape.
	if isNumericHostLabel(hostname[strings.LastIndex(hostname, ".")+1:]) {
		return fail("url host must be a DNS name or a canonical IP address")
	}
	if hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") {
		return fail(privateMsg)
	}

	addrs, err := net.LookupHost(hostname)
	if err != nil {
		return fail("url hostname could not be resolved")
	}
	for _, addr := range addrs {
		if ip := net.ParseIP(addr); ip != nil && !isPubliclyRoutable(ip) {
			return fail(privateMsg)
		}
	}
	return nil
}

// generateSecret generates a random 32-byte hex-encoded secret.
func generateSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Ensure webhookService satisfies the WebhookService interface.
var _ WebhookService = (*webhookService)(nil)
