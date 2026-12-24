package domain

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
)

// NamedResultBinding is frozen at registration. Assignment changes do not
// change the trusted publisher of an existing observer.
type NamedResultBinding struct {
	TargetTaskID      uuid.UUID `json:"target_task_id" db:"target_task_id"`
	ResultName        string    `json:"result_name" db:"result_name"`
	ResultHeadSHA     string    `json:"result_head_sha" db:"result_head_sha"`
	ResultPreviewRef  string    `json:"result_preview_ref" db:"result_preview_ref"`
	ResultPublisherID uuid.UUID `json:"result_publisher_id" db:"result_publisher_id"`
}

func (w *TaskWait) NamedResultBinding() (NamedResultBinding, bool) {
	if w.Kind != TaskWaitResult || w.TargetTaskID == nil || w.ResultName == nil || w.ResultHeadSHA == nil || w.ResultPreviewRef == nil || w.ResultPublisherID == nil {
		return NamedResultBinding{}, false
	}
	return NamedResultBinding{*w.TargetTaskID, *w.ResultName, *w.ResultHeadSHA, *w.ResultPreviewRef, *w.ResultPublisherID}, true
}

type NamedResultEvent struct {
	ArtifactID uuid.UUID `json:"artifact_id"`
	Digest     string    `json:"digest"`
	Outcome    string    `json:"outcome"`
	SourceURL  string    `json:"source_url"`
}

type NamedResultSnapshot struct {
	Version   int                `json:"version"`
	Revision  string             `json:"revision"`
	Outcome   string             `json:"outcome"`
	Artifacts []NamedResultEvent `json:"artifacts"`
}

type NamedResultClaim struct {
	Version           int                `json:"version"`
	IntentID          uuid.UUID          `json:"intent_id"`
	ExpectedRevision  string             `json:"expected_revision"`
	ReceiverSessionID *string            `json:"receiver_session_id"`
	Binding           NamedResultBinding `json:"binding"`
}

func (c NamedResultClaim) Validate() error {
	revision, err := hex.DecodeString(c.ExpectedRevision)
	if c.Version != 1 || c.IntentID == uuid.Nil || err != nil || len(revision) != 32 || hex.EncodeToString(revision) != c.ExpectedRevision ||
		c.Binding.TargetTaskID == uuid.Nil || c.Binding.ResultPublisherID == uuid.Nil || c.Binding.ResultName == "" || c.Binding.ResultHeadSHA == "" || c.Binding.ResultPreviewRef == "" {
		return fmt.Errorf("result_claim requires version 1, an intent UUID, an exact revision and complete binding")
	}
	return nil
}

// A misspelled proof field must not silently become an unguarded resolve.
func (c *NamedResultClaim) UnmarshalJSON(raw []byte) error {
	type plain NamedResultClaim
	var value plain
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if _, ok := fields["receiver_session_id"]; !ok {
		return fmt.Errorf("result_claim requires receiver_session_id, including null for a sessionless wait")
	}
	*c = NamedResultClaim(value)
	return nil
}

type NamedResultManifest struct {
	Version           int                `json:"version"`
	WaitID            uuid.UUID          `json:"wait_id"`
	ReceiverTaskID    uuid.UUID          `json:"receiver_task_id"`
	IntentID          uuid.UUID          `json:"intent_id"`
	ReceiverSessionID *string            `json:"receiver_session_id"`
	Binding           NamedResultBinding `json:"binding"`
	Revision          string             `json:"revision"`
	Outcome           string             `json:"outcome"`
	Artifacts         []NamedResultEvent `json:"artifacts"`
}
