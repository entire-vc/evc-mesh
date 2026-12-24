package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNamedResultBindingRequiresCompleteObserver(t *testing.T) {
	target, publisher := uuid.New(), uuid.New()
	complete := TaskWait{Kind: TaskWaitResult, TargetTaskID: &target, ResultName: str("preview decision"),
		ResultHeadSHA: str(strings.Repeat("a", 40)), ResultPreviewRef: str("https://preview.example/42"), ResultPublisherID: &publisher}
	binding, ok := complete.NamedResultBinding()
	require.True(t, ok)
	require.Equal(t, NamedResultBinding{target, "preview decision", strings.Repeat("a", 40), "https://preview.example/42", publisher}, binding)
	for name, edit := range map[string]func(*TaskWait){
		"other kind": func(w *TaskWait) { w.Kind = TaskWaitCard },
		"target":     func(w *TaskWait) { w.TargetTaskID = nil },
		"name":       func(w *TaskWait) { w.ResultName = nil },
		"head":       func(w *TaskWait) { w.ResultHeadSHA = nil },
		"preview":    func(w *TaskWait) { w.ResultPreviewRef = nil },
		"publisher":  func(w *TaskWait) { w.ResultPublisherID = nil },
	} {
		t.Run(name, func(t *testing.T) {
			w := complete
			edit(&w)
			binding, ok := w.NamedResultBinding()
			require.False(t, ok)
			require.Zero(t, binding)
		})
	}
	foreign := complete
	foreign.Provider = str("gitlab")
	require.ErrorContains(t, foreign.Validate(time.Now()), "only target_task_id and result binding fields")
	foreign = complete
	foreign.Kind = TaskWaitCard
	require.ErrorContains(t, foreign.Validate(time.Now()), "only valid for on=result")
}

func TestNamedResultClaimJSONRequiresExplicitSession(t *testing.T) {
	claim := NamedResultClaim{Version: 1, IntentID: uuid.New(), ExpectedRevision: strings.Repeat("a", 64),
		Binding: NamedResultBinding{uuid.New(), "preview decision", strings.Repeat("a", 40), "https://preview.example/42", uuid.New()}}
	raw, err := json.Marshal(claim)
	require.NoError(t, err)
	var decoded NamedResultClaim
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.NoError(t, decoded.Validate(), "explicit null is valid for a sessionless receiver")
	require.Equal(t, claim, decoded)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	delete(fields, "receiver_session_id")
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	require.ErrorContains(t, json.Unmarshal(raw, &decoded), "requires receiver_session_id")
	fields["receiver_session_id"] = nil
	fields["binding"].(map[string]any)["unexpected"] = true
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	require.ErrorContains(t, json.Unmarshal(raw, &decoded), "unknown field")
}
