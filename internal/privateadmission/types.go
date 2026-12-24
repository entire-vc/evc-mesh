package privateadmission

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// ReleaseRef pins the exact source release candidate.
type ReleaseRef struct {
	Version      string `json:"version"`
	SourceCommit string `json:"source_commit"`
	ProjectPath  string `json:"project_path"`
	MRIID        int64  `json:"mr_iid"`
	MergedCommit string `json:"merged_commit"`
}

// SourceReviewRef pins the independent source review verdict comment.
type SourceReviewRef struct {
	CommentID uuid.UUID `json:"comment_id"`
	HeadSHA   string    `json:"head_sha"`
	Scope     string    `json:"scope"`
}

// ProvenanceRef pins the private source archive artifact without public provenance.
type ProvenanceRef struct {
	Kind                    string     `json:"kind"`
	ArchiveArtifactID       uuid.UUID  `json:"archive_artifact_id"`
	ArchiveSHA256           string     `json:"archive_sha256"`
	PublicCatalogArtifactID *uuid.UUID `json:"public_catalog_artifact_id"`
}

// BaselineRef pins the exact pre-switch baseline runner version and source commit.
type BaselineRef struct {
	Version      string `json:"version"`
	SourceCommit string `json:"source_commit"`
}

// Subject is the immutable admission subject submitted by the issuer.
type Subject struct {
	SchemaVersion                 int             `json:"schema_version"`
	ContractCardID                uuid.UUID       `json:"contract_card_id"`
	OwnerCardID                   uuid.UUID       `json:"owner_card_id"`
	ExtensionID                   string          `json:"extension_id"`
	ControllerRef                 string          `json:"controller_ref"`
	Release                       ReleaseRef      `json:"release"`
	SourceReview                  SourceReviewRef `json:"source_review"`
	Provenance                    ProvenanceRef   `json:"provenance"`
	Baseline                      BaselineRef     `json:"baseline"`
	InstallAuthorizationCommentID uuid.UUID       `json:"install_authorization_comment_id"`
}

// ComputeAdmissionSHA256 hashes the canonical subject bound to instance,
// workspace, and fixed policy actor roles.
func ComputeAdmissionSHA256(subject Subject, policy *Policy) (string, error) {
	payload := struct {
		InstanceBinding    string    `json:"instance_binding"`
		WorkspaceID        uuid.UUID `json:"workspace_id"`
		IssuerID           uuid.UUID `json:"issuer_id"`
		InstallerID        uuid.UUID `json:"installer_id"`
		RecoveryOperatorID uuid.UUID `json:"recovery_operator_id"`
		Subject            Subject   `json:"subject"`
	}{
		InstanceBinding:    policy.InstanceBinding,
		WorkspaceID:        policy.WorkspaceID,
		IssuerID:           policy.IssuerID,
		InstallerID:        policy.InstallerID,
		RecoveryOperatorID: policy.RecoveryOperatorID,
		Subject:            subject,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// ObservedRuntime is the installer's locally observed running version and source commit.
type ObservedRuntime struct {
	Version      string `json:"version"`
	SourceCommit string `json:"source_commit"`
}

type RevokeRequest struct {
	SchemaVersion             int    `json:"schema_version"`
	ExpectedAdmissionRevision int64  `json:"expected_admission_revision"`
	Reason                    string `json:"reason"`
}

type PreflightRequest struct {
	SchemaVersion             int             `json:"schema_version"`
	ExpectedAdmissionSHA256   string          `json:"expected_admission_sha256"`
	ExpectedAdmissionRevision int64           `json:"expected_admission_revision"`
	ExpectedMetadataRevision  int64           `json:"expected_metadata_revision"`
	ObservedRuntime           ObservedRuntime `json:"observed_runtime"`
	RollbackAnchorSHA256      string          `json:"rollback_anchor_sha256"`
}

type BeginRequest struct {
	SchemaVersion             int             `json:"schema_version"`
	ExpectedAdmissionSHA256   string          `json:"expected_admission_sha256"`
	ExpectedAdmissionRevision int64           `json:"expected_admission_revision"`
	ExpectedMetadataRevision  int64           `json:"expected_metadata_revision"`
	ObservedRuntime           ObservedRuntime `json:"observed_runtime"`
	RollbackAnchorSHA256      string          `json:"rollback_anchor_sha256"`
	PreflightReceiptID        uuid.UUID       `json:"preflight_receipt_id"`
}

type ReconcileRequest struct {
	SchemaVersion              int             `json:"schema_version"`
	ExpectedAdmissionSHA256    string          `json:"expected_admission_sha256"`
	ExpectedAdmissionRevision  int64           `json:"expected_admission_revision"`
	ExpectedMetadataRevision   int64           `json:"expected_metadata_revision"`
	ObservedRuntime            ObservedRuntime `json:"observed_runtime"`
	InstallerReceiptArtifactID uuid.UUID       `json:"installer_receipt_artifact_id"`
}

type RollbackRequest struct {
	SchemaVersion             int             `json:"schema_version"`
	ExpectedAdmissionSHA256   string          `json:"expected_admission_sha256"`
	ExpectedMetadataRevision  int64           `json:"expected_metadata_revision"`
	ObservedRuntime           ObservedRuntime `json:"observed_runtime"`
	RollbackReceiptArtifactID uuid.UUID       `json:"rollback_receipt_artifact_id"`
}

// HealthzEvidence is the healthz sub-object of installer artifact receipt v1.
type HealthzEvidence struct {
	Status    string `json:"status"`
	Installed bool   `json:"installed"`
}

// RuntimeEvidence is the runtime_evidence object of installer artifact receipt v1.
type RuntimeEvidence struct {
	PID                 int64           `json:"pid"`
	ReceiptPID          int64           `json:"receipt_pid"`
	TreeSHA256          string          `json:"tree_sha256"`
	ConfigSHA256        string          `json:"config_sha256"`
	ConfigRawSHA256     string          `json:"config_raw_sha256"`
	PlistSHA256         string          `json:"plist_sha256"`
	ReceiptVersion      string          `json:"receipt_version"`
	ReceiptConfigSHA256 string          `json:"receipt_config_sha256"`
	ReceiptAgeSeconds   float64         `json:"receipt_age_seconds"`
	ActivatedRelease    string          `json:"activated_release"`
	Healthz             HealthzEvidence `json:"healthz"`
}

// InstallerReceiptEnvelope is the frozen JSON envelope v1 uploaded as an artifact
// for reconcile (receipt_kind="install") and rollback (receipt_kind="rollback").
type InstallerReceiptEnvelope struct {
	SchemaVersion        int             `json:"schema_version"`
	ReceiptKind          string          `json:"receipt_kind"`
	OwnerCardID          uuid.UUID       `json:"owner_card_id"`
	AdmissionID          uuid.UUID       `json:"admission_id"`
	AdmissionSHA256      string          `json:"admission_sha256"`
	OperationID          uuid.UUID       `json:"operation_id"`
	SourceCommit         string          `json:"source_commit"`
	ArchiveSHA256        string          `json:"archive_sha256"`
	RollbackAnchorSHA256 string          `json:"rollback_anchor_sha256"`
	ObservedRuntime      ObservedRuntime `json:"observed_runtime"`
	RuntimeEvidence      RuntimeEvidence `json:"runtime_evidence"`
	CheckedAt            time.Time       `json:"checked_at"`
}

// MetadataSnapshot is the frozen before/after and current_metadata DTO.
type MetadataSnapshot struct {
	Revision          int64                     `json:"revision"`
	CurrentVersion    string                    `json:"current_version"`
	CurrentCommit     string                    `json:"current_commit"`
	ReportedVersions  []string                  `json:"reported_versions"`
	Pending           bool                      `json:"pending"`
	CurrentProvenance *domain.PrivateProvenance `json:"current_provenance"`
}

// EvidenceStatus summarizes canonical evidence re-validation on GET admission.
type EvidenceStatus struct {
	Valid                      bool      `json:"valid"`
	CheckedAt                  time.Time `json:"checked_at"`
	SourceReviewDigest         string    `json:"source_review_digest"`
	InstallAuthorizationDigest string    `json:"install_authorization_digest"`
	ArchiveSHA256              string    `json:"archive_sha256"`
	PolicySHA256               string    `json:"policy_sha256"`
	Reason                     *string   `json:"reason"`
}

// OperationSummary is an item of GET /{admission}.operations[] (0..1 items).
type OperationSummary struct {
	OperationID              uuid.UUID `json:"operation_id"`
	State                    string    `json:"state"`
	MetadataRevision         int64     `json:"metadata_revision"`
	BaselineMetadataRevision int64     `json:"baseline_metadata_revision"`
	SwitchNotAfter           time.Time `json:"switch_not_after"`
	ReconcileDeadline        time.Time `json:"reconcile_deadline"`
	ReceiptID                uuid.UUID `json:"receipt_id"`
}

// ReceiptItem is an item of GET /{admission}/operations/{op}.receipts[] (oldest first).
type ReceiptItem struct {
	ReceiptID         uuid.UUID  `json:"receipt_id"`
	Action            string     `json:"action"`
	ActorID           *uuid.UUID `json:"actor_id"`
	ActorType         string     `json:"actor_type"`
	State             string     `json:"state"`
	AdmissionRevision int64      `json:"admission_revision"`
	MetadataRevision  int64      `json:"metadata_revision"`
	ArtifactID        *uuid.UUID `json:"artifact_id"`
	CreatedAt         time.Time  `json:"created_at"`
}

// AdmissionResponse is returned by POST /runner-private-admissions.
type AdmissionResponse struct {
	SchemaVersion      int       `json:"schema_version"`
	AdmissionID        uuid.UUID `json:"admission_id"`
	AdmissionSHA256    string    `json:"admission_sha256"`
	Revision           int64     `json:"revision"`
	Status             string    `json:"status"`
	InstanceBinding    string    `json:"instance_binding"`
	WorkspaceID        uuid.UUID `json:"workspace_id"`
	IssuerID           uuid.UUID `json:"issuer_id"`
	InstallerID        uuid.UUID `json:"installer_id"`
	RecoveryOperatorID uuid.UUID `json:"recovery_operator_id"`
	ReviewerID         uuid.UUID `json:"reviewer_id"`
	Subject            Subject   `json:"subject"`
	ReceiptID          uuid.UUID `json:"receipt_id"`
	Replayed           bool      `json:"replayed"`
	CreatedAt          time.Time `json:"created_at"`
}

// AdmissionGetResponse is returned by GET /runner-private-admissions/{id}.
type AdmissionGetResponse struct {
	SchemaVersion      int                `json:"schema_version"`
	AdmissionID        uuid.UUID          `json:"admission_id"`
	AdmissionSHA256    string             `json:"admission_sha256"`
	Revision           int64              `json:"revision"`
	Status             string             `json:"status"`
	InstanceBinding    string             `json:"instance_binding"`
	WorkspaceID        uuid.UUID          `json:"workspace_id"`
	IssuerID           uuid.UUID          `json:"issuer_id"`
	InstallerID        uuid.UUID          `json:"installer_id"`
	RecoveryOperatorID uuid.UUID          `json:"recovery_operator_id"`
	ReviewerID         uuid.UUID          `json:"reviewer_id"`
	Subject            Subject            `json:"subject"`
	ReceiptID          uuid.UUID          `json:"receipt_id"`
	CreatedAt          time.Time          `json:"created_at"`
	RevokedAt          *time.Time         `json:"revoked_at"`
	RevokedBy          *uuid.UUID         `json:"revoked_by"`
	RevokeReason       *string            `json:"revoke_reason"`
	EvidenceStatus     EvidenceStatus     `json:"evidence_status"`
	CurrentMetadata    MetadataSnapshot   `json:"current_metadata"`
	Operations         []OperationSummary `json:"operations"`
}

// RevokeResponse is returned by POST /runner-private-admissions/{id}/revoke.
type RevokeResponse struct {
	SchemaVersion   int        `json:"schema_version"`
	AdmissionID     uuid.UUID  `json:"admission_id"`
	AdmissionSHA256 string     `json:"admission_sha256"`
	Revision        int64      `json:"revision"`
	Status          string     `json:"status"`
	RevokedAt       *time.Time `json:"revoked_at"`
	RevokedBy       *uuid.UUID `json:"revoked_by"`
	RevokeReason    *string    `json:"revoke_reason"`
	ReceiptID       uuid.UUID  `json:"receipt_id"`
	Replayed        bool       `json:"replayed"`
}

// PreflightResponse is returned by POST /runner-private-admissions/{id}/preflight.
type PreflightResponse struct {
	Ready             bool      `json:"ready"`
	AdmissionID       uuid.UUID `json:"admission_id"`
	AdmissionSHA256   string    `json:"admission_sha256"`
	AdmissionRevision int64     `json:"admission_revision"`
	MetadataRevision  int64     `json:"metadata_revision"`
	CheckedAt         time.Time `json:"checked_at"`
	ValidUntil        time.Time `json:"valid_until"`
	InstanceBinding   string    `json:"instance_binding"`
	ControllerRef     string    `json:"controller_ref"`
	ReceiptID         uuid.UUID `json:"receipt_id"`
}

// BeginOperationResponse is returned by POST /runner-private-admissions/{id}/operations.
type BeginOperationResponse struct {
	SchemaVersion            int       `json:"schema_version"`
	OperationID              uuid.UUID `json:"operation_id"`
	AdmissionID              uuid.UUID `json:"admission_id"`
	AdmissionSHA256          string    `json:"admission_sha256"`
	State                    string    `json:"state"`
	CurrentState             string    `json:"current_state"`
	SwitchNotAfter           time.Time `json:"switch_not_after"`
	ReconcileDeadline        time.Time `json:"reconcile_deadline"`
	BaselineMetadataRevision int64     `json:"baseline_metadata_revision"`
	MetadataRevision         int64     `json:"metadata_revision"`
	ReceiptID                uuid.UUID `json:"receipt_id"`
	Replayed                 bool      `json:"replayed"`
}

// OperationResponse is the frozen recovery GET DTO returned by
// GET /{id}/operations/{op}, POST .../reconcile, and POST .../rollback.
type OperationResponse struct {
	SchemaVersion              int                       `json:"schema_version"`
	OperationID                uuid.UUID                 `json:"operation_id"`
	AdmissionID                uuid.UUID                 `json:"admission_id"`
	AdmissionSHA256            string                    `json:"admission_sha256"`
	State                      string                    `json:"state"`
	MetadataRevision           int64                     `json:"metadata_revision"`
	BaselineMetadataRevision   int64                     `json:"baseline_metadata_revision"`
	RollbackAnchorSHA256       string                    `json:"rollback_anchor_sha256"`
	SwitchNotAfter             time.Time                 `json:"switch_not_after"`
	ReconcileDeadline          time.Time                 `json:"reconcile_deadline"`
	InstallerReceiptArtifactID *uuid.UUID                `json:"installer_receipt_artifact_id"`
	RollbackReceiptArtifactID  *uuid.UUID                `json:"rollback_receipt_artifact_id"`
	ReceiptID                  uuid.UUID                 `json:"receipt_id"`
	CurrentVersion             string                    `json:"current_version"`
	CurrentCommit              string                    `json:"current_commit"`
	ReportedVersions           []string                  `json:"reported_versions"`
	Pending                    bool                      `json:"pending"`
	CurrentProvenance          *domain.PrivateProvenance `json:"current_provenance"`
	BaselineRestored           bool                      `json:"baseline_restored"`
	Before                     MetadataSnapshot          `json:"before"`
	After                      *MetadataSnapshot         `json:"after"`
	Receipts                   []ReceiptItem             `json:"receipts"`
	Replayed                   bool                      `json:"replayed,omitempty"`
}

// ReceiptGetResponse is returned by GET /{id}/receipts/{receipt_id}.
// A historical receipt is never new permission; current status is reported separately.
type ReceiptGetResponse struct {
	SchemaVersion          int               `json:"schema_version"`
	ReceiptID              uuid.UUID         `json:"receipt_id"`
	AdmissionID            uuid.UUID         `json:"admission_id"`
	AdmissionSHA256        string            `json:"admission_sha256"`
	OperationID            *uuid.UUID        `json:"operation_id"`
	Action                 string            `json:"action"`
	ActorID                *uuid.UUID        `json:"actor_id"`
	ActorType              string            `json:"actor_type"`
	State                  string            `json:"state"`
	CurrentAdmissionStatus string            `json:"current_admission_status"`
	CurrentOperationState  *string           `json:"current_operation_state"`
	AdmissionRevision      int64             `json:"admission_revision"`
	MetadataRevision       int64             `json:"metadata_revision"`
	ArtifactID             *uuid.UUID        `json:"artifact_id"`
	ArtifactSHA256         *string           `json:"artifact_sha256"`
	Before                 *MetadataSnapshot `json:"before"`
	After                  *MetadataSnapshot `json:"after"`
	CreatedAt              time.Time         `json:"created_at"`
}
