package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// Install, update and rollback judge a release by Spark's exact receipt for
// that one release, never by the extension page (GET /mesh-extensions/{id}),
// whose release history grows without bound. On 2026-11-25 the agent-runner
// page reached 4 239 853 bytes (49 releases) and every update answered 502
// "Spark response is too large".

// oversizeDetail pads Spark's detail answer past maxDetailBytes with 49
// filler releases, each carrying a duplicated README snapshot in its checks,
// as the live page did. The listed releases keep their installable records.
func oversizeDetail(t *testing.T, f *installFixture) {
	t.Helper()
	rels, _ := f.detail["releases"].([]any)
	filler := strings.Repeat("r", 90_000)
	for i := 1; i <= 49; i++ {
		rels = append(rels, map[string]any{"version": fmt.Sprintf("0.0.%d", 100+i), "installable": true,
			"checks": map[string]any{"readme_snapshot": filler}})
	}
	f.detail["releases"] = rels
	b, err := json.Marshal(f.detail)
	require.NoError(t, err)
	require.Greater(t, len(b), maxDetailBytes, "the stub page must exceed the old 4 MiB ceiling")
}

func codeAndStatus(t *testing.T, err error) (code string, status int) {
	t.Helper()
	var ae *apierror.Error
	require.ErrorAs(t, err, &ae)
	return ae.ErrorCode, ae.StatusCode()
}

// installedForUpdate is the fixture's extension installed at 0.0.9 with the
// catalogue's 0.1.0 as its update; Spark offers both.
func installedForUpdate(t *testing.T) *installFixture {
	t.Helper()
	f := newInstallFixture(t, nil)
	f.installedAt("0.0.9", true)
	f.store.rows[f.id()].ArtifactSHA256, f.store.rows[f.id()].TrustLevel = "a-digest", "verified"
	f.detail["releases"] = []any{
		map[string]any{"version": "0.1.0", "installable": true},
		map[string]any{"version": "0.0.9", "installable": true},
	}
	return f
}

func TestOversizeDetail_InstallUsesReceipt(t *testing.T) {
	f := newInstallFixture(t, nil)
	oversizeDetail(t, f)
	row, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	require.NoError(t, err)
	assert.Equal(t, "0.1.0", row.Version)
	assert.Equal(t, 0, f.hit("detail"), "install must not read the extension page")
	assert.Equal(t, 1, f.hit("receipt"))
}

func TestOversizeDetail_UpdateAndRollbackUseReceipt(t *testing.T) {
	f := installedForUpdate(t)
	oversizeDetail(t, f)
	ctx := context.Background()

	res, err := f.inst.Update(ctx, nil, f.id(), "")
	require.NoError(t, err)
	require.Equal(t, repoinstall.OutcomeUpdated, res.Outcome)
	assert.Equal(t, "0.1.0", f.store.rows[f.id()].Version)

	list, err := f.inst.Updates(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.True(t, list[0].CanRollback, "can_rollback is judged by the receipt too")

	got, err := f.inst.Rollback(ctx, nil, f.id())
	require.NoError(t, err)
	assert.Equal(t, "0.0.9", got.Version)
	assert.Equal(t, "0.0.9", f.store.rows[f.id()].Version, "the rollback is stored")
	assert.Equal(t, 0, f.hit("detail"), "update and rollback must not read the extension page")
}

// Spark's 404 for the selection (missing, not installable, yanked, blocked or
// not public) keeps the refusal each path gave when the page did not list the
// release as installable.
func TestReceipt404_KeepsTheOldRefusals(t *testing.T) {
	ctx := context.Background()

	f := newInstallFixture(t, nil)
	f.receiptStatus["0.1.0"] = http.StatusNotFound
	_, err := f.inst.Install(ctx, uuid.New(), f.id())
	code, status := codeAndStatus(t, err)
	assert.Equal(t, repoinstall.CodeManifestInvalid, code)
	assert.Equal(t, http.StatusUnprocessableEntity, status)
	assert.Empty(t, f.store.rows, "nothing installed")
	assert.Equal(t, 0, f.hit("artifact"))

	f = installedForUpdate(t)
	f.receiptStatus["0.1.0"] = http.StatusNotFound
	_, err = f.inst.Update(ctx, nil, f.id(), "")
	code, status = codeAndStatus(t, err)
	assert.Equal(t, repoinstall.CodeManifestInvalid, code)
	assert.Equal(t, http.StatusUnprocessableEntity, status)
	assert.Equal(t, "0.0.9", f.store.rows[f.id()].Version, "nothing updated")

	f = installedForUpdate(t)
	_, err = f.inst.Update(ctx, nil, f.id(), "")
	require.NoError(t, err)
	f.receiptStatus["0.0.9"] = http.StatusNotFound
	_, err = f.inst.Rollback(ctx, nil, f.id())
	code, status = codeAndStatus(t, err)
	assert.Equal(t, CodeReleaseRevoked, code)
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, "0.1.0", f.store.rows[f.id()].Version, "nothing rolled back")
}

// Any other receipt failure fails closed with 502: the check is never skipped.
func TestReceipt5xx_FailsClosed(t *testing.T) {
	ctx := context.Background()

	f := newInstallFixture(t, nil)
	f.receiptStatus["0.1.0"] = http.StatusBadGateway
	_, err := f.inst.Install(ctx, uuid.New(), f.id())
	code, status := codeAndStatus(t, err)
	assert.Equal(t, CodeSparkDown, code)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Empty(t, f.store.rows)

	f = installedForUpdate(t)
	f.receiptStatus["0.1.0"] = http.StatusServiceUnavailable
	_, err = f.inst.Update(ctx, nil, f.id(), "")
	code, status = codeAndStatus(t, err)
	assert.Equal(t, CodeSparkDown, code)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Equal(t, "0.0.9", f.store.rows[f.id()].Version)

	f = installedForUpdate(t)
	_, err = f.inst.Update(ctx, nil, f.id(), "")
	require.NoError(t, err)
	f.receiptStatus["0.0.9"] = http.StatusInternalServerError
	_, err = f.inst.Rollback(ctx, nil, f.id())
	code, status = codeAndStatus(t, err)
	assert.Equal(t, CodeSparkDown, code)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Equal(t, "0.1.0", f.store.rows[f.id()].Version)
	list, err := f.inst.Updates(ctx)
	require.NoError(t, err)
	assert.False(t, list[0].CanRollback, "a rollback Spark cannot confirm is not offered")
}

// A receipt signed by another key, or one that binds a different commit than
// the signed default catalogue, installs nothing.
func TestReceipt_UnverifiedOrDisagreeingInstallsNothing(t *testing.T) {
	ctx := context.Background()

	f := newInstallFixture(t, nil)
	_, f.priv = keypair(t)
	_, err := f.inst.Install(ctx, uuid.New(), f.id())
	code, status := codeAndStatus(t, err)
	assert.Equal(t, CodeReceiptInvalid, code)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Empty(t, f.store.rows)

	f = newInstallFixture(t, nil)
	f.receiptMutate = func(e *Entry) { e.Latest.CommitSHA, e.Releases[0].CommitSHA = "other", "other" }
	_, err = f.inst.Install(ctx, uuid.New(), f.id())
	code, status = codeAndStatus(t, err)
	assert.Equal(t, repoinstall.CodeManifestInvalid, code)
	assert.Equal(t, http.StatusUnprocessableEntity, status)
	assert.Empty(t, f.store.rows)
	assert.Equal(t, 0, f.hit("artifact"))
}

// Spark's exact receipt takes only x.y.z; a catalogue latest outside it has no
// receipt and is refused as not installable, without asking Spark.
func TestReceipt_NonExactVersionIsNotInstallable(t *testing.T) {
	f := newInstallFixture(t, func(e *Entry, _ *Catalog) { e.Latest.Version = "0.1.0-beta.1" })
	_, err := f.inst.Install(context.Background(), uuid.New(), f.id())
	code, status := codeAndStatus(t, err)
	assert.Equal(t, repoinstall.CodeManifestInvalid, code)
	assert.Equal(t, http.StatusUnprocessableEntity, status)
	assert.Equal(t, 0, f.hit("receipt"))
	assert.Empty(t, f.store.rows)
}

// The display card (Client.Detail) reads up to maxBodyBytes and says so when
// Spark sends more, instead of parsing a silently cut body.
func TestClientDetail_OversizeBodyIsAnExplicitError(t *testing.T) {
	big := `{"id":"x","readme":"` + strings.Repeat("r", maxBodyBytes) + `","releases":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(big)) }))
	t.Cleanup(srv.Close)
	_, err := NewClient(func() string { return srv.URL }, nil).Detail(context.Background(), "x")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too large")

	// Positive control: a body at the limit still parses.
	fit := `{"id":"x","readme":"` + strings.Repeat("r", maxBodyBytes-40) + `","releases":[]}`
	require.LessOrEqual(t, len(fit), maxBodyBytes)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(fit)) }))
	t.Cleanup(srv2.Close)
	card, err := NewClient(func() string { return srv2.URL }, nil).Detail(context.Background(), "x")
	require.NoError(t, err)
	assert.Equal(t, "x", card.ID)
}
