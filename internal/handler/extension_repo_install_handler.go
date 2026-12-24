package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/catalog"
	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// ExtensionRepoInstallHandler serves install from a repository (BRAT mode),
// the Updates tab and rollback. Every route is for the instance administrator.
type ExtensionRepoInstallHandler struct {
	svc     *repoinstall.Service
	admins  InstanceAdminChecker
	catalog CatalogInstaller
	refresh CatalogRefreshFunc
	mover   CatalogMover
}

// CatalogRefreshFunc forces one refresh of the signed catalog cache and returns
// the receipt of the copy it holds afterwards (the last-good one on failure).
type CatalogRefreshFunc func(ctx context.Context) (catalog.Receipt, error)

// WithCatalogRefresh enables POST /extensions/catalog/refresh.
func (h *ExtensionRepoInstallHandler) WithCatalogRefresh(f CatalogRefreshFunc) *ExtensionRepoInstallHandler {
	h.refresh = f
	return h
}

// RefreshCatalog handles POST /extensions/catalog/refresh: re-reads the signed
// catalog now instead of waiting for the hourly tick. It installs nothing.
// A failed refresh answers 502 with the error and the last-good receipt.
func (h *ExtensionRepoInstallHandler) RefreshCatalog(c echo.Context) error {
	if _, denied, err := authorizeInstanceAdmin(c, h.admins); denied {
		return err
	}
	if h.refresh == nil {
		return echo.NewHTTPError(http.StatusNotFound, "catalog is not configured")
	}
	rc, err := h.refresh(c.Request().Context())
	if err != nil {
		out := map[string]any{"refreshed": false, "error": err.Error(), "error_code": apierror.CodeServiceUnavailable}
		if !rc.FetchedAt.IsZero() {
			out["last_good"] = rc
		}
		return c.JSON(http.StatusBadGateway, out)
	}
	return c.JSON(http.StatusOK, map[string]any{"refreshed": true, "receipt": rc})
}

// CatalogInstaller installs an extension from the signed Spark catalog.
type CatalogInstaller interface {
	Install(ctx context.Context, actor uuid.UUID, id string) (*domain.InstalledExtension, error)
	Updates(ctx context.Context) ([]repoinstall.UpdateInfo, error)
	PreviewUpdateTarget(ctx context.Context, id, version, expectedCommitSHA string) (*catalog.SelectedTarget, error)
	Update(ctx context.Context, actor *uuid.UUID, id, consentSHA string) (*repoinstall.UpdateResult, error)
	UpdateTarget(ctx context.Context, actor *uuid.UUID, id, consentSHA, version, expectedCommitSHA string) (*repoinstall.UpdateResult, error)
	AdoptRunner(ctx context.Context, actor *uuid.UUID, req catalog.RunnerAdoption) (*catalog.RunnerAdoptionResult, error)
	// InstallExact and UpdateExact read the release from Spark's exact
	// receipt (scope=scoped); the install is pinned to it.
	InstallExact(ctx context.Context, actor uuid.UUID, id, version string) (*domain.InstalledExtension, error)
	UpdateExact(ctx context.Context, actor *uuid.UUID, id, consentSHA, version, expectedCommitSHA string) (*repoinstall.UpdateResult, error)
	UpdateAll(ctx context.Context, actor *uuid.UUID) ([]repoinstall.UpdateResult, error)
	Rollback(ctx context.Context, actor *uuid.UUID, id string) (*domain.InstalledExtension, error)
}

// isNotFound reports an apierror 404: the id belongs to the other install source.
func isNotFound(err error) bool {
	var ae *apierror.Error
	return errors.As(err, &ae) && ae.Code == http.StatusNotFound
}

// WithCatalogInstall enables {source:"catalog", id} on POST /extensions/install.
func (h *ExtensionRepoInstallHandler) WithCatalogInstall(i CatalogInstaller) *ExtensionRepoInstallHandler {
	h.catalog = i
	return h
}

func NewExtensionRepoInstallHandler(svc *repoinstall.Service, admins InstanceAdminChecker) *ExtensionRepoInstallHandler {
	return &ExtensionRepoInstallHandler{svc: svc, admins: admins}
}

type repoBody struct {
	Source    string `json:"source"`
	ID        string `json:"id"`
	RepoURL   string `json:"repo_url"`
	Ref       string `json:"ref"`
	AuthToken string `json:"auth_token"`
	// Version (catalog only) installs exactly that version from Spark's
	// exact receipt; the install is pinned to it.
	Version string `json:"version"`
}

func (b *repoBody) clean() {
	b.RepoURL, b.Ref, b.AuthToken = strings.TrimSpace(b.RepoURL), strings.TrimSpace(b.Ref), strings.TrimSpace(b.AuthToken)
}

func (h *ExtensionRepoInstallHandler) bindAny(c echo.Context) (repoBody, error) {
	var b repoBody
	if err := c.Bind(&b); err != nil {
		return b, apierror.BadRequest("invalid request body")
	}
	b.clean()
	b.ID, b.Version = strings.TrimSpace(b.ID), strings.TrimSpace(b.Version)
	return b, nil
}

func (h *ExtensionRepoInstallHandler) bind(c echo.Context) (repoBody, error) {
	b, err := h.bindAny(c)
	if err != nil {
		return b, err
	}
	if b.RepoURL == "" {
		return b, apierror.BadRequest("repo_url is required")
	}
	return b, nil
}

// Refs handles POST /extensions/repo/refs: the tags and branches to pick from.
func (h *ExtensionRepoInstallHandler) Refs(c echo.Context) error {
	if _, denied, err := authorizeInstanceAdmin(c, h.admins); denied {
		return err
	}
	b, err := h.bind(c)
	if err != nil {
		return handleError(c, err)
	}
	refs, err := h.svc.ListRefs(c.Request().Context(), b.RepoURL, b.AuthToken)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, refs)
}

// Preview handles POST /extensions/repo/preview: read the manifest, install nothing.
func (h *ExtensionRepoInstallHandler) Preview(c echo.Context) error {
	if _, denied, err := authorizeInstanceAdmin(c, h.admins); denied {
		return err
	}
	b, err := h.bind(c)
	if err != nil {
		return handleError(c, err)
	}
	p, err := h.svc.Preview(c.Request().Context(), b.RepoURL, b.Ref, b.AuthToken)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, p)
}

// Install handles POST /extensions/install {source:"repo", repo_url, ref, auth_token?}.
func (h *ExtensionRepoInstallHandler) Install(c echo.Context) error {
	uid, denied, err := authorizeInstanceAdmin(c, h.admins)
	if denied {
		return err
	}
	b, err := h.bindAny(c)
	if err != nil {
		return handleError(c, err)
	}
	switch b.Source {
	case "catalog":
		return h.installFromCatalog(c, uid, b)
	case "repo":
	default:
		return c.JSON(http.StatusBadRequest, apierror.BadRequest(`source must be "repo" or "catalog"`))
	}
	if b.RepoURL == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("repo_url is required"))
	}
	row, err := h.svc.Install(c.Request().Context(), uid, b.RepoURL, b.Ref, b.AuthToken)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusCreated, map[string]any{
		"extension_id": row.ExtensionID, "version": row.Version, "source": row.Source, "trust_level": row.TrustLevel,
		"warnings": manifestWarnings(row.Manifest),
		"repo_url": row.RepoURL, "repo_ref": row.RepoRef, "commit_sha": row.CommitSHA,
	})
}

// Updates handles GET /extensions/updates.
func (h *ExtensionRepoInstallHandler) Updates(c echo.Context) error {
	if _, denied, err := authorizeInstanceAdmin(c, h.admins); denied {
		return err
	}
	query, err := updateTargetQuery(c.Request().URL.RawQuery)
	if err != nil {
		return handleError(c, apierror.BadRequest("invalid updates query"))
	}
	id, version, sha := query["extension"], query["target_version"], query["expected_target_commit_sha"]
	if len(id)+len(version)+len(sha) > 0 {
		if len(id) != 1 || len(version) != 1 || len(sha) != 1 || strings.TrimSpace(id[0]) == "" {
			return handleError(c, apierror.BadRequest("extension, target_version and expected_target_commit_sha must each be supplied once"))
		}
		if h.catalog == nil {
			return handleError(c, apierror.BadRequest("target selection requires a catalog extension"))
		}
		target, previewErr := h.catalog.PreviewUpdateTarget(c.Request().Context(), id[0], version[0], sha[0])
		if previewErr != nil {
			return handleError(c, previewErr)
		}
		return c.JSON(http.StatusOK, map[string]any{"selected_target": target})
	}
	list, err := h.svc.Updates(c.Request().Context())
	if err != nil {
		return handleError(c, err)
	}
	if h.catalog != nil {
		more, cerr := h.catalog.Updates(c.Request().Context())
		if cerr != nil {
			return handleError(c, cerr)
		}
		list = append(list, more...)
	}
	return c.JSON(http.StatusOK, map[string]any{"updates": list})
}

// Only the exact selection parameters affect this endpoint's query handling.
func updateTargetQuery(rawQuery string) (url.Values, error) {
	var selection []string
	for pair := range strings.SplitSeq(rawQuery, "&") {
		rawKey, _, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			continue
		}
		switch key {
		case "extension", "target_version", "expected_target_commit_sha":
			selection = append(selection, pair)
		}
	}
	return url.ParseQuery(strings.Join(selection, "&"))
}

type updateBody struct {
	// ConsentCommitSHA is the commit whose added permissions the admin accepted.
	ConsentCommitSHA        string          `json:"consent_commit_sha"`
	TargetVersion           json.RawMessage `json:"target_version"`
	ExpectedTargetCommitSHA json.RawMessage `json:"expected_target_commit_sha"`
	// TargetScope "scoped" reads target_version from Spark's exact receipt and
	// keeps (or makes) the install pinned; "" or "default" picks it from the
	// default catalogue and unpins a scoped install.
	TargetScope string `json:"target_scope"`
}

// Update handles POST /extensions/:ext_id/update.
func (h *ExtensionRepoInstallHandler) Update(c echo.Context) error {
	uid, denied, authErr := authorizeInstanceAdmin(c, h.admins)
	if denied {
		return authErr
	}
	var b updateBody
	if err := c.Bind(&b); err != nil {
		return handleError(c, apierror.BadRequest("invalid request body"))
	}
	consent := strings.TrimSpace(b.ConsentCommitSHA)
	if strings.TrimSpace(b.TargetScope) != "" && len(b.TargetVersion) == 0 {
		return handleError(c, apierror.BadRequest("target_scope needs target_version and expected_target_commit_sha"))
	}
	if len(b.TargetVersion) > 0 || len(b.ExpectedTargetCommitSHA) > 0 {
		var version, sha string
		if json.Unmarshal(b.TargetVersion, &version) != nil || json.Unmarshal(b.ExpectedTargetCommitSHA, &sha) != nil || version == "" || sha == "" {
			return handleError(c, apierror.BadRequest("target_version and expected_target_commit_sha must be supplied together as nonempty strings"))
		}
		if h.catalog == nil {
			return handleError(c, apierror.BadRequest("target selection requires a catalog extension"))
		}
		update := h.catalog.UpdateTarget
		switch strings.TrimSpace(b.TargetScope) {
		case "", "default":
		case "scoped":
			update = h.catalog.UpdateExact
		default:
			return handleError(c, apierror.BadRequest(`target_scope must be "default" or "scoped"`))
		}
		res, err := update(c.Request().Context(), &uid, c.Param("ext_id"), consent, version, sha)
		if err != nil {
			return handleError(c, err)
		}
		return c.JSON(http.StatusOK, res)
	}
	res, err := h.svc.Update(c.Request().Context(), &uid, c.Param("ext_id"), consent)
	if err != nil && h.catalog != nil && isNotFound(err) {
		res, err = h.catalog.Update(c.Request().Context(), &uid, c.Param("ext_id"), consent)
	}
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// AdoptRunner handles POST /extensions/agent-runner/adopt.
func (h *ExtensionRepoInstallHandler) AdoptRunner(c echo.Context) error {
	uid, denied, err := authorizeInstanceAdmin(c, h.admins)
	if denied {
		return err
	}
	if h.catalog == nil {
		return handleError(c, apierror.NotFound("catalog adoption"))
	}
	var req catalog.RunnerAdoption
	data, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, 1<<20))
	if err != nil || domain.DecodeRuntimeJSON(data, &req) != nil {
		return handleError(c, apierror.BadRequest("invalid adoption request body"))
	}
	res, err := h.catalog.AdoptRunner(c.Request().Context(), &uid, req)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

// UpdateAll handles POST /extensions/update-all.
func (h *ExtensionRepoInstallHandler) UpdateAll(c echo.Context) error {
	uid, denied, err := authorizeInstanceAdmin(c, h.admins)
	if denied {
		return err
	}
	res, err := h.svc.UpdateAll(c.Request().Context(), &uid)
	if err != nil {
		return handleError(c, err)
	}
	if h.catalog != nil {
		more, cerr := h.catalog.UpdateAll(c.Request().Context(), &uid)
		if cerr != nil {
			return handleError(c, cerr)
		}
		res = append(res, more...)
	}
	return c.JSON(http.StatusOK, map[string]any{"results": res})
}

// Rollback handles POST /extensions/:ext_id/rollback.
func (h *ExtensionRepoInstallHandler) Rollback(c echo.Context) error {
	uid, denied, err := authorizeInstanceAdmin(c, h.admins)
	if denied {
		return err
	}
	row, err := h.svc.Rollback(c.Request().Context(), &uid, c.Param("ext_id"))
	if err != nil && h.catalog != nil && isNotFound(err) {
		row, err = h.catalog.Rollback(c.Request().Context(), &uid, c.Param("ext_id"))
	}
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"extension_id": row.ExtensionID, "version": row.Version, "commit_sha": row.CommitSHA, "repo_ref": row.RepoRef,
		"source": row.Source, "trust_level": row.TrustLevel, "artifact_sha256": row.ArtifactSHA256})
}

func (h *ExtensionRepoInstallHandler) installFromCatalog(c echo.Context, uid uuid.UUID, b repoBody) error {
	if h.catalog == nil {
		return c.JSON(http.StatusNotImplemented, apierror.BadRequest("catalog install is not enabled on this instance"))
	}
	if b.ID == "" {
		return c.JSON(http.StatusBadRequest, apierror.BadRequest("id is required"))
	}
	var row *domain.InstalledExtension
	var err error
	if b.Version != "" {
		row, err = h.catalog.InstallExact(c.Request().Context(), uid, b.ID, b.Version)
	} else {
		row, err = h.catalog.Install(c.Request().Context(), uid, b.ID)
	}
	if err != nil {
		return handleError(c, err)
	}
	scope := "default"
	if row.CatalogScope == "scoped" {
		scope = "scoped"
	}
	return c.JSON(http.StatusCreated, map[string]any{
		"extension_id": row.ExtensionID, "version": row.Version, "source": row.Source, "trust_level": row.TrustLevel,
		"warnings":   manifestWarnings(row.Manifest),
		"commit_sha": row.CommitSHA, "artifact_sha256": row.ArtifactSHA256, "catalog_scope": scope,
	})
}

func manifestWarnings(raw json.RawMessage) []string {
	// Installation already validated this document.
	m, err := extensions.ParseManifest(raw)
	if err != nil {
		return nil
	}
	return m.Warnings
}
