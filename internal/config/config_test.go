package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Load had no test coverage at all before this — any change to it (however
// small) pulls the whole function into a PR's diff-coverage measurement, so
// a one-line addition like AllowRegistration needs a real test alongside it.

func TestLoad_Defaults(t *testing.T) {
	cfg := Load()
	require.NotNil(t, cfg)

	assert.Equal(t, "0.0.0.0", cfg.Server.Host)
	assert.Equal(t, 8005, cfg.Server.Port)
	assert.Equal(t, "text", cfg.Server.LogFormat)
	assert.Equal(t, "info", cfg.Server.LogLevel)
	assert.Equal(t, "mesh", cfg.Database.Name)
	assert.True(t, cfg.Auth.AllowRegistration, "self-host registration must default to open so existing installs keep working")
}

func TestLoad_AllowRegistrationOverride(t *testing.T) {
	t.Setenv("MESH_ALLOW_REGISTRATION", "false")

	cfg := Load()

	assert.False(t, cfg.Auth.AllowRegistration)
}

// An unset MESH_BASE_URL produces invite links pointing at the invitee's own
// machine. The API warns about it at startup, so the "is it the fallback?"
// question has to be answerable rather than guessed at by string-matching in
// main().
func TestLoad_BaseURLDefaultsToDevServerAndIsFlagged(t *testing.T) {
	cfg := Load()

	assert.Equal(t, DefaultBaseURL, cfg.Email.BaseURL)
	assert.True(t, cfg.Email.BaseURLIsDefault(), "an unset MESH_BASE_URL must be reported as the fallback")
}

func TestLoad_BaseURLOverrideIsNotFlagged(t *testing.T) {
	t.Setenv("MESH_BASE_URL", "https://mesh.example.com")

	cfg := Load()

	assert.Equal(t, "https://mesh.example.com", cfg.Email.BaseURL)
	assert.False(t, cfg.Email.BaseURLIsDefault())
}

// The compose stack generates the metrics token into a file rather than
// requiring it in .env, because a required-with-no-default variable breaks
// `docker compose up` for every install that predates it (2026-07-29,
// an existing self-hosted instance). These cover the precedence that makes that
// possible.

func TestLoad_MetricsTokenFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics_token")
	// Trailing newline is what `echo > file` produces; it must not become
	// part of the token, or the bearer comparison never matches.
	require.NoError(t, os.WriteFile(path, []byte("tok-from-file\n"), 0o600))
	t.Setenv("MESH_METRICS_TOKEN_FILE", path)

	assert.Equal(t, "tok-from-file", Load().Server.MetricsToken)
}

func TestLoad_MetricsTokenEnvBeatsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics_token")
	require.NoError(t, os.WriteFile(path, []byte("tok-from-file"), 0o600))
	t.Setenv("MESH_METRICS_TOKEN_FILE", path)
	t.Setenv("MESH_METRICS_TOKEN", "tok-from-env")

	assert.Equal(t, "tok-from-env", Load().Server.MetricsToken)
}

func TestLoad_MetricsTokenMissingFileLeavesEndpointOpen(t *testing.T) {
	// An unreadable file must not be fatal: a monitoring knob is not worth
	// refusing to boot over, and empty means "open", which is the historical
	// behavior for deploys that gate /metrics at the network layer.
	t.Setenv("MESH_METRICS_TOKEN_FILE", filepath.Join(t.TempDir(), "absent"))

	assert.Empty(t, Load().Server.MetricsToken)
}

func TestLoad_MetricsTokenUnsetByDefault(t *testing.T) {
	assert.Empty(t, Load().Server.MetricsToken)
}

// The NATS stream-limit defaults must match the values that
// eventbus.DefaultConfig() previously hardcoded (10 GB / 30 days / 256 KB /
// 1 replica) — leaving the new env vars unset must change nothing for an
// existing deployment.
func TestLoad_NATSStreamLimitDefaults(t *testing.T) {
	cfg := Load()

	// cfg.NATS.URL is deliberately not asserted here: `make ci` runs the
	// whole suite with NATS_URL pointed at its per-checkout compose port
	// (see ci-test in the Makefile), same reason TestLoad_Defaults above
	// never checks it either.
	assert.Equal(t, "http://localhost:8223", cfg.NATS.MonitorURL)
	assert.Equal(t, int64(10*1024*1024*1024), cfg.NATS.StreamMaxBytes)
	assert.Equal(t, 30*24*time.Hour, cfg.NATS.StreamMaxAge)
	assert.Equal(t, int32(256*1024), cfg.NATS.MaxMsgSize)
	assert.Equal(t, 1, cfg.NATS.Replicas)
}

func TestLoad_NATSStreamLimitOverrides(t *testing.T) {
	t.Setenv("NATS_MONITOR_URL", "http://nats:8222")
	t.Setenv("NATS_STREAM_MAX_BYTES", "1048576")
	t.Setenv("NATS_STREAM_MAX_AGE", "24h")
	t.Setenv("NATS_MAX_MSG_SIZE", "1024")
	t.Setenv("NATS_REPLICAS", "3")

	cfg := Load()

	assert.Equal(t, "http://nats:8222", cfg.NATS.MonitorURL)
	assert.Equal(t, int64(1048576), cfg.NATS.StreamMaxBytes)
	assert.Equal(t, 24*time.Hour, cfg.NATS.StreamMaxAge)
	assert.Equal(t, int32(1024), cfg.NATS.MaxMsgSize)
	assert.Equal(t, 3, cfg.NATS.Replicas)
}

// A malformed NATS_STREAM_MAX_BYTES (getEnvInt64's parse-failure path) must
// fall back to the default rather than zeroing out the stream's storage
// limit.
func TestLoad_NATSStreamMaxBytesInvalidFallsBackToDefault(t *testing.T) {
	t.Setenv("NATS_STREAM_MAX_BYTES", "not-a-number")

	cfg := Load()

	assert.Equal(t, int64(10*1024*1024*1024), cfg.NATS.StreamMaxBytes)
}

// TestLoad_HumanGateDefaultTimeoutHours_Defaults pins the value itself, not just that
// SOME default exists: an internal policy decision is specifically 24,
// not 72h — a silently-reverted default would ship the wrong policy
// with every other test in this file staying green.
func TestLoad_HumanGateDefaultTimeoutHours_Defaults(t *testing.T) {
	cfg := Load()

	assert.Equal(t, 24, cfg.HumanGate.DefaultTimeoutHours)
}

func TestLoad_HumanGateDefaultTimeoutHours_Override(t *testing.T) {
	t.Setenv("HUMAN_GATE_DEFAULT_TIMEOUT_H", "48")

	cfg := Load()

	assert.Equal(t, 48, cfg.HumanGate.DefaultTimeoutHours)
}

// A malformed HUMAN_GATE_DEFAULT_TIMEOUT_H must fall back to the default rather than
// zeroing out the window — getEnvInt's own parse-failure path, pinned here because a
// zeroed window would (absent TaskRepo's own defaultGateTimeoutHoursOrDefault floor)
// mean every soft gate's auto-deadline computes as "right now".
func TestLoad_HumanGateDefaultTimeoutHours_InvalidFallsBackToDefault(t *testing.T) {
	t.Setenv("HUMAN_GATE_DEFAULT_TIMEOUT_H", "not-a-number")

	cfg := Load()

	assert.Equal(t, 24, cfg.HumanGate.DefaultTimeoutHours)
}

// A NATS_MAX_MSG_SIZE outside int32's range must fall back to the default,
// not wrap silently. int32(getEnvInt(...)) truncated a value like this into
// an unrelated, possibly negative, number instead — caught by CodeQL on
// PR #720 before this test existed.
func TestLoad_NATSMaxMsgSizeOutOfInt32RangeFallsBackToDefault(t *testing.T) {
	t.Setenv("NATS_MAX_MSG_SIZE", "5000000000") // > math.MaxInt32

	cfg := Load()

	assert.Equal(t, int32(256*1024), cfg.NATS.MaxMsgSize)
}

// The Telegram channel's instance switch. The default is the whole
// point of the flag: an existing self-hosted instance runs the channel and never sets
// the variable, so a default of false would have turned OFF a working channel
// on the instance this change was required not to touch. Disabling is opt-in.
func TestLoad_TelegramEnabledDefaultsToTrue(t *testing.T) {
	cfg := Load()

	assert.True(t, cfg.Telegram.Enabled,
		"an instance that has not heard of MESH_TELEGRAM_ENABLED must keep the Telegram channel")
}

func TestLoad_TelegramEnabledOverride(t *testing.T) {
	// Both spellings, because deployment manifests may write either one and a
	// flag that only understands the other reads as "still on" with no error.
	for _, off := range []string{"false", "0"} {
		t.Run(off, func(t *testing.T) {
			t.Setenv("MESH_TELEGRAM_ENABLED", off)

			cfg := Load()

			assert.False(t, cfg.Telegram.Enabled)
		})
	}
}

// The OAuth token/revoke endpoints have their own per-IP budget. Unset, it
// must follow APIRPM — the value both endpoints used before the setting
// existed — so upgrading changes nothing until an operator sets it.
func TestLoad_OAuthTokenRPM(t *testing.T) {
	t.Run("unset follows APIRPM default", func(t *testing.T) {
		cfg := Load()
		assert.Equal(t, 600, cfg.RateLimit.OAuthTokenRPM)
		assert.Equal(t, cfg.RateLimit.APIRPM, cfg.RateLimit.OAuthTokenRPM)
	})
	t.Run("unset follows a customised APIRPM", func(t *testing.T) {
		t.Setenv("MESH_RATE_LIMIT_API_RPM", "1200")
		cfg := Load()
		assert.Equal(t, 1200, cfg.RateLimit.OAuthTokenRPM)
	})
	t.Run("empty value (the compose default) follows APIRPM", func(t *testing.T) {
		t.Setenv("MESH_RATE_LIMIT_OAUTH_TOKEN_RPM", "")
		cfg := Load()
		assert.Equal(t, cfg.RateLimit.APIRPM, cfg.RateLimit.OAuthTokenRPM)
	})
	t.Run("own setting wins and leaves APIRPM alone", func(t *testing.T) {
		t.Setenv("MESH_RATE_LIMIT_API_RPM", "600")
		t.Setenv("MESH_RATE_LIMIT_OAUTH_TOKEN_RPM", "2400")
		cfg := Load()
		assert.Equal(t, 2400, cfg.RateLimit.OAuthTokenRPM)
		assert.Equal(t, 600, cfg.RateLimit.APIRPM)
	})
}

func TestLoad_ExtensionDataPurgeOffByDefault(t *testing.T) {
	cfg := Load()
	assert.False(t, cfg.ExtensionRetention.PurgeEnabled, "prod must not change: purge is opt-in")
	assert.Equal(t, 30*24*time.Hour, cfg.ExtensionRetention.Retention)
}

// COMMENT_TEXT_GATE_PARSING defaults to on so prod keeps arming/clearing gates from
// comment text until the fleet switches it off; only an explicit off value turns it off.
func TestLoad_CommentTextGateParsing(t *testing.T) {
	for _, tc := range []struct {
		val  string
		set  bool
		want bool
	}{
		{set: false, want: true},
		{val: "on", set: true, want: true},
		{val: "off", set: true, want: false},
		{val: " OFF ", set: true, want: false},
		{val: "false", set: true, want: false},
		{val: "0", set: true, want: false},
		{val: "of", set: true, want: true},
	} {
		t.Run(tc.val, func(t *testing.T) {
			if tc.set {
				t.Setenv("COMMENT_TEXT_GATE_PARSING", tc.val)
			} else {
				os.Unsetenv("COMMENT_TEXT_GATE_PARSING")
			}
			assert.Equal(t, tc.want, Load().HumanGate.CommentTextParsing)
		})
	}
}

// MESH_RATE_LIMIT_API_RPM_OVERRIDES: unset must leave prod as it
// was, a valid list must parse into RateLimitKeyByActor keys, and anything
// malformed must stop the API from starting rather than be skipped.
func TestLoad_APIRPMOverridesUnsetIsEmpty(t *testing.T) {
	t.Setenv("MESH_RATE_LIMIT_API_RPM_OVERRIDES", "")
	cfg := Load()
	assert.Empty(t, cfg.RateLimit.APIRPMOverrides)
	assert.NoError(t, cfg.Validate())
	assert.Equal(t, 600, cfg.RateLimit.APIRPM)
}

func TestLoad_APIRPMOverridesParsed(t *testing.T) {
	t.Setenv("MESH_RATE_LIMIT_API_RPM_OVERRIDES",
		"user:0D7B5A7E-1C2B-4E7A-9F00-3A1B2C3D4E5F=3000, agent:6f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0b=1200")
	cfg := Load()
	require.NoError(t, cfg.Validate())
	assert.Equal(t, map[string]int{
		"user:0d7b5a7e-1c2b-4e7a-9f00-3a1b2c3d4e5f":  3000,
		"agent:6f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0b": 1200,
	}, cfg.RateLimit.APIRPMOverrides)
}

func TestLoad_APIRPMOverridesGarbageRefusesToStart(t *testing.T) {
	t.Setenv("MESH_RATE_LIMIT_API_RPM_OVERRIDES", "garbage")
	err := Load().Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MESH_RATE_LIMIT_API_RPM_OVERRIDES")
}

func TestParseRPMOverrides_RejectsMalformedEntries(t *testing.T) {
	const id = "0d7b5a7e-1c2b-4e7a-9f00-3a1b2c3d4e5f"
	for _, raw := range []string{
		"user:" + id,                            // no rpm
		"ip:" + id + "=10",                      // unknown kind
		"user:not-a-uuid=10",                    // bad uuid
		"user:" + id + "=0",                     // non-positive
		"user:" + id + "=ten",                   // not a number
		"user:" + id + "=10,user:" + id + "=20", // duplicate
	} {
		_, err := ParseRPMOverrides(raw)
		assert.Error(t, err, raw)
	}
}

func TestLoad_ReassignReleasesCheckout(t *testing.T) {
	assert.False(t, Load().Checkout.ReassignReleases, "off unless the instance turns it on")

	t.Setenv("MESH_REASSIGN_RELEASES_CHECKOUT", "true")
	assert.True(t, Load().Checkout.ReassignReleases)
}

func TestLoad_MemoryReadLogDefaultsOnAndCanBeDisabled(t *testing.T) {
	t.Setenv("MEMORY_READ_LOG", "")
	require.True(t, Load().MemoryReadLog)
	t.Setenv("MEMORY_READ_LOG", "false")
	require.False(t, Load().MemoryReadLog)
	t.Setenv("MEMORY_READ_LOG", "true")
	require.True(t, Load().MemoryReadLog)
}

func TestLoad_ExternalizedOSSPolicyDefaultsFailClosed(t *testing.T) {
	t.Setenv("MESH_PROJECT_SLUG_ALIASES", "")
	t.Setenv("MESH_BACKLOG_PROMOTION_ADVISORY_ENABLED", "")
	t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", "")
	t.Setenv("MESH_BACKLOG_HUMAN_GATE_LABELS", "")
	t.Setenv("MESH_BACKLOG_HUMAN_GATE_ADDRESSEES", "")
	t.Setenv("MESH_BACKLOG_PASSIVE_WAIT_LABELS", "")
	t.Setenv("MESH_BACKLOG_NO_PROMOTE_LABELS", "")
	t.Setenv("MESH_PRECHANGE_COMMIT_BASE_URL", "")
	t.Setenv("MESH_LEAD_ACCEPT_PROJECT", "")
	t.Setenv("MESH_LEAD_ACCEPT_WORKSPACE_ID", "")
	t.Setenv("MESH_LEAD_ACCEPT_EVIDENCE_PROJECT_ID", "")
	t.Setenv("MESH_GATE_INTAKE_ARTICLE_PREFIX", "")
	t.Setenv("MESH_GATE_INTAKE_PROJECT_ID", "")
	t.Setenv("MESH_EXTENSION_INSTALL_COUNTER", "")

	cfg := Load()
	require.NoError(t, cfg.Validate())
	assert.Empty(t, cfg.Memory.ProjectSlugAliases)
	assert.False(t, cfg.BacklogPromotion.AdvisoryEnabled)
	assert.Equal(t, uuid.Nil, cfg.BacklogPromotion.WorkspaceID)
	assert.Empty(t, cfg.BacklogPromotion.HumanGateLabels)
	assert.Empty(t, cfg.BacklogPromotion.HumanGateAddressees)
	assert.Empty(t, cfg.BacklogPromotion.PassiveWaitLabels)
	assert.Empty(t, cfg.BacklogPromotion.NoPromoteLabels)
	assert.Empty(t, cfg.Prechange.CommitBaseURL)
	assert.Empty(t, cfg.LeadAccept.Project)
	assert.Equal(t, uuid.Nil, cfg.LeadAccept.WorkspaceID)
	assert.Equal(t, uuid.Nil, cfg.LeadAccept.EvidenceProjectID)
	assert.False(t, cfg.LeadAccept.Enabled())
	assert.Empty(t, cfg.GateIntake.ArticlePrefix)
	assert.Zero(t, cfg.GateIntake.ProjectID)
	assert.False(t, cfg.GateIntake.Enabled())
	assert.False(t, cfg.Extensions.InstallCounter)
	assert.Equal(t, "google/gemini/api", cfg.Runtime.GeminiAPIProfile)
	assert.Equal(t, "google/gemini", cfg.Runtime.GeminiAPIAccount)
	assert.Equal(t, "google-native", cfg.Runtime.GeminiNativeAccount)
	assert.Equal(t, "anthropic/default", cfg.Runtime.AnthropicAccountRef)
	assert.Equal(t, "google/gemini", cfg.Runtime.GoogleAccountRef)
}

func TestLoad_ProjectSlugAliasesAndPolicyValidation(t *testing.T) {
	t.Run("comma pairs with empty entry skipped", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", "app=app-main, , acme-app=app-main")
		cfg := Load()
		require.NoError(t, cfg.Validate())
		assert.Equal(t, map[string]string{
			"app":      "app-main",
			"acme-app": "app-main",
		}, cfg.Memory.ProjectSlugAliases)
	})
	t.Run("json object", func(t *testing.T) {
		t.Setenv("MESH_PROJECT_SLUG_ALIASES", `{"app":"app-main"}`)
		cfg := Load()
		require.NoError(t, cfg.Validate())
		assert.Equal(t, map[string]string{"app": "app-main"}, cfg.Memory.ProjectSlugAliases)
	})
	t.Run("valid policy UUIDs and positive gate intake project ID", func(t *testing.T) {
		wsID := uuid.New()
		laWS := uuid.New()
		evProj := uuid.New()
		t.Setenv("MESH_BACKLOG_PROMOTION_WORKSPACE_ID", wsID.String())
		t.Setenv("MESH_LEAD_ACCEPT_WORKSPACE_ID", laWS.String())
		t.Setenv("MESH_LEAD_ACCEPT_EVIDENCE_PROJECT_ID", evProj.String())
		t.Setenv("MESH_GATE_INTAKE_PROJECT_ID", "12")
		cfg := Load()
		require.NoError(t, cfg.Validate())
		assert.Equal(t, wsID, cfg.BacklogPromotion.WorkspaceID)
		assert.Equal(t, laWS, cfg.LeadAccept.WorkspaceID)
		assert.Equal(t, evProj, cfg.LeadAccept.EvidenceProjectID)
		assert.Equal(t, int64(12), cfg.GateIntake.ProjectID)
	})
	t.Run("invalid values fail Validate", func(t *testing.T) {
		cases := []struct {
			name   string
			envKey string
			badVal string
		}{
			{"aliases missing equals", "MESH_PROJECT_SLUG_ALIASES", "missing-equals"},
			{"aliases invalid json", "MESH_PROJECT_SLUG_ALIASES", "{not-json"},
			{"aliases json empty key", "MESH_PROJECT_SLUG_ALIASES", `{"":"target"}`},
			{"aliases json empty value", "MESH_PROJECT_SLUG_ALIASES", `{"alias":"  "}`},
			{"aliases comma empty key", "MESH_PROJECT_SLUG_ALIASES", "=target"},
			{"aliases comma empty value", "MESH_PROJECT_SLUG_ALIASES", "alias="},
			{"aliases comma duplicate", "MESH_PROJECT_SLUG_ALIASES", "app=one,app=two"},
			{"backlog workspace bad uuid", "MESH_BACKLOG_PROMOTION_WORKSPACE_ID", "not-a-uuid"},
			{"lead accept workspace bad uuid", "MESH_LEAD_ACCEPT_WORKSPACE_ID", "not-a-uuid"},
			{"lead accept evidence project bad uuid", "MESH_LEAD_ACCEPT_EVIDENCE_PROJECT_ID", "not-a-uuid"},
			{"gate intake zero project id", "MESH_GATE_INTAKE_PROJECT_ID", "0"},
			{"gate intake non-int project id", "MESH_GATE_INTAKE_PROJECT_ID", "abc"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(tc.envKey, tc.badVal)
				err := Load().Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.envKey)
			})
		}
	})
}

func TestLoad_LogDefaultsAndOverrides(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		t.Setenv("LOG_FORMAT", "")
		t.Setenv("LOG_LEVEL", "")
		require.NoError(t, os.Unsetenv("LOG_FORMAT"))
		require.NoError(t, os.Unsetenv("LOG_LEVEL"))

		cfg := Load()
		assert.Equal(t, "text", cfg.Server.LogFormat)
		assert.Equal(t, "info", cfg.Server.LogLevel)
	})

	t.Run("overrides from env", func(t *testing.T) {
		t.Setenv("LOG_FORMAT", "json")
		t.Setenv("LOG_LEVEL", "debug")

		cfg := Load()
		assert.Equal(t, "json", cfg.Server.LogFormat)
		assert.Equal(t, "debug", cfg.Server.LogLevel)
	})
}

func TestLoad_OTelDefaultsAndOverrides(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_SERVICE_NAME", "")
		t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "")
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "")
		require.NoError(t, os.Unsetenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
		require.NoError(t, os.Unsetenv("OTEL_SERVICE_NAME"))
		require.NoError(t, os.Unsetenv("OTEL_EXPORTER_OTLP_INSECURE"))
		require.NoError(t, os.Unsetenv("OTEL_TRACES_SAMPLER_ARG"))

		cfg := Load()
		assert.Empty(t, cfg.OTel.Endpoint)
		assert.False(t, cfg.OTel.Enabled())
		assert.Equal(t, "evc-mesh-api", cfg.OTel.ServiceName)
		assert.False(t, cfg.OTel.Insecure)
		assert.Equal(t, 1.0, cfg.OTel.SampleRatio)
	})

	t.Run("whitespace endpoint stays disabled and empty service falls back", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "   ")
		t.Setenv("OTEL_SERVICE_NAME", "  ")

		cfg := Load()
		assert.Empty(t, cfg.OTel.Endpoint)
		assert.False(t, cfg.OTel.Enabled())
		assert.Equal(t, "evc-mesh-api", cfg.OTel.ServiceName)
	})

	t.Run("enabled with overrides", func(t *testing.T) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", " http://localhost:4318 ")
		t.Setenv("OTEL_SERVICE_NAME", "mesh-custom")
		t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
		t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0.25")

		cfg := Load()
		assert.Equal(t, "http://localhost:4318", cfg.OTel.Endpoint)
		assert.True(t, cfg.OTel.Enabled())
		assert.Equal(t, "mesh-custom", cfg.OTel.ServiceName)
		assert.True(t, cfg.OTel.Insecure)
		assert.Equal(t, 0.25, cfg.OTel.SampleRatio)
	})

	t.Run("sample ratio clamping and invalid fallback", func(t *testing.T) {
		cases := []struct {
			raw  string
			want float64
		}{
			{"0", 0.0},
			{"1", 1.0},
			{"-0.5", 0.0},
			{"2.5", 1.0},
			{"-Inf", 0.0},
			{"+Inf", 1.0},
			{"NaN", 1.0},
			{"not-a-float", 1.0},
			{"   ", 1.0},
		}
		for _, tc := range cases {
			t.Run(tc.raw, func(t *testing.T) {
				t.Setenv("OTEL_TRACES_SAMPLER_ARG", tc.raw)
				assert.Equal(t, tc.want, Load().OTel.SampleRatio)
			})
		}
	})
}

func TestLoad_BacklogPromotionAndFleetFeatureOptIn(t *testing.T) {
	t.Setenv("MESH_BACKLOG_PROMOTION_ADVISORY_ENABLED", "true")
	t.Setenv("MESH_BACKLOG_PASSIVE_WAIT_LABELS", "park:wait-lead, custom-triage ")
	t.Setenv("MESH_BACKLOG_HUMAN_GATE_LABELS", "needs:lead")
	t.Setenv("MESH_BACKLOG_NO_PROMOTE_LABELS", "hold:release")
	t.Setenv("MESH_LEAD_ACCEPT_PROJECT", "acme/app")
	t.Setenv("MESH_GATE_INTAKE_PROJECT_ID", "12")

	cfg := Load()
	require.NoError(t, cfg.Validate())
	assert.True(t, cfg.BacklogPromotion.AdvisoryEnabled)
	assert.Equal(t, []string{"park:wait-lead", "custom-triage"}, cfg.BacklogPromotion.PassiveWaitLabels)
	assert.Equal(t, []string{"needs:lead"}, cfg.BacklogPromotion.HumanGateLabels)
	assert.Equal(t, []string{"hold:release"}, cfg.BacklogPromotion.NoPromoteLabels)
	assert.True(t, cfg.LeadAccept.Enabled())
	assert.True(t, cfg.GateIntake.Enabled())
}

func TestLoad_DatabaseAppDSN(t *testing.T) {
	t.Run("unset returns empty AppDSN", func(t *testing.T) {
		t.Setenv("DATABASE_APP_URL", "")
		t.Setenv("DB_APP_USER", "")
		t.Setenv("DB_APP_PASSWORD", "")

		cfg := Load()
		assert.Empty(t, cfg.Database.AppDSN())
	})

	t.Run("whitespace only returns empty AppDSN", func(t *testing.T) {
		t.Setenv("DATABASE_APP_URL", "   ")
		t.Setenv("DB_APP_USER", "   ")
		t.Setenv("DB_APP_PASSWORD", "ignored-without-user")

		cfg := Load()
		assert.Empty(t, cfg.Database.AppDSN())
	})

	t.Run("DB_APP_USER without DB_APP_PASSWORD parses cleanly in pq", func(t *testing.T) {
		t.Setenv("DATABASE_APP_URL", "")
		t.Setenv("DB_HOST", "pg.internal")
		t.Setenv("DB_PORT", "5432")
		t.Setenv("DB_NAME", "meshdb")
		t.Setenv("DB_SSL_MODE", "require")
		t.Setenv("DB_APP_USER", "mesh_app")
		t.Setenv("DB_APP_PASSWORD", "")

		cfg := Load()
		dsn := cfg.Database.AppDSN()
		assert.Equal(t, "postgres://mesh_app@pg.internal:5432/meshdb?sslmode=require", dsn)

		parsed, err := pq.NewConfig(dsn)
		require.NoError(t, err)
		assert.Equal(t, "mesh_app", parsed.User)
		assert.Empty(t, parsed.Password)
		assert.Equal(t, "pg.internal", parsed.Host)
		assert.Equal(t, uint16(5432), parsed.Port)
		assert.Equal(t, "meshdb", parsed.Database)
		assert.Equal(t, pq.SSLModeRequire, parsed.SSLMode)
	})

	t.Run("special characters in password, user, and dbname survive pq parsing", func(t *testing.T) {
		t.Setenv("DATABASE_APP_URL", "")
		t.Setenv("DB_HOST", "pg.internal")
		t.Setenv("DB_PORT", "5433")
		t.Setenv("DB_NAME", "mesh db")
		t.Setenv("DB_SSL_MODE", "verify-full")
		t.Setenv("DB_APP_USER", "app user")
		t.Setenv("DB_APP_PASSWORD", `p'w \ @:/?#%`)

		cfg := Load()
		dsn := cfg.Database.AppDSN()
		parsed, err := pq.NewConfig(dsn)
		require.NoError(t, err)
		assert.Equal(t, "app user", parsed.User)
		assert.Equal(t, `p'w \ @:/?#%`, parsed.Password)
		assert.Equal(t, "pg.internal", parsed.Host)
		assert.Equal(t, uint16(5433), parsed.Port)
		assert.Equal(t, "mesh db", parsed.Database)
		assert.Equal(t, pq.SSLModeVerifyFull, parsed.SSLMode)
	})

	t.Run("empty and partial host/port/dbname/sslmode fields stay valid for pq", func(t *testing.T) {
		emptyFields := DatabaseConfig{AppUser: "mesh_app"}
		dsn := emptyFields.AppDSN()
		assert.Equal(t, "postgres://mesh_app@", dsn)
		parsed, err := pq.NewConfig(dsn)
		require.NoError(t, err)
		assert.Equal(t, "mesh_app", parsed.User)
		assert.Empty(t, parsed.Password)

		unixSock := DatabaseConfig{Host: "/var/run/postgresql", Port: 5432, Name: "mesh", SSLMode: "disable", AppUser: "mesh_app", AppPassword: "pw"}
		sockDSN := unixSock.AppDSN()
		parsedSock, err := pq.NewConfig(sockDSN)
		require.NoError(t, err)
		assert.Equal(t, "/var/run/postgresql", parsedSock.Host)
		assert.Equal(t, uint16(5432), parsedSock.Port)
		assert.Equal(t, "mesh", parsedSock.Database)
		assert.Equal(t, "mesh_app", parsedSock.User)
		assert.Equal(t, "pw", parsedSock.Password)
	})

	t.Run("DATABASE_APP_URL overrides DB_APP_USER and parses in pq", func(t *testing.T) {
		t.Setenv("DATABASE_APP_URL", " postgres://mesh_app:secret@pg:5432/mesh?sslmode=disable ")
		t.Setenv("DB_APP_USER", "other_user")
		t.Setenv("DB_APP_PASSWORD", "other_pw")

		cfg := Load()
		dsn := cfg.Database.AppDSN()
		assert.Equal(t, "postgres://mesh_app:secret@pg:5432/mesh?sslmode=disable", dsn)

		parsed, err := pq.NewConfig(dsn)
		require.NoError(t, err)
		assert.Equal(t, "mesh_app", parsed.User)
		assert.Equal(t, "secret", parsed.Password)
		assert.Equal(t, "pg", parsed.Host)
		assert.Equal(t, uint16(5432), parsed.Port)
		assert.Equal(t, "mesh", parsed.Database)
		assert.Equal(t, pq.SSLModeDisable, parsed.SSLMode)
	})
}

func TestLoad_DefaultLocale(t *testing.T) {
	t.Setenv("MESH_DEFAULT_LOCALE", "")
	require.NoError(t, os.Unsetenv("MESH_DEFAULT_LOCALE"))
	cfg := Load()
	require.Equal(t, "en", cfg.DefaultLocale)
	require.NoError(t, cfg.Validate())
	for _, raw := range []string{"ru", " RU ", "en", " EN "} {
		t.Setenv("MESH_DEFAULT_LOCALE", raw)
		cfg = Load()
		require.NoError(t, cfg.Validate())
		require.Equal(t, strings.ToLower(strings.TrimSpace(raw)), cfg.DefaultLocale)
	}
	for _, raw := range []string{"", " ", "fr", "ru-RU"} {
		t.Setenv("MESH_DEFAULT_LOCALE", raw)
		require.ErrorContains(t, Load().Validate(), "MESH_DEFAULT_LOCALE")
	}
}
