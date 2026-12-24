package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

type installMem struct {
	rows    map[string]*domain.InstalledExtension
	snaps   map[string]*domain.CatalogSnapshot
	skipped string
	// moves are the journal entries MoveRepoToCatalog wrote; tokens the
	// repository tokens it holds (deleted by a move).
	moves  []domain.InstanceExtensionJournalEntry
	tokens map[string]string
}

func (m *installMem) Get(_ context.Context, id string) (*domain.InstalledExtension, error) {
	return m.rows[id], nil
}

func (m *installMem) List(context.Context) ([]domain.InstalledExtension, error) {
	var out []domain.InstalledExtension
	for _, r := range m.rows {
		out = append(out, *r)
	}
	return out, nil
}

func (m *installMem) UpdateCatalog(_ context.Context, e *domain.InstalledExtension, g domain.CatalogUpdateGuard) error {
	r := m.rows[e.ExtensionID]
	if r.Version != g.FromVersion || r.CommitSHA != g.FromCommitSHA || (g.Auto && m.skipped != "" && m.skipped == e.CommitSHA) {
		return apierror.Conflict("the extension changed while the update was prepared")
	}
	snap := domain.CatalogSnapshot{Version: r.Version, Manifest: r.Manifest, CommitSHA: r.CommitSHA, ArtifactSHA256: r.ArtifactSHA256,
		TrustLevel: string(r.TrustLevel), Source: string(r.Source), CatalogScope: scopeName(r.CatalogScope), SupersededVersion: e.Version, SupersededCommit: e.CommitSHA}
	snap.Seal()
	if m.snaps == nil {
		m.snaps = map[string]*domain.CatalogSnapshot{}
	}
	m.snaps[e.ExtensionID] = &snap
	r.PreviousVersion = r.Version
	r.Version, r.Manifest, r.CommitSHA, r.ArtifactSHA256, r.TrustLevel = e.Version, e.Manifest, e.CommitSHA, e.ArtifactSHA256, e.TrustLevel
	r.CatalogScope = scopeName(e.CatalogScope)
	m.skipped = ""
	return nil
}

func (m *installMem) GetCatalogSnapshot(_ context.Context, id string) (*domain.CatalogSnapshot, error) {
	return m.snaps[id], nil
}

func (m *installMem) SkippedCommit(context.Context, string) (string, error) { return m.skipped, nil }

func (m *installMem) RollbackCatalog(_ context.Context, id string, g domain.CatalogRollbackGuard, s domain.CatalogSnapshot, j *domain.InstanceExtensionJournalEntry) error {
	r, cur := m.rows[id], m.snaps[id]
	if r == nil || cur == nil || r.Blocked || r.Version != g.Version || r.CommitSHA != g.CommitSHA || cur.Digest != g.SnapshotDigest {
		return apierror.Conflict("the extension changed or has nothing to roll back to")
	}
	m.skipped = r.CommitSHA
	r.Version, r.Manifest, r.CommitSHA, r.ArtifactSHA256, r.TrustLevel = s.Version, s.Manifest, s.CommitSHA, s.ArtifactSHA256, domain.ExtensionTrustLevel(s.TrustLevel)
	r.CatalogScope = scopeName(s.CatalogScope)
	r.PreviousVersion = ""
	delete(m.snaps, id)
	return nil
}

func (m *installMem) InsertCatalog(_ context.Context, e *domain.InstalledExtension) error {
	cp := *e
	cp.CatalogScope = scopeName(e.CatalogScope)
	m.rows[e.ExtensionID] = &cp
	return nil
}

// SetBlocked mirrors the postgres write the enforcer and the exact update use.
func (m *installMem) SetBlocked(_ context.Context, id string, blocked bool, reason string) (bool, error) {
	r := m.rows[id]
	if r == nil || r.Source == domain.ExtensionSourceBuiltin || (r.Blocked == blocked && r.BlockedReason == reason) {
		return false, nil
	}
	if !blocked {
		reason = ""
	}
	r.Blocked, r.BlockedReason = blocked, reason
	return true, nil
}

type installFixture struct {
	t        *testing.T
	inst     *Installer
	store    *installMem
	artifact []byte
	pings    int32
	journal  *memJournal
	changes  int
	manifest []byte
	detail   map[string]any

	// Spark's exact-receipt route on the catalog client's base URL. A release
	// is offered (200, signed with priv) while detail lists it installable and
	// not yanked, as Spark answers both from the same release record; the
	// receipt carries the commit and digest the default catalogue (or, for an
	// older release, the stored rollback snapshot) holds for it.
	priv ed25519.PrivateKey
	// receiptStatus forces Spark's answer for a version (e.g. 502).
	receiptStatus map[string]int
	// receiptMutate, when set, edits the entry a served receipt binds.
	receiptMutate func(e *Entry)
	hitMu         sync.Mutex
	hits          map[string]int
}

func (f *installFixture) hit(k string) int {
	f.hitMu.Lock()
	defer f.hitMu.Unlock()
	return f.hits[k]
}

func (f *installFixture) count(k string) {
	f.hitMu.Lock()
	f.hits[k]++
	f.hitMu.Unlock()
}

// offered is the release Spark's exact receipt binds for id@version, or false
// when Spark answers 404 (not listed, not installable or yanked).
func (f *installFixture) offered(id, version string) (Entry, bool) {
	cat := f.inst.Catalog.current
	if cat == nil || len(cat.Extensions) == 0 || cat.Extensions[0].ID != id {
		return Entry{}, false
	}
	listed := false
	rels, _ := f.detail["releases"].([]any)
	for _, r := range rels {
		m, _ := r.(map[string]any)
		inst, _ := m["installable"].(bool)
		yanked, _ := m["yanked"].(bool)
		if m["version"] == version && inst && !yanked {
			listed = true
		}
	}
	if !listed {
		return Entry{}, false
	}
	e := cat.Extensions[0]
	for _, r := range append([]Release{e.Latest}, e.Releases...) {
		if r.Version == version {
			e.Latest, e.Releases = r, []Release{r}
			return e, true
		}
	}
	if snap := f.store.snaps[id]; snap != nil && snap.Version == version {
		d := snap.ArtifactSHA256
		r := Release{Version: version, MeshAPI: e.Latest.MeshAPI, CommitSHA: snap.CommitSHA, ArtifactSHA256: &d}
		e.Latest, e.Releases = r, []Release{r}
		return e, true
	}
	return Entry{}, false
}

// serveReceipt is Spark's catalog.json?scope=scoped&slug=&version=&mesh_api=.
func (f *installFixture) serveReceipt(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("scope") != ScopeScoped {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.count("receipt")
	id, v := q.Get("slug"), q.Get("version")
	if st := f.receiptStatus[v]; st != 0 {
		w.WriteHeader(st)
		return
	}
	e, ok := f.offered(id, v)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if f.receiptMutate != nil {
		f.receiptMutate(&e)
	}
	body, err := json.Marshal(Catalog{Schema: 1, GeneratedAt: "2026-11-25T00:00:00Z", Extensions: []Entry{e}, Blocklist: []Block{},
		Selection: &Selection{Scope: ScopeScoped, Slug: id, Version: v}})
	require.NoError(f.t, err)
	w.Header().Set(SignatureHeader, sign(f.priv, string(body)))
	w.Header().Set("ETag", ETagOf(body))
	_, _ = w.Write(body)
}

func newInstallFixture(t *testing.T, mutate func(e *Entry, cat *Catalog)) *installFixture {
	t.Helper()
	return newInstallFixtureAs(t, "", mutate)
}

// newInstallFixtureAs is newInstallFixture for an extension of the given id
// ("" keeps the testdata one).
func newInstallFixtureAs(t *testing.T, extID string, mutate func(e *Entry, cat *Catalog)) *installFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/mesh-ext-hello.json")
	require.NoError(t, err)
	var mf map[string]any
	require.NoError(t, json.Unmarshal(raw, &mf))
	if extID != "" {
		mf["id"] = extID
		raw, err = json.Marshal(mf)
		require.NoError(t, err)
	}
	id, ver := mf["id"].(string), mf["version"].(string)

	f := &installFixture{t: t, artifact: tarGz(t, map[string][]byte{"mesh-extension.json": raw, "README.md": []byte("x")}), store: &installMem{rows: map[string]*domain.InstalledExtension{}}, journal: &memJournal{},
		receiptStatus: map[string]int{}, hits: map[string]int{}}
	pub, priv := keypair(t)
	f.priv = priv
	sum := sha256.Sum256(f.artifact)
	digest := hex.EncodeToString(sum[:])
	detail := map[string]any{"id": id, "releases": []any{map[string]any{"version": ver, "manifest": mf, "installable": true, "status": "published", "yanked": false}}}

	f.detail = detail
	// mock: external boundary — Spark's public HTTP API.
	mux := http.NewServeMux()
	mux.HandleFunc(catalogPath, f.serveReceipt)
	mux.HandleFunc("/api/v1/mesh-extensions/"+id, func(w http.ResponseWriter, _ *http.Request) {
		f.count("detail")
		_ = json.NewEncoder(w).Encode(f.detail)
	})
	mux.HandleFunc("/api/v1/mesh-extensions/"+id+"/releases/"+ver+"/artifact", func(w http.ResponseWriter, _ *http.Request) {
		f.count("artifact")
		_, _ = w.Write(f.artifact)
	})
	mux.HandleFunc("/api/v1/mesh-extensions/"+id+"/installs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			atomic.AddInt32(&f.pings, 1)
		}
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	caps, err := json.Marshal(mf["capabilities"])
	require.NoError(t, err)
	e := Entry{ID: id, Name: "Hello", Runtime: "external", Trust: "verified",
		Latest: Release{Version: ver, MeshAPI: ">=1 <3", CommitSHA: "abc123", ArtifactSHA256: &digest, Capabilities: caps}}
	f.manifest = raw
	cat := &Catalog{Schema: 1, Extensions: []Entry{e}}
	if mutate != nil {
		mutate(&cat.Extensions[0], cat)
	}
	key := base64Key(pub)
	c := NewClient(func() string { return srv.URL }, func() string { return key })
	c.current = cat
	f.inst = &Installer{Catalog: c, SparkURL: func() string { return srv.URL }, Store: f.store, Journal: f.journal,
		OnChange: func(context.Context) { f.changes++ }}
	return f
}

func (f *installFixture) id() string { return f.inst.Catalog.current.Extensions[0].ID }

func TestInstall_FromCatalog(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.inst.CounterOn = func() bool { return true }
	row, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	require.NoError(t, err)
	assert.Equal(t, domain.ExtensionSourceCatalog, row.Source)
	assert.Equal(t, domain.ExtensionTrustLevel("verified"), row.TrustLevel)
	assert.Equal(t, "abc123", row.CommitSHA)
	assert.NotEmpty(t, row.ArtifactSHA256)
	assert.Equal(t, 1, f.changes)
	assert.Equal(t, []string{f.id() + ":installed"}, f.journal.actions)
	assert.Eventually(t, func() bool { return atomic.LoadInt32(&f.pings) == 1 }, time.Second, 10*time.Millisecond, "anonymous install ping")
}

func TestInstall_CounterDefaultsOffAndOptsInViaEnv(t *testing.T) {
	t.Run("default nil CounterOn stays off", func(t *testing.T) {
		t.Setenv("MESH_EXTENSION_INSTALL_COUNTER", "")
		f := newInstallFixture(t, nil)
		_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
		require.NoError(t, err)
		time.Sleep(100 * time.Millisecond)
		assert.Zero(t, atomic.LoadInt32(&f.pings))
	})
	t.Run("env opt-in enables counter when CounterOn is nil", func(t *testing.T) {
		t.Setenv("MESH_EXTENSION_INSTALL_COUNTER", "true")
		f := newInstallFixture(t, nil)
		_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
		require.NoError(t, err)
		assert.Eventually(t, func() bool { return atomic.LoadInt32(&f.pings) == 1 }, time.Second, 10*time.Millisecond)
	})
}

// Red control: bytes that do not hash to the signed digest install nothing.
func TestInstall_ArtifactDigestMismatchInstallsNothing(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.artifact = []byte("tampered")
	_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, CodeDigest, ae.ErrorCode)
	assert.Empty(t, f.store.rows)
	assert.Zero(t, f.changes)
}

func TestInstall_Refusals(t *testing.T) {
	cases := map[string]struct {
		mutate func(e *Entry, cat *Catalog)
		code   string
	}{
		"blocked":      {func(e *Entry, c *Catalog) { c.Blocklist = []Block{{ID: e.ID, Reason: "malware"}} }, CodeBlocked},
		"incompatible": {func(e *Entry, _ *Catalog) { e.Latest.MeshAPI = ">=7 <9" }, "extension_incompatible"},
		"no digest":    {func(e *Entry, _ *Catalog) { e.Latest.ArtifactSHA256 = nil }, CodeDigest},
		"builtin":      {func(e *Entry, _ *Catalog) { e.Runtime = "builtin" }, "extension_builtin_runtime"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t, tc.mutate)
			_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
			var ae *apierror.Error
			require.ErrorAs(t, err, &ae)
			assert.Equal(t, tc.code, ae.ErrorCode)
			assert.Empty(t, f.store.rows)
		})
	}
}

func TestInstall_UnknownAndAlreadyInstalled(t *testing.T) {
	f := newInstallFixture(t, nil)
	_, err := f.inst.Install(context.Background(), uuid.New(), "nope")
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, CodeNotInCatalog, ae.ErrorCode)

	f.store.rows[f.id()] = &domain.InstalledExtension{ExtensionID: f.id()}
	_, err = f.inst.Install(context.Background(), uuid.New(), f.id())
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, http.StatusConflict, ae.Code)
}

func TestInstall_CounterSwitchedOff(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.inst.CounterOn = func() bool { return false }
	_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, atomic.LoadInt32(&f.pings))
}

// installedAt puts the fixture's extension in the store at an older version
// whose manifest declares no permissions, so the catalog release adds them.
func (f *installFixture) installedAt(version string, withCaps bool) {
	var mf map[string]any
	require.NoError(f.t, json.Unmarshal(f.manifest, &mf))
	mf["version"] = version
	if !withCaps {
		mf["capabilities"] = map[string]any{"api": []any{}, "events": []any{}, "webhooks_in": []any{}, "ui": []any{}, "secrets": []any{}}
	}
	raw, err := json.Marshal(mf)
	require.NoError(f.t, err)
	f.store.rows[f.id()] = &domain.InstalledExtension{ExtensionID: f.id(), Version: version, Manifest: raw, Source: domain.ExtensionSourceCatalog, CommitSHA: "old",
		ArtifactSHA256: "old-digest"}
}

func TestUpdates_OnCatalogData(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.installedAt("0.0.9", true)
	list, err := f.inst.Updates(context.Background())
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.True(t, list[0].UpdateAvailable)
	assert.Equal(t, "0.1.0", list[0].LatestVersion)
	assert.False(t, list[0].NeedsConsent, "same permissions, no consent")

	// a repo-sourced row is not this tab's business
	f.store.rows["other"] = &domain.InstalledExtension{ExtensionID: "other", Source: domain.ExtensionSourceRepo}
	list, _ = f.inst.Updates(context.Background())
	assert.Len(t, list, 1)
}

func TestUpdates_NothingOfferedWhenYankedBlockedOrNotNewer(t *testing.T) {
	// installed is the version on the instance; the catalog fixture's latest is 0.1.0.
	cases := map[string]struct {
		installed string
		mutate    func(e *Entry, c *Catalog)
	}{
		// a yanked latest is simply absent: the catalog lists an older latest
		"latest is older than installed": {"0.1.0", func(e *Entry, _ *Catalog) { e.Latest.Version = "0.0.5" }},
		"same version":                   {"0.1.0", nil},
		"latest flagged yanked":          {"0.0.9", func(e *Entry, _ *Catalog) { e.Latest.Yanked = true }},
		"no artifact digest":             {"0.0.9", func(e *Entry, _ *Catalog) { e.Latest.ArtifactSHA256 = nil }},
		"blocked":                        {"0.0.9", func(e *Entry, c *Catalog) { c.Blocklist = []Block{{ID: e.ID, Reason: "x"}} }},
		"incompatible":                   {"0.0.9", func(e *Entry, _ *Catalog) { e.Latest.MeshAPI = ">=9" }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newInstallFixture(t, tc.mutate)
			f.installedAt(tc.installed, true)
			list, err := f.inst.Updates(context.Background())
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.False(t, list[0].UpdateAvailable)
			assert.False(t, f.store.rows[f.id()].Blocked, "hiding from Updates never switches an install off")
		})
	}
}

func TestUpdate_AppliesAndKeepsPreviousVersion(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.installedAt("0.0.9", true)
	res, err := f.inst.Update(context.Background(), nil, f.id(), "")
	require.NoError(t, err)
	assert.Equal(t, "updated", string(res.Outcome))
	row := f.store.rows[f.id()]
	assert.Equal(t, "0.1.0", row.Version)
	assert.Equal(t, "0.0.9", row.PreviousVersion)
	assert.Equal(t, "abc123", row.CommitSHA)
	assert.Equal(t, 1, f.changes)

	res, err = f.inst.Update(context.Background(), nil, f.id(), "")
	require.NoError(t, err)
	assert.Equal(t, "up_to_date", string(res.Outcome))
}

func TestUpdate_NewPermissionsNeedConsentOnThatCommit(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.installedAt("0.0.9", false)
	res, err := f.inst.Update(context.Background(), nil, f.id(), "")
	require.NoError(t, err)
	assert.Equal(t, "pending_consent", string(res.Outcome))
	assert.NotEmpty(t, res.NewCapabilities)
	assert.Equal(t, "0.0.9", f.store.rows[f.id()].Version, "nothing moved without consent")

	res, err = f.inst.Update(context.Background(), nil, f.id(), "some-other-commit")
	require.NoError(t, err)
	assert.Equal(t, "pending_consent", string(res.Outcome), "consent for another commit does not count")

	res, err = f.inst.Update(context.Background(), nil, f.id(), "abc123")
	require.NoError(t, err)
	assert.Equal(t, "updated", string(res.Outcome))
}

// Spark's capabilities carry a "network" object next to the permission lists.
// It must not swallow the added permissions: the update still waits for consent.
func TestUpdate_NetworkObjectStillNeedsConsent(t *testing.T) {
	f := newInstallFixture(t, func(e *Entry, _ *Catalog) {
		e.Latest.Capabilities = []byte(`{"api":["ext_token:self_rotate"],"events":[],` +
			`"network":{"allowed_domains":[],"reasoning":"talks only to this Mesh instance"}}`)
	})
	f.installedAt("0.0.9", false)

	list, err := f.inst.Updates(context.Background())
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.True(t, list[0].NeedsConsent)
	assert.Equal(t, []string{"api:ext_token:self_rotate"}, list[0].NewCapabilities)

	res, err := f.inst.Update(context.Background(), nil, f.id(), "")
	require.NoError(t, err)
	assert.Equal(t, "pending_consent", string(res.Outcome))
	assert.Equal(t, "0.0.9", f.store.rows[f.id()].Version, "nothing moved without consent")
}

// Red control: tampered artifact bytes leave the installed version untouched.
func TestUpdate_DigestMismatchChangesNothing(t *testing.T) {
	f := newInstallFixture(t, nil)
	f.installedAt("0.0.9", true)
	f.artifact = []byte("tampered")
	_, err := f.inst.Update(context.Background(), nil, f.id(), "")
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	assert.Equal(t, CodeDigest, ae.ErrorCode)
	assert.Equal(t, "0.0.9", f.store.rows[f.id()].Version)
	assert.Zero(t, f.changes)
}

func tarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, data := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}))
		_, err := tw.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// The installed manifest is the one inside the digest-verified artifact, not
// whatever Spark's unsigned detail answer carries.
func TestInstall_ManifestComesFromVerifiedArtifact(t *testing.T) {
	f := newInstallFixture(t, nil)
	var mf map[string]any
	require.NoError(t, json.Unmarshal(f.manifest, &mf))
	mf["description"] = "from the artifact"
	inArtifact, err := json.Marshal(mf)
	require.NoError(t, err)
	art := tarGz(t, map[string][]byte{"mesh-extension.json": inArtifact})
	sum := sha256.Sum256(art)
	digest := hex.EncodeToString(sum[:])
	f.artifact = art
	f.inst.Catalog.current.Extensions[0].Latest.ArtifactSHA256 = &digest

	row, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	require.NoError(t, err)
	assert.Contains(t, string(row.Manifest), "from the artifact")
}

func TestInstall_ArtifactWithoutManifestInstallsNothing(t *testing.T) {
	f := newInstallFixture(t, nil)
	art := tarGz(t, map[string][]byte{"README.md": []byte("x")})
	sum := sha256.Sum256(art)
	digest := hex.EncodeToString(sum[:])
	f.artifact = art
	f.inst.Catalog.current.Extensions[0].Latest.ArtifactSHA256 = &digest

	_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	require.Error(t, err)
	assert.Empty(t, f.store.rows)
}

// A digest-verified archive that inflates past the cap before reaching the
// manifest is refused instead of being decompressed without bound.
func TestManifestFromArtifact_BoundsDecompression(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	big := make([]byte, 1<<20)
	for i := 0; i < maxUnpackedBytes>>20+2; i++ {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("pad%d.bin", i), Mode: 0o644, Size: int64(len(big)), Typeflag: tar.TypeReg}))
		_, err := tw.Write(big)
		require.NoError(t, err)
	}
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "mesh-extension.json", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg}))
	_, err := tw.Write([]byte("{}"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())

	_, err = manifestFromArtifact(buf.Bytes())
	require.Error(t, err, "the manifest sits past the unpacked-size cap")
}
