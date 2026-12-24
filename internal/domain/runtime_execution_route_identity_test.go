package domain

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func routeIdentityBody(t *testing.T, fields map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(validReport())
	require.NoError(t, err)
	var generic map[string]any
	require.NoError(t, json.Unmarshal(body, &generic))
	route := generic["attempts"].([]any)[0].(map[string]any)["resolved_route"].(map[string]any)
	for k, v := range fields {
		route[k] = v
	}
	body, err = json.Marshal(generic)
	require.NoError(t, err)
	return body
}

func TestExecutionReportRouteIdentityAccepts(t *testing.T) {
	for name, fields := range map[string]map[string]any{
		"legacy":            {},
		"null":              {"provider": nil, "account_ref": nil, "route_generation": nil},
		"claude":            {"provider": "anthropic", "account_ref": "anthropic/default", "route_generation": "185"},
		"gemini":            {"provider": "google", "account_ref": "google/gemini", "route_generation": "185.1"},
		"exact decimal":     {"route_generation": "000185.0100"},
		"positive fraction": {"route_generation": "0.0001"},
		"maximum segments":  {"route_generation": "9999999999999999.9999999999999999"},
		"provider only":     {"provider": "google"},
		"account only":      {"account_ref": "anthropic/default"},
	} {
		t.Run(name, func(t *testing.T) {
			var report ExecutionReport
			require.NoError(t, DecodeExecutionJSON(routeIdentityBody(t, fields), &report))
			require.NoError(t, report.Validate(executionNow, "controller-a"))
			body, err := json.Marshal(report.Attempts[0].ResolvedRoute)
			require.NoError(t, err)
			var route map[string]any
			require.NoError(t, json.Unmarshal(body, &route))
			for _, key := range []string{"provider", "account_ref", "route_generation"} {
				if fields[key] == nil {
					require.NotContains(t, route, key)
				} else {
					require.Equal(t, fields[key], route[key])
				}
			}
		})
	}
}

func TestExecutionReportRouteIdentityRejects(t *testing.T) {
	cases := map[string]map[string]any{
		"incompatible claude": {"provider": "google", "account_ref": "anthropic/default"},
		"incompatible gemini": {"provider": "anthropic", "account_ref": "google/gemini"},
		"provider numeric":    {"provider": 185},
		"account object":      {"account_ref": map[string]any{"alias": "anthropic/default"}},
		"generation numeric":  {"route_generation": 185.1},
	}
	for _, value := range []string{"", "openai", "Anthropic", "google\n", "anthropic/key"} {
		cases["provider "+value] = map[string]any{"provider": value}
	}
	for _, value := range []string{"", "anthropic/default/secret", "claude/provider", "anthropic/default\n", "user@example.test", "/home/account", "sk-test-secret"} {
		cases["account "+value] = map[string]any{"account_ref": value}
	}
	for _, value := range []string{"", "0", "00.000", "-1", "+1", "1e3", "185.", ".1", "185.1.1", "185\n", "185 ", "secret=185", "sk-test-secret", strings.Repeat("1", 17), "1." + strings.Repeat("1", 17)} {
		cases["generation "+value] = map[string]any{"route_generation": value}
	}
	for name, fields := range cases {
		t.Run(name, func(t *testing.T) {
			var report ExecutionReport
			err := DecodeExecutionJSON(routeIdentityBody(t, fields), &report)
			if err == nil {
				err = report.Validate(executionNow, "controller-a")
			}
			require.Error(t, err)
			// A nearby valid request is the positive control for every rejection.
			var control ExecutionReport
			require.NoError(t, DecodeExecutionJSON(routeIdentityBody(t, map[string]any{"provider": "google", "account_ref": "google/gemini", "route_generation": "185.1"}), &control))
			require.NoError(t, control.Validate(executionNow, "controller-a"))
		})
	}
}

func TestExecutionReportRouteIdentityEnvOverride(t *testing.T) {
	validatePair := func(provider, accountRef string) error {
		var r ExecutionReport
		if err := DecodeExecutionJSON(routeIdentityBody(t, map[string]any{
			"provider": provider, "account_ref": accountRef, "route_generation": "185",
		}), &r); err != nil {
			return err
		}
		return r.Validate(executionNow, "controller-a")
	}

	t.Run("unset env allows neutral defaults and namespaced claude/gemini", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_ANTHROPIC_ACCOUNT_REF", "")
		t.Setenv("MESH_RUNTIME_GOOGLE_ACCOUNT_REF", "")
		require.NoError(t, validatePair("anthropic", "anthropic/default"))
		require.NoError(t, validatePair("google", "google/default"))
		require.NoError(t, validatePair("anthropic", "org-1/claude"))
		require.NoError(t, validatePair("google", "org-1/gemini"))
		require.Error(t, validatePair("anthropic", "org-1/other"))
	})

	t.Run("only anthropic env set falls back to google default", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_ANTHROPIC_ACCOUNT_REF", "provider-a/claude")
		t.Setenv("MESH_RUNTIME_GOOGLE_ACCOUNT_REF", "")
		require.NoError(t, validatePair("anthropic", "provider-a/claude"))
		require.NoError(t, validatePair("google", "google/gemini"))
		require.Error(t, validatePair("anthropic", "anthropic/default"))
		require.Error(t, validatePair("google", "provider-b/gemini"))
		require.Error(t, validatePair("anthropic", "unknown/ref"))
	})

	t.Run("only google env set falls back to anthropic default", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_ANTHROPIC_ACCOUNT_REF", "")
		t.Setenv("MESH_RUNTIME_GOOGLE_ACCOUNT_REF", "provider-b/gemini")
		require.NoError(t, validatePair("google", "provider-b/gemini"))
		require.NoError(t, validatePair("anthropic", "anthropic/default"))
		require.Error(t, validatePair("google", "google/gemini"))
	})

	t.Run("both env refs set enforces comma-separated allowlist", func(t *testing.T) {
		t.Setenv("MESH_RUNTIME_ANTHROPIC_ACCOUNT_REF", "provider-a/claude, provider-c/claude")
		t.Setenv("MESH_RUNTIME_GOOGLE_ACCOUNT_REF", "provider-b/gemini")
		require.NoError(t, validatePair("anthropic", "provider-a/claude"))
		require.NoError(t, validatePair("anthropic", "provider-c/claude"))
		require.NoError(t, validatePair("google", "provider-b/gemini"))
		require.Error(t, validatePair("anthropic", "anthropic/default"))
		require.Error(t, validatePair("google", "provider-a/claude"))
	})
}
