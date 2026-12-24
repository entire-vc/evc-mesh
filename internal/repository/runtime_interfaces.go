package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/entire-vc/evc-mesh/internal/domain"
)

// RuntimeActor is populated from authentication middleware, never request JSON.
type RuntimeActor struct {
	UserID          uuid.UUID
	AgentID         uuid.UUID
	AuthWorkspaceID uuid.UUID
	AuthGrantID     uuid.UUID
	Connector       bool
}

type runtimeAuthorKey struct{}

// WithRuntimeAuthor records the signed-in user behind a Runner on/off switch:
// the switch appends a catalog revision, and a revision needs an author.
func WithRuntimeAuthor(ctx context.Context, user uuid.UUID) context.Context {
	return context.WithValue(ctx, runtimeAuthorKey{}, user)
}

// RuntimeAuthorFromContext returns the signed-in user recorded by WithRuntimeAuthor.
func RuntimeAuthorFromContext(ctx context.Context) uuid.UUID {
	user, _ := ctx.Value(runtimeAuthorKey{}).(uuid.UUID)
	return user
}

type RuntimeSave struct {
	IfRevision int64 `json:"if_revision"`
	// Enabled is accepted for compatibility and ignored: the Runner is switched
	// on and off only by the extension enable/disable endpoints.
	Enabled *bool           `json:"enabled"`
	Config  json.RawMessage `json:"config"`
}

// RuntimeRestore is the body of POST /runtime/restore: save the stored catalog
// of Revision as a new revision on top of IfRevision.
type RuntimeRestore struct {
	IfRevision int64 `json:"if_revision"`
	Revision   int64 `json:"revision"`
}

// RuntimePolicySave is the strict body of PUT .../bindings/:id/policy.
// PermittedProfiles is optional: nil leaves the binding's list unchanged.
type RuntimePolicySave struct {
	IfRevision        int64                `json:"if_revision"`
	PermittedProfiles []string             `json:"permitted_profiles"`
	Policy            domain.RuntimePolicy `json:"policy"`
}

type RuntimeReservationLimitSave struct {
	IfRevision     int64  `json:"if_revision"`
	ProfileRef     string `json:"profile_ref"`
	MaxConcurrency int    `json:"max_concurrency"`
	DryRun         bool   `json:"dry_run,omitempty"`
}

type RuntimeAdmissionInput struct {
	IfRevision        int64    `json:"if_revision"`
	Enabled           *bool    `json:"enabled"`
	PermittedProfiles []string `json:"permitted_profiles"`
}

type RuntimeAdmission struct {
	Revision          int64    `json:"revision"`
	Enabled           bool     `json:"enabled"`
	PermittedProfiles []string `json:"permitted_profiles"`
}

type RuntimeBindingView struct {
	ResourceOwnerWorkspaceID    uuid.UUID                        `json:"resource_owner_workspace_id"`
	BindingRef                  string                           `json:"binding_ref"`
	Revision                    int64                            `json:"revision"`
	Digest                      string                           `json:"digest"`
	Enabled                     bool                             `json:"enabled"`
	DrainRequested              bool                             `json:"drain_requested"`
	Binding                     domain.RuntimeBinding            `json:"binding"`
	Admission                   RuntimeAdmission                 `json:"admission"`
	Profiles                    map[string]domain.RuntimeProfile `json:"profiles"`
	PolicyProjection            map[string]any                   `json:"policy_projection"`
	OrdinaryReviewScopeV1       bool                             `json:"ordinary_review_scope_v1,omitempty"`
	OrdinaryLegacyAccessV1      bool                             `json:"ordinary_review_legacy_access_v1,omitempty"`
	OpsPrechangeReservationV1   bool                             `json:"ops_prechange_reservation_v1,omitempty"`
	W3InferenceReservationV1    bool                             `json:"w3_inference_reservation_v1,omitempty"`
	W3ReadOnlyCapacityV1        bool                             `json:"w3_read_only_capacity_v1,omitempty"`
	W3ProviderTerminalReleaseV1 bool                             `json:"w3_provider_terminal_release_v1,omitempty"`
}

// RuntimeRevisionEntry is one saved catalog revision, newest first in Revisions.
type RuntimeRevisionEntry struct {
	Revision   int64     `db:"revision" json:"revision"`
	Digest     string    `db:"digest" json:"digest"`
	Enabled    bool      `db:"enabled" json:"enabled"`
	AuthorID   uuid.UUID `db:"author_id" json:"author_id"`
	AuthorName string    `db:"author_name" json:"author_name"`
	// AuthorType is "agent" when an agent key saved the revision for its
	// operator (AuthorID); AuthorAgentID and AuthorName then name the agent.
	AuthorType    string     `db:"author_type" json:"author_type"`
	AuthorAgentID *uuid.UUID `db:"author_agent_id" json:"author_agent_id,omitempty"`
	CreatedAt     time.Time  `db:"created_at" json:"created_at"`
}

// RuntimeRevisions is the body of GET /runtime/revisions. Managed tells a
// connected workspace with no saved revision apart from one without a connection.
type RuntimeRevisions struct {
	Managed   bool                   `json:"managed"`
	Revisions []RuntimeRevisionEntry `json:"revisions"`
}

type RuntimeTaskAdmissionInput struct {
	IfRevision        int64     `json:"if_revision"`
	IfCatalogRevision int64     `json:"if_catalog_revision"`
	AgentID           uuid.UUID `json:"agent_id"`
	TaskID            uuid.UUID `json:"task_id"`
	ProfileID         string    `json:"profile_id"`
	Model             string    `json:"model"`
	Enabled           *bool     `json:"enabled"`
}

type RuntimeTaskAdmission struct {
	BindingRef      string     `json:"binding_ref"`
	AgentID         uuid.UUID  `json:"agent_id"`
	Lane            string     `json:"lane"`
	TaskID          uuid.UUID  `json:"task_id"`
	ProfileID       string     `json:"profile_id"`
	Model           string     `json:"model"`
	Host            string     `json:"host"`
	Revision        int64      `json:"revision"`
	Enabled         bool       `json:"enabled"`
	Available       bool       `json:"available"`
	ReservationID   *uuid.UUID `json:"reservation_id,omitempty"`
	CatalogRevision int64      `json:"catalog_revision"`
	CatalogDigest   string     `json:"catalog_digest"`
	ProfileRevision string     `json:"profile_revision"`
	PoolSetDigest   string     `json:"pool_set_digest"`
}

// ExecutionReportAck is the answer to a report; like every runtime answer it
// never authorizes a launch.
type ExecutionReportAck struct {
	Recorded         bool `json:"recorded"`
	Duplicate        bool `json:"duplicate"`
	Attempts         int  `json:"attempts"`
	LaunchAuthorized bool `json:"launch_authorized"`
}

// ExecutionFilter narrows the batch read; zero values mean "all allowed".
type ExecutionFilter struct {
	ProjectID *uuid.UUID
	AgentID   *uuid.UUID
	Limit     int
	Cursor    string
}

type ExecutionRoute struct {
	BindingRef    string  `json:"binding_ref"`
	ControllerRef string  `json:"controller_ref"`
	ProfileRef    string  `json:"profile_ref"`
	Harness       string  `json:"harness"`
	Model         string  `json:"model"`
	ModelSource   string  `json:"model_source"`
	Effort        *string `json:"effort"`
	Order         int     `json:"order"`
}

type ExecutionConfigured struct {
	Source   string           `json:"source"`
	Revision int64            `json:"revision"`
	Digest   string           `json:"digest"`
	Routes   []ExecutionRoute `json:"routes"`
}

type ExecutionProfile struct {
	Source  string  `json:"source"`
	Harness string  `json:"harness"`
	Model   *string `json:"model"`
}

type ExecutionObservedView struct {
	Harness    *string                     `json:"harness"`
	Model      *string                     `json:"model"`
	Effort     *string                     `json:"effort"`
	Source     string                      `json:"source"`
	ObservedAt time.Time                   `json:"observed_at"`
	Provenance *domain.ExecutionProvenance `json:"provenance,omitempty"`
}

type ExecutionAttemptView struct {
	AttemptID     string                        `json:"attempt_id"`
	ControllerRef string                        `json:"controller_ref"`
	BindingRef    string                        `json:"binding_ref"`
	TaskID        *uuid.UUID                    `json:"task_id"`
	InstanceID    string                        `json:"instance_id"`
	Generation    int64                         `json:"generation"`
	Sequence      int64                         `json:"sequence"`
	TurnID        *string                       `json:"turn_id"`
	State         string                        `json:"state"`
	ResolvedRoute domain.ExecutionResolvedRoute `json:"resolved_route"`
	Observed      ExecutionObservedView         `json:"observed"`
	ReceivedAt    time.Time                     `json:"received_at"`
	HeartbeatAt   time.Time                     `json:"heartbeat_at"`
	Stale         bool                          `json:"stale"`
	Freshness     string                        `json:"freshness"`
	PolicyMatches bool                          `json:"policy_matches"`
}

type ExecutionView struct {
	WorkspaceID      uuid.UUID              `json:"workspace_id"`
	ProjectID        uuid.UUID              `json:"project_id"`
	AgentID          uuid.UUID              `json:"agent_id"`
	Managed          bool                   `json:"managed"`
	Enabled          bool                   `json:"enabled"`
	ManagementSource string                 `json:"management_source"`
	Reason           *string                `json:"reason"`
	Configured       *ExecutionConfigured   `json:"configured"`
	Attempts         []ExecutionAttemptView `json:"attempts"`
	// AttemptsTruncated is set when more attempts exist than the read returns.
	AttemptsTruncated bool             `json:"attempts_truncated,omitempty"`
	Profile           ExecutionProfile `json:"profile"`
	Freshness         string           `json:"freshness"`
}

type ExecutionList struct {
	SchemaVersion int             `json:"schema_version"`
	GeneratedAt   time.Time       `json:"generated_at"`
	MaxAgeSeconds int             `json:"max_age_seconds"`
	Items         []ExecutionView `json:"items"`
	NextCursor    *string         `json:"next_cursor"`
}

// QuotaPoolRef is one pool the analytics can show, with its provider.
type QuotaPoolRef struct {
	Pool     string `json:"pool"`
	Provider string `json:"provider"`
}

// QuotaLatest is the newest stored observation of one pool and raw window
// (across controllers), as runtime_quota_observations holds it.
type QuotaLatest struct {
	Pool          string     `db:"pool_ref"`
	Provider      string     `db:"provider"`
	WindowRaw     string     `db:"window_ref"`
	UsedFraction  *float64   `db:"used_fraction"`
	ResetAt       *time.Time `db:"reset_at"`
	ObservedAt    time.Time  `db:"observed_at"`
	MaxAgeSeconds int        `db:"max_age_seconds"`
	Status        string     `db:"status"`
	ControllerRef string     `db:"controller_ref"`
}

// QuotaAccountRef is one catalog account the analytics shows as a row: its
// provider and its canonical pools across all execution modes, sorted.
type QuotaAccountRef struct {
	Account  string
	Provider string
	Pools    []string
}

// QuotaHour is one hour of one pool's history in the asked window.
type QuotaHour struct {
	Pool    string    `db:"pool_ref"`
	Hour    time.Time `db:"hour"`
	UsedMax *float64  `db:"used_max"`
}

// QuotaAnalyticsData is what GET .../analytics/quota is built from.
type QuotaAnalyticsData struct {
	Accounts []QuotaAccountRef
	Pools    []QuotaPoolRef
	Latest   []QuotaLatest
	History  []QuotaHour
}

type CurrentQuotaPool struct {
	QuotaPoolRef
	Windows []CurrentQuotaWindow `json:"windows"`
}

type CurrentQuotaWindow struct {
	Window       string     `json:"window"`
	Unit         string     `json:"unit"`
	UsedFraction *float64   `json:"used_fraction"`
	Remaining    *float64   `json:"remaining"`
	Status       string     `json:"status"`
	ObservedAt   time.Time  `json:"observed_at"`
	ResetAt      *time.Time `json:"reset_at"`
	Stale        bool       `json:"stale"`
	ErrorKind    *string    `json:"error_kind"`
}

// RuntimeQuotaVisibility checks whether an actor may read workspace quota analytics.
type RuntimeQuotaVisibility interface {
	CanSeeQuota(ctx context.Context, ws uuid.UUID, actor RuntimeActor) (bool, error)
}

// RuntimeRepository defines workspace Runner catalog, quota, admission, reservation, and execution telemetry operations.
type RuntimeRepository interface {
	RuntimeQuotaVisibility
	Capacity(ctx context.Context, ws uuid.UUID, actor RuntimeActor, agent *uuid.UUID) (*domain.RuntimeCapacity, error)
	IsController(ctx context.Context, ws uuid.UUID, actor RuntimeActor) (bool, error)
	RegisterExecutionInstance(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor, req domain.ExecutionInstanceRequest) (*domain.ExecutionInstance, error)
	ReportExecutions(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor, report domain.ExecutionReport) (*ExecutionReportAck, error)
	AgentExecutions(ctx context.Context, ws uuid.UUID, actor RuntimeActor, f ExecutionFilter) (*ExecutionList, error)
	SaveGoogleStageNative(ctx context.Context, owner uuid.UUID, actor RuntimeActor, in domain.RuntimeStageNativeReport) error
	SaveGoogleStageSpend(ctx context.Context, owner uuid.UUID, actor RuntimeActor, in domain.RuntimeStageSpendReport) error
	GoogleStageReceipt(ctx context.Context, owner, receiver uuid.UUID, actor RuntimeActor, q domain.RuntimeStageQuery) (*domain.RuntimeStageReceipt, error)
	QuotaCurrent(ctx context.Context, ws uuid.UUID, actor RuntimeActor) ([]CurrentQuotaPool, error)
	QuotaAnalytics(ctx context.Context, ws uuid.UUID, actor RuntimeActor, window string, from, to time.Time) (*QuotaAnalyticsData, error)
	ReportQuota(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor, report domain.RuntimeQuotaReport) error
	QuotaObservations(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor) (*domain.RuntimeQuotaList, error)
	Save(ctx context.Context, ws uuid.UUID, actor RuntimeActor, input RuntimeSave) (*domain.RuntimeSnapshot, error)
	Restore(ctx context.Context, ws uuid.UUID, actor RuntimeActor, input RuntimeRestore) (*domain.RuntimeSnapshot, error)
	Revisions(ctx context.Context, ws uuid.UUID, actor RuntimeActor, limit int) (*RuntimeRevisions, error)
	Inventory(ctx context.Context, ws uuid.UUID, actor RuntimeActor) (*domain.RuntimeSnapshot, error)
	Desired(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor) (*domain.RuntimeDesired, error)
	Report(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor, report domain.RuntimeReport) error
	Binding(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor) (*RuntimeBindingView, error)
	SetBindingPolicy(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, input RuntimePolicySave) (*RuntimeBindingView, error)
	SetBindingReservationLimit(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, input RuntimeReservationLimitSave) (*RuntimeBindingView, error)
	Admit(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, input RuntimeAdmissionInput) (*RuntimeAdmission, error)
	Preview(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, input domain.RuntimePreviewInput) (*domain.RuntimePreview, error)
	Attest(ctx context.Context, ws uuid.UUID, ref string, actor RuntimeActor, report domain.RuntimeProvenanceReport) error
	AssignOpsPrechange(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, in domain.RuntimeOpsPrechangeInput) (*domain.RuntimeOpsPrechangeAssignment, error)
	PublishOpsPrechangeSHIP(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeOpsPrechangeSHIPInput) (*domain.RuntimeOpsPrechangeSHIP, error)
	RecordOpsPrechangeCompletion(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeOpsPrechangeCompletionInput) (*domain.RuntimeOpsPrechangeCompletion, error)
	VerifyOpsPrechangeCompletion(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, expected domain.RuntimeOpsPrechangeCompletionPins) (*domain.RuntimeOpsPrechangeCompletion, error)
	CheckW3Capacity(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, in domain.RuntimeW3CapacityInput) (*domain.RuntimeW3CapacityObservation, error)
	AcquireReservation(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, in domain.RuntimeAcquireInput) (*domain.RuntimeReservation, bool, error)
	ConsumeReservation(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeConsumeInput) (*domain.RuntimeReservation, error)
	RenewReservation(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeRenewInput) (*domain.RuntimeReservation, error)
	ReleaseReservation(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor, in domain.RuntimeReleaseInput) (*domain.RuntimeReservation, error)
	GetReservation(ctx context.Context, owner, receiver uuid.UUID, ref string, id uuid.UUID, actor RuntimeActor) (*domain.RuntimeReservation, error)
	ListReservations(ctx context.Context, owner, receiver uuid.UUID, ref string, taskID *uuid.UUID, actor RuntimeActor) ([]*domain.RuntimeReservation, error)
	TaskAdmission(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, profile string, task uuid.UUID) (*RuntimeTaskAdmission, error)
	SetTaskAdmission(ctx context.Context, owner, receiver uuid.UUID, ref string, actor RuntimeActor, in RuntimeTaskAdmissionInput) (*RuntimeTaskAdmission, error)
}
