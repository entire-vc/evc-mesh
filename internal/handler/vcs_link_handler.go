package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/redis/go-redis/v9"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/service"
	"github.com/entire-vc/evc-mesh/pkg/actorctx"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// webhookDeliveryTTL is how long X-GitHub-Delivery keys are kept in the
// dedup store. GitHub retries failed deliveries for up to ~24h, so a week is
// a comfortable margin to absorb every retry without remembering forever.
const webhookDeliveryTTL = 7 * 24 * time.Hour

// Bounded retry for releasing a dedup claim after a failed delivery.
const webhookReleaseAttempts = 3

var webhookReleaseBackoff = 100 * time.Millisecond

// WebhookDedupStore is the minimum surface the GitHub webhook handler needs
// from a dedup backend. Implemented by Redis in prod and by an in-memory
// map in tests.
type WebhookDedupStore interface {
	// Claim records the delivery_id as seen. Returns true if this call was
	// the first to record it (i.e. the request is fresh and should be
	// processed), false if a previous call already recorded it (duplicate).
	Claim(ctx context.Context, deliveryID string) (bool, error)
	// Release undoes a Claim whose delivery was NOT processed, so the
	// provider's redelivery of the same X-GitHub-Delivery (a resend keeps the
	// id) is processed instead of being swallowed as a duplicate. Required,
	// not optional: a store that cannot release loses the retried event.
	Release(ctx context.Context, deliveryID string) error
}

// redisWebhookDedupStore is a Redis-backed WebhookDedupStore.
type redisWebhookDedupStore struct {
	rdb *redis.Client
}

// NewRedisWebhookDedupStore wraps a Redis client as a WebhookDedupStore.
func NewRedisWebhookDedupStore(rdb *redis.Client) WebhookDedupStore {
	return &redisWebhookDedupStore{rdb: rdb}
}

// Claim uses SET ... NX ... EX to record the delivery key with a TTL.
// Returns true if the key was newly set (fresh delivery), false if it was
// already present (duplicate). The `SET ... NX` modifier is the modern
// equivalent of the deprecated SETNX command.
func (s *redisWebhookDedupStore) Claim(ctx context.Context, deliveryID string) (bool, error) {
	if s.rdb == nil {
		return true, nil
	}
	key := githubDeliveryKey(deliveryID)
	res, err := s.rdb.SetArgs(ctx, key, "1", redis.SetArgs{Mode: "NX", TTL: webhookDeliveryTTL}).Result()
	if err != nil {
		// redis.Nil here means NX rejected the set — duplicate, not a real error.
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		return false, err
	}
	// SetArgs returns "OK" on success.
	return res == "OK", nil
}

// Release deletes the delivery key so a redelivery is treated as fresh.
func (s *redisWebhookDedupStore) Release(ctx context.Context, deliveryID string) error {
	if s.rdb == nil {
		return nil
	}
	return s.rdb.Del(ctx, githubDeliveryKey(deliveryID)).Err()
}

func githubDeliveryKey(deliveryID string) string {
	return "mesh:webhook:gh:delivery:" + deliveryID
}

// webhookRetryable reports whether a webhook service error is worth a
// provider redelivery. Infrastructure failures (DB down, a timeout, a CAS
// race lost to a concurrent writer) are: the same payload can succeed later,
// so we answer 5xx and the delivery is retried instead of being lost — a
// 200 here is how a GitLab "closed" MR left its link open forever.
//
// A refusal is not: a 4xx apierror (e.g. an identity Conflict on Upsert) or
// one of MoveTask's policy gates (human gate, evidence/DoD gates, workflow
// rules...) fails identically on every redelivery. Answering those with 5xx
// would only burn the provider's failure budget — GitLab auto-disables a
// hook after repeated consecutive failures, which would silently drop every
// LATER delivery for every project on that hook. Those keep today's
// 200 "error_logged".
func webhookRetryable(err error) bool {
	var apiErr *apierror.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode() >= http.StatusInternalServerError
	}
	var (
		humanGate    *service.HumanGateFrozenError
		doneEvidence *service.DoneEvidenceError
		review       *service.ReviewEvidenceError
		dodGate      *service.DodGateBlockedError
		rules        *service.RuleViolationError
		parkAlarm    *service.ParkAlarmError
		triage       *service.TriageEntryError
		shipped      *service.TaskShippedError
		pinned       *service.AssignmentPinnedError
	)
	switch {
	case errors.As(err, &humanGate), errors.As(err, &doneEvidence), errors.As(err, &review),
		errors.As(err, &dodGate), errors.As(err, &rules), errors.As(err, &parkAlarm),
		errors.As(err, &triage), errors.As(err, &shipped), errors.As(err, &pinned):
		return false
	}
	return true
}

// webhookServiceErrorResponse answers a failed PR/MR handle: 503 with
// retry=true when a redelivery can succeed, otherwise the historical 200
// "error_logged" (see webhookRetryable).
func webhookServiceErrorResponse(c echo.Context, err error) error {
	if webhookRetryable(err) {
		return c.JSON(http.StatusServiceUnavailable, map[string]any{"status": "error", "retry": true})
	}
	return c.JSON(http.StatusOK, map[string]any{"status": "error_logged", "retry": false})
}

// VCSLinkHandler handles HTTP requests for VCS link management.
type VCSLinkHandler struct {
	vcsService          service.VCSLinkService
	githubWebhookSecret string                          // legacy static HMAC-SHA256 secret; used only when vcsIntegrations is nil. Empty disables validation.
	gitlabWebhookSecret string                          // legacy static shared token; used only when vcsIntegrations is nil. Empty disables validation.
	vcsIntegrations     *service.VCSIntegrationResolver // resolves secrets fresh on every request (§C1/§C2) — see WithVCSIntegrationResolver
	dedup               WebhookDedupStore
}

// VCSLinkHandlerOption configures optional dependencies on VCSLinkHandler.
type VCSLinkHandlerOption func(*VCSLinkHandler)

// WithGitHubWebhookSecret enables HMAC validation against the given secret.
func WithGitHubWebhookSecret(secret string) VCSLinkHandlerOption {
	return func(h *VCSLinkHandler) { h.githubWebhookSecret = secret }
}

// WithGitLabWebhookSecret enables X-Gitlab-Token validation against the
// given secret. Unlike GitHub's HMAC-signed body, GitLab webhooks carry the
// shared secret verbatim in a header — validation is a direct (constant-
// time) compare, not a signature check.
func WithGitLabWebhookSecret(secret string) VCSLinkHandlerOption {
	return func(h *VCSLinkHandler) { h.gitlabWebhookSecret = secret }
}

// WithWebhookDedupStore wires the dedup store used to drop duplicate
// X-GitHub-Delivery values before any HMAC or JSON work happens.
func WithWebhookDedupStore(store WebhookDedupStore) VCSLinkHandlerOption {
	return func(h *VCSLinkHandler) { h.dedup = store }
}

// WithVCSIntegrationResolver switches webhook secret validation from the
// static WithGitHubWebhookSecret/WithGitLabWebhookSecret values (resolved
// once, at process start) to a fresh per-request lookup against the
// workspace integration store, falling back to env exactly as those static
// options did (§C1/§C2 of specsintegration-provider-contract).
// Takes priority over the static options when both are set. Unlike the
// static path — where an empty secret means "validation off" — once this
// resolver is wired, resolving NO secret at all (neither any active
// workspace row nor env) means the provider is DISABLED and the request is
// refused with a named reason, not silently accepted. See
// VCSIntegrationResolver's doc comment for why the webhook path validates
// against every active workspace's secret rather than one workspace's.
func WithVCSIntegrationResolver(r *service.VCSIntegrationResolver) VCSLinkHandlerOption {
	return func(h *VCSLinkHandler) { h.vcsIntegrations = r }
}

// githubWebhookSecrets returns the set of secrets that should currently
// validate an inbound GitHub webhook, and whether validation is mandatory
// at all. When vcsIntegrations is wired, validation is ALWAYS mandatory —
// an empty secret set means the provider is disabled and the caller must
// refuse, never fall through to "no secret = allow". When vcsIntegrations
// is nil, this reproduces the earlier static behavior exactly:
// validation is mandatory only when a secret was configured at
// construction.
// Both return service.WebhookSecret rather than a bare string so the caller
// can find out WHICH workspace the secret that actually matched belongs to
// (see WebhookSecret's doc comment) — a bare string threw that
// away and let a validated request touch any workspace's tasks, not just
// its own. The legacy static-secret path (h.githubWebhookSecret /
// h.gitlabWebhookSecret, used when vcsIntegrations is nil) has no workspace
// concept at all, so it reports uuid.Nil — the same unscoped behavior as
// the dynamic resolver's env fallback.
func (h *VCSLinkHandler) githubWebhookSecrets(ctx context.Context) (secrets []service.WebhookSecret, required bool) {
	if h.vcsIntegrations != nil {
		secrets, _ := h.vcsIntegrations.GitHubWebhookSecrets(ctx)
		return secrets, true
	}
	if h.githubWebhookSecret != "" {
		return []service.WebhookSecret{{Secret: h.githubWebhookSecret, WorkspaceID: uuid.Nil}}, true
	}
	return nil, false
}

// gitlabWebhookSecrets is githubWebhookSecrets's GitLab counterpart.
func (h *VCSLinkHandler) gitlabWebhookSecrets(ctx context.Context) (secrets []service.WebhookSecret, required bool) {
	if h.vcsIntegrations != nil {
		secrets, _ := h.vcsIntegrations.GitLabWebhookSecrets(ctx)
		return secrets, true
	}
	if h.gitlabWebhookSecret != "" {
		return []service.WebhookSecret{{Secret: h.gitlabWebhookSecret, WorkspaceID: uuid.Nil}}, true
	}
	return nil, false
}

// NewVCSLinkHandler creates a new VCSLinkHandler.
func NewVCSLinkHandler(svc service.VCSLinkService, opts ...VCSLinkHandlerOption) *VCSLinkHandler {
	h := &VCSLinkHandler{vcsService: svc}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// NewVCSLinkHandlerWithSecret is preserved for backward compatibility with the
// existing main.go wiring. Prefer NewVCSLinkHandler(svc, WithGitHubWebhookSecret(...)).
func NewVCSLinkHandlerWithSecret(svc service.VCSLinkService, githubWebhookSecret string) *VCSLinkHandler {
	return NewVCSLinkHandler(svc, WithGitHubWebhookSecret(githubWebhookSecret))
}

// createVCSLinkRequest is the JSON body for creating a VCS link.
type createVCSLinkRequest struct {
	Provider   string `json:"provider"`
	LinkType   string `json:"link_type"`
	ExternalID string `json:"external_id"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	Status     string `json:"status"`
}

// Create handles POST /tasks/:task_id/vcs-links
func (h *VCSLinkHandler) Create(c echo.Context) error {
	taskID, err := uuid.Parse(c.Param("task_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}

	replay := func(raw json.RawMessage) error {
		var result domain.VCSLinkWriteResult
		if decodeErr := json.Unmarshal(raw, &result); decodeErr != nil {
			return handleError(c, decodeErr)
		}
		return c.JSON(vcsLinkWriteStatus(result.Created), result.Link)
	}
	if done, answer := replayWritten(c, domain.IdemRouteVCSLinkCreate, taskID, replay); done {
		return answer
	}
	fence, err := checkoutBoundFenceFromRequest(c, taskID)
	if err != nil {
		return handleError(c, err)
	}
	var req createVCSLinkRequest
	if err = c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid request body"))
	}

	if req.URL == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("url is required"))
	}
	if req.LinkType == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("link_type is required"))
	}
	if req.ExternalID == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("external_id is required"))
	}

	provider := domain.VCSProvider(req.Provider)
	if provider == "" {
		provider = domain.VCSProviderGitHub
	}

	// Validate provider.
	switch provider {
	case domain.VCSProviderGitHub, domain.VCSProviderGitLab:
	default:
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("unsupported provider: "+string(provider)))
	}

	// Validate link_type. Accepts the alias "pull_request" and any casing;
	// only the canonical value reaches the store.
	linkType, ok := domain.ParseVCSLinkType(req.LinkType)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(
			"unsupported link_type "+strconv.Quote(req.LinkType)+
				": expected one of "+strings.Join(domain.VCSLinkTypeNames, ", ")))
	}

	// Validate status the same way as link_type: empty means "let the
	// service pick a default", anything else must be a known value. Without
	// this, a typo (or a stale caller sending the pre-alias "pull_request"
	// spelling into the wrong field) would silently store an unrecognised
	// status string that the done-evidence gate's Status != merged check
	// then treats as indistinguishable from "open" — no error, wrong state.
	linkStatus, ok := domain.ParseVCSLinkStatus(req.Status)
	if !ok {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(
			"unsupported status "+strconv.Quote(req.Status)+
				": expected one of "+strings.Join(domain.VCSLinkStatusNames, ", ")))
	}

	input := domain.CreateVCSLinkInput{
		TaskID:     taskID,
		Provider:   provider,
		LinkType:   linkType,
		ExternalID: req.ExternalID,
		URL:        req.URL,
		Title:      req.Title,
		Status:     linkStatus,
		Fence:      fence,
		Receipt:    idemReceipt(c, domain.IdemRouteVCSLinkCreate, taskID),
	}

	link, created, err := h.vcsService.Create(c.Request().Context(), input)
	if err != nil {
		if done, answer := replayAfterRefusal(c, err, domain.IdemRouteVCSLinkCreate, taskID, replay); done {
			return answer
		}
		return handleError(c, err)
	}
	return c.JSON(vcsLinkWriteStatus(created), link)
}

func vcsLinkWriteStatus(created bool) int {
	// The upsert path (explicit status on an existing link) updates a row
	// rather than creating one — 201 there would claim a fresh row exists
	// when it doesn't, reading as a duplicate to any caller that trusts the
	// echo instead of re-fetching.
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// PatchMetadata handles PATCH /tasks/:task_id/vcs-links/:link_id/metadata.
// Body: any of ship_sha, implementation_sha, merged_sha (40 hex lowercase),
// ci_verdict, deployed, acceptance (objects), role ("review" only: the link is
// the subject of a review card and no longer holds it out of done). Merges key
// by key into the link's metadata; responds with the updated link.
func (h *VCSLinkHandler) PatchMetadata(c echo.Context) error {
	taskID, err := uuid.Parse(c.Param("task_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}
	linkID, err := uuid.Parse(c.Param("link_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid link_id"))
	}

	var patch map[string]any
	if err = json.NewDecoder(c.Request().Body).Decode(&patch); err != nil || patch == nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("body must be a JSON object"))
	}

	link, err := h.vcsService.PatchMetadata(c.Request().Context(), taskID, linkID, patch)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, link)
}

// RecordDeployment handles POST /tasks/:task_id/vcs-links/:link_id/deployment.
// Body: {"sha": "<40 hex lowercase>", "env": "prod"}. "production" is accepted
// and stored as "prod" (the response shows the stored value). Marks the link
// deployed from now (deployed_at); reporting the same sha and env again keeps
// the first deployed_at. It writes the same metadata.deployed that PATCH
// .../metadata does, so there is one record of a deploy, and responds with the
// updated link (deployed_sha, deployed_env, deployed_at included).
func (h *VCSLinkHandler) RecordDeployment(c echo.Context) error {
	taskID, err := uuid.Parse(c.Param("task_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}
	linkID, err := uuid.Parse(c.Param("link_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid link_id"))
	}
	var req struct {
		SHA string `json:"sha"`
		Env string `json:"env"`
	}
	if err = json.NewDecoder(c.Request().Body).Decode(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("body must be a JSON object"))
	}
	if strings.TrimSpace(req.SHA) == "" || strings.TrimSpace(req.Env) == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("sha and env are required"))
	}
	link, err := h.vcsService.PatchMetadata(c.Request().Context(), taskID, linkID, map[string]any{
		domain.VCSLinkMetaDeployed: map[string]any{"sha": strings.TrimSpace(req.SHA), "environment": strings.TrimSpace(req.Env)},
	})
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, link)
}

// Sync handles POST /tasks/:task_id/vcs-links/:link_id/sync. It re-reads the
// GitLab MR the link names and stores the merged MR's HEAD and head pipeline,
// for a link added after the merge that no webhook will reach. Responds with
// {link, changed, reason}; a link that is not on this task is 404.
func (h *VCSLinkHandler) Sync(c echo.Context) error {
	taskID, err := uuid.Parse(c.Param("task_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}
	linkID, err := uuid.Parse(c.Param("link_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid link_id"))
	}
	res, err := h.vcsService.SyncLink(c.Request().Context(), taskID, linkID)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// PatchShipSHAByURL handles PATCH /vcs-links/ship-sha.
// Body: {"url":"<MR/PR url>","ship_sha":"<40 hex lowercase>"}. For callers
// that know the MR but not the card (MR text carries no card id).
func (h *VCSLinkHandler) PatchShipSHAByURL(c echo.Context) error {
	wsID, err := mw.GetWorkspaceID(c)
	if err != nil {
		return c.JSON(http.StatusForbidden, apierror.Forbidden("workspace access denied"))
	}
	var req struct {
		URL     string `json:"url"`
		ShipSHA string `json:"ship_sha"`
	}
	if err = json.NewDecoder(c.Request().Body).Decode(&req); err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("body must be a JSON object"))
	}
	// One URL can be attached to several projects. Only stamp links on
	// writable tasks; retain a viewer denial when no writable link matched.
	var writeDenied *apierror.Error
	matchedWritable := false
	mayWrite := func(taskID uuid.UUID) bool {
		denied := mw.CheckTaskWrite(c, taskID, apierror.NotFound("Task"))
		if denied == nil {
			matchedWritable = true
			return true
		}
		if denied.Code == http.StatusForbidden {
			writeDenied = denied
		}
		return false
	}
	links, err := h.vcsService.PatchShipSHAByURL(c.Request().Context(), wsID, req.URL, req.ShipSHA, mayWrite)
	if err != nil {
		var apiErr *apierror.Error
		if !matchedWritable && writeDenied != nil && errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
			return c.JSON(writeDenied.Code, writeDenied)
		}
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"vcs_links": links})
}

// List handles GET /tasks/:task_id/vcs-links
func (h *VCSLinkHandler) List(c echo.Context) error {
	taskID, err := uuid.Parse(c.Param("task_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid task_id"))
	}

	links, err := h.vcsService.ListByTask(c.Request().Context(), taskID)
	if err != nil {
		return handleError(c, err)
	}

	if links == nil {
		links = []domain.VCSLink{}
	}

	return c.JSON(http.StatusOK, map[string]any{
		"vcs_links": links,
		"count":     len(links),
	})
}

// Delete handles DELETE /vcs-links/:link_id
func (h *VCSLinkHandler) Delete(c echo.Context) error {
	linkID, err := uuid.Parse(c.Param("link_id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid link_id"))
	}

	if err := h.vcsService.Delete(c.Request().Context(), linkID); err != nil {
		return handleError(c, err)
	}

	return c.NoContent(http.StatusNoContent)
}

// GitHubWebhookPayload holds the fields we care about from a GitHub webhook event.
type GitHubWebhookPayload struct {
	Action      string            `json:"action"`
	PullRequest *gitHubPRPayload  `json:"pull_request"`
	HeadCommit  *gitHubCommitInfo `json:"head_commit"`
	Repository  gitHubRepoPayload `json:"repository"`
	Ref         string            `json:"ref"` // push events: refs/heads/branch-name
}

type gitHubPRPayload struct {
	Number         int              `json:"number"`
	Title          string           `json:"title"`
	Body           string           `json:"body"`
	HTMLURL        string           `json:"html_url"`
	State          string           `json:"state"`
	Merged         bool             `json:"merged"`
	MergedAt       string           `json:"merged_at"`
	MergeCommitSHA string           `json:"merge_commit_sha"`
	Head           gitHubRefPayload `json:"head"`
}

// gitHubRefPayload carries the source branch of a pull request. Worth parsing
// because a branch cut from a task usually carries its id even when the author
// wrote nothing task-shaped in the title or body.
type gitHubRefPayload struct {
	Ref string `json:"ref"`
}

type gitHubCommitInfo struct {
	ID      string `json:"id"`
	Message string `json:"message"`
	URL     string `json:"url"`
}

type gitHubRepoPayload struct {
	FullName string `json:"full_name"`
	HTMLURL  string `json:"html_url"`
}

// GitHubWebhook handles POST /webhooks/github and the canonical alias
// POST /api/v1/integrations/github/webhook. It receives GitHub webhook
// events, deduplicates by X-GitHub-Delivery, validates the HMAC-SHA256
// signature when a secret is configured, and for pull_request events
// delegates to the service orchestrator (which manages link upsert + task
// transition policy). For push events it preserves the existing
// commit-linking behaviour.
func (h *VCSLinkHandler) GitHubWebhook(c echo.Context) error {
	event := c.Request().Header.Get("X-GitHub-Event")
	if event == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("missing X-GitHub-Event header"))
	}

	deliveryID := c.Request().Header.Get("X-GitHub-Delivery")
	if deliveryID == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("missing X-GitHub-Delivery header"))
	}

	// Dedup before HMAC: GitHub retries failed deliveries (incl. 5xx) and
	// guarantees X-GitHub-Delivery is unique per delivery attempt. Short-
	// circuiting here means a flapping handler can't accidentally apply the
	// same transition twice.
	if h.dedup != nil {
		fresh, err := h.dedup.Claim(c.Request().Context(), deliveryID)
		if err != nil {
			// On dedup-store failure, fall through (better to risk a duplicate
			// than to refuse all webhooks when Redis is down). Log via Echo.
			c.Logger().Errorf("webhook dedup claim error delivery=%s: %v", deliveryID, err)
		} else if !fresh {
			return c.JSON(http.StatusOK, map[string]string{"status": "duplicate"})
		}
	}

	// Read the raw body so we can (a) verify the HMAC signature and (b) decode JSON.
	rawBody, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("failed to read request body"))
	}

	// Validate HMAC-SHA256 signature. secrets is every value currently
	// allowed to sign a delivery (§C1: resolved fresh on every request, not
	// cached from process start); required tells us whether "no secret
	// resolved" means "validation is off" (legacy static path, no
	// vcsIntegrations wired) or "the provider is disabled" (dynamic path —
	// see githubWebhookSecrets's doc comment).
	secrets, required := h.githubWebhookSecrets(c.Request().Context())
	// matchedWorkspaceID is the workspace whose secret actually validated
	// this delivery — uuid.Nil (its zero value) when validation is off
	// entirely (required==false) or the matching secret was the unscoped
	// env fallback. Threaded into GitHubWebhookEvent/ResolveTaskRef below so
	// task-ref resolution can't touch a task outside this workspace.
	var matchedWorkspaceID uuid.UUID
	if required {
		if len(secrets) == 0 {
			return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("github integration is disabled: no active workspace webhook secret and no MESH_GITHUB_WEBHOOK_SECRET fallback configured"))
		}
		sig := c.Request().Header.Get("X-Hub-Signature-256")
		if sig == "" {
			return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("missing X-Hub-Signature-256 header"))
		}
		matched := false
		for _, s := range secrets {
			if verifyGitHubSignature(rawBody, sig, s.Secret) {
				matched = true
				matchedWorkspaceID = s.WorkspaceID
				break
			}
		}
		if !matched {
			return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("invalid webhook signature"))
		}
	}

	var payload GitHubWebhookPayload
	if jsonErr := decodeJSON(rawBody, &payload); jsonErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid payload"))
	}

	ctx := c.Request().Context()

	switch event {
	case "pull_request":
		if payload.PullRequest == nil {
			return c.JSON(http.StatusOK, map[string]string{"status": "ignored"})
		}
		pr := payload.PullRequest
		ev := service.GitHubWebhookEvent{
			Action:      payload.Action,
			PRNumber:    pr.Number,
			PRTitle:     pr.Title,
			PRBody:      pr.Body,
			PRHTMLURL:   pr.HTMLURL,
			PRState:     pr.State,
			PRMerged:    pr.Merged,
			PRMergedAt:  githubMergedAt(pr),
			MergeSHA:    pr.MergeCommitSHA,
			PRBranch:    pr.Head.Ref,
			Repository:  payload.Repository.FullName,
			WorkspaceID: matchedWorkspaceID,
		}
		result, herr := h.vcsService.HandleGitHubPullRequestEvent(webhookActorCtx(ctx, required), ev)
		if herr != nil {
			c.Logger().Errorf("github webhook: pull_request handler delivery=%s: %v", deliveryID, herr)
			if webhookRetryable(herr) {
				// The claim above was taken BEFORE processing; left in place,
				// the redelivery (same X-GitHub-Delivery) would be answered
				// "duplicate" and the event lost exactly as before. Released
				// BEFORE the 503 is written so a fast redelivery cannot race it.
				h.releaseDelivery(c, deliveryID)
			}
			return webhookServiceErrorResponse(c, herr)
		}
		return c.JSON(http.StatusOK, map[string]any{
			"status":       "ok",
			"task_id":      result.TaskID,
			"transitioned": result.Transitioned,
			"reason":       result.Reason,
			"old_status":   result.OldStatus,
			"new_status":   result.NewStatus,
			"links_synced": result.LinksSynced,
		})

	case "push":
		if payload.HeadCommit == nil {
			return c.JSON(http.StatusOK, map[string]string{"status": "ignored"})
		}
		commit := payload.HeadCommit
		// Same recognition as the pull_request path: a commit message carries
		// "Refs #<short id>" far more often than MESH-<uuid>, and the branch
		// (payload.Ref, e.g. refs/heads/liam/<id>-slug) is another free signal.
		taskID, matched := h.vcsService.ResolveTaskRef(ctx, matchedWorkspaceID,
			service.TaskRefSource{Name: "body", Text: commit.Message},
			service.TaskRefSource{Name: "branch", Text: strings.TrimPrefix(payload.Ref, "refs/heads/")},
		)
		if taskID == uuid.Nil {
			// firstLine is bounded only by the next newline, so a long
			// single-line commit message would land in the journal whole.
			c.Logger().Infof("github webhook: push %s no_task_ref: commit=%s msg=%q ref=%q",
				payload.Repository.FullName, shortCommitSHA(commit.ID),
				service.TruncateForLog(commit.Message, 160), payload.Ref)
			return c.JSON(http.StatusOK, map[string]string{"status": "no_task_ref"})
		}
		c.Logger().Infof("github webhook: push %s resolved task=%s via=%s",
			payload.Repository.FullName, taskID, matched.Kind)
		input := domain.CreateVCSLinkInput{
			TaskID:     taskID,
			Provider:   domain.VCSProviderGitHub,
			LinkType:   domain.VCSLinkTypeCommit,
			ExternalID: commit.ID,
			URL:        commit.URL,
			Title:      firstLine(commit.Message),
		}
		if _, _, err := h.vcsService.Create(ctx, input); err != nil {
			c.Logger().Errorf("github webhook: create vcs link: %v", err)
		}
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// githubMergedAt is the PR's merge time from the payload, nil unless GitHub
// says the PR is merged and the timestamp parses.
func githubMergedAt(pr *gitHubPRPayload) *time.Time {
	if pr == nil || !pr.Merged {
		return nil
	}
	return domain.ParseVCSProviderTime(pr.MergedAt)
}

// releaseDelivery undoes the dedup Claim for a delivery that failed
// retryably. Best effort: a Release error only means the redelivery will be
// seen as a duplicate — logged so it is visible.
func (h *VCSLinkHandler) releaseDelivery(c echo.Context, deliveryID string) {
	if h.dedup == nil {
		return
	}
	// A claim that outlives a failed delivery turns the provider's redelivery
	// into a silent "duplicate", so a transient Release failure is retried a
	// few times before giving up. If every attempt fails (Redis hard down) the
	// claim stays until its TTL: logged loudly, and the 503 still tells the
	// provider the delivery failed so the failure is visible and resendable.
	var err error
	for attempt := 0; attempt < webhookReleaseAttempts; attempt++ {
		if err = h.dedup.Release(c.Request().Context(), deliveryID); err == nil {
			return
		}
		c.Logger().Warnf("github webhook: release dedup claim delivery=%s attempt %d/%d: %v", deliveryID, attempt+1, webhookReleaseAttempts, err)
		time.Sleep(webhookReleaseBackoff)
	}
	c.Logger().Errorf("github webhook: release dedup claim delivery=%s failed after %d attempts, redelivery will be dropped as duplicate until the claim expires: %v", deliveryID, webhookReleaseAttempts, err)
}

// GitLabWebhookPayload holds the fields we care about from a GitLab
// "Merge Request Hook" webhook event. GitLab's payload shape differs from
// GitHub's (object_attributes nesting, path_with_namespace instead of
// full_name, iid instead of a global number) — kept as its own struct
// rather than shoehorned into GitHubWebhookPayload.
type GitLabWebhookPayload struct {
	ObjectKind       string               `json:"object_kind"`
	Project          gitLabProjectPayload `json:"project"`
	ObjectAttributes *gitLabMRAttrPayload `json:"object_attributes"`
	User             gitLabUserRefPayload `json:"user"`
}

type gitLabProjectPayload struct {
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
}

// gitLabUserRefPayload is unused today (no field of GitLabWebhookEvent reads
// it) but decoded for parity with the payload GitLab actually sends, should
// a future change need "who triggered this" (e.g. for the auto-comment).
type gitLabUserRefPayload struct {
	Username string `json:"username"`
}

type gitLabMRAttrPayload struct {
	IID            int    `json:"iid"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	State          string `json:"state"` // "opened" | "closed" | "merged" | "locked"
	Action         string `json:"action"`
	SourceBranch   string `json:"source_branch"`
	URL            string `json:"url"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	LastCommit     struct {
		ID string `json:"id"`
	} `json:"last_commit"`
}

// GitLabWebhook handles POST /webhooks/gitlab. It receives GitLab webhook
// events, validates the X-Gitlab-Token shared secret when configured, and
// for "Merge Request Hook" events delegates to the service orchestrator
// (which manages link upsert + task transition policy) — mirrors
// GitHubWebhook's structure, adapted to GitLab's auth model (a shared
// secret sent verbatim, not an HMAC signature over the body) and payload
// shape. Any other event type (Push Hook, Note Hook, Pipeline Hook, ...) is
// accepted and ignored, same policy as GitHubWebhook's default case.
func (h *VCSLinkHandler) GitLabWebhook(c echo.Context) error {
	event := c.Request().Header.Get("X-Gitlab-Event")
	if event == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("missing X-Gitlab-Event header"))
	}

	// GitLab authenticates webhooks with a shared secret sent verbatim in
	// X-Gitlab-Token — a direct (constant-time) compare against the
	// configured secret, unlike GitHub's HMAC-SHA256 signature over the
	// body. No body bytes are needed to validate it, so this can happen
	// before reading the body at all. secrets/required follow the same
	// §C1/§C2 contract as GitHubWebhook above — see gitlabWebhookSecrets's
	// doc comment.
	secrets, required := h.gitlabWebhookSecrets(c.Request().Context())
	// See the identical comment in GitHubWebhook: this is the workspace
	// whose secret actually matched, threaded into GitLabWebhookEvent below
	// so task-ref resolution is scoped to it.
	var matchedWorkspaceID uuid.UUID
	if required {
		if len(secrets) == 0 {
			return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("gitlab integration is disabled: no active workspace webhook secret and no MESH_GITLAB_WEBHOOK_SECRET fallback configured"))
		}
		token := c.Request().Header.Get("X-Gitlab-Token")
		if token == "" {
			return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("missing X-Gitlab-Token header"))
		}
		matched := false
		for _, s := range secrets {
			if subtle.ConstantTimeCompare([]byte(token), []byte(s.Secret)) == 1 {
				matched = true
				matchedWorkspaceID = s.WorkspaceID
				break
			}
		}
		if !matched {
			return c.JSON(http.StatusUnauthorized, apierror.Unauthorized("invalid webhook token"))
		}
	}

	if event == "Pipeline Hook" {
		return h.gitlabPipelineHook(c, matchedWorkspaceID)
	}
	if event != "Merge Request Hook" {
		return c.JSON(http.StatusOK, map[string]string{"status": "ignored"})
	}

	rawBody, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("failed to read request body"))
	}

	var payload GitLabWebhookPayload
	if jsonErr := decodeJSON(rawBody, &payload); jsonErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid payload"))
	}
	if payload.ObjectAttributes == nil {
		return c.JSON(http.StatusOK, map[string]string{"status": "ignored"})
	}

	attrs := payload.ObjectAttributes
	ev := service.GitLabWebhookEvent{
		Action:      attrs.Action,
		MRIID:       attrs.IID,
		MRTitle:     attrs.Title,
		MRBody:      attrs.Description,
		MRURL:       attrs.URL,
		MRState:     attrs.State,
		MergeSHA:    attrs.MergeCommitSHA,
		HeadSHA:     attrs.LastCommit.ID,
		MRBranch:    attrs.SourceBranch,
		ProjectPath: payload.Project.PathWithNamespace,
		WorkspaceID: matchedWorkspaceID,
	}
	result, herr := h.vcsService.HandleGitLabMergeRequestEvent(webhookActorCtx(c.Request().Context(), required), ev)
	if herr != nil {
		c.Logger().Errorf("gitlab webhook: merge_request handler mr=%s!%d: %v", ev.ProjectPath, ev.MRIID, herr)
		return webhookServiceErrorResponse(c, herr)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"status":       "ok",
		"task_id":      result.TaskID,
		"transitioned": result.Transitioned,
		"reason":       result.Reason,
		"old_status":   result.OldStatus,
		"new_status":   result.NewStatus,
		"links_synced": result.LinksSynced,
	})
}

// gitLabPipelinePayload is the part of a "Pipeline Hook" body we read.
type gitLabPipelinePayload struct {
	Project          gitLabProjectPayload `json:"project"`
	ObjectAttributes *struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
		SHA    string `json:"sha"`
	} `json:"object_attributes"`
	MergeRequest *struct {
		IID int    `json:"iid"`
		URL string `json:"url"`
	} `json:"merge_request"`
}

// gitlabPipelineHook stores the pipeline state on the MR's links. A pipeline
// with no merge request (a plain branch or tag pipeline) is acknowledged and
// ignored, like any other event Mesh does not act on.
func (h *VCSLinkHandler) gitlabPipelineHook(c echo.Context, workspaceID uuid.UUID) error {
	rawBody, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("failed to read request body"))
	}
	var payload gitLabPipelinePayload
	if jsonErr := decodeJSON(rawBody, &payload); jsonErr != nil {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("invalid payload"))
	}
	if payload.ObjectAttributes == nil || payload.MergeRequest == nil {
		return c.JSON(http.StatusOK, map[string]string{"status": "ignored"})
	}
	res, herr := h.vcsService.HandleGitLabPipelineEvent(c.Request().Context(), service.GitLabPipelineEvent{
		PipelineID:  payload.ObjectAttributes.ID,
		Status:      payload.ObjectAttributes.Status,
		SHA:         payload.ObjectAttributes.SHA,
		MRIID:       payload.MergeRequest.IID,
		MRURL:       payload.MergeRequest.URL,
		ProjectPath: payload.Project.PathWithNamespace,
		WorkspaceID: workspaceID,
	})
	if herr != nil {
		c.Logger().Errorf("gitlab webhook: pipeline handler mr=%s!%d: %v", payload.Project.PathWithNamespace, payload.MergeRequest.IID, herr)
		return webhookServiceErrorResponse(c, herr)
	}
	return c.JSON(http.StatusOK, map[string]any{"status": "ok", "updated": res.Updated, "reason": res.Reason})
}

// verifyGitHubSignature validates the X-Hub-Signature-256 header value against the
// HMAC-SHA256 of body using secret. The header format is "sha256=<hex>".
// Uses constant-time comparison to prevent timing attacks.
func verifyGitHubSignature(body []byte, sigHeader, secret string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(sigHeader, prefix) {
		return false
	}
	hexSig := sigHeader[len(prefix):]
	gotSig, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := mac.Sum(nil)
	return subtle.ConstantTimeCompare(gotSig, expected) == 1
}

// decodeJSON unmarshals JSON bytes into v.
func decodeJSON(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// shortCommitSHA abbreviates a commit id for a log line.
func shortCommitSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx != -1 {
		return s[:idx]
	}
	return s
}

// webhookActorCtx marks a webhook delivery as made by the system, so the
// auto-transitions it triggers reach the transition gate with a real actor
// instead of actor_type "". Only a delivery whose signature/token was verified
// qualifies: when validation is off (required == false) the request is
// unauthenticated and keeps the empty actor, so it cannot ride the system
// exemption past workflow restrictions.
func webhookActorCtx(ctx context.Context, verified bool) context.Context {
	if !verified {
		return ctx
	}
	return actorctx.WithActor(ctx, uuid.Nil, domain.ActorTypeSystem)
}
