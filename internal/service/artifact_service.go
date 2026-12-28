package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// presignedURLExpiry is the duration for presigned download URLs.
const presignedURLExpiry = 1 * time.Hour

// artifactReservationTTL bounds how long room held for an upload in flight
// counts against the task's limit if the process dies before releasing it.
// The upload itself is cut off there, and an artifact whose reservation has
// expired is never recorded. A per-file limit of tens of MiB uploads in
// seconds, far inside it.
const artifactReservationTTL = 15 * time.Minute

// artifactCleanupTimeout bounds the work done after the upload itself:
// recording the artifact, or undoing the reservation and the stored object.
const artifactCleanupTimeout = 10 * time.Second

// inlineSafeMimeTypes are the only content types GetDownloadURL will ever
// serve without a Content-Disposition: attachment header, no matter what the
// caller requests. The artifact bucket is proxied through our own origin
// (mesh.example.invalid/s3/...), so a type the browser renders instead of
// downloading executes there with the reader's cookies/session. Every type
// on this list is either passive raster data or has no script-execution path
// in a browser; text/* (including text/html) and image/svg+xml are
// deliberately excluded — SVG carries its own <script>/event-handler surface.
var inlineSafeMimeTypes = map[string]bool{
	"image/png":       true,
	"image/jpeg":      true,
	"image/gif":       true,
	"image/webp":      true,
	"application/pdf": true,
}

// IsInlineSafeMimeType is isInlineSafeMimeType for callers outside the
// package that must say whether a download will render inline.
func IsInlineSafeMimeType(mimeType string) bool { return isInlineSafeMimeType(mimeType) }

// isInlineSafeMimeType reports whether mimeType may be rendered inline by a
// browser. Parameters (e.g. "; charset=utf-8") are ignored, matching how
// artifact.MimeType is compared elsewhere.
func isInlineSafeMimeType(mimeType string) bool {
	base := mimeType
	if i := strings.Index(base, ";"); i >= 0 {
		base = base[:i]
	}
	return inlineSafeMimeTypes[strings.ToLower(strings.TrimSpace(base))]
}

// StorageClient is the interface for S3-compatible object storage.
type StorageClient interface {
	Upload(ctx context.Context, key string, reader io.Reader, size int64, contentType string) error
	// GetPresignedURL generates a time-limited download URL.
	// contentType sets the response Content-Type override (charset=utf-8 is added
	// automatically for text/* types); empty string leaves the stored value unchanged.
	// filename sets Content-Disposition: attachment; empty string omits the header.
	GetPresignedURL(ctx context.Context, key string, expiry time.Duration, contentType, filename string) (string, error)
	Delete(ctx context.Context, key string) error
	// Download fetches object contents. Caller must close the returned ReadCloser.
	Download(ctx context.Context, key string) (io.ReadCloser, error)
}

// Default artifact size limits (overridable via WithArtifactLimits, env
// ARTIFACT_MAX_BYTES / ARTIFACT_TASK_MAX_BYTES). Normal intake is tens of MB a
// day; the limits exist for handoff tarballs of 200+ MB that filled the
// object-storage volume.
const (
	DefaultArtifactMaxBytes     int64 = 25 << 20
	DefaultArtifactTaskMaxBytes int64 = 250 << 20
)

const artifactSizeHint = "keep large bundles in git or CI artifacts and attach a link to the task"

// ArtifactTooLargeError is the 413 an upload over an artifact limit gets. The
// message names the limit so the caller knows what fits.
func ArtifactTooLargeError(message string, limit int64) *apierror.Error {
	return &apierror.Error{
		Code:      http.StatusRequestEntityTooLarge,
		ErrorCode: apierror.CodeBadRequest,
		Message:   message,
		Details:   artifactSizeHint,
		Context:   map[string]any{"limit_bytes": limit},
	}
}

// ArtifactServiceOption configures optional artifactService settings.
type ArtifactServiceOption func(*artifactService)

// WithArtifactLimits sets the per-file and per-task size limits in bytes. A
// non-positive value keeps the default.
func WithArtifactLimits(maxFile, maxTask int64) ArtifactServiceOption {
	return func(s *artifactService) {
		if maxFile > 0 {
			s.maxFileBytes = maxFile
		}
		if maxTask > 0 {
			s.maxTaskBytes = maxTask
		}
	}
}

type artifactService struct {
	artifactRepo   repository.ArtifactRepository
	storage        StorageClient
	activityRepo   repository.ActivityLogRepository
	relayPublisher RelayPublisher
	maxFileBytes   int64
	maxTaskBytes   int64
	quotaSvc       QuotaService
}

// SetQuotaService wires optional workspace storage quota enforcement into artifact uploads.
func (s *artifactService) SetQuotaService(q QuotaService) {
	s.quotaSvc = q
}

// NewArtifactService returns a new ArtifactService backed by the given repositories and storage.
func NewArtifactService(
	artifactRepo repository.ArtifactRepository,
	storage StorageClient,
	activityRepo repository.ActivityLogRepository,
	opts ...ArtifactServiceOption,
) ArtifactService {
	s := &artifactService{
		artifactRepo: artifactRepo,
		storage:      storage,
		activityRepo: activityRepo,
		maxFileBytes: DefaultArtifactMaxBytes,
		maxTaskBytes: DefaultArtifactTaskMaxBytes,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// SetRelayPublisher wires an optional Team Relay publisher into the artifact service.
// The publisher is called asynchronously after each successful upload.
func (s *artifactService) SetRelayPublisher(p RelayPublisher) {
	s.relayPublisher = p
}

// Upload stores a file in S3 and creates an artifact record.
func (s *artifactService) Upload(ctx context.Context, input UploadArtifactInput) (*domain.Artifact, error) {
	if s.storage == nil {
		return nil, apierror.ServiceUnavailable("storage backend not configured; set S3_ENDPOINT, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY, S3_BUCKET")
	}

	if input.Size > s.maxFileBytes {
		return nil, ArtifactTooLargeError(fmt.Sprintf(
			"artifact is %d bytes, the limit is %d bytes per file", input.Size, s.maxFileBytes), s.maxFileBytes)
	}
	id := input.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	storageKey := fmt.Sprintf("%s/%s/%s/%s", input.TaskID, id, input.Name, input.Name)
	artifact := &domain.Artifact{
		ID:             id,
		TaskID:         input.TaskID,
		Name:           input.Name,
		ArtifactType:   input.ArtifactType,
		MimeType:       input.MimeType,
		Metadata:       input.Metadata,
		StorageKey:     storageKey,
		SizeBytes:      input.Size,
		UploadedBy:     input.UploadedBy,
		UploadedByType: input.UploadedByType,
		CreatedAt:      timeNow(),
		Fence:          input.Fence,
		Receipt:        input.Receipt,
		ChecksumSHA256: input.ChecksumSHA256,
	}
	// A fenced upload whose lock is already gone is refused before the bucket
	// is touched; the record is checked again under the row lock.
	if input.Fence != nil {
		if fc, ok := s.artifactRepo.(interface {
			CheckResultFence(context.Context, *domain.ResultFence) error
		}); ok {
			if err := fc.CheckResultFence(ctx, input.Fence); err != nil {
				return nil, err
			}
		}
	}

	// The reservation holds the room on the task before any byte reaches
	// storage: the check and the hold are atomic per task, so a refused upload,
	// even one racing another upload to the same task, never touches the
	// bucket. The artifact row is written only once the object is stored, so
	// nothing lists or serves an artifact whose object is not there yet.
	var reserved bool
	var used int64
	var err error
	if s.quotaSvc != nil {
		reserve := func(txCtx context.Context) error {
			var rErr error
			reserved, used, rErr = s.artifactRepo.ReserveTaskBytes(txCtx, id, input.TaskID, input.Size, s.maxTaskBytes, artifactReservationTTL)
			return rErr
		}
		if input.WorkspaceID != uuid.Nil {
			err = s.quotaSvc.WithStorageQuotaForWorkspace(ctx, input.WorkspaceID, input.Size, reserve)
		} else {
			err = s.quotaSvc.WithStorageQuotaForTask(ctx, input.TaskID, input.Size, reserve)
		}
	} else {
		reserved, used, err = s.artifactRepo.ReserveTaskBytes(ctx, id, input.TaskID, input.Size, s.maxTaskBytes, artifactReservationTTL)
	}
	if err != nil {
		return nil, err
	}
	if !reserved {
		return nil, s.taskLimitError(used, input.Size)
	}
	// Cleanup runs detached from the request, which is often canceled by now
	// (client gone), so a dropped upload does not hold the task's room until
	// the reservation expires.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), artifactCleanupTimeout)
	defer cancel()

	// An upload that outlives its reservation could not be recorded anyway,
	// so it is stopped there rather than left to fill the bucket.
	uploadCtx, cancelUpload := context.WithTimeout(ctx, artifactReservationTTL)
	defer cancelUpload()
	if err = s.storage.Upload(uploadCtx, storageKey, input.Reader, input.Size, input.MimeType); err != nil {
		s.releaseReservation(cleanupCtx, id)
		return nil, apierror.InternalError("failed to upload artifact to storage")
	}
	if err = s.artifactRepo.CreateFromReservation(cleanupCtx, id, artifact); err != nil {
		if delErr := s.storage.Delete(cleanupCtx, storageKey); delErr != nil {
			slog.Warn("artifact: delete stored object after failed record failed", "artifact_id", id, "error", delErr)
		}
		s.releaseReservation(cleanupCtx, id)
		if errors.Is(err, repository.ErrArtifactReservationExpired) {
			return nil, apierror.InternalError("artifact upload took longer than its reservation on the task; retry the upload")
		}
		return nil, err
	}

	// Fire-and-forget relay publish (best-effort, never blocks the caller).
	if s.relayPublisher != nil {
		rp := s.relayPublisher
		art := *artifact
		stor := s.storage
		repo := s.artifactRepo
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("teamrelay: publish panic", "panic", r)
				}
			}()
			var content []byte
			if stor != nil {
				rc, dlErr := stor.Download(context.Background(), art.StorageKey)
				if dlErr != nil {
					slog.Warn("teamrelay: failed to fetch artifact from storage, skipping relay publish", "storage_key", art.StorageKey, "error", dlErr)
					return
				}
				defer rc.Close()
				var readErr error
				content, readErr = io.ReadAll(rc)
				if readErr != nil {
					slog.Warn("teamrelay: failed to read artifact from storage, skipping relay publish", "storage_key", art.StorageKey, "error", readErr)
					return
				}
			}
			publicURL, _, pubErr := rp.Publish(context.Background(), art.TaskID, art.Name, content, art.MimeType)
			if pubErr != nil {
				slog.Warn("teamrelay: publish failed, TR metadata not written", "artifact_id", art.ID, "error", pubErr)
				return
			}
			// Persist only a CONFIRMED publication: tr_public_url plus the
			// tr_published flag the UI gates the "Open in Team Relay" button on.
			//
			// The publisher returns a non-empty URL only when the relay accepted the
			// upload (2xx) AND the URL serves anonymously. A private share still gets
			// a URL built by the relay, but that URL can never open for a browser
			// without Team Relay credentials — persisting it would advertise a link
			// that 401s, which is exactly what this gate exists to prevent. A publish
			// error or timeout writes nothing at all. Existing metadata is never
			// rewritten or cleaned up here.
			//
			// The share's agent key was persisted here too, in the clear, so the UI
			// could build tr_public_url + ?agent_key= without a round-trip. That put
			// a long-lived credential — one we encrypt at rest in project_integrations
			// — into artifacts.metadata, readable by anything with DB or backup
			// access, and it reached the API through the one read path that did not
			// redact it. The UI resolves the key server-side via the preview-url
			// endpoint instead; nothing needs it stored.
			if publicURL != "" {
				meta := mergeMetadata(art.Metadata, "tr_public_url", publicURL)
				meta = mergeMetadata(meta, "tr_published", true)
				if upErr := repo.UpdateMetadata(context.Background(), art.ID, meta); upErr != nil {
					slog.Warn("teamrelay: failed to persist TR metadata", "artifact_id", art.ID, "error", upErr)
				}
			}
		}()
	}

	return artifact, nil
}

func (s *artifactService) releaseReservation(ctx context.Context, id uuid.UUID) {
	if err := s.artifactRepo.ReleaseReservation(ctx, id); err != nil {
		slog.Warn("artifact: release reservation failed", "artifact_id", id, "error", err)
	}
}

func (s *artifactService) taskLimitError(used, size int64) *apierror.Error {
	return ArtifactTooLargeError(fmt.Sprintf(
		"task already holds %d bytes of artifacts, this %d-byte file would exceed the limit of %d bytes per task",
		used, size, s.maxTaskBytes), s.maxTaskBytes)
}

// GetByID retrieves an artifact by its ID.
func (s *artifactService) GetByID(ctx context.Context, id uuid.UUID) (*domain.Artifact, error) {
	artifact, err := s.artifactRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if artifact == nil {
		return nil, apierror.NotFound("Artifact")
	}
	return artifact, nil
}

// GetByIDInWorkspace retrieves an artifact only when it belongs to workspaceID.
func (s *artifactService) GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error) {
	artifact, err := s.artifactRepo.GetByIDInWorkspace(ctx, id, workspaceID)
	if err != nil {
		return nil, err
	}
	if artifact == nil {
		return nil, apierror.NotFound("Artifact")
	}
	return artifact, nil
}

// GetDownloadURL generates a presigned URL for downloading the artifact.
// inline=true requests no Content-Disposition header, so the browser renders
// the file using the response Content-Type instead of forcing a download —
// but only when artifact.MimeType is on the inlineSafeMimeTypes allowlist.
// The bucket is proxied through our own origin, so any other type (notably
// text/html) always gets attachment disposition regardless of what the
// caller asked for: a browser must never execute artifact content as our
// origin's own page.
func (s *artifactService) GetDownloadURL(ctx context.Context, id uuid.UUID, inline bool) (string, error) {
	artifact, err := s.artifactRepo.GetByID(ctx, id)
	if err != nil {
		return "", err
	}
	if artifact == nil {
		return "", apierror.NotFound("Artifact")
	}

	if s.storage == nil {
		return "", apierror.ServiceUnavailable("storage backend not configured")
	}

	filename := artifact.Name
	if inline && isInlineSafeMimeType(artifact.MimeType) {
		filename = ""
	}

	url, err := s.storage.GetPresignedURL(ctx, artifact.StorageKey, presignedURLExpiry, artifact.MimeType, filename)
	if err != nil {
		return "", apierror.InternalError("failed to generate download URL")
	}

	return url, nil
}

type artifactPrivateAdmissionGuard interface {
	IsProtectedByPrivateAdmission(ctx context.Context, id uuid.UUID) (bool, error)
}

type artifactAtomicDeleter interface {
	DeleteWithStorage(ctx context.Context, id uuid.UUID, deleteBytes func(ctx context.Context, storageKey string) error) error
}

// Delete removes an artifact from S3 and the database.
func (s *artifactService) Delete(ctx context.Context, id uuid.UUID) error {
	if deleter, ok := s.artifactRepo.(artifactAtomicDeleter); ok {
		return deleter.DeleteWithStorage(ctx, id, func(ctx context.Context, storageKey string) error {
			if s.storage == nil {
				return apierror.ServiceUnavailable("storage backend not configured")
			}
			if err := s.storage.Delete(ctx, storageKey); err != nil {
				return apierror.InternalError("failed to delete artifact from storage")
			}
			return nil
		})
	}

	artifact, err := s.artifactRepo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if artifact == nil {
		return apierror.NotFound("Artifact")
	}
	if guard, ok := s.artifactRepo.(artifactPrivateAdmissionGuard); ok {
		protected, perr := guard.IsProtectedByPrivateAdmission(ctx, id)
		if perr != nil {
			return apierror.InternalError("failed to verify artifact retention protection")
		}
		if protected {
			return apierror.Conflict("artifact is referenced by an immutable runner private admission record and cannot be deleted")
		}
	}

	if s.storage == nil {
		return apierror.ServiceUnavailable("storage backend not configured")
	}

	if err := s.storage.Delete(ctx, artifact.StorageKey); err != nil {
		return apierror.InternalError("failed to delete artifact from storage")
	}

	return s.artifactRepo.Delete(ctx, id)
}

// ListByTask returns a paginated list of artifacts for the given task.
func (s *artifactService) ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error) {
	pg.Normalize()
	return s.artifactRepo.ListByTask(ctx, taskID, pg)
}

// mergeMetadata sets key=value in an existing JSONB metadata blob, preserving any
// other keys. A nil/empty/invalid blob is treated as an empty object.
func mergeMetadata(existing json.RawMessage, key string, value any) json.RawMessage {
	m := map[string]any{}
	if len(existing) > 0 {
		_ = json.Unmarshal(existing, &m) // on error, fall back to empty object
	}
	if m == nil { // JSON null also represents metadata with no keys.
		m = map[string]any{}
	}
	m[key] = value
	out, err := json.Marshal(m)
	if err != nil {
		return existing
	}
	return out
}
