package domain

import (
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

const RuntimeStageTTLSeconds = 120

var (
	RuntimeGeminiAPIProfile    = envOrDefault("MESH_RUNTIME_GEMINI_API_PROFILE", "google/gemini/api")
	RuntimeGeminiAPIAccount    = envOrDefault("MESH_RUNTIME_GEMINI_API_ACCOUNT", "google/gemini")
	RuntimeGeminiNativeAccount = envOrDefault("MESH_RUNTIME_GEMINI_NATIVE_ACCOUNT", "google-native")
)

// RuntimeGeminiAPIProfileValue returns the active Gemini API profile ID,
// honoring MESH_RUNTIME_GEMINI_API_PROFILE when set in the environment.
func RuntimeGeminiAPIProfileValue() string {
	if v := strings.TrimSpace(os.Getenv("MESH_RUNTIME_GEMINI_API_PROFILE")); v != "" {
		return v
	}
	return RuntimeGeminiAPIProfile
}

var runtimeStageSourceRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,255}$`)
var runtimeStageDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type RuntimeStageCatalog struct {
	CatalogRevision int64  `json:"catalog_revision"`
	CatalogDigest   string `json:"catalog_digest"`
}

type RuntimeStageFence struct {
	RuntimeStageCatalog
	AdmissionRevision int64 `json:"admission_revision"`
}

// RuntimeStageQuery contains the exact reservation expectations and QA subject.
// The lane is the binding ref. The agent ID is verified against the credential.
type RuntimeStageQuery struct {
	Lane             string            `json:"lane"`
	AgentID          uuid.UUID         `json:"agent_id"`
	TaskID           uuid.UUID         `json:"task_id"`
	ArtifactID       string            `json:"artifact_id,omitempty"`
	ArtifactRevision string            `json:"artifact_revision,omitempty"`
	ProfileID        string            `json:"profile_id"`
	Fence            RuntimeStageFence `json:"fence"`
	ProfileRevision  string            `json:"profile_revision"`
	PoolSetDigest    string            `json:"pool_set_digest"`
}

func (q RuntimeStageQuery) Valid() bool {
	qaValid := (q.ArtifactID == "" && q.ArtifactRevision == "") ||
		(q.ArtifactID == q.TaskID.String() && IsFullCommitSHA(q.ArtifactRevision))
	return ValidRuntimeRef(q.Lane) && q.AgentID != uuid.Nil && q.TaskID != uuid.Nil && qaValid &&
		q.ProfileID == RuntimeGeminiAPIProfileValue() && q.Fence.Valid() &&
		q.Fence.AdmissionRevision > 0 && q.ProfileRevision == RuntimeProfileRevision(q.Fence.CatalogRevision) &&
		runtimeStageDigest.MatchString(q.PoolSetDigest)
}

func (c RuntimeStageCatalog) Valid() bool {
	return c.CatalogRevision > 0 && runtimeStageDigest.MatchString(c.CatalogDigest)
}

type RuntimeStageEvidenceWindow struct {
	SourceRef  string `json:"source_ref"`
	ObservedAt int64  `json:"observed_at"`
	ValidUntil int64  `json:"valid_until"`
}

func (w RuntimeStageEvidenceWindow) Fresh(now time.Time, maxAge int) bool {
	sec := now.Unix()
	return runtimeStageSourceRef.MatchString(w.SourceRef) &&
		w.ObservedAt >= sec-int64(maxAge) && w.ObservedAt <= sec &&
		w.ValidUntil > sec && w.ValidUntil <= w.ObservedAt+RuntimeStageTTLSeconds
}

// The native observer supplies one observation time for the account and all
// included pools. A missing pool or an unknown state makes the stage incomplete.
type RuntimeStageNativeReport struct {
	RuntimeStageEvidenceWindow
	RuntimeStageCatalog
	ProfileID          string            `json:"profile_id"`
	ExternalAccountRef string            `json:"external_account_ref"`
	ExactAccountReady  bool              `json:"exact_account_ready"`
	AuthStatus         string            `json:"auth_status"`
	Pools              map[string]string `json:"pools"`
}

type RuntimeStageSpendReport struct {
	RuntimeStageEvidenceWindow
	Query       RuntimeStageQuery `json:"query"`
	SpendStatus string            `json:"spend_status"`
}

type RuntimeStagePoolEvidence struct {
	PoolID     string `json:"pool_id"`
	Status     string `json:"status"`
	ObservedAt int64  `json:"observed_at"`
}

// APIProfilePools is encoded as [[profile_id,[pool_id,...]]], matching StageReceipt.
type RuntimeStageReceipt struct {
	RuntimeStageEvidenceWindow
	Query              RuntimeStageQuery          `json:"query"`
	Decision           string                     `json:"decision"`
	Reason             string                     `json:"reason,omitempty"`
	LaunchAuthorized   bool                       `json:"launch_authorized"`
	ExternalAccountRef string                     `json:"external_account_ref,omitempty"`
	ExactAccountReady  bool                       `json:"exact_account_ready"`
	AuthStatus         string                     `json:"auth_status"`
	AdmissionStatus    string                     `json:"admission_status"`
	SpendStatus        string                     `json:"spend_status"`
	APIProfilePools    [][2]any                   `json:"api_profile_pools"`
	APIStageComplete   bool                       `json:"api_stage_complete"`
	PoolEvidence       []RuntimeStagePoolEvidence `json:"pool_evidence"`
	NativeSourceRef    string                     `json:"native_source_ref,omitempty"`
	SpendSourceRef     string                     `json:"spend_source_ref,omitempty"`
}
