package config

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad_SaaSSSOAndInstanceAdminDefaults(t *testing.T) {
	cfg := Load()
	require.NoError(t, cfg.Validate())

	assert.Equal(t, uuid.Nil, cfg.InstanceAdminWorkspaceID)
	assert.True(t, cfg.Auth.AllowWorkspaceCreate)
	assert.False(t, cfg.SSOOIDC.Enabled())
	assert.Equal(t, "openid profile email", cfg.SSOOIDC.Scopes)
	assert.Equal(t, "SSO", cfg.SSOOIDC.DisplayName)
	assert.False(t, cfg.SSOOIDC.SSOOnly)
	assert.Equal(t, "", cfg.SSOOIDC.AllowedOwner)
}

func TestLoad_InstanceAdminWorkspaceID(t *testing.T) {
	id := uuid.New()
	t.Setenv("MESH_INSTANCE_ADMIN_WORKSPACE_ID", id.String())
	cfg := Load()
	require.NoError(t, cfg.Validate())
	assert.Equal(t, id, cfg.InstanceAdminWorkspaceID)
}

func TestLoad_InstanceAdminWorkspaceID_InvalidFailsValidate(t *testing.T) {
	for _, raw := range []string{"not-a-uuid", uuid.Nil.String()} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("MESH_INSTANCE_ADMIN_WORKSPACE_ID", raw)
			cfg := Load()
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "MESH_INSTANCE_ADMIN_WORKSPACE_ID")
		})
	}
}

func TestLoad_AllowWorkspaceCreateOverride(t *testing.T) {
	t.Setenv("MESH_ALLOW_WORKSPACE_CREATE", "false")
	cfg := Load()
	require.NoError(t, cfg.Validate())
	assert.False(t, cfg.Auth.AllowWorkspaceCreate)
}

func TestValidate_SSOOIDC(t *testing.T) {
	t.Run("complete valid https config", func(t *testing.T) {
		t.Setenv("MESH_SSO_OIDC_ISSUER", "https://idp.example.invalid")
		t.Setenv("MESH_SSO_OIDC_CLIENT_ID", "mesh-client")
		t.Setenv("MESH_SSO_OIDC_CLIENT_SECRET", "top-secret")
		t.Setenv("MESH_SSO_OIDC_REDIRECT_URL", "https://mesh.example.invalid/api/v1/auth/oidc/callback")
		t.Setenv("MESH_SSO_OIDC_SCOPES", "openid email profile groups")
		t.Setenv("MESH_SSO_OIDC_DISPLAY_NAME", "Corp SSO")
		t.Setenv("MESH_SSO_ONLY", "true")

		cfg := Load()
		require.NoError(t, cfg.Validate())
		assert.True(t, cfg.SSOOIDC.Enabled())
		assert.Equal(t, []string{"openid", "email", "profile", "groups"}, cfg.SSOOIDC.ScopeList())
		assert.Equal(t, "Corp SSO", cfg.SSOOIDC.DisplayName)
		assert.True(t, cfg.SSOOIDC.SSOOnly)
	})

	t.Run("loopback http allowed for tests", func(t *testing.T) {
		t.Setenv("MESH_SSO_OIDC_ISSUER", "http://127.0.0.1:9999")
		t.Setenv("MESH_SSO_OIDC_CLIENT_ID", "mesh-local")
		t.Setenv("MESH_SSO_OIDC_REDIRECT_URL", "http://localhost:8005/api/v1/auth/oidc/callback")

		cfg := Load()
		require.NoError(t, cfg.Validate())
		assert.True(t, cfg.SSOOIDC.Enabled())
	})

	t.Run("missing client id fails closed", func(t *testing.T) {
		t.Setenv("MESH_SSO_OIDC_ISSUER", "https://idp.example.invalid")
		t.Setenv("MESH_SSO_OIDC_REDIRECT_URL", "https://mesh.example.invalid/api/v1/auth/oidc/callback")

		cfg := Load()
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MESH_SSO_OIDC_CLIENT_ID")
	})

	t.Run("missing redirect url fails closed", func(t *testing.T) {
		t.Setenv("MESH_SSO_OIDC_ISSUER", "https://idp.example.invalid")
		t.Setenv("MESH_SSO_OIDC_CLIENT_ID", "mesh-client")

		cfg := Load()
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MESH_SSO_OIDC_REDIRECT_URL")
	})

	t.Run("plain http non-loopback issuer rejected", func(t *testing.T) {
		t.Setenv("MESH_SSO_OIDC_ISSUER", "http://idp.example.invalid")
		t.Setenv("MESH_SSO_OIDC_CLIENT_ID", "mesh-client")
		t.Setenv("MESH_SSO_OIDC_REDIRECT_URL", "https://mesh.example.invalid/api/v1/auth/oidc/callback")

		cfg := Load()
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MESH_SSO_OIDC_ISSUER")
	})

	t.Run("sso only without enabled sso fails closed", func(t *testing.T) {
		t.Setenv("MESH_SSO_ONLY", "true")

		cfg := Load()
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MESH_SSO_ONLY")
	})

	t.Run("partial oidc config without issuer fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  string
			val  string
		}{
			{"client_id only", "MESH_SSO_OIDC_CLIENT_ID", "mesh-client"},
			{"client_secret only", "MESH_SSO_OIDC_CLIENT_SECRET", "secret"},
			{"redirect_url only", "MESH_SSO_OIDC_REDIRECT_URL", "https://mesh.example.invalid/api/v1/auth/oidc/callback"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(tc.env, tc.val)
				cfg := Load()
				err := cfg.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "MESH_SSO_OIDC_ISSUER")
			})
		}
	})

	t.Run("issuer exceeding 500 chars fails closed", func(t *testing.T) {
		longIssuer := "https://idp.example.invalid/" + string(make([]byte, 480))
		b := []byte(longIssuer)
		for i := len("https://idp.example.invalid/"); i < len(b); i++ {
			b[i] = 'a'
		}
		t.Setenv("MESH_SSO_OIDC_ISSUER", string(b))
		t.Setenv("MESH_SSO_OIDC_CLIENT_ID", "mesh-client")
		t.Setenv("MESH_SSO_OIDC_REDIRECT_URL", "https://mesh.example.invalid/api/v1/auth/oidc/callback")

		cfg := Load()
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
	})

	t.Run("allowed owner trims spaces and rejects control characters", func(t *testing.T) {
		t.Setenv("MESH_SSO_OIDC_ISSUER", "https://idp.example.invalid")
		t.Setenv("MESH_SSO_OIDC_CLIENT_ID", "mesh-client")
		t.Setenv("MESH_SSO_OIDC_REDIRECT_URL", "https://mesh.example.invalid/api/v1/auth/oidc/callback")
		t.Setenv("MESH_SSO_OIDC_ALLOWED_OWNER", "  org_a  ")

		cfg := Load()
		require.NoError(t, cfg.Validate())
		assert.Equal(t, "org_a", cfg.SSOOIDC.AllowedOwner)

		// Direct struct value with surrounding spaces is also trimmed by Validate.
		cfg.SSOOIDC.AllowedOwner = "  org_b  "
		require.NoError(t, cfg.Validate())
		assert.Equal(t, "org_b", cfg.SSOOIDC.AllowedOwner)

		for _, bad := range []string{"org_a\n", "org\ta", "org\ra", "org\x7fa"} {
			t.Setenv("MESH_SSO_OIDC_ALLOWED_OWNER", bad)
			badCfg := Load()
			err := badCfg.Validate()
			require.Error(t, err, "expected control char rejection for %q", bad)
			assert.Contains(t, err.Error(), "MESH_SSO_OIDC_ALLOWED_OWNER")
		}

		// NUL cannot be passed via setenv on POSIX, so test Validate directly.
		cfg.SSOOIDC.AllowedOwner = "org\x00a"
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "MESH_SSO_OIDC_ALLOWED_OWNER")
	})
}
