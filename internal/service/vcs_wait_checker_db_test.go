package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	githubext "github.com/entire-vc/evc-mesh/internal/extensions/github"
	"github.com/entire-vc/evc-mesh/internal/extensions/secretstore"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestGitHubWaitChecker_WorkspaceCredentials_DB(t *testing.T) {
	f := newRecurringActorTypeFixture(t)
	ctx := context.Background()
	previous := secretstore.SetDefault(&secretstore.Router{Builtin: secretstore.Builtin{}})
	t.Cleanup(func() { secretstore.SetDefault(previous) })

	connections := postgres.NewIntegrationRepo(f.db)
	instances := postgres.NewInstanceExtensionSettingRepo(f.db)
	const unavailable = "keep:0a1b2c3d-0000-4000-8000-000000000001"
	inserted, err := instances.InsertIfAbsent(ctx, &domain.InstanceExtensionSetting{
		ExtensionID: githubext.ID, Enabled: true, Source: domain.InstanceSettingSourceAdmin,
		Settings: githubCfg("instance-token", unavailable),
	}, nil)
	require.NoError(t, err)
	require.True(t, inserted)
	t.Cleanup(func() {
		_, err := f.db.Exec(`DELETE FROM instance_extension_settings WHERE extension_id = $1`, githubext.ID)
		require.NoError(t, err)
	})
	provider := githubext.New(extensions.Deps{
		Conns: extensions.IntegrationConnections{Repo: connections},
		Inst:  &extensions.DBInstanceStore{Repo: instances, GetStored: instances.GetStored},
	})
	resolver := NewVCSIntegrationResolver(connections, VCSEnvFallback{}).WithGitHubExtension(provider)
	connection := &domain.IntegrationConfig{
		ID: uuid.New(), WorkspaceID: f.workspaceID, Provider: domain.IntegrationProviderGitHub,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	t.Cleanup(func() {
		_, err := f.db.Exec(`DELETE FROM integration_configs WHERE id = $1`, connection.ID)
		require.NoError(t, err)
	})

	for _, tc := range []struct {
		name   string
		active bool
		config json.RawMessage
		want   string
		fails  bool
	}{
		{name: "workspace token with unavailable webhook secret", active: true, config: githubCfg("workspace-token", unavailable), want: "workspace-token"},
		{name: "placeholder inherits instance token", active: true, config: json.RawMessage(`{}`), want: "instance-token"},
		{name: "disabled workspace", config: githubCfg("workspace-token", "")},
		{name: "webhook-only workspace", active: true, config: githubCfg("", "workspace-hook")},
		{name: "unavailable workspace token", active: true, config: githubCfg(unavailable, ""), fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection.IsActive, connection.Config = tc.active, tc.config
			require.NoError(t, connections.Upsert(ctx, connection))
			token, err := provider.ResolveAPIConfig(ctx, f.workspaceID)
			checker, checkerErr := resolver.GitHubWaitChecker(ctx, f.workspaceID)
			if tc.fails {
				require.ErrorContains(t, err, "open github API token")
				require.EqualError(t, checkerErr, err.Error())
			} else {
				require.NoError(t, err)
				require.NoError(t, checkerErr)
			}
			require.Equal(t, tc.want, token)
			if tc.want == "" {
				require.Nil(t, checker)
			} else {
				require.NotNil(t, checker)
			}
		})
	}
}
