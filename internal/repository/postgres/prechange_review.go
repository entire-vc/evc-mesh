package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

type prechangeArtifactStorage interface {
	Download(context.Context, string) (io.ReadCloser, error)
}

// Manifest inspection runs inside an API request. Artifact upload limits can
// be configured much higher, so they cannot bound this allocation.
const prechangeManifestMaxBytes = 32 << 20

// SetPrechangeArtifactStorage supplies the object store used to inspect package manifests.
func (r *TaskRepo) SetPrechangeArtifactStorage(storage prechangeArtifactStorage) {
	r.prechangeStorage = storage
}

func (r *TaskRepo) prechangeManifestRequired(ctx context.Context, taskID uuid.UUID, proof domain.PrechangeProof) (bool, error) {
	artifact, err := prechangeArtifact(ctx, r.db, taskID, proof)
	if err != nil {
		return false, err
	}
	var metadata struct {
		Requires bool `json:"requires_mesh_artifact"`
		Manifest struct {
			Requires bool `json:"requires_mesh_artifact"`
		} `json:"manifest"`
	}
	if json.Unmarshal(artifact.Metadata, &metadata) != nil {
		return false, domain.InvalidPrechangeProof("PRE-CHANGE manifest capability must be a boolean")
	}
	if proof.RequiresMeshArtifact || metadata.Requires || metadata.Manifest.Requires {
		return true, nil
	}
	if r.prechangeStorage == nil || artifact.StorageKey == "" || artifact.SizeBytes <= 0 {
		return false, domain.InvalidPrechangeProof("PRE-CHANGE artifact manifest is unavailable")
	}
	if artifact.SizeBytes > prechangeManifestMaxBytes {
		return false, domain.InvalidPrechangeProof("PRE-CHANGE artifact is too large to inspect; use a manifest of at most 32 MiB or declare requires_mesh_artifact: true")
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reader, err := r.prechangeStorage.Download(readCtx, artifact.StorageKey)
	if err != nil {
		return false, domain.InvalidPrechangeProof("PRE-CHANGE artifact could not be read")
	}
	defer func() { _ = reader.Close() }()
	raw, err := io.ReadAll(io.LimitReader(reader, artifact.SizeBytes+1))
	if err != nil || int64(len(raw)) != artifact.SizeBytes {
		return false, domain.InvalidPrechangeProof("PRE-CHANGE artifact bytes could not be read completely")
	}
	digest := sha256.Sum256(raw)
	if hex.EncodeToString(digest[:]) != proof.ArtifactSHA256 {
		return false, domain.InvalidPrechangeProof("PRE-CHANGE artifact bytes do not match artifact_sha256")
	}
	var manifest map[string]json.RawMessage
	if json.Unmarshal(raw, &manifest) != nil {
		// The package producer also accepts non-JSON PRE-CHANGE packages.
		return false, nil
	}
	var requires bool
	if field, ok := manifest["requires_mesh_artifact"]; ok {
		if string(field) != "true" && string(field) != "false" {
			return false, domain.InvalidPrechangeProof("PRE-CHANGE manifest capability must be a boolean")
		}
		requires = string(field) == "true"
	}
	return requires, nil
}

func validatePrechangeReview(ctx context.Context, tx *sqlx.Tx, task *domain.Task, contract *domain.PrechangeReviewContract, requires bool) error {
	var workspaceID uuid.UUID
	if err := tx.GetContext(ctx, &workspaceID, `SELECT workspace_id FROM projects WHERE id=$1`, task.ProjectID); err != nil {
		return err
	}
	if contract.SourceTaskID != task.ID || contract.ProjectID != task.ProjectID ||
		(contract.WorkspaceID != uuid.Nil && contract.WorkspaceID != workspaceID) {
		return domain.InvalidPrechangeProof("PRE-CHANGE v2 belongs to a different task, project or workspace")
	}
	// Recheck after the status UPDATE has acquired the task lock. Artifact
	// changes advance the task version, which keeps the check and write atomic.
	if _, err := prechangeArtifact(ctx, tx, task.ID, contract.PrechangeProof); err != nil {
		return err
	}
	if requires {
		ok, err := enrolledPrechangeCapability(ctx, tx, workspaceID, task.ID, contract.ArtifactID, contract.HeadSHA)
		if err != nil {
			return err
		}
		if !ok {
			return domain.NewOutcomeError(domain.CodeArtifactHeadlessUnavailable,
				"PRE-CHANGE requires an enrolled headless Mesh artifact profile confirmed by its current workspace runtime controller")
		}
	}
	return supersedePrechangeRoute(ctx, tx, task.ID, contract.PrechangeProof)
}

func enrolledPrechangeCapability(ctx context.Context, tx *sqlx.Tx, workspaceID, taskID, artifactID uuid.UUID, head string) (bool, error) {
	runtimes, err := readExecutionRuntimes(ctx, tx, workspaceID)
	if err != nil || len(runtimes) == 0 {
		return false, err
	}
	var matching struct {
		ReviewerID uuid.UUID `db:"reviewer_id"`
		ProfileID  string    `db:"profile_id"`
		Harness    string    `db:"harness"`
	}
	err = tx.GetContext(ctx, &matching, `SELECT reviewer_id, profile_id, harness FROM task_prechange_routes
		WHERE task_id=$1 AND workspace_id=$2 AND state='active' AND artifact_id=$3 AND head_sha=$4`,
		taskID, workspaceID, artifactID, head)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	for _, rt := range runtimes {
		if !rt.connection.IsActive || rt.revision == 0 {
			continue
		}
		ok, err := enrolledPrechangeRuntime(ctx, tx, rt, workspaceID, matching.ReviewerID, matching.ProfileID, matching.Harness)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func enrolledPrechangeRuntime(ctx context.Context, tx *sqlx.Tx, rt *executionRuntime, workspaceID, reviewerID uuid.UUID, routeProfile, harness string) (bool, error) {
	states, err := runtimeControllerStates(ctx, tx, rt.connection, rt.catalog, rt.revision, rt.digest)
	if err != nil {
		return false, err
	}
	controllers := make(map[string]bool)
	for _, state := range states {
		controllers[state.ControllerRef] = state.Current &&
			slices.Contains(state.Report.Capabilities, domain.PrechangeArtifactHeadlessCapability)
	}
	for ref, binding := range rt.catalog.Bindings {
		if !binding.Enabled || binding.Binding.WorkspaceID != workspaceID ||
			(reviewerID != uuid.Nil && binding.Binding.AgentID != reviewerID) {
			continue
		}
		admission, err := readExecutionAdmission(ctx, tx, rt, ref, binding)
		if err != nil {
			return false, err
		}
		if !admission.Enabled {
			continue
		}
		for _, profileID := range admission.PermittedProfiles {
			profile := rt.catalog.Profiles[profileID]
			if profile.Enabled && controllers[profile.ControllerRef] &&
				slices.Contains(profile.Capabilities, domain.PrechangeArtifactHeadlessCapability) &&
				(routeProfile == "" || (routeProfile == profileID && harness == profile.Harness)) {
				return true, nil
			}
		}
	}
	return false, nil
}
