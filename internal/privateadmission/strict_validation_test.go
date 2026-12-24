package privateadmission

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func requestParser[T any](parse func([]byte) (T, string, error)) func([]byte) error {
	return func(raw []byte) error {
		_, _, err := parse(raw)
		return err
	}
}

// Every required wire field must reject null, omission and unknown sibling
// keys. Run the same parser on a valid payload first, so a permanently failing
// parser cannot satisfy the negative controls.
func TestPrivateAdmissionRequiredWireFields(t *testing.T) {
	sha := strings.Repeat("a", 64)
	id := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	preflight := map[string]any{
		"schema_version": 1, "expected_admission_sha256": sha,
		"expected_admission_revision": 1, "expected_metadata_revision": 1,
		"observed_runtime":       map[string]any{"version": "0.2.166", "source_commit": strings.Repeat("b", 40)},
		"rollback_anchor_sha256": sha,
	}
	begin := cloneMap(preflight)
	begin["preflight_receipt_id"] = id
	reconcile := cloneMap(preflight)
	delete(reconcile, "rollback_anchor_sha256")
	reconcile["installer_receipt_artifact_id"] = id
	rollback := cloneMap(reconcile)
	delete(rollback, "expected_admission_revision")
	delete(rollback, "installer_receipt_artifact_id")
	rollback["rollback_receipt_artifact_id"] = id
	receipt := map[string]any{
		"schema_version": 1, "receipt_kind": "install", "owner_card_id": id,
		"admission_id": id, "operation_id": id, "admission_sha256": sha,
		"source_commit": strings.Repeat("b", 40), "archive_sha256": sha,
		"rollback_anchor_sha256": sha,
		"observed_runtime":       map[string]any{"version": "0.2.170", "source_commit": strings.Repeat("b", 40)},
		"runtime_evidence": map[string]any{
			"pid": 4242, "receipt_pid": 4242, "tree_sha256": sha, "config_sha256": sha,
			"config_raw_sha256": sha, "plist_sha256": sha, "receipt_version": "0.2.170",
			"receipt_config_sha256": sha, "receipt_age_seconds": 3.5,
			"activated_release": "/safe/agent-runner/0.2.170",
			"healthz":           map[string]any{"status": "ok", "installed": true},
		},
		"checked_at": "2026-12-04T00:00:00Z",
	}
	for _, tc := range []struct {
		name  string
		valid map[string]any
		parse func([]byte) error
	}{
		{"submit", validSubmitPayload(), requestParser(ParseSubmitRequest)},
		{"revoke", map[string]any{"schema_version": 1, "expected_admission_revision": 1, "reason": "operator revoke"}, requestParser(ParseRevokeRequest)},
		{"preflight", preflight, requestParser(ParsePreflightRequest)},
		{"begin", begin, requestParser(ParseBeginRequest)},
		{"reconcile", reconcile, requestParser(ParseReconcileRequest)},
		{"rollback", rollback, requestParser(ParseRollbackRequest)},
		{"installer-receipt", receipt, func(raw []byte) error { _, err := ParseInstallerReceipt(raw); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.valid)
			require.NoError(t, err)
			require.NoError(t, tc.parse(raw), "positive control")
			var walk func(map[string]any, []string)
			walk = func(obj map[string]any, path []string) {
				for key, value := range obj {
					fieldPath := append(append([]string{}, path...), key)
					// public_catalog_artifact_id is required to be null.
					for _, mutation := range []string{"missing", "wrong-type", "extra-key"} {
						t.Run(strings.Join(fieldPath, ".")+"/"+mutation, func(t *testing.T) {
							payload := cloneMap(tc.valid)
							parent := payload
							for _, segment := range path {
								parent = parent[segment].(map[string]any)
							}
							switch mutation {
							case "missing":
								delete(parent, key)
							case "wrong-type":
								if value == nil {
									parent[key] = id
								} else {
									parent[key] = nil
								}
							case "extra-key":
								parent["unexpected"] = true
							}
							bad, err := json.Marshal(payload)
							require.NoError(t, err)
							var pe *Error
							require.ErrorAs(t, tc.parse(bad), &pe)
							require.Equal(t, CodeInvalidAdmission, pe.Code)
							require.Equal(t, 400, pe.Status)
						})
					}
					if nested, ok := value.(map[string]any); ok {
						walk(nested, fieldPath)
					}
				}
			}
			walk(tc.valid, nil)
			for _, invalidJSON := range []string{"[]", "null", "{", string(raw) + " {}", `{"schema_version":1,"schema_version":1}`} {
				require.Error(t, tc.parse([]byte(invalidJSON)), invalidJSON)
			}
		})
	}
}
