// Package gitlab is a deliberately narrow GitLab REST API v4 client. It
// exists for exactly one call — "is this MR actually merged right now" —
// used by the done-evidence gate (internal/service/task_service.go) to
// verify a linked GitLab merge request's live state instead of trusting
// whatever status Mesh cached the last time a webhook happened to arrive.
// Mirrors internal/integration/github/client.go; the two providers diverge
// only where GitLab's API actually differs (self-hosted base URL instead of
// a fixed host, PRIVATE-TOKEN auth instead of Bearer, "/-/merge_requests/"
// URL grammar, and a numeric project-scoped iid instead of a global number).
package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	urlpkg "net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/netutil"
)

// MergeRequestState is the live state of a merge request as reported by the
// GitLab REST API — distinct from domain.VCSLinkStatus, which is whatever
// Mesh has cached in vcs_links.status and may be stale.
type MergeRequestState struct {
	// Merged is true only once the MR has actually been merged. GitLab's
	// `state` field has a dedicated "merged" value (unlike GitHub's
	// open/closed-only `state`), so this is a direct read, not a derived one.
	Merged bool
	// State is GitLab's raw `state` value ("opened", "closed", "merged", or
	// "locked" — locked is a transient state while GitLab processes a merge),
	// kept for logging/debugging — callers should branch on Merged, not State.
	State string
}

// MergeRequestChecker resolves the current state of a merge request directly
// from GitLab. Implemented by *Client; tests substitute a fake so the
// done-evidence gate's live-check branch doesn't need network access.
type MergeRequestChecker interface {
	GetMergeRequestState(ctx context.Context, projectPath string, iid int) (MergeRequestState, error)
}

// defaultTimeout bounds a single live-check call so a slow/unreachable
// GitLab instance can't stall a move_task request indefinitely — the gate
// treats a timeout the same as any other failure: fall back to the cached
// status rather than block forever.
const defaultTimeout = 8 * time.Second

// Client is a minimal GitLab REST API v4 client.
type Client struct {
	httpClient *http.Client
	token      string
	baseURL    string // e.g. "https://git.example.invalid" — self-hosted, so unlike GitHub there is no fixed default.
	initErr    error
}

// NewClient creates a Client for a self-hosted GitLab instance at baseURL
// (e.g. "https://git.example.invalid", scheme required, no trailing slash
// needed — one is stripped if present). token authenticates as a GitLab
// personal/project access token; our self-hosted instance has no public
// anonymous-read equivalent to GitHub's 60 req/hour (a private project
// returns 404 — GitLab deliberately does not distinguish "doesn't exist"
// from "not for you" — to an unauthenticated request), so unlike the GitHub
// client an empty token here means every private-project lookup fails, not
// merely a lower rate limit.
func NewClient(baseURL, token string) *Client {
	httpClient := netutil.NewSafeHTTPClientFromEnv(defaultTimeout)
	u, err := netutil.ValidateHTTPURL(baseURL)
	if err != nil {
		return &Client{
			httpClient: httpClient,
			token:      token,
			initErr:    fmt.Errorf("gitlab: invalid base URL: %w", err),
		}
	}
	return &Client{
		httpClient: httpClient,
		token:      token,
		baseURL:    strings.TrimRight(u.String(), "/"),
	}
}

func (c *Client) ready() error {
	if c == nil {
		return fmt.Errorf("gitlab client is nil")
	}
	return c.initErr
}

type mergeRequestResponse struct {
	State string `json:"state"`
}

// ProjectVisible reports whether this client's token can read the project at
// all. GitLab answers 404 both for an object that does not exist and for a
// project the token may not see; asking for the project itself tells the two
// apart. An error means GitLab gave no usable answer (transport, 5xx).
func (c *Client) ProjectVisible(ctx context.Context, projectPath string) (bool, error) {
	if err := c.ready(); err != nil {
		return false, err
	}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%s", c.baseURL, urlpkg.PathEscape(projectPath))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound, http.StatusForbidden, http.StatusUnauthorized:
		return false, nil
	}
	return false, fmt.Errorf("gitlab project %s: unexpected status %d", projectPath, resp.StatusCode)
}

// GetPipelineStatus verifies the exact pipeline on the configured GitLab host.
// No caller-supplied host or reported status is trusted.
func (c *Client) GetPipelineStatus(ctx context.Context, projectPath string, id int) (string, error) {
	if err := c.ready(); err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%s/pipelines/%d", c.baseURL, urlpkg.PathEscape(projectPath), id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitlab pipeline: unexpected status %d", resp.StatusCode)
	}
	var body struct {
		ID     int    `json:"id"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	if body.ID != id || body.Status == "" {
		return "", fmt.Errorf("gitlab pipeline: response identity/status mismatch")
	}
	return body.Status, nil
}

// GetMergeRequestState calls GET /api/v4/projects/:id/merge_requests/:iid,
// where :id is the URL-encoded "namespace/project" path (GitLab accepts
// either the numeric project id or this URL-encoded path form; the path
// form is what a merge request's own web URL already gives us, so no extra
// lookup is needed to resolve a numeric id first).
func (c *Client) GetMergeRequestState(ctx context.Context, projectPath string, iid int) (MergeRequestState, error) {
	if err := c.ready(); err != nil {
		return MergeRequestState{}, err
	}
	url := fmt.Sprintf("%s/api/v4/projects/%s/merge_requests/%d", c.baseURL, urlpkg.PathEscape(projectPath), iid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return MergeRequestState{}, fmt.Errorf("build gitlab mr request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		// GitLab's documented header for personal/project access tokens.
		// (Authorization: Bearer is also accepted for OAuth2/CI job tokens,
		// but PRIVATE-TOKEN is the canonical form for the PAT this client
		// authenticates with.)
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return MergeRequestState{}, fmt.Errorf("gitlab mr request %s!%d: %w", projectPath, iid, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return MergeRequestState{}, fmt.Errorf("gitlab mr request %s!%d: unexpected status %d", projectPath, iid, resp.StatusCode)
	}

	var body mergeRequestResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return MergeRequestState{}, fmt.Errorf("decode gitlab mr response %s!%d: %w", projectPath, iid, err)
	}
	return MergeRequestState{Merged: body.State == "merged", State: body.State}, nil
}

// mrURLPattern matches a GitLab merge request URL's "/-/merge_requests/N"
// grammar on ANY host (self-hosted, unlike github.com there is no single
// fixed domain to anchor on) and captures the project path — everything
// between the host and the literal "/-/merge_requests/" segment, which may
// itself contain slashes for a namespaced/subgroup project (e.g.
// "entire-vc/evc-mesh", or "group/subgroup/project"). The actual API call
// always targets the ONE configured self-hosted instance (Client.baseURL),
// never a host read out of the URL string — mirrors ParsePullRequestURL's
// stance of trusting only a fixed, operator-configured endpoint.
var mrURLPattern = regexp.MustCompile(`^https?://[^/\s]+/(.+?)/-/merge_requests/(\d+)`)

// ParseMergeRequestURL extracts (projectPath, iid) from a GitLab merge
// request URL such as "https://git.example.invalid/entire-vc/evc-mesh/-/merge_requests/123".
// Returns ok=false for anything that doesn't match GitLab's "-/merge_requests/"
// URL grammar — GitHub links, commit/branch links, or a malformed URL all
// fall through here rather than erroring, since the caller's fallback (use
// the cached status) is the correct behavior for a link this parser doesn't
// recognize.
func ParseMergeRequestURL(rawURL string) (projectPath string, iid int, ok bool) {
	m := mrURLPattern.FindStringSubmatch(rawURL)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], n, true
}

// HeadPipeline is the newest pipeline GitLab attached to a merge request.
type HeadPipeline struct {
	ID     int64
	Status string
	SHA    string // the commit the pipeline ran on
}

// GetMergeRequestHeadPipeline reads head_pipeline from
// GET /api/v4/projects/:id/merge_requests/:iid. ok=false (nil error) means the
// MR has no pipeline, e.g. a project without CI. Only the configured host is
// contacted, so the result can be stored as the link's pipeline state.
func (c *Client) GetMergeRequestHeadPipeline(ctx context.Context, projectPath string, iid int) (HeadPipeline, bool, error) {
	if err := c.ready(); err != nil {
		return HeadPipeline{}, false, err
	}
	endpoint := fmt.Sprintf("%s/api/v4/projects/%s/merge_requests/%d", c.baseURL, urlpkg.PathEscape(projectPath), iid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return HeadPipeline{}, false, fmt.Errorf("build gitlab mr request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return HeadPipeline{}, false, fmt.Errorf("gitlab mr request %s!%d: %w", projectPath, iid, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HeadPipeline{}, false, fmt.Errorf("gitlab mr request %s!%d: unexpected status %d", projectPath, iid, resp.StatusCode)
	}
	var body struct {
		HeadPipeline *struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
			SHA    string `json:"sha"`
		} `json:"head_pipeline"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return HeadPipeline{}, false, fmt.Errorf("decode gitlab mr response %s!%d: %w", projectPath, iid, err)
	}
	if body.HeadPipeline == nil || body.HeadPipeline.ID == 0 || body.HeadPipeline.Status == "" {
		return HeadPipeline{}, false, nil
	}
	return HeadPipeline{ID: body.HeadPipeline.ID, Status: body.HeadPipeline.Status, SHA: body.HeadPipeline.SHA}, true, nil
}

// MergeRequestEvidence is what GitLab itself says about a merge request: its
// state, the head commit and the head pipeline. Read from the configured host
// only, so it can be stored as the link's synced HEAD and pipeline.
type MergeRequestEvidence struct {
	ProjectID       int
	SourceProjectID int
	IID             int
	AuthorID        int
	ReviewerIDs     []int
	Draft           *bool
	Labels          []string
	State           string // "opened" | "closed" | "merged" | "locked"
	SHA             string // head commit of the MR (sha field)
	WebURL          string // GitLab's canonical URL of this MR
	HeadPipeline    *HeadPipeline
	// MergedAt is GitLab's merged_at in UTC; nil when GitLab does not report
	// one (an MR that is not merged, or a value that does not parse).
	MergedAt *time.Time
}

// MergeRequestEvidenceSource reads MergeRequestEvidence. Implemented by
// *Client; tests substitute a fake.
type MergeRequestEvidenceSource interface {
	GetMergeRequestEvidence(ctx context.Context, projectPath string, iid int) (MergeRequestEvidence, error)
}

// GetMergeRequestEvidence reads state, sha, web_url and head_pipeline from one
// GET /api/v4/projects/:id/merge_requests/:iid. HeadPipeline is nil when the
// MR has no pipeline.
func (c *Client) GetMergeRequestEvidence(ctx context.Context, projectPath string, iid int) (MergeRequestEvidence, error) {
	return c.getMergeRequestEvidence(ctx, projectPath, iid, false)
}

func (c *Client) getMergeRequestEvidence(ctx context.Context, projectPath string, iid int, pinned bool) (MergeRequestEvidence, error) {
	if err := c.ready(); err != nil {
		return MergeRequestEvidence{}, err
	}
	path := fmt.Sprintf("/api/v4/projects/%s/merge_requests/%d", urlpkg.PathEscape(projectPath), iid)
	var body struct {
		ProjectID       int      `json:"project_id"`
		SourceProjectID int      `json:"source_project_id"`
		IID             int      `json:"iid"`
		Draft           *bool    `json:"draft"`
		Labels          []string `json:"labels"`
		State           string   `json:"state"`
		SHA             string   `json:"sha"`
		WebURL          string   `json:"web_url"`
		MergedAt        string   `json:"merged_at"`
		Author          struct {
			ID int `json:"id"`
		} `json:"author"`
		Reviewers []struct {
			ID int `json:"id"`
		} `json:"reviewers"`
		HeadPipeline *struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
			SHA    string `json:"sha"`
		} `json:"head_pipeline"`
	}
	if pinned {
		if err := c.readPinnedJSON(ctx, path, &body); err != nil {
			return MergeRequestEvidence{}, err
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, http.NoBody)
		if err != nil {
			return MergeRequestEvidence{}, fmt.Errorf("build gitlab mr request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		if c.token != "" {
			req.Header.Set("PRIVATE-TOKEN", c.token)
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return MergeRequestEvidence{}, fmt.Errorf("gitlab mr request %s!%d: %w", projectPath, iid, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return MergeRequestEvidence{}, fmt.Errorf("gitlab mr request %s!%d: unexpected status %d", projectPath, iid, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return MergeRequestEvidence{}, fmt.Errorf("decode gitlab mr response %s!%d: %w", projectPath, iid, err)
		}
		if body.IID != iid {
			return MergeRequestEvidence{}, fmt.Errorf("gitlab mr response %s!%d: iid mismatch (%d)", projectPath, iid, body.IID)
		}
		body.SHA = strings.TrimSpace(body.SHA)
	}
	ev := MergeRequestEvidence{
		ProjectID: body.ProjectID, SourceProjectID: body.SourceProjectID, IID: body.IID, AuthorID: body.Author.ID, Draft: body.Draft, Labels: body.Labels,
		State: body.State, SHA: body.SHA, WebURL: body.WebURL, MergedAt: domain.ParseVCSProviderTime(body.MergedAt),
	}
	for _, reviewer := range body.Reviewers {
		ev.ReviewerIDs = append(ev.ReviewerIDs, reviewer.ID)
	}
	if hp := body.HeadPipeline; hp != nil && hp.ID != 0 && hp.Status != "" {
		ev.HeadPipeline = &HeadPipeline{ID: hp.ID, Status: hp.Status, SHA: strings.TrimSpace(hp.SHA)}
	}
	return ev, nil
}

func (c *Client) readPinnedJSON(ctx context.Context, path string, out any) error {
	if err := c.ready(); err != nil {
		return err
	}
	if c.token == "" {
		return fmt.Errorf("pinned GitLab reads require authentication")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("PRIVATE-TOKEN", c.token)
	client := *c.httpClient
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pinned GitLab read returned HTTP %d", resp.StatusCode)
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(body) > limit {
		return fmt.Errorf("pinned GitLab response exceeds %d bytes", limit)
	}
	return json.Unmarshal(body, out)
}
