package domain

import (
	"encoding/hex"
	"fmt"
	"mime"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// SharedResultBinding is a distinct wire contract. It never substitutes for
// NamedResultBinding and conveys no source task/project access.
type SharedResultBinding struct {
	Version        int       `json:"version"`
	SourceTaskID   uuid.UUID `json:"source_task_id"`
	ExportID       uuid.UUID `json:"export_id"`
	ResultName     string    `json:"result_name"`
	ResultRevision int64     `json:"result_revision"`
	HeadSHA        string    `json:"head_sha"`
	PreviewRef     string    `json:"preview_ref"`
	ScopeSHA256    string    `json:"scope_sha256"`
	PublisherID    uuid.UUID `json:"publisher_id"`
	ReceiverID     uuid.UUID `json:"receiver_id"`
	EnvelopeSHA256 string    `json:"envelope_sha256"`
}

func (b SharedResultBinding) Validate() error {
	if b.Version != SharedResultVersion || b.SourceTaskID == uuid.Nil || b.ExportID == uuid.Nil ||
		b.PublisherID == uuid.Nil || b.ReceiverID == uuid.Nil || !sharedResultText(b.ResultName, 500) ||
		b.ResultRevision < 1 || !headSHA.MatchString(b.HeadSHA) || !sharedResultText(b.PreviewRef, 2048) ||
		!validResultPreview(b.PreviewRef) || !sharedResultDigest(b.ScopeSHA256) || !sharedResultDigest(b.EnvelopeSHA256) {
		return fmt.Errorf("invalid shared result binding")
	}
	return nil
}

// Envelope is stored as canonical bytes, not reconstructed from jsonb when
// previewed. It contains only data the disclosure owner explicitly consents to.
type SharedResultEnvelope struct {
	Version                  int                    `json:"version"`
	ExportID                 uuid.UUID              `json:"export_id"`
	SourceTaskID             uuid.UUID              `json:"source_task_id"`
	SourceProjectID          uuid.UUID              `json:"source_project_id"`
	WorkspaceID              uuid.UUID              `json:"workspace_id"`
	PublisherID              uuid.UUID              `json:"publisher_id"`
	SourceAssigneeGeneration int64                  `json:"source_assignee_generation"`
	ResultName               string                 `json:"result_name"`
	ResultRevision           int64                  `json:"result_revision"`
	HeadSHA                  string                 `json:"head_sha"`
	PreviewRef               string                 `json:"preview_ref"`
	Scope                    SharedResultScope      `json:"scope"`
	Outcome                  string                 `json:"outcome"`
	Provenance               SharedResultProvenance `json:"provenance"`
	Manifest                 []SharedResultArtifact `json:"manifest"`
}

// Scope names the exact permitted files. It cannot carry an implicit URL,
// source RBAC expansion, arbitrary metadata or a permission to install.
type SharedResultScope struct {
	Version      int      `json:"version"`
	Purpose      string   `json:"purpose"`
	AllowedFiles []string `json:"allowed_files"`
}

// Provenance records disclose opaque IDs and optional exact code heads. They
// cannot embed source comments, redirects, signed URLs or unbounded metadata.
type SharedResultProvenance struct {
	Version int                            `json:"version"`
	Records []SharedResultProvenanceRecord `json:"records"`
}

type SharedResultProvenanceRecord struct {
	Kind     string    `json:"kind"`
	RecordID uuid.UUID `json:"record_id"`
	HeadSHA  string    `json:"head_sha,omitempty"`
	Outcome  string    `json:"outcome"`
}

func (p SharedResultProvenance) Validate() error {
	if p.Version != SharedResultVersion || p.Records == nil || len(p.Records) > 32 {
		return fmt.Errorf("invalid sanitized shared result provenance")
	}
	seen := make(map[uuid.UUID]bool)
	for _, record := range p.Records {
		switch record.Kind {
		case "contract", "implementation", "review", "owner_decision", "installation":
		default:
			return fmt.Errorf("invalid shared result provenance kind")
		}
		if record.RecordID == uuid.Nil || seen[record.RecordID] ||
			(record.HeadSHA != "" && !headSHA.MatchString(record.HeadSHA)) ||
			(record.Outcome != "approved" && record.Outcome != "rejected") {
			return fmt.Errorf("invalid shared result provenance record")
		}
		seen[record.RecordID] = true
	}
	return nil
}

type SharedResultArtifact struct {
	ExportArtifactID uuid.UUID `json:"export_artifact_id"`
	SafeName         string    `json:"safe_name"`
	MediaType        string    `json:"media_type"`
	Size             int64     `json:"size"`
	ContentSHA256    string    `json:"content_sha256"`
}

// Content is an inline copy: callers cannot request a remote fetch or redirect.
type SharedResultContent struct {
	ExportArtifactID uuid.UUID `json:"export_artifact_id"`
	Content          []byte    `json:"content"`
}

func sharedResultText(s string, maxRunes int) bool {
	return utf8.ValidString(s) && s != "" && utf8.RuneCountInString(s) <= maxRunes
}

func sharedResultDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == s
}

func (e SharedResultEnvelope) Validate() error {
	if e.Version != SharedResultVersion || e.ExportID == uuid.Nil || e.SourceTaskID == uuid.Nil ||
		e.SourceProjectID == uuid.Nil || e.WorkspaceID == uuid.Nil || e.PublisherID == uuid.Nil ||
		e.SourceAssigneeGeneration < 1 || !sharedResultText(e.ResultName, 500) || e.ResultRevision < 1 ||
		!headSHA.MatchString(e.HeadSHA) || !sharedResultText(e.PreviewRef, 2048) || !validResultPreview(e.PreviewRef) ||
		(e.Outcome != "approved" && e.Outcome != "rejected") || len(e.Manifest) > SharedResultMaxFiles || e.Manifest == nil {
		return fmt.Errorf("invalid shared result envelope")
	}
	if e.Scope.Version != SharedResultVersion || e.Scope.Purpose != "owner_result" ||
		e.Scope.AllowedFiles == nil || len(e.Scope.AllowedFiles) != len(e.Manifest) {
		return fmt.Errorf("invalid shared result scope")
	}
	if err := e.Provenance.Validate(); err != nil {
		return err
	}
	var total int64
	ids, names := make(map[uuid.UUID]bool), make(map[string]bool)
	for _, file := range e.Manifest {
		mediaType, params, err := mime.ParseMediaType(file.MediaType)
		if file.ExportArtifactID == uuid.Nil || ids[file.ExportArtifactID] || names[file.SafeName] ||
			!sharedResultText(file.SafeName, 255) || strings.ContainsAny(file.SafeName, `/\\`) ||
			file.SafeName == "." || file.SafeName == ".." || strings.IndexFunc(file.SafeName, unicode.IsControl) >= 0 ||
			err != nil || len(file.MediaType) > 255 || mediaType != file.MediaType || strings.Count(mediaType, "/") != 1 || len(params) != 0 ||
			file.Size < 0 || file.Size > SharedResultMaxBytes || !sharedResultDigest(file.ContentSHA256) {
			return fmt.Errorf("invalid shared result attachment manifest")
		}
		ids[file.ExportArtifactID], names[file.SafeName] = true, true
		total += file.Size
	}
	if total > SharedResultMaxBytes {
		return fmt.Errorf("shared result content exceeds 1 MiB")
	}
	for _, name := range e.Scope.AllowedFiles {
		if !names[name] {
			return fmt.Errorf("shared result scope must name every permitted file once")
		}
		delete(names, name)
	}
	return nil
}

// Freeze sorts a copy of the manifest. Caller mutation cannot change the
// canonical envelope bytes or the exact scope digest returned here.
func (e SharedResultEnvelope) Freeze() (canonical []byte, envelopeDigest, scopeDigest string, err error) {
	if validationErr := e.Validate(); validationErr != nil {
		return nil, "", "", validationErr
	}
	e.Manifest = append([]SharedResultArtifact{}, e.Manifest...)
	sort.Slice(e.Manifest, func(i, j int) bool {
		return e.Manifest[i].ExportArtifactID.String() < e.Manifest[j].ExportArtifactID.String()
	})
	_, scopeDigest, err = SharedResultJSONDigest(e.Scope)
	if err != nil {
		return nil, "", "", err
	}
	canonical, envelopeDigest, err = SharedResultJSONDigest(e)
	return canonical, envelopeDigest, scopeDigest, err
}

// VerifyContent buffers and verifies the entire permitted set before any byte
// can be written to a receiver. It returns independent copies for the response.
func (e SharedResultEnvelope) VerifyContent(files []SharedResultContent) ([]SharedResultContent, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	if len(files) != len(e.Manifest) {
		return nil, fmt.Errorf("shared result content set mismatch")
	}
	byID := make(map[uuid.UUID][]byte, len(files))
	for _, file := range files {
		if _, exists := byID[file.ExportArtifactID]; exists || len(file.Content) > SharedResultMaxBytes {
			return nil, fmt.Errorf("invalid shared result content set")
		}
		byID[file.ExportArtifactID] = file.Content
	}
	out := make([]SharedResultContent, 0, len(files))
	for _, item := range e.Manifest {
		data, exists := byID[item.ExportArtifactID]
		if !exists || int64(len(data)) != item.Size || SharedResultSHA256(data) != item.ContentSHA256 {
			return nil, fmt.Errorf("shared result content integrity failure")
		}
		out = append(out, SharedResultContent{ExportArtifactID: item.ExportArtifactID, Content: append([]byte{}, data...)})
	}
	return out, nil
}

type SharedResultArm struct {
	On                  string              `json:"on"`
	DisclosureID        uuid.UUID           `json:"disclosure_id"`
	SharedResultBinding SharedResultBinding `json:"shared_result_binding"`
}

func (a SharedResultArm) Validate() error {
	if a.On != "shared_result" || a.DisclosureID == uuid.Nil {
		return fmt.Errorf("invalid shared result arm")
	}
	return a.SharedResultBinding.Validate()
}

type SharedResultClaim struct {
	Version                    int                 `json:"version"`
	DisclosureID               uuid.UUID           `json:"disclosure_id"`
	IntentID                   uuid.UUID           `json:"intent_id"`
	ExpectedRevision           int64               `json:"expected_revision"`
	ReceiverSessionID          string              `json:"receiver_session_id"`
	CheckoutGeneration         int64               `json:"checkout_generation"`
	ExpectedAuthorizationEpoch int64               `json:"expected_authorization_epoch"`
	Binding                    SharedResultBinding `json:"binding"`
}

func (c SharedResultClaim) Validate() error {
	if c.Version != SharedResultVersion || c.DisclosureID == uuid.Nil || c.IntentID == uuid.Nil || c.ExpectedRevision < 1 ||
		!sharedResultText(c.ReceiverSessionID, 200) || c.CheckoutGeneration < 1 || c.ExpectedAuthorizationEpoch < 1 {
		return fmt.Errorf("invalid shared result claim")
	}
	return c.Binding.Validate()
}

type SharedResultDeliveryRequest struct {
	Version                    int       `json:"version"`
	IntentID                   uuid.UUID `json:"intent_id"`
	ReceiverSessionID          string    `json:"receiver_session_id"`
	CheckoutGeneration         int64     `json:"checkout_generation"`
	ExpectedAuthorizationEpoch int64     `json:"expected_authorization_epoch"`
	OutboxEventID              uuid.UUID `json:"outbox_event_id"`
}

func (d SharedResultDeliveryRequest) Validate() error {
	if d.Version != SharedResultVersion || d.IntentID == uuid.Nil || d.OutboxEventID == uuid.Nil ||
		!sharedResultText(d.ReceiverSessionID, 200) || d.CheckoutGeneration < 1 || d.ExpectedAuthorizationEpoch < 1 {
		return fmt.Errorf("invalid shared result delivery request")
	}
	return nil
}

type SharedResultReceipt struct {
	ID                 uuid.UUID             `json:"id"`
	TaskID             uuid.UUID             `json:"task_id"`
	AgentID            uuid.UUID             `json:"agent_id"`
	Kind               string                `json:"kind"`
	DisclosureID       uuid.UUID             `json:"disclosure_id"`
	ReceiverSessionID  string                `json:"receiver_session_id"`
	CheckoutGeneration int64                 `json:"checkout_generation"`
	Binding            SharedResultBinding   `json:"shared_result_binding"`
	Snapshot           SharedResultSnapshot  `json:"shared_result_snapshot"`
	Manifest           *SharedResultManifest `json:"shared_result_manifest,omitempty"`
}

type SharedResultSnapshot struct {
	Version            int    `json:"version"`
	Revision           int64  `json:"revision"`
	State              string `json:"state"`
	EnvelopeSHA256     string `json:"envelope_sha256"`
	AuthorizationEpoch int64  `json:"authorization_epoch"`
}

type SharedResultArtifactDigest struct {
	ArtifactID uuid.UUID `json:"artifact_id"`
	SHA256     string    `json:"sha256"`
	SizeBytes  int64     `json:"size_bytes"`
}

type SharedResultManifest struct {
	Version               int                          `json:"version"`
	WaitID                uuid.UUID                    `json:"wait_id"`
	ReceiverTaskID        uuid.UUID                    `json:"receiver_task_id"`
	ReceiverID            uuid.UUID                    `json:"receiver_id"`
	DisclosureID          uuid.UUID                    `json:"disclosure_id"`
	ExportID              uuid.UUID                    `json:"export_id"`
	IntentID              uuid.UUID                    `json:"intent_id"`
	ReceiverSessionID     string                       `json:"receiver_session_id"`
	CheckoutGeneration    int64                        `json:"checkout_generation"`
	AuthorizationEpoch    int64                        `json:"authorization_epoch"`
	AuthorityGeneration   int64                        `json:"authority_generation"`
	OwnerConsentReceiptID uuid.UUID                    `json:"owner_consent_receipt_id"`
	Revision              int64                        `json:"revision"`
	OutboxEventID         uuid.UUID                    `json:"outbox_event_id"`
	Binding               SharedResultBinding          `json:"binding"`
	Outcome               string                       `json:"outcome"`
	Artifacts             []SharedResultArtifactDigest `json:"artifacts"`
}

type SharedResultReleasedArtifact struct {
	ArtifactID    uuid.UUID `json:"artifact_id"`
	ContentBase64 []byte    `json:"content_base64"`
}

type SharedResultDelivery struct {
	Version         int                            `json:"version"`
	State           string                         `json:"state"`
	DeliveryEventID uuid.UUID                      `json:"delivery_event_id"`
	Manifest        SharedResultManifest           `json:"manifest"`
	Envelope        SharedResultEnvelope           `json:"envelope"`
	Artifacts       []SharedResultReleasedArtifact `json:"artifacts"`
}

type SharedResultTombstone struct {
	WaitID       uuid.UUID `json:"wait_id"`
	DisclosureID uuid.UUID `json:"disclosure_id"`
	State        string    `json:"state"`
}

func (s SharedResultSnapshot) Validate() error {
	if s.Version != SharedResultVersion || s.Revision < 1 || s.AuthorizationEpoch < 1 || !sharedResultDigest(s.EnvelopeSHA256) {
		return fmt.Errorf("invalid shared result snapshot")
	}
	switch s.State {
	case "pending", "approved", "rejected", "conflict", "error", "revoked", "cancelled", "superseded":
		return nil
	default:
		return fmt.Errorf("invalid shared result snapshot state")
	}
}

func (r SharedResultReceipt) Validate() error {
	if r.ID == uuid.Nil || r.TaskID == uuid.Nil || r.AgentID == uuid.Nil || r.DisclosureID == uuid.Nil ||
		r.Kind != "shared_result" || !sharedResultText(r.ReceiverSessionID, 200) || r.CheckoutGeneration < 1 ||
		r.AgentID != r.Binding.ReceiverID || r.Snapshot.EnvelopeSHA256 != r.Binding.EnvelopeSHA256 {
		return fmt.Errorf("invalid shared result receipt")
	}
	if err := r.Binding.Validate(); err != nil {
		return err
	}
	if err := r.Snapshot.Validate(); err != nil {
		return err
	}
	if r.Manifest != nil {
		m := r.Manifest
		if m.WaitID != r.ID || m.ReceiverTaskID != r.TaskID || m.ReceiverID != r.AgentID || m.DisclosureID != r.DisclosureID ||
			m.ReceiverSessionID != r.ReceiverSessionID || m.CheckoutGeneration != r.CheckoutGeneration || m.Binding != r.Binding {
			return fmt.Errorf("shared result receipt manifest mismatch")
		}
		return m.Validate()
	}
	return nil
}

func (m SharedResultManifest) Validate() error {
	if m.Version != SharedResultVersion || m.WaitID == uuid.Nil || m.ReceiverTaskID == uuid.Nil ||
		m.ReceiverID == uuid.Nil || m.DisclosureID == uuid.Nil || m.ExportID == uuid.Nil || m.IntentID == uuid.Nil ||
		m.OwnerConsentReceiptID == uuid.Nil || m.OutboxEventID == uuid.Nil ||
		!sharedResultText(m.ReceiverSessionID, 200) || m.CheckoutGeneration < 1 || m.AuthorizationEpoch < 1 ||
		m.AuthorityGeneration < 1 || m.Revision < 1 || m.ReceiverID != m.Binding.ReceiverID || m.ExportID != m.Binding.ExportID ||
		(m.Outcome != "approved" && m.Outcome != "rejected") || m.Artifacts == nil || len(m.Artifacts) > SharedResultMaxFiles {
		return fmt.Errorf("invalid shared result manifest")
	}
	if err := m.Binding.Validate(); err != nil {
		return err
	}
	var total int64
	seen := make(map[uuid.UUID]bool)
	for i, artifact := range m.Artifacts {
		if artifact.ArtifactID == uuid.Nil || seen[artifact.ArtifactID] || !sharedResultDigest(artifact.SHA256) ||
			artifact.SizeBytes < 0 || artifact.SizeBytes > SharedResultMaxBytes ||
			(i > 0 && m.Artifacts[i-1].ArtifactID.String() >= artifact.ArtifactID.String()) {
			return fmt.Errorf("invalid shared result manifest artifacts")
		}
		seen[artifact.ArtifactID] = true
		total += artifact.SizeBytes
	}
	if total > SharedResultMaxBytes {
		return fmt.Errorf("shared result manifest exceeds 1 MiB")
	}
	return nil
}

// Validate checks the whole released projection, including the canonical
// envelope and every byte. A successful response must not authorize a partial
// projection merely because one attachment or its HTTP request succeeded.
func (d SharedResultDelivery) Validate() error {
	if d.Version != SharedResultVersion || d.State != "released" || d.DeliveryEventID == uuid.Nil {
		return fmt.Errorf("invalid shared result delivery")
	}
	if err := d.Manifest.Validate(); err != nil {
		return err
	}
	_, envelopeDigest, scopeDigest, err := d.Envelope.Freeze()
	if err != nil {
		return err
	}
	_, receivedDigest, err := SharedResultJSONDigest(d.Envelope)
	if err != nil || receivedDigest != envelopeDigest {
		return fmt.Errorf("shared result delivery envelope is not the frozen projection")
	}
	b, e := d.Manifest.Binding, d.Envelope
	if b.EnvelopeSHA256 != envelopeDigest || b.ScopeSHA256 != scopeDigest || b.ExportID != e.ExportID ||
		b.SourceTaskID != e.SourceTaskID || b.PublisherID != e.PublisherID || b.ResultName != e.ResultName ||
		b.ResultRevision != e.ResultRevision || b.HeadSHA != e.HeadSHA || b.PreviewRef != e.PreviewRef ||
		d.Manifest.Outcome != e.Outcome || len(d.Manifest.Artifacts) != len(e.Manifest) {
		return fmt.Errorf("shared result delivery binding mismatch")
	}
	byID := make(map[uuid.UUID]SharedResultArtifact, len(e.Manifest))
	for _, artifact := range e.Manifest {
		byID[artifact.ExportArtifactID] = artifact
	}
	for _, artifact := range d.Manifest.Artifacts {
		file, ok := byID[artifact.ArtifactID]
		if !ok || file.ContentSHA256 != artifact.SHA256 || file.Size != artifact.SizeBytes {
			return fmt.Errorf("shared result delivery manifest mismatch")
		}
	}
	files := make([]SharedResultContent, len(d.Artifacts))
	for i, artifact := range d.Artifacts {
		files[i] = SharedResultContent{ExportArtifactID: artifact.ArtifactID, Content: artifact.ContentBase64}
	}
	_, err = e.VerifyContent(files)
	return err
}

func (t SharedResultTombstone) Validate() error {
	if t.WaitID == uuid.Nil || t.DisclosureID == uuid.Nil {
		return fmt.Errorf("invalid shared result tombstone")
	}
	switch t.State {
	case "revoked", "cancelled", "superseded", "conflict", "error":
		return nil
	default:
		return fmt.Errorf("invalid shared result tombstone state")
	}
}
