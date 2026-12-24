package postgres

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

func TestPrechangeHeadlessCapabilityRequiresAdmissionAndCurrentReport_DB(t *testing.T) {
	f := seedRuntime(t)
	ctx := t.Context()
	capability := domain.PrechangeArtifactHeadlessCapability
	profile := f.catalog.Profiles["preferred"]
	profile.Capabilities = append(profile.Capabilities, capability)
	f.catalog.Profiles["preferred"] = profile
	controller := f.catalog.Controllers["runner-a"]
	controller.Capabilities = append(controller.Capabilities, capability)
	f.catalog.Controllers["runner-a"] = controller
	config, err := json.Marshal(f.catalog)
	require.NoError(t, err)
	f.input.Config = config
	saved, err := f.repo.Save(ctx, f.owner, f.ownerActor, f.input)
	require.NoError(t, err)

	available := func(workspace uuid.UUID) bool {
		t.Helper()
		tx, txErr := f.db.BeginTxx(ctx, nil)
		require.NoError(t, txErr)
		defer func() { _ = tx.Rollback() }()
		ok, checkErr := enrolledPrechangeCapability(ctx, tx, workspace, uuid.New(), uuid.New(), strings.Repeat("a", 40))
		require.NoError(t, checkErr)
		return ok
	}
	report := domain.RuntimeReport{
		SchemaVersion: 2, Revision: saved.Revision, Digest: saved.Digest, Status: "applied",
		Capabilities: controller.Capabilities, Pools: map[string]domain.RuntimePoolObservation{},
	}
	require.NoError(t, f.repo.Report(ctx, f.owner, "runner-a", f.reporter, report))
	require.False(t, available(f.receiver), "a controller report does not enroll the receiver")
	enabled := true
	_, err = f.repo.Admit(ctx, f.owner, f.receiver, "worker-b", f.receiverActor, RuntimeAdmissionInput{
		Enabled: &enabled, PermittedProfiles: []string{"preferred"},
	})
	require.NoError(t, err)
	require.True(t, available(f.receiver), "a receiving workspace can use its admitted operator runtime")
	require.False(t, available(f.owner), "the owner cannot borrow a receiver's admission")
	_, err = f.db.ExecContext(ctx, `UPDATE runtime_controller_reports SET received_at=now()-interval '1 day'
		WHERE integration_id=(SELECT id FROM integration_configs WHERE workspace_id=$1 AND provider IN ('runner','agent_runtime'))`, f.owner)
	require.NoError(t, err)
	require.False(t, available(f.receiver), "an expired report cannot confirm enrollment")
}
