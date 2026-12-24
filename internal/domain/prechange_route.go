package domain

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	CodePrechangeV2Required         = "prechange_v2_required"
	CodePrechangeProofInvalid       = "prechange_ops_proof_invalid"
	CodeArtifactHeadlessUnavailable = "artifact_headless_route_unavailable"

	// PrechangeArtifactHeadlessCapability must be configured on the admitted
	// profile and advertised by its authenticated, current controller.
	PrechangeArtifactHeadlessCapability = "mesh-artifact-headless"
)

type PrechangeProof struct {
	ArtifactID           uuid.UUID `json:"artifact_id" db:"artifact_id"`
	ArtifactSHA256       string    `json:"artifact_sha256" db:"artifact_sha256"`
	Repo                 string    `json:"repo" db:"repo"`
	HeadSHA              string    `json:"head_sha" db:"head_sha"`
	BaseSHA              *string   `json:"base_sha" db:"base_sha"`
	ProvenanceRevision   string    `json:"provenance_revision" db:"provenance_revision"`
	RequiresMeshArtifact bool      `json:"requires_mesh_artifact" db:"requires_mesh_artifact"`
}

type PrechangeReviewContract struct {
	PrechangeProof
	SourceTaskID uuid.UUID `json:"source_task_id"`
	ProjectID    uuid.UUID `json:"project_id"`
	WorkspaceID  uuid.UUID `json:"workspace_id"`
}

type PrechangeRouteInput struct {
	PrechangeProof
	Version            int             `json:"version" db:"version"`
	AuthorID           uuid.UUID       `json:"author_id" db:"author_id"`
	AuthorLane         string          `json:"author_lane" db:"author_lane"`
	ReviewerID         uuid.UUID       `json:"reviewer_id" db:"reviewer_id"`
	ReviewerLane       string          `json:"reviewer_lane" db:"reviewer_lane"`
	ProfileID          string          `json:"profile_id" db:"profile_id"`
	AccountRef         string          `json:"account_ref" db:"account_ref"`
	Harness            string          `json:"harness" db:"harness"`
	ExecKind           string          `json:"exec_kind" db:"exec_kind"`
	Provider           string          `json:"provider" db:"provider"`
	Family             string          `json:"family" db:"family"`
	BindingFingerprint string          `json:"binding_fingerprint" db:"binding_fingerprint"`
	PrechangeDigest    string          `json:"prechange_digest" db:"prechange_digest"`
	Metadata           json.RawMessage `json:"metadata" db:"metadata"`
}

type PrechangeRoute struct {
	PrechangeRouteInput
	ID           uuid.UUID  `json:"id" db:"id"`
	TaskID       uuid.UUID  `json:"task_id" db:"task_id"`
	WorkspaceID  uuid.UUID  `json:"workspace_id" db:"workspace_id"`
	ProjectID    uuid.UUID  `json:"project_id" db:"project_id"`
	State        string     `json:"state" db:"state"`
	CreatedAt    time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at" db:"updated_at"`
	ClosedAt     *time.Time `json:"closed_at" db:"closed_at"`
	ClosedReason *string    `json:"closed_reason" db:"closed_reason"`
}

var (
	prechangeCommitSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)
	prechangeDigest    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	prechangeRepo      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	prechangeField     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

func (p PrechangeProof) Valid() bool {
	return p.ArtifactID != uuid.Nil && prechangeRepo.MatchString(p.Repo) &&
		!strings.Contains("/"+p.Repo+"/", "/../") && prechangeCommitSHA.MatchString(p.HeadSHA) &&
		prechangeDigest.MatchString(p.ArtifactSHA256) && prechangeDigest.MatchString(p.ProvenanceRevision) &&
		(p.BaseSHA == nil || (*p.BaseSHA != p.HeadSHA && prechangeCommitSHA.MatchString(*p.BaseSHA)))
}

func (in PrechangeRouteInput) Valid() bool {
	return in.Version == 2 && in.PrechangeProof.Valid() &&
		in.AuthorID != uuid.Nil && in.ReviewerID != uuid.Nil && in.AuthorID != in.ReviewerID &&
		strings.TrimSpace(in.AuthorLane) != "" && strings.TrimSpace(in.ReviewerLane) != "" &&
		strings.TrimSpace(in.ProfileID) != "" && strings.TrimSpace(in.AccountRef) != "" &&
		strings.TrimSpace(in.Harness) != "" && strings.TrimSpace(in.ExecKind) != "" &&
		strings.TrimSpace(in.Provider) != "" && strings.TrimSpace(in.Family) != "" &&
		strings.TrimSpace(in.BindingFingerprint) != "" && prechangeDigest.MatchString(in.PrechangeDigest)
}

func InvalidPrechangeProof(message string) *OutcomeError {
	return NewOutcomeError(CodePrechangeProofInvalid, message)
}

// ParsePrechangeReview reads the compact contract JSON from the evidence.
func ParsePrechangeReview(evidence string) (*PrechangeReviewContract, error) {
	const prefix = "Prechange-ops-review:"
	if !strings.Contains(evidence, prefix) && !strings.Contains(evidence, "Unreviewed-delivery: exact PRE-CHANGE artifact") {
		return nil, nil
	}
	versionRequired := func() error {
		return NewOutcomeError(CodePrechangeV2Required, "Use your routing tool to generate a valid PRE-CHANGE v2 contract and submit its Prechange-ops-review line")
	}
	var raw string
	found := false
	for line := range strings.SplitSeq(evidence, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			if found {
				return nil, versionRequired()
			}
			found = true
			raw = strings.TrimSpace(rest)
		}
	}
	fields := prechangeReviewFields(raw)
	if string(fields["version"]) != "2" {
		return nil, versionRequired()
	}
	if flag, ok := fields["requires_mesh_artifact"]; ok && string(flag) != "true" && string(flag) != "false" {
		return nil, InvalidPrechangeProof("PRE-CHANGE v2 requires_mesh_artifact must be a boolean")
	}
	var contract PrechangeReviewContract
	if json.Unmarshal([]byte(raw), &contract) != nil || !contract.Valid() ||
		contract.SourceTaskID == uuid.Nil || contract.ProjectID == uuid.Nil {
		return nil, InvalidPrechangeProof("PRE-CHANGE v2 needs source_task_id, project_id, repo, head_sha, artifact_id, artifact_sha256 and provenance_revision")
	}
	return &contract, nil
}

// Require a single object with unambiguous canonical keys. The producer
// includes additional routing fields that the finish endpoint does not use.
func prechangeReviewFields(raw string) map[string]json.RawMessage {
	decoder := json.NewDecoder(strings.NewReader(raw))
	if opening, err := decoder.Token(); err != nil || opening != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil
		}
		name, ok := key.(string)
		if !ok || !prechangeField.MatchString(name) || fields[name] != nil {
			return nil
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil
		}
		fields[name] = value
	}
	if closing, err := decoder.Token(); err != nil || closing != json.Delim('}') || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil
	}
	return fields
}
