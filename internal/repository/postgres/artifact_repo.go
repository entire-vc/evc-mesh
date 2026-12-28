package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/apierror"
	"github.com/entire-vc/evc-mesh/pkg/pagination"
)

// artifactRow is the DB row representation.
// The DB does NOT have a storage_url column; that field exists only in the domain model
// and is typically computed from storage_key at the service layer.
type artifactRow struct {
	ID             uuid.UUID           `db:"id"`
	TaskID         uuid.UUID           `db:"task_id"`
	Name           string              `db:"name"`
	ArtifactType   domain.ArtifactType `db:"artifact_type"`
	MimeType       string              `db:"mime_type"`
	StorageKey     string              `db:"storage_key"`
	SizeBytes      int64               `db:"size_bytes"`
	ChecksumSHA256 string              `db:"checksum_sha256"`
	Metadata       json.RawMessage     `db:"metadata"`
	UploadedBy     uuid.UUID           `db:"uploaded_by"`
	UploadedByType domain.UploaderType `db:"uploaded_by_type"`
	CreatedAt      time.Time           `db:"created_at"`
}

// artifactSelectCols is every column artifactRow scans, listed explicitly —
// see agentSelectCols in agent_repo.go for why `SELECT *` (bare or alias-
// qualified, e.g. `a.*`) is unsafe: sqlx refuses to scan a column with no
// matching struct field, so an additive migration to this table breaks every
// read until redeployed.
const artifactSelectCols = `id, task_id, name, artifact_type, mime_type, storage_key, size_bytes, checksum_sha256, metadata, uploaded_by, uploaded_by_type, created_at`

// artifactSelectColsQualified is artifactSelectCols with every column
// prefixed `a.`, for queries that JOIN artifacts against other tables whose
// column names could otherwise collide (e.g. both tasks and artifacts have
// created_at).
const artifactSelectColsQualified = `a.id, a.task_id, a.name, a.artifact_type, a.mime_type, a.storage_key, a.size_bytes, a.checksum_sha256, a.metadata, a.uploaded_by, a.uploaded_by_type, a.created_at`

func (r *artifactRow) toDomain() domain.Artifact {
	return domain.Artifact{
		ID:             r.ID,
		TaskID:         r.TaskID,
		Name:           r.Name,
		ArtifactType:   r.ArtifactType,
		MimeType:       r.MimeType,
		StorageKey:     r.StorageKey,
		StorageURL:     "", // Not stored in DB; computed by service layer.
		SizeBytes:      r.SizeBytes,
		ChecksumSHA256: r.ChecksumSHA256,
		Metadata:       r.Metadata,
		UploadedBy:     r.UploadedBy,
		UploadedByType: r.UploadedByType,
		CreatedAt:      r.CreatedAt,
	}
}

// ArtifactRepo implements repository.ArtifactRepository with PostgreSQL.
type ArtifactRepo struct {
	db *sqlx.DB
}

// NewArtifactRepo creates a new ArtifactRepo.
func NewArtifactRepo(db *sqlx.DB) *ArtifactRepo {
	return &ArtifactRepo{db: db}
}

func (r *ArtifactRepo) Create(ctx context.Context, artifact *domain.Artifact) error {
	if artifact.Fence == nil && artifact.Receipt == nil {
		return insertArtifact(ctx, r.db, artifact)
	}
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkResultFenceTx(ctx, tx, artifact.Fence); err != nil {
		return err
	}
	if err := insertArtifact(ctx, tx, artifact); err != nil {
		return err
	}
	if err := recordReceiptTx(ctx, tx, artifact.Receipt, artifact.ID, artifact); err != nil {
		return err
	}
	return tx.Commit()
}

// ReserveTaskBytes holds size bytes on the task for an upload that is about to
// start, but only if the task's artifacts, its live reservations and this one
// together stay within maxTaskBytes. The sum and the insert run under a
// per-task advisory lock in one transaction, so concurrent uploads to the same
// task are checked one after another and cannot jointly pass the limit. The
// reservation stops counting after ttl, so one left by a crashed process does
// not hold the room for good; expired ones are purged here.
func (r *ArtifactRepo) ReserveTaskBytes(ctx context.Context, reservationID, taskID uuid.UUID, size, maxTaskBytes int64, ttl time.Duration) (reserved bool, used int64, err error) {
	tx := ambientTxFromContext(ctx)
	ownsTx := tx == nil
	if ownsTx {
		var beginErr error
		tx, beginErr = r.db.BeginTxx(ctx, nil)
		if beginErr != nil {
			return false, 0, beginErr
		}
		defer func() { _ = tx.Rollback() }() // no-op once committed
	}

	if _, lockErr := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('artifact-task:' || $1::text, 0))`, taskID,
	); lockErr != nil {
		return false, 0, lockErr
	}
	if _, purgeErr := tx.ExecContext(ctx,
		`DELETE FROM artifact_reservations WHERE task_id = $1 AND expires_at <= now()`, taskID,
	); purgeErr != nil {
		return false, 0, purgeErr
	}
	if sumErr := tx.GetContext(ctx, &used, `
		SELECT (SELECT COALESCE(SUM(size_bytes), 0) FROM artifacts WHERE task_id = $1)
		     + (SELECT COALESCE(SUM(size_bytes), 0) FROM artifact_reservations WHERE task_id = $1)`, taskID,
	); sumErr != nil {
		return false, 0, sumErr
	}
	if used+size > maxTaskBytes {
		return false, used, nil
	}
	if _, insertErr := tx.ExecContext(ctx, `
		INSERT INTO artifact_reservations (id, task_id, size_bytes, expires_at)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4))`,
		reservationID, taskID, size, ttl.Seconds(),
	); insertErr != nil {
		return false, used, insertErr
	}
	if ownsTx {
		return true, used, tx.Commit()
	}
	return true, used, nil
}

// TaskBytesUsed is what the task's artifacts and live reservations hold now:
// the sum ReserveTaskBytes checks, read without taking any room. It is a
// pre-check only (a two-step upload declares its size before any byte is
// sent); the reservation on the real upload is still what enforces the limit.
func (r *ArtifactRepo) TaskBytesUsed(ctx context.Context, taskID uuid.UUID) (int64, error) {
	var used int64
	err := r.db.GetContext(ctx, &used, `
		SELECT (SELECT COALESCE(SUM(size_bytes), 0) FROM artifacts WHERE task_id = $1)
		     + (SELECT COALESCE(SUM(size_bytes), 0) FROM artifact_reservations
		         WHERE task_id = $1 AND expires_at > now())`, taskID)
	return used, err
}

// CreateFromReservation writes the artifact and drops its reservation in one
// transaction, so the room the upload held passes to the artifact without a
// moment in which the task counts it twice or not at all. A reservation past
// expires_at no longer counts, and its room may already belong to another
// upload, so it is not honoured: nothing is written and
// ErrArtifactReservationExpired is returned. Taking the reservation first
// row-locks it, so a concurrent purge cannot remove it under the insert.
func (r *ArtifactRepo) CreateFromReservation(ctx context.Context, reservationID uuid.UUID, artifact *domain.Artifact) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed

	// A fenced upload is recorded only while the caller still holds the named
	// lock; on refusal the caller drops the stored object and the reservation.
	if fenceErr := checkResultFenceTx(ctx, tx, artifact.Fence); fenceErr != nil {
		return fenceErr
	}
	res, dropErr := tx.ExecContext(ctx,
		`DELETE FROM artifact_reservations WHERE id = $1 AND expires_at > now()`, reservationID)
	if dropErr != nil {
		return dropErr
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return repository.ErrArtifactReservationExpired
	}
	if insertErr := insertArtifact(ctx, tx, artifact); insertErr != nil {
		return insertErr
	}
	// A keyed upload records its receipt here; a concurrent repeat that
	// committed first makes this one roll back and drop its object.
	if rcErr := recordReceiptTx(ctx, tx, artifact.Receipt, artifact.ID, artifact); rcErr != nil {
		return rcErr
	}
	return tx.Commit()
}

// ReleaseReservation drops a reservation whose upload did not land. Releasing
// one that is already gone is not an error.
func (r *ArtifactRepo) ReleaseReservation(ctx context.Context, reservationID uuid.UUID) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM artifact_reservations WHERE id = $1`, reservationID)
	return err
}

func insertArtifact(ctx context.Context, db sqlx.ExecerContext, artifact *domain.Artifact) error {
	const q = `
		INSERT INTO artifacts (
			id, task_id, name, artifact_type, mime_type, storage_key,
			size_bytes, checksum_sha256, metadata, uploaded_by, uploaded_by_type, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`
	metadata := artifact.Metadata
	if metadata == nil {
		metadata = json.RawMessage(`{}`)
	}
	_, err := db.ExecContext(ctx, q,
		artifact.ID, artifact.TaskID, artifact.Name, artifact.ArtifactType,
		artifact.MimeType, artifact.StorageKey, artifact.SizeBytes,
		artifact.ChecksumSHA256, metadata, artifact.UploadedBy,
		artifact.UploadedByType, artifact.CreatedAt,
	)
	return err
}

func (r *ArtifactRepo) GetByID(ctx context.Context, id uuid.UUID) (*domain.Artifact, error) {
	const q = `SELECT ` + artifactSelectCols + ` FROM artifacts WHERE id = $1`
	var row artifactRow
	if err := r.db.GetContext(ctx, &row, q, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a := row.toDomain()
	return &a, nil
}

// GetByIDInWorkspace returns the artifact only when it belongs to workspaceID.
// Returns nil (no error) when the artifact exists but is in a different workspace,
// so callers can treat it as a 404 without leaking cross-workspace IDs.
func (r *ArtifactRepo) GetByIDInWorkspace(ctx context.Context, id, workspaceID uuid.UUID) (*domain.Artifact, error) {
	const q = `
		SELECT ` + artifactSelectColsQualified + `
		  FROM artifacts a
		  JOIN tasks t ON a.task_id = t.id AND t.deleted_at IS NULL
		  JOIN projects p ON t.project_id = p.id
		 WHERE a.id = $1
		   AND p.workspace_id = $2`
	var row artifactRow
	if err := r.db.GetContext(ctx, &row, q, id, workspaceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a := row.toDomain()
	return &a, nil
}

// UpdateMetadata overwrites the metadata JSONB column for the given artifact.
func (r *ArtifactRepo) UpdateMetadata(ctx context.Context, id uuid.UUID, metadata json.RawMessage) error {
	if metadata == nil {
		metadata = json.RawMessage(`{}`)
	}
	const q = `UPDATE artifacts SET metadata = $2 WHERE id = $1`
	res, err := r.db.ExecContext(ctx, q, id, metadata)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Artifact")
	}
	return nil
}

// IsProtectedByPrivateAdmission reports whether id is referenced by any
// immutable runner private admission, operation, or receipt record.
func (r *ArtifactRepo) IsProtectedByPrivateAdmission(ctx context.Context, id uuid.UUID) (bool, error) {
	var protected bool
	err := r.db.GetContext(ctx, &protected, `
		SELECT EXISTS (
			SELECT 1 FROM runner_private_admissions WHERE archive_artifact_id = $1
			UNION ALL
			SELECT 1 FROM runner_private_admission_operations
			WHERE installer_receipt_artifact_id = $1 OR rollback_receipt_artifact_id = $1
			UNION ALL
			SELECT 1 FROM runner_private_admission_receipts WHERE artifact_id = $1
		)`, id)
	return protected, err
}

// DeleteWithStorage atomically locks and deletes the artifact row inside a
// database transaction before invoking deleteBytes, then commits. Serializing
// on the artifacts row (FOR UPDATE here vs FOR KEY SHARE in private admission
// Submit/Reconcile/Rollback before reading bytes) prevents S3 bytes from ever
// being deleted for a concurrently referenced admission/receipt artifact, and
// prevents a concurrent admission from referencing an artifact whose bytes are
// being removed.
func (r *ArtifactRepo) DeleteWithStorage(ctx context.Context, id uuid.UUID, deleteBytes func(ctx context.Context, storageKey string) error) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var storageKey string
	err = tx.GetContext(ctx, &storageKey, `SELECT storage_key FROM artifacts WHERE id = $1 FOR UPDATE`, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apierror.NotFound("Artifact")
		}
		return err
	}

	var protected bool
	err = tx.GetContext(ctx, &protected, `
		SELECT EXISTS (
			SELECT 1 FROM runner_private_admissions WHERE archive_artifact_id = $1
			UNION ALL
			SELECT 1 FROM runner_private_admission_operations
			WHERE installer_receipt_artifact_id = $1 OR rollback_receipt_artifact_id = $1
			UNION ALL
			SELECT 1 FROM runner_private_admission_receipts WHERE artifact_id = $1
		)`, id)
	if err != nil {
		return err
	}
	if protected {
		return apierror.Conflict("artifact is referenced by an immutable runner private admission record and cannot be deleted")
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE id = $1`, id)
	if err != nil {
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return apierror.Conflict("artifact is referenced by an immutable runner private admission record and cannot be deleted")
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return apierror.NotFound("Artifact")
	}

	if err := deleteBytes(ctx, storageKey); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *ArtifactRepo) Delete(ctx context.Context, id uuid.UUID) error {
	const q = `DELETE FROM artifacts WHERE id = $1`
	res, err := r.db.ExecContext(ctx, q, id)
	if err != nil {
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return apierror.Conflict("artifact is referenced by an immutable runner private admission record and cannot be deleted")
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apierror.NotFound("Artifact")
	}
	return nil
}

func (r *ArtifactRepo) ListByTask(ctx context.Context, taskID uuid.UUID, pg pagination.Params) (*pagination.Page[domain.Artifact], error) {
	pg.Normalize()

	// Count
	const countQ = `SELECT COUNT(*) FROM artifacts WHERE task_id = $1`
	var totalCount int
	if err := r.db.GetContext(ctx, &totalCount, countQ, taskID); err != nil {
		return nil, err
	}

	// Data
	dataQ := fmt.Sprintf(
		`SELECT `+artifactSelectCols+` FROM artifacts WHERE task_id = $1 ORDER BY created_at DESC %s`,
		paginationClause(pg),
	)
	var rows []artifactRow
	if err := r.db.SelectContext(ctx, &rows, dataQ, taskID); err != nil {
		return nil, err
	}

	items := make([]domain.Artifact, len(rows))
	for i := range rows {
		items[i] = rows[i].toDomain()
	}

	return pagination.NewPage(items, totalCount, pg), nil
}
