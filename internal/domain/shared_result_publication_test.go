package domain

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSharedResultPublicationFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/shared-result-v1.json")
	require.NoError(t, err)
	var f map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &f))
	for name, newValue := range map[string]func() any{
		"stage_request":         func() any { return &SharedResultStageRequest{} },
		"staged":                func() any { return &SharedResultStaged{} },
		"preview":               func() any { return &SharedResultPreview{} },
		"preview_content":       func() any { return &SharedResultContentPreview{} },
		"consent_request":       func() any { return &SharedResultConsentRequest{} },
		"grant_mutation":        func() any { return &SharedResultGrantMutation{} },
		"disclosure":            func() any { return &SharedResultDisclosure{} },
		"activated":             func() any { return &SharedResultDisclosure{} },
		"revoked":               func() any { return &SharedResultDisclosure{} },
		"sealed_receipt":        func() any { return &SharedResultReceipt{} },
		"resolve_request":       func() any { return &SharedResultResolveRequest{} },
		"cancel_request":        func() any { return &SharedResultResolveRequest{} },
		"wait_request":          func() any { return &SharedResultWaitRequest{} },
		"accepted_wait":         func() any { return &SharedResultAcceptedWait{} },
		"capabilities_disabled": func() any { return &SharedResultCapabilities{} },
	} {
		t.Run(name, func(t *testing.T) {
			value := newValue()
			require.NoError(t, DecodeSharedResultJSON(f[name], value))
			require.NoError(t, value.(interface{ Validate() error }).Validate())
			encoded, marshalErr := json.Marshal(value)
			require.NoError(t, marshalErr)
			require.JSONEq(t, string(f[name]), string(encoded))
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &fields))
			fields["issuer_id"] = json.RawMessage(`"00000000-0000-4000-8000-000000000001"`)
			bad, marshalErr := json.Marshal(fields)
			require.NoError(t, marshalErr)
			require.Error(t, DecodeSharedResultJSON(bad, newValue()))
			delete(fields, "issuer_id")
			typ := reflect.TypeOf(value).Elem()
			for i := 0; i < typ.NumField(); i++ {
				tag := typ.Field(i).Tag.Get("json")
				if strings.Contains(tag, "omitempty") {
					continue
				}
				original := fields[tag]
				delete(fields, tag)
				bad, marshalErr = json.Marshal(fields)
				require.NoError(t, marshalErr)
				require.Error(t, DecodeSharedResultJSON(bad, newValue()), "missing %s", tag)
				fields[tag] = original
			}
		})
	}
}

func checkSharedResultPublicationMutations[T interface{ Validate() error }](t *testing.T, raw json.RawMessage, mutations map[string]func(*T)) {
	t.Helper()
	var positive T
	require.NoError(t, DecodeSharedResultJSON(raw, &positive))
	require.NoError(t, positive.Validate(), "canonical fixture is the positive control")
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			var value T
			require.NoError(t, DecodeSharedResultJSON(raw, &value))
			mutate(&value)
			require.Error(t, value.Validate(), "semantic mutation must fail closed")
		})
	}
}

func TestSharedResultPublicationRejectsSemanticMutations(t *testing.T) {
	raw, err := os.ReadFile("testdata/shared-result-v1.json")
	require.NoError(t, err)
	var f map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &f))
	t.Run("consent", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["consent_request"], map[string]func(*SharedResultConsentRequest){
			"version":            func(s *SharedResultConsentRequest) { s.Version++ },
			"envelope_digest":    func(s *SharedResultConsentRequest) { s.EnvelopeSHA256 = "invalid" },
			"scope_digest":       func(s *SharedResultConsentRequest) { s.ScopeSHA256 = "invalid" },
			"receiver":           func(s *SharedResultConsentRequest) { s.ReceiverID = uuid.Nil },
			"receiver_task":      func(s *SharedResultConsentRequest) { s.ReceiverTaskID = uuid.Nil },
			"generation":         func(s *SharedResultConsentRequest) { s.ExpectedReceiverGeneration = 0 },
			"owner_decision":     func(s *SharedResultConsentRequest) { s.OwnerDecisionID = uuid.Nil },
			"empty_supersession": func(s *SharedResultConsentRequest) { id := uuid.Nil; s.SupersedesGrantID = &id },
		})
	})
	t.Run("grant_mutation", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["grant_mutation"], map[string]func(*SharedResultGrantMutation){
			"version":         func(s *SharedResultGrantMutation) { s.Version++ },
			"envelope_digest": func(s *SharedResultGrantMutation) { s.EnvelopeSHA256 = "invalid" },
			"scope_digest":    func(s *SharedResultGrantMutation) { s.ScopeSHA256 = "invalid" },
			"epoch":           func(s *SharedResultGrantMutation) { s.ExpectedAuthorizationEpoch = 0 },
		})
	})
	t.Run("wait_session", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["wait_request"], map[string]func(*SharedResultWaitRequest){
			"missing_session": func(s *SharedResultWaitRequest) { s.SessionID = "" },
			"long_session":    func(s *SharedResultWaitRequest) { s.SessionID = strings.Repeat("x", 201) },
			"long_turn":       func(s *SharedResultWaitRequest) { s.TurnID = strings.Repeat("x", 201) },
			"long_note":       func(s *SharedResultWaitRequest) { s.Note = strings.Repeat("x", 4097) },
		})
		var boundary SharedResultWaitRequest
		require.NoError(t, DecodeSharedResultJSON(f["wait_request"], &boundary))
		boundary.SessionID, boundary.TurnID, boundary.Note = strings.Repeat("x", 200), strings.Repeat("x", 200), strings.Repeat("x", 4096)
		require.NoError(t, boundary.Validate(), "session, turn and note limits are inclusive")
	})
	t.Run("staged", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["staged"], map[string]func(*SharedResultStaged){
			"version":         func(s *SharedResultStaged) { s.Version++ },
			"missing_export":  func(s *SharedResultStaged) { s.ExportID = uuid.Nil },
			"envelope_digest": func(s *SharedResultStaged) { s.EnvelopeSHA256 = "invalid" },
			"scope_digest":    func(s *SharedResultStaged) { s.ScopeSHA256 = "invalid" },
		})
	})
	t.Run("owner_preview", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["preview"], map[string]func(*SharedResultPreview){
			"invalid_envelope": func(s *SharedResultPreview) { s.Envelope.ExportID = uuid.Nil },
			"version":          func(s *SharedResultPreview) { s.Version++ },
			"changed_outcome":  func(s *SharedResultPreview) { s.Envelope.Outcome = "rejected" },
			"envelope_digest":  func(s *SharedResultPreview) { s.EnvelopeSHA256 = strings.Repeat("a", 64) },
			"scope_digest":     func(s *SharedResultPreview) { s.ScopeSHA256 = strings.Repeat("a", 64) },
		})
	})
	t.Run("owner_bytes", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["preview_content"], map[string]func(*SharedResultContentPreview){
			"version":          func(s *SharedResultContentPreview) { s.Version++ },
			"missing_artifact": func(s *SharedResultContentPreview) { s.ArtifactID = uuid.Nil },
			"missing_bytes":    func(s *SharedResultContentPreview) { s.ContentBase64 = nil },
			"changed_bytes":    func(s *SharedResultContentPreview) { s.ContentBase64[0] ^= 1 },
			"changed_digest":   func(s *SharedResultContentPreview) { s.SHA256 = strings.Repeat("a", 64) },
			"changed_size":     func(s *SharedResultContentPreview) { s.SizeBytes++ },
			"negative_size":    func(s *SharedResultContentPreview) { s.SizeBytes = -1 },
			"oversized":        func(s *SharedResultContentPreview) { s.SizeBytes = SharedResultMaxBytes + 1 },
		})
	})
	t.Run("disclosure", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["disclosure"], map[string]func(*SharedResultDisclosure){
			"missing_consent":      func(s *SharedResultDisclosure) { s.OwnerConsentReceiptID = uuid.Nil },
			"authority_generation": func(s *SharedResultDisclosure) { s.AuthorityGeneration = 0 },
			"receiver_generation":  func(s *SharedResultDisclosure) { s.ExpectedReceiverGeneration = 0 },
			"authorization_epoch":  func(s *SharedResultDisclosure) { s.AuthorizationEpoch = 0 },
			"missing_envelope":     func(s *SharedResultDisclosure) { s.Envelope = nil },
			"neighbor_export":      func(s *SharedResultDisclosure) { s.Envelope.ExportID = uuid.New() },
			"changed_outcome":      func(s *SharedResultDisclosure) { s.Envelope.Outcome = "rejected" },
			"unknown_state":        func(s *SharedResultDisclosure) { s.State = "pending" },
			"revoked_with_content": func(s *SharedResultDisclosure) { s.State = "revoked" },
		})
	})
	t.Run("accepted_wait", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["accepted_wait"], map[string]func(*SharedResultAcceptedWait){
			"checkout_retained":    func(s *SharedResultAcceptedWait) { s.Released = false },
			"missing_comment":      func(s *SharedResultAcceptedWait) { s.CommentID = uuid.Nil },
			"missing_outcome":      func(s *SharedResultAcceptedWait) { s.Outcome.ID = uuid.Nil },
			"wrong_outcome":        func(s *SharedResultAcceptedWait) { s.Outcome.Kind = TurnOutcomeNext },
			"missing_wait":         func(s *SharedResultAcceptedWait) { s.Outcome.WaitID = nil },
			"neighbor_wait":        func(s *SharedResultAcceptedWait) { id := uuid.New(); s.Outcome.WaitID = &id },
			"neighbor_task":        func(s *SharedResultAcceptedWait) { s.Outcome.TaskID = uuid.New() },
			"foreign_actor":        func(s *SharedResultAcceptedWait) { s.Outcome.AgentID = uuid.New() },
			"missing_session":      func(s *SharedResultAcceptedWait) { s.Outcome.SessionID = nil },
			"changed_session":      func(s *SharedResultAcceptedWait) { session := "other-session"; s.Outcome.SessionID = &session },
			"not_observed":         func(s *SharedResultAcceptedWait) { s.Outcome.WaitServerObserved = false },
			"neighbor_task_result": func(s *SharedResultAcceptedWait) { s.Task.ID = uuid.New() },
			"missing_assignee":     func(s *SharedResultAcceptedWait) { s.Task.AssigneeID = nil },
			"foreign_assignee":     func(s *SharedResultAcceptedWait) { id := uuid.New(); s.Task.AssigneeID = &id },
			"invalid_receipt":      func(s *SharedResultAcceptedWait) { s.Wait.CheckoutGeneration = 0 },
		})
	})
	t.Run("capabilities", func(t *testing.T) {
		checkSharedResultPublicationMutations(t, f["capabilities_disabled"], map[string]func(*SharedResultCapabilities){
			"version":          func(s *SharedResultCapabilities) { s.Version++ },
			"capability":       func(s *SharedResultCapabilities) { s.Capability = "source_read" },
			"canonicalization": func(s *SharedResultCapabilities) { s.Canonicalization = "other" },
			"byte_limit":       func(s *SharedResultCapabilities) { s.MaxContentBytes++ },
			"file_limit":       func(s *SharedResultCapabilities) { s.MaxFiles++ },
		})
	})
}

func TestSharedResultNonapprovalTombstones(t *testing.T) {
	raw, err := os.ReadFile("testdata/shared-result-v1.json")
	require.NoError(t, err)
	var f struct {
		Tombstones []json.RawMessage `json:"nonapproval_tombstones"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	require.Len(t, f.Tombstones, 4)
	for _, encoded := range f.Tombstones {
		var value SharedResultTombstone
		require.NoError(t, DecodeSharedResultJSON(encoded, &value))
		require.NoError(t, value.Validate())
		for _, state := range []string{"pending", "approved", "rejected", "released", "unknown"} {
			bad := value
			bad.State = state
			require.Error(t, bad.Validate())
		}
		var fields map[string]any
		require.NoError(t, json.Unmarshal(encoded, &fields))
		require.Len(t, fields, 3, "nonapproval never contains source metadata or bytes")
	}
}

func TestSharedResultFileGrammar(t *testing.T) {
	f := loadSharedResultFixture(t)
	var e SharedResultEnvelope
	require.NoError(t, DecodeSharedResultJSON(f.Envelope, &e))
	for _, mediaType := range []string{"Text/Plain", "text/plain; charset=utf-8", "plain", "text/é", "text/" + strings.Repeat("a", 251)} {
		bad := e
		bad.Manifest = append([]SharedResultArtifact{}, e.Manifest...)
		bad.Manifest[0].MediaType = mediaType
		require.Error(t, bad.Validate(), mediaType)
	}
	e.Manifest[0].MediaType = "text/" + strings.Repeat("a", 250)
	e.Manifest[0].SafeName = strings.Repeat("é", 255)
	e.Scope.AllowedFiles = []string{e.Manifest[0].SafeName}
	require.NoError(t, e.Validate(), "limits count Unicode codepoints for basename, ASCII bytes for MIME")
	e.Manifest[0].SafeName = "control\u0085.txt"
	e.Scope.AllowedFiles = []string{e.Manifest[0].SafeName}
	require.Error(t, e.Validate(), "C1 controls are forbidden too")
}

func TestSharedResultStageMaterializesImmutableBoundedBytes(t *testing.T) {
	f := loadSharedResultFixture(t)
	var e SharedResultEnvelope
	require.NoError(t, DecodeSharedResultJSON(f.Envelope, &e))
	request := SharedResultStageRequest{Version: e.Version, ResultName: e.ResultName, ResultRevision: e.ResultRevision,
		HeadSHA: e.HeadSHA, PreviewRef: e.PreviewRef, Scope: e.Scope, Outcome: e.Outcome, Provenance: e.Provenance,
		Files: []SharedResultStageFile{{SafeName: "canary.txt", MediaType: "text/plain", ContentBase64: []byte(f.ContentUTF8)}}}
	staged, files, err := request.Materialize(uuid.New(), e.SourceTaskID, e.SourceProjectID, e.WorkspaceID, e.PublisherID, 3)
	require.NoError(t, err)
	_, err = staged.VerifyContent(files)
	require.NoError(t, err)
	request.Files[0].ContentBase64[0] ^= 1
	require.Equal(t, f.ContentUTF8, string(files[0].Content))
	request.Files[0].ContentBase64 = []byte(strings.Repeat("x", SharedResultMaxBytes))
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	var decoded SharedResultStageRequest
	require.NoError(t, DecodeSharedResultJSON(encoded, &decoded), "base64 expands the permitted binary limit")
	require.NoError(t, decoded.Validate())
	request.Files[0].ContentBase64 = append(request.Files[0].ContentBase64, 'x')
	require.Error(t, request.Validate())
}

func TestSharedResultCapabilityNegotiationFailsClosed(t *testing.T) {
	for _, capability := range []bool{false, true} {
		for _, exposure := range []bool{false, true} {
			got := NewSharedResultCapabilities(capability, exposure)
			require.NoError(t, got.Validate())
			require.Equal(t, capability && exposure, got.Enabled)
		}
	}
}
