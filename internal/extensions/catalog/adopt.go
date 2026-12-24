package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// RunnerAdoption names the installed predecessor and exact signed target
// from the operator's selected_target preview.
type RunnerAdoption struct {
	ExpectedCurrentVersion       string `json:"expected_current_version"`
	ExpectedCurrentCommitSHA     string `json:"expected_current_commit_sha"`
	TargetVersion                string `json:"target_version"`
	ExpectedTargetCommitSHA      string `json:"expected_target_commit_sha"`
	ExpectedTargetArtifactSHA256 string `json:"expected_target_artifact_sha256"`
	ConsentCommitSHA             string `json:"consent_commit_sha"`
}

// RunnerAdoptionResult identifies the release and the sealed rollback snapshot
// committed by the same transaction.
type RunnerAdoptionResult struct {
	repoinstall.UpdateResult
	ArtifactSHA256   string                   `json:"artifact_sha256"`
	PreviousSnapshot AdoptionSnapshotIdentity `json:"previous_snapshot"`
}

type AdoptionSnapshotIdentity struct {
	Version        string `json:"version"`
	CommitSHA      string `json:"commit_sha"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	Digest         string `json:"digest"`
}

type runnerAdoptionStore interface {
	AdoptRunnerCatalog(context.Context, *domain.InstalledExtension, domain.CatalogUpdateGuard, int64, *domain.InstanceExtensionJournalEntry) (*domain.CatalogSnapshot, error)
}

var adoptionDigestPattern = regexp.MustCompile(`(?i)^[0-9a-f]{64}$`)

// AdoptRunner records a release every enabled controller already runs. The
// store verifies the live floor and the operator's predecessor under lock.
func (in *Installer) AdoptRunner(ctx context.Context, actor *uuid.UUID, req RunnerAdoption) (*RunnerAdoptionResult, error) {
	sel, err := defaultUpdateSelection(req.TargetVersion, req.ExpectedTargetCommitSHA)
	if err != nil {
		return nil, err
	}
	if !domain.ValidRuntimeVersion(req.ExpectedCurrentVersion) || !targetCommitPattern.MatchString(req.ExpectedCurrentCommitSHA) {
		return nil, apierror.BadRequest("expected_current_version and expected_current_commit_sha must name the installed release")
	}
	if !adoptionDigestPattern.MatchString(req.ExpectedTargetArtifactSHA256) {
		return nil, apierror.BadRequest("expected_target_artifact_sha256 must be a SHA-256 digest")
	}
	store, ok := in.Store.(runnerAdoptionStore)
	if !ok {
		return nil, apierror.ServiceUnavailable("Runner adoption storage is unavailable")
	}
	const id = domain.RunnerExtensionID
	row, err := in.catalogUpdateRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if row.HasPrivateAdmissionPin() {
		return nil, privateAdmissionPinned()
	}
	if IsScoped(row) {
		return nil, apierror.Conflict("Runner adoption requires a default-catalog install")
	}
	g := domain.CatalogUpdateGuard{FromVersion: req.ExpectedCurrentVersion, FromCommitSHA: req.ExpectedCurrentCommitSHA}
	if row.Version != g.FromVersion || row.CommitSHA != g.FromCommitSHA {
		return nil, apierror.Conflict("installed Runner does not match the expected predecessor")
	}
	cat, err := in.verifiedUpdateCatalog()
	if err != nil {
		return nil, err
	}
	entry, err := selectedUpdateTarget(cat, row, sel, false)
	if err != nil {
		return nil, err
	}
	rel := entry.Latest
	if !strings.EqualFold(*rel.ArtifactSHA256, req.ExpectedTargetArtifactSHA256) {
		return nil, apierror.Conflict("expected_target_artifact_sha256 does not match the verified release")
	}
	m, err := in.fetchVerified(ctx, entry, false)
	if err != nil {
		return nil, err
	}
	cur, err := extensions.ParseManifest(row.Manifest)
	if err != nil {
		return nil, apierror.Conflict("installed Runner manifest is unreadable")
	}
	requested := append(rel.Flatten(), repoinstall.Capabilities(m)...)
	slices.Sort(requested)
	added := repoinstall.NewCapabilities(repoinstall.Capabilities(cur), slices.Compact(requested))
	if len(added) > 0 && req.ConsentCommitSHA != rel.CommitSHA {
		return nil, apiErr(http.StatusConflict, repoinstall.CodeConsentRequired,
			"consent_commit_sha must match the verified release when adoption adds capabilities")
	}
	next := &domain.InstalledExtension{
		ExtensionID: id, Version: rel.Version, CommitSHA: rel.CommitSHA, ArtifactSHA256: *rel.ArtifactSHA256,
		Manifest: m.Raw, TrustLevel: domain.ExtensionTrustLevel(entry.Trust), CatalogScope: ScopeDefault,
	}
	details, err := json.Marshal(map[string]any{
		"from": g.FromVersion, "to": rel.Version, "commit_sha": rel.CommitSHA, "artifact_sha256": *rel.ArtifactSHA256,
		"consented_capabilities": added, "source": "catalog", "from_catalog_scope": scopeName(row.CatalogScope),
		"catalog_scope": ScopeDefault, "outcome": repoinstall.OutcomeAdopted, "reported_versions": []string{rel.Version},
	})
	if err != nil {
		return nil, err
	}
	journal := &domain.InstanceExtensionJournalEntry{ActorID: actor, ExtensionID: id, Action: domain.InstanceJournalUpdated, Details: details}
	snap, err := store.AdoptRunnerCatalog(ctx, next, g, row.MetadataRevision, journal)
	if err != nil {
		return nil, err
	}
	if in.OnChange != nil {
		in.OnChange(ctx)
	}
	return &RunnerAdoptionResult{
		UpdateResult: repoinstall.UpdateResult{
			ExtensionID: id, Outcome: repoinstall.OutcomeAdopted, Version: rel.Version,
			CommitSHA: rel.CommitSHA, NewCapabilities: added,
		},
		ArtifactSHA256: *rel.ArtifactSHA256,
		PreviousSnapshot: AdoptionSnapshotIdentity{
			Version: snap.Version, CommitSHA: snap.CommitSHA, ArtifactSHA256: snap.ArtifactSHA256, Digest: snap.Digest,
		},
	}, nil
}
