package handler

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	mw "github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/internal/privateadmission"
	"github.com/entire-vc/evc-mesh/internal/repository/postgres"
	"github.com/entire-vc/evc-mesh/internal/service"
)

type memArtifactStore struct {
	mu          sync.RWMutex
	objects     map[string][]byte
	unavailable bool
	deletedKeys []string
	onRead      func(key string)
	onDelete    func(key string)
}

func newMemArtifactStore() *memArtifactStore {
	return &memArtifactStore{objects: map[string][]byte{}}
}

func (m *memArtifactStore) put(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	m.objects[key] = cp
}

func (m *memArtifactStore) setUnavailable(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unavailable = v
}

func (m *memArtifactStore) ReadArtifactBytes(_ context.Context, storageKey string, maxBytes int64) ([]byte, error) {
	m.mu.RLock()
	hook := m.onRead
	m.mu.RUnlock()
	if hook != nil {
		hook(storageKey)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.unavailable {
		return nil, errors.New("object storage down")
	}
	b, ok := m.objects[storageKey]
	if !ok {
		return nil, errors.New("object not found")
	}
	if int64(len(b)) > maxBytes {
		return nil, errors.New("object too large")
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp, nil
}

// Implement service.ArtifactStorage so we can exercise real service.NewArtifactService.Delete.
func (m *memArtifactStore) Upload(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.put(key, b)
	return nil
}

func (m *memArtifactStore) GetPresignedURL(_ context.Context, key string, _ time.Duration, _, _ string) (string, error) {
	return "https://s3.local/" + key, nil
}

func (m *memArtifactStore) Delete(_ context.Context, key string) error {
	m.mu.RLock()
	hook := m.onDelete
	m.mu.RUnlock()
	if hook != nil {
		hook(key)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedKeys = append(m.deletedKeys, key)
	delete(m.objects, key)
	return nil
}

func (m *memArtifactStore) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	b, err := m.ReadArtifactBytes(ctx, key, privateadmission.MaxArchiveBytes)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

type paFixture struct {
	t         *testing.T
	db        *sqlx.DB
	store     *memArtifactStore
	policy    *privateadmission.Policy
	wsID      uuid.UUID
	projID    uuid.UUID
	statusID  uuid.UUID
	userID    uuid.UUID
	issuer    uuid.UUID
	installer uuid.UUID
	recovery  uuid.UUID
	reviewer  uuid.UUID
	outsider  uuid.UUID
	contract  uuid.UUID
	owner     uuid.UUID
	intID     uuid.UUID
	grantID   uuid.UUID
	ctrlRef   string
	archID    uuid.UUID
	archKey   string
	archSHA   string
	srcSHA    string
	mergeSHA  string
	baseSHA   string
	srCommID  uuid.UUID
	goCommID  uuid.UUID
	readyID   uuid.UUID
	readyRef  string
	offset    atomic.Int64
	repo      *postgres.RunnerPrivateAdmissionRepo
	handler   *RunnerPrivateAdmissionHandler
	disabled  *RunnerPrivateAdmissionHandler
}

func (f *paFixture) now() time.Time {
	return time.Now().UTC().Add(time.Duration(f.offset.Load()) * time.Second)
}

func (f *paFixture) advance(d time.Duration) {
	f.offset.Add(int64(d / time.Second))
}

func paRunnerManifest(version string) []byte {
	m := map[string]any{
		"schema":      1,
		"id":          "agent-runner",
		"name":        "Agent Runner",
		"version":     version,
		"kind":        "plugin",
		"runtime":     "external",
		"mesh_api":    ">=1 <2",
		"publisher":   "entire-vc",
		"description": "Agent Runner",
		"category":    "agents",
		"tags":        []string{"agents", "runner"},
		"license":     "Apache-2.0",
		"repository":  "https://github.com/entire-vc/evc-mesh-runner",
		"levels":      map[string]any{"instance": false, "workspace": true, "project": false},
		"capabilities": map[string]any{
			"api":    []string{"tasks:read", "tasks:write"},
			"events": []string{"task.assigned"},
			"network": map[string]any{
				"allowed_domains": []string{},
				"reasoning":       "Runs on operator host",
			},
		},
		"settings": map[string]any{
			"workspace": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"runner_url": map[string]any{"type": "string", "format": "uri"},
				},
				"required": []string{"runner_url"},
			},
		},
		"external": map[string]any{
			"base_url_setting": "runner_url",
			"health_path":      "/healthz",
			"install_path":     "/mesh/install",
			"events_path":      "/mesh/events",
		},
	}
	b, _ := json.Marshal(m)
	return b
}

func paBuildArchive(t *testing.T, version string) (archive []byte, sumHex string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	m := paRunnerManifest(version)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:     "evc-mesh-runner-" + version + "/mesh-extension.json",
		Mode:     0o644,
		Size:     int64(len(m)),
		Typeflag: tar.TypeReg,
	}))
	_, err := tw.Write(m)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func newPAFixture(t *testing.T, mode string) *paFixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("set DATABASE_URL to run private admission DB tests (make test-pkg runs ephemeral Postgres)")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	f := &paFixture{
		t:         t,
		db:        db,
		store:     newMemArtifactStore(),
		wsID:      uuid.New(),
		projID:    uuid.New(),
		statusID:  uuid.New(),
		userID:    uuid.New(),
		issuer:    uuid.New(),
		installer: uuid.New(),
		recovery:  uuid.New(),
		reviewer:  uuid.New(),
		outsider:  uuid.New(),
		contract:  uuid.New(),
		owner:     uuid.New(),
		intID:     uuid.New(),
		grantID:   uuid.New(),
		ctrlRef:   "runner-safe-" + uuid.NewString()[:8],
		archID:    uuid.New(),
		srcSHA:    "b255e357d8caed6ce8ae9ede581d4f4c5da929c7",
		mergeSHA:  "00397ba3b40d47f4e7391abd4b553f13001a2009",
		baseSHA:   "8a5ae0a4ab2f02ea40e4cc23aeb5d155337efffc",
		srCommID:  uuid.New(),
		goCommID:  uuid.New(),
	}

	// Ensure clean baseline installed_extensions row for agent-runner (clearing any
	// stale test state from earlier tests in the same DB).
	_, err = db.Exec(`UPDATE installed_extensions SET private_operation_id = NULL, private_pending = false, private_provenance = NULL WHERE extension_id = $1`, domain.RunnerExtensionID)
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM installed_extensions WHERE extension_id = $1`, domain.RunnerExtensionID)
	require.NoError(t, err)
	baseManifest := paRunnerManifest("0.2.166")
	_, err = db.Exec(`
		INSERT INTO installed_extensions (extension_id, version, manifest, source, commit_sha, artifact_sha256, trust_level, catalog_scope, metadata_revision)
		VALUES ($1, '0.2.166', $2, 'catalog', $3, $4, 'official', 'scoped', 1)`,
		domain.RunnerExtensionID, baseManifest, f.baseSHA, strings.Repeat("1", 64))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec(`UPDATE installed_extensions SET private_operation_id = NULL, private_pending = false, private_provenance = NULL WHERE extension_id = $1`, domain.RunnerExtensionID)
		_, _ = db.Exec(`DELETE FROM installed_extensions WHERE extension_id = $1`, domain.RunnerExtensionID)
	})

	// Workspace, user, project, status, agents.
	_, err = db.Exec(`INSERT INTO users (id, email, username, password_hash, display_name) VALUES ($1, $2, $3, 'hash', 'Test User')`,
		f.userID, "u-"+f.userID.String()[:8]+"@example.com", "user"+f.userID.String()[:8])
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO workspaces (id, name, slug, owner_id) VALUES ($1, 'PA WS', $2, $3)`, f.wsID, "pa-ws-"+f.wsID.String()[:8], f.userID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO projects (id, workspace_id, name, slug) VALUES ($1, $2, 'Mesh', $3)`, f.projID, f.wsID, "proj-"+f.projID.String()[:8])
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO task_statuses (id, project_id, name, slug, category, position) VALUES ($1, $2, 'In Progress', 'in_progress', 'in_progress', 1)`, f.statusID, f.projID)
	require.NoError(t, err)
	for _, a := range []uuid.UUID{f.issuer, f.installer, f.recovery, f.reviewer, f.outsider} {
		_, err = db.Exec(`INSERT INTO agents (id, workspace_id, name, slug, api_key_hash, api_key_prefix) VALUES ($1, $2, $3, $4, 'hash', 'agk')`,
			a, f.wsID, "ag-"+a.String()[:6], "ag-"+a.String()[:8])
		require.NoError(t, err)
	}

	// Contract card & owner card assigned to installer.
	_, err = db.Exec(`INSERT INTO tasks (id, project_id, status_id, title, priority, task_number, created_by, created_by_type) VALUES ($1, $2, $3, 'Contract', 'high', 1, $4, 'agent')`,
		f.contract, f.projID, f.statusID, f.issuer)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO tasks (id, project_id, status_id, title, priority, task_number, assignee_id, assignee_type, pre_review_assignee_id, pre_review_assignee_type, created_by, created_by_type)
		VALUES ($1, $2, $3, 'Owner', 'high', 2, $4, 'agent', $4, 'agent', $5, 'agent')`,
		f.owner, f.projID, f.statusID, f.installer, f.recovery)
	require.NoError(t, err)

	// Merged MR link !890 on owner card.
	vcsMeta, _ := json.Marshal(map[string]any{
		"head_sha":   f.srcSHA,
		"merged_sha": f.mergeSHA,
	})
	_, err = db.Exec(`INSERT INTO vcs_links (id, task_id, provider, link_type, external_id, url, title, status, metadata)
		VALUES ($1, $2, 'gitlab', 'pr', '890', 'https://git.example.invalid/entire-vc/evc-mesh-runner/-/merge_requests/890', 'release 0.2.170', 'merged', $3)`,
		uuid.New(), f.owner, vcsMeta)
	require.NoError(t, err)

	// Reviewer assignment recorded in activity_log (exact live Runner pattern).
	assignChanges, _ := json.Marshal(map[string]any{
		"assignee_id": map[string]any{"old": f.installer.String(), "new": f.reviewer.String()},
	})
	_, err = db.Exec(`INSERT INTO activity_log (id, workspace_id, entity_type, entity_id, action, actor_id, actor_type, changes)
		VALUES ($1, $2, 'task', $3, 'task.assigned', $4, 'agent', $5)`,
		uuid.New(), f.wsID, f.owner, f.installer, assignChanges)
	require.NoError(t, err)

	// Independent source SHIP comment.
	_, err = db.Exec(`INSERT INTO comments (id, task_id, author_id, author_type, body)
		VALUES ($1, $2, $3, 'agent', $4)`,
		f.srCommID, f.owner, f.reviewer, "Handed over.\n\nVerify: SHIP @"+f.srcSHA+"\nSource verdict only.")
	require.NoError(t, err)

	// Private source archive uploaded by installer with EMPTY checksum_sha256 metadata!
	archBytes, archSHA := paBuildArchive(t, "0.2.170")
	f.archSHA = archSHA
	f.archKey = fmt.Sprintf("%s/%s/runner-0.2.170-private-source.tar.gz", f.owner, f.archID)
	f.store.put(f.archKey, archBytes)
	_, err = db.Exec(`INSERT INTO artifacts (id, task_id, name, artifact_type, mime_type, storage_key, size_bytes, checksum_sha256, metadata, uploaded_by, uploaded_by_type)
		VALUES ($1, $2, 'runner-0.2.170-private-source.tar.gz', 'file', 'application/gzip', $3, $4, '', '{}'::jsonb, $5, 'agent')`,
		f.archID, f.owner, f.archKey, len(archBytes), f.installer)
	require.NoError(t, err)

	// Install authorization comment by issuer.
	marker := privateadmission.TestInstallAuthMarker
	extra := ""
	if mode == privateadmission.PolicyModeProd {
		marker = privateadmission.ProdInstallAuthMarker
		f.readyID = uuid.New()
		f.readyRef = fmt.Sprintf("https://mesh-safe.example/t/%s?comment=%s", f.contract, f.readyID)
		_, err = db.Exec(`INSERT INTO comments (id, task_id, author_id, author_type, body)
			VALUES ($1, $2, $3, 'agent', 'runner-private-admission-api-ready')`, f.readyID, f.contract, f.issuer)
		require.NoError(t, err)
		extra = " " + f.readyRef
	}
	goBody := fmt.Sprintf("%s\nversion=0.2.170 source=%s archive=%s controller=%s instance=mesh-safe-test%s",
		marker, f.srcSHA, f.archSHA, f.ctrlRef, extra)
	_, err = db.Exec(`INSERT INTO comments (id, task_id, author_id, author_type, body)
		VALUES ($1, $2, $3, 'agent', $4)`,
		f.goCommID, f.owner, f.issuer, goBody)
	require.NoError(t, err)

	// Active runner runtime integration + controller grant + catalog revision + fresh baseline report [0.2.166].
	_, err = db.Exec(`INSERT INTO agent_workspace_grants (id, agent_id, workspace_id, role, api_key_prefix, api_key_hash) VALUES ($1, $2, $3, 'member', 'agk', 'hash')`,
		f.grantID, f.installer, f.wsID)
	require.NoError(t, err)
	rtCfg, _ := json.Marshal(domain.RuntimeCatalog{
		SchemaVersion: 2,
		Controllers: map[string]domain.RuntimeController{
			f.ctrlRef: {
				Host:                   "runner-safe.local",
				Version:                "0.2.166",
				ReporterGrantID:        f.grantID,
				Capabilities:           []string{"mesh-runner"},
				Enabled:                true,
				HeartbeatMaxAgeSeconds: 60,
			},
		},
		Accounts: map[string]domain.RuntimeAccount{},
		Pools:    map[string]domain.RuntimePool{},
		Profiles: map[string]domain.RuntimeProfile{},
		Bindings: map[string]domain.RuntimeBinding{},
	})
	_, err = db.Exec(`INSERT INTO integration_configs (id, workspace_id, provider, config, is_active)
		VALUES ($1, $2, 'runner', $3, true)`, f.intID, f.wsID, rtCfg)
	require.NoError(t, err)
	rtDigest := sha256.Sum256(rtCfg)
	_, err = db.Exec(`INSERT INTO runtime_catalog_revisions (integration_id, revision, digest, config, enabled, created_by)
		VALUES ($1, 1, $2, $3, true, $4)`, f.intID, hex.EncodeToString(rtDigest[:]), rtCfg, f.userID)
	require.NoError(t, err)
	f.setControllerReport("0.2.166", f.now())

	policyDoc := map[string]any{
		"mode":                      mode,
		"instance_binding":          "mesh-safe-test",
		"workspace_id":              f.wsID.String(),
		"extension_id":              "agent-runner",
		"allowed_controller_refs":   []string{f.ctrlRef},
		"issuer_id":                 f.issuer.String(),
		"installer_id":              f.installer.String(),
		"recovery_operator_id":      f.recovery.String(),
		"expected_contract_card_id": f.contract.String(),
		"expected_owner_card_id":    f.owner.String(),
		"subject_pins": map[string]any{
			"release_version":          "0.2.170",
			"source_commit":            f.srcSHA,
			"project_path":             "entire-vc/evc-mesh-runner",
			"mr_iid":                   890,
			"merged_commit":            f.mergeSHA,
			"source_review_comment_id": f.srCommID.String(),
			"archive_sha256":           f.archSHA,
			"baseline_version":         "0.2.166",
			"baseline_source_commit":   f.baseSHA,
		},
	}
	if mode == privateadmission.PolicyModeProd {
		policyDoc["expected_api_ready_ref"] = f.readyRef
	}
	polRaw, err := json.Marshal(policyDoc)
	require.NoError(t, err)
	f.policy, err = privateadmission.ParsePolicy(polRaw)
	require.NoError(t, err)

	f.repo = postgres.NewRunnerPrivateAdmissionRepo(db, f.policy, f.store).WithClock(f.now)
	f.handler = NewRunnerPrivateAdmissionHandler(f.repo)
	f.disabled = NewRunnerPrivateAdmissionHandler(postgres.NewRunnerPrivateAdmissionRepo(db, nil, f.store))
	return f
}

func (f *paFixture) setControllerReport(version string, receivedAt time.Time) {
	f.t.Helper()
	rep, _ := json.Marshal(domain.RuntimeReport{
		SchemaVersion: 2,
		Revision:      1,
		Digest:        strings.Repeat("a", 64),
		Status:        "applied",
		Capabilities:  []string{"mesh-runner"},
		Pools:         map[string]domain.RuntimePoolObservation{},
		Version:       version,
	})
	_, err := f.db.Exec(`
		INSERT INTO runtime_controller_reports (integration_id, controller_ref, reporter_grant_id, grant_fingerprint, report, received_at)
		VALUES ($1, $2, $3, 'fp-1', $4, $5)
		ON CONFLICT (integration_id, controller_ref) DO UPDATE SET report = EXCLUDED.report, received_at = EXCLUDED.received_at`,
		f.intID, f.ctrlRef, f.grantID, rep, receivedAt.UTC())
	require.NoError(f.t, err)
}

func (f *paFixture) uploadReceiptArtifact(uploader uuid.UUID, kind string, admID uuid.UUID, admSHA string, opID uuid.UUID, anchorSHA, obsVer, obsCommit string, checkedAt time.Time, mut func(map[string]any)) (artID uuid.UUID, storageKey string) {
	f.t.Helper()
	cfgSHA := strings.Repeat("c", 64)
	m := map[string]any{
		"schema_version":         1,
		"receipt_kind":           kind,
		"owner_card_id":          f.owner.String(),
		"admission_id":           admID.String(),
		"admission_sha256":       admSHA,
		"operation_id":           opID.String(),
		"source_commit":          f.srcSHA,
		"archive_sha256":         f.archSHA,
		"rollback_anchor_sha256": anchorSHA,
		"observed_runtime": map[string]any{
			"version":       obsVer,
			"source_commit": obsCommit,
		},
		"runtime_evidence": map[string]any{
			"pid":                   9001,
			"receipt_pid":           9001,
			"tree_sha256":           strings.Repeat("d", 64),
			"config_sha256":         cfgSHA,
			"config_raw_sha256":     strings.Repeat("e", 64),
			"plist_sha256":          strings.Repeat("f", 64),
			"receipt_version":       obsVer,
			"receipt_config_sha256": cfgSHA,
			"receipt_age_seconds":   1.2,
			"activated_release":     "/srv/example/.mesh-runner-catalog/agent-runner/" + obsVer,
			"healthz": map[string]any{
				"status":    "ok",
				"installed": true,
			},
		},
		"checked_at": checkedAt.UTC().Format(time.RFC3339Nano),
	}
	if mut != nil {
		mut(m)
	}
	raw, err := json.Marshal(m)
	require.NoError(f.t, err)
	artID = uuid.New()
	storageKey = fmt.Sprintf("%s/%s/%s-receipt.json", f.owner, artID, kind)
	f.store.put(storageKey, raw)
	_, err = f.db.Exec(`INSERT INTO artifacts (id, task_id, name, artifact_type, mime_type, storage_key, size_bytes, checksum_sha256, metadata, uploaded_by, uploaded_by_type)
		VALUES ($1, $2, $3, 'report', 'application/json', $4, $5, '', '{}'::jsonb, $6, 'agent')`,
		artID, f.owner, kind+"-receipt.json", storageKey, len(raw), uploader)
	require.NoError(f.t, err)
	return artID, storageKey
}

func (f *paFixture) submitPayload(mut func(map[string]any)) string {
	m := map[string]any{
		"schema_version":   1,
		"contract_card_id": f.contract.String(),
		"owner_card_id":    f.owner.String(),
		"extension_id":     "agent-runner",
		"controller_ref":   f.ctrlRef,
		"release": map[string]any{
			"version":       "0.2.170",
			"source_commit": f.srcSHA,
			"project_path":  "entire-vc/evc-mesh-runner",
			"mr_iid":        890,
			"merged_commit": f.mergeSHA,
		},
		"source_review": map[string]any{
			"comment_id": f.srCommID.String(),
			"head_sha":   f.srcSHA,
			"scope":      "source",
		},
		"provenance": map[string]any{
			"kind":                       "private-source-archive",
			"archive_artifact_id":        f.archID.String(),
			"archive_sha256":             f.archSHA,
			"public_catalog_artifact_id": nil,
		},
		"baseline": map[string]any{
			"version":       "0.2.166",
			"source_commit": f.baseSHA,
		},
		"install_authorization_comment_id": f.goCommID.String(),
	}
	if mut != nil {
		mut(m)
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func (f *paFixture) call(h *RunnerPrivateAdmissionHandler, fn echo.HandlerFunc, method, path, body, idempKey string, actor uuid.UUID, params map[string]string, mutateCtx func(echo.Context)) *httptest.ResponseRecorder {
	f.t.Helper()
	e := echo.New()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if method == http.MethodPost {
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	}
	if idempKey != "" {
		req.Header.Set("Idempotency-Key", idempKey)
	}
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/api/v1/workspaces/:ws_id/runner-private-admissions")
	if actor != uuid.Nil {
		c.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
		c.Set(mw.ContextKeyAgentID, actor)
		c.Set(mw.ContextKeyWorkspaceID, f.wsID)
	}
	if mutateCtx != nil {
		mutateCtx(c)
	}
	names := []string{"ws_id"}
	values := []string{f.wsID.String()}
	for k, v := range params {
		if k == "ws_id" {
			values[0] = v
			continue
		}
		names = append(names, k)
		values = append(values, v)
	}
	c.SetParamNames(names...)
	c.SetParamValues(values...)

	wrapped := mw.RunnerPrivateAdmissionEnvelope()(fn)
	_ = wrapped(c)
	return rec
}

func errCodeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), rec.Body.String())
	require.NotEmpty(t, env.RequestID, "closed error envelope must include request_id")
	require.NotEmpty(t, env.Error.Message)
	return env.Error.Code
}

func TestRunnerPrivateAdmission_FullLifecycleGuardsAndRollbackDB(t *testing.T) {
	f := newPAFixture(t, privateadmission.PolicyModeTest)

	// 1. Default-disabled policy fails closed with 503 admission_unavailable.
	rec := f.call(f.disabled, f.disabled.Submit, http.MethodPost, "/", f.submitPayload(nil), "k-disabled", f.issuer, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, privateadmission.CodeAdmissionUnavailable, errCodeOf(t, rec))

	// 2. Auth guards: human user, OAuth connector, wrong actor, foreign workspace -> 403 actor_not_allowed.
	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "k-human", uuid.Nil, nil, func(c echo.Context) {
		c.Set(mw.ContextKeyAuthType, mw.AuthTypeUser)
		c.Set(mw.ContextKeyUserID, f.userID)
	})
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, privateadmission.CodeActorNotAllowed, errCodeOf(t, rec))

	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "k-oauth", f.issuer, nil, func(c echo.Context) {
		c.Set(mw.ContextKeyOAuthConnectorUserID, f.userID)
	})
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, privateadmission.CodeActorNotAllowed, errCodeOf(t, rec))

	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "k-wrong-actor", f.installer, nil, nil)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, privateadmission.CodeActorNotAllowed, errCodeOf(t, rec))

	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "k-foreign-ws", f.issuer, map[string]string{"ws_id": uuid.NewString()}, nil)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, privateadmission.CodeActorNotAllowed, errCodeOf(t, rec))

	// Old human-only instance admin route still refuses agent keys.
	adminH := NewExtensionInstanceAdminHandler(nil, nil, nil, nil)
	eAdmin := echo.New()
	reqAdmin := httptest.NewRequest(http.MethodGet, "/api/v1/extensions/instance/overview", http.NoBody)
	recAdmin := httptest.NewRecorder()
	cAdmin := eAdmin.NewContext(reqAdmin, recAdmin)
	cAdmin.Set(mw.ContextKeyAuthType, mw.AuthTypeAgent)
	cAdmin.Set(mw.ContextKeyAgentID, f.issuer)
	require.NoError(t, adminH.Overview(cAdmin))
	require.Equal(t, http.StatusForbidden, recAdmin.Code)

	// 3. Object store unavailable -> 503 admission_unavailable; wrong archive bytes -> 409 pin_mismatch.
	f.store.setUnavailable(true)
	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "k-unavail", f.issuer, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, privateadmission.CodeAdmissionUnavailable, errCodeOf(t, rec))
	f.store.setUnavailable(false)

	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(func(m map[string]any) {
		m["provenance"].(map[string]any)["archive_sha256"] = strings.Repeat("9", 64)
	}), "k-bad-sha", f.issuer, nil, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

	// 4. Positive control: Submit + exact repeat + idempotency conflict + new key dedup + persistence after restart!
	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "submit-key-1", f.issuer, nil, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var subResp privateadmission.AdmissionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &subResp))
	require.Equal(t, privateadmission.AdmissionStatusActive, subResp.Status)
	require.False(t, subResp.Replayed)
	require.Equal(t, f.reviewer, subResp.ReviewerID)

	// Exact repeat submit -> 200 replayed=true, same admission_id/receipt_id, DB count=1.
	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "submit-key-1", f.issuer, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var replaySub privateadmission.AdmissionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &replaySub))
	require.True(t, replaySub.Replayed)
	require.Equal(t, subResp.AdmissionID, replaySub.AdmissionID)
	require.Equal(t, subResp.ReceiptID, replaySub.ReceiptID)

	// Same key, different payload -> 409 idempotency_conflict.
	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(func(m map[string]any) {
		m["controller_ref"] = "other-controller"
	}), "submit-key-1", f.issuer, nil, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodeIdempotencyConflict, errCodeOf(t, rec))

	// New key, same subject -> returns existing admission without creating duplicate.
	rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "submit-key-2", f.issuer, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var dedupSub privateadmission.AdmissionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &dedupSub))
	require.Equal(t, subResp.AdmissionID, dedupSub.AdmissionID)
	var admCount int
	require.NoError(t, f.db.Get(&admCount, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id = $1`, f.wsID))
	require.Equal(t, 1, admCount)

	// Simulate service restart: fresh repo + handler against same DB reads back durable admission + ETag.
	restartedH := NewRunnerPrivateAdmissionHandler(postgres.NewRunnerPrivateAdmissionRepo(f.db, f.policy, f.store).WithClock(f.now))
	rec = f.call(restartedH, restartedH.GetAdmission, http.MethodGet, "/", "", "", f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, `"1"`, rec.Header().Get("ETag"))
	var getAdm privateadmission.AdmissionGetResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getAdm))
	require.Empty(t, getAdm.Operations)
	require.True(t, getAdm.EvidenceStatus.Valid)
	require.Equal(t, int64(1), getAdm.CurrentMetadata.Revision)
	require.Equal(t, "0.2.166", getAdm.CurrentMetadata.CurrentVersion)
	require.Equal(t, []string{"0.2.166"}, getAdm.CurrentMetadata.ReportedVersions)

	// 5. Preflight negative controls (stale report, wrong digest) + positive control.
	anchorSHA := strings.Repeat("a", 64)
	preflightBody := func(digest string, metaRev int64) string {
		b, _ := json.Marshal(map[string]any{
			"schema_version":              1,
			"expected_admission_sha256":   digest,
			"expected_admission_revision": 1,
			"expected_metadata_revision":  metaRev,
			"observed_runtime":            map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256":      anchorSHA,
		})
		return string(b)
	}
	f.setControllerReport("0.2.166", f.now().Add(-120*time.Second))
	rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", preflightBody(subResp.AdmissionSHA256, 1), "", f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodeReportMismatch, errCodeOf(t, rec))

	f.setControllerReport("0.2.166", f.now())
	rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", preflightBody(strings.Repeat("b", 64), 1), "", f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

	// Positive control preflight -> 200 ready=true.
	rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", preflightBody(subResp.AdmissionSHA256, 1), "", f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pfExpired privateadmission.PreflightResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pfExpired))
	require.True(t, pfExpired.Ready)

	// Advance 35s: begin with expired preflight -> 412 preflight_expired.
	f.advance(35 * time.Second)
	f.setControllerReport("0.2.166", f.now())
	beginBody := func(pfID uuid.UUID) string {
		b, _ := json.Marshal(map[string]any{
			"schema_version":              1,
			"expected_admission_sha256":   subResp.AdmissionSHA256,
			"expected_admission_revision": 1,
			"expected_metadata_revision":  1,
			"observed_runtime":            map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256":      anchorSHA,
			"preflight_receipt_id":        pfID.String(),
		})
		return string(b)
	}
	rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", beginBody(pfExpired.ReceiptID), "begin-exp", f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusPreconditionFailed, rec.Code)
	require.Equal(t, privateadmission.CodePreflightExpired, errCodeOf(t, rec))

	// Fresh preflight, then concurrent Begin race (6 goroutines, distinct keys): strictly 1 wins!
	rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", preflightBody(subResp.AdmissionSHA256, 1), "", f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var pfFresh privateadmission.PreflightResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pfFresh))

	const racers = 6
	var wg sync.WaitGroup
	var wins atomic.Int32
	var winKey string
	var winOp privateadmission.BeginOperationResponse
	var mu sync.Mutex
	wg.Add(racers)
	for i := 0; i < racers; i++ {
		key := fmt.Sprintf("begin-race-%d", i)
		go func(k string) {
			defer wg.Done()
			r := f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", beginBody(pfFresh.ReceiptID), k, f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
			if r.Code == http.StatusCreated {
				wins.Add(1)
				var b privateadmission.BeginOperationResponse
				require.NoError(t, json.Unmarshal(r.Body.Bytes(), &b))
				mu.Lock()
				winKey = k
				winOp = b
				mu.Unlock()
			} else {
				require.Equal(t, http.StatusConflict, r.Code, r.Body.String())
				require.Equal(t, privateadmission.CodeAdmissionConsumed, errCodeOf(t, r))
			}
		}(key)
	}
	wg.Wait()
	require.Equal(t, int32(1), wins.Load(), "strictly one concurrent begin must win")
	require.Equal(t, int64(2), winOp.MetadataRevision)

	// Exact replay of winning Begin returns 200 replayed=true, same operation_id; new key returns 409 admission_consumed.
	rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", beginBody(pfFresh.ReceiptID), winKey, f.installer, map[string]string{"admission_id": subResp.AdmissionID.String()}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var beginReplay privateadmission.BeginOperationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &beginReplay))
	require.True(t, beginReplay.Replayed)
	require.Equal(t, winOp.OperationID, beginReplay.OperationID)

	// Lost-response recovery GET operation: verify exact frozen DTO keys and after=null.
	opParams := map[string]string{"admission_id": subResp.AdmissionID.String(), "operation_id": winOp.OperationID.String()}
	rec = f.call(f.handler, f.handler.GetOperation, http.MethodGet, "/", "", "", f.recovery, opParams, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var opDTO privateadmission.OperationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &opDTO))
	require.Equal(t, privateadmission.OperationStateInstalling, opDTO.State)
	require.Nil(t, opDTO.After)
	require.False(t, opDTO.BaselineRestored)
	require.True(t, opDTO.Pending)
	require.Len(t, opDTO.Receipts, 1)
	require.Equal(t, opDTO.ReceiptID, opDTO.Receipts[0].ReceiptID)

	// 6. Reconcile negative controls (pre-begin report, wrong receipt kind, wrong uploader, wrong metadata revision) + positive control!
	f.advance(5 * time.Second)
	badKindArt, _ := f.uploadReceiptArtifact(f.installer, "rollback", subResp.AdmissionID, subResp.AdmissionSHA256, winOp.OperationID, anchorSHA, "0.2.170", f.srcSHA, f.now(), nil)
	reconcileBody := func(artID uuid.UUID, metaRev int64) string {
		b, _ := json.Marshal(map[string]any{
			"schema_version":                1,
			"expected_admission_sha256":     subResp.AdmissionSHA256,
			"expected_admission_revision":   1,
			"expected_metadata_revision":    metaRev,
			"observed_runtime":              map[string]any{"version": "0.2.170", "source_commit": f.srcSHA},
			"installer_receipt_artifact_id": artID.String(),
		})
		return string(b)
	}
	f.setControllerReport("0.2.170", f.now())

	rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", reconcileBody(badKindArt, 2), "rec-bad-kind", f.installer, opParams, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

	wrongUploaderArt, _ := f.uploadReceiptArtifact(f.recovery, "install", subResp.AdmissionID, subResp.AdmissionSHA256, winOp.OperationID, anchorSHA, "0.2.170", f.srcSHA, f.now(), nil)
	rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", reconcileBody(wrongUploaderArt, 2), "rec-bad-up", f.installer, opParams, nil)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Equal(t, privateadmission.CodeActorNotAllowed, errCodeOf(t, rec))

	goodInstallArt, goodInstallKey := f.uploadReceiptArtifact(f.installer, "install", subResp.AdmissionID, subResp.AdmissionSHA256, winOp.OperationID, anchorSHA, "0.2.170", f.srcSHA, f.now(), nil)
	rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", reconcileBody(goodInstallArt, 99), "rec-bad-rev", f.installer, opParams, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodeRevisionConflict, errCodeOf(t, rec))

	// Positive control Reconcile -> 200 installed, private provenance, desired controller version = 0.2.170!
	rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", reconcileBody(goodInstallArt, 2), "rec-good-1", f.installer, opParams, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var recResp privateadmission.OperationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recResp))
	require.Equal(t, privateadmission.OperationStateInstalled, recResp.State)
	require.Equal(t, "0.2.170", recResp.CurrentVersion)
	require.Equal(t, f.srcSHA, recResp.CurrentCommit)
	require.Equal(t, []string{"0.2.170"}, recResp.ReportedVersions)
	require.False(t, recResp.Pending)
	require.NotNil(t, recResp.CurrentProvenance)
	require.Equal(t, privateadmission.ProvenanceKindPrivateAdmission, recResp.CurrentProvenance.Kind)
	require.Equal(t, subResp.AdmissionID, recResp.CurrentProvenance.AdmissionID)
	require.Equal(t, int64(3), recResp.MetadataRevision)
	require.Len(t, recResp.Receipts, 2)

	// Exact retry of Reconcile AFTER receipt freshness expires (+120s) still returns original durable result!
	f.advance(120 * time.Second)
	rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", reconcileBody(goodInstallArt, 2), "rec-good-1", f.installer, opParams, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var recReplay privateadmission.OperationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recReplay))
	require.True(t, recReplay.Replayed)
	require.Equal(t, recResp.ReceiptID, recReplay.ReceiptID)

	// Same key + changed payload -> 409 idempotency_conflict.
	rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", reconcileBody(goodInstallArt, 3), "rec-good-1", f.installer, opParams, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodeIdempotencyConflict, errCodeOf(t, rec))

	// Desired controller version is now 0.2.170!
	rtRepo := postgres.NewRuntimeRepo(f.db)
	desired170, err := rtRepo.Desired(t.Context(), f.wsID, f.ctrlRef, postgres.RuntimeActor{AgentID: f.installer, AuthWorkspaceID: f.wsID})
	require.NoError(t, err)
	require.Equal(t, "0.2.170", desired170.Controller.Version)

	// Public catalog update/rollback and uninstall MUST refuse private-pinned agent-runner!
	extRepo := postgres.NewInstalledExtensionRepo(f.db)
	err = extRepo.UpdateCatalog(t.Context(), &domain.InstalledExtension{
		ExtensionID: domain.RunnerExtensionID, Version: "0.2.171", Manifest: paRunnerManifest("0.2.171"),
		CommitSHA: strings.Repeat("7", 40), ArtifactSHA256: strings.Repeat("8", 64), TrustLevel: "official", CatalogScope: "default",
	}, domain.CatalogUpdateGuard{FromVersion: "0.2.170", FromCommitSHA: f.srcSHA})
	require.Error(t, err)

	uninstallRepo := postgres.NewExtensionUninstallRepo(f.db)
	_, err = uninstallRepo.Uninstall(t.Context(), domain.RunnerExtensionID, nil)
	require.Error(t, err)

	// Protected artifacts (archive + installer receipt) CANNOT be deleted via service OR repo, and S3 bytes stay untouched!
	artRepo := postgres.NewArtifactRepo(f.db)
	artSvc := service.NewArtifactService(artRepo, f.store, nil)
	require.Error(t, artSvc.Delete(t.Context(), f.archID))
	require.Error(t, artSvc.Delete(t.Context(), goodInstallArt))
	require.Error(t, artRepo.Delete(t.Context(), f.archID))
	require.Empty(t, f.store.deletedKeys, "protected artifact bytes must never be deleted from S3")
	_, existsErr := f.store.ReadArtifactBytes(t.Context(), goodInstallKey, privateadmission.MaxReceiptBytes)
	require.NoError(t, existsErr)

	// Append-only DB immutability triggers refuse UPDATE/DELETE on receipts and DELETE on admissions/operations!
	_, err = f.db.Exec(`UPDATE runner_private_admission_receipts SET state = 'tampered' WHERE id = $1`, recResp.ReceiptID)
	require.Error(t, err)
	_, err = f.db.Exec(`DELETE FROM runner_private_admission_receipts WHERE id = $1`, recResp.ReceiptID)
	require.Error(t, err)
	_, err = f.db.Exec(`DELETE FROM runner_private_admissions WHERE id = $1`, subResp.AdmissionID)
	require.Error(t, err)
	_, err = f.db.Exec(`DELETE FROM runner_private_admission_operations WHERE id = $1`, winOp.OperationID)
	require.Error(t, err)

	// 7. Rollback to baseline166 by Recovery Operator:
	// First restore fresh controller report [0.2.166] and upload rollback receipt by the operator.
	f.setControllerReport("0.2.166", f.now())
	rbArtID, _ := f.uploadReceiptArtifact(f.recovery, "rollback", subResp.AdmissionID, subResp.AdmissionSHA256, winOp.OperationID, anchorSHA, "0.2.166", f.baseSHA, f.now(), nil)
	rollbackBody := func(artID uuid.UUID, metaRev int64, obsCommit string) string {
		b, _ := json.Marshal(map[string]any{
			"schema_version":               1,
			"expected_admission_sha256":    subResp.AdmissionSHA256,
			"expected_metadata_revision":   metaRev,
			"observed_runtime":             map[string]any{"version": "0.2.166", "source_commit": obsCommit},
			"rollback_receipt_artifact_id": artID.String(),
		})
		return string(b)
	}

	// Wrong observed source -> 409 pin_mismatch; stale metadata revision -> 409 revision_conflict.
	rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", rollbackBody(rbArtID, 3, f.srcSHA), "rb-bad-src", f.recovery, opParams, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

	rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", rollbackBody(rbArtID, 2, f.baseSHA), "rb-stale-rev", f.recovery, opParams, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, privateadmission.CodeRevisionConflict, errCodeOf(t, rec))

	// Valid rollback -> 200 rolled_back, exact baseline166 restored, desired=0.2.166!
	rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", rollbackBody(rbArtID, 3, f.baseSHA), "rb-good-1", f.recovery, opParams, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rbResp privateadmission.OperationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbResp))
	require.Equal(t, privateadmission.OperationStateRolledBack, rbResp.State)
	require.True(t, rbResp.BaselineRestored)
	require.Equal(t, "0.2.166", rbResp.CurrentVersion)
	require.Equal(t, f.baseSHA, rbResp.CurrentCommit)
	require.Equal(t, []string{"0.2.166"}, rbResp.ReportedVersions)
	require.False(t, rbResp.Pending)
	require.Nil(t, rbResp.CurrentProvenance)
	require.Len(t, rbResp.Receipts, 3)

	// Exact retry of rollback returns same receipt without repeating mutation.
	rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", rollbackBody(rbArtID, 3, f.baseSHA), "rb-good-1", f.recovery, opParams, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var rbReplay privateadmission.OperationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbReplay))
	require.True(t, rbReplay.Replayed)
	require.Equal(t, rbResp.ReceiptID, rbReplay.ReceiptID)

	// Desired controller version is restored to 0.2.166!
	desired166, err := rtRepo.Desired(t.Context(), f.wsID, f.ctrlRef, postgres.RuntimeActor{AgentID: f.installer, AuthWorkspaceID: f.wsID})
	require.NoError(t, err)
	require.Equal(t, "0.2.166", desired166.Controller.Version)

	// GET receipt readback works across restart and reports current status separately.
	rec = f.call(restartedH, restartedH.GetReceipt, http.MethodGet, "/", "", "", f.issuer, map[string]string{
		"admission_id": subResp.AdmissionID.String(),
		"receipt_id":   rbResp.ReceiptID.String(),
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rGet privateadmission.ReceiptGetResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rGet))
	require.Equal(t, privateadmission.ReceiptActionRollback, rGet.Action)
	require.NotNil(t, rGet.CurrentOperationState)
	require.Equal(t, privateadmission.OperationStateRolledBack, *rGet.CurrentOperationState)
}

func TestRunnerPrivateAdmission_RevokeAndDeadlineRecoveryDB(t *testing.T) {
	t.Run("revoke_before_begin_blocks_and_cannot_revive", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)

		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-1", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))

		revBody := `{"schema_version":1,"expected_admission_revision":1,"reason":"revoked before begin"}`
		rec = f.call(f.handler, f.handler.Revoke, http.MethodPost, "/", revBody, "rev-1", f.issuer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var revResp privateadmission.RevokeResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &revResp))
		require.Equal(t, privateadmission.AdmissionStatusRevoked, revResp.Status)
		require.Equal(t, int64(2), revResp.Revision)

		// Repeat revoke is idempotent.
		rec = f.call(f.handler, f.handler.Revoke, http.MethodPost, "/", revBody, "rev-1", f.issuer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code)

		// Resubmit under a new key CANNOT revive revoked admission.
		rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-new-key", f.issuer, nil, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var dedup privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &dedup))
		require.Equal(t, privateadmission.AdmissionStatusRevoked, dedup.Status)

		// Preflight fails with 410 admission_revoked.
		pfBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 2, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": strings.Repeat("a", 64),
		})
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusGone, rec.Code)
		require.Equal(t, privateadmission.CodeAdmissionRevoked, errCodeOf(t, rec))
	})

	t.Run("revoke_after_begin_sets_recovery_required_and_allows_rollback", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		anchorSHA := strings.Repeat("a", 64)

		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-rb", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))

		pfBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA,
		})
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var pf privateadmission.PreflightResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pf))

		beginBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA, "preflight_receipt_id": pf.ReceiptID.String(),
		})
		rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", string(beginBody), "begin-rb", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var op privateadmission.BeginOperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &op))

		// Revoke while installing -> operation becomes recovery_required, after=null.
		rec = f.call(f.handler, f.handler.Revoke, http.MethodPost, "/", `{"schema_version":1,"expected_admission_revision":1,"reason":"abort switch"}`, "rev-after-begin", f.issuer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code)

		opParams := map[string]string{"admission_id": adm.AdmissionID.String(), "operation_id": op.OperationID.String()}
		rec = f.call(f.handler, f.handler.GetOperation, http.MethodGet, "/", "", "", f.installer, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var opState privateadmission.OperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &opState))
		require.Equal(t, privateadmission.OperationStateRecoveryRequired, opState.State)
		require.Nil(t, opState.After)
		require.Equal(t, int64(3), opState.MetadataRevision)

		// Reconcile is now forbidden (410 admission_revoked).
		f.advance(2 * time.Second)
		f.setControllerReport("0.2.170", f.now())
		instArt, _ := f.uploadReceiptArtifact(f.installer, "install", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.170", f.srcSHA, f.now(), nil)
		recBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 2, "expected_metadata_revision": opState.MetadataRevision,
			"observed_runtime":              map[string]any{"version": "0.2.170", "source_commit": f.srcSHA},
			"installer_receipt_artifact_id": instArt.String(),
		})
		rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", string(recBody), "rec-after-rev", f.installer, opParams, nil)
		require.Equal(t, http.StatusGone, rec.Code)
		require.Equal(t, privateadmission.CodeAdmissionRevoked, errCodeOf(t, rec))

		// Rollback to baseline166 STILL works after revoke!
		f.setControllerReport("0.2.166", f.now())
		rbArt, _ := f.uploadReceiptArtifact(f.installer, "rollback", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.166", f.baseSHA, f.now(), nil)
		rbBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_metadata_revision":   opState.MetadataRevision,
			"observed_runtime":             map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_receipt_artifact_id": rbArt.String(),
		})
		rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", string(rbBody), "rb-after-rev", f.installer, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rbDone privateadmission.OperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbDone))
		require.Equal(t, privateadmission.OperationStateRolledBack, rbDone.State)
		require.True(t, rbDone.BaselineRestored)
	})

	t.Run("deadline_expired_transitions_to_recovery_required_with_system_receipt", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		anchorSHA := strings.Repeat("a", 64)

		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-dl", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))

		pfBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA,
		})
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var pf privateadmission.PreflightResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pf))

		beginBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA, "preflight_receipt_id": pf.ReceiptID.String(),
		})
		rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", string(beginBody), "begin-dl", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var op privateadmission.BeginOperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &op))

		// Advance past reconcile_deadline (+605s): Reconcile returns 412 recovery_required and records system receipt!
		f.advance(605 * time.Second)
		f.setControllerReport("0.2.170", f.now())
		instArt, _ := f.uploadReceiptArtifact(f.installer, "install", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.170", f.srcSHA, f.now(), nil)
		opParams := map[string]string{"admission_id": adm.AdmissionID.String(), "operation_id": op.OperationID.String()}
		recBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": op.MetadataRevision,
			"observed_runtime":              map[string]any{"version": "0.2.170", "source_commit": f.srcSHA},
			"installer_receipt_artifact_id": instArt.String(),
		})
		rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", string(recBody), "rec-dl", f.installer, opParams, nil)
		require.Equal(t, http.StatusPreconditionFailed, rec.Code)
		require.Equal(t, privateadmission.CodeRecoveryRequired, errCodeOf(t, rec))

		// Verify GET operation shows recovery_required + system deadline_expired receipt (actor_id=null, actor_type=system).
		rec = f.call(f.handler, f.handler.GetOperation, http.MethodGet, "/", "", "", f.recovery, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var opAfter privateadmission.OperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &opAfter))
		require.Equal(t, privateadmission.OperationStateRecoveryRequired, opAfter.State)
		require.Len(t, opAfter.Receipts, 2)
		require.Equal(t, privateadmission.ReceiptActionDeadlineExpired, opAfter.Receipts[1].Action)
		require.Nil(t, opAfter.Receipts[1].ActorID)
		require.Equal(t, "system", opAfter.Receipts[1].ActorType)

		// Rollback cleans up and restores baseline166.
		f.setControllerReport("0.2.166", f.now())
		rbArt, _ := f.uploadReceiptArtifact(f.recovery, "rollback", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.166", f.baseSHA, f.now(), nil)
		rbBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_metadata_revision":   opAfter.MetadataRevision,
			"observed_runtime":             map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_receipt_artifact_id": rbArt.String(),
		})
		rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", string(rbBody), "rb-dl", f.recovery, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})

	t.Run("prod_policy_refuses_test_go_marker_and_accepts_prod_go_marker", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeProd)
		// Replace GO comment with TEST marker -> prod policy must refuse with 409 install_authorization_missing!
		_, err := f.db.Exec(`UPDATE comments SET body = $2 WHERE id = $1`,
			f.goCommID, fmt.Sprintf("%s 0.2.170 %s %s %s mesh-safe-test", privateadmission.TestInstallAuthMarker, f.srcSHA, f.archSHA, f.ctrlRef))
		require.NoError(t, err)
		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "prod-test-go", f.issuer, nil, nil)
		require.Equal(t, http.StatusConflict, rec.Code)
		require.Equal(t, privateadmission.CodeInstallAuthorizationMissing, errCodeOf(t, rec))

		// Restore PROD GO marker -> positive control succeeds!
		_, err = f.db.Exec(`UPDATE comments SET body = $2 WHERE id = $1`,
			f.goCommID, fmt.Sprintf("%s 0.2.170 %s %s %s mesh-safe-test %s", privateadmission.ProdInstallAuthMarker, f.srcSHA, f.archSHA, f.ctrlRef, f.readyRef))
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "prod-real-go", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})

	t.Run("revoke_after_installed_preserves_after_snapshot_and_intervening_mutation_fails_closed", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		anchorSHA := strings.Repeat("a", 64)

		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-ri", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))

		// Mutate canonical GO comment after submit -> preflight must fail closed (410 admission_revoked), then restore -> positive control passes!
		var origBody string
		require.NoError(t, f.db.Get(&origBody, `SELECT body FROM comments WHERE id = $1`, f.goCommID))
		_, err := f.db.Exec(`UPDATE comments SET body = body || ' tampered', updated_at = now() + interval '1 second' WHERE id = $1`, f.goCommID)
		require.NoError(t, err)
		pfBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA,
		})
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusGone, rec.Code)
		require.Equal(t, privateadmission.CodeAdmissionRevoked, errCodeOf(t, rec))

		// Restore exact original comment body + updated_at (wait: re-create fresh admission after comment change in real life; here restore updated_at for positive control).
		var origUpdated time.Time
		require.NoError(t, f.db.Get(&origUpdated, `SELECT created_at FROM comments WHERE id = $1`, f.goCommID))
		_, err = f.db.Exec(`UPDATE comments SET body = $2, updated_at = $3 WHERE id = $1`, f.goCommID, origBody, origUpdated)
		require.NoError(t, err)

		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var pf privateadmission.PreflightResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pf))

		beginBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA, "preflight_receipt_id": pf.ReceiptID.String(),
		})
		rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", string(beginBody), "begin-ri", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusCreated, rec.Code)
		var op privateadmission.BeginOperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &op))

		f.advance(2 * time.Second)
		f.setControllerReport("0.2.170", f.now())
		instArt, _ := f.uploadReceiptArtifact(f.installer, "install", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.170", f.srcSHA, f.now(), nil)
		opParams := map[string]string{"admission_id": adm.AdmissionID.String(), "operation_id": op.OperationID.String()}
		recBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": op.MetadataRevision,
			"observed_runtime":              map[string]any{"version": "0.2.170", "source_commit": f.srcSHA},
			"installer_receipt_artifact_id": instArt.String(),
		})
		rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", string(recBody), "rec-ri", f.installer, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code)

		// Revoke AFTER installed: operation transitions to recovery_required while preserving after snapshot!
		rec = f.call(f.handler, f.handler.Revoke, http.MethodPost, "/", `{"schema_version":1,"expected_admission_revision":1,"reason":"post-install revoke"}`, "rev-post-inst", f.issuer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		rec = f.call(f.handler, f.handler.GetOperation, http.MethodGet, "/", "", "", f.recovery, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var opAfterRev privateadmission.OperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &opAfterRev))
		require.Equal(t, privateadmission.OperationStateRecoveryRequired, opAfterRev.State)
		require.NotNil(t, opAfterRev.After, "after snapshot must be preserved when recovery_required happens after installed")
		require.Equal(t, "0.2.170", opAfterRev.After.CurrentVersion)

		// Simulate intervening external mutation to installed_extensions.metadata_revision: rollback must refuse with 409 revision_conflict!
		_, err = f.db.Exec(`UPDATE installed_extensions SET metadata_revision = metadata_revision + 5 WHERE extension_id = $1`, domain.RunnerExtensionID)
		require.NoError(t, err)
		f.setControllerReport("0.2.166", f.now())
		rbArt, _ := f.uploadReceiptArtifact(f.recovery, "rollback", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.166", f.baseSHA, f.now(), nil)
		rbBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_metadata_revision":   opAfterRev.MetadataRevision,
			"observed_runtime":             map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_receipt_artifact_id": rbArt.String(),
		})
		rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", string(rbBody), "rb-intervening", f.recovery, opParams, nil)
		require.Equal(t, http.StatusConflict, rec.Code)
		require.Equal(t, privateadmission.CodeRevisionConflict, errCodeOf(t, rec))

		// Restore metadata_revision back to operation's revision -> rollback positive control succeeds!
		_, err = f.db.Exec(`UPDATE installed_extensions SET metadata_revision = $2 WHERE extension_id = $1`, domain.RunnerExtensionID, opAfterRev.MetadataRevision)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", string(rbBody), "rb-after-post-inst-rev", f.recovery, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestRunnerPrivateAdmission_APIReadyReceiptDB(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*testing.T, *paFixture)
	}{
		{"missing_receipt", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`DELETE FROM comments WHERE id = $1`, f.readyID)
			require.NoError(t, err)
		}},
		{"wrong_card", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`UPDATE comments SET task_id = $2 WHERE id = $1`, f.readyID, f.owner)
			require.NoError(t, err)
		}},
		{"wrong_author", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`UPDATE comments SET author_id = $2 WHERE id = $1`, f.readyID, f.installer)
			require.NoError(t, err)
		}},
		{"wrong_author_type", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`UPDATE comments SET author_type = 'user' WHERE id = $1`, f.readyID)
			require.NoError(t, err)
		}},
		{"design_is_not_ready", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`UPDATE comments SET body = 'runner-private-bootstrap-install-metadata-contract' WHERE id = $1`, f.readyID)
			require.NoError(t, err)
		}},
		{"marker_suffix", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`UPDATE comments SET body = 'runner-private-admission-api-ready-fake' WHERE id = $1`, f.readyID)
			require.NoError(t, err)
		}},
		{"bare_name_in_GO", func(t *testing.T, f *paFixture) {
			_, err := f.db.Exec(`UPDATE comments SET body = replace(body, $2, 'runner-private-admission-api-ready') WHERE id = $1`, f.goCommID, f.readyRef)
			require.NoError(t, err)
		}},
		{"no_policy_reference", func(t *testing.T, f *paFixture) {
			// Defense in depth for callers constructing Policy directly.
			f.policy.ExpectedAPIReadyRef = ""
			_, err := f.db.Exec(`UPDATE comments SET body = replace(body, $2, 'runner-private-admission-api-ready') WHERE id = $1`, f.goCommID, f.readyRef)
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPAFixture(t, privateadmission.PolicyModeProd)
			var goBody string
			require.NoError(t, f.db.Get(&goBody, `SELECT body FROM comments WHERE id = $1`, f.goCommID))
			tc.mut(t, f)
			rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "ready-negative", f.issuer, nil, nil)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Equal(t, privateadmission.CodeInstallAuthorizationMissing, errCodeOf(t, rec))
			var count int
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id = $1`, f.wsID))
			require.Zero(t, count)

			// Restore a real canonical receipt and exact GO reference: positive control.
			_, err := f.db.Exec(`INSERT INTO comments (id, task_id, author_id, author_type, body)
				VALUES ($1, $2, $3, 'agent', 'runner-private-admission-api-ready')
				ON CONFLICT (id) DO UPDATE SET task_id = EXCLUDED.task_id, author_id = EXCLUDED.author_id,
				author_type = EXCLUDED.author_type, body = EXCLUDED.body`, f.readyID, f.contract, f.issuer)
			require.NoError(t, err)
			_, err = f.db.Exec(`UPDATE comments SET body = $2 WHERE id = $1`, f.goCommID, goBody)
			require.NoError(t, err)
			f.policy.ExpectedAPIReadyRef = f.readyRef
			rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "ready-positive", f.issuer, nil, nil)
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			var adm privateadmission.AdmissionResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))
			require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id = $1`, f.wsID))
			require.Equal(t, 1, count)
			rec = f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var got privateadmission.AdmissionGetResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.True(t, got.EvidenceStatus.Valid)
		})
	}

	t.Run("receipt_revision_rechecked_before_switch", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeProd)
		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "ready-submit", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))
		params := map[string]string{"admission_id": adm.AdmissionID.String()}
		pf := map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": strings.Repeat("a", 64),
		}
		pfBody, err := json.Marshal(pf)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, params, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var preflight privateadmission.PreflightResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preflight))
		pf["preflight_receipt_id"] = preflight.ReceiptID.String()
		beginBody, err := json.Marshal(pf)
		require.NoError(t, err)

		var updated time.Time
		require.NoError(t, f.db.Get(&updated, `SELECT updated_at FROM comments WHERE id = $1`, f.readyID))
		_, err = f.db.Exec(`UPDATE comments SET body = body || ' changed', updated_at = updated_at + interval '1 second' WHERE id = $1`, f.readyID)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, params, nil)
		require.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
		require.Equal(t, privateadmission.CodeAdmissionRevoked, errCodeOf(t, rec))
		rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", string(beginBody), "ready-begin", f.installer, params, nil)
		require.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
		var count int
		require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id = $1`, adm.AdmissionID))
		require.Zero(t, count, "changed receipt must deny before switch/metadata mutation")
		_, err = f.db.Exec(`UPDATE comments SET body = 'runner-private-admission-api-ready', updated_at = $2 WHERE id = $1`, f.readyID, updated)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", string(beginBody), "ready-begin", f.installer, params, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM runner_private_admission_operations WHERE admission_id = $1`, adm.AdmissionID))
		require.Equal(t, 1, count)
		var op privateadmission.BeginOperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &op))
		opParams := map[string]string{"admission_id": adm.AdmissionID.String(), "operation_id": op.OperationID.String()}
		f.setControllerReport("0.2.170", f.now())
		anchor := strings.Repeat("a", 64)
		installArt, _ := f.uploadReceiptArtifact(f.installer, "install", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchor, "0.2.170", f.srcSHA, f.now(), nil)
		reconcileBody, err := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": op.MetadataRevision,
			"observed_runtime":              map[string]any{"version": "0.2.170", "source_commit": f.srcSHA},
			"installer_receipt_artifact_id": installArt.String(),
		})
		require.NoError(t, err)
		_, err = f.db.Exec(`UPDATE comments SET body = body || ' changed', updated_at = updated_at + interval '1 second' WHERE id = $1`, f.readyID)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", string(reconcileBody), "ready-reconcile", f.installer, opParams, nil)
		require.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
		_, err = f.db.Exec(`UPDATE comments SET body = 'runner-private-admission-api-ready', updated_at = $2 WHERE id = $1`, f.readyID, updated)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Reconcile, http.MethodPost, "/", string(reconcileBody), "ready-reconcile", f.installer, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var installed privateadmission.OperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &installed))
		require.Equal(t, privateadmission.OperationStateInstalled, installed.State)

		// Finish the real operation via rollback; fixtures share instance metadata.
		f.setControllerReport("0.2.166", f.now())
		rollbackArt, _ := f.uploadReceiptArtifact(f.recovery, "rollback", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchor, "0.2.166", f.baseSHA, f.now(), nil)
		rollbackBody, err := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_metadata_revision":   installed.MetadataRevision,
			"observed_runtime":             map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_receipt_artifact_id": rollbackArt.String(),
		})
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", string(rollbackBody), "ready-rollback", f.recovery, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestRunnerPrivateAdmission_ReviewRegressions(t *testing.T) {
	t.Run("RetentionRaceSerialized_SubmitWins", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		artRepo := postgres.NewArtifactRepo(f.db)
		artSvc := service.NewArtifactService(artRepo, f.store, nil)

		readEntered := make(chan struct{})
		releaseRead := make(chan struct{})
		var once sync.Once
		f.store.mu.Lock()
		f.store.onRead = func(key string) {
			if key == f.archKey {
				once.Do(func() {
					close(readEntered)
					<-releaseRead
				})
			}
		}
		f.store.mu.Unlock()

		var submitRec *httptest.ResponseRecorder
		var delErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			submitRec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "race-submit-wins", f.issuer, nil, nil)
		}()

		<-readEntered
		delDone := make(chan struct{})
		go func() {
			defer close(delDone)
			delErr = artSvc.Delete(context.Background(), f.archID)
		}()
		// Give Delete time to reach the row lock and block on Submit's FOR KEY SHARE.
		time.Sleep(80 * time.Millisecond)
		select {
		case <-delDone:
			t.Fatalf("artifact Delete completed before Submit committed; retention serialization broken (err=%v)", delErr)
		default:
		}
		close(releaseRead)
		wg.Wait()
		<-delDone

		require.Equal(t, http.StatusCreated, submitRec.Code, submitRec.Body.String())
		require.Error(t, delErr, "Delete must fail with 409 Conflict once Submit commits")
		// Bytes MUST still exist in object storage!
		_, readErr := f.store.ReadArtifactBytes(context.Background(), f.archKey, privateadmission.MaxArchiveBytes)
		require.NoError(t, readErr, "protected archive bytes must never be deleted")
	})

	t.Run("RetentionRaceSerialized_DeleteWins", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		artRepo := postgres.NewArtifactRepo(f.db)
		artSvc := service.NewArtifactService(artRepo, f.store, nil)

		delEntered := make(chan struct{})
		releaseDel := make(chan struct{})
		var once sync.Once
		f.store.mu.Lock()
		f.store.onDelete = func(key string) {
			if key == f.archKey {
				once.Do(func() {
					close(delEntered)
					<-releaseDel
				})
			}
		}
		f.store.mu.Unlock()

		var delErr error
		var submitRec *httptest.ResponseRecorder
		delDone := make(chan struct{})
		go func() {
			defer close(delDone)
			delErr = artSvc.Delete(context.Background(), f.archID)
		}()

		<-delEntered
		submitDone := make(chan struct{})
		go func() {
			defer close(submitDone)
			submitRec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "race-delete-wins", f.issuer, nil, nil)
		}()
		// Give Submit time to reach artifacts FOR KEY SHARE and block on Delete's tx.
		time.Sleep(80 * time.Millisecond)
		select {
		case <-submitDone:
			t.Fatalf("Submit completed while Delete held row lock; code=%d body=%s", submitRec.Code, submitRec.Body.String())
		default:
		}
		close(releaseDel)
		<-delDone
		<-submitDone

		require.NoError(t, delErr)
		require.Equal(t, http.StatusConflict, submitRec.Code, submitRec.Body.String())
		require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, submitRec))
		var admCount int
		require.NoError(t, f.db.Get(&admCount, `SELECT count(*) FROM runner_private_admissions WHERE workspace_id = $1`, f.wsID))
		require.Equal(t, 0, admCount, "no admission may exist for a deleted artifact")
	})

	t.Run("ConcurrentExpirySingleTransition", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-conc-exp", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))

		anchorSHA := strings.Repeat("e", 64)
		pfBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA,
		})
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var pf privateadmission.PreflightResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pf))

		beginBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA, "preflight_receipt_id": pf.ReceiptID.String(),
		})
		rec = f.call(f.handler, f.handler.BeginOperation, http.MethodPost, "/", string(beginBody), "begin-conc-exp", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var op privateadmission.BeginOperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &op))

		// Advance past the 600s reconcile deadline and fire concurrent GET operation + GET admission calls.
		f.advance(privateadmission.ReconcileWindow + 5*time.Second)
		opParams := map[string]string{"admission_id": adm.AdmissionID.String(), "operation_id": op.OperationID.String()}
		admParams := map[string]string{"admission_id": adm.AdmissionID.String()}

		const workers = 6
		start := make(chan struct{})
		opResps := make([]privateadmission.OperationResponse, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if idx%2 == 0 {
					r := f.call(f.handler, f.handler.GetOperation, http.MethodGet, "/", "", "", f.recovery, opParams, nil)
					require.Equal(t, http.StatusOK, r.Code, r.Body.String())
					require.NoError(t, json.Unmarshal(r.Body.Bytes(), &opResps[idx]))
				} else {
					r := f.call(f.handler, f.handler.GetAdmission, http.MethodGet, "/", "", "", f.recovery, admParams, nil)
					require.Equal(t, http.StatusOK, r.Code, r.Body.String())
					var ag privateadmission.AdmissionGetResponse
					require.NoError(t, json.Unmarshal(r.Body.Bytes(), &ag))
					require.Len(t, ag.Operations, 1)
					opResps[idx] = privateadmission.OperationResponse{
						State:            ag.Operations[0].State,
						MetadataRevision: ag.Operations[0].MetadataRevision,
					}
					require.Equal(t, ag.CurrentMetadata.Revision, ag.Operations[0].MetadataRevision)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		for i := 0; i < workers; i++ {
			require.Equal(t, privateadmission.OperationStateRecoveryRequired, opResps[i].State)
			require.Equal(t, int64(3), opResps[i].MetadataRevision)
		}
		var expiredReceipts int
		require.NoError(t, f.db.Get(&expiredReceipts,
			`SELECT count(*) FROM runner_private_admission_receipts WHERE operation_id = $1 AND action = 'deadline_expired'`, op.OperationID))
		require.Equal(t, 1, expiredReceipts, "concurrent GET expiry must emit exactly one deadline_expired receipt")

		var installedRev, opRev int64
		require.NoError(t, f.db.Get(&installedRev, `SELECT metadata_revision FROM installed_extensions WHERE extension_id = $1`, domain.RunnerExtensionID))
		require.NoError(t, f.db.Get(&opRev, `SELECT metadata_revision FROM runner_private_admission_operations WHERE id = $1`, op.OperationID))
		require.Equal(t, int64(3), installedRev)
		require.Equal(t, installedRev, opRev)

		// Rollback CAS with revision=3 must succeed cleanly.
		f.setControllerReport("0.2.166", f.now())
		rbArt, _ := f.uploadReceiptArtifact(f.recovery, "rollback", adm.AdmissionID, adm.AdmissionSHA256, op.OperationID, anchorSHA, "0.2.166", f.baseSHA, f.now(), nil)
		rbBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_metadata_revision":   opRev,
			"observed_runtime":             map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_receipt_artifact_id": rbArt.String(),
		})
		rec = f.call(f.handler, f.handler.Rollback, http.MethodPost, "/", string(rbBody), "rb-conc-exp", f.recovery, opParams, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rbResp privateadmission.OperationResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rbResp))
		require.Equal(t, privateadmission.OperationStateRolledBack, rbResp.State)
		require.True(t, rbResp.BaselineRestored)
	})

	t.Run("RepoBaselineRejectedAndRepoMutationsGuarded", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)
		// 1. Unsupported source=repo baseline is rejected at Submit.
		_, err := f.db.Exec(`UPDATE installed_extensions SET source = 'repo', repo_url = 'https://git.example.invalid/entire-vc/evc-mesh-runner', repo_ref = 'main' WHERE extension_id = $1`, domain.RunnerExtensionID)
		require.NoError(t, err)
		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-repo-base", f.issuer, nil, nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

		// 2. Restore catalog baseline -> Submit succeeds; switching row to repo before Preflight/Begin still fails closed.
		_, err = f.db.Exec(`UPDATE installed_extensions SET source = 'catalog', repo_url = '', repo_ref = '' WHERE extension_id = $1`, domain.RunnerExtensionID)
		require.NoError(t, err)
		rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-cat-base", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		var adm privateadmission.AdmissionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &adm))

		_, err = f.db.Exec(`UPDATE installed_extensions SET source = 'repo', repo_url = 'https://git.example.invalid/entire-vc/evc-mesh-runner', repo_ref = 'main' WHERE extension_id = $1`, domain.RunnerExtensionID)
		require.NoError(t, err)
		anchorSHA := strings.Repeat("b", 64)
		pfBody, _ := json.Marshal(map[string]any{
			"schema_version": 1, "expected_admission_sha256": adm.AdmissionSHA256,
			"expected_admission_revision": 1, "expected_metadata_revision": 1,
			"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": f.baseSHA},
			"rollback_anchor_sha256": anchorSHA,
		})
		rec = f.call(f.handler, f.handler.Preflight, http.MethodPost, "/", string(pfBody), "", f.installer, map[string]string{"admission_id": adm.AdmissionID.String()}, nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

		// 3. Defense-in-depth: even if a source=repo row carries a private pin, every repo mutation & move-to-catalog path refuses with 409.
		_, err = f.db.Exec(`UPDATE installed_extensions SET private_pending = true, previous_version = '0.2.165', previous_manifest = manifest WHERE extension_id = $1`, domain.RunnerExtensionID)
		require.NoError(t, err)
		repoExt := postgres.NewRepoExtensionRepo(f.db)
		instExt := postgres.NewInstalledExtensionRepo(f.db)
		cur, err := instExt.Get(context.Background(), domain.RunnerExtensionID)
		require.NoError(t, err)
		require.True(t, cur.HasPrivateAdmissionPin())

		nextExt := &domain.InstalledExtension{
			ExtensionID: domain.RunnerExtensionID,
			RepoURL:     "https://git.example.invalid/entire-vc/evc-mesh-runner",
			RepoRef:     "v0.2.199",
			CommitSHA:   strings.Repeat("9", 40),
			Version:     "0.2.199",
			Manifest:    paRunnerManifest("0.2.199"),
			TrustLevel:  domain.ExtensionTrustLevel("official"),
		}
		guard := domain.ExtensionStateGuard{Source: domain.ExtensionSourceRepo, Version: "0.2.166", CommitSHA: f.baseSHA}
		require.Error(t, repoExt.Repin(context.Background(), nextExt, guard, domain.RepoTokenKeep, "", nil))
		require.Error(t, repoExt.ApplyUpdate(context.Background(), domain.RunnerExtensionID, "0.2.199", "v0.2.199", nextExt.CommitSHA, nextExt.Manifest))
		require.Error(t, repoExt.SetPending(context.Background(), domain.RunnerExtensionID, "0.2.199", "v0.2.199", nextExt.CommitSHA, nextExt.Manifest))
		require.Error(t, repoExt.Rollback(context.Background(), domain.RunnerExtensionID))
		require.Error(t, instExt.MoveRepoToCatalog(context.Background(), nextExt, guard, nil))

		after, err := instExt.Get(context.Background(), domain.RunnerExtensionID)
		require.NoError(t, err)
		require.Equal(t, "0.2.166", after.Version)
		require.Equal(t, f.baseSHA, after.CommitSHA)

		// Positive control: unpinned repo row can be repinned normally.
		_, err = f.db.Exec(`UPDATE installed_extensions SET private_pending = false, private_provenance = NULL, private_operation_id = NULL WHERE extension_id = $1`, domain.RunnerExtensionID)
		require.NoError(t, err)
		require.NoError(t, repoExt.Repin(context.Background(), nextExt, guard, domain.RepoTokenKeep, "", nil))
		repinned, err := instExt.Get(context.Background(), domain.RunnerExtensionID)
		require.NoError(t, err)
		require.Equal(t, "0.2.199", repinned.Version)
	})

	t.Run("AuthorizationSubstringAndPolicySubjectPins", func(t *testing.T) {
		f := newPAFixture(t, privateadmission.PolicyModeTest)

		// 1. Authorization comment with substring-only pins (0.2.1700, ctrl-other, instance-other) MUST be rejected.
		spoofBody := fmt.Sprintf("PRIVATE_BOOTSTRAP_TEST: GO\nversion=0.2.1700 source=%s archive=%s controller=%s-other instance=mesh-safe-test-other",
			f.srcSHA, f.archSHA, f.ctrlRef)
		_, err := f.db.Exec(`UPDATE comments SET body = $2 WHERE id = $1`, f.goCommID, spoofBody)
		require.NoError(t, err)
		rec := f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-spoof-go", f.issuer, nil, nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

		// Restore exact GO comment -> positive control.
		exactBody := fmt.Sprintf("PRIVATE_BOOTSTRAP_TEST: GO\nversion=0.2.170 source=%s archive=%s controller=%s instance=mesh-safe-test",
			f.srcSHA, f.archSHA, f.ctrlRef)
		_, err = f.db.Exec(`UPDATE comments SET body = $2 WHERE id = $1`, f.goCommID, exactBody)
		require.NoError(t, err)

		// 2. Policy subject pins reject an unauthorized release version even from the configured issuer.
		wrongRel := f.submitPayload(func(m map[string]any) {
			m["release"].(map[string]any)["version"] = "0.2.171"
		})
		rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", wrongRel, "sub-wrong-rel", f.issuer, nil, nil)
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		require.Equal(t, privateadmission.CodePinMismatch, errCodeOf(t, rec))

		// Positive control: exact policy-pinned subject with exact GO comment succeeds.
		rec = f.call(f.handler, f.handler.Submit, http.MethodPost, "/", f.submitPayload(nil), "sub-exact-ok", f.issuer, nil, nil)
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})
}
