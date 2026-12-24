package domain

import (
	"fmt"

	"github.com/google/uuid"
)

// Every publication mutation uses an Idempotency-Key UUID header. Actor,
// workspace, export/artifact IDs, generations and digests are server assigned.
type SharedResultStageRequest struct {
	Version        int                     `json:"version"`
	ResultName     string                  `json:"result_name"`
	ResultRevision int64                   `json:"result_revision"`
	HeadSHA        string                  `json:"head_sha"`
	PreviewRef     string                  `json:"preview_ref"`
	Scope          SharedResultScope       `json:"scope"`
	Outcome        string                  `json:"outcome"`
	Provenance     SharedResultProvenance  `json:"provenance"`
	Files          []SharedResultStageFile `json:"files"`
}

type SharedResultStageFile struct {
	SafeName      string `json:"safe_name"`
	MediaType     string `json:"media_type"`
	ContentBase64 []byte `json:"content_base64"`
}

func (s SharedResultStageRequest) Validate() error {
	id := uuid.UUID{1}
	_, _, err := s.Materialize(id, id, id, id, id, 1)
	return err
}

// Materialize copies and validates the whole request before storage. Callers
// supply only authenticated, locked source coordinates and generated IDs.
func (s SharedResultStageRequest) Materialize(export, source, project, workspace, publisher uuid.UUID, generation int64) (SharedResultEnvelope, []SharedResultContent, error) {
	e := SharedResultEnvelope{Version: s.Version, ExportID: export, SourceTaskID: source, SourceProjectID: project,
		WorkspaceID: workspace, PublisherID: publisher, SourceAssigneeGeneration: generation,
		ResultName: s.ResultName, ResultRevision: s.ResultRevision, HeadSHA: s.HeadSHA, PreviewRef: s.PreviewRef,
		Scope: s.Scope, Outcome: s.Outcome, Provenance: s.Provenance, Manifest: make([]SharedResultArtifact, 0, len(s.Files))}
	files := make([]SharedResultContent, 0, len(s.Files))
	if s.Files == nil || len(s.Files) > SharedResultMaxFiles {
		return SharedResultEnvelope{}, nil, fmt.Errorf("invalid shared result files")
	}
	for _, file := range s.Files {
		id := uuid.New()
		e.Manifest = append(e.Manifest, SharedResultArtifact{ExportArtifactID: id, SafeName: file.SafeName,
			MediaType: file.MediaType, Size: int64(len(file.ContentBase64)), ContentSHA256: SharedResultSHA256(file.ContentBase64)})
		files = append(files, SharedResultContent{ExportArtifactID: id, Content: append([]byte{}, file.ContentBase64...)})
	}
	if err := e.Validate(); err != nil {
		return SharedResultEnvelope{}, nil, err
	}
	return e, files, nil
}

type SharedResultStaged struct {
	Version        int       `json:"version"`
	ExportID       uuid.UUID `json:"export_id"`
	EnvelopeSHA256 string    `json:"envelope_sha256"`
	ScopeSHA256    string    `json:"scope_sha256"`
}

type SharedResultPreview struct {
	Version        int                  `json:"version"`
	Envelope       SharedResultEnvelope `json:"envelope"`
	EnvelopeSHA256 string               `json:"envelope_sha256"`
	ScopeSHA256    string               `json:"scope_sha256"`
}

// The content routes return a JSON envelope of exact bytes (base64), never a
// source artifact URL or redirect. The entire set is verified before response.
type SharedResultContentPreview struct {
	Version       int       `json:"version"`
	ArtifactID    uuid.UUID `json:"artifact_id"`
	ContentBase64 []byte    `json:"content_base64"`
	SHA256        string    `json:"sha256"`
	SizeBytes     int64     `json:"size_bytes"`
}

type SharedResultConsentRequest struct {
	Version                    int        `json:"version"`
	EnvelopeSHA256             string     `json:"envelope_sha256"`
	ScopeSHA256                string     `json:"scope_sha256"`
	ReceiverID                 uuid.UUID  `json:"receiver_id"`
	ReceiverTaskID             uuid.UUID  `json:"receiver_task_id"`
	ExpectedReceiverGeneration int64      `json:"expected_receiver_generation"`
	OwnerDecisionID            uuid.UUID  `json:"owner_decision_id"`
	SupersedesGrantID          *uuid.UUID `json:"supersedes_grant_id,omitempty"`
}

func (s SharedResultConsentRequest) Validate() error {
	if s.Version != SharedResultVersion || !sharedResultDigest(s.EnvelopeSHA256) || !sharedResultDigest(s.ScopeSHA256) ||
		s.ReceiverID == uuid.Nil || s.ReceiverTaskID == uuid.Nil || s.ExpectedReceiverGeneration < 1 || s.OwnerDecisionID == uuid.Nil ||
		(s.SupersedesGrantID != nil && *s.SupersedesGrantID == uuid.Nil) {
		return fmt.Errorf("invalid shared result consent")
	}
	return nil
}

type SharedResultGrantMutation struct {
	Version                    int    `json:"version"`
	EnvelopeSHA256             string `json:"envelope_sha256"`
	ScopeSHA256                string `json:"scope_sha256"`
	ExpectedAuthorizationEpoch int64  `json:"expected_authorization_epoch"`
}

func (s SharedResultGrantMutation) Validate() error {
	if s.Version != SharedResultVersion || !sharedResultDigest(s.EnvelopeSHA256) ||
		!sharedResultDigest(s.ScopeSHA256) || s.ExpectedAuthorizationEpoch < 1 {
		return fmt.Errorf("invalid shared result grant mutation")
	}
	return nil
}

// Revoked inspections omit envelope; consent provenance is never returned
// outside the explicitly approved envelope. No owner decision links leak here.
type SharedResultDisclosure struct {
	Version                    int                   `json:"version"`
	DisclosureID               uuid.UUID             `json:"disclosure_id"`
	ExportID                   uuid.UUID             `json:"export_id"`
	ReceiverID                 uuid.UUID             `json:"receiver_id"`
	ReceiverTaskID             uuid.UUID             `json:"receiver_task_id"`
	State                      string                `json:"state"`
	AuthorizationEpoch         int64                 `json:"authorization_epoch"`
	AuthorityGeneration        int64                 `json:"authority_generation"`
	OwnerConsentReceiptID      uuid.UUID             `json:"owner_consent_receipt_id"`
	ExpectedReceiverGeneration int64                 `json:"expected_receiver_generation"`
	EnvelopeSHA256             string                `json:"envelope_sha256"`
	ScopeSHA256                string                `json:"scope_sha256"`
	Envelope                   *SharedResultEnvelope `json:"envelope,omitempty"`
}

type SharedResultWaitRequest struct {
	On                  string              `json:"on"`
	DisclosureID        uuid.UUID           `json:"disclosure_id"`
	SharedResultBinding SharedResultBinding `json:"shared_result_binding"`
	SessionID           string              `json:"session_id"`
	TurnID              string              `json:"turn_id,omitempty"`
	Note                string              `json:"note,omitempty"`
}

func (s SharedResultWaitRequest) Validate() error {
	if !sharedResultText(s.SessionID, 200) || len(s.TurnID) > 200 || len(s.Note) > 4096 {
		return fmt.Errorf("invalid shared result wait session")
	}
	return (SharedResultArm{On: s.On, DisclosureID: s.DisclosureID, SharedResultBinding: s.SharedResultBinding}).Validate()
}

// Shared waits retain the existing command outer response and own-task
// coordinates. Wait is a narrow receipt rather than the legacy TaskWait DTO.
type SharedResultAcceptedWait struct {
	Outcome   TurnOutcome         `json:"outcome"`
	Wait      SharedResultReceipt `json:"wait"`
	CommentID uuid.UUID           `json:"comment_id"`
	Task      TurnCommandTask     `json:"task"`
	Released  bool                `json:"released"`
}

type SharedResultResolveRequest struct {
	Resolution        string             `json:"resolution"`
	SharedResultClaim *SharedResultClaim `json:"shared_result_claim,omitempty"`
}

func (s SharedResultResolveRequest) Validate() error {
	if s.Resolution == "cancelled" && s.SharedResultClaim == nil {
		return nil
	}
	if s.Resolution != "met" || s.SharedResultClaim == nil {
		return fmt.Errorf("shared result resolution requires proof")
	}
	return s.SharedResultClaim.Validate()
}

type SharedResultCapabilities struct {
	Version          int    `json:"version"`
	Capability       string `json:"capability"`
	Enabled          bool   `json:"enabled"`
	Canonicalization string `json:"canonicalization"`
	MaxContentBytes  int64  `json:"max_content_bytes"`
	MaxFiles         int    `json:"max_files"`
}

func NewSharedResultCapabilities(capability, exposure bool) SharedResultCapabilities {
	return SharedResultCapabilities{Version: SharedResultVersion, Capability: "shared_result", Enabled: capability && exposure,
		Canonicalization: "mesh_shared_result_v1", MaxContentBytes: SharedResultMaxBytes, MaxFiles: SharedResultMaxFiles}
}

func (s SharedResultStaged) Validate() error {
	if s.Version != SharedResultVersion || s.ExportID == uuid.Nil || !sharedResultDigest(s.EnvelopeSHA256) || !sharedResultDigest(s.ScopeSHA256) {
		return fmt.Errorf("invalid shared result staged receipt")
	}
	return nil
}

func (s SharedResultPreview) Validate() error {
	_, digest, scope, err := s.Envelope.Freeze()
	if err != nil {
		return err
	}
	_, received, err := SharedResultJSONDigest(s.Envelope)
	if err != nil || received != digest || s.Version != SharedResultVersion || digest != s.EnvelopeSHA256 || scope != s.ScopeSHA256 {
		return fmt.Errorf("invalid shared result preview digest")
	}
	return nil
}

func (s SharedResultContentPreview) Validate() error {
	if s.Version != SharedResultVersion || s.ArtifactID == uuid.Nil || s.ContentBase64 == nil ||
		s.SizeBytes < 0 || s.SizeBytes > SharedResultMaxBytes || s.SizeBytes != int64(len(s.ContentBase64)) ||
		!sharedResultDigest(s.SHA256) || s.SHA256 != SharedResultSHA256(s.ContentBase64) {
		return fmt.Errorf("invalid shared result content preview")
	}
	return nil
}

func (s SharedResultDisclosure) Validate() error {
	if s.Version != SharedResultVersion || s.DisclosureID == uuid.Nil || s.ExportID == uuid.Nil || s.ReceiverID == uuid.Nil ||
		s.ReceiverTaskID == uuid.Nil || s.OwnerConsentReceiptID == uuid.Nil || s.AuthorizationEpoch < 1 ||
		s.AuthorityGeneration < 1 || s.ExpectedReceiverGeneration < 1 ||
		!sharedResultDigest(s.EnvelopeSHA256) || !sharedResultDigest(s.ScopeSHA256) {
		return fmt.Errorf("invalid shared result disclosure")
	}
	switch s.State {
	case "authorized", "active":
		if s.Envelope == nil || s.Envelope.ExportID != s.ExportID {
			return fmt.Errorf("shared result disclosure requires exact envelope")
		}
		return (SharedResultPreview{Version: s.Version, Envelope: *s.Envelope, EnvelopeSHA256: s.EnvelopeSHA256, ScopeSHA256: s.ScopeSHA256}).Validate()
	case "revoked":
		if s.Envelope != nil {
			return fmt.Errorf("revoked shared result disclosure has content")
		}
		return nil
	default:
		return fmt.Errorf("invalid shared result disclosure state")
	}
}

func (s SharedResultAcceptedWait) Validate() error {
	if !s.Released || s.CommentID == uuid.Nil || s.Outcome.ID == uuid.Nil || s.Outcome.Kind != TurnOutcomeWait ||
		s.Outcome.WaitID == nil || *s.Outcome.WaitID != s.Wait.ID || s.Outcome.TaskID != s.Wait.TaskID ||
		s.Outcome.AgentID != s.Wait.AgentID || s.Outcome.SessionID == nil || *s.Outcome.SessionID != s.Wait.ReceiverSessionID ||
		!s.Outcome.WaitServerObserved || s.Task.ID != s.Wait.TaskID || s.Task.AssigneeID == nil || *s.Task.AssigneeID != s.Wait.AgentID {
		return fmt.Errorf("invalid shared result accepted wait")
	}
	return s.Wait.Validate()
}

func (s SharedResultCapabilities) Validate() error {
	if s.Version != SharedResultVersion || s.Capability != "shared_result" || s.Canonicalization != "mesh_shared_result_v1" ||
		s.MaxContentBytes != SharedResultMaxBytes || s.MaxFiles != SharedResultMaxFiles {
		return fmt.Errorf("unsupported shared result capability")
	}
	return nil
}
