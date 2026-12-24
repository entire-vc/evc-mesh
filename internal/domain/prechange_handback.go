package domain

import (
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
)

// PrechangeHandbackEvidence names a receipt independently of the current assignment.
type PrechangeHandbackEvidence struct {
	HeadSHA          string    `json:"head_sha" db:"head_sha"`
	VCSLinkID        uuid.UUID `json:"vcs_link_id" db:"vcs_link_id"`
	VerdictCommentID uuid.UUID `json:"verdict_comment_id" db:"verdict_comment_id"`
}

func (e PrechangeHandbackEvidence) Valid() bool {
	return IsFullCommitSHA(e.HeadSHA) && e.VCSLinkID != uuid.Nil && e.VerdictCommentID != uuid.Nil
}

type PrechangeHandbackRequest struct {
	PrechangeHandbackEvidence
	TaskVersion int64  `json:"task_version"`
	Snapshot    string `json:"snapshot"`
}

func (r PrechangeHandbackRequest) Valid() bool {
	if !r.PrechangeHandbackEvidence.Valid() || r.TaskVersion < 1 ||
		len(r.Snapshot) != 64 || strings.ToLower(r.Snapshot) != r.Snapshot {
		return false
	}
	_, err := hex.DecodeString(r.Snapshot)
	return err == nil
}

type PrechangeHandbackCandidate struct {
	PrechangeHandbackRequest
	ReviewerID uuid.UUID `json:"reviewer_id"`
	OwnerID    uuid.UUID `json:"owner_id"`
}

type PrechangeHandbackReceipt struct {
	PrechangeHandbackEvidence
	ReceiptID   uuid.UUID `json:"receipt_id" db:"id"`
	OutcomeID   uuid.UUID `json:"outcome_id" db:"outcome_id"`
	OwnerID     uuid.UUID `json:"owner_id" db:"owner_id"`
	TaskVersion int64     `json:"task_version" db:"task_version"`
}
