package catalog

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
)

// RunnerReleaseIdentity identifies the exact signed release requested by the publisher.
type RunnerReleaseIdentity struct {
	Version        string `json:"version"`
	CommitSHA      string `json:"commit_sha"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

// RunnerSyncReceipt identifies the signed catalog copy that proved the release.
type RunnerSyncReceipt struct {
	FetchedAt     time.Time `json:"fetched_at"`
	GeneratedAt   string    `json:"generated_at"`
	ContentSHA256 string    `json:"content_sha256"`
	Signature     string    `json:"signature"`
}

// SyncRunnerRelease checks the cache, forcing a verified refresh only on a
// miss. A concurrent sync or regular refresh may satisfy the request while
// this call waits for the refresh lock. The boolean reports whether this call
// refreshed the cache.
func (c *Client) SyncRunnerRelease(ctx context.Context, meshAPI int, want RunnerReleaseIdentity) (RunnerSyncReceipt, bool, error) {
	if receipt, err := c.runnerSyncReceipt(want); err == nil {
		return receipt, false, nil
	}

	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if receipt, err := c.runnerSyncReceipt(want); err == nil {
		return receipt, false, nil
	}
	// Use the same signed fetch and last-good handling as RefreshNow.
	if err := c.refreshAndRecordLocked(ctx, meshAPI, false); err != nil {
		return RunnerSyncReceipt{}, false, runnerCatalogUnavailable()
	}
	receipt, err := c.runnerSyncReceipt(want)
	return receipt, true, err
}

func (c *Client) runnerSyncReceipt(want RunnerReleaseIdentity) (RunnerSyncReceipt, error) {
	// Match the release and read its receipt from the same cache snapshot.
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := checkRunnerRelease(c.current, want); err != nil {
		return RunnerSyncReceipt{}, err
	}
	if _, err := time.Parse(time.RFC3339, c.current.GeneratedAt); err != nil {
		return RunnerSyncReceipt{}, runnerCatalogUnavailable()
	}
	return RunnerSyncReceipt{
		FetchedAt:     c.fetchedAt.UTC(),
		GeneratedAt:   c.current.GeneratedAt,
		ContentSHA256: strings.Trim(c.etag, `"`),
		Signature:     c.signature,
	}, nil
}

func checkRunnerRelease(cat *Catalog, want RunnerReleaseIdentity) error {
	found, mismatch := false, false
	if entry, ok := cat.Entry(domain.RunnerExtensionID); ok {
		for _, release := range append([]Release{entry.Latest}, entry.Releases...) {
			if release.Version != want.Version {
				continue
			}
			if release.Yanked {
				return apiErr(http.StatusConflict, "release_revoked", "Runner release is yanked")
			}
			found = true
			if release.CommitSHA != want.CommitSHA || release.ArtifactSHA256 == nil || *release.ArtifactSHA256 != want.ArtifactSHA256 {
				mismatch = true
			}
		}
	}
	if !found {
		return apiErr(http.StatusConflict, "release_not_found", "Runner release is absent from the signed catalog")
	}
	if mismatch {
		return apiErr(http.StatusConflict, "release_mismatch", "Runner release commit or artifact digest differs from the signed catalog")
	}
	return nil
}

func runnerCatalogUnavailable() error {
	return apiErr(http.StatusBadGateway, apierror.CodeServiceUnavailable, "Runner catalog could not be verified")
}
