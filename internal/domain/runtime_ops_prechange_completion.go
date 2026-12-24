package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const RuntimeOpsPrechangeCompletionV1 = "ops-prechange-completion/v1"

type RuntimeOpsPrechangeSubject struct {
	Commit     string            `json:"commit"`
	BaseCommit string            `json:"base_commit,omitempty"`
	DiffSHA256 string            `json:"diff_sha256"`
	Files      map[string]string `json:"files"`
}

func (s RuntimeOpsPrechangeSubject) valid() bool {
	if !opsPrechangeHex(s.Commit, 40) || (s.BaseCommit != "" && (!opsPrechangeHex(s.BaseCommit, 40) || s.BaseCommit == s.Commit)) ||
		!opsPrechangeHex(s.DiffSHA256, 64) || len(s.Files) < 1 || len(s.Files) > 16 {
		return false
	}
	for name, digest := range s.Files {
		if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "../") ||
			strings.Contains(name, "\\") || path.IsAbs(name) || path.Clean(name) != name ||
			strings.ContainsFunc(name, unicode.IsControl) || !opsPrechangeHex(digest, 64) {
			return false
		}
	}
	return true
}

func (s RuntimeOpsPrechangeSubject) Equal(other RuntimeOpsPrechangeSubject) bool {
	return s.Commit == other.Commit && s.BaseCommit == other.BaseCommit &&
		s.DiffSHA256 == other.DiffSHA256 && maps.Equal(s.Files, other.Files)
}

func opsPrechangeHex(value string, length int) bool {
	if len(value) != length || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// RuntimeOpsPrechangeReviewPins holds the expected facts for one review.
// RequestID is Runner's native request digest. PermitRequestID is the UUID
// used in the Mesh reservation's checkout_request_id.
type RuntimeOpsPrechangeReviewPins struct {
	TaskID          uuid.UUID                  `json:"task_id"`
	RequestID       string                     `json:"request_id"`
	PermitRequestID uuid.UUID                  `json:"permit_request_id"`
	Subject         RuntimeOpsPrechangeSubject `json:"subject"`
	CriteriaSHA256  string                     `json:"criteria_sha256"`
	ReviewerID      uuid.UUID                  `json:"reviewer_id"`
	NativeSessionID uuid.UUID                  `json:"native_session_id"`
}

func (p RuntimeOpsPrechangeReviewPins) valid() bool {
	return p.TaskID != uuid.Nil && opsPrechangeHex(p.RequestID, 64) && p.PermitRequestID != uuid.Nil &&
		p.Subject.valid() && opsPrechangeHex(p.CriteriaSHA256, 64) && p.ReviewerID != uuid.Nil &&
		p.NativeSessionID != uuid.Nil
}

type RuntimeOpsPrechangeCompletionPins struct {
	RuntimeOpsPrechangeReviewPins
	ShipCommentID uuid.UUID `json:"ship_comment_id"`
}

func (p RuntimeOpsPrechangeCompletionPins) Valid() bool {
	return p.valid() && p.ShipCommentID != uuid.Nil
}

type RuntimeOpsPrechangeCompletionInput struct {
	RuntimeOpsPrechangeCompletionPins
	GateEndSucceeded bool      `json:"gate_end_succeeded"`
	ReleaseID        uuid.UUID `json:"release_id"`
	ShipBodySHA256   string    `json:"ship_body_sha256"`
}

func (in RuntimeOpsPrechangeCompletionInput) Valid() bool {
	return in.RuntimeOpsPrechangeCompletionPins.Valid() && in.GateEndSucceeded &&
		in.ReleaseID != uuid.Nil && opsPrechangeHex(in.ShipBodySHA256, 64)
}

// MatchesPublishedSHIP checks the exact stored body and its native bindings.
// The optional Base line is present only for explicit-base native reviews.
func (in RuntimeOpsPrechangeCompletionInput) MatchesPublishedSHIP(body string) bool {
	sum := sha256.Sum256([]byte(body))
	if hex.EncodeToString(sum[:]) != in.ShipBodySHA256 {
		return false
	}
	return in.matchesSHIP(body)
}

func (p RuntimeOpsPrechangeReviewPins) matchesSHIP(body string) bool {
	lines := strings.SplitN(body, "\n", 6)
	if len(lines) < 4 || lines[0] != "Verify: SHIP @"+p.Subject.Commit ||
		lines[1] != "PRE-CHANGE active ops; request "+p.RequestID+"; native session "+p.NativeSessionID.String() {
		return false
	}
	pins := lines[2:]
	if p.Subject.BaseCommit != "" {
		if len(pins) < 3 || pins[0] != "Base: "+p.Subject.BaseCommit+"; Diff SHA256: "+p.Subject.DiffSHA256 {
			return false
		}
		pins = pins[1:]
	}
	filesJSON, ok := strings.CutPrefix(pins[0], "Files: ")
	var files map[string]string
	if !ok || DecodeRuntimeJSON([]byte(filesJSON), &files) != nil || !maps.Equal(files, p.Subject.Files) {
		return false
	}
	lane, ok := strings.CutPrefix(pins[1], "Criteria SHA256: "+p.CriteriaSHA256+"; reviewer: ")
	return ok && strings.TrimSpace(lane) != ""
}

type RuntimeOpsPrechangeCompletion struct {
	RuntimeOpsPrechangeCompletionInput
	Schema             string    `json:"schema"`
	ReservationID      uuid.UUID `json:"reservation_id"`
	CheckoutGeneration int64     `json:"checkout_generation"`
	ConsumeReceiptID   uuid.UUID `json:"consume_receipt_id"`
	ReleasedAt         time.Time `json:"released_at"`
	RecordedAt         time.Time `json:"recorded_at"`
}
