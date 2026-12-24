package handler

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/catalog"
	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
)

const (
	adoptionPath  = "/api/v1/extensions/agent-runner/adopt"
	adoptionFrom  = "0.2.199"
	adoptionTo    = "0.2.202"
	adoptionFloor = "every enabled Runner controller"
)

func runnerAdoptionDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("set DATABASE_URL to run the adoption test on PostgreSQL")
	}
	root := extAuthorizeDB(t)
	// The Agent Runner has a fixed ID and its floor spans the instance.
	// Use a private schema so concurrent DB packages cannot change either.
	schema := "adoption_" + uuid.New().String()[:8]
	_, err := root.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := root.Exec("DROP SCHEMA " + schema + " CASCADE")
		require.NoError(t, dropErr)
	})
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		dbURL, parseErr := url.Parse(dsn)
		require.NoError(t, parseErr)
		params := dbURL.Query()
		params.Set("search_path", schema)
		dbURL.RawQuery = params.Encode()
		dsn = dbURL.String()
	} else {
		dsn += " search_path=" + schema
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	for _, ddl := range []string{
		`CREATE TABLE installed_extensions (LIKE public.installed_extensions INCLUDING ALL)`,
		`CREATE TABLE runtime_controller_reports (LIKE public.runtime_controller_reports INCLUDING ALL)`,
		`CREATE TABLE runtime_catalog_revisions (LIKE public.runtime_catalog_revisions INCLUDING ALL)`,
		`CREATE TABLE instance_extension_journal (LIKE public.instance_extension_journal INCLUDING ALL)`,
		`CREATE TABLE integration_configs (LIKE public.integration_configs INCLUDING ALL)`,
		`CREATE TABLE workspaces (LIKE public.workspaces INCLUDING ALL)`,
		`CREATE TABLE agents (LIKE public.agents INCLUDING ALL)`,
		`CREATE TABLE agent_workspace_grants (LIKE public.agent_workspace_grants INCLUDING ALL)`,
	} {
		_, err := db.Exec(ddl)
		require.NoError(t, err)
	}
	return db
}

func adoptionRelease(t *testing.T, version, commitChar, caps string) (release catalog.Release, manifestJSON, archive []byte) {
	t.Helper()
	var manifest map[string]any
	require.NoError(t, json.Unmarshal([]byte(repoManifest(t, version)), &manifest))
	manifest["id"] = domain.RunnerExtensionID
	manifest["capabilities"] = json.RawMessage(caps)
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	tw := tar.NewWriter(z)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "mesh-extension.json", Size: int64(len(raw)), Mode: 0o644}))
	_, err = tw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, z.Close())
	sum := sha256.Sum256(buf.Bytes())
	digest := hex.EncodeToString(sum[:])
	return catalog.Release{
		Version: version, MeshAPI: ">=1 <3", CommitSHA: strings.Repeat(commitChar, 40),
		ArtifactSHA256: &digest, Capabilities: json.RawMessage(caps),
	}, raw, buf.Bytes()
}

type adoptionAdmin uuid.UUID

func (a adoptionAdmin) IsInstanceAdmin(_ context.Context, user uuid.UUID) (bool, error) {
	return uuid.UUID(a) == user, nil
}

type adoptionArtifactPause struct {
	ready, resume chan struct{}
}

func TestRunnerAdoptionDB(t *testing.T) {
	ctx := context.Background()
	db := runnerAdoptionDB(t)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		require.NoError(t, err)
	}
	id := domain.RunnerExtensionID
	old, oldManifest, _ := adoptionRelease(t, adoptionFrom, "a", `{"api":["tasks:read"]}`)
	next, nextManifest, artifact := adoptionRelease(t, adoptionTo, "b", `{"api":["tasks:read","tasks:write"]}`)
	entry := catalog.Entry{ID: id, Name: "Runner", Runtime: "external", Trust: "verified", Latest: next, Releases: []catalog.Release{old, next}}
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	var corruptArtifact, changedReceipt atomic.Bool
	var pause atomic.Pointer[adoptionArtifactPause]
	const sparkCatalog = "/api/v1/mesh-extensions/catalog.json"
	const artifactPath = "/api/v1/mesh-extensions/agent-runner/releases/" + adoptionTo + "/artifact"
	spark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case sparkCatalog:
			selected := entry
			doc := catalog.Catalog{Schema: 1, GeneratedAt: "2026-12-10T00:00:00Z"}
			q := r.URL.Query()
			if q.Get("scope") == catalog.ScopeScoped {
				if q.Get("version") == old.Version {
					selected.Latest = old
				}
				if changedReceipt.Load() {
					selected.Latest.ArtifactSHA256 = old.ArtifactSHA256
				}
				selected.Releases = []catalog.Release{selected.Latest}
				doc.Selection = &catalog.Selection{Scope: catalog.ScopeScoped, Slug: id, Version: selected.Latest.Version}
			}
			doc.Extensions = []catalog.Entry{selected}
			raw, marshalErr := json.Marshal(doc)
			if marshalErr != nil {
				http.Error(w, marshalErr.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set(catalog.SignatureHeader, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)))
			_, _ = w.Write(raw)
		case artifactPath:
			if p := pause.Swap(nil); p != nil {
				close(p.ready)
				<-p.resume
			}
			if corruptArtifact.Load() {
				_, _ = w.Write([]byte("different artifact"))
				return
			}
			_, _ = w.Write(artifact)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(spark.Close)
	client := catalog.NewClient(func() string { return spark.URL }, func() string { return base64.StdEncoding.EncodeToString(pub) })
	require.NoError(t, client.Refresh(ctx, extensions.ExtensionsAPIVersion))

	store := postgres.NewInstalledExtensionRepo(db)
	policy := postgres.NewInstanceExtensionPolicyRepo(db)
	var changes atomic.Int32
	installer := &catalog.Installer{
		Catalog: client, Store: store, Journal: policy, SparkURL: func() string { return spark.URL },
		RunnerVersions: store, OnChange: func(context.Context) { changes.Add(1) },
	}
	previous := &domain.InstalledExtension{ExtensionID: id, Version: "0.2.198", CommitSHA: strings.Repeat("c", 40), Manifest: oldManifest, TrustLevel: "verified"}
	require.NoError(t, store.InsertCatalog(ctx, previous))
	require.NoError(t, store.UpdateCatalog(ctx, &domain.InstalledExtension{
		ExtensionID: id, Version: old.Version, CommitSHA: old.CommitSHA, ArtifactSHA256: *old.ArtifactSHA256,
		Manifest: oldManifest, TrustLevel: "verified",
	}, domain.CatalogUpdateGuard{FromVersion: previous.Version, FromCommitSHA: previous.CommitSHA}))

	actor, integration, workspace, reporter, grant := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	const grantHash = "adoption-fixture-hash"
	fingerprint := sha256.Sum256([]byte(grantHash))
	exec(`INSERT INTO workspaces (id,name,slug,owner_id) VALUES ($1,'Adoption test','adoption-test',$2)`, workspace, actor)
	exec(`INSERT INTO agents (id,workspace_id,name,slug,api_key_prefix,api_key_hash)
		VALUES ($1,$2,'Adoption reporter','adoption-reporter','adoption',$3)`, reporter, workspace, grantHash)
	exec(`INSERT INTO agent_workspace_grants (id,agent_id,workspace_id,api_key_prefix,api_key_hash)
		VALUES ($1,$2,$3,'adoption',$4)`, grant, reporter, workspace, grantHash)
	exec(`INSERT INTO integration_configs (id,workspace_id,provider,is_active) VALUES ($1,$2,'runner',true)`, integration, workspace)
	digest := strings.Repeat("d", 64)
	controllerCatalog, err := json.Marshal(domain.RuntimeCatalog{Controllers: map[string]domain.RuntimeController{
		"one": {Enabled: true, ReporterGrantID: grant, HeartbeatMaxAgeSeconds: 60},
		"two": {Enabled: true, ReporterGrantID: grant, HeartbeatMaxAgeSeconds: 120},
		"off": {Enabled: false},
	}})
	require.NoError(t, err)
	exec(`INSERT INTO runtime_catalog_revisions (integration_id,revision,digest,config,enabled,created_by)
		VALUES ($1,21,$2,$3,true,$4)`, integration, digest, controllerCatalog, actor)
	report := func(ref, version string) {
		t.Helper()
		exec(`INSERT INTO runtime_controller_reports (integration_id,controller_ref,reporter_grant_id,grant_fingerprint,report)
			VALUES ($1,$2,$3,$4,jsonb_build_object('version',$5::text,'revision',21,'digest',$6::text,'status','applied'))
			ON CONFLICT (integration_id,controller_ref) DO UPDATE SET report=EXCLUDED.report,received_at=now()`,
			integration, ref, grant, hex.EncodeToString(fingerprint[:]), version, digest)
	}
	report("one", next.Version)
	report("two", next.Version)

	h := NewExtensionRepoInstallHandler(&repoinstall.Service{Installed: store, Repo: postgres.NewRepoExtensionRepo(db)}, adoptionAdmin(actor)).WithCatalogInstall(installer)
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			user := actor
			if c.Request().Header.Get("X-Test-Non-Admin") == "true" {
				user = uuid.New()
			}
			c.Set(middleware.ContextKeyUserID, user)
			return next(c)
		}
	})
	e.GET("/api/v1/extensions/updates", h.Updates)
	e.POST(adoptionPath, h.AdoptRunner)
	const rollbackPath = "/api/v1/extensions/:ext_id/rollback"
	e.POST(rollbackPath, h.Rollback)
	request := func(method, path string, body []byte, nonAdmin bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		if nonAdmin {
			req.Header.Set("X-Test-Non-Admin", "true")
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	state := func() string {
		t.Helper()
		var row string
		require.NoError(t, db.Get(&row, `SELECT xmin::text || ':' || to_jsonb(e)::text FROM installed_extensions e WHERE extension_id=$1`, id))
		return row
	}
	journalCount := func(want int) {
		t.Helper()
		var count int
		require.NoError(t, db.Get(&count, `SELECT count(*) FROM instance_extension_journal WHERE extension_id=$1`, id))
		require.Equal(t, want, count)
	}
	initial := state()
	q := url.Values{"extension": {id}, "target_version": {next.Version}, "expected_target_commit_sha": {next.CommitSHA}}
	preview := request(http.MethodGet, "/api/v1/extensions/updates?"+q.Encode(), nil, false)
	require.Equal(t, http.StatusOK, preview.Code, preview.Body.String())
	var selection struct {
		Target catalog.SelectedTarget `json:"selected_target"`
	}
	require.NoError(t, json.Unmarshal(preview.Body.Bytes(), &selection))
	target := selection.Target
	require.Equal(t, old.Version, target.CurrentVersion)
	require.Equal(t, old.CommitSHA, target.CurrentCommit)
	require.Equal(t, *next.ArtifactSHA256, target.ArtifactSHA256)
	require.True(t, target.NeedsConsent)
	require.Equal(t, initial, state())

	base := catalog.RunnerAdoption{
		ExpectedCurrentVersion: target.CurrentVersion, ExpectedCurrentCommitSHA: target.CurrentCommit,
		TargetVersion: target.Version, ExpectedTargetCommitSHA: target.CommitSHA,
		ExpectedTargetArtifactSHA256: target.ArtifactSHA256, ConsentCommitSHA: target.CommitSHA,
	}
	post := func(body catalog.RunnerAdoption, nonAdmin bool) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		return request(http.MethodPost, adoptionPath, raw, nonAdmin)
	}
	rejected := func(rec *httptest.ResponseRecorder, status int, reason, before string) {
		t.Helper()
		require.Equal(t, status, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), reason)
		require.Equal(t, before, state(), "the full metadata row, revision and previous snapshot")
		journalCount(0)
		require.Zero(t, changes.Load(), "no installed-state callback")
	}
	reject := func(body catalog.RunnerAdoption, status int, reason string) {
		t.Helper()
		before := state()
		rejected(post(body, false), status, reason, before)
	}

	rejected(post(base, true), http.StatusForbidden, "administrator", initial)
	rejected(request(http.MethodPost, adoptionPath, []byte(`{"target_version":"0.2.202","target_version":"0.2.203"}`), false),
		http.StatusBadRequest, "invalid adoption request", initial)
	bad := base
	bad.ExpectedCurrentCommitSHA = ""
	reject(bad, http.StatusBadRequest, "expected_current_commit_sha")
	bad = base
	bad.ExpectedTargetCommitSHA = old.CommitSHA
	reject(bad, http.StatusConflict, "expected_target_commit_sha")
	bad = base
	bad.TargetVersion = "0.2.203"
	reject(bad, http.StatusConflict, catalog.CodeReleaseRevoked)
	bad = base
	bad.ExpectedTargetArtifactSHA256 = *old.ArtifactSHA256
	reject(bad, http.StatusConflict, "expected_target_artifact_sha256")

	exec(`UPDATE installed_extensions SET commit_sha=$1 WHERE extension_id=$2`, next.CommitSHA, id)
	reject(base, http.StatusConflict, "expected predecessor")
	exec(`UPDATE installed_extensions SET commit_sha=$1 WHERE extension_id=$2`, old.CommitSHA, id)
	exec(`UPDATE installed_extensions SET version='0.2.200' WHERE extension_id=$1`, id)
	reject(base, http.StatusConflict, "expected predecessor")
	exec(`UPDATE installed_extensions SET version=$1 WHERE extension_id=$2`, old.Version, id)

	exec(`UPDATE installed_extensions SET catalog_scope='scoped' WHERE extension_id=$1`, id)
	reject(base, http.StatusConflict, "default-catalog install")
	exec(`UPDATE installed_extensions SET catalog_scope='default', private_pending=true WHERE extension_id=$1`, id)
	reject(base, http.StatusConflict, catalog.CodePrivateAdmissionPinned)
	exec(`UPDATE installed_extensions SET private_pending=false WHERE extension_id=$1`, id)

	exec(`DELETE FROM runtime_controller_reports WHERE controller_ref='two'`)
	reject(base, http.StatusConflict, adoptionFloor)
	report("two", "")
	reject(base, http.StatusConflict, adoptionFloor)
	report("two", old.Version)
	reject(base, http.StatusConflict, adoptionFloor)
	report("two", next.Version)
	exec(`UPDATE runtime_controller_reports SET received_at=now() - interval '90 seconds' WHERE controller_ref='one'`)
	reject(base, http.StatusConflict, adoptionFloor)
	report("one", next.Version)
	exec(`UPDATE runtime_controller_reports SET report=jsonb_set(report,'{revision}','20') WHERE controller_ref='two'`)
	reject(base, http.StatusConflict, adoptionFloor)
	report("two", next.Version)
	exec(`UPDATE runtime_controller_reports SET report=jsonb_set(report,'{status}','"rejected"') WHERE controller_ref='two'`)
	reject(base, http.StatusConflict, adoptionFloor)
	report("two", next.Version)
	exec(`UPDATE runtime_controller_reports SET report=jsonb_set(report,'{emergency_paused}','true') WHERE controller_ref='two'`)
	reject(base, http.StatusConflict, adoptionFloor)
	report("two", next.Version)
	exec(`UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, grant)
	reject(base, http.StatusConflict, adoptionFloor)
	exec(`UPDATE agent_workspace_grants SET revoked_at=NULL WHERE id=$1`, grant)
	exec(`UPDATE agent_workspace_grants SET api_key_hash='rotated-fixture-hash' WHERE id=$1`, grant)
	reject(base, http.StatusConflict, adoptionFloor)
	exec(`UPDATE agent_workspace_grants SET api_key_hash=$1 WHERE id=$2`, grantHash, grant)

	changedReceipt.Store(true)
	reject(base, http.StatusUnprocessableEntity, repoinstall.CodeManifestInvalid)
	changedReceipt.Store(false)
	corruptArtifact.Store(true)
	reject(base, http.StatusUnprocessableEntity, catalog.CodeDigest)
	corruptArtifact.Store(false)
	bad = base
	bad.ConsentCommitSHA = ""
	reject(bad, http.StatusConflict, repoinstall.CodeConsentRequired)
	bad.ConsentCommitSHA = old.CommitSHA
	reject(bad, http.StatusConflict, repoinstall.CodeConsentRequired)

	driftDuringDownload := func(mutate func(), reason string) {
		t.Helper()
		p := &adoptionArtifactPause{ready: make(chan struct{}), resume: make(chan struct{})}
		pause.Store(p)
		resumed := false
		defer func() {
			if !resumed {
				close(p.resume)
			}
		}()
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() { result <- post(base, false) }()
		select {
		case <-p.ready:
		case <-time.After(5 * time.Second):
			t.Fatal("adoption did not reach artifact download")
		}
		mutate()
		before := state()
		close(p.resume)
		resumed = true
		rejected(<-result, http.StatusConflict, reason, before)
	}
	driftDuringDownload(func() {
		exec(`UPDATE installed_extensions SET commit_sha=$1 WHERE extension_id=$2`, next.CommitSHA, id)
	}, "changed while the update was prepared")
	exec(`UPDATE installed_extensions SET commit_sha=$1 WHERE extension_id=$2`, old.CommitSHA, id)
	driftDuringDownload(func() { report("two", old.Version) }, adoptionFloor)
	report("two", next.Version)
	driftDuringDownload(func() {
		exec(`UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, grant)
	}, adoptionFloor)
	exec(`UPDATE agent_workspace_grants SET revoked_at=NULL WHERE id=$1`, grant)

	rejectConcurrentWrite := func(query string, args ...any) {
		t.Helper()
		writer, writerErr := db.Beginx()
		require.NoError(t, writerErr)
		defer func() { _ = writer.Rollback() }()
		_, writerErr = writer.Exec(query, args...)
		require.NoError(t, writerErr)
		reject(base, http.StatusConflict, "are changing; verify the live floor again")
		require.NoError(t, writer.Rollback())
	}
	rejectConcurrentWrite(`UPDATE runtime_controller_reports SET received_at=now() WHERE controller_ref='two'`)
	rejectConcurrentWrite(`UPDATE agent_workspace_grants SET revoked_at=now() WHERE id=$1`, grant)

	exec(`ALTER TABLE instance_extension_journal ADD CONSTRAINT refuse_adoption_journal CHECK (action <> 'updated')`)
	reject(base, http.StatusBadRequest, "value violates constraint")
	exec(`ALTER TABLE instance_extension_journal DROP CONSTRAINT refuse_adoption_journal`)

	before, err := store.Get(ctx, id)
	require.NoError(t, err)
	rec := post(base, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var result catalog.RunnerAdoptionResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Equal(t, repoinstall.OutcomeAdopted, result.Outcome)
	require.Equal(t, id, result.ExtensionID)
	require.Equal(t, next.Version, result.Version)
	require.Equal(t, next.CommitSHA, result.CommitSHA)
	require.Equal(t, *next.ArtifactSHA256, result.ArtifactSHA256)
	require.Equal(t, []string{"api:tasks:write"}, result.NewCapabilities)
	row, err := store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, next.Version, row.Version)
	require.Equal(t, next.CommitSHA, row.CommitSHA)
	require.Equal(t, *next.ArtifactSHA256, row.ArtifactSHA256)
	require.JSONEq(t, string(nextManifest), string(row.Manifest))
	require.Equal(t, before.MetadataRevision+1, row.MetadataRevision)
	snap, err := store.GetCatalogSnapshot(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, snap)
	require.True(t, snap.Intact())
	require.Equal(t, before.Version, snap.Version)
	require.Equal(t, before.CommitSHA, snap.CommitSHA)
	require.Equal(t, before.ArtifactSHA256, snap.ArtifactSHA256)
	require.JSONEq(t, string(before.Manifest), string(snap.Manifest))
	require.Equal(t, next.Version, snap.SupersededVersion)
	require.Equal(t, next.CommitSHA, snap.SupersededCommit)
	require.Equal(t, catalog.AdoptionSnapshotIdentity{
		Version: snap.Version, CommitSHA: snap.CommitSHA, ArtifactSHA256: snap.ArtifactSHA256, Digest: snap.Digest,
	}, result.PreviousSnapshot)
	journalCount(1)
	var outcome string
	require.NoError(t, db.Get(&outcome, `SELECT details->>'outcome' FROM instance_extension_journal WHERE extension_id=$1 AND action='updated'`, id))
	require.Equal(t, "adopted", outcome)
	require.EqualValues(t, 1, changes.Load())

	adoptedState := state()
	rec = post(base, false)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	rec = request(http.MethodPost, "/api/v1/extensions/"+id+"/rollback", nil, false)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), catalog.CodeRunnerAhead)
	require.Equal(t, adoptedState, state())
	journalCount(1)

	report("one", old.Version)
	report("two", old.Version)
	rec = request(http.MethodPost, "/api/v1/extensions/"+id+"/rollback", nil, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	row, err = store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, before.Version, row.Version)
	require.Equal(t, before.CommitSHA, row.CommitSHA)
	require.Equal(t, before.ArtifactSHA256, row.ArtifactSHA256)
	require.JSONEq(t, string(before.Manifest), string(row.Manifest))
	snap, err = store.GetCatalogSnapshot(ctx, id)
	require.NoError(t, err)
	require.Nil(t, snap)
	skipped, err := store.SkippedCommit(ctx, id)
	require.NoError(t, err)
	require.Equal(t, next.CommitSHA, skipped)
	journalCount(2)
	require.EqualValues(t, 2, changes.Load())
}
