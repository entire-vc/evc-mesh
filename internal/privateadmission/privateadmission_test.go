package privateadmission

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func mustBuildArchive(t *testing.T, entryPath string, manifestJSON []byte, symlink bool) (archive []byte, sumHex string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     entryPath,
		Mode:     0o644,
		Size:     int64(len(manifestJSON)),
		Typeflag: tar.TypeReg,
	}
	if symlink {
		hdr.Typeflag = tar.TypeSymlink
		hdr.Size = 0
		hdr.Linkname = "/etc/passwd"
	}
	require.NoError(t, tw.WriteHeader(hdr))
	if !symlink {
		_, err := tw.Write(manifestJSON)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func runnerManifestJSON(version, extraCap string) []byte {
	apiCaps := []string{"tasks:read", "tasks:write"}
	if extraCap != "" {
		apiCaps = append(apiCaps, extraCap)
	}
	m := map[string]any{
		"schema":      1,
		"id":          "agent-runner",
		"name":        "Agent Runner",
		"version":     version,
		"kind":        "plugin",
		"runtime":     "external",
		"mesh_api":    ">=1 <2",
		"publisher":   "entire-vc",
		"description": "Runner",
		"category":    "agents",
		"tags":        []string{"agents", "runner"},
		"license":     "Apache-2.0",
		"repository":  "https://github.com/entire-vc/evc-mesh-runner",
		"levels":      map[string]any{"instance": false, "workspace": true, "project": false},
		"capabilities": map[string]any{
			"api":    apiCaps,
			"events": []string{"task.assigned"},
			"network": map[string]any{
				"allowed_domains": []string{},
				"reasoning":       "Runs on operator host",
			},
		},
		"settings": map[string]any{
			"workspace": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"runner_url": map[string]any{"type": "string", "format": "uri"},
				},
				"required": []string{"runner_url"},
			},
		},
		"external": map[string]any{
			"base_url_setting": "runner_url",
			"health_path":      "/healthz",
			"install_path":     "/mesh/install",
			"events_path":      "/mesh/events",
		},
	}
	b, _ := json.Marshal(m)
	return b
}

func TestParsePolicy_ValidAndFailClosed(t *testing.T) {
	ws := uuid.New()
	issuer := uuid.New()
	installer := uuid.New()
	recovery := uuid.New()
	contractCard := uuid.New()
	ownerCard := uuid.New()
	srComment := uuid.New()
	readyRef := "https://mesh.example/t/" + contractCard.String() + "?comment=" + uuid.NewString()
	srcSHA := "b255e357d8caed6ce8ae9ede581d4f4c5da929c7"
	mergeSHA := "00397ba3b40d47f4e7391abd4b553f13001a2009"
	archSHA := "f7d64731ff094f1d52ba7246f5152f1b1c7165970e2c6727a5a0a01fa9f9a3ec"
	baseSHA := "8a5ae0a4ab2f02ea40e4cc23aeb5d155337efffc"

	validJSON := func(mut func(map[string]any)) []byte {
		m := map[string]any{
			"mode":                      "prod",
			"instance_binding":          "mesh-prod-1",
			"workspace_id":              ws.String(),
			"extension_id":              "agent-runner",
			"allowed_controller_refs":   []string{"mini-primary"},
			"issuer_id":                 issuer.String(),
			"installer_id":              installer.String(),
			"recovery_operator_id":      recovery.String(),
			"expected_contract_card_id": contractCard.String(),
			"expected_owner_card_id":    ownerCard.String(),
			"expected_api_ready_ref":    readyRef,
			"subject_pins": map[string]any{
				"release_version":          "0.2.170",
				"source_commit":            srcSHA,
				"project_path":             "entire-vc/evc-mesh-runner",
				"mr_iid":                   890,
				"merged_commit":            mergeSHA,
				"source_review_comment_id": srComment.String(),
				"archive_sha256":           archSHA,
				"baseline_version":         "0.2.166",
				"baseline_source_commit":   baseSHA,
			},
		}
		if mut != nil {
			mut(m)
		}
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return b
	}

	p, err := ParsePolicy(validJSON(nil))
	require.NoError(t, err)
	require.Equal(t, PolicyModeProd, p.Mode)
	require.Len(t, p.SHA256, 64)
	require.True(t, p.IsIssuer(issuer))
	require.True(t, p.IsInstaller(installer))
	require.True(t, p.IsRecoveryOperator(recovery))
	require.True(t, p.AllowsController("mini-primary"))
	require.False(t, p.AllowsController("other"))

	// MatchSubject positive and negative controls.
	goodSubj := Subject{
		SchemaVersion:  1,
		ContractCardID: contractCard,
		OwnerCardID:    ownerCard,
		ExtensionID:    "agent-runner",
		ControllerRef:  "mini-primary",
		Release: ReleaseRef{
			Version:      "0.2.170",
			SourceCommit: srcSHA,
			ProjectPath:  "entire-vc/evc-mesh-runner",
			MRIID:        890,
			MergedCommit: mergeSHA,
		},
		SourceReview: SourceReviewRef{CommentID: srComment, HeadSHA: srcSHA, Scope: SourceReviewScopeSource},
		Provenance:   ProvenanceRef{Kind: ProvenanceKindSourceArchive, ArchiveArtifactID: uuid.New(), ArchiveSHA256: archSHA},
		Baseline:     BaselineRef{Version: "0.2.166", SourceCommit: baseSHA},
	}
	require.NoError(t, p.MatchSubject(goodSubj))

	badSubjCases := []struct {
		name string
		mut  func(*Subject)
	}{
		{"wrong contract_card_id", func(s *Subject) { s.ContractCardID = uuid.New() }},
		{"wrong owner_card_id", func(s *Subject) { s.OwnerCardID = uuid.New() }},
		{"wrong release.version", func(s *Subject) { s.Release.Version = "0.2.171" }},
		{"wrong release.source_commit", func(s *Subject) { s.Release.SourceCommit = strings.Repeat("1", 40) }},
		{"wrong release.project_path", func(s *Subject) { s.Release.ProjectPath = "other/repo" }},
		{"wrong release.mr_iid", func(s *Subject) { s.Release.MRIID = 891 }},
		{"wrong release.merged_commit", func(s *Subject) { s.Release.MergedCommit = strings.Repeat("2", 40) }},
		{"wrong source_review.comment_id", func(s *Subject) { s.SourceReview.CommentID = uuid.New() }},
		{"wrong provenance.archive_sha256", func(s *Subject) { s.Provenance.ArchiveSHA256 = strings.Repeat("3", 64) }},
		{"wrong baseline.version", func(s *Subject) { s.Baseline.Version = "0.2.165" }},
		{"wrong baseline.source_commit", func(s *Subject) { s.Baseline.SourceCommit = strings.Repeat("4", 40) }},
	}
	for _, tc := range badSubjCases {
		t.Run("MatchSubject/"+tc.name, func(t *testing.T) {
			s := goodSubj
			tc.mut(&s)
			merr := p.MatchSubject(s)
			require.Error(t, merr)
			require.Equal(t, CodePinMismatch, merr.(*Error).Code)
		})
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{"unknown field", validJSON(func(m map[string]any) { m["extra"] = 1 })},
		{"bad mode", validJSON(func(m map[string]any) { m["mode"] = "staging" })},
		{"bad extension_id", validJSON(func(m map[string]any) { m["extension_id"] = "other-ext" })},
		{"empty controllers", validJSON(func(m map[string]any) { m["allowed_controller_refs"] = []string{} })},
		{"duplicate controllers", validJSON(func(m map[string]any) { m["allowed_controller_refs"] = []string{"a", "a"} })},
		{"same issuer and installer", validJSON(func(m map[string]any) { m["installer_id"] = issuer.String() })},
		{"same issuer and recovery", validJSON(func(m map[string]any) { m["recovery_operator_id"] = issuer.String() })},
		{"same installer and recovery", validJSON(func(m map[string]any) { m["recovery_operator_id"] = installer.String() })},
		{"missing expected_contract_card_id", validJSON(func(m map[string]any) { delete(m, "expected_contract_card_id") })},
		{"missing expected_owner_card_id", validJSON(func(m map[string]any) { delete(m, "expected_owner_card_id") })},
		{"same contract and owner card", validJSON(func(m map[string]any) { m["expected_owner_card_id"] = contractCard.String() })},
		{"missing API-ready reference", validJSON(func(m map[string]any) { delete(m, "expected_api_ready_ref") })},
		{"null API-ready reference", validJSON(func(m map[string]any) { m["expected_api_ready_ref"] = nil })},
		{"bare API-ready name", validJSON(func(m map[string]any) { m["expected_api_ready_ref"] = "runner-private-admission-api-ready" })},
		{"wrong API-ready card", validJSON(func(m map[string]any) {
			m["expected_api_ready_ref"] = strings.Replace(readyRef, contractCard.String(), ownerCard.String(), 1)
		})},
		{"API-ready document instead of comment", validJSON(func(m map[string]any) { m["expected_api_ready_ref"] = "https://mesh.example/d/" + uuid.NewString() })},
		{"API-ready duplicate query", validJSON(func(m map[string]any) { m["expected_api_ready_ref"] = readyRef + "&comment=" + uuid.NewString() })},
		{"API-ready extra query", validJSON(func(m map[string]any) { m["expected_api_ready_ref"] = readyRef + "&extra=yes" })},
		{"API-ready HTTP", validJSON(func(m map[string]any) { m["expected_api_ready_ref"] = strings.Replace(readyRef, "https:", "http:", 1) })},
		{"API-ready credentials", validJSON(func(m map[string]any) {
			m["expected_api_ready_ref"] = strings.Replace(readyRef, "https://", "https://user@", 1)
		})},
		{"missing subject_pins", validJSON(func(m map[string]any) { delete(m, "subject_pins") })},
		{"subject_pins missing release_version", validJSON(func(m map[string]any) {
			delete(m["subject_pins"].(map[string]any), "release_version")
		})},
		{"uppercase uuid", validJSON(func(m map[string]any) { m["workspace_id"] = strings.ToUpper(ws.String()) })},
		{"missing installer", validJSON(func(m map[string]any) { delete(m, "installer_id") })},
		{"duplicate json key", []byte(`{"mode":"prod","mode":"test"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := ParsePolicy(tc.raw)
			require.Error(t, parseErr)
		})
	}
	_, err = ParsePolicy(validJSON(func(m map[string]any) {
		m["mode"] = PolicyModeTest
		delete(m, "expected_api_ready_ref")
	}))
	require.NoError(t, err, "test policy remains independent of production API-ready receipt")
}

func validSubmitPayload() map[string]any {
	return map[string]any{
		"schema_version":   1,
		"contract_card_id": "cd3400e0-168a-4831-aa85-6ae0d68e8419",
		"owner_card_id":    "50a26aaf-525e-407b-ae6d-5c93d27acd0f",
		"extension_id":     "agent-runner",
		"controller_ref":   "mini-1",
		"release": map[string]any{
			"version":       "0.2.170",
			"source_commit": "b255e357d8caed6ce8ae9ede581d4f4c5da929c7",
			"project_path":  "entire-vc/evc-mesh-runner",
			"mr_iid":        890,
			"merged_commit": "00397ba3b40d47f4e7391abd4b553f13001a2009",
		},
		"source_review": map[string]any{
			"comment_id": "1ed3c4cb-1780-4fdc-b93f-503d117c2163",
			"head_sha":   "b255e357d8caed6ce8ae9ede581d4f4c5da929c7",
			"scope":      "source",
		},
		"provenance": map[string]any{
			"kind":                       "private-source-archive",
			"archive_artifact_id":        "02a2119e-2a0d-4810-a6d2-9c8e4573e5ca",
			"archive_sha256":             "f7d64731ff094f1d52ba7246f5152f1b1c7165970e2c6727a5a0a01fa9f9a3ec",
			"public_catalog_artifact_id": nil,
		},
		"baseline": map[string]any{
			"version":       "0.2.166",
			"source_commit": "8a5ae0a4ab2f02ea40e4cc23aeb5d155337efffc",
		},
		"install_authorization_comment_id": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
	}
}

func TestParseSubmitRequest_Strictness(t *testing.T) {
	base := validSubmitPayload()
	rawValid, err := json.Marshal(base)
	require.NoError(t, err)
	subj, digest, err := ParseSubmitRequest(rawValid)
	require.NoError(t, err)
	require.Equal(t, "0.2.170", subj.Release.Version)
	require.Len(t, digest, 64)

	// Duplicate key refused.
	dupRaw := `{"schema_version":1,"schema_version":1}`
	_, _, err = ParseSubmitRequest([]byte(dupRaw))
	require.Error(t, err)
	require.Equal(t, CodeInvalidAdmission, err.(*Error).Code)

	// Trailing JSON refused.
	_, _, err = ParseSubmitRequest(append(rawValid, []byte(` {}`)...))
	require.Error(t, err)
	require.Equal(t, CodeInvalidAdmission, err.(*Error).Code)

	// Non-null public_catalog_artifact_id refused.
	b2 := cloneMap(base)
	b2["provenance"].(map[string]any)["public_catalog_artifact_id"] = "11111111-1111-4111-8111-111111111111"
	raw2, _ := json.Marshal(b2)
	_, _, err = ParseSubmitRequest(raw2)
	require.Error(t, err)
	require.Equal(t, CodeInvalidAdmission, err.(*Error).Code)

	// Bool instead of integer for mr_iid refused.
	b3 := cloneMap(base)
	b3["release"].(map[string]any)["mr_iid"] = true
	raw3, _ := json.Marshal(b3)
	_, _, err = ParseSubmitRequest(raw3)
	require.Error(t, err)
	require.Equal(t, CodeInvalidAdmission, err.(*Error).Code)

	// Mismatched source_review.head_sha -> pin_mismatch.
	b4 := cloneMap(base)
	b4["source_review"].(map[string]any)["head_sha"] = strings.Repeat("a", 40)
	raw4, _ := json.Marshal(b4)
	_, _, err = ParseSubmitRequest(raw4)
	require.Error(t, err)
	require.Equal(t, CodePinMismatch, err.(*Error).Code)
}

func TestParseAndValidateInstallerReceipt_Matrix(t *testing.T) {
	ownerID := uuid.New()
	admID := uuid.New()
	opID := uuid.New()
	admSHA := strings.Repeat("a", 64)
	srcSHA := "b255e357d8caed6ce8ae9ede581d4f4c5da929c7"
	baseSHA := "8a5ae0a4ab2f02ea40e4cc23aeb5d155337efffc"
	archSHA := "f7d64731ff094f1d52ba7246f5152f1b1c7165970e2c6727a5a0a01fa9f9a3ec"
	anchorSHA := strings.Repeat("b", 64)
	cfgSHA := strings.Repeat("c", 64)
	beginAt := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := beginAt.Add(20 * time.Second)
	checkedAt := beginAt.Add(15 * time.Second)

	mkReceipt := func(kind, ver, obsCommit string, mut func(map[string]any)) []byte {
		m := map[string]any{
			"schema_version":         1,
			"receipt_kind":           kind,
			"owner_card_id":          ownerID.String(),
			"admission_id":           admID.String(),
			"admission_sha256":       admSHA,
			"operation_id":           opID.String(),
			"source_commit":          srcSHA,
			"archive_sha256":         archSHA,
			"rollback_anchor_sha256": anchorSHA,
			"observed_runtime": map[string]any{
				"version":       ver,
				"source_commit": obsCommit,
			},
			"runtime_evidence": map[string]any{
				"pid":                   4242,
				"receipt_pid":           4242,
				"tree_sha256":           strings.Repeat("d", 64),
				"config_sha256":         cfgSHA,
				"config_raw_sha256":     strings.Repeat("e", 64),
				"plist_sha256":          strings.Repeat("f", 64),
				"receipt_version":       ver,
				"receipt_config_sha256": cfgSHA,
				"receipt_age_seconds":   3.5,
				"activated_release":     "/srv/example/.mesh-runner-catalog/agent-runner/" + ver,
				"healthz": map[string]any{
					"status":    "ok",
					"installed": true,
				},
			},
			"checked_at": checkedAt.Format(time.RFC3339),
		}
		if mut != nil {
			mut(m)
		}
		b, err := json.Marshal(m)
		require.NoError(t, err)
		return b
	}

	// Positive controls: install & rollback both pass.
	installEnv, err := ParseInstallerReceipt(mkReceipt("install", "0.2.170", srcSHA, nil))
	require.NoError(t, err)
	require.NoError(t, ValidateInstallerReceiptSemantics(
		installEnv, "install", ownerID, admID, admSHA, opID, srcSHA, archSHA, anchorSHA,
		ObservedRuntime{Version: "0.2.170", SourceCommit: srcSHA},
		ObservedRuntime{Version: "0.2.170", SourceCommit: srcSHA},
		beginAt, now,
	))

	rollbackEnv, err := ParseInstallerReceipt(mkReceipt("rollback", "0.2.166", baseSHA, nil))
	require.NoError(t, err)
	require.NoError(t, ValidateInstallerReceiptSemantics(
		rollbackEnv, "rollback", ownerID, admID, admSHA, opID, srcSHA, archSHA, anchorSHA,
		ObservedRuntime{Version: "0.2.166", SourceCommit: baseSHA},
		ObservedRuntime{Version: "0.2.166", SourceCommit: baseSHA},
		beginAt, now,
	))

	// Structural negative controls -> 400 invalid_admission.
	structNegs := []struct {
		name string
		raw  []byte
	}{
		{"missing key", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { delete(m, "checked_at") })},
		{"extra key", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { m["extra"] = 1 })},
		{"null field", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { m["archive_sha256"] = nil })},
		{"bool pid", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["pid"] = true })},
		{"dot-dot activated_release", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["activated_release"] = "/opt/../etc" })},
		{"relative activated_release", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["activated_release"] = "rel/path" })},
		{"non-Z timestamp", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) { m["checked_at"] = "2026-12-04T00:00:15+03:00" })},
		{"healthz false", mkReceipt("install", "0.2.170", srcSHA, func(m map[string]any) {
			m["runtime_evidence"].(map[string]any)["healthz"].(map[string]any)["installed"] = false
		})},
		{"duplicate key", []byte(`{"schema_version":1,"schema_version":1}`)},
		{"NaN literal", []byte(`{"schema_version":1,"receipt_age_seconds":NaN}`)},
	}
	for _, tc := range structNegs {
		t.Run("struct/"+tc.name, func(t *testing.T) {
			_, err := ParseInstallerReceipt(tc.raw)
			require.Error(t, err)
			require.Equal(t, CodeInvalidAdmission, err.(*Error).Code)
		})
	}

	// Semantic negative controls.
	semNegs := []struct {
		name     string
		wantCode string
		mut      func(map[string]any)
		nowShift time.Duration
	}{
		{"wrong kind", CodePinMismatch, func(m map[string]any) { m["receipt_kind"] = "rollback" }, 0},
		{"wrong owner", CodePinMismatch, func(m map[string]any) { m["owner_card_id"] = uuid.NewString() }, 0},
		{"pid mismatch", CodePinMismatch, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["receipt_pid"] = 9999 }, 0},
		{"version mismatch", CodePinMismatch, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["receipt_version"] = "0.2.169" }, 0},
		{"config mismatch", CodePinMismatch, func(m map[string]any) {
			m["runtime_evidence"].(map[string]any)["receipt_config_sha256"] = strings.Repeat("9", 64)
		}, 0},
		{"negative receipt_age_seconds", CodeReportMismatch, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["receipt_age_seconds"] = -1 }, 0},
		{"60s receipt_age_seconds", CodeReportMismatch, func(m map[string]any) { m["runtime_evidence"].(map[string]any)["receipt_age_seconds"] = 60 }, 0},
		{"stale checked_at", CodeReportMismatch, nil, 65 * time.Second},
		{"future checked_at", CodeReportMismatch, func(m map[string]any) { m["checked_at"] = now.Add(5 * time.Second).Format(time.RFC3339) }, 0},
		{"checked_at before begin", CodeReportMismatch, func(m map[string]any) { m["checked_at"] = beginAt.Add(-1 * time.Second).Format(time.RFC3339) }, 0},
	}
	for _, tc := range semNegs {
		t.Run("sem/"+tc.name, func(t *testing.T) {
			env, err := ParseInstallerReceipt(mkReceipt("install", "0.2.170", srcSHA, tc.mut))
			require.NoError(t, err)
			err = ValidateInstallerReceiptSemantics(
				env, "install", ownerID, admID, admSHA, opID, srcSHA, archSHA, anchorSHA,
				ObservedRuntime{Version: "0.2.170", SourceCommit: srcSHA},
				ObservedRuntime{Version: "0.2.170", SourceCommit: srcSHA},
				beginAt, now.Add(tc.nowShift),
			)
			require.Error(t, err)
			require.Equal(t, tc.wantCode, err.(*Error).Code)
		})
	}
}

func TestVerifySourceArchive_AndComments(t *testing.T) {
	curManifest := runnerManifestJSON("0.2.166", "")
	nextManifest := runnerManifestJSON("0.2.170", "")

	// Positive controls: root manifest and single-dir prefix manifest.
	for _, entry := range []string{"mesh-extension.json", "evc-mesh-runner-0.2.170/mesh-extension.json"} {
		raw, sha := mustBuildArchive(t, entry, nextManifest, false)
		m, mSHA, err := VerifySourceArchive(raw, sha, "agent-runner", "0.2.170", curManifest)
		require.NoError(t, err)
		require.NotEmpty(t, m)
		require.Len(t, mSHA, 64)
	}

	// Negative controls: digest mismatch, path traversal, symlink, unconsented capability.
	raw, _ := mustBuildArchive(t, "mesh-extension.json", nextManifest, false)
	_, _, err := VerifySourceArchive(raw, strings.Repeat("1", 64), "agent-runner", "0.2.170", curManifest)
	require.Equal(t, CodePinMismatch, err.(*Error).Code)

	rawTrav, shaTrav := mustBuildArchive(t, "../mesh-extension.json", nextManifest, false)
	_, _, err = VerifySourceArchive(rawTrav, shaTrav, "agent-runner", "0.2.170", curManifest)
	require.Equal(t, CodePinMismatch, err.(*Error).Code)

	rawSym, shaSym := mustBuildArchive(t, "mesh-extension.json", nextManifest, true)
	_, _, err = VerifySourceArchive(rawSym, shaSym, "agent-runner", "0.2.170", curManifest)
	require.Equal(t, CodePinMismatch, err.(*Error).Code)

	rawWide, shaWide := mustBuildArchive(t, "mesh-extension.json", runnerManifestJSON("0.2.170", "comments:write"), false)
	_, _, err = VerifySourceArchive(rawWide, shaWide, "agent-runner", "0.2.170", curManifest)
	require.Error(t, err)
	require.Equal(t, CodePinMismatch, err.(*Error).Code)

	// Comment verifiers: prod refuses test marker; prod accepts prod marker; revoke fails 410.
	srcSHA := "b255e357d8caed6ce8ae9ede581d4f4c5da929c7"
	archSHA := "f7d64731ff094f1d52ba7246f5152f1b1c7165970e2c6727a5a0a01fa9f9a3ec"
	require.NoError(t, VerifySourceReviewComment("Handed over.\nVerify: SHIP @"+srcSHA+"\nOK", srcSHA))
	require.Error(t, VerifySourceReviewComment("Verify: SHIP @"+srcSHA+"\nVerify: DO-NOT-SHIP", srcSHA))

	testGoBody := "PRIVATE_BOOTSTRAP_TEST: GO 0.2.170 " + srcSHA + " " + archSHA + " mini-1 mesh-safe"
	require.NoError(t, VerifyInstallAuthorizationComment(testGoBody, PolicyModeTest, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-safe", ""))
	err = VerifyInstallAuthorizationComment(testGoBody, PolicyModeProd, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-safe", "")
	require.Equal(t, CodeInstallAuthorizationMissing, err.(*Error).Code)

	readyRef := "https://mesh.example/t/" + uuid.NewString() + "?comment=" + uuid.NewString()
	prodGoBody := "PRIVATE_BOOTSTRAP_INSTALL: GO 0.2.170 " + srcSHA + " " + archSHA + " mini-1 mesh-prod " + readyRef
	require.NoError(t, VerifyInstallAuthorizationComment(prodGoBody, PolicyModeProd, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-prod", readyRef))

	revokedGoBody := prodGoBody + "\nPRIVATE_BOOTSTRAP_INSTALL: REVOKE"
	err = VerifyInstallAuthorizationComment(revokedGoBody, PolicyModeProd, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-prod", readyRef)
	require.Equal(t, CodeAdmissionRevoked, err.(*Error).Code)

	// Substring spoofing negative controls + exact positive controls.
	substringCases := []struct {
		name string
		body string
		mode string
		code string
	}{
		{"version prefix 0.2.1700", "PRIVATE_BOOTSTRAP_TEST: GO version=0.2.1700 source=" + srcSHA + " archive=" + archSHA + " controller=mini-1 instance=mesh-safe", PolicyModeTest, CodePinMismatch},
		{"version prerelease 0.2.170-rc1", "PRIVATE_BOOTSTRAP_TEST: GO version=0.2.170-rc1 source=" + srcSHA + " archive=" + archSHA + " controller=mini-1 instance=mesh-safe", PolicyModeTest, CodePinMismatch},
		{"version prefixed v0.2.170", "PRIVATE_BOOTSTRAP_TEST: GO version=v0.2.170 source=" + srcSHA + " archive=" + archSHA + " controller=mini-1 instance=mesh-safe", PolicyModeTest, CodePinMismatch},
		{"controller suffix mini-1-other", "PRIVATE_BOOTSTRAP_TEST: GO version=0.2.170 source=" + srcSHA + " archive=" + archSHA + " controller=mini-1-other instance=mesh-safe", PolicyModeTest, CodePinMismatch},
		{"instance suffix mesh-safe-other", "PRIVATE_BOOTSTRAP_TEST: GO version=0.2.170 source=" + srcSHA + " archive=" + archSHA + " controller=mini-1 instance=mesh-safe-other", PolicyModeTest, CodePinMismatch},
		{"instance dot suffix mesh-safe.other", "PRIVATE_BOOTSTRAP_TEST: GO version=0.2.170 source=" + srcSHA + " archive=" + archSHA + " controller=mini-1 instance=mesh-safe.other", PolicyModeTest, CodePinMismatch},
		{"marker suffix GO170", "PRIVATE_BOOTSTRAP_INSTALL: GO170 0.2.170 " + srcSHA + " " + archSHA + " mini-1 mesh-prod runner-private-admission-api-ready", PolicyModeProd, CodeInstallAuthorizationMissing},
		{"api-ready suffix", "PRIVATE_BOOTSTRAP_INSTALL: GO 0.2.170 " + srcSHA + " " + archSHA + " mini-1 mesh-prod runner-private-admission-api-ready-fake", PolicyModeProd, CodeInstallAuthorizationMissing},
	}
	for _, tc := range substringCases {
		t.Run("AuthSubstring/"+tc.name, func(t *testing.T) {
			inst := "mesh-safe"
			if tc.mode == PolicyModeProd {
				inst = "mesh-prod"
			}
			verr := VerifyInstallAuthorizationComment(tc.body, tc.mode, "0.2.170", srcSHA, archSHA, "mini-1", inst, readyRef)
			require.Error(t, verr)
			require.Equal(t, tc.code, verr.(*Error).Code)
		})
	}
	// Bare names and missing policy references cannot authorize production.
	require.Error(t, VerifyInstallAuthorizationComment(prodGoBody, PolicyModeProd, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-prod", ""))
	require.Error(t, VerifyInstallAuthorizationComment(strings.Replace(prodGoBody, readyRef, "runner-private-admission-api-ready", 1), PolicyModeProd, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-prod", readyRef))
	// Exact markdown/punctuation positive control.
	punctBody := "PRIVATE_BOOTSTRAP_INSTALL: GO — version: `0.2.170`, source=" + srcSHA + ", archive=`" + archSHA + "`, controller=\"mini-1\", instance=mesh-prod, receipt=" + readyRef + "."
	require.NoError(t, VerifyInstallAuthorizationComment(punctBody, PolicyModeProd, "0.2.170", srcSHA, archSHA, "mini-1", "mesh-prod", readyRef))
}

func cloneMap(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}
