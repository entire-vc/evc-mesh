package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestRuntimeHTTPQuotaCurrent(t *testing.T) {
	f := newRuntimeHTTP(t)
	ctx := context.Background()
	base := "/workspaces/" + f.owner.String()
	analytics := base + "/analytics/quota"
	current := analytics + "/current"
	userHeaders := func(id uuid.UUID) map[string]string {
		return map[string]string{"X-Test-User": id.String()}
	}
	agentHeaders := func(id uuid.UUID) map[string]string {
		return map[string]string{"X-Test-Agent": id.String(), "X-Test-Agent-Workspace": f.owner.String()}
	}
	read := func(headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, current, http.NoBody)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		f.e.ServeHTTP(rec, req)
		require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
		return rec
	}
	owner := userHeaders(f.ownerUser)
	empty := read(owner)
	require.Equal(t, http.StatusOK, empty.Code, empty.Body.String())
	require.JSONEq(t, `{"pools":[]}`, empty.Body.String())

	otherAgent, otherGrant := seedRuntimeAgent(t, f.db, f.owner)
	catalog := currentQuotaCatalog(t, f.catalog, otherGrant)
	revision := 0
	save := func() {
		t.Helper()
		config, err := json.Marshal(catalog)
		require.NoError(t, err)
		code, _, raw := f.do(http.MethodPut, base+"/runtime", fmt.Sprintf(`{"if_revision":%d,"enabled":true,"config":%s}`, revision, config), owner)
		require.Equal(t, http.StatusOK, code, raw)
		revision++
	}
	save()
	publish := func(controller string, reporter uuid.UUID, observations ...domain.RuntimeQuotaObservation) {
		t.Helper()
		// The report decoder requires absent measurements to be omitted on write.
		type reportObservation struct {
			domain.RuntimeQuotaObservation
			UsedFraction *float64   `json:"used_fraction,omitempty"`
			Remaining    *float64   `json:"remaining,omitempty"`
			ResetAt      *time.Time `json:"reset_at,omitempty"`
			ErrorKind    *string    `json:"error_kind,omitempty"`
		}
		rows := make([]reportObservation, 0, len(observations))
		for _, o := range observations {
			rows = append(rows, reportObservation{
				RuntimeQuotaObservation: o, UsedFraction: o.UsedFraction, Remaining: o.Remaining,
				ResetAt: o.ResetAt, ErrorKind: o.ErrorKind,
			})
		}
		data, err := json.Marshal(map[string]any{"schema_version": 1, "observations": rows})
		require.NoError(t, err)
		code, _, raw := f.do(http.MethodPost, base+"/runtime/controllers/"+controller+"/quota-observations", string(data), agentHeaders(reporter))
		require.Equal(t, http.StatusOK, code, raw)
	}

	fresh := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	older := fresh.Add(-time.Hour)
	quota := func(pool, window, unit, status string, observed time.Time) domain.RuntimeQuotaObservation {
		return domain.RuntimeQuotaObservation{
			Pool: pool, Provider: catalog.Pools[pool].Provider, Window: window, Unit: unit, Status: status,
			ObservedAt: observed, Source: "provider", Confidence: "high", MaxAgeSeconds: 1800,
		}
	}
	anthropic := quota("api/anthropic", "budget", "usd", "available", fresh.Add(-time.Second))
	anthropic.Remaining = new(8.183341)
	anthropicB := anthropic
	anthropicB.ObservedAt, anthropicB.Remaining = fresh, new(12.5)
	gemini := quota("api/gemini", "budget", "usd", "available", fresh)
	gemini.Remaining = new(4999.971167)

	codexA := quota("codex/owner", "7d", "percent", "available", fresh.Add(-time.Second))
	codexA.UsedFraction = new(0.25)
	codexB := quota("codex/owner", "7d", "fraction", "exhausted", fresh)
	reset := fresh.Add(7 * 24 * time.Hour)
	codexB.UsedFraction, codexB.Remaining, codexB.ResetAt = new(1.0), new(0.0), &reset
	codexZero := quota("codex/mashtalerka", "7d", "percent", "available", fresh)
	codexZero.UsedFraction = new(0.0)
	codexTie := codexZero
	codexTie.UsedFraction = new(0.5)
	// Publish through an alias; readers get the canonical pool.
	alias := codexZero
	alias.Pool = "codex/shared-alias"

	auth := quota("codex/mashtalerka", "session", "percent", "auth_error", fresh)
	auth.ErrorKind = new("unauthorized")
	network := quota("codex/owner", "primary", "percent", "network_error", older)
	network.ErrorKind = new("timeout")
	unknown := quota("codex/owner", "unknown", "percent", "unknown", fresh)
	credits5h := quota("glm/owner", "5h", "credits", "available", fresh)
	credits5h.Remaining = new(12000.0)
	creditsWeek := quota("glm/owner", "1w", "credits", "available", fresh)
	creditsWeek.Remaining = new(2290.0)

	publish("runner-a", f.reporter, anthropic, gemini, codexA, alias, auth, network, unknown, credits5h, creditsWeek)
	publish("runner-b", otherAgent, anthropicB, codexB, codexTie)
	// A later-arriving older report must leave the saved window intact.
	oldCredits := credits5h
	oldCredits.ObservedAt, oldCredits.Remaining = older, new(1.0)
	publish("runner-a", f.reporter, oldCredits)

	expect := func(headers map[string]string, apiA, apiB, codex domain.RuntimeQuotaObservation) {
		t.Helper()
		pools := []map[string]any{
			currentQuotaTestPool("api/anthropic", "anthropic-api", apiA),
			currentQuotaTestPool("api/gemini", catalog.Pools["api/gemini"].Provider, apiB),
			currentQuotaTestPool("codex/mashtalerka", "codex", codexZero, auth),
			currentQuotaTestPool("codex/owner", "codex", codex, network, unknown),
			currentQuotaTestPool("empty", "codex"),
			currentQuotaTestPool("glm/owner", "glm", creditsWeek, credits5h),
		}
		want, err := json.Marshal(map[string]any{"pools": pools})
		require.NoError(t, err)
		rec := read(headers)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.JSONEq(t, string(want), rec.Body.String())
	}
	expect(owner, anthropicB, gemini, codexB)

	admin := f.receiverUser
	members := postgres.NewWorkspaceMemberRepo(f.db)
	require.NoError(t, members.Create(ctx, &domain.WorkspaceMember{ID: uuid.New(), WorkspaceID: f.owner, UserID: admin, Role: "member"}))
	for _, headers := range []map[string]string{userHeaders(admin), agentHeaders(f.reporter)} {
		code, _, denied := f.do(http.MethodGet, analytics, "", headers)
		require.Equal(t, http.StatusForbidden, code, denied)
		rec := read(headers)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"code":403,"error_code":"forbidden","message":"quota analytics require a workspace owner or admin","capabilities":{"quota":false}}`, rec.Body.String())
		require.JSONEq(t, denied, rec.Body.String())
	}
	require.NoError(t, members.UpdateRole(ctx, f.owner, admin, "admin"))
	manager, _ := seedRuntimeAgent(t, f.db, f.owner)
	_, err := f.db.ExecContext(ctx, `UPDATE agents SET operator_user_id=$1 WHERE id=$2`, admin, manager)
	require.NoError(t, err)
	require.NoError(t, postgres.NewUserRuntimeRepo(f.db).GrantManager(ctx, postgres.UserRuntimeActor{UserID: admin}, manager))
	for _, headers := range []map[string]string{userHeaders(admin), agentHeaders(manager)} {
		code, _, body := f.do(http.MethodGet, analytics, "", headers)
		require.Equal(t, http.StatusOK, code, body)
		expect(headers, anthropicB, gemini, codexB)
	}

	// Rows from the previous pool scope and provider remain stored.
	delete(catalog.Profiles, "api/anthropic-b")
	p := catalog.Pools["api/gemini"]
	p.Provider = "new-api"
	catalog.Pools["api/gemini"] = p
	a := catalog.Accounts["api/gemini"]
	a.Provider = p.Provider
	catalog.Accounts["api/gemini"] = a
	save()
	expect(owner, anthropic, domain.RuntimeQuotaObservation{}, codexB)
	newGemini := gemini
	newGemini.Provider, newGemini.ObservedAt = p.Provider, fresh.Add(time.Second)
	publish("runner-a", f.reporter, newGemini)
	expect(owner, anthropic, newGemini, codexB)

	controller := catalog.Controllers["runner-b"]
	controller.Enabled = false
	catalog.Controllers["runner-b"] = controller
	save()
	expect(owner, anthropic, newGemini, codexA)
	controller.Enabled = true
	catalog.Controllers["runner-b"] = controller
	save()
	expect(owner, anthropic, newGemini, codexB)

	grants := postgres.NewAgentWorkspaceGrantRepo(f.db)
	require.NoError(t, grants.Reactivate(ctx, otherGrant, "member", "rot-"+otherGrant.String()[:8], "rotated-test-hash", nil))
	expect(owner, anthropic, newGemini, codexA)
	publish("runner-b", otherAgent, codexB)
	expect(owner, anthropic, newGemini, codexB)
	revoked, err := grants.Revoke(ctx, otherGrant, f.owner)
	require.NoError(t, err)
	require.True(t, revoked)
	expect(owner, anthropic, newGemini, codexA)
}

func currentQuotaCatalog(t *testing.T, data json.RawMessage, otherGrant uuid.UUID) *domain.RuntimeCatalog {
	t.Helper()
	base, err := domain.ParseRuntimeCatalog(data)
	require.NoError(t, err)
	other := base.Controllers["runner-a"]
	other.ReporterGrantID = otherGrant
	base.Controllers["runner-b"] = other
	profile := base.Profiles["preferred"]
	base.Pools = map[string]domain.RuntimePool{}
	base.Accounts = map[string]domain.RuntimeAccount{}
	base.Profiles = map[string]domain.RuntimeProfile{}
	base.Bindings = map[string]domain.RuntimeBinding{}
	for pool, provider := range map[string]string{
		"api/anthropic": "anthropic-api", "api/gemini": "gemini-api",
		"codex/mashtalerka": "codex", "codex/owner": "codex", "empty": "codex", "glm/owner": "glm",
	} {
		p := domain.RuntimePool{Provider: provider, ResourceRef: pool, Aliases: []string{}, MaxConcurrency: 1}
		if pool == "codex/mashtalerka" {
			p.Aliases = []string{"codex/shared-alias"}
		}
		base.Pools[pool] = p
		if pool == "empty" {
			continue
		}
		ref, mode := pool, "subscription"
		switch pool {
		case "api/anthropic", "api/gemini":
			mode = "api"
		case "codex/mashtalerka":
			ref = p.Aliases[0]
		}
		base.Accounts[pool] = domain.RuntimeAccount{
			Provider: provider, CredentialRef: "cred:test",
			QuotaPoolsByMode: map[string][]string{mode: {ref}},
		}
		profile.AccountRef, profile.ExecutionMode, profile.ControllerRef = pool, mode, "runner-a"
		base.Profiles[pool+"-a"] = profile
		if pool == "api/anthropic" || provider == "codex" {
			profile.ControllerRef = "runner-b"
			base.Profiles[pool+"-b"] = profile
		}
	}
	shared := base.Profiles["codex/mashtalerka-a"]
	shared.Model = "model-b"
	base.Profiles["codex/mashtalerka-alt"] = shared
	return base
}

func currentQuotaTestPool(pool, provider string, observations ...domain.RuntimeQuotaObservation) map[string]any {
	windows := make([]map[string]any, 0, len(observations))
	for _, o := range observations {
		if o.Window == "" {
			continue
		}
		windows = append(windows, map[string]any{
			"window": o.Window, "unit": o.Unit, "used_fraction": o.UsedFraction, "remaining": o.Remaining,
			"status": o.Status, "observed_at": o.ObservedAt, "reset_at": o.ResetAt,
			"stale": o.Window == "primary", "error_kind": o.ErrorKind,
		})
	}
	return map[string]any{"pool": pool, "provider": provider, "windows": windows}
}
