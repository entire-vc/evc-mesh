package privateadmission

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

const (
	SchemaVersion = 1

	PolicyModeProd = "prod"
	PolicyModeTest = "test"

	ProvenanceKindSourceArchive    = "private-source-archive"
	ProvenanceKindPrivateAdmission = "private-admission"

	SourceReviewScopeSource = "source"

	AdmissionStatusActive  = "active"
	AdmissionStatusRevoked = "revoked"

	OperationStateInstalling       = "installing"
	OperationStateInstalled        = "installed"
	OperationStateRecoveryRequired = "recovery_required"
	OperationStateRolledBack       = "rolled_back"

	ReceiptActionSubmit          = "submit"
	ReceiptActionPreflight       = "preflight"
	ReceiptActionBegin           = "begin"
	ReceiptActionReconcile       = "reconcile"
	ReceiptActionRollback        = "rollback"
	ReceiptActionRevoke          = "revoke"
	ReceiptActionDeadlineExpired = "deadline_expired"

	ReceiptKindInstall  = "install"
	ReceiptKindRollback = "rollback"
)

// SubjectPins locks a private admission policy to one exact reviewed release
// subject and baseline so even a configured issuer cannot admit an arbitrary
// release, review verdict, archive digest, or baseline through this API.
type SubjectPins struct {
	ReleaseVersion        string    `json:"release_version"`
	SourceCommit          string    `json:"source_commit"`
	ProjectPath           string    `json:"project_path"`
	MRIID                 int64     `json:"mr_iid"`
	MergedCommit          string    `json:"merged_commit"`
	SourceReviewCommentID uuid.UUID `json:"source_review_comment_id"`
	ArchiveSHA256         string    `json:"archive_sha256"`
	BaselineVersion       string    `json:"baseline_version"`
	BaselineSourceCommit  string    `json:"baseline_source_commit"`
}

// Policy is the operator-configured, default-disabled authorization policy for
// runner private bootstrap admissions on one Mesh instance.
type Policy struct {
	Mode                   string      `json:"mode"`
	InstanceBinding        string      `json:"instance_binding"`
	WorkspaceID            uuid.UUID   `json:"workspace_id"`
	ExtensionID            string      `json:"extension_id"`
	AllowedControllerRefs  []string    `json:"allowed_controller_refs"`
	IssuerID               uuid.UUID   `json:"issuer_id"`
	InstallerID            uuid.UUID   `json:"installer_id"`
	RecoveryOperatorID     uuid.UUID   `json:"recovery_operator_id"`
	ExpectedContractCardID uuid.UUID   `json:"expected_contract_card_id"`
	ExpectedOwnerCardID    uuid.UUID   `json:"expected_owner_card_id"`
	SubjectPins            SubjectPins `json:"subject_pins"`
	ExpectedAPIReadyRef    string      `json:"expected_api_ready_ref,omitempty"`
	SHA256                 string      `json:"-"`
}

// ParsePolicy validates a raw JSON policy document strictly. Any missing,
// malformed, unknown, or incomplete field fails closed so an incomplete
// configuration can never admit requests.
func ParsePolicy(raw []byte) (*Policy, error) {
	m, err := parseObject(raw)
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	allowedKeys := map[string]bool{
		"mode":                      true,
		"instance_binding":          true,
		"workspace_id":              true,
		"extension_id":              true,
		"allowed_controller_refs":   true,
		"issuer_id":                 true,
		"installer_id":              true,
		"recovery_operator_id":      true,
		"expected_contract_card_id": true,
		"expected_owner_card_id":    true,
		"subject_pins":              true,
		"expected_api_ready_ref":    true,
	}
	for k := range m {
		if !allowedKeys[k] {
			return nil, fmt.Errorf("runner private admission policy: unknown field %q", k)
		}
	}
	for _, req := range []string{
		"mode", "instance_binding", "workspace_id", "extension_id",
		"allowed_controller_refs", "issuer_id", "installer_id", "recovery_operator_id",
		"expected_contract_card_id", "expected_owner_card_id", "subject_pins",
	} {
		if _, ok := m[req]; !ok {
			return nil, fmt.Errorf("runner private admission policy: %s is required", req)
		}
	}

	mode, err := boundedStr(m, "mode", 16)
	if err != nil || (mode != PolicyModeProd && mode != PolicyModeTest) {
		return nil, fmt.Errorf("runner private admission policy: mode must be %q or %q", PolicyModeProd, PolicyModeTest)
	}
	instanceBinding, err := boundedStr(m, "instance_binding", 128)
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	workspaceID, err := uuidField(m, "workspace_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	extID, err := boundedStr(m, "extension_id", 64)
	if err != nil || extID != domain.RunnerExtensionID {
		return nil, fmt.Errorf("runner private admission policy: extension_id must be %q", domain.RunnerExtensionID)
	}

	rawRefs, ok := m["allowed_controller_refs"].([]any)
	if !ok || len(rawRefs) == 0 {
		return nil, fmt.Errorf("runner private admission policy: allowed_controller_refs must be a non-empty array")
	}
	seenRefs := make(map[string]bool, len(rawRefs))
	refs := make([]string, 0, len(rawRefs))
	for i, item := range rawRefs {
		s, ok := item.(string)
		if !ok || !validBoundedString(s, 128) {
			return nil, fmt.Errorf("runner private admission policy: allowed_controller_refs[%d] must be a valid non-empty string", i)
		}
		if seenRefs[s] {
			return nil, fmt.Errorf("runner private admission policy: duplicate controller_ref %q", s)
		}
		seenRefs[s] = true
		refs = append(refs, s)
	}
	sort.Strings(refs)

	issuerID, err := uuidField(m, "issuer_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	installerID, err := uuidField(m, "installer_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	recoveryID, err := uuidField(m, "recovery_operator_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	if issuerID == installerID || issuerID == recoveryID || installerID == recoveryID {
		return nil, fmt.Errorf("runner private admission policy: issuer_id, installer_id, and recovery_operator_id must be pairwise distinct")
	}

	expectedContract, err := uuidField(m, "expected_contract_card_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	expectedOwner, err := uuidField(m, "expected_owner_card_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	if expectedContract == expectedOwner {
		return nil, fmt.Errorf("runner private admission policy: expected_contract_card_id and expected_owner_card_id must be distinct")
	}

	pinsObj, err := objectField(m, "subject_pins")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	err = exactKeys(pinsObj, "subject_pins",
		"release_version", "source_commit", "project_path", "mr_iid", "merged_commit",
		"source_review_comment_id", "archive_sha256", "baseline_version", "baseline_source_commit",
	)
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	relVer, err := semverField(pinsObj, "release_version")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	srcCommit, err := sha40Field(pinsObj, "source_commit")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	projPath, err := boundedStr(pinsObj, "project_path", 256)
	if err != nil || !projectPathRE.MatchString(projPath) || strings.Contains(projPath, "..") {
		return nil, fmt.Errorf("runner private admission policy: subject_pins.project_path must be a valid group/project path")
	}
	mrIID, err := posIntField(pinsObj, "mr_iid")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	mergedCommit, err := sha40Field(pinsObj, "merged_commit")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	srCommentID, err := uuidField(pinsObj, "source_review_comment_id")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	archiveSHA, err := sha256Field(pinsObj, "archive_sha256")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	baseVer, err := semverField(pinsObj, "baseline_version")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}
	baseCommit, err := sha40Field(pinsObj, "baseline_source_commit")
	if err != nil {
		return nil, fmt.Errorf("runner private admission policy: %w", err)
	}

	var expectedAPIReadyRef string
	if v, exists := m["expected_api_ready_ref"]; exists && v != nil {
		expectedAPIReadyRef, err = boundedStr(m, "expected_api_ready_ref", 256)
		if err != nil {
			return nil, fmt.Errorf("runner private admission policy: %w", err)
		}
	}
	if mode == PolicyModeProd || expectedAPIReadyRef != "" {
		readyTaskID, _, refErr := ParseAPIReadyReference(expectedAPIReadyRef)
		if refErr != nil {
			return nil, fmt.Errorf("runner private admission policy: %w", refErr)
		}
		if readyTaskID != expectedContract {
			return nil, fmt.Errorf("runner private admission policy: API-ready receipt must belong to expected_contract_card_id")
		}
	}

	p := &Policy{
		Mode:                   mode,
		InstanceBinding:        instanceBinding,
		WorkspaceID:            workspaceID,
		ExtensionID:            extID,
		AllowedControllerRefs:  refs,
		IssuerID:               issuerID,
		InstallerID:            installerID,
		RecoveryOperatorID:     recoveryID,
		ExpectedContractCardID: expectedContract,
		ExpectedOwnerCardID:    expectedOwner,
		SubjectPins: SubjectPins{
			ReleaseVersion:        relVer,
			SourceCommit:          srcCommit,
			ProjectPath:           projPath,
			MRIID:                 mrIID,
			MergedCommit:          mergedCommit,
			SourceReviewCommentID: srCommentID,
			ArchiveSHA256:         archiveSHA,
			BaselineVersion:       baseVer,
			BaselineSourceCommit:  baseCommit,
		},
		ExpectedAPIReadyRef: expectedAPIReadyRef,
	}
	canonical, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	p.SHA256 = hex.EncodeToString(sum[:])
	return p, nil
}

// MatchSubject enforces the policy's mandatory contract/owner cards and exact
// release/review/archive/baseline pins against subj.
func (p *Policy) MatchSubject(subj Subject) error {
	if p == nil {
		return Unavailable("runner private admission policy is not configured")
	}
	if subj.ContractCardID != p.ExpectedContractCardID {
		return PinMismatch("contract_card_id does not match policy")
	}
	if subj.OwnerCardID != p.ExpectedOwnerCardID {
		return PinMismatch("owner_card_id does not match policy")
	}
	if subj.Release.Version != p.SubjectPins.ReleaseVersion {
		return PinMismatch("release.version does not match policy")
	}
	if subj.Release.SourceCommit != p.SubjectPins.SourceCommit {
		return PinMismatch("release.source_commit does not match policy")
	}
	if subj.Release.ProjectPath != p.SubjectPins.ProjectPath {
		return PinMismatch("release.project_path does not match policy")
	}
	if subj.Release.MRIID != p.SubjectPins.MRIID {
		return PinMismatch("release.mr_iid does not match policy")
	}
	if subj.Release.MergedCommit != p.SubjectPins.MergedCommit {
		return PinMismatch("release.merged_commit does not match policy")
	}
	if subj.SourceReview.CommentID != p.SubjectPins.SourceReviewCommentID {
		return PinMismatch("source_review.comment_id does not match policy")
	}
	if subj.Provenance.ArchiveSHA256 != p.SubjectPins.ArchiveSHA256 {
		return PinMismatch("provenance.archive_sha256 does not match policy")
	}
	if subj.Baseline.Version != p.SubjectPins.BaselineVersion {
		return PinMismatch("baseline.version does not match policy")
	}
	if subj.Baseline.SourceCommit != p.SubjectPins.BaselineSourceCommit {
		return PinMismatch("baseline.source_commit does not match policy")
	}
	return nil
}

func (p *Policy) IsIssuer(id uuid.UUID) bool {
	return p != nil && id != uuid.Nil && id == p.IssuerID
}

func (p *Policy) IsInstaller(id uuid.UUID) bool {
	return p != nil && id != uuid.Nil && id == p.InstallerID
}

func (p *Policy) IsRecoveryOperator(id uuid.UUID) bool {
	return p != nil && id != uuid.Nil && id == p.RecoveryOperatorID
}

func (p *Policy) CanRead(id uuid.UUID) bool {
	return p.IsIssuer(id) || p.IsInstaller(id) || p.IsRecoveryOperator(id)
}

func (p *Policy) CanRollback(id uuid.UUID) bool {
	return p.IsInstaller(id) || p.IsRecoveryOperator(id)
}

func (p *Policy) AllowsController(ref string) bool {
	return p != nil && slices.Contains(p.AllowedControllerRefs, ref)
}
