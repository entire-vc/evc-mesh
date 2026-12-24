package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/integration/gitlab"
)

type RuntimeReviewGitLab interface {
	ReadRuntimeReviewMR(context.Context, string) (gitlab.RuntimeReviewMR, error)
	RequireRuntimeRepositoryRead(context.Context, domain.RepositoryRef, int, int, time.Time) error
}

func (r *RuntimeRepo) WithRuntimeReviewGitLab(resolve func(context.Context, uuid.UUID) (RuntimeReviewGitLab, bool)) *RuntimeRepo {
	r.resolveReviewGitLab = resolve
	return r
}

type runtimeProvenanceAttestation struct {
	Provenance          domain.RuntimeProvenance
	OrdinaryReview      *domain.RuntimeNativeReviewer
	RecordedAt          time.Time
	Reporter            domain.RuntimeIdentity
	ReporterFingerprint string
	readAt              time.Time
}

func validRuntimeLegacyRepositoryAccess(access *domain.RuntimeLegacyRepositoryAccess) bool {
	if access == nil {
		return true
	}
	digest, err := hex.DecodeString(access.ConfigDigest)
	if err != nil || len(digest) != sha256.Size || access.ObservedAt.IsZero() || len(access.Repositories) == 0 {
		return false
	}
	repositories, err := domain.NormalizeRepositoryRefs(access.Repositories)
	return err == nil && slices.Equal(repositories, access.Repositories)
}

func validRuntimeNativeReviewer(review *domain.RuntimeNativeReviewer) bool {
	if review.AgentID == uuid.Nil || review.GitLabUserID <= 0 || len(review.MergeRequestURL) > 2048 {
		return false
	}
	u, err := url.Parse(review.MergeRequestURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	_, iid, ok := gitlab.ParseMergeRequestURL(review.MergeRequestURL)
	return ok && iid > 0 && validRuntimeLegacyRepositoryAccess(review.LegacyAccess)
}

type runtimeReviewTask struct {
	ProjectID          uuid.UUID     `db:"project_id"`
	StatusID           uuid.UUID     `db:"status_id"`
	ReviewOpenedAt     time.Time     `db:"status_changed_at"`
	Assignee           uuid.UUID     `db:"assignee_id"`
	PreviousAssignee   uuid.NullUUID `db:"pre_review_assignee_id"`
	CheckoutHolder     uuid.NullUUID `db:"checked_out_by"`
	CheckoutGeneration int64         `db:"checkout_generation"`
	CheckoutRequest    uuid.NullUUID `db:"checkout_request_id"`
}

type runtimeReviewHead struct {
	LinkID     uuid.UUID
	Repository domain.RepositoryRef
	ProjectID  int
	Head       string
	Authors    *runtimeProvenanceAttestation
}

type runtimeOrdinaryReviewProof struct {
	Task               runtimeReviewTask
	Heads              []runtimeReviewHead
	AccessRev          int64
	LegacyPolicyDigest string
	Attestation        runtimeProvenanceAttestation
}

func ordinaryLegacyPolicyDigest(access *domain.RuntimeLegacyRepositoryAccess) (string, error) {
	// JSON object keys are sorted, matching the Mini reporter's policy fingerprint.
	repositories := make([]map[string]string, 0, len(access.Repositories))
	for _, repo := range access.Repositories {
		repositories = append(repositories, map[string]string{
			"provider": repo.Provider, "host": repo.Host, "project_path": repo.ProjectPath,
		})
	}
	payload, err := json.Marshal([]any{access.ConfigDigest, repositories})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

var errRuntimeOrdinaryReviewProof = errors.New("ordinary review evidence is unavailable or changed")

func runtimeReviewAuthor(provenance *runtimeProvenanceAttestation, reviewer uuid.UUID) bool {
	return provenance == nil || !provenance.Provenance.Complete || len(provenance.Provenance.Authors) == 0 ||
		slices.ContainsFunc(provenance.Provenance.Authors, func(author domain.RuntimeAuthor) bool {
			return author.AgentID == reviewer
		})
}

func runtimeReviewReporterCurrent(ctx context.Context, q sqlx.QueryerContext, attestation *runtimeProvenanceAttestation, lock bool) bool {
	fingerprint, err := runtimeGrantFingerprint(ctx, q, attestation.Reporter, lock)
	return err == nil && fingerprint == attestation.ReporterFingerprint
}

// ordinaryReviewProof verifies the current Mesh assignment and the configured
// GitLab instance. Typed Mesh access is authoritative. Where Mesh has not set a
// policy yet, the trusted reporter can attest the running Runner's local policy;
// neither form substitutes for the reviewer's current GitLab permissions.
// In a write transaction the task row also fences FK inserts of new VCS links.
func (r *RuntimeRepo) ordinaryReviewProof(ctx context.Context, q sqlx.QueryerContext, connection *domain.IntegrationConfig, catalog *domain.RuntimeCatalog,
	binding domain.RuntimeBinding, actor RuntimeActor, provenance *runtimeProvenanceAttestation, now time.Time, lock bool) (*runtimeOrdinaryReviewProof, error) {
	agent := binding.Binding.AgentID
	workspace := binding.Binding.WorkspaceID
	if binding.Policy.QA.Mode != "prefer" || runtimeReservationWriter(actor, workspace) != nil ||
		agent != actor.AgentID || r.resolveReviewGitLab == nil || runtimeReviewAuthor(provenance, agent) {
		return nil, fmt.Errorf("%w: bound reviewer", errRuntimeOrdinaryReviewProof)
	}
	review := provenance.OrdinaryReview
	maxEvidenceAge := time.Duration(binding.Policy.EvidenceMaxAgeSeconds) * time.Second
	if review == nil || review.AgentID != agent || !validRuntimeNativeReviewer(review) ||
		provenance.RecordedAt.After(provenance.readAt) || provenance.readAt.Sub(provenance.RecordedAt) > maxEvidenceAge {
		return nil, fmt.Errorf("%w: exact attestation", errRuntimeOrdinaryReviewProof)
	}
	taskID := provenance.Provenance.ArtifactID
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	// The native reviewer is the active assignee. The attestation must be from
	// the current review entry, and PRE-CHANGE ops reviews use a separate path.
	taskQuery := `SELECT t.project_id,t.status_id,t.status_changed_at,t.assignee_id,
 t.pre_review_assignee_id,t.checked_out_by,t.checkout_generation,t.checkout_request_id
 FROM tasks t JOIN projects p ON p.id=t.project_id
 JOIN task_statuses s ON s.id=t.status_id AND s.project_id=p.id
 WHERE t.id=$1 AND p.workspace_id=$2 AND p.deleted_at IS NULL AND NOT p.is_archived
 AND t.deleted_at IS NULL AND s.category='review' AND NOT t.human_gate AND NOT t.is_shipped
 AND t.assignee_type='agent' AND t.assignee_id=$3
 AND t.status_changed_at<=$4 AND t.result_kind IS DISTINCT FROM $5`
	accessQuery := repositoryAccessSelect
	linksQuery := `SELECT id,provider,url,link_type,metadata FROM vcs_links WHERE task_id=$1 ORDER BY id`
	if lock {
		// Runner's advisory reserve precedes checkout. Only admission can use
		// a preview digest made under the current, locked checkout.
		taskQuery += ` AND t.checked_out_by=$3 AND t.checkout_expires>clock_timestamp() AND t.checkout_request_id IS NOT NULL
 FOR UPDATE OF t NOWAIT FOR SHARE OF p,s NOWAIT`
		accessQuery += ` FOR SHARE NOWAIT`
		linksQuery += ` FOR SHARE NOWAIT`
	}
	var task runtimeReviewTask
	if err := sqlx.GetContext(ctx, q, &task, taskQuery, taskID, workspace, agent,
		provenance.RecordedAt, domain.ResultKindOps); err != nil {
		return nil, err
	}
	if task.PreviousAssignee.Valid && task.PreviousAssignee.UUID == agent {
		return nil, fmt.Errorf("%w: Mesh assignment", errRuntimeOrdinaryReviewProof)
	}
	var accessRow repositoryAccessRow
	if err := sqlx.GetContext(ctx, q, &accessRow, accessQuery, agent); err != nil {
		return nil, err
	}
	access, err := accessRow.toDomain()
	if err != nil {
		return nil, err
	}
	var repositories []domain.RepositoryRef
	var accessRevision int64
	var legacyPolicyDigest string
	if access != nil {
		repositories, accessRevision = access.Repositories, access.Revision
	} else if legacy := review.LegacyAccess; legacy != nil &&
		!legacy.ObservedAt.After(provenance.readAt) && provenance.readAt.Sub(legacy.ObservedAt) <= maxEvidenceAge {
		repositories = legacy.Repositories
		legacyPolicyDigest, err = ordinaryLegacyPolicyDigest(legacy)
		if err != nil {
			return nil, err
		}
	}
	if len(repositories) == 0 {
		return nil, fmt.Errorf("%w: missing repository access", errRuntimeOrdinaryReviewProof)
	}
	// Lock all existing links at admission so their types and roles cannot
	// change while the server is verifying the task's own merge requests.
	var links []domain.VCSLink
	if err := sqlx.SelectContext(ctx, q, &links, linksQuery, taskID); err != nil {
		return nil, err
	}
	source, ok := r.resolveReviewGitLab(ctx, workspace)
	if !ok {
		return nil, fmt.Errorf("%w: GitLab resolver", errRuntimeOrdinaryReviewProof)
	}
	proof := &runtimeOrdinaryReviewProof{Task: task, AccessRev: accessRevision,
		LegacyPolicyDigest: legacyPolicyDigest, Attestation: *provenance}
	seenProject := make(map[int]domain.RepositoryRef)
	found := false
	for _, link := range links {
		if link.LinkType != domain.VCSLinkTypePR || link.IsReviewSubject() || link.IsRelatesTo() {
			continue
		}
		if link.Provider != domain.VCSProviderGitLab {
			return nil, errRuntimeOrdinaryReviewProof
		}
		mr, err := source.ReadRuntimeReviewMR(ctx, link.URL)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(repositories, mr.Repository) || mr.SourceProjectID != mr.ProjectID {
			return nil, fmt.Errorf("%w: linked repository scope", errRuntimeOrdinaryReviewProof)
		}
		if previous, checked := seenProject[mr.ProjectID]; checked {
			if previous != mr.Repository {
				return nil, errRuntimeOrdinaryReviewProof
			}
		} else {
			if err := source.RequireRuntimeRepositoryRead(ctx, mr.Repository, mr.ProjectID, review.GitLabUserID, now); err != nil {
				return nil, err
			}
			seenProject[mr.ProjectID] = mr.Repository
		}
		var authors *runtimeProvenanceAttestation
		switch {
		case link.URL == review.MergeRequestURL:
			if mr.State != "opened" || mr.Draft == nil || *mr.Draft || slices.Contains(mr.Labels, "hold") ||
				mr.SHA != provenance.Provenance.Revision || mr.AuthorID <= 0 || mr.AuthorID == review.GitLabUserID ||
				!slices.Contains(mr.ReviewerIDs, review.GitLabUserID) {
				return nil, fmt.Errorf("%w: GitLab reviewer or HEAD", errRuntimeOrdinaryReviewProof)
			}
			found = true
		case mr.State == "opened":
			other, err := runtimeProvenance(ctx, q, connection, catalog, taskID, mr.SHA)
			if err != nil {
				return nil, err
			}
			if mr.AuthorID <= 0 || mr.AuthorID == review.GitLabUserID || runtimeReviewAuthor(other, agent) {
				return nil, errRuntimeOrdinaryReviewProof
			}
			authors = other
		case mr.State != "closed" && mr.State != "merged":
			return nil, errRuntimeOrdinaryReviewProof
		}
		proof.Heads = append(proof.Heads, runtimeReviewHead{LinkID: link.ID, Repository: mr.Repository, ProjectID: mr.ProjectID, Head: mr.SHA, Authors: authors})
	}
	if !found {
		return nil, fmt.Errorf("%w: missing canonical MR link", errRuntimeOrdinaryReviewProof)
	}
	if !runtimeReviewReporterCurrent(ctx, q, provenance, lock) {
		return nil, fmt.Errorf("%w: exact attestation grant", errRuntimeOrdinaryReviewProof)
	}
	for _, head := range proof.Heads {
		if head.Authors != nil && !runtimeReviewReporterCurrent(ctx, q, head.Authors, lock) {
			return nil, fmt.Errorf("%w: linked attestation grant", errRuntimeOrdinaryReviewProof)
		}
	}
	return proof, nil
}

func runtimeOrdinaryReviewDigest(integration uuid.UUID, view *RuntimeBindingView, picked domain.RuntimePreview,
	input domain.RuntimePreviewInput, fact domain.RuntimeCandidateEvidence, proof *runtimeOrdinaryReviewProof, grantFingerprint string) (string, error) {
	data, err := json.Marshal(struct {
		Integration uuid.UUID
		BindingRef  string
		Binding     domain.RuntimeIdentity
		Grant       string
		Catalog     string
		Admission   int64
		Input       domain.RuntimePreviewInput
		ProfileID   string
		Reason      string
		Developer   string
		Family      string
		Proof       *runtimeOrdinaryReviewProof
	}{integration, view.BindingRef, view.Binding.Binding, grantFingerprint, view.Digest, view.Admission.Revision, input,
		picked.SelectedProfileID, picked.Reason, fact.ActualModelDeveloper, fact.ActualModelFamily, proof})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// ordinaryReviewScopeRequired checks a previous claim for the same reviewer
// against the current linked MR. A claim survives reporter changes and clearing
// provenance, and only fences its original reviewer and exact revision.
func (r *RuntimeRepo) ordinaryReviewScopeRequired(ctx context.Context, tx *sqlx.Tx,
	target *runtimeAdmissionTarget, actor RuntimeActor, taskID uuid.UUID, lock bool) (bool, error) {
	var fences []struct {
		Revision string         `db:"artifact_revision"`
		URL      sql.NullString `db:"url"`
	}
	linkLock, taskLock := "", ""
	if lock {
		linkLock = " FOR SHARE NOWAIT"
		taskLock = " FOR UPDATE OF t NOWAIT FOR SHARE OF s NOWAIT"
	}
	err := tx.SelectContext(ctx, &fences, `SELECT f.artifact_revision,linked.url
 FROM runtime_ordinary_review_fences f
 JOIN tasks t ON t.id=f.artifact_id
 JOIN task_statuses s ON s.id=t.status_id AND s.project_id=t.project_id
 LEFT JOIN LATERAL (
     SELECT l.url FROM vcs_links l WHERE l.task_id=t.id AND l.provider='gitlab'
     AND rtrim(l.url, '/')=rtrim(f.merge_request_url, '/')`+linkLock+`
 ) linked ON true
 WHERE f.integration_id=$1 AND f.artifact_id=$2 AND f.reviewer_agent_id=$3
      AND t.deleted_at IS NULL AND s.category='review'`+taskLock, target.connection.ID, taskID, actor.AgentID)
	if err != nil || len(fences) == 0 {
		return false, err
	}
	if r.resolveReviewGitLab == nil {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	source, ok := r.resolveReviewGitLab(ctx, target.binding.Binding.WorkspaceID)
	if !ok {
		return true, nil
	}
	heads := make(map[string]string)
	for _, fence := range fences {
		// Removing a link does not establish that its recorded HEAD changed.
		if !fence.URL.Valid {
			return true, nil
		}
		linkURL := fence.URL.String
		head, observed := heads[linkURL]
		if !observed {
			mr, readErr := source.ReadRuntimeReviewMR(ctx, linkURL)
			if readErr != nil {
				return true, nil
			}
			switch mr.State {
			case "opened":
				if !domain.IsFullCommitSHA(mr.SHA) {
					return true, nil
				}
				head = mr.SHA
			case "merged", "closed":
			default:
				return true, nil
			}
			heads[linkURL] = head
		}
		if head == fence.Revision {
			return true, nil
		}
	}
	return false, nil
}

func (r *RuntimeRepo) checkUnscopedOrdinaryReview(ctx context.Context, tx *sqlx.Tx, target *runtimeAdmissionTarget,
	actor RuntimeActor, taskID uuid.UUID, lock bool) error {
	if target.binding.Policy.QA.Mode != "prefer" {
		return nil
	}
	required, err := r.ordinaryReviewScopeRequired(ctx, tx, target, actor, taskID, lock)
	if err != nil {
		return err
	}
	if required {
		return runtimeReservationErr(http.StatusConflict, "ordinary_review_scope_required")
	}
	return nil
}

// admitOrdinaryReview verifies the current selection before capacity is claimed
// and again before a start receipt is issued.
func (r *RuntimeRepo) admitOrdinaryReview(ctx context.Context, tx *sqlx.Tx, target *runtimeAdmissionTarget,
	ref string, actor RuntimeActor, taskID uuid.UUID, profileID string, review *domain.RuntimeOrdinaryReviewInput, ignoreReservation uuid.UUID) error {
	if review == nil {
		return r.checkUnscopedOrdinaryReview(ctx, tx, target, actor, taskID, true)
	}
	if !review.ValidForTask(taskID) || target.binding.Policy.QA.Mode != "prefer" {
		return runtimeReservationErr(http.StatusConflict, "ordinary_review_scope_changed")
	}
	view := runtimeBindingView(target.connection.WorkspaceID, ref, target.connection.IsActive,
		target.catalog, target.binding, target.admission, target.revision, target.digest)
	input := domain.RuntimePreviewInput{Purpose: "new_launch", ArtifactID: review.ArtifactID,
		ArtifactRevision: review.ArtifactRevision, RequiredCapabilities: review.RequiredCapabilities}
	result, err := r.previewRuntimeRoute(ctx, tx, target.connection, target.catalog, view, actor, input, ignoreReservation, true)
	if err != nil {
		return err
	}
	if result.SelectedProfileID != profileID || result.OrdinaryReviewDigest != review.PreviewDigest {
		return runtimeReservationErr(http.StatusConflict, "ordinary_review_scope_changed")
	}
	return nil
}
