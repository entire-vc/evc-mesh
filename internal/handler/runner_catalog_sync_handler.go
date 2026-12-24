package handler

import (
	"encoding/hex"
	"io"
	"net/http"
	"regexp"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/catalog"
	"github.com/entire-vc/evc-mesh/internal/middleware"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

const (
	runnerSyncMaxBody = 4096
	semverNumber      = `(0|[1-9][0-9]*)`
	semverPrerelease  = `(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`
	semverBuild       = `[0-9A-Za-z-]+`
)

var runnerSyncVersion = regexp.MustCompile(`^` + semverNumber + `\.` + semverNumber + `\.` + semverNumber +
	`(-` + semverPrerelease + `(\.` + semverPrerelease + `)*)?(\+` + semverBuild + `(\.` + semverBuild + `)*)?$`)

type runnerCatalogSyncResponse struct {
	Status      string `json:"status"`
	Refreshed   bool   `json:"refreshed"`
	ExtensionID string `json:"extension_id"`
	catalog.RunnerReleaseIdentity
	Receipt catalog.RunnerSyncReceipt `json:"receipt"`
}

// NewRunnerCatalogSyncHandler grants catalog sync to one X-Agent-Key principal
// authenticated by the protected API group.
func NewRunnerCatalogSyncHandler(client *catalog.Client, allowedAgent uuid.UUID) echo.HandlerFunc {
	return func(c echo.Context) error {
		agentID, err := middleware.GetAgentID(c)
		if !middleware.IsAgentKey(c) || err != nil || allowedAgent == uuid.Nil || agentID != allowedAgent {
			return c.JSON(http.StatusForbidden, apierror.Forbidden("Runner catalog sync requires the configured agent key"))
		}
		body, err := io.ReadAll(http.MaxBytesReader(c.Response(), c.Request().Body, runnerSyncMaxBody))
		var fields map[string]string
		if err != nil || domain.DecodeRuntimeJSON(body, &fields) != nil || len(fields) != 3 {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("expected version, commit_sha and artifact_sha256"))
		}
		want := catalog.RunnerReleaseIdentity{
			Version: fields["version"], CommitSHA: fields["commit_sha"], ArtifactSHA256: fields["artifact_sha256"],
		}
		if !runnerSyncVersion.MatchString(want.Version) || !validRunnerSyncHex(want.CommitSHA, 40) || !validRunnerSyncHex(want.ArtifactSHA256, 64) {
			return c.JSON(http.StatusBadRequest, apierror.BadRequest("expected a SemVer version, 40-hex commit_sha and 64-hex artifact_sha256"))
		}

		receipt, refreshed, err := client.SyncRunnerRelease(c.Request().Context(), extensions.ExtensionsAPIVersion, want)
		if err != nil {
			return handleError(c, err)
		}
		status := "already_verified"
		if refreshed {
			status = "verified"
		}
		return c.JSON(http.StatusOK, runnerCatalogSyncResponse{
			Status: status, Refreshed: refreshed, ExtensionID: domain.RunnerExtensionID,
			RunnerReleaseIdentity: want, Receipt: receipt,
		})
	}
}

func validRunnerSyncHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
