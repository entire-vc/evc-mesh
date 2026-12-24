package catalog

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type staticRunnerVersions []string

func (s staticRunnerVersions) ReportedRunnerVersions(context.Context) ([]string, error) {
	return s, nil
}

func TestPrivateAdmissionPin_UpdatesCatalogAndEnforcerGuards(t *testing.T) {
	ctx := context.Background()
	admID := uuid.New()
	priv := &domain.PrivateProvenance{
		Kind:            "private-admission",
		AdmissionID:     admID,
		AdmissionSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ArchiveSHA256:   "f7d64731ff094f1d52ba7246f5152f1b1c7165970e2c6727a5a0a01fa9f9a3ec",
		SourceCommit:    "b255e357d8caed6ce8ae9ede581d4f4c5da929c7",
	}

	f := newInstallFixture(t, nil)
	row := &domain.InstalledExtension{
		ExtensionID:       domain.RunnerExtensionID,
		Version:           "0.2.170",
		Manifest:          []byte(`{"schema":1,"id":"agent-runner","name":"Agent Runner","version":"0.2.170","kind":"plugin","runtime":"external","mesh_api":">=1 <2","publisher":"entire-vc","description":"Runner","category":"agents","levels":{"workspace":true}}`),
		Source:            domain.ExtensionSourceCatalog,
		CommitSHA:         priv.SourceCommit,
		ArtifactSHA256:    priv.ArchiveSHA256,
		TrustLevel:        "official",
		CatalogScope:      ScopeScoped,
		PrivateProvenance: priv,
	}
	f.store.rows[domain.RunnerExtensionID] = row

	latestSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cat := &Catalog{
		Extensions: []Entry{{
			ID: domain.RunnerExtensionID, Runtime: "external", Trust: "official",
			Latest: Release{
				Version: "0.2.175", CommitSHA: "cccccccccccccccccccccccccccccccccccccccc",
				ArtifactSHA256: &latestSHA, MeshAPI: ">=1 <2", Capabilities: []byte(`{}`),
			},
		}},
	}
	f.inst.Catalog.current = cat
	f.inst.RunnerVersions = staticRunnerVersions{"0.2.170"}

	// GET Updates preserves current_provenance and reported_versions and offers no public update/rollback.
	updates, err := f.inst.Updates(ctx)
	require.NoError(t, err)
	require.Len(t, updates, 1)
	require.Equal(t, "0.2.170", updates[0].CurrentVersion)
	require.Equal(t, priv.SourceCommit, updates[0].CurrentCommit)
	require.Equal(t, []string{"0.2.170"}, updates[0].ReportedVersions)
	require.NotNil(t, updates[0].CurrentProvenance)
	require.Equal(t, "private-admission", updates[0].CurrentProvenance.Kind)
	require.Equal(t, admID, updates[0].CurrentProvenance.AdmissionID)
	require.False(t, updates[0].UpdateAvailable)
	require.False(t, updates[0].CanRollback)

	// Auto update leaves private pin untouched.
	allRes, err := f.inst.UpdateAll(ctx, nil)
	require.NoError(t, err)
	require.Len(t, allRes, 1)
	require.Equal(t, repoinstall.OutcomeUpToDate, allRes[0].Outcome)

	// Manual catalog update and catalog rollback both refuse private-pinned runner.
	_, err = f.inst.Update(ctx, nil, domain.RunnerExtensionID, "")
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, CodePrivateAdmissionPinned, ae.ErrorCode)

	_, err = f.inst.Rollback(ctx, nil, domain.RunnerExtensionID)
	require.ErrorAs(t, err, &ae)
	require.Equal(t, CodeRollbackUnavailable, ae.ErrorCode)

	// Enforcer does NOT block private-pinned runner even when Spark returns ErrSelectionUnavailable.
	enf := &Enforcer{
		Store: f.store,
		Exact: func(ctx context.Context, id, version string) (*ExactReceipt, error) {
			return nil, ErrSelectionUnavailable
		},
	}
	enf.Apply(ctx, cat)
	got, err := f.store.Get(ctx, domain.RunnerExtensionID)
	require.NoError(t, err)
	require.False(t, got.Blocked)

	// Moving a private-pinned repo row to the public catalog is refused before any write.
	repoRow := *row
	repoRow.Source = domain.ExtensionSourceRepo
	f.store.rows[domain.RunnerExtensionID] = &repoRow
	_, err = f.inst.PlanMoveToCatalog(ctx, domain.RunnerExtensionID, "", "")
	require.ErrorAs(t, err, &ae)
	require.Equal(t, 409, ae.Code)
	_, err = f.inst.MoveToCatalog(ctx, uuid.New(), domain.RunnerExtensionID, MoveRequest{
		ExpectedVersion:   repoRow.Version,
		ExpectedCommitSHA: repoRow.CommitSHA,
		TargetVersion:     "0.2.175",
		TargetCommitSHA:   "cccccccccccccccccccccccccccccccccccccccc",
	})
	require.ErrorAs(t, err, &ae)
	require.Equal(t, 409, ae.Code)
}
