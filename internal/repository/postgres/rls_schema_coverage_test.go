package postgres

import (
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

// nonTenantTablesAllowlist lists the ONLY 30 tables in migrations/ that are
// intentionally exempt from workspace-scoped Row Level Security:
//   - 1 top-level tenant root: workspaces
//   - 10 user / OIDC / user-scoped tables
//   - 11 instance / catalog tables
//   - 8 one-off maintenance / backup tables (including transient TEMP table
//     agent_usage_backfilled created ON COMMIT DROP in 20261119300)
//
// Any new tenant table added in a future migration must enable RLS and define a
// policy using the normalized app.current_workspace_id UUID expression,
// or (only if genuinely non-tenant) be explicitly added and documented here.
var nonTenantTablesAllowlist = map[string]string{
	// Root tenant table (1)
	"workspaces": "top-level tenant table; RLS on workspaces itself is recursive",

	// User / OIDC tables (11)
	"users":                 "cross-tenant user identity table",
	"user_identities":       "cross-tenant external OIDC identity link table",
	"user_quotas":           "user-scoped owned-workspace quota overrides",
	"refresh_tokens":        "user-scoped refresh tokens",
	"push_subscriptions":    "user-scoped WebPush subscriptions",
	"oauth_clients":         "cross-tenant OAuth client registry",
	"oauth_identity_codes":  "user-scoped OAuth identity login codes",
	"user_runtime_configs":  "user-scoped runtime config",
	"user_runtime_history":  "user-scoped runtime history",
	"user_runtime_managers": "user-scoped runtime manager grant table",
	"user_ui_state":         "user-scoped UI preferences",

	// Instance / catalog tables (11)
	"extension_removals":          "instance-level extension removal audit log",
	"extension_repo_credentials":  "instance-level extension repo credentials",
	"installed_extensions":        "instance-level installed extension catalog",
	"instance_extension_config":   "instance-level extension config",
	"instance_extension_journal":  "instance-level extension journal",
	"instance_extension_policy":   "instance-level extension policy",
	"instance_extension_settings": "instance-level extension settings",
	"instance_signing_keys":       "instance-level signing keys",
	"instance_theme":              "instance-level theme settings",
	"model_prices":                "instance-level model pricing catalog",
	"scheduler_job_runs":          "instance-level scheduler job execution log",

	// One-off maintenance / backup tables (8)
	"agent_sessions_known_zero_followup_backup":  "one-off migration backup table (20261119100)",
	"agent_sessions_pre_known_zero_backup":       "one-off migration backup table (20261118100)",
	"agent_usage_backfilled":                     "transient TEMP table ON COMMIT DROP in backfill migration (20261119300)",
	"memory_daily_rollups":                       "global closed-day watermark table for nightly memory_stats_daily rollup",
	"memory_linker_simhash_repair_run":           "one-off migration repair run marker (20261121400)",
	"memory_simhash_backfill":                    "one-off migration backfill checkpoint (20261121240)",
	"memory_simhash_v1_anchor":                   "one-off migration anchor table (20261121240)",
	"runtime_admissions_removed_bindings_backup": "one-off migration backup table (20261028300)",
}

type rlsTableState struct {
	rlsEnabled bool
	rlsForced  bool
	policies   map[string]string
}

var (
	reGooseDirective = regexp.MustCompile(`(?m)^--\s*\+goose\s+(Up|Down)\b`)
	reCreateTable    = regexp.MustCompile(`(?is)^CREATE\s+(?:(?:TEMP|TEMPORARY|UNLOGGED)\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:public\.)?([a-zA-Z0-9_"]+)`)
	reDropTable      = regexp.MustCompile(`(?is)^DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?(.+?)(?:\s+(?:CASCADE|RESTRICT))?$`)
	reAlterRLS       = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?(?:public\.)?([a-zA-Z0-9_"]+)\s+(ENABLE|DISABLE)\s+ROW\s+LEVEL\s+SECURITY\b`)
	reAlterForceRLS  = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:ONLY\s+)?(?:public\.)?([a-zA-Z0-9_"]+)\s+(FORCE|NO\s+FORCE)\s+ROW\s+LEVEL\s+SECURITY\b`)
	reCreatePolicy   = regexp.MustCompile(`(?is)^CREATE\s+POLICY\s+([a-zA-Z0-9_"]+)\s+ON\s+(?:public\.)?([a-zA-Z0-9_"]+)\b(.+)$`)
	reDropPolicy     = regexp.MustCompile(`(?is)^DROP\s+POLICY\s+(?:IF\s+EXISTS\s+)?([a-zA-Z0-9_"]+)\s+ON\s+(?:public\.)?([a-zA-Z0-9_"]+)\b`)
	rePolicyCommand  = regexp.MustCompile(`^(?:as (?:permissive|restrictive) )?for (all|select|insert|update|delete)\b`)
	reWhitespace     = regexp.MustCompile(`\s+`)
)

func TestRLSSchemaCoverage(t *testing.T) {
	require.Len(t, nonTenantTablesAllowlist, 31, "non-tenant allowlist must contain exactly 31 documented entries")

	migrations, err := goose.CollectMigrations("../../../migrations", 0, math.MaxInt64)
	require.NoError(t, err)
	require.NotEmpty(t, migrations)

	tables := make(map[string]*rlsTableState)
	for _, m := range migrations {
		raw, rerr := os.ReadFile(m.Source)
		require.NoError(t, rerr)
		for _, upSQL := range extractGooseUpBlocks(string(raw)) {
			for _, stmt := range splitSQLStatements(upSQL) {
				applySchemaDDL(t, tables, stmt)
			}
		}
	}

	// Verify no stale allowlist entries and no accidental RLS on non-tenant tables.
	var staleAllowlist, unexpectedRLSOnExempt []string
	for name := range nonTenantTablesAllowlist {
		st, ok := tables[name]
		if !ok {
			staleAllowlist = append(staleAllowlist, name)
			continue
		}
		if st.rlsEnabled || st.rlsForced || len(st.policies) > 0 {
			unexpectedRLSOnExempt = append(unexpectedRLSOnExempt, name)
		}
	}
	sort.Strings(staleAllowlist)
	sort.Strings(unexpectedRLSOnExempt)
	require.Empty(t, staleAllowlist, "nonTenantTablesAllowlist contains tables not present in schema")
	require.Empty(t, unexpectedRLSOnExempt, "exempt non-tenant tables should not have RLS enabled")

	// Verify every non-allowlisted live table has RLS enabled, FORCE RLS enabled,
	// and a normalized workspace policy for every command.
	const wantExprNorm = "nullif(current_setting('app.current_workspace_id', true), '')::uuid"
	var missingRLS, missingForceRLS, missingPolicy, missingCommand, unnormalizedPolicy []string

	liveNames := make([]string, 0, len(tables))
	for name := range tables {
		liveNames = append(liveNames, name)
	}
	sort.Strings(liveNames)

	tenantCount := 0
	for _, name := range liveNames {
		if _, exempt := nonTenantTablesAllowlist[name]; exempt {
			continue
		}
		tenantCount++
		st := tables[name]
		if !st.rlsEnabled {
			missingRLS = append(missingRLS, name)
		}
		if !st.rlsForced {
			missingForceRLS = append(missingForceRLS, name)
		}
		if len(st.policies) == 0 {
			missingPolicy = append(missingPolicy, name)
			continue
		}
		covered := make(map[string]bool)
		for pname, pdef := range st.policies {
			norm := normalizeSQLSpaces(pdef)
			command := "all"
			if match := rePolicyCommand.FindStringSubmatch(norm); match != nil {
				command = match[1]
			}
			using, check, _ := strings.Cut(" "+norm, " with check ")
			_, using, _ = strings.Cut(using, " using ")
			if (command != "insert" && !strings.Contains(using, wantExprNorm)) ||
				(command != "select" && command != "delete" && !strings.Contains(check, wantExprNorm)) {
				unnormalizedPolicy = append(unnormalizedPolicy, name+"."+pname)
				continue
			}
			covered[command] = true
		}
		for _, command := range []string{"select", "insert", "update", "delete"} {
			if !covered["all"] && !covered[command] {
				missingCommand = append(missingCommand, name+"."+command)
			}
		}
	}

	require.Empty(t, missingRLS, "tenant tables missing ENABLE ROW LEVEL SECURITY")
	require.Empty(t, missingForceRLS, "tenant tables missing FORCE ROW LEVEL SECURITY")
	require.Empty(t, missingPolicy, "tenant tables missing CREATE POLICY")
	sort.Strings(unnormalizedPolicy)
	require.Empty(t, unnormalizedPolicy, "tenant policies missing NULLIF(current_setting('app.current_workspace_id', true), '')::uuid in USING or WITH CHECK for the policy command")
	require.Empty(t, missingCommand, "tenant tables missing a workspace policy for a command")
	require.Equal(t, 158, tenantCount, "expected tenant tables to include workspace_quotas")
}

func extractGooseUpBlocks(sqlText string) []string {
	locs := reGooseDirective.FindAllStringSubmatchIndex(sqlText, -1)
	if len(locs) == 0 {
		return nil
	}
	var blocks []string
	for i, loc := range locs {
		kind := sqlText[loc[2]:loc[3]]
		if !strings.EqualFold(kind, "Up") {
			continue
		}
		start := loc[1]
		end := len(sqlText)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		blocks = append(blocks, sqlText[start:end])
	}
	return blocks
}

// splitSQLStatements splits SQL into individual statements with comments stripped,
// respecting single-quoted strings, double-quoted identifiers, and dollar-quoted blocks.
func splitSQLStatements(sqlText string) []string {
	var stmts []string
	var cur strings.Builder
	n := len(sqlText)
	i := 0
	for i < n {
		// Line comment
		if i+1 < n && sqlText[i] == '-' && sqlText[i+1] == '-' {
			i += 2
			for i < n && sqlText[i] != '\n' {
				i++
			}
			cur.WriteByte(' ')
			continue
		}
		// Block comment (supports nesting in PostgreSQL)
		if i+1 < n && sqlText[i] == '/' && sqlText[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				switch {
				case i+1 < n && sqlText[i] == '/' && sqlText[i+1] == '*':
					depth++
					i += 2
				case i+1 < n && sqlText[i] == '*' && sqlText[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
			cur.WriteByte(' ')
			continue
		}
		// Single-quoted string literal
		if sqlText[i] == '\'' {
			cur.WriteByte(sqlText[i])
			i++
			for i < n {
				cur.WriteByte(sqlText[i])
				if sqlText[i] == '\'' {
					if i+1 < n && sqlText[i+1] == '\'' {
						i++
						cur.WriteByte(sqlText[i])
					} else {
						i++
						break
					}
				}
				i++
			}
			continue
		}
		// Double-quoted identifier
		if sqlText[i] == '"' {
			cur.WriteByte(sqlText[i])
			i++
			for i < n {
				cur.WriteByte(sqlText[i])
				if sqlText[i] == '"' {
					if i+1 < n && sqlText[i+1] == '"' {
						i++
						cur.WriteByte(sqlText[i])
					} else {
						i++
						break
					}
				}
				i++
			}
			continue
		}
		// Dollar-quoted literal ($tag$...$tag$)
		if sqlText[i] == '$' {
			if tag, ok := parseDollarTag(sqlText[i:]); ok {
				cur.WriteString(tag)
				i += len(tag)
				endIdx := strings.Index(sqlText[i:], tag)
				if endIdx < 0 {
					cur.WriteString(sqlText[i:])
					i = n
				} else {
					cur.WriteString(sqlText[i : i+endIdx+len(tag)])
					i += endIdx + len(tag)
				}
				continue
			}
		}
		if sqlText[i] == ';' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				stmts = append(stmts, s)
			}
			cur.Reset()
			i++
			continue
		}
		cur.WriteByte(sqlText[i])
		i++
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		stmts = append(stmts, s)
	}
	return stmts
}

func parseDollarTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if ch == '$' {
			return s[:i+1], true
		}
		isIdent := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || (i > 1 && ch >= '0' && ch <= '9')
		if !isIdent {
			return "", false
		}
	}
	return "", false
}

func applySchemaDDL(t *testing.T, tables map[string]*rlsTableState, stmt string) {
	t.Helper()
	if m := reCreateTable.FindStringSubmatch(stmt); m != nil {
		name := cleanIdent(m[1])
		if _, exists := tables[name]; !exists {
			tables[name] = &rlsTableState{policies: make(map[string]string)}
		}
		return
	}
	if m := reDropTable.FindStringSubmatch(stmt); m != nil {
		for _, part := range strings.Split(m[1], ",") {
			part = strings.TrimSpace(part)
			part = strings.TrimPrefix(strings.ToLower(part), "public.")
			part = strings.Fields(part)[0]
			delete(tables, cleanIdent(part))
		}
		return
	}
	if m := reAlterRLS.FindStringSubmatch(stmt); m != nil {
		name := cleanIdent(m[1])
		st, ok := tables[name]
		require.Truef(t, ok, "ALTER TABLE ... ROW LEVEL SECURITY on unknown table %q", name)
		st.rlsEnabled = strings.EqualFold(m[2], "ENABLE")
		return
	}
	if m := reAlterForceRLS.FindStringSubmatch(stmt); m != nil {
		name := cleanIdent(m[1])
		st, ok := tables[name]
		require.Truef(t, ok, "ALTER TABLE ... FORCE/NO FORCE ROW LEVEL SECURITY on unknown table %q", name)
		st.rlsForced = strings.EqualFold(m[2], "FORCE")
		return
	}
	if m := reCreatePolicy.FindStringSubmatch(stmt); m != nil {
		pname := cleanIdent(m[1])
		tname := cleanIdent(m[2])
		st, ok := tables[tname]
		require.Truef(t, ok, "CREATE POLICY %q on unknown table %q", pname, tname)
		st.policies[pname] = m[3]
		return
	}
	if m := reDropPolicy.FindStringSubmatch(stmt); m != nil {
		pname := cleanIdent(m[1])
		tname := cleanIdent(m[2])
		if st, ok := tables[tname]; ok {
			delete(st.policies, pname)
		}
	}
}

func cleanIdent(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"`)
	return strings.ToLower(s)
}

func normalizeSQLSpaces(s string) string {
	lower := strings.ToLower(s)
	// Normalize comma spacing like "true,''" -> "true, ''"
	lower = strings.ReplaceAll(lower, ",", ", ")
	return strings.TrimSpace(reWhitespace.ReplaceAllString(lower, " "))
}
