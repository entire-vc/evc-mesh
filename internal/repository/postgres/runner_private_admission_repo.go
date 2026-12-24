package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/privateadmission"
	"github.com/entire-vc/evc-mesh/internal/storage"
)

// ArtifactBytesReader reads raw artifact bytes directly from object storage.
// The admission API never trusts artifact.checksum_sha256 metadata.
type ArtifactBytesReader interface {
	ReadArtifactBytes(ctx context.Context, storageKey string, maxBytes int64) ([]byte, error)
}

// S3ArtifactBytesReader adapts storage.S3Client to ArtifactBytesReader.
type S3ArtifactBytesReader struct {
	Client *storage.S3Client
}

func (r S3ArtifactBytesReader) ReadArtifactBytes(ctx context.Context, storageKey string, maxBytes int64) ([]byte, error) {
	if r.Client == nil {
		return nil, errors.New("object storage is not configured")
	}
	rc, _, err := r.Client.GetObject(ctx, storageKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("artifact exceeds maximum size %d bytes", maxBytes)
	}
	return b, nil
}

// RunnerPrivateAdmissionRepo implements the durable, transactional backend for
// /api/v1/workspaces/{workspace_id}/runner-private-admissions.
type RunnerPrivateAdmissionRepo struct {
	db       *sqlx.DB
	policy   *privateadmission.Policy
	bytes    ArtifactBytesReader
	clock    func() time.Time
	onChange func(ctx context.Context)
}

func NewRunnerPrivateAdmissionRepo(db *sqlx.DB, policy *privateadmission.Policy, bytes ArtifactBytesReader) *RunnerPrivateAdmissionRepo {
	return &RunnerPrivateAdmissionRepo{
		db:     db,
		policy: policy,
		bytes:  bytes,
		clock:  func() time.Time { return time.Now().UTC() },
	}
}

func (r *RunnerPrivateAdmissionRepo) WithClock(fn func() time.Time) *RunnerPrivateAdmissionRepo {
	if fn != nil {
		r.clock = fn
	}
	return r
}

func (r *RunnerPrivateAdmissionRepo) WithOnChange(fn func(ctx context.Context)) *RunnerPrivateAdmissionRepo {
	r.onChange = fn
	return r
}

func (r *RunnerPrivateAdmissionRepo) now() time.Time {
	return r.clock().UTC()
}

func (r *RunnerPrivateAdmissionRepo) requirePolicy(wsID uuid.UUID) (*privateadmission.Policy, error) {
	if r.policy == nil {
		return nil, privateadmission.Unavailable("runner private admission policy is disabled or unavailable")
	}
	if r.bytes == nil {
		return nil, privateadmission.Unavailable("artifact object storage is unavailable")
	}
	if wsID != r.policy.WorkspaceID {
		return nil, privateadmission.ActorNotAllowed("workspace is not allowed by runner private admission policy")
	}
	return r.policy, nil
}

type admissionRow struct {
	ID                       uuid.UUID  `db:"id"`
	SchemaVersion            int        `db:"schema_version"`
	InstanceBinding          string     `db:"instance_binding"`
	WorkspaceID              uuid.UUID  `db:"workspace_id"`
	ExtensionID              string     `db:"extension_id"`
	ControllerRef            string     `db:"controller_ref"`
	ContractCardID           uuid.UUID  `db:"contract_card_id"`
	OwnerCardID              uuid.UUID  `db:"owner_card_id"`
	IssuerID                 uuid.UUID  `db:"issuer_id"`
	InstallerID              uuid.UUID  `db:"installer_id"`
	RecoveryOperatorID       uuid.UUID  `db:"recovery_operator_id"`
	ReviewerID               uuid.UUID  `db:"reviewer_id"`
	AdmissionSHA256          string     `db:"admission_sha256"`
	PolicySHA256             string     `db:"policy_sha256"`
	PolicyMode               string     `db:"policy_mode"`
	Revision                 int64      `db:"revision"`
	Status                   string     `db:"status"`
	Subject                  []byte     `db:"subject"`
	ArchiveArtifactID        uuid.UUID  `db:"archive_artifact_id"`
	ArchiveSHA256            string     `db:"archive_sha256"`
	TargetManifest           []byte     `db:"target_manifest"`
	TargetManifestSHA256     string     `db:"target_manifest_sha256"`
	SourceReviewCommentID    uuid.UUID  `db:"source_review_comment_id"`
	SourceReviewDigest       string     `db:"source_review_digest"`
	InstallAuthCommentID     uuid.UUID  `db:"install_auth_comment_id"`
	InstallAuthDigest        string     `db:"install_auth_digest"`
	BaselineSnapshot         []byte     `db:"baseline_snapshot"`
	BaselineMetadataRevision int64      `db:"baseline_metadata_revision"`
	InitialReceiptID         uuid.UUID  `db:"initial_receipt_id"`
	LastReceiptID            uuid.UUID  `db:"last_receipt_id"`
	RevokedAt                *time.Time `db:"revoked_at"`
	RevokedBy                *uuid.UUID `db:"revoked_by"`
	RevokeReason             *string    `db:"revoke_reason"`
	CreatedAt                time.Time  `db:"created_at"`
	UpdatedAt                time.Time  `db:"updated_at"`
}

const admissionSelectCols = `id, schema_version, instance_binding, workspace_id, extension_id, controller_ref,
	contract_card_id, owner_card_id, issuer_id, installer_id, recovery_operator_id, reviewer_id,
	admission_sha256, policy_sha256, policy_mode, revision, status, subject,
	archive_artifact_id, archive_sha256, target_manifest, target_manifest_sha256,
	source_review_comment_id, source_review_digest, install_auth_comment_id, install_auth_digest,
	baseline_snapshot, baseline_metadata_revision, initial_receipt_id, last_receipt_id,
	revoked_at, revoked_by, revoke_reason, created_at, updated_at`

type operationRow struct {
	ID                         uuid.UUID  `db:"id"`
	AdmissionID                uuid.UUID  `db:"admission_id"`
	WorkspaceID                uuid.UUID  `db:"workspace_id"`
	ExtensionID                string     `db:"extension_id"`
	AdmissionSHA256            string     `db:"admission_sha256"`
	State                      string     `db:"state"`
	MetadataRevision           int64      `db:"metadata_revision"`
	BaselineMetadataRevision   int64      `db:"baseline_metadata_revision"`
	RollbackAnchorSHA256       string     `db:"rollback_anchor_sha256"`
	PreflightReceiptID         uuid.UUID  `db:"preflight_receipt_id"`
	SwitchNotAfter             time.Time  `db:"switch_not_after"`
	ReconcileDeadline          time.Time  `db:"reconcile_deadline"`
	BeforeRow                  []byte     `db:"before_row"`
	BeforeSnapshot             []byte     `db:"before_snapshot"`
	AfterSnapshot              []byte     `db:"after_snapshot"`
	InstallerReceiptArtifactID *uuid.UUID `db:"installer_receipt_artifact_id"`
	InstallerReceiptSHA256     *string    `db:"installer_receipt_sha256"`
	InstallerReceiptSnapshot   []byte     `db:"installer_receipt_snapshot"`
	RollbackReceiptArtifactID  *uuid.UUID `db:"rollback_receipt_artifact_id"`
	RollbackReceiptSHA256      *string    `db:"rollback_receipt_sha256"`
	RollbackReceiptSnapshot    []byte     `db:"rollback_receipt_snapshot"`
	LastReceiptID              uuid.UUID  `db:"last_receipt_id"`
	CreatedBy                  uuid.UUID  `db:"created_by"`
	CreatedAt                  time.Time  `db:"created_at"`
	UpdatedAt                  time.Time  `db:"updated_at"`
}

const operationSelectCols = `id, admission_id, workspace_id, extension_id, admission_sha256, state,
	metadata_revision, baseline_metadata_revision, rollback_anchor_sha256, preflight_receipt_id,
	switch_not_after, reconcile_deadline, before_row, before_snapshot, after_snapshot,
	installer_receipt_artifact_id, installer_receipt_sha256, installer_receipt_snapshot,
	rollback_receipt_artifact_id, rollback_receipt_sha256, rollback_receipt_snapshot,
	last_receipt_id, created_by, created_at, updated_at`

type receiptRow struct {
	Seq               int64      `db:"seq"`
	ID                uuid.UUID  `db:"id"`
	AdmissionID       uuid.UUID  `db:"admission_id"`
	OperationID       *uuid.UUID `db:"operation_id"`
	WorkspaceID       uuid.UUID  `db:"workspace_id"`
	Action            string     `db:"action"`
	ActorID           *uuid.UUID `db:"actor_id"`
	ActorType         string     `db:"actor_type"`
	State             string     `db:"state"`
	AdmissionRevision int64      `db:"admission_revision"`
	MetadataRevision  int64      `db:"metadata_revision"`
	ArtifactID        *uuid.UUID `db:"artifact_id"`
	ArtifactSHA256    *string    `db:"artifact_sha256"`
	EvidenceSnapshot  []byte     `db:"evidence_snapshot"`
	BeforeSnapshot    []byte     `db:"before_snapshot"`
	AfterSnapshot     []byte     `db:"after_snapshot"`
	CreatedAt         time.Time  `db:"created_at"`
}

const receiptSelectCols = `seq, id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
	state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
	evidence_snapshot, before_snapshot, after_snapshot, created_at`

type idempotencyRow struct {
	RequestSHA256  string     `db:"request_sha256"`
	ArtifactSHA256 *string    `db:"artifact_sha256"`
	StatusCode     int        `db:"status_code"`
	ResponseBody   []byte     `db:"response_body"`
	AdmissionID    *uuid.UUID `db:"admission_id"`
	OperationID    *uuid.UUID `db:"operation_id"`
	ReceiptID      *uuid.UUID `db:"receipt_id"`
}

// capturedInstalledRow holds every mutable column of installed_extensions so
// rollback restores the exact pre-begin baseline without losing manifest/scope.
type capturedInstalledRow struct {
	Version           string                    `json:"version"`
	Manifest          json.RawMessage           `json:"manifest"`
	Source            string                    `json:"source"`
	RepoURL           string                    `json:"repo_url"`
	RepoRef           string                    `json:"repo_ref"`
	CommitSHA         string                    `json:"commit_sha"`
	ArtifactSHA256    string                    `json:"artifact_sha256"`
	TrustLevel        string                    `json:"trust_level"`
	CatalogScope      string                    `json:"catalog_scope"`
	PreviousVersion   string                    `json:"previous_version"`
	PreviousSnapshot  json.RawMessage           `json:"previous_snapshot,omitempty"`
	PrivateProvenance *domain.PrivateProvenance `json:"private_provenance"`
}

type verifiedEvidence struct {
	ReviewerID         uuid.UUID
	SourceCardID       uuid.UUID
	SourceReviewDigest string
	InstallAuthDigest  string
	APIReadyDigest     string
	TargetManifest     json.RawMessage
	TargetManifestSHA  string
}

func (r *RunnerPrivateAdmissionRepo) lookupIdempotency(
	ctx context.Context, q sqlx.QueryerContext, policy *privateadmission.Policy,
	actorID uuid.UUID, resourceKey, idempKey string,
) (*idempotencyRow, error) {
	if idempKey == "" {
		return nil, nil
	}
	var row idempotencyRow
	err := sqlx.GetContext(ctx, q, &row, `
		SELECT request_sha256, artifact_sha256, status_code, response_body, admission_id, operation_id, receipt_id
		FROM runner_private_admission_idempotency
		WHERE instance_binding = $1 AND workspace_id = $2 AND actor_id = $3
		  AND method = 'POST' AND resource_key = $4 AND idempotency_key = $5`,
		policy.InstanceBinding, policy.WorkspaceID, actorID, resourceKey, idempKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *RunnerPrivateAdmissionRepo) saveIdempotency(
	ctx context.Context, ex sqlx.ExecerContext, policy *privateadmission.Policy,
	actorID uuid.UUID, resourceKey, idempKey, reqSHA string, artifactSHA *string,
	statusCode int, resp any, admissionID, operationID, receiptID *uuid.UUID,
) error {
	if idempKey == "" {
		return nil
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	result, err := ex.ExecContext(ctx, `
		INSERT INTO runner_private_admission_idempotency (
			instance_binding, workspace_id, actor_id, method, resource_key, idempotency_key,
			request_sha256, artifact_sha256, status_code, response_body,
			admission_id, operation_id, receipt_id
		) VALUES ($1,$2,$3,'POST',$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT DO NOTHING`,
		policy.InstanceBinding, policy.WorkspaceID, actorID, resourceKey, idempKey,
		reqSHA, artifactSHA, statusCode, raw, admissionID, operationID, receiptID)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted != 1 {
		return privateadmission.IdempotencyConflict("Idempotency-Key was concurrently claimed; replay the original request")
	}
	return nil
}

func (r *RunnerPrivateAdmissionRepo) loadInstalledRunner(ctx context.Context, q sqlx.QueryerContext, forUpdate bool) (*domain.InstalledExtension, json.RawMessage, error) {
	sqlStr := `SELECT ` + installedExtensionCols + `, previous_snapshot FROM installed_extensions WHERE extension_id = $1`
	if forUpdate {
		sqlStr += ` FOR UPDATE`
	}
	var row struct {
		domain.InstalledExtension
		PreviousSnapshot []byte `db:"previous_snapshot"`
	}
	err := sqlx.GetContext(ctx, q, &row, sqlStr, domain.RunnerExtensionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &row.InstalledExtension, row.PreviousSnapshot, nil
}

func (r *RunnerPrivateAdmissionRepo) currentReportedVersions(ctx context.Context, q sqlx.QueryerContext, wsID uuid.UUID, now time.Time) ([]string, error) {
	var integrationID uuid.UUID
	err := sqlx.GetContext(ctx, q, &integrationID, `
		SELECT id FROM integration_configs
		WHERE workspace_id = $1 AND provider IN ('runner', 'agent_runtime') AND is_active
		ORDER BY CASE WHEN provider = 'runner' THEN 0 ELSE 1 END
		LIMIT 1`, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var rawCfg []byte
	err = sqlx.GetContext(ctx, q, &rawCfg, `
		SELECT config FROM runtime_catalog_revisions
		WHERE integration_id = $1 ORDER BY revision DESC LIMIT 1`, integrationID)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	cat, err := domain.ParseRuntimeCatalog(rawCfg)
	if err != nil {
		return []string{}, nil
	}
	var rows []struct {
		ControllerRef string    `db:"controller_ref"`
		Version       string    `db:"version"`
		ReceivedAt    time.Time `db:"received_at"`
	}
	err = sqlx.SelectContext(ctx, q, &rows, `
		SELECT controller_ref, COALESCE(report->>'version', '') AS version, received_at
		FROM runtime_controller_reports
		WHERE integration_id = $1`, integrationID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, row := range rows {
		ctrl, ok := cat.Controllers[row.ControllerRef]
		if !ok || !ctrl.Enabled || row.Version == "" {
			continue
		}
		maxAge := privateadmission.MaxReportAge
		if ctrl.HeartbeatMaxAgeSeconds > 0 {
			cand := time.Duration(ctrl.HeartbeatMaxAgeSeconds) * time.Second
			if cand < maxAge {
				maxAge = cand
			}
		}
		age := now.Sub(row.ReceivedAt.UTC())
		if age > maxAge || age < -privateadmission.MaxClockSkew {
			continue
		}
		if !seen[row.Version] {
			seen[row.Version] = true
			out = append(out, row.Version)
		}
	}
	sort.Strings(out)
	return out, nil
}

// checkControllerReports enforces that the workspace has an active runner
// integration containing controllerRef (enabled), every active enabled
// controller has a fresh (<=60s) report with a non-empty real version (never
// substituted from installed_extensions), received after requireAfter when set,
// and all enabled controllers report the exact singleton [wantVersion].
func (r *RunnerPrivateAdmissionRepo) checkControllerReports(
	ctx context.Context, q sqlx.QueryerContext, wsID uuid.UUID,
	controllerRef, wantVersion string, requireAfter, now time.Time,
) ([]string, error) {
	var integrationID uuid.UUID
	err := sqlx.GetContext(ctx, q, &integrationID, `
		SELECT id FROM integration_configs
		WHERE workspace_id = $1 AND provider IN ('runner', 'agent_runtime') AND is_active
		ORDER BY CASE WHEN provider = 'runner' THEN 0 ELSE 1 END
		LIMIT 1`, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.ReportMismatch("no active runner runtime integration in workspace")
	}
	if err != nil {
		return nil, err
	}
	var rawCfg []byte
	err = sqlx.GetContext(ctx, q, &rawCfg, `
		SELECT config FROM runtime_catalog_revisions
		WHERE integration_id = $1 ORDER BY revision DESC LIMIT 1`, integrationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.ReportMismatch("no runtime catalog revision found for workspace")
	}
	if err != nil {
		return nil, err
	}
	cat, err := domain.ParseRuntimeCatalog(rawCfg)
	if err != nil {
		return nil, privateadmission.Unavailable("runtime catalog configuration is unreadable")
	}
	targetCtrl, ok := cat.Controllers[controllerRef]
	if !ok || !targetCtrl.Enabled {
		return nil, privateadmission.ReportMismatch("controller_ref %q is not an enabled controller in workspace runtime catalog", controllerRef)
	}

	var rows []struct {
		ControllerRef string    `db:"controller_ref"`
		Version       string    `db:"version"`
		ReceivedAt    time.Time `db:"received_at"`
	}
	err = sqlx.SelectContext(ctx, q, &rows, `
		SELECT controller_ref, COALESCE(report->>'version', '') AS version, received_at
		FROM runtime_controller_reports
		WHERE integration_id = $1`, integrationID)
	if err != nil {
		return nil, err
	}
	byRef := make(map[string]struct {
		version    string
		receivedAt time.Time
	}, len(rows))
	for _, row := range rows {
		byRef[row.ControllerRef] = struct {
			version    string
			receivedAt time.Time
		}{version: row.Version, receivedAt: row.ReceivedAt.UTC()}
	}

	distinct := map[string]bool{}
	for ref, ctrl := range cat.Controllers {
		if !ctrl.Enabled {
			continue
		}
		rep, found := byRef[ref]
		if !found || rep.version == "" {
			return nil, privateadmission.ReportMismatch("missing real controller report version for %q", ref)
		}
		age := now.Sub(rep.receivedAt)
		if age > privateadmission.MaxReportAge || age < -privateadmission.MaxClockSkew {
			return nil, privateadmission.ReportMismatch("controller report for %q is stale or out of clock bounds", ref)
		}
		if !requireAfter.IsZero() && rep.receivedAt.Before(requireAfter.UTC()) {
			return nil, privateadmission.ReportMismatch("controller report for %q predates operation begin", ref)
		}
		distinct[rep.version] = true
	}
	if len(distinct) != 1 || !distinct[wantVersion] {
		got := make([]string, 0, len(distinct))
		for v := range distinct {
			got = append(got, v)
		}
		sort.Strings(got)
		return nil, privateadmission.ReportMismatch("reported controller versions %v do not match required [%s]", got, wantVersion)
	}
	return []string{wantVersion}, nil
}

func matchesGitLabMRLink(link domain.VCSLink, projectPath string, mrIID int64) bool {
	if link.LinkType != domain.VCSLinkTypePR || link.Status != domain.VCSLinkStatusMerged {
		return false
	}
	if link.IsRelatesTo() || link.IsReviewSubject() {
		return false
	}
	wantSuffix := "/" + projectPath + "/-/merge_requests/" + strconv.FormatInt(mrIID, 10)
	if u, err := url.Parse(strings.TrimSpace(link.URL)); err == nil && u.Path != "" {
		cleanPath := strings.TrimRight(u.Path, "/")
		if cleanPath == wantSuffix || strings.HasSuffix(cleanPath, wantSuffix) {
			return true
		}
	}
	wantExt := fmt.Sprintf("%s!%d", projectPath, mrIID)
	return link.ExternalID == wantExt
}

// verifyCanonicalEvidence checks every canonical Mesh DB and object-store
// precondition for subj: cards, owner assignee, merged MR + exact commits,
// assigned independent source reviewer comment (+ digest immutability),
// mode-matched install GO comment (+ digest immutability), and archive bytes
// SHA256 + uploader + valid manifest with no unconsented capabilities.
func (r *RunnerPrivateAdmissionRepo) verifyCanonicalEvidence(
	ctx context.Context,
	q sqlx.QueryerContext,
	policy *privateadmission.Policy,
	subj privateadmission.Subject,
	curManifest json.RawMessage,
	reverify bool,
	expectedPolicySHA, expectedReviewDigest, expectedAuthDigest string,
) (*verifiedEvidence, error) {
	if reverify && expectedPolicySHA != "" && policy.SHA256 != expectedPolicySHA {
		return nil, privateadmission.Unavailable("runner private admission policy changed since admission creation")
	}
	if !policy.AllowsController(subj.ControllerRef) {
		return nil, privateadmission.ActorNotAllowed("controller_ref is not permitted by policy")
	}
	if err := policy.MatchSubject(subj); err != nil {
		return nil, err
	}

	// Verify contract card exists in workspace.
	var contractExists bool
	err := sqlx.GetContext(ctx, q, &contractExists, `
		SELECT EXISTS (
			SELECT 1 FROM tasks t
			JOIN projects p ON p.id = t.project_id
			WHERE t.id = $1 AND p.workspace_id = $2 AND t.deleted_at IS NULL
		)`, subj.ContractCardID, policy.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if !contractExists {
		return nil, privateadmission.PinMismatch("contract_card_id not found in workspace")
	}

	// Verify owner card exists in workspace and is assigned to policy.InstallerID.
	var ownerTask struct {
		AssigneeID   *uuid.UUID `db:"assignee_id"`
		AssigneeType *string    `db:"assignee_type"`
	}
	err = sqlx.GetContext(ctx, q, &ownerTask, `
		SELECT t.assignee_id, t.assignee_type
		FROM tasks t
		JOIN projects p ON p.id = t.project_id
		WHERE t.id = $1 AND p.workspace_id = $2 AND t.deleted_at IS NULL`,
		subj.OwnerCardID, policy.WorkspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.PinMismatch("owner_card_id not found in workspace")
	}
	if err != nil {
		return nil, err
	}
	if ownerTask.AssigneeID == nil || *ownerTask.AssigneeID != policy.InstallerID ||
		ownerTask.AssigneeType == nil || *ownerTask.AssigneeType != "agent" {
		return nil, privateadmission.ActorNotAllowed("owner_card_id must be assigned to the configured installer agent")
	}

	// Resolve the canonical source card from the actual review comment. Install
	// authorization, archive and ownership remain bound to OwnerCardID.
	var srComment struct {
		ID                  uuid.UUID  `db:"id"`
		TaskID              uuid.UUID  `db:"task_id"`
		AuthorID            uuid.UUID  `db:"author_id"`
		AuthorType          string     `db:"author_type"`
		Body                string     `db:"body"`
		UpdatedAt           time.Time  `db:"updated_at"`
		AssigneeID          *uuid.UUID `db:"assignee_id"`
		PreReviewAssigneeID *uuid.UUID `db:"pre_review_assignee_id"`
		ReviewerID          *uuid.UUID `db:"reviewer_id"`
	}
	err = sqlx.GetContext(ctx, q, &srComment, `
		SELECT c.id, c.task_id, c.author_id, c.author_type, c.body, c.updated_at,
		       t.assignee_id, t.pre_review_assignee_id, t.reviewer_id
		FROM comments c
		JOIN tasks t ON t.id = c.task_id
		JOIN projects p ON p.id = t.project_id
		WHERE c.id = $1 AND p.workspace_id = $2 AND t.deleted_at IS NULL`,
		subj.SourceReview.CommentID, policy.WorkspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		if reverify {
			return nil, privateadmission.AdmissionRevoked("canonical source review comment or source card no longer exists in workspace")
		}
		return nil, privateadmission.PinMismatch("source_review.comment_id not found on a source card in workspace")
	}
	if err != nil {
		return nil, err
	}

	// Verify merged MR link on the source card, with exact commit pins.
	var vcsRows []vcsLinkRow
	err = sqlx.SelectContext(ctx, q, &vcsRows, `SELECT `+vcsLinkSelectCols+` FROM vcs_links WHERE task_id = $1`, srComment.TaskID)
	if err != nil {
		return nil, err
	}
	var matchedLink *domain.VCSLink
	var matchedMeta map[string]any
	for i := range vcsRows {
		l := vcsRows[i].toDomain()
		if !matchesGitLabMRLink(l, subj.Release.ProjectPath, subj.Release.MRIID) {
			continue
		}
		var meta map[string]any
		err = json.Unmarshal(l.Metadata, &meta)
		if err != nil {
			continue
		}
		headSHA, _ := meta[domain.VCSLinkMetaHeadSHA].(string)
		mergedSHA, _ := meta[domain.VCSLinkMetaMergedSHA].(string)
		if headSHA == subj.Release.SourceCommit && mergedSHA == subj.Release.MergedCommit {
			matchedLink = &l
			matchedMeta = meta
			break
		}
	}
	if matchedLink == nil {
		return nil, privateadmission.PinMismatch("merged source MR %s!%d with exact source_commit and merged_commit not found on source card", subj.Release.ProjectPath, subj.Release.MRIID)
	}

	// Verify independent assigned source review comment.
	if srComment.AuthorType != "agent" || srComment.AuthorID == uuid.Nil {
		return nil, privateadmission.ActorNotAllowed("source review comment must be authored by an agent")
	}
	sourceAuthorID := srComment.PreReviewAssigneeID
	if sourceAuthorID == nil {
		sourceAuthorID = srComment.AssigneeID
	}
	if sourceAuthorID == nil || *sourceAuthorID == uuid.Nil {
		return nil, privateadmission.ActorNotAllowed("source card must identify its source author")
	}
	if srComment.AuthorID == policy.InstallerID ||
		srComment.AuthorID == *sourceAuthorID {
		return nil, privateadmission.ActorNotAllowed("source reviewer must be independent from the source author")
	}
	err = privateadmission.VerifySourceReviewComment(srComment.Body, subj.SourceReview.HeadSHA)
	if err != nil {
		return nil, err
	}
	// Check reviewer assignment proof on the canonical source card.
	reviewerAssigned := srComment.ReviewerID != nil && *srComment.ReviewerID == srComment.AuthorID
	if !reviewerAssigned && matchedMeta != nil {
		if shipSHA, _ := matchedMeta[domain.VCSLinkMetaShipSHA].(string); shipSHA == subj.Release.SourceCommit {
			if shipSet, ok := matchedMeta[domain.VCSLinkMetaShipSet].(map[string]any); ok {
				if byID, _ := shipSet["by_id"].(string); byID == srComment.AuthorID.String() {
					reviewerAssigned = true
				}
			}
		}
	}
	if !reviewerAssigned {
		err = sqlx.GetContext(ctx, q, &reviewerAssigned, `
			SELECT EXISTS (
				SELECT 1 FROM activity_log
				WHERE workspace_id = $1 AND entity_type = 'task' AND entity_id = $2
				  AND (
					(action = 'task.assigned' AND (changes->'assignee_id'->>'new' = $3 OR changes->>'assignee_id' = $3))
					OR (action = 'task.updated' AND changes->'reviewer_id'->>'new' = $3)
				  )
			)`, policy.WorkspaceID, srComment.TaskID, srComment.AuthorID.String())
		if err != nil {
			return nil, err
		}
	}
	if !reviewerAssigned {
		return nil, privateadmission.ActorNotAllowed("source reviewer was not assigned as reviewer on source card")
	}
	srDigest := privateadmission.SourceReviewDigest(srComment.TaskID, srComment.ID, srComment.AuthorID, srComment.UpdatedAt, srComment.Body)
	if reverify && expectedReviewDigest != "" && srDigest != expectedReviewDigest {
		// Admissions issued before source-card support implicitly pinned the
		// owner card. Accept their original digest only on that same card; never
		// upgrade it or allow legacy evidence to acquire a new source binding.
		legacyDigest := privateadmission.CommentDigest(srComment.ID, srComment.AuthorID, srComment.UpdatedAt, srComment.Body)
		if srComment.TaskID != subj.OwnerCardID || legacyDigest != expectedReviewDigest {
			return nil, privateadmission.PinMismatch("canonical source review comment or source card was modified after admission creation")
		}
		srDigest = expectedReviewDigest
	}

	// Verify install authorization comment (issuer-authored, mode-matched, exact pins).
	var authComment struct {
		ID         uuid.UUID `db:"id"`
		AuthorID   uuid.UUID `db:"author_id"`
		AuthorType string    `db:"author_type"`
		Body       string    `db:"body"`
		UpdatedAt  time.Time `db:"updated_at"`
	}
	err = sqlx.GetContext(ctx, q, &authComment, `
		SELECT id, author_id, author_type, body, updated_at
		FROM comments
		WHERE id = $1 AND task_id = $2`, subj.InstallAuthorizationCommentID, subj.OwnerCardID)
	if errors.Is(err, sql.ErrNoRows) {
		if reverify {
			return nil, privateadmission.AdmissionRevoked("canonical install authorization comment no longer exists")
		}
		return nil, privateadmission.InstallAuthMissing("install_authorization_comment_id not found on owner card")
	}
	if err != nil {
		return nil, err
	}
	if authComment.AuthorType != "agent" || authComment.AuthorID != policy.IssuerID {
		return nil, privateadmission.InstallAuthMissing("install authorization comment must be authored by the configured issuer")
	}
	err = privateadmission.VerifyInstallAuthorizationComment(
		authComment.Body, policy.Mode,
		subj.Release.Version, subj.Release.SourceCommit, subj.Provenance.ArchiveSHA256,
		subj.ControllerRef, policy.InstanceBinding, policy.ExpectedAPIReadyRef,
	)
	if err != nil {
		return nil, err
	}
	authDigest := privateadmission.CommentDigest(authComment.ID, authComment.AuthorID, authComment.UpdatedAt, authComment.Body)
	var apiReadyDigest string
	if policy.Mode == privateadmission.PolicyModeProd {
		readyTaskID, readyCommentID, refErr := privateadmission.ParseAPIReadyReference(policy.ExpectedAPIReadyRef)
		if refErr != nil {
			return nil, refErr
		}
		if readyTaskID != subj.ContractCardID {
			return nil, privateadmission.InstallAuthMissing("API-ready receipt must belong to the contract card")
		}
		var readyComment struct {
			ID         uuid.UUID `db:"id"`
			AuthorID   uuid.UUID `db:"author_id"`
			AuthorType string    `db:"author_type"`
			Body       string    `db:"body"`
			UpdatedAt  time.Time `db:"updated_at"`
		}
		err = sqlx.GetContext(ctx, q, &readyComment, `
			SELECT id, author_id, author_type, body, updated_at FROM comments
			WHERE id = $1 AND task_id = $2`, readyCommentID, readyTaskID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, privateadmission.InstallAuthMissing("canonical API-ready receipt not found on contract card")
		}
		if err != nil {
			return nil, err
		}
		if readyComment.AuthorType != "agent" || readyComment.AuthorID != policy.IssuerID {
			return nil, privateadmission.InstallAuthMissing("API-ready receipt must be published by the configured issuer")
		}
		if readyErr := privateadmission.VerifyAPIReadyComment(readyComment.Body); readyErr != nil {
			return nil, readyErr
		}
		apiReadyDigest = privateadmission.CommentDigest(readyComment.ID, readyComment.AuthorID, readyComment.UpdatedAt, readyComment.Body)
		// Production authorization binds both the GO and its canonical API-ready
		// receipt revision. Reverification detects edits to either comment without
		// changing the frozen HTTP DTO or allowing a cached preflight to switch.
		sum := sha256.Sum256([]byte(authDigest + ":" + apiReadyDigest))
		authDigest = hex.EncodeToString(sum[:])
	}
	if reverify && expectedAuthDigest != "" && authDigest != expectedAuthDigest {
		return nil, privateadmission.AdmissionRevoked("canonical install authorization or API-ready receipt was modified after admission creation")
	}

	// Verify private source archive artifact ownership, real bytes SHA256, and manifest.
	// FOR KEY SHARE serializes with ArtifactRepo.DeleteWithStorage (FOR UPDATE) so
	// object bytes cannot be deleted between verification and FK commit.
	var archRow artifactRow
	err = sqlx.GetContext(ctx, q, &archRow, `SELECT `+artifactSelectCols+` FROM artifacts WHERE id = $1 AND task_id = $2 FOR KEY SHARE`,
		subj.Provenance.ArchiveArtifactID, subj.OwnerCardID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.PinMismatch("archive_artifact_id not found on owner card")
	}
	if err != nil {
		return nil, err
	}
	if archRow.UploadedByType != domain.UploaderTypeAgent || archRow.UploadedBy != policy.InstallerID {
		return nil, privateadmission.ActorNotAllowed("private source archive must be uploaded by the configured installer agent")
	}
	archiveBytes, err := r.bytes.ReadArtifactBytes(ctx, archRow.StorageKey, privateadmission.MaxArchiveBytes)
	if err != nil {
		return nil, privateadmission.Unavailable("private source archive bytes are unavailable")
	}
	targetManifest, targetManifestSHA, err := privateadmission.VerifySourceArchive(
		archiveBytes, subj.Provenance.ArchiveSHA256, subj.ExtensionID, subj.Release.Version, curManifest,
	)
	if err != nil {
		return nil, err
	}

	return &verifiedEvidence{
		ReviewerID:         srComment.AuthorID,
		SourceCardID:       srComment.TaskID,
		SourceReviewDigest: srDigest,
		InstallAuthDigest:  authDigest,
		APIReadyDigest:     apiReadyDigest,
		TargetManifest:     targetManifest,
		TargetManifestSHA:  targetManifestSHA,
	}, nil
}

func (r *RunnerPrivateAdmissionRepo) verifyReceiptArtifact(
	ctx context.Context,
	q sqlx.QueryerContext,
	artifactID, ownerCardID, expectedUploader uuid.UUID,
	wantKind string,
	adm *admissionRow,
	op *operationRow,
	subj privateadmission.Subject,
	reqObserved, wantObserved privateadmission.ObservedRuntime,
	serverNow time.Time,
) (rawBytes []byte, bytesSHA string, err error) {
	// FOR KEY SHARE serializes with ArtifactRepo.DeleteWithStorage (FOR UPDATE) so
	// receipt artifact bytes cannot be deleted between verification and FK commit.
	var art artifactRow
	err = sqlx.GetContext(ctx, q, &art, `SELECT `+artifactSelectCols+` FROM artifacts WHERE id = $1 AND task_id = $2 FOR KEY SHARE`,
		artifactID, ownerCardID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", privateadmission.PinMismatch("receipt artifact not found on owner card")
	}
	if err != nil {
		return nil, "", err
	}
	if art.UploadedByType != domain.UploaderTypeAgent || art.UploadedBy != expectedUploader {
		return nil, "", privateadmission.ActorNotAllowed("receipt artifact uploader does not match authorized actor")
	}
	mediaType := strings.TrimSpace(strings.Split(art.MimeType, ";")[0])
	if mediaType != "application/json" {
		return nil, "", privateadmission.Invalid("receipt artifact mime_type must be application/json")
	}
	rawBytes, err = r.bytes.ReadArtifactBytes(ctx, art.StorageKey, privateadmission.MaxReceiptBytes)
	if err != nil {
		return nil, "", privateadmission.Unavailable("receipt artifact bytes are unavailable")
	}
	sum := sha256.Sum256(rawBytes)
	bytesSHA = hex.EncodeToString(sum[:])

	env, err := privateadmission.ParseInstallerReceipt(rawBytes)
	if err != nil {
		return nil, "", err
	}
	if err := privateadmission.ValidateInstallerReceiptSemantics(
		env, wantKind, ownerCardID, adm.ID, adm.AdmissionSHA256, op.ID,
		subj.Release.SourceCommit, subj.Provenance.ArchiveSHA256, op.RollbackAnchorSHA256,
		reqObserved, wantObserved, op.CreatedAt.UTC(), serverNow,
	); err != nil {
		return nil, "", err
	}
	return rawBytes, bytesSHA, nil
}

// Submit registers an immutable private bootstrap admission (issuer only).
func (r *RunnerPrivateAdmissionRepo) Submit(
	ctx context.Context, wsID, actorID uuid.UUID, idempKey string,
	subj privateadmission.Subject, reqSHA string,
) (*privateadmission.AdmissionResponse, int, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, 0, err
	}
	if !policy.IsIssuer(actorID) {
		return nil, 0, privateadmission.ActorNotAllowed("only the configured issuer may submit private admissions")
	}
	if idempKey == "" {
		return nil, 0, privateadmission.Invalid("Idempotency-Key header is required")
	}
	admSHA, err := privateadmission.ComputeAdmissionSHA256(subj, policy)
	if err != nil {
		return nil, 0, err
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	// Serialize the exact idempotency scope before lookup. Different valid
	// subjects can share a key, so the subject-deduplication lock alone cannot
	// prevent two empty lookups and two committed admissions.
	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(
		jsonb_build_array('runner-private-admission:idempotency', $1::text, $2::text, $3::text, 'POST', 'admissions', $4::text)::text, 0))`,
		policy.InstanceBinding, policy.WorkspaceID.String(), actorID.String(), idempKey)
	if err != nil {
		return nil, 0, err
	}

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runner-private-admission:submit:' || $1 || ':' || $2, 0))`, wsID.String(), admSHA)
	if err != nil {
		return nil, 0, err
	}

	// Idempotency check by key first.
	var prev *idempotencyRow
	prev, err = r.lookupIdempotency(ctx, tx, policy, actorID, "admissions", idempKey)
	if err != nil {
		return nil, 0, err
	} else if prev != nil {
		if prev.RequestSHA256 != reqSHA {
			return nil, 0, privateadmission.IdempotencyConflict("Idempotency-Key was already used with a different payload")
		}
		var out privateadmission.AdmissionResponse
		err = json.Unmarshal(prev.ResponseBody, &out)
		if err != nil {
			return nil, 0, err
		}
		// Refresh live status/revision so a revoked admission never replays as active.
		if prev.AdmissionID != nil {
			var live struct {
				Status        string    `db:"status"`
				Revision      int64     `db:"revision"`
				LastReceiptID uuid.UUID `db:"last_receipt_id"`
			}
			if gerr := tx.GetContext(ctx, &live, `SELECT status, revision, last_receipt_id FROM runner_private_admissions WHERE id = $1`, *prev.AdmissionID); gerr == nil {
				out.Status = live.Status
				out.Revision = live.Revision
			}
		}
		out.Replayed = true
		return &out, 200, nil
	}

	// Subject deduplication: a new Idempotency-Key for an existing immutable
	// subject (even if revoked) returns the existing admission without creating
	// a second one or reviving a revoked admission.
	var existing admissionRow
	err = tx.GetContext(ctx, &existing, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE instance_binding = $1 AND workspace_id = $2 AND admission_sha256 = $3`,
		policy.InstanceBinding, policy.WorkspaceID, admSHA)
	if err == nil {
		var existingSubj privateadmission.Subject
		if uerr := json.Unmarshal(existing.Subject, &existingSubj); uerr != nil {
			return nil, 0, uerr
		}
		resp := &privateadmission.AdmissionResponse{
			SchemaVersion:      existing.SchemaVersion,
			AdmissionID:        existing.ID,
			AdmissionSHA256:    existing.AdmissionSHA256,
			Revision:           existing.Revision,
			Status:             existing.Status,
			InstanceBinding:    existing.InstanceBinding,
			WorkspaceID:        existing.WorkspaceID,
			IssuerID:           existing.IssuerID,
			InstallerID:        existing.InstallerID,
			RecoveryOperatorID: existing.RecoveryOperatorID,
			ReviewerID:         existing.ReviewerID,
			Subject:            existingSubj,
			ReceiptID:          existing.InitialReceiptID,
			Replayed:           true,
			CreatedAt:          existing.CreatedAt.UTC(),
		}
		err = r.saveIdempotency(ctx, tx, policy, actorID, "admissions", idempKey, reqSHA, nil, 200, resp, &existing.ID, nil, &existing.InitialReceiptID)
		if err != nil {
			return nil, 0, err
		}
		err = tx.Commit()
		if err != nil {
			return nil, 0, err
		}
		return resp, 200, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, 0, err
	}

	// Load current installed runner row to capture baseline snapshot and validate manifest capabilities.
	installed, _, err := r.loadInstalledRunner(ctx, tx, false)
	if err != nil {
		return nil, 0, err
	}
	if installed == nil {
		return nil, 0, privateadmission.RollbackAnchorMissing("agent-runner is not installed; baseline metadata is missing")
	}
	if installed.Source != domain.ExtensionSourceCatalog {
		return nil, 0, privateadmission.PinMismatch("current installed agent-runner source %q is unsupported; baseline must be a catalog release", installed.Source)
	}

	ev, err := r.verifyCanonicalEvidence(ctx, tx, policy, subj, installed.Manifest, false, "", "", "")
	if err != nil {
		return nil, 0, err
	}

	now := r.now()
	reported, err := r.currentReportedVersions(ctx, tx, wsID, now)
	if err != nil {
		return nil, 0, err
	}
	baselineSnap := privateadmission.MetadataSnapshot{
		Revision:          installed.MetadataRevision,
		CurrentVersion:    installed.Version,
		CurrentCommit:     installed.CommitSHA,
		ReportedVersions:  reported,
		Pending:           installed.PrivatePending,
		CurrentProvenance: installed.PrivateProvenance,
	}
	baselineJSON, err := json.Marshal(baselineSnap)
	if err != nil {
		return nil, 0, err
	}
	subjJSON, err := json.Marshal(subj)
	if err != nil {
		return nil, 0, err
	}

	admID := uuid.New()
	receiptID := uuid.New()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admissions (
			id, schema_version, instance_binding, workspace_id, extension_id, controller_ref,
			contract_card_id, owner_card_id, issuer_id, installer_id, recovery_operator_id, reviewer_id,
			admission_sha256, policy_sha256, policy_mode, revision, status, subject,
			archive_artifact_id, archive_sha256, target_manifest, target_manifest_sha256,
			source_review_comment_id, source_review_digest, install_auth_comment_id, install_auth_digest,
			baseline_snapshot, baseline_metadata_revision, initial_receipt_id, last_receipt_id,
			created_at, updated_at
		) VALUES (
			$1,1,$2,$3,$4,$5,
			$6,$7,$8,$9,$10,$11,
			$12,$13,$14,1,$15,$16,
			$17,$18,$19,$20,
			$21,$22,$23,$24,
			$25,$26,$27,$27,
			$28,$28
		)`,
		admID, policy.InstanceBinding, policy.WorkspaceID, subj.ExtensionID, subj.ControllerRef,
		subj.ContractCardID, subj.OwnerCardID, actorID, policy.InstallerID, policy.RecoveryOperatorID, ev.ReviewerID,
		admSHA, policy.SHA256, policy.Mode, privateadmission.AdmissionStatusActive, subjJSON,
		subj.Provenance.ArchiveArtifactID, subj.Provenance.ArchiveSHA256, []byte(ev.TargetManifest), ev.TargetManifestSHA,
		subj.SourceReview.CommentID, ev.SourceReviewDigest, subj.InstallAuthorizationCommentID, ev.InstallAuthDigest,
		baselineJSON, installed.MetadataRevision, receiptID, now,
	)
	if err != nil {
		return nil, 0, err
	}

	evSnap, _ := json.Marshal(map[string]any{
		"source_card_id":               ev.SourceCardID,
		"source_review_digest":         ev.SourceReviewDigest,
		"install_authorization_digest": ev.InstallAuthDigest,
		"api_ready_ref":                policy.ExpectedAPIReadyRef,
		"api_ready_digest":             ev.APIReadyDigest,
		"archive_sha256":               subj.Provenance.ArchiveSHA256,
		"target_manifest_sha256":       ev.TargetManifestSHA,
		"policy_sha256":                policy.SHA256,
	})
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,NULL,$3,$4,$5,'agent',$6,1,$7,$8,$9,$10,$11,NULL,$12)`,
		receiptID, admID, policy.WorkspaceID, privateadmission.ReceiptActionSubmit, actorID,
		privateadmission.AdmissionStatusActive, installed.MetadataRevision,
		subj.Provenance.ArchiveArtifactID, subj.Provenance.ArchiveSHA256,
		evSnap, baselineJSON, now,
	)
	if err != nil {
		return nil, 0, err
	}

	resp := &privateadmission.AdmissionResponse{
		SchemaVersion:      privateadmission.SchemaVersion,
		AdmissionID:        admID,
		AdmissionSHA256:    admSHA,
		Revision:           1,
		Status:             privateadmission.AdmissionStatusActive,
		InstanceBinding:    policy.InstanceBinding,
		WorkspaceID:        policy.WorkspaceID,
		IssuerID:           actorID,
		InstallerID:        policy.InstallerID,
		RecoveryOperatorID: policy.RecoveryOperatorID,
		ReviewerID:         ev.ReviewerID,
		Subject:            subj,
		ReceiptID:          receiptID,
		Replayed:           false,
		CreatedAt:          now,
	}
	err = r.saveIdempotency(ctx, tx, policy, actorID, "admissions", idempKey, reqSHA, nil, 201, resp, &admID, nil, &receiptID)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return resp, 201, nil
}

// maybeExpireOperationTx lazily transitions an overdue installing operation to
// recovery_required with a system deadline_expired receipt, keeping
// operation.metadata_revision == installed_extensions.metadata_revision.
// It serializes with concurrent GETs and mutations via the runner advisory lock
// and row-level FOR UPDATE re-reads so at most one expiry transition commits.
func (r *RunnerPrivateAdmissionRepo) maybeExpireOperationTx(
	ctx context.Context, tx *sqlx.Tx, adm *admissionRow, op *operationRow, now time.Time,
) (bool, error) {
	if op == nil || op.State != privateadmission.OperationStateInstalling || !now.After(op.ReconcileDeadline.UTC()) {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runner-private-admission:agent-runner', 0))`); err != nil {
		return false, err
	}
	var freshAdm admissionRow
	if err := tx.GetContext(ctx, &freshAdm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 FOR UPDATE`, adm.ID); err != nil {
		return false, err
	}
	*adm = freshAdm
	var freshOp operationRow
	if err := tx.GetContext(ctx, &freshOp, `SELECT `+operationSelectCols+` FROM runner_private_admission_operations WHERE id = $1 FOR UPDATE`, op.ID); err != nil {
		return false, err
	}
	*op = freshOp
	if op.State != privateadmission.OperationStateInstalling || !now.After(op.ReconcileDeadline.UTC()) {
		return false, nil
	}
	installed, _, err := r.loadInstalledRunner(ctx, tx, true)
	if err != nil {
		return false, err
	}
	newMetaRev := op.MetadataRevision
	if installed != nil && installed.MetadataRevision == op.MetadataRevision &&
		installed.PrivateOperationID != nil && *installed.PrivateOperationID == op.ID {
		newMetaRev = installed.MetadataRevision + 1
		_, err = tx.ExecContext(ctx, `
			UPDATE installed_extensions
			SET metadata_revision = $2, private_pending = true, updated_at = $3
			WHERE extension_id = $1`, domain.RunnerExtensionID, newMetaRev, now)
		if err != nil {
			return false, err
		}
	}
	receiptID := uuid.New()
	_, err = tx.ExecContext(ctx, `
		UPDATE runner_private_admission_operations
		SET state = $2, metadata_revision = $3, last_receipt_id = $4, updated_at = $5
		WHERE id = $1`, op.ID, privateadmission.OperationStateRecoveryRequired, newMetaRev, receiptID, now)
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,$3,$4,$5,NULL,'system',$6,$7,$8,NULL,NULL,'{"reason":"reconcile_deadline_expired"}'::jsonb,$9,$10,$11)`,
		receiptID, adm.ID, op.ID, adm.WorkspaceID, privateadmission.ReceiptActionDeadlineExpired,
		privateadmission.OperationStateRecoveryRequired, adm.Revision, newMetaRev,
		op.BeforeSnapshot, op.AfterSnapshot, now)
	if err != nil {
		return false, err
	}
	op.State = privateadmission.OperationStateRecoveryRequired
	op.MetadataRevision = newMetaRev
	op.LastReceiptID = receiptID
	op.UpdatedAt = now
	return true, nil
}

// GetAdmission returns the full admission readback DTO (issuer, installer, or recovery operator).
func (r *RunnerPrivateAdmissionRepo) GetAdmission(
	ctx context.Context, wsID, actorID, admissionID uuid.UUID,
) (*privateadmission.AdmissionGetResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.CanRead(actorID) {
		return nil, privateadmission.ActorNotAllowed("actor is not authorized to read private admissions")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}

	var op operationRow
	var opPtr *operationRow
	err = tx.GetContext(ctx, &op, `SELECT `+operationSelectCols+` FROM runner_private_admission_operations WHERE admission_id = $1`, adm.ID)
	if err == nil {
		opPtr = &op
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	now := r.now()
	expired, err := r.maybeExpireOperationTx(ctx, tx, &adm, opPtr, now)
	if err != nil {
		return nil, err
	}
	if expired {
		err = tx.Commit()
		if err != nil {
			return nil, err
		}
	} else {
		_ = tx.Rollback()
	}

	var subj privateadmission.Subject
	err = json.Unmarshal(adm.Subject, &subj)
	if err != nil {
		return nil, err
	}

	installed, _, err := r.loadInstalledRunner(ctx, r.db, false)
	if err != nil {
		return nil, err
	}
	reported, err := r.currentReportedVersions(ctx, r.db, wsID, now)
	if err != nil {
		return nil, err
	}
	curMeta := privateadmission.MetadataSnapshot{
		ReportedVersions: reported,
	}
	var curManifest json.RawMessage
	if installed != nil {
		curMeta.Revision = installed.MetadataRevision
		curMeta.CurrentVersion = installed.Version
		curMeta.CurrentCommit = installed.CommitSHA
		curMeta.Pending = installed.PrivatePending
		curMeta.CurrentProvenance = installed.PrivateProvenance
		curManifest = installed.Manifest
	}

	evStatus := privateadmission.EvidenceStatus{
		Valid:                      true,
		CheckedAt:                  now,
		SourceReviewDigest:         adm.SourceReviewDigest,
		InstallAuthorizationDigest: adm.InstallAuthDigest,
		ArchiveSHA256:              adm.ArchiveSHA256,
		PolicySHA256:               adm.PolicySHA256,
	}
	if _, verr := r.verifyCanonicalEvidence(ctx, r.db, policy, subj, curManifest, true, adm.PolicySHA256, adm.SourceReviewDigest, adm.InstallAuthDigest); verr != nil {
		evStatus.Valid = false
		msg := verr.Error()
		evStatus.Reason = &msg
	}

	ops := []privateadmission.OperationSummary{}
	if opPtr != nil {
		ops = append(ops, privateadmission.OperationSummary{
			OperationID:              opPtr.ID,
			State:                    opPtr.State,
			MetadataRevision:         opPtr.MetadataRevision,
			BaselineMetadataRevision: opPtr.BaselineMetadataRevision,
			SwitchNotAfter:           opPtr.SwitchNotAfter.UTC(),
			ReconcileDeadline:        opPtr.ReconcileDeadline.UTC(),
			ReceiptID:                opPtr.LastReceiptID,
		})
	}

	return &privateadmission.AdmissionGetResponse{
		SchemaVersion:      adm.SchemaVersion,
		AdmissionID:        adm.ID,
		AdmissionSHA256:    adm.AdmissionSHA256,
		Revision:           adm.Revision,
		Status:             adm.Status,
		InstanceBinding:    adm.InstanceBinding,
		WorkspaceID:        adm.WorkspaceID,
		IssuerID:           adm.IssuerID,
		InstallerID:        adm.InstallerID,
		RecoveryOperatorID: adm.RecoveryOperatorID,
		ReviewerID:         adm.ReviewerID,
		Subject:            subj,
		ReceiptID:          adm.LastReceiptID,
		CreatedAt:          adm.CreatedAt.UTC(),
		RevokedAt:          utcPtr(adm.RevokedAt),
		RevokedBy:          adm.RevokedBy,
		RevokeReason:       adm.RevokeReason,
		EvidenceStatus:     evStatus,
		CurrentMetadata:    curMeta,
		Operations:         ops,
	}, nil
}

// Revoke revokes an admission (issuer only). Revoke before begin blocks begin;
// revoke after begin moves an installing/installed operation to recovery_required.
func (r *RunnerPrivateAdmissionRepo) Revoke(
	ctx context.Context, wsID, actorID, admissionID uuid.UUID,
	idempKey string, req privateadmission.RevokeRequest, reqSHA string,
) (*privateadmission.RevokeResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.IsIssuer(actorID) {
		return nil, privateadmission.ActorNotAllowed("only the configured issuer may revoke private admissions")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runner-private-admission:agent-runner', 0))`)
	if err != nil {
		return nil, err
	}

	resourceKey := "revoke:" + admissionID.String()
	var prev *idempotencyRow
	prev, err = r.lookupIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey)
	if err != nil {
		return nil, err
	} else if prev != nil {
		if prev.RequestSHA256 != reqSHA {
			return nil, privateadmission.IdempotencyConflict("Idempotency-Key was already used with a different revoke payload")
		}
		var out privateadmission.RevokeResponse
		err = json.Unmarshal(prev.ResponseBody, &out)
		if err != nil {
			return nil, err
		}
		out.Replayed = true
		return &out, nil
	}

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}

	// Idempotent repeat of an identical revoke even without matching key.
	if adm.Status == privateadmission.AdmissionStatusRevoked {
		if adm.RevokeReason != nil && *adm.RevokeReason == req.Reason &&
			(req.ExpectedAdmissionRevision == adm.Revision || req.ExpectedAdmissionRevision == adm.Revision-1) {
			resp := &privateadmission.RevokeResponse{
				SchemaVersion:   privateadmission.SchemaVersion,
				AdmissionID:     adm.ID,
				AdmissionSHA256: adm.AdmissionSHA256,
				Revision:        adm.Revision,
				Status:          adm.Status,
				RevokedAt:       utcPtr(adm.RevokedAt),
				RevokedBy:       adm.RevokedBy,
				RevokeReason:    adm.RevokeReason,
				ReceiptID:       adm.LastReceiptID,
				Replayed:        true,
			}
			err = r.saveIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey, reqSHA, nil, 200, resp, &adm.ID, nil, &adm.LastReceiptID)
			if err != nil {
				return nil, err
			}
			err = tx.Commit()
			if err != nil {
				return nil, err
			}
			return resp, nil
		}
		return nil, privateadmission.RevisionConflict("admission is already revoked at revision %d", adm.Revision)
	}

	if req.ExpectedAdmissionRevision != adm.Revision {
		return nil, privateadmission.RevisionConflict("expected_admission_revision %d does not match current revision %d", req.ExpectedAdmissionRevision, adm.Revision)
	}

	now := r.now()
	newAdmRev := adm.Revision + 1
	receiptID := uuid.New()

	var op operationRow
	var opPtr *operationRow
	err = tx.GetContext(ctx, &op, `SELECT `+operationSelectCols+` FROM runner_private_admission_operations WHERE admission_id = $1 FOR UPDATE`, adm.ID)
	if err == nil {
		opPtr = &op
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	installed, _, err := r.loadInstalledRunner(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	metaRev := int64(1)
	if installed != nil {
		metaRev = installed.MetadataRevision
	}

	receiptState := privateadmission.AdmissionStatusRevoked
	var opID *uuid.UUID
	var beforeSnap, afterSnap []byte

	if opPtr != nil {
		opID = &opPtr.ID
		beforeSnap = opPtr.BeforeSnapshot
		afterSnap = opPtr.AfterSnapshot
		switch opPtr.State {
		case privateadmission.OperationStateInstalling, privateadmission.OperationStateInstalled:
			if installed != nil && installed.MetadataRevision == opPtr.MetadataRevision &&
				installed.PrivateOperationID != nil && *installed.PrivateOperationID == opPtr.ID {
				metaRev = installed.MetadataRevision + 1
				_, err = tx.ExecContext(ctx, `
					UPDATE installed_extensions
					SET metadata_revision = $2, private_pending = true, updated_at = $3
					WHERE extension_id = $1`, domain.RunnerExtensionID, metaRev, now)
				if err != nil {
					return nil, err
				}
			} else {
				metaRev = opPtr.MetadataRevision
			}
			receiptState = privateadmission.OperationStateRecoveryRequired
			_, err = tx.ExecContext(ctx, `
				UPDATE runner_private_admission_operations
				SET state = $2, metadata_revision = $3, last_receipt_id = $4, updated_at = $5
				WHERE id = $1`, opPtr.ID, privateadmission.OperationStateRecoveryRequired, metaRev, receiptID, now)
			if err != nil {
				return nil, err
			}
		case privateadmission.OperationStateRecoveryRequired:
			metaRev = opPtr.MetadataRevision
			receiptState = privateadmission.OperationStateRecoveryRequired
			_, err = tx.ExecContext(ctx, `
				UPDATE runner_private_admission_operations
				SET last_receipt_id = $2, updated_at = $3
				WHERE id = $1`, opPtr.ID, receiptID, now)
			if err != nil {
				return nil, err
			}
		case privateadmission.OperationStateRolledBack:
			metaRev = opPtr.MetadataRevision
			receiptState = privateadmission.OperationStateRolledBack
		}
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE runner_private_admissions
		SET status = $2, revision = $3, revoked_at = $4, revoked_by = $5, revoke_reason = $6,
		    last_receipt_id = $7, updated_at = $4
		WHERE id = $1`,
		adm.ID, privateadmission.AdmissionStatusRevoked, newAdmRev, now, actorID, req.Reason, receiptID)
	if err != nil {
		return nil, err
	}

	evSnap, _ := json.Marshal(map[string]any{"reason": req.Reason})
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,'agent',$7,$8,$9,NULL,NULL,$10,$11,$12,$13)`,
		receiptID, adm.ID, opID, wsID, privateadmission.ReceiptActionRevoke, actorID,
		receiptState, newAdmRev, metaRev, evSnap, beforeSnap, afterSnap, now)
	if err != nil {
		return nil, err
	}

	reasonCopy := req.Reason
	resp := &privateadmission.RevokeResponse{
		SchemaVersion:   privateadmission.SchemaVersion,
		AdmissionID:     adm.ID,
		AdmissionSHA256: adm.AdmissionSHA256,
		Revision:        newAdmRev,
		Status:          privateadmission.AdmissionStatusRevoked,
		RevokedAt:       &now,
		RevokedBy:       &actorID,
		RevokeReason:    &reasonCopy,
		ReceiptID:       receiptID,
		Replayed:        false,
	}
	err = r.saveIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey, reqSHA, nil, 200, resp, &adm.ID, opID, &receiptID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return resp, nil
}

// Preflight performs a read-only check before begin and issues a 30s preflight receipt.
func (r *RunnerPrivateAdmissionRepo) Preflight(
	ctx context.Context, wsID, actorID, admissionID uuid.UUID, req privateadmission.PreflightRequest,
) (*privateadmission.PreflightResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.IsInstaller(actorID) {
		return nil, privateadmission.ActorNotAllowed("only the configured installer may run preflight")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}
	if adm.Status == privateadmission.AdmissionStatusRevoked {
		return nil, privateadmission.AdmissionRevoked("private admission has been revoked")
	}

	var existingOpCount int
	err = tx.GetContext(ctx, &existingOpCount, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id = $1`, adm.ID)
	if err != nil {
		return nil, err
	}
	if existingOpCount > 0 {
		return nil, privateadmission.AdmissionConsumed("private admission has already been consumed by an operation")
	}

	var otherActive int
	err = tx.GetContext(ctx, &otherActive, `SELECT count(*) FROM runner_private_admission_operations WHERE extension_id = $1 AND state IN ('installing', 'recovery_required')`, domain.RunnerExtensionID)
	if err != nil {
		return nil, err
	}
	if otherActive > 0 {
		return nil, privateadmission.OperationInProgress("another private admission operation is in progress")
	}

	if req.ExpectedAdmissionSHA256 != adm.AdmissionSHA256 {
		return nil, privateadmission.PinMismatch("expected_admission_sha256 does not match admission")
	}
	if req.ExpectedAdmissionRevision != adm.Revision {
		return nil, privateadmission.RevisionConflict("expected_admission_revision %d does not match current revision %d", req.ExpectedAdmissionRevision, adm.Revision)
	}

	var subj privateadmission.Subject
	err = json.Unmarshal(adm.Subject, &subj)
	if err != nil {
		return nil, err
	}
	if req.ObservedRuntime.Version != subj.Baseline.Version || req.ObservedRuntime.SourceCommit != subj.Baseline.SourceCommit {
		return nil, privateadmission.PinMismatch("observed_runtime does not match admission baseline")
	}

	installed, _, err := r.loadInstalledRunner(ctx, tx, false)
	if err != nil {
		return nil, err
	}
	if installed == nil {
		return nil, privateadmission.RollbackAnchorMissing("agent-runner installed metadata row is missing")
	}
	if installed.PrivatePending || installed.PrivateOperationID != nil {
		return nil, privateadmission.OperationInProgress("agent-runner has an active private operation")
	}
	if installed.MetadataRevision != req.ExpectedMetadataRevision {
		return nil, privateadmission.RevisionConflict("expected_metadata_revision %d does not match current metadata revision %d", req.ExpectedMetadataRevision, installed.MetadataRevision)
	}
	if installed.Version != subj.Baseline.Version || installed.CommitSHA != subj.Baseline.SourceCommit {
		return nil, privateadmission.PinMismatch("current installed metadata does not match admission baseline")
	}
	if installed.Source != domain.ExtensionSourceCatalog {
		return nil, privateadmission.PinMismatch("current installed agent-runner source %q is unsupported; baseline must be a catalog release", installed.Source)
	}

	_, err = r.verifyCanonicalEvidence(ctx, tx, policy, subj, installed.Manifest, true, adm.PolicySHA256, adm.SourceReviewDigest, adm.InstallAuthDigest)
	if err != nil {
		return nil, err
	}

	now := r.now()
	_, err = r.checkControllerReports(ctx, tx, wsID, subj.ControllerRef, subj.Baseline.Version, time.Time{}, now)
	if err != nil {
		return nil, err
	}

	receiptID := uuid.New()
	validUntil := now.Add(privateadmission.PreflightTTL)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_preflights (
			receipt_id, admission_id, workspace_id, actor_id,
			expected_admission_sha256, expected_admission_revision, expected_metadata_revision,
			observed_version, observed_source_commit, rollback_anchor_sha256,
			checked_at, valid_until
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		receiptID, adm.ID, wsID, actorID,
		req.ExpectedAdmissionSHA256, req.ExpectedAdmissionRevision, req.ExpectedMetadataRevision,
		req.ObservedRuntime.Version, req.ObservedRuntime.SourceCommit, req.RollbackAnchorSHA256,
		now, validUntil)
	if err != nil {
		return nil, err
	}

	evSnap, _ := json.Marshal(map[string]any{
		"rollback_anchor_sha256": req.RollbackAnchorSHA256,
		"observed_runtime":       req.ObservedRuntime,
		"valid_until":            validUntil.Format(time.RFC3339Nano),
	})
	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,NULL,$3,$4,$5,'agent','ready',$6,$7,NULL,NULL,$8,NULL,NULL,$9)`,
		receiptID, adm.ID, wsID, privateadmission.ReceiptActionPreflight, actorID,
		adm.Revision, installed.MetadataRevision, evSnap, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return &privateadmission.PreflightResponse{
		Ready:             true,
		AdmissionID:       adm.ID,
		AdmissionSHA256:   adm.AdmissionSHA256,
		AdmissionRevision: adm.Revision,
		MetadataRevision:  installed.MetadataRevision,
		CheckedAt:         now,
		ValidUntil:        validUntil,
		InstanceBinding:   policy.InstanceBinding,
		ControllerRef:     subj.ControllerRef,
		ReceiptID:         receiptID,
	}, nil
}

// BeginOperation consumes the admission, captures immutable baseline metadata,
// marks installed_extensions private_pending=true, and opens the single
// installation operation (installer only).
func (r *RunnerPrivateAdmissionRepo) BeginOperation(
	ctx context.Context, wsID, actorID, admissionID uuid.UUID,
	idempKey string, req privateadmission.BeginRequest, reqSHA string,
) (*privateadmission.BeginOperationResponse, int, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, 0, err
	}
	if !policy.IsInstaller(actorID) {
		return nil, 0, privateadmission.ActorNotAllowed("only the configured installer may begin a private installation operation")
	}
	if idempKey == "" {
		return nil, 0, privateadmission.Invalid("Idempotency-Key header is required")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runner-private-admission:agent-runner', 0))`)
	if err != nil {
		return nil, 0, err
	}

	resourceKey := "operations:" + admissionID.String()
	var prev *idempotencyRow
	prev, err = r.lookupIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey)
	if err != nil {
		return nil, 0, err
	} else if prev != nil {
		if prev.RequestSHA256 != reqSHA {
			return nil, 0, privateadmission.IdempotencyConflict("Idempotency-Key was already used with a different begin payload")
		}
		var out privateadmission.BeginOperationResponse
		err = json.Unmarshal(prev.ResponseBody, &out)
		if err != nil {
			return nil, 0, err
		}
		if prev.OperationID != nil {
			var curState string
			if gerr := tx.GetContext(ctx, &curState, `SELECT state FROM runner_private_admission_operations WHERE id = $1`, *prev.OperationID); gerr == nil {
				out.CurrentState = curState
			}
		}
		out.Replayed = true
		return &out, 200, nil
	}

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, 0, err
	}
	if adm.Status == privateadmission.AdmissionStatusRevoked {
		return nil, 0, privateadmission.AdmissionRevoked("private admission has been revoked")
	}

	var existingOpCount int
	err = tx.GetContext(ctx, &existingOpCount, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id = $1`, adm.ID)
	if err != nil {
		return nil, 0, err
	}
	if existingOpCount > 0 {
		return nil, 0, privateadmission.AdmissionConsumed("private admission has already been consumed by an operation")
	}

	var otherActive int
	err = tx.GetContext(ctx, &otherActive, `SELECT count(*) FROM runner_private_admission_operations WHERE extension_id = $1 AND state IN ('installing', 'recovery_required')`, domain.RunnerExtensionID)
	if err != nil {
		return nil, 0, err
	}
	if otherActive > 0 {
		return nil, 0, privateadmission.OperationInProgress("another private admission operation is already in progress")
	}

	if req.ExpectedAdmissionSHA256 != adm.AdmissionSHA256 {
		return nil, 0, privateadmission.PinMismatch("expected_admission_sha256 does not match admission")
	}
	if req.ExpectedAdmissionRevision != adm.Revision {
		return nil, 0, privateadmission.RevisionConflict("expected_admission_revision %d does not match current revision %d", req.ExpectedAdmissionRevision, adm.Revision)
	}

	// Verify fresh preflight receipt belonging to this admission and actor.
	var pf struct {
		ActorID                   uuid.UUID  `db:"actor_id"`
		ExpectedAdmissionSHA256   string     `db:"expected_admission_sha256"`
		ExpectedAdmissionRevision int64      `db:"expected_admission_revision"`
		ExpectedMetadataRevision  int64      `db:"expected_metadata_revision"`
		ObservedVersion           string     `db:"observed_version"`
		ObservedSourceCommit      string     `db:"observed_source_commit"`
		RollbackAnchorSHA256      string     `db:"rollback_anchor_sha256"`
		ValidUntil                time.Time  `db:"valid_until"`
		ConsumedByOperationID     *uuid.UUID `db:"consumed_by_operation_id"`
	}
	err = tx.GetContext(ctx, &pf, `
		SELECT actor_id, expected_admission_sha256, expected_admission_revision, expected_metadata_revision,
		       observed_version, observed_source_commit, rollback_anchor_sha256, valid_until, consumed_by_operation_id
		FROM runner_private_admission_preflights
		WHERE receipt_id = $1 AND admission_id = $2 AND workspace_id = $3 FOR UPDATE`,
		req.PreflightReceiptID, adm.ID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, privateadmission.PinMismatch("preflight_receipt_id not found for this admission")
	}
	if err != nil {
		return nil, 0, err
	}
	if pf.ActorID != actorID {
		return nil, 0, privateadmission.ActorNotAllowed("preflight receipt belongs to a different actor")
	}
	if pf.ConsumedByOperationID != nil {
		return nil, 0, privateadmission.AdmissionConsumed("preflight receipt was already consumed")
	}
	now := r.now()
	if now.After(pf.ValidUntil.UTC()) {
		return nil, 0, privateadmission.PreflightExpired("preflight receipt has expired")
	}
	if pf.ExpectedAdmissionSHA256 != req.ExpectedAdmissionSHA256 ||
		pf.ExpectedAdmissionRevision != req.ExpectedAdmissionRevision ||
		pf.ExpectedMetadataRevision != req.ExpectedMetadataRevision ||
		pf.ObservedVersion != req.ObservedRuntime.Version ||
		pf.ObservedSourceCommit != req.ObservedRuntime.SourceCommit ||
		pf.RollbackAnchorSHA256 != req.RollbackAnchorSHA256 {
		return nil, 0, privateadmission.PinMismatch("begin request does not match preflight receipt pins")
	}

	var subj privateadmission.Subject
	err = json.Unmarshal(adm.Subject, &subj)
	if err != nil {
		return nil, 0, err
	}
	if req.ObservedRuntime.Version != subj.Baseline.Version || req.ObservedRuntime.SourceCommit != subj.Baseline.SourceCommit {
		return nil, 0, privateadmission.PinMismatch("observed_runtime does not match admission baseline")
	}

	installed, prevSnapRaw, err := r.loadInstalledRunner(ctx, tx, true)
	if err != nil {
		return nil, 0, err
	}
	if installed == nil {
		return nil, 0, privateadmission.RollbackAnchorMissing("agent-runner installed metadata row is missing")
	}
	if installed.PrivatePending || installed.PrivateOperationID != nil {
		return nil, 0, privateadmission.OperationInProgress("agent-runner has an active private operation")
	}
	if installed.MetadataRevision != req.ExpectedMetadataRevision {
		return nil, 0, privateadmission.RevisionConflict("expected_metadata_revision %d does not match current metadata revision %d", req.ExpectedMetadataRevision, installed.MetadataRevision)
	}
	if installed.Version != subj.Baseline.Version || installed.CommitSHA != subj.Baseline.SourceCommit {
		return nil, 0, privateadmission.PinMismatch("current installed metadata does not match admission baseline")
	}
	if installed.Source != domain.ExtensionSourceCatalog {
		return nil, 0, privateadmission.PinMismatch("current installed agent-runner source %q is unsupported; baseline must be a catalog release", installed.Source)
	}

	_, err = r.verifyCanonicalEvidence(ctx, tx, policy, subj, installed.Manifest, true, adm.PolicySHA256, adm.SourceReviewDigest, adm.InstallAuthDigest)
	if err != nil {
		return nil, 0, err
	}

	reported, err := r.checkControllerReports(ctx, tx, wsID, subj.ControllerRef, subj.Baseline.Version, time.Time{}, now)
	if err != nil {
		return nil, 0, err
	}

	beforeRow := capturedInstalledRow{
		Version:           installed.Version,
		Manifest:          installed.Manifest,
		Source:            string(installed.Source),
		RepoURL:           installed.RepoURL,
		RepoRef:           installed.RepoRef,
		CommitSHA:         installed.CommitSHA,
		ArtifactSHA256:    installed.ArtifactSHA256,
		TrustLevel:        string(installed.TrustLevel),
		CatalogScope:      installed.CatalogScope,
		PreviousVersion:   installed.PreviousVersion,
		PreviousSnapshot:  prevSnapRaw,
		PrivateProvenance: installed.PrivateProvenance,
	}
	beforeRowJSON, err := json.Marshal(beforeRow)
	if err != nil {
		return nil, 0, err
	}
	beforeSnap := privateadmission.MetadataSnapshot{
		Revision:          installed.MetadataRevision,
		CurrentVersion:    installed.Version,
		CurrentCommit:     installed.CommitSHA,
		ReportedVersions:  reported,
		Pending:           false,
		CurrentProvenance: installed.PrivateProvenance,
	}
	beforeSnapJSON, err := json.Marshal(beforeSnap)
	if err != nil {
		return nil, 0, err
	}

	opID := uuid.New()
	receiptID := uuid.New()
	baselineMetaRev := installed.MetadataRevision
	newMetaRev := baselineMetaRev + 1
	switchNotAfter := now.Add(privateadmission.BeginSwitchWindow)
	reconcileDeadline := now.Add(privateadmission.ReconcileWindow)

	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_operations (
			id, admission_id, workspace_id, extension_id, admission_sha256, state,
			metadata_revision, baseline_metadata_revision, rollback_anchor_sha256, preflight_receipt_id,
			switch_not_after, reconcile_deadline, before_row, before_snapshot, after_snapshot,
			last_receipt_id, created_by, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,NULL,$15,$16,$17,$17)`,
		opID, adm.ID, wsID, domain.RunnerExtensionID, adm.AdmissionSHA256, privateadmission.OperationStateInstalling,
		newMetaRev, baselineMetaRev, req.RollbackAnchorSHA256, req.PreflightReceiptID,
		switchNotAfter, reconcileDeadline, beforeRowJSON, beforeSnapJSON,
		receiptID, actorID, now)
	if err != nil {
		return nil, 0, err
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE installed_extensions
		SET metadata_revision = $2, private_pending = true, private_operation_id = $3, updated_at = $4
		WHERE extension_id = $1`, domain.RunnerExtensionID, newMetaRev, opID, now)
	if err != nil {
		return nil, 0, err
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE runner_private_admission_preflights
		SET consumed_by_operation_id = $2
		WHERE receipt_id = $1`, req.PreflightReceiptID, opID)
	if err != nil {
		return nil, 0, err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,'agent',$7,$8,$9,NULL,NULL,$10,$11,NULL,$12)`,
		receiptID, adm.ID, opID, wsID, privateadmission.ReceiptActionBegin, actorID,
		privateadmission.OperationStateInstalling, adm.Revision, newMetaRev,
		json.RawMessage(fmt.Sprintf(`{"preflight_receipt_id":%q,"rollback_anchor_sha256":%q}`, req.PreflightReceiptID, req.RollbackAnchorSHA256)),
		beforeSnapJSON, now)
	if err != nil {
		return nil, 0, err
	}

	resp := &privateadmission.BeginOperationResponse{
		SchemaVersion:            privateadmission.SchemaVersion,
		OperationID:              opID,
		AdmissionID:              adm.ID,
		AdmissionSHA256:          adm.AdmissionSHA256,
		State:                    privateadmission.OperationStateInstalling,
		CurrentState:             privateadmission.OperationStateInstalling,
		SwitchNotAfter:           switchNotAfter,
		ReconcileDeadline:        reconcileDeadline,
		BaselineMetadataRevision: baselineMetaRev,
		MetadataRevision:         newMetaRev,
		ReceiptID:                receiptID,
		Replayed:                 false,
	}
	err = r.saveIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey, reqSHA, nil, 201, resp, &adm.ID, &opID, &receiptID)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return resp, 201, nil
}

func (r *RunnerPrivateAdmissionRepo) buildOperationResponse(
	ctx context.Context, q sqlx.QueryerContext, op *operationRow, wsID uuid.UUID, now time.Time,
) (*privateadmission.OperationResponse, error) {
	var beforeSnap privateadmission.MetadataSnapshot
	err := json.Unmarshal(op.BeforeSnapshot, &beforeSnap)
	if err != nil {
		return nil, err
	}
	if beforeSnap.ReportedVersions == nil {
		beforeSnap.ReportedVersions = []string{}
	}
	var afterSnap *privateadmission.MetadataSnapshot
	if len(op.AfterSnapshot) > 0 {
		var s privateadmission.MetadataSnapshot
		err = json.Unmarshal(op.AfterSnapshot, &s)
		if err != nil {
			return nil, err
		}
		if s.ReportedVersions == nil {
			s.ReportedVersions = []string{}
		}
		afterSnap = &s
	}

	var recRows []receiptRow
	err = sqlx.SelectContext(ctx, q, &recRows, `SELECT `+receiptSelectCols+` FROM runner_private_admission_receipts WHERE operation_id = $1 ORDER BY seq ASC`, op.ID)
	if err != nil {
		return nil, err
	}
	receipts := make([]privateadmission.ReceiptItem, 0, len(recRows))
	for _, rr := range recRows {
		receipts = append(receipts, privateadmission.ReceiptItem{
			ReceiptID:         rr.ID,
			Action:            rr.Action,
			ActorID:           rr.ActorID,
			ActorType:         rr.ActorType,
			State:             rr.State,
			AdmissionRevision: rr.AdmissionRevision,
			MetadataRevision:  rr.MetadataRevision,
			ArtifactID:        rr.ArtifactID,
			CreatedAt:         rr.CreatedAt.UTC(),
		})
	}

	// Top-level metadata reflects the last confirmed metadata state.
	installed, _, err := r.loadInstalledRunner(ctx, q, false)
	if err != nil {
		return nil, err
	}
	reported, err := r.currentReportedVersions(ctx, q, wsID, now)
	if err != nil {
		return nil, err
	}
	curVer, curCommit := beforeSnap.CurrentVersion, beforeSnap.CurrentCommit
	pending := op.State == privateadmission.OperationStateInstalling || op.State == privateadmission.OperationStateRecoveryRequired
	var curProv *domain.PrivateProvenance
	if afterSnap != nil {
		curVer = afterSnap.CurrentVersion
		curCommit = afterSnap.CurrentCommit
		curProv = afterSnap.CurrentProvenance
		if len(reported) == 0 && len(afterSnap.ReportedVersions) > 0 {
			reported = afterSnap.ReportedVersions
		}
	} else if installed != nil {
		curVer = installed.Version
		curCommit = installed.CommitSHA
		curProv = installed.PrivateProvenance
		pending = installed.PrivatePending
	}
	if op.State == privateadmission.OperationStateInstalled || op.State == privateadmission.OperationStateRolledBack {
		pending = false
	}
	if reported == nil {
		reported = []string{}
	}

	return &privateadmission.OperationResponse{
		SchemaVersion:              privateadmission.SchemaVersion,
		OperationID:                op.ID,
		AdmissionID:                op.AdmissionID,
		AdmissionSHA256:            op.AdmissionSHA256,
		State:                      op.State,
		MetadataRevision:           op.MetadataRevision,
		BaselineMetadataRevision:   op.BaselineMetadataRevision,
		RollbackAnchorSHA256:       op.RollbackAnchorSHA256,
		SwitchNotAfter:             op.SwitchNotAfter.UTC(),
		ReconcileDeadline:          op.ReconcileDeadline.UTC(),
		InstallerReceiptArtifactID: op.InstallerReceiptArtifactID,
		RollbackReceiptArtifactID:  op.RollbackReceiptArtifactID,
		ReceiptID:                  op.LastReceiptID,
		CurrentVersion:             curVer,
		CurrentCommit:              curCommit,
		ReportedVersions:           reported,
		Pending:                    pending,
		CurrentProvenance:          curProv,
		BaselineRestored:           op.State == privateadmission.OperationStateRolledBack,
		Before:                     beforeSnap,
		After:                      afterSnap,
		Receipts:                   receipts,
	}, nil
}

// GetOperation returns the frozen recovery GET DTO for an operation.
func (r *RunnerPrivateAdmissionRepo) GetOperation(
	ctx context.Context, wsID, actorID, admissionID, operationID uuid.UUID,
) (*privateadmission.OperationResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.CanRead(actorID) {
		return nil, privateadmission.ActorNotAllowed("actor is not authorized to read private admission operations")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}
	var op operationRow
	err = tx.GetContext(ctx, &op, `SELECT `+operationSelectCols+` FROM runner_private_admission_operations WHERE id = $1 AND admission_id = $2`, operationID, admissionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission operation not found")
	}
	if err != nil {
		return nil, err
	}

	now := r.now()
	expired, err := r.maybeExpireOperationTx(ctx, tx, &adm, &op, now)
	if err != nil {
		return nil, err
	}
	resp, err := r.buildOperationResponse(ctx, tx, &op, wsID, now)
	if err != nil {
		return nil, err
	}
	if expired {
		err = tx.Commit()
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// Reconcile validates the installer receipt artifact, fresh controller report,
// canonical evidence, and CAS metadata revision, then transitions installed
// metadata to the private release.
func (r *RunnerPrivateAdmissionRepo) Reconcile(
	ctx context.Context, wsID, actorID, admissionID, operationID uuid.UUID,
	idempKey string, req privateadmission.ReconcileRequest, reqSHA string,
) (*privateadmission.OperationResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.IsInstaller(actorID) {
		return nil, privateadmission.ActorNotAllowed("only the configured installer may reconcile a private installation")
	}
	if idempKey == "" {
		return nil, privateadmission.Invalid("Idempotency-Key header is required")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runner-private-admission:agent-runner', 0))`)
	if err != nil {
		return nil, err
	}

	resourceKey := "reconcile:" + operationID.String()
	var prev *idempotencyRow
	prev, err = r.lookupIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey)
	if err != nil {
		return nil, err
	} else if prev != nil {
		if prev.RequestSHA256 != reqSHA {
			return nil, privateadmission.IdempotencyConflict("Idempotency-Key was already used with a different reconcile payload")
		}
		// Verify stored artifact bytes SHA256 still matches the artifact bytes on exact replay.
		if prev.ArtifactSHA256 != nil {
			var art artifactRow
			if gerr := tx.GetContext(ctx, &art, `SELECT `+artifactSelectCols+` FROM artifacts WHERE id = $1`, req.InstallerReceiptArtifactID); gerr != nil {
				return nil, privateadmission.Unavailable("reconcile receipt artifact is unavailable")
			}
			b, rerr := r.bytes.ReadArtifactBytes(ctx, art.StorageKey, privateadmission.MaxReceiptBytes)
			if rerr != nil {
				return nil, privateadmission.Unavailable("reconcile receipt artifact bytes are unavailable")
			}
			sum := sha256.Sum256(b)
			if hex.EncodeToString(sum[:]) != *prev.ArtifactSHA256 {
				return nil, privateadmission.PinMismatch("reconcile receipt artifact bytes changed since original reconcile")
			}
		}
		var out privateadmission.OperationResponse
		err = json.Unmarshal(prev.ResponseBody, &out)
		if err != nil {
			return nil, err
		}
		out.Replayed = true
		return &out, nil
	}

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}
	var op operationRow
	err = tx.GetContext(ctx, &op, `SELECT `+operationSelectCols+` FROM runner_private_admission_operations WHERE id = $1 AND admission_id = $2 FOR UPDATE`, operationID, admissionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission operation not found")
	}
	if err != nil {
		return nil, err
	}

	now := r.now()
	var expired bool
	expired, err = r.maybeExpireOperationTx(ctx, tx, &adm, &op, now)
	if err != nil {
		return nil, err
	} else if expired {
		if cerr := tx.Commit(); cerr != nil {
			return nil, cerr
		}
		return nil, privateadmission.RecoveryRequired("reconcile deadline expired; rollback to baseline is required")
	}

	if adm.Status == privateadmission.AdmissionStatusRevoked {
		return nil, privateadmission.AdmissionRevoked("private admission has been revoked; reconcile is forbidden")
	}
	switch op.State {
	case privateadmission.OperationStateRecoveryRequired:
		return nil, privateadmission.RecoveryRequired("operation requires recovery rollback; reconcile is forbidden")
	case privateadmission.OperationStateInstalled, privateadmission.OperationStateRolledBack:
		return nil, privateadmission.AdmissionConsumed("operation is already finalized")
	}

	if req.ExpectedAdmissionSHA256 != adm.AdmissionSHA256 {
		return nil, privateadmission.PinMismatch("expected_admission_sha256 does not match admission")
	}
	if req.ExpectedAdmissionRevision != adm.Revision {
		return nil, privateadmission.RevisionConflict("expected_admission_revision %d does not match current revision %d", req.ExpectedAdmissionRevision, adm.Revision)
	}

	var subj privateadmission.Subject
	err = json.Unmarshal(adm.Subject, &subj)
	if err != nil {
		return nil, err
	}
	wantObserved := privateadmission.ObservedRuntime{
		Version:      subj.Release.Version,
		SourceCommit: subj.Release.SourceCommit,
	}
	if req.ObservedRuntime != wantObserved {
		return nil, privateadmission.PinMismatch("observed_runtime does not match admission target release")
	}

	installed, _, err := r.loadInstalledRunner(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	if installed == nil {
		return nil, privateadmission.RollbackAnchorMissing("agent-runner installed metadata row is missing")
	}
	if installed.MetadataRevision != req.ExpectedMetadataRevision || op.MetadataRevision != req.ExpectedMetadataRevision ||
		installed.PrivateOperationID == nil || *installed.PrivateOperationID != op.ID {
		return nil, privateadmission.RevisionConflict("expected_metadata_revision %d conflicts with current metadata revision %d / operation revision %d",
			req.ExpectedMetadataRevision, installed.MetadataRevision, op.MetadataRevision)
	}

	ev, err := r.verifyCanonicalEvidence(ctx, tx, policy, subj, installed.Manifest, true, adm.PolicySHA256, adm.SourceReviewDigest, adm.InstallAuthDigest)
	if err != nil {
		return nil, err
	}

	receiptBytes, receiptSHA, err := r.verifyReceiptArtifact(
		ctx, tx, req.InstallerReceiptArtifactID, subj.OwnerCardID, adm.InstallerID,
		privateadmission.ReceiptKindInstall, &adm, &op, subj, req.ObservedRuntime, wantObserved, now,
	)
	if err != nil {
		return nil, err
	}

	reported, err := r.checkControllerReports(ctx, tx, wsID, subj.ControllerRef, subj.Release.Version, op.CreatedAt.UTC(), now)
	if err != nil {
		return nil, err
	}

	newMetaRev := installed.MetadataRevision + 1
	privProv := &domain.PrivateProvenance{
		Kind:            privateadmission.ProvenanceKindPrivateAdmission,
		AdmissionID:     adm.ID,
		AdmissionSHA256: adm.AdmissionSHA256,
		ArchiveSHA256:   subj.Provenance.ArchiveSHA256,
		SourceCommit:    subj.Release.SourceCommit,
	}
	privProvJSON, err := json.Marshal(privProv)
	if err != nil {
		return nil, err
	}
	afterSnap := privateadmission.MetadataSnapshot{
		Revision:          newMetaRev,
		CurrentVersion:    subj.Release.Version,
		CurrentCommit:     subj.Release.SourceCommit,
		ReportedVersions:  reported,
		Pending:           false,
		CurrentProvenance: privProv,
	}
	afterSnapJSON, err := json.Marshal(afterSnap)
	if err != nil {
		return nil, err
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE installed_extensions
		SET version = $2, manifest = $3, commit_sha = $4, artifact_sha256 = $5,
		    private_provenance = $6, private_pending = false,
		    metadata_revision = $7, updated_at = $8
		WHERE extension_id = $1`,
		domain.RunnerExtensionID, subj.Release.Version, []byte(ev.TargetManifest),
		subj.Release.SourceCommit, subj.Provenance.ArchiveSHA256,
		privProvJSON, newMetaRev, now)
	if err != nil {
		return nil, err
	}

	receiptID := uuid.New()
	_, err = tx.ExecContext(ctx, `
		UPDATE runner_private_admission_operations
		SET state = $2, metadata_revision = $3, after_snapshot = $4,
		    installer_receipt_artifact_id = $5, installer_receipt_sha256 = $6, installer_receipt_snapshot = $7,
		    last_receipt_id = $8, updated_at = $9
		WHERE id = $1`,
		op.ID, privateadmission.OperationStateInstalled, newMetaRev, afterSnapJSON,
		req.InstallerReceiptArtifactID, receiptSHA, receiptBytes, receiptID, now)
	if err != nil {
		return nil, err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,'agent',$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		receiptID, adm.ID, op.ID, wsID, privateadmission.ReceiptActionReconcile, actorID,
		privateadmission.OperationStateInstalled, adm.Revision, newMetaRev,
		req.InstallerReceiptArtifactID, receiptSHA, receiptBytes, op.BeforeSnapshot, afterSnapJSON, now)
	if err != nil {
		return nil, err
	}

	op.State = privateadmission.OperationStateInstalled
	op.MetadataRevision = newMetaRev
	op.AfterSnapshot = afterSnapJSON
	op.InstallerReceiptArtifactID = &req.InstallerReceiptArtifactID
	op.InstallerReceiptSHA256 = &receiptSHA
	op.LastReceiptID = receiptID
	op.UpdatedAt = now

	resp, err := r.buildOperationResponse(ctx, tx, &op, wsID, now)
	if err != nil {
		return nil, err
	}
	resp.CurrentVersion = subj.Release.Version
	resp.CurrentCommit = subj.Release.SourceCommit
	resp.ReportedVersions = reported
	resp.Pending = false
	resp.CurrentProvenance = privProv
	resp.Replayed = false

	err = r.saveIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey, reqSHA, &receiptSHA, 200, resp, &adm.ID, &op.ID, &receiptID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if r.onChange != nil {
		r.onChange(ctx)
	}
	return resp, nil
}

// Rollback atomically restores the exact baseline metadata captured at begin
// (available to installer or recovery operator for installing, installed, and
// recovery_required states, including after admission revocation or deadline expiry).
func (r *RunnerPrivateAdmissionRepo) Rollback(
	ctx context.Context, wsID, actorID, admissionID, operationID uuid.UUID,
	idempKey string, req privateadmission.RollbackRequest, reqSHA string,
) (*privateadmission.OperationResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.CanRollback(actorID) {
		return nil, privateadmission.ActorNotAllowed("only the configured installer or recovery operator may rollback")
	}
	if idempKey == "" {
		return nil, privateadmission.Invalid("Idempotency-Key header is required")
	}

	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('runner-private-admission:agent-runner', 0))`)
	if err != nil {
		return nil, err
	}

	resourceKey := "rollback:" + operationID.String()
	var prev *idempotencyRow
	prev, err = r.lookupIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey)
	if err != nil {
		return nil, err
	} else if prev != nil {
		if prev.RequestSHA256 != reqSHA {
			return nil, privateadmission.IdempotencyConflict("Idempotency-Key was already used with a different rollback payload")
		}
		if prev.ArtifactSHA256 != nil {
			var art artifactRow
			if gerr := tx.GetContext(ctx, &art, `SELECT `+artifactSelectCols+` FROM artifacts WHERE id = $1`, req.RollbackReceiptArtifactID); gerr != nil {
				return nil, privateadmission.Unavailable("rollback receipt artifact is unavailable")
			}
			b, rerr := r.bytes.ReadArtifactBytes(ctx, art.StorageKey, privateadmission.MaxReceiptBytes)
			if rerr != nil {
				return nil, privateadmission.Unavailable("rollback receipt artifact bytes are unavailable")
			}
			sum := sha256.Sum256(b)
			if hex.EncodeToString(sum[:]) != *prev.ArtifactSHA256 {
				return nil, privateadmission.PinMismatch("rollback receipt artifact bytes changed since original rollback")
			}
		}
		var out privateadmission.OperationResponse
		err = json.Unmarshal(prev.ResponseBody, &out)
		if err != nil {
			return nil, err
		}
		out.Replayed = true
		return &out, nil
	}

	var adm admissionRow
	err = tx.GetContext(ctx, &adm, `SELECT `+admissionSelectCols+` FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}
	var op operationRow
	err = tx.GetContext(ctx, &op, `SELECT `+operationSelectCols+` FROM runner_private_admission_operations WHERE id = $1 AND admission_id = $2 FOR UPDATE`, operationID, admissionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission operation not found")
	}
	if err != nil {
		return nil, err
	}

	if op.State == privateadmission.OperationStateRolledBack {
		return nil, privateadmission.AdmissionConsumed("operation has already been rolled back")
	}
	if req.ExpectedAdmissionSHA256 != adm.AdmissionSHA256 {
		return nil, privateadmission.PinMismatch("expected_admission_sha256 does not match admission")
	}

	var subj privateadmission.Subject
	err = json.Unmarshal(adm.Subject, &subj)
	if err != nil {
		return nil, err
	}
	var beforeRow capturedInstalledRow
	err = json.Unmarshal(op.BeforeRow, &beforeRow)
	if err != nil {
		return nil, privateadmission.RollbackAnchorMissing("captured baseline metadata row is unreadable")
	}
	wantObserved := privateadmission.ObservedRuntime{
		Version:      beforeRow.Version,
		SourceCommit: beforeRow.CommitSHA,
	}
	if req.ObservedRuntime != wantObserved {
		return nil, privateadmission.PinMismatch("observed_runtime does not match captured baseline")
	}

	installed, _, err := r.loadInstalledRunner(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	if installed == nil {
		return nil, privateadmission.RollbackAnchorMissing("agent-runner installed metadata row is missing")
	}
	if installed.MetadataRevision != req.ExpectedMetadataRevision || op.MetadataRevision != req.ExpectedMetadataRevision ||
		installed.PrivateOperationID == nil || *installed.PrivateOperationID != op.ID {
		return nil, privateadmission.RevisionConflict("expected_metadata_revision %d conflicts with current metadata revision %d / operation revision %d",
			req.ExpectedMetadataRevision, installed.MetadataRevision, op.MetadataRevision)
	}

	now := r.now()
	receiptBytes, receiptSHA, err := r.verifyReceiptArtifact(
		ctx, tx, req.RollbackReceiptArtifactID, subj.OwnerCardID, actorID,
		privateadmission.ReceiptKindRollback, &adm, &op, subj, req.ObservedRuntime, wantObserved, now,
	)
	if err != nil {
		return nil, err
	}

	reported, err := r.checkControllerReports(ctx, tx, wsID, subj.ControllerRef, beforeRow.Version, op.CreatedAt.UTC(), now)
	if err != nil {
		return nil, err
	}

	newMetaRev := installed.MetadataRevision + 1
	var privProvArg any
	if beforeRow.PrivateProvenance != nil {
		b, merr := json.Marshal(beforeRow.PrivateProvenance)
		if merr != nil {
			return nil, merr
		}
		privProvArg = b
	}
	var prevSnapArg any
	if len(beforeRow.PreviousSnapshot) > 0 && string(beforeRow.PreviousSnapshot) != "null" {
		prevSnapArg = []byte(beforeRow.PreviousSnapshot)
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE installed_extensions
		SET version = $2, manifest = $3, source = $4, repo_url = $5, repo_ref = $6,
		    commit_sha = $7, artifact_sha256 = $8, trust_level = $9, catalog_scope = $10,
		    previous_version = $11, previous_snapshot = $12,
		    private_provenance = $13, private_pending = false, private_operation_id = NULL,
		    metadata_revision = $14, updated_at = $15
		WHERE extension_id = $1`,
		domain.RunnerExtensionID, beforeRow.Version, []byte(beforeRow.Manifest),
		beforeRow.Source, beforeRow.RepoURL, beforeRow.RepoRef,
		beforeRow.CommitSHA, beforeRow.ArtifactSHA256, beforeRow.TrustLevel, catalogScope(beforeRow.CatalogScope),
		beforeRow.PreviousVersion, prevSnapArg, privProvArg, newMetaRev, now)
	if err != nil {
		return nil, err
	}

	afterSnap := privateadmission.MetadataSnapshot{
		Revision:          newMetaRev,
		CurrentVersion:    beforeRow.Version,
		CurrentCommit:     beforeRow.CommitSHA,
		ReportedVersions:  reported,
		Pending:           false,
		CurrentProvenance: beforeRow.PrivateProvenance,
	}
	afterSnapJSON, err := json.Marshal(afterSnap)
	if err != nil {
		return nil, err
	}

	receiptID := uuid.New()
	_, err = tx.ExecContext(ctx, `
		UPDATE runner_private_admission_operations
		SET state = $2, metadata_revision = $3, after_snapshot = $4,
		    rollback_receipt_artifact_id = $5, rollback_receipt_sha256 = $6, rollback_receipt_snapshot = $7,
		    last_receipt_id = $8, updated_at = $9
		WHERE id = $1`,
		op.ID, privateadmission.OperationStateRolledBack, newMetaRev, afterSnapJSON,
		req.RollbackReceiptArtifactID, receiptSHA, receiptBytes, receiptID, now)
	if err != nil {
		return nil, err
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO runner_private_admission_receipts (
			id, admission_id, operation_id, workspace_id, action, actor_id, actor_type,
			state, admission_revision, metadata_revision, artifact_id, artifact_sha256,
			evidence_snapshot, before_snapshot, after_snapshot, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,'agent',$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		receiptID, adm.ID, op.ID, wsID, privateadmission.ReceiptActionRollback, actorID,
		privateadmission.OperationStateRolledBack, adm.Revision, newMetaRev,
		req.RollbackReceiptArtifactID, receiptSHA, receiptBytes, op.BeforeSnapshot, afterSnapJSON, now)
	if err != nil {
		return nil, err
	}

	op.State = privateadmission.OperationStateRolledBack
	op.MetadataRevision = newMetaRev
	op.AfterSnapshot = afterSnapJSON
	op.RollbackReceiptArtifactID = &req.RollbackReceiptArtifactID
	op.RollbackReceiptSHA256 = &receiptSHA
	op.LastReceiptID = receiptID
	op.UpdatedAt = now

	resp, err := r.buildOperationResponse(ctx, tx, &op, wsID, now)
	if err != nil {
		return nil, err
	}
	resp.CurrentVersion = beforeRow.Version
	resp.CurrentCommit = beforeRow.CommitSHA
	resp.ReportedVersions = reported
	resp.Pending = false
	resp.CurrentProvenance = beforeRow.PrivateProvenance
	resp.BaselineRestored = true
	resp.Replayed = false

	err = r.saveIdempotency(ctx, tx, policy, actorID, resourceKey, idempKey, reqSHA, &receiptSHA, 200, resp, &adm.ID, &op.ID, &receiptID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if r.onChange != nil {
		r.onChange(ctx)
	}
	return resp, nil
}

// GetReceipt returns one immutable durable receipt alongside current live status.
func (r *RunnerPrivateAdmissionRepo) GetReceipt(
	ctx context.Context, wsID, actorID, admissionID, receiptID uuid.UUID,
) (*privateadmission.ReceiptGetResponse, error) {
	policy, err := r.requirePolicy(wsID)
	if err != nil {
		return nil, err
	}
	if !policy.CanRead(actorID) {
		return nil, privateadmission.ActorNotAllowed("actor is not authorized to read private admission receipts")
	}

	var adm struct {
		ID              uuid.UUID `db:"id"`
		AdmissionSHA256 string    `db:"admission_sha256"`
		Status          string    `db:"status"`
	}
	err = r.db.GetContext(ctx, &adm, `SELECT id, admission_sha256, status FROM runner_private_admissions WHERE id = $1 AND workspace_id = $2`, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission not found")
	}
	if err != nil {
		return nil, err
	}

	var rr receiptRow
	err = r.db.GetContext(ctx, &rr, `SELECT `+receiptSelectCols+` FROM runner_private_admission_receipts WHERE id = $1 AND admission_id = $2 AND workspace_id = $3`, receiptID, admissionID, wsID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, privateadmission.NotFound("private admission receipt not found")
	}
	if err != nil {
		return nil, err
	}

	var curOpState *string
	var s string
	if oerr := r.db.GetContext(ctx, &s, `SELECT state FROM runner_private_admission_operations WHERE admission_id = $1`, admissionID); oerr == nil {
		curOpState = &s
	}

	var beforeSnap, afterSnap *privateadmission.MetadataSnapshot
	if len(rr.BeforeSnapshot) > 0 {
		var b privateadmission.MetadataSnapshot
		if json.Unmarshal(rr.BeforeSnapshot, &b) == nil {
			beforeSnap = &b
		}
	}
	if len(rr.AfterSnapshot) > 0 {
		var a privateadmission.MetadataSnapshot
		if json.Unmarshal(rr.AfterSnapshot, &a) == nil {
			afterSnap = &a
		}
	}

	return &privateadmission.ReceiptGetResponse{
		SchemaVersion:          privateadmission.SchemaVersion,
		ReceiptID:              rr.ID,
		AdmissionID:            rr.AdmissionID,
		AdmissionSHA256:        adm.AdmissionSHA256,
		OperationID:            rr.OperationID,
		Action:                 rr.Action,
		ActorID:                rr.ActorID,
		ActorType:              rr.ActorType,
		State:                  rr.State,
		CurrentAdmissionStatus: adm.Status,
		CurrentOperationState:  curOpState,
		AdmissionRevision:      rr.AdmissionRevision,
		MetadataRevision:       rr.MetadataRevision,
		ArtifactID:             rr.ArtifactID,
		ArtifactSHA256:         rr.ArtifactSHA256,
		Before:                 beforeSnap,
		After:                  afterSnap,
		CreatedAt:              rr.CreatedAt.UTC(),
	}, nil
}

// ActivePrivateOperation returns the current private operation state for
// extensionID, used by GET /extensions/updates to expose private_operation.
func (r *InstalledExtensionRepo) ActivePrivateOperation(ctx context.Context, extensionID string) (*domain.PrivateOperationInfo, error) {
	var row struct {
		OperationID uuid.UUID `db:"id"`
		AdmissionID uuid.UUID `db:"admission_id"`
		State       string    `db:"state"`
	}
	err := r.db.GetContext(ctx, &row, `
		SELECT o.id, o.admission_id, o.state
		FROM installed_extensions ie
		JOIN runner_private_admission_operations o ON o.id = ie.private_operation_id
		WHERE ie.extension_id = $1`, extensionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &domain.PrivateOperationInfo{
		OperationID: row.OperationID,
		AdmissionID: row.AdmissionID,
		State:       row.State,
	}, nil
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
