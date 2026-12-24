package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// ReadRuntimeReviewMR reads the current HEAD and native assignment from the
// configured GitLab instance. A task link cannot choose the request origin.
func (c *Client) ReadRuntimeReviewMR(ctx context.Context, mrURL string) (RuntimeReviewMR, error) {
	if err := c.ready(); err != nil {
		return RuntimeReviewMR{}, err
	}
	projectPath, iid, ok := ParseMergeRequestURL(mrURL)
	if !ok || iid <= 0 || mrURL != fmt.Sprintf("%s/%s/-/merge_requests/%d", c.baseURL, projectPath, iid) {
		return RuntimeReviewMR{}, errors.New("expected a canonical merge request URL on the configured GitLab")
	}
	refs, err := domain.NormalizeRepositoryRefs([]domain.RepositoryRef{{Provider: "gitlab", Host: c.baseURL, ProjectPath: projectPath}})
	if err != nil || refs[0].ProjectPath != projectPath {
		return RuntimeReviewMR{}, errors.New("invalid canonically linked GitLab project")
	}
	mr, err := c.getMergeRequestEvidence(ctx, projectPath, iid, true)
	if err != nil {
		return RuntimeReviewMR{}, err
	}
	if mr.ProjectID <= 0 || mr.IID != iid || mr.WebURL != mrURL || !domain.IsFullCommitSHA(mr.SHA) {
		return RuntimeReviewMR{}, errors.New("GitLab merge request does not match the linked artifact")
	}
	return RuntimeReviewMR{MergeRequestEvidence: mr, Repository: refs[0]}, nil
}

type RuntimeReviewMR struct {
	MergeRequestEvidence
	Repository domain.RepositoryRef
}

// RequireRuntimeRepositoryRead independently checks the reviewer's effective
// project membership, including inherited rights, and the repository feature.
func (c *Client) RequireRuntimeRepositoryRead(ctx context.Context, repo domain.RepositoryRef, projectID, reviewerID int, now time.Time) error {
	if err := c.ready(); err != nil {
		return err
	}
	if projectID <= 0 || reviewerID <= 0 {
		return errors.New("invalid GitLab repository review scope")
	}
	refs, err := domain.NormalizeRepositoryRefs([]domain.RepositoryRef{{Provider: "gitlab", Host: c.baseURL, ProjectPath: repo.ProjectPath}})
	if err != nil || refs[0] != repo {
		return errors.New("review repository is outside the configured GitLab")
	}
	var project struct {
		ID                    int    `json:"id"`
		Path                  string `json:"path_with_namespace"`
		RepositoryAccessLevel string `json:"repository_access_level"`
	}
	if err := c.readPinnedJSON(ctx, fmt.Sprintf("/api/v4/projects/%d", projectID), &project); err != nil {
		return err
	}
	if project.ID != projectID || project.Path != repo.ProjectPath ||
		(project.RepositoryAccessLevel != "enabled" && project.RepositoryAccessLevel != "private") {
		return errors.New("GitLab project repository is unavailable")
	}
	var member struct {
		ID              int             `json:"id"`
		State           string          `json:"state"`
		AccessLevel     int             `json:"access_level"`
		ExpiresAt       json.RawMessage `json:"expires_at"`
		MembershipState string          `json:"membership_state"`
	}
	if err := c.readPinnedJSON(ctx, fmt.Sprintf("/api/v4/projects/%d/members/all/%d", projectID, reviewerID), &member); err != nil {
		return err
	}
	const reporter = 20 // standard Reporter access includes repository read
	if member.ID != reviewerID || member.State != "active" || member.AccessLevel < reporter ||
		(member.MembershipState != "" && member.MembershipState != "active") {
		return errors.New("GitLab reviewer has no proven repository read access")
	}
	var expiresAt *string
	if err := json.Unmarshal(member.ExpiresAt, &expiresAt); err != nil {
		return errors.New("GitLab reviewer membership has no usable expiry")
	}
	if expiresAt != nil {
		expiry, err := time.Parse(time.DateOnly, *expiresAt)
		if err != nil || !expiry.After(now) {
			return errors.New("GitLab reviewer membership is expired or has an invalid expiry")
		}
	}
	return nil
}
