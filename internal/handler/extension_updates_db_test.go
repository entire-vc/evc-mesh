package handler

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/catalog"
	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

func TestExtensionUpdatesSelectedTargetDB(t *testing.T) {
	ctx := context.Background()
	db := extAuthorizeDB(t)
	id := "updates-" + uuid.New().String()[:8]
	release := func(version, hex string, caps json.RawMessage) catalog.Release {
		digest := strings.Repeat(hex, 64)
		return catalog.Release{
			Version: version, MeshAPI: ">=1 <3", CommitSHA: strings.Repeat(hex, 40),
			ArtifactSHA256: &digest, Capabilities: caps,
		}
	}
	a := release("1.0.0", "a", json.RawMessage(`{"api":["tasks:read"]}`))
	b := release("1.1.0", "b", json.RawMessage(`{"api":["tasks:read","tasks:write"]}`))
	c := release("1.2.0", "c", json.RawMessage(`{"api":["tasks:read"],"events":["task.created"]}`))
	entry := catalog.Entry{ID: id, Name: "Updates", Runtime: "external", Trust: "verified", Latest: c, Releases: []catalog.Release{a, b, c}}
	doc := catalog.Catalog{Schema: 1, GeneratedAt: "2026-12-08T00:00:00Z", Extensions: []catalog.Entry{entry}}
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	var defaultReads, exactReads, unexpectedCalls atomic.Int32
	var revoked, badSignature, differentDigest atomic.Bool
	spark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/mesh-extensions/catalog.json" {
			unexpectedCalls.Add(1)
			http.NotFound(w, r)
			return
		}
		body := doc
		exact := r.URL.Query().Get("scope") == catalog.ScopeScoped
		if exact {
			exactReads.Add(1)
			q := r.URL.Query()
			if q.Get("slug") != id || (q.Get("version") != b.Version && q.Get("version") != c.Version) {
				unexpectedCalls.Add(1)
				http.NotFound(w, r)
				return
			}
			target := c
			if q.Get("version") == b.Version {
				if revoked.Load() {
					http.NotFound(w, r)
					return
				}
				target = b
			}
			if differentDigest.Load() {
				target.ArtifactSHA256 = c.ArtifactSHA256
			}
			selected := entry
			selected.Latest, selected.Releases = target, []catalog.Release{target}
			body.Extensions = []catalog.Entry{selected}
			body.Selection = &catalog.Selection{Scope: catalog.ScopeScoped, Slug: id, Version: target.Version}
		} else {
			defaultReads.Add(1)
		}
		raw, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			http.Error(w, marshalErr.Error(), http.StatusInternalServerError)
			return
		}
		signature := ed25519.Sign(privateKey, raw)
		if exact && badSignature.Load() {
			signature[0] ^= 1
		}
		w.Header().Set(catalog.SignatureHeader, base64.StdEncoding.EncodeToString(signature))
		_, _ = w.Write(raw)
	}))
	t.Cleanup(spark.Close)
	client := catalog.NewClient(func() string { return spark.URL }, func() string {
		return base64.StdEncoding.EncodeToString(publicKey)
	})
	require.NoError(t, client.Refresh(ctx, extensions.ExtensionsAPIVersion))

	var manifest map[string]any
	require.NoError(t, json.Unmarshal([]byte(repoManifest(t, a.Version)), &manifest))
	manifest["id"], manifest["capabilities"] = id, a.Capabilities
	savedManifest, err := json.Marshal(manifest)
	require.NoError(t, err)
	installed := postgres.NewInstalledExtensionRepo(db)
	require.NoError(t, installed.InsertCatalog(ctx, &domain.InstalledExtension{
		ExtensionID: id, Version: a.Version, CommitSHA: a.CommitSHA,
		ArtifactSHA256: *a.ArtifactSHA256, Manifest: savedManifest, TrustLevel: "verified",
	}))
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM instance_extension_journal WHERE extension_id=$1`, id)
		_, _ = db.Exec(`DELETE FROM installed_extensions WHERE extension_id=$1`, id)
	})
	admins := postgres.NewInstanceExtensionSettingRepo(db)
	_, adminIDs, err := admins.InstanceAdminTargets(ctx)
	require.NoError(t, err)
	if len(adminIDs) == 0 {
		env := &extAuthzEnv{db: db}
		user := env.user(t)
		workspace := env.workspace(t, user)
		t.Cleanup(func() {
			_, _ = db.Exec(`DELETE FROM workspaces WHERE id=$1`, workspace)
			_, _ = db.Exec(`DELETE FROM users WHERE id=$1`, user)
		})
		adminIDs = []uuid.UUID{user}
	}
	changes := 0
	policy := postgres.NewInstanceExtensionPolicyRepo(db)
	installer := &catalog.Installer{
		Catalog: client, Store: installed, SparkURL: func() string { return spark.URL },
		Journal: policy, OnChange: func(context.Context) { changes++ }, RunnerVersions: installed,
	}
	repoService := &repoinstall.Service{Installed: installed, Repo: postgres.NewRepoExtensionRepo(db), Policy: policy}
	handler := NewExtensionRepoInstallHandler(repoService, admins).WithCatalogInstall(installer)
	e := echo.New()
	const path = "/api/v1/extensions/updates"
	e.GET(path, handler.Updates, func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			user := adminIDs[0]
			if c.Request().Header.Get("X-Test-Non-Admin") == "true" {
				user = uuid.Nil
			}
			c.Set(middleware.ContextKeyUserID, user)
			return next(c)
		}
	})
	get := func(query string, status int, nonAdmin bool) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path+query, http.NoBody)
		if nonAdmin {
			req.Header.Set("X-Test-Non-Admin", "true")
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	query := func(target catalog.Release) string {
		return "?" + url.Values{
			"extension": {id}, "target_version": {target.Version}, "expected_target_commit_sha": {target.CommitSHA},
		}.Encode()
	}
	snapshot := func() string {
		t.Helper()
		var row string
		require.NoError(t, db.Get(&row, `SELECT xmin::text || ':' || to_jsonb(e)::text FROM installed_extensions e WHERE extension_id=$1`, id))
		return row
	}
	before := snapshot()
	legacy := get("", http.StatusOK, false)
	var listing map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(legacy), &listing))
	require.Contains(t, listing, "updates")
	require.Len(t, listing, 1)
	var updates []repoinstall.UpdateInfo
	require.NoError(t, json.Unmarshal(listing["updates"], &updates))
	var latest *repoinstall.UpdateInfo
	for i := range updates {
		if updates[i].ExtensionID == id {
			latest = &updates[i]
		}
	}
	require.NotNil(t, latest)
	require.True(t, latest.UpdateAvailable)
	require.Equal(t, c.Version, latest.LatestVersion)
	require.Equal(t, c.CommitSHA, latest.LatestCommit)
	require.True(t, latest.NeedsConsent)
	require.Equal(t, []string{"events:task.created"}, latest.NewCapabilities)

	require.JSONEq(t, `{"selected_target":{"extension_id":"`+id+`","current_version":"`+a.Version+`","current_commit":"`+a.CommitSHA+
		`","pending":false,"version":"`+b.Version+`","commit_sha":"`+b.CommitSHA+`","artifact_sha256":"`+*b.ArtifactSHA256+
		`","metadata_step":"post","needs_consent":true,"new_capabilities":["api:tasks:write"]}}`, get(query(b), http.StatusOK, false))
	require.EqualValues(t, 1, exactReads.Load())
	get(query(b), http.StatusForbidden, true)
	for _, invalid := range []string{
		"?extension=" + id, "?extension=%XX", query(b) + "&extension=" + id, query(b) + "&target_version=" + b.Version,
		query(b) + "&expected_target_commit_sha=" + b.CommitSHA,
		strings.Replace(query(b), b.Version, "v"+b.Version, 1),
		strings.Replace(query(b), b.CommitSHA, strings.ToUpper(b.CommitSHA), 1),
	} {
		get(invalid, http.StatusBadRequest, false)
	}
	require.Contains(t, get(query(catalog.Release{Version: b.Version, CommitSHA: c.CommitSHA}), http.StatusConflict, false),
		"expected_target_commit_sha does not match the verified release")
	require.EqualValues(t, 1, exactReads.Load(), "authorization and local validation precede the Spark request")
	revoked.Store(true)
	require.Contains(t, get(query(b), http.StatusUnprocessableEntity, false), repoinstall.CodeManifestInvalid)
	get(query(c), http.StatusOK, false)
	revoked.Store(false)
	badSignature.Store(true)
	require.Contains(t, get(query(b), http.StatusBadGateway, false), catalog.CodeReceiptInvalid)
	badSignature.Store(false)
	differentDigest.Store(true)
	require.Contains(t, get(query(b), http.StatusUnprocessableEntity, false), repoinstall.CodeManifestInvalid)
	differentDigest.Store(false)
	require.JSONEq(t, legacy, get("", http.StatusOK, false))
	require.JSONEq(t, legacy, get("?other=%XX", http.StatusOK, false))
	require.Equal(t, before, snapshot(), "the legacy and exact GETs leave the installed tuple and snapshot untouched")

	_, err = db.Exec(`UPDATE installed_extensions SET version=$2, commit_sha=$3, artifact_sha256=$4 WHERE extension_id=$1`,
		id, b.Version, b.CommitSHA, *b.ArtifactSHA256)
	require.NoError(t, err)
	before = snapshot()
	require.JSONEq(t, `{"selected_target":{"extension_id":"`+id+`","current_version":"`+b.Version+`","current_commit":"`+b.CommitSHA+
		`","pending":false,"version":"`+b.Version+`","commit_sha":"`+b.CommitSHA+`","artifact_sha256":"`+*b.ArtifactSHA256+
		`","metadata_step":"already","needs_consent":false,"new_capabilities":[]}}`, get(query(b), http.StatusOK, false))
	revoked.Store(true)
	get(query(b), http.StatusUnprocessableEntity, false)
	revoked.Store(false)
	require.Equal(t, before, snapshot())
	_, err = db.Exec(`UPDATE installed_extensions SET artifact_sha256=$2 WHERE extension_id=$1`, id, *a.ArtifactSHA256)
	require.NoError(t, err)
	before = snapshot()
	require.Contains(t, get(query(b), http.StatusConflict, false), "the installed release does not match")
	require.Equal(t, before, snapshot())
	_, err = db.Exec(`UPDATE installed_extensions SET private_pending=true WHERE extension_id=$1`, id)
	require.NoError(t, err)
	before = snapshot()
	require.Contains(t, get(query(c), http.StatusConflict, false), catalog.CodePrivateAdmissionPinned)
	require.Equal(t, before, snapshot())
	var journalRows int
	require.NoError(t, db.Get(&journalRows, `SELECT count(*) FROM instance_extension_journal WHERE extension_id=$1`, id))
	require.Zero(t, journalRows)
	require.Zero(t, changes, "GET must not trigger the installed-state callback")
	require.EqualValues(t, 1, defaultReads.Load(), "the only default catalog read was the fixture's initial refresh")
	require.Zero(t, unexpectedCalls.Load(), "the exact GET only reads Spark's signed receipt")
}
